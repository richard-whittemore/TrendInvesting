package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The heartbeat reads the unit-failure record once more just before the ping
// (alerts-and-dashboard.md, "The unit record at the ping").

const pingUnit = "ti-adapter-boost.service"

const (
	reasonBusy       = "the unit-failure lock was busy"
	reasonReplaced   = "the unit-failure lock was replaced"
	reasonLockFault  = "the unit-failure lock could not be taken"
	reasonUnreadable = "the unit-failure record cannot be read"
	reasonOversize   = "the unit-failure record is larger than the ping's 64 KiB read limit"
	reasonOpen       = "a trading unit sampled healthy has an open failure in the unit-failure record"
)

type unitPingFiring struct {
	dir       string
	systemd   standInSystemd
	at        time.Time
	units     string
	heartbeat string // the heartbeat URL; the stand-in endpoint's by default
	env       map[string]string
}

func newUnitPingFiring(t *testing.T) *unitPingFiring {
	t.Helper()
	return &unitPingFiring{dir: t.TempDir(), systemd: newStandInSystemd(t), at: t0.Add(time.Hour), units: pingUnit}
}

func (f *unitPingFiring) unitPath() string { return filepath.Join(f.dir, "unit-failures.json") }

// hook runs the real OnFailure hook for unit at the given time.
func (f *unitPingFiring) hook(t *testing.T, serverURL, unit string, at time.Time) {
	t.Helper()
	get := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": serverURL})
	if err := notifyUnitFailed([]string{"-state", f.unitPath(), "-channel", "ntfy", "-journalctl", f.systemd.journalctl(), "-systemctl", f.systemd.systemctl(), unit}, get, func() time.Time { return at }, io.Discard, &http.Client{}); err != nil {
		t.Fatalf("hook: %v", err)
	}
}

// fire runs one reporter firing and returns its error, its output and the
// stand-in endpoint.
func (f *unitPingFiring) fire(t *testing.T) (*standInEndpoint, string, error) {
	t.Helper()
	e, firing := f.prepare(t)
	out, err := firing()
	return e, out, err
}

// prepare builds one reporter firing on the test goroutine and returns the
// stand-in endpoint and the firing, which uses no t and so may run on
// another goroutine.
func (f *unitPingFiring) prepare(t *testing.T) (endpoint *standInEndpoint, firing func() (string, error)) {
	t.Helper()
	e, server := newStandInEndpoint(t)
	heartbeat := f.heartbeat
	if heartbeat == "" {
		heartbeat = server.URL + heartbeatPath
	}
	environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": heartbeat}
	for k, v := range f.env {
		environment[k] = v
	}
	args := []string{"-journal", writeJournal(t, f.dir), "-state", filepath.Join(f.dir, "s.json"), "-channel", "ntfy", "-systemctl", f.systemd.systemctl(), "-journalctl", f.systemd.journalctl()}
	if f.units != "" {
		args = append(args, "-units", f.units)
	}
	args = withPassingClock(t, args)
	at, client := f.at, server.Client()
	return e, func() (string, error) {
		var out bytes.Buffer
		err := run(args, env(environment), func() time.Time { return at }, &out, client)
		return out.String(), err
	}
}

// beforePing runs fn once, at the clock gate's attempt at its lock: after
// every unit-lock user of the firing and just before the unit record is read
// for the ping.
func beforePing(t *testing.T, fn func()) {
	t.Helper()
	once := false
	old := clockLockAttempt
	clockLockAttempt = func() {
		if !once {
			once = true
			fn()
		}
	}
	t.Cleanup(func() { clockLockAttempt = old })
}

func withheldLine(reason string) string {
	return "reporter: heartbeat withheld: " + reason + " (the next firing tries again)\n"
}

func wantUnitWithheld(t *testing.T, e *standInEndpoint, out string, err error, reason string) {
	t.Helper()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if e.count("ping") != 0 {
		t.Errorf("pings = %d, want 0 (events %v)", e.count("ping"), e.events)
	}
	if !strings.Contains(out, withheldLine(reason)) {
		t.Errorf("output %q lacks the line %q", out, withheldLine(reason))
	}
}

func wantUnitPinged(t *testing.T, e *standInEndpoint, out string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if e.count("ping") != 1 {
		t.Errorf("pings = %d, want 1 (events %v)", e.count("ping"), e.events)
	}
	if strings.Contains(out, "heartbeat withheld") {
		t.Errorf("output %q withheld the ping", out)
	}
}

func readRecord(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return raw
}

func openEpisode(t *testing.T, path, unit string) bool {
	t.Helper()
	seen, sent, repeats, baselines, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	return episodeOpen(&unitState{path: path, seen: seen, sent: sent, repeats: repeats, baselines: baselines}, unit)
}

