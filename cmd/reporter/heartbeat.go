package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"syscall"
)

// pingHeartbeat tells the outside heartbeat service, a Healthchecks-style
// endpoint off this server, that a firing finished well (ADR 0019,
// "Alerting": a heartbeat, checked from outside the system). The service
// pages the owner when the pings stop, which is how the server's own death is
// noticed: nothing on the server can page about that. The address is
// TI_HEARTBEAT_URL, a secret (the service's address is its key), so it never
// reaches an error or a log line. The request is a POST with no body, no query
// and no header of ours, so nothing about the account can ride on it. A ping
// that cannot be sent never fails the run: the failure is logged once, to out,
// and the next firing pings again. Without the setting nothing is sent.
func pingHeartbeat(getenv func(string) string, client *http.Client, out io.Writer) {
	address := getenv("TI_HEARTBEAT_URL")
	if address == "" {
		return
	}
	if err := postPing(address, client); err != nil {
		_, _ = fmt.Fprintf(out, "reporter: the heartbeat ping was not sent: %v (the next firing tries again)\n", err)
	}
}

// postPing sends one ping and reports why it failed in words that never carry
// the address.
func postPing(address string, client *http.Client) error {
	if u, err := url.Parse(address); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("TI_HEARTBEAT_URL is not an absolute http or https URL")
	}
	req, err := http.NewRequest(http.MethodPost, address, http.NoBody)
	if err != nil {
		return errors.New("the request could not be built")
	}
	resp, err := client.Do(req)
	if err != nil {
		// The transport's error names the address, so only its kind is kept.
		var timeout interface{ Timeout() bool }
		if errors.As(err, &timeout) && timeout.Timeout() {
			return errors.New("the service did not answer in time")
		}
		return errors.New("the service could not be reached")
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the service answered %s", resp.Status)
	}
	return nil
}

// heartbeatClockGate says whether the ping may go on the host clock evidence
// (clockAtPing, called as evidence). Without TI_HEARTBEAT_URL nothing is
// sent, so the evidence is not consulted and nothing is said. A refusal is
// one fixed line and never fails the run: the next firing tries again, and
// the outside service pages only when the pings stop
// (docs/manual/alerts-and-dashboard.md, "The clock at the ping").
func heartbeatClockGate(getenv func(string) string, out io.Writer, evidence func() string) bool {
	if getenv("TI_HEARTBEAT_URL") == "" {
		return false
	}
	if reason := evidence(); reason != "" {
		_, _ = fmt.Fprintf(out, "reporter: heartbeat withheld: %s (the next firing tries again)\n", reason)
		return false
	}
	return true
}

// unitPingLockOpened runs after the unit-failure lock is opened for the
// ping and before its one try. It does nothing in production; tests replace
// it to take or replace the lock at that point.
var unitPingLockOpened = func() {}

// unitPingLockHeld runs once the unit-failure lock is held for the ping and
// found to be the file at the lock's path, before the record is read. It does
// nothing in production; tests replace it to see the lock held.
var unitPingLockHeld = func() {}

// maxUnitRecordAtPing is the most of the unit-failure record the ping's
// check reads, so its hold of the lock stays a short local read. A record
// past it withholds the ping with a reason that names the limit
// (alerts-and-dashboard.md, "The unit record at the ping").
const maxUnitRecordAtPing = 64 << 10

// unitsAtPing judges the unit-failure record for the heartbeat ping
// (alerts-and-dashboard.md, "The unit record at the ping"). It returns "" to
// let the ping go, or one fixed reason, never built from the path, an error
// or a unit name, since it is logged. It makes one non-blocking try at the
// record's lock and never retries, sleeps or waits (ADR 0019, "Alerting":
// the outside heartbeat). Its hold is one stat, open and read of at most
// maxUnitRecordAtPing bytes. A failure hook, or a sibling reporter's unit
// step or all-clear, that meets it retries after its 50 ms step within its
// 10 s lock wait (withUnitStateWait), so it is held up by at most that step;
// a try at or after that wait's deadline that meets it gives up instead: the
// hook's page still goes on time, unrecorded (pageUnrecorded), and a
// sibling's unit step or all-clear fails its firing. A page is never withheld
// by this check. It never makes the lock file, never writes the record, and
// releases the lock before it returns, so before the ping is sent. A unit
// sampled failed is left to the maintenance hold.
func unitsAtPing(path string, units []string, failedNow map[string]bool) string {
	const lockFault = "the unit-failure lock could not be taken"
	lock, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
	if err != nil {
		return lockFault
	}
	defer func() { _ = lock.Close() }()
	unitPingLockOpened()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return "the unit-failure lock was busy"
		}
		return lockFault
	}
	// The lock held must still be the file at the lock's path: one removed
	// and made again is a lock no other taker uses, so it orders nothing.
	held, err := lock.Stat()
	if err != nil {
		return "the unit-failure lock was replaced"
	}
	if current, err := os.Stat(path + ".lock"); err != nil || !os.SameFile(held, current) {
		return "the unit-failure lock was replaced"
	}
	unitPingLockHeld()
	u, reason := readUnitRecordAtPing(path)
	if reason != "" {
		return reason
	}
	for _, unit := range units {
		if !failedNow[unit] && episodeOpen(u, unit) {
			return "a trading unit sampled healthy has an open failure in the unit-failure record"
		}
	}
	return ""
}

// readUnitRecordAtPing reads the unit-failure record without blocking and
// returns it, or "" and one fixed reason it was not read: a FIFO or device in
// its place, or one that does not decode, cannot be read; one past
// maxUnitRecordAtPing is refused with a reason that names the limit, so the
// journal line says what is wrong. A missing record is empty, as loadState
// reads it.
func readUnitRecordAtPing(path string) (record *unitState, refusal string) {
	const unreadable = "the unit-failure record cannot be read"
	const oversize = "the unit-failure record is larger than the ping's 64 KiB read limit"
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		seen, sent, repeats, baselines, _ := stateFromRaw(path, nil)
		return &unitState{path: path, seen: seen, sent: sent, repeats: repeats, baselines: baselines}, ""
	}
	if err != nil {
		return nil, unreadable
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, unreadable
	}
	if info.Size() > maxUnitRecordAtPing {
		return nil, oversize
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxUnitRecordAtPing+1))
	if err != nil {
		return nil, unreadable
	}
	if len(raw) > maxUnitRecordAtPing {
		return nil, oversize
	}
	seen, sent, repeats, baselines, err := stateFromRaw(path, raw)
	if err != nil {
		return nil, unreadable
	}
	return &unitState{path: path, seen: seen, sent: sent, repeats: repeats, baselines: baselines}, ""
}