// Red first: a hook incident recorded mid-firing, after the unit step, on a
// unit sampled healthy withholds the ping.
func TestUnitIncidentMidFiringWithholdsThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	_, hookServer := newStandInEndpoint(t)
	beforePing(t, func() {
		f.systemd.fail(pingUnit)
		f.hook(t, hookServer.URL, pingUnit, f.at.Add(time.Second))
	})
	e, out, err := f.fire(t)
	before := readRecord(t, f.unitPath())
	wantUnitWithheld(t, e, out, err, reasonOpen)
	if !openEpisode(t, f.unitPath(), pingUnit) {
		t.Error("the hook's episode is not open after the firing")
	}
	if after := readRecord(t, f.unitPath()); !bytes.Equal(before, after) {
		t.Error("the record changed after the firing")
	}
}

// Red first: an incident recorded before the unit step but not older than the
// sample is kept by the unit step and withholds the ping. The record is
// prepared before the firing.
func TestUnitIncidentKeptByTheUnitStepWithholdsThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	_, hookServer := newStandInEndpoint(t)
	f.systemd.fail(pingUnit)
	f.hook(t, hookServer.URL, pingUnit, f.at.Add(time.Second))
	f.systemd.fail()
	e, out, err := f.fire(t)
	wantUnitWithheld(t, e, out, err, reasonOpen)
	if !openEpisode(t, f.unitPath(), pingUnit) {
		t.Error("the kept episode is not open after the firing")
	}
}

// Red first: a lock busy at the one try withholds the ping. The holder lets go
// 300 ms later, so any retry would get the lock and ping.
func TestUnitLockBusyAtTheOneTryWithholdsThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	old := unitPingLockOpened
	unitPingLockOpened = func() {
		holder, err := os.OpenFile(f.unitPath()+".lock", os.O_RDWR, 0o600)
		if err != nil {
			t.Errorf("open: %v", err)
			return
		}
		if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Errorf("hold: %v", err)
		}
		time.AfterFunc(300*time.Millisecond, func() { _ = holder.Close() })
	}
	t.Cleanup(func() { unitPingLockOpened = old })
	e, out, err := f.fire(t)
	wantUnitWithheld(t, e, out, err, reasonBusy)
}

// Red first: the lock is not held across the ping's request.
func TestUnitLockIsFreeAtThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	lockFree := make(chan error, 1)
	// The probe takes the unit-failure lock (its path less ".lock").
	f.heartbeat = newLockProbeServer(t, f.unitPath(), lockFree) + heartbeatPath
	held := false
	old := unitPingLockHeld
	unitPingLockHeld = func() {
		held = true
		other, err := os.OpenFile(f.unitPath()+".lock", os.O_RDWR, 0o600)
		if err != nil {
			t.Errorf("open: %v", err)
			return
		}
		defer func() { _ = other.Close() }()
		if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("a second try during the hold = %v, want EWOULDBLOCK", err)
		}
	}
	t.Cleanup(func() { unitPingLockHeld = old })
	_, out, err := f.fire(t)
	if err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Fatal("the unit lock was never held for the ping")
	}
	select {
	case err := <-lockFree:
		if err != nil {
			t.Errorf("the unit lock was held at the ping: %v", err)
		}
	default:
		t.Fatalf("no ping (output %q)", out)
	}
	// A hook after the firing takes the lock and records its page.
	_, hookServer := newStandInEndpoint(t)
	f.systemd.fail(pingUnit)
	f.hook(t, hookServer.URL, pingUnit, f.at.Add(time.Minute))
	if !openEpisode(t, f.unitPath(), pingUnit) {
		t.Error("the hook's page was not recorded")
	}
}

// Red first: a lock file removed and made again after the open is not the
// lock the other takers use.
func TestUnitLockReplacedWithholdsThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	old := unitPingLockOpened
	unitPingLockOpened = func() {
		_ = os.Remove(f.unitPath() + ".lock")
		if err := os.WriteFile(f.unitPath()+".lock", nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { unitPingLockOpened = old })
	heldCalled := false
	oldHeld := unitPingLockHeld
	unitPingLockHeld = func() { heldCalled = true }
	t.Cleanup(func() { unitPingLockHeld = oldHeld })
	e, out, err := f.fire(t)
	wantUnitWithheld(t, e, out, err, reasonReplaced)
	if heldCalled {
		t.Error("the record step ran under a replaced lock")
	}
}

// Red first: a lock that cannot be opened or taken withholds the ping; a
// missing lock file is not made.
func TestUnitLockFaultWithholdsThePing(t *testing.T) {
	for name, fault := range map[string]func(string){
		"directory": func(lock string) { _ = os.Remove(lock); _ = os.Mkdir(lock, 0o700) },
		"missing":   func(lock string) { _ = os.Remove(lock) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnitPingFiring(t)
			beforePing(t, func() { fault(f.unitPath() + ".lock") })
			e, out, err := f.fire(t)
			wantUnitWithheld(t, e, out, err, reasonLockFault)
		})
	}
}

// padRecord pads the unit-failure record with trailing spaces, which decode
// as the same record, to exactly size bytes.
func padRecord(p string, size int) {
	raw, _ := os.ReadFile(p)
	if len(raw) < size {
		raw = append(raw, bytes.Repeat([]byte(" "), size-len(raw))...)
	}
	_ = os.WriteFile(p, raw, 0o600)
}

// Red first: a record that cannot be read withholds the ping, and a FIFO in
// its place never holds the firing. A record past the 64 KiB read limit is
// refused with a reason that names the limit.
func TestUnitRecordFaultWithholdsThePing(t *testing.T) {
	for name, c := range map[string]struct {
		fault  func(string)
		reason string
	}{
		"fifo":      {func(p string) { _ = os.Remove(p); _ = syscall.Mkfifo(p, 0o600) }, reasonUnreadable},
		"directory": {func(p string) { _ = os.Remove(p); _ = os.Mkdir(p, 0o700) }, reasonUnreadable},
		"invalid":   {func(p string) { _ = os.WriteFile(p, []byte("{not json"), 0o600) }, reasonUnreadable},
		"oversize":  {func(p string) { padRecord(p, 64<<10+1) }, reasonOversize},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnitPingFiring(t)
			beforePing(t, func() {
				// A record always exists for the oversize case.
				if _, err := os.Stat(f.unitPath()); err != nil {
					_ = os.WriteFile(f.unitPath(), []byte(`{"keys":[]}`), 0o600)
				}
				c.fault(f.unitPath())
			})
			// The firing uses no t, so it alone runs on the other goroutine.
			e, firing := f.prepare(t)
			type result struct {
				out string
				err error
			}
			done := make(chan result, 1)
			go func() {
				out, err := firing()
				done <- result{out, err}
			}()
			select {
			case r := <-done:
				wantUnitWithheld(t, e, r.out, r.err, c.reason)
			case <-time.After(5 * time.Second):
				t.Fatal("the firing hung on the record")
			}
		})
	}
}

// Guard: a record of exactly the 64 KiB read limit, which the unit step
// accepts, is read and the ping goes.
func TestUnitRecordAtTheReadLimitPings(t *testing.T) {
	f := newUnitPingFiring(t)
	beforePing(t, func() {
		if _, err := os.Stat(f.unitPath()); err != nil {
			_ = os.WriteFile(f.unitPath(), []byte(`{"keys":[]}`), 0o600)
		}
		padRecord(f.unitPath(), 64<<10)
	})
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
	if info, statErr := os.Stat(f.unitPath()); statErr != nil || info.Size() != 64<<10 {
		t.Errorf("record = %v, %v; want exactly 64 KiB", info, statErr)
	}
}

// Guard (green before and after). A missing record is
// read as empty, as loadState does, and the ping goes.
func TestUnitRecordMissingAtThePingPings(t *testing.T) {
	f := newUnitPingFiring(t)
	beforePing(t, func() { _ = os.Remove(f.unitPath()) })
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
}

// Guard (green before and after): a healthy trading unit whose only record
// is an episode that is over still pings.
func TestUnitOverEpisodeStillPings(t *testing.T) {
	f := newUnitPingFiring(t)
	_, hookServer := newStandInEndpoint(t)
	f.systemd.fail(pingUnit)
	f.hook(t, hookServer.URL, pingUnit, f.at.Add(-time.Hour))
	f.systemd.fail()
	if _, _, err := f.fire(t); err != nil {
		t.Fatal(err)
	}
	if openEpisode(t, f.unitPath(), pingUnit) {
		t.Fatal("the episode is still open after a healthy firing")
	}
	f.at = f.at.Add(5 * time.Minute)
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
}

// Guard (green before and after): an open episode of a unit not in -units is
// not this check's to judge, and the ping goes.
func TestUnitOpenEpisodeOutsideTheUnitsStillPings(t *testing.T) {
	f := newUnitPingFiring(t)
	_, hookServer := newStandInEndpoint(t)
	beforePing(t, func() {
		f.systemd.fail("ti-engine@ira.service")
		f.hook(t, hookServer.URL, "ti-engine@ira.service", f.at)
	})
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
	if !openEpisode(t, f.unitPath(), "ti-engine@ira.service") {
		t.Error("the other unit's episode was not recorded")
	}
}

// Guard (green before and after): with the heartbeat off, no URL or no
// -units, the check is not reached and makes no lock.
func TestUnitCheckNotReachedMakesNoLock(t *testing.T) {
	for name, set := range map[string]func(*unitPingFiring){
		"off":      func(f *unitPingFiring) { f.env = map[string]string{"TI_HEARTBEAT": "off"} },
		"no url":   func(f *unitPingFiring) { f.env = map[string]string{"TI_HEARTBEAT_URL": ""} },
		"no units": func(f *unitPingFiring) { f.units = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnitPingFiring(t)
			set(f)
			calls := 0
			old := unitPingLockOpened
			unitPingLockOpened = func() { calls++ }
			t.Cleanup(func() { unitPingLockOpened = old })
			e, out, err := f.fire(t)
			if err != nil {
				t.Fatal(err)
			}
			if calls != 0 || strings.Contains(out, "unit-failure") {
				t.Errorf("the unit check ran: calls %d, output %q", calls, out)
			}
			if name != "no units" && e.count("ping") != 0 {
				t.Errorf("pings = %d, want 0", e.count("ping"))
			}
		})
	}
}
