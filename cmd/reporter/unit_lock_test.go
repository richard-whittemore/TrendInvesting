package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A page is never withheld for the unit-failure record's lock: when the lock
// cannot be opened, or another holder keeps it past the bound, the failure
// hook and the firing's unit check still page every channel, routed as near,
// say in the page that it was not recorded, leave the record as it was, and
// fail (ADR 0019, "Alerting": a duplicate is better than a missed failure;
// alerts-and-dashboard.md, "Maintenance windows").

// lockSaturday is off-session, so only the near routing of the fallback
// reaches Pushover with an engine failure.
var lockSaturday = time.Date(2026, 10, 31, 12, 0, 0, 0, newYork)

const lockUnit = "ti-engine@boost.service"

// shortUnitLockWait makes the lock's bound small for one test.
func shortUnitLockWait(t *testing.T) {
	t.Helper()
	was := unitLockWait
	unitLockWait = 100 * time.Millisecond
	t.Cleanup(func() { unitLockWait = was })
}

// lockCase prepares a unit-failure record and makes its lock unusable: kind
// "unopenable" puts a directory where the lock file goes, and "held" holds
// the lock on a separately opened descriptor until the test ends. It returns
// the record's path and its bytes before the call.
func lockCase(t *testing.T, kind string) (path string, before []byte) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, "unit-failures.json")
	if err := saveState(path, map[string]bool{"ntfy|unit-failed:ti-adapter-boost.service/" + firstRun: true}, map[string]time.Time{"ntfy|unit-failed:ti-adapter-boost.service/" + firstRun: lockSaturday.Add(-time.Hour)}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	var err error
	if before, err = os.ReadFile(path); err != nil {
		t.Fatal(err)
	}
	switch kind {
	case "unopenable":
		if err := os.Mkdir(path+".lock", 0o700); err != nil {
			t.Fatal(err)
		}
	case "held":
		lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lock.Close() })
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown lock case %q", kind)
	}
	return path, before
}

// checkUnrecordedPage checks that both paging channels took the unit's page,
// that its full text says it was not recorded, that the call failed, and that the record
// is unchanged.
func checkUnrecordedPage(t *testing.T, r *relay, err error, path string, before []byte) {
	t.Helper()
	checkUnrecordedPageFor(t, r, err, path, before, "lock", "could not be recorded")
}

// checkUnrecordedPageFor is checkUnrecordedPage for a cause the error names
// (cause) and the page's full text says (note).
func checkUnrecordedPageFor(t *testing.T, r *relay, err error, path string, before []byte, cause, note string) {
	t.Helper()
	checkUnrecordedPagesSent(t, r, err, cause, note)
	after, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("the record changed:\nbefore %s\nafter  %s", before, after)
	}
}

// checkUnrecordedPagesSent is checkUnrecordedPageFor without the look at the
// record, for a record that cannot be read back.
func checkUnrecordedPagesSent(t *testing.T, r *relay, err error, cause, note string) {
	t.Helper()
	if err == nil {
		t.Errorf("the record failed (%s) and the call returned no error", cause)
	} else if !strings.Contains(err.Error(), cause) {
		t.Errorf("the error does not name the cause %q: %v", cause, err)
	}
	for _, host := range []string{ntfyHost, "api.pushover.net"} {
		var pages []string
		for _, m := range r.to(host) {
			// Pushover's body is form-encoded.
			if plain, err := url.QueryUnescape(m); err == nil {
				m = plain
			}
			pages = append(pages, m)
		}
		if count(pages, lockUnit+" failed") != 1 {
			t.Errorf("%s took %d pages for %s, want 1:\n%s", host, count(pages, lockUnit+" failed"), lockUnit, strings.Join(pages, "\n"))
			continue
		}
		// Pushover carries a short form that names the other channels for
		// the full text, so the note is checked where the full text is.
		if host == ntfyHost && count(pages, note) != 1 {
			t.Errorf("the page on %s does not say %q:\n%s", host, note, strings.Join(pages, "\n"))
		}
	}
}

func TestTheHookPagesAFailedUnitWhoseRecordCannotBeLocked(t *testing.T) {
	for _, kind := range []string{"unopenable", "held"} {
		t.Run(kind, func(t *testing.T) {
			shortUnitLockWait(t)
			systemd := newStandInSystemd(t)
			path, before := lockCase(t, kind)
			dir := t.TempDir()
			settings := map[string]string{"TI_ESCALATE_AFTER": "session", "TI_REPORTER_CONFIG": filepath.Join(dir, "reporter.env"), "TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "schedule.json")}
			get := func(k string) string {
				if v := settings[k]; v != "" {
					return v
				}
				if v := monitored(lockUnit, firstRun)(k); v != "" {
					return v
				}
				return withPushover(k)
			}
			r := &relay{sent: map[string][]string{}}
			done := make(chan error, 1)
			go func() {
				done <- notifyUnitFailed([]string{"-state", path, "-channel", "ntfy,pushover", "-maintenance", filepath.Join(dir, "maintenance.json"), "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), lockUnit}, get, func() time.Time { return lockSaturday }, io.Discard, &http.Client{Transport: r})
			}()
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the hook waited on the lock past its bound")
			}
			checkUnrecordedPage(t, r, err, path, before)
		})
	}
}

func TestTheFiringPagesAFailedUnitWhoseRecordCannotBeLocked(t *testing.T) {
	for _, kind := range []string{"unopenable", "held"} {
		t.Run(kind, func(t *testing.T) {
			shortUnitLockWait(t)
			systemd := newStandInSystemd(t)
			path, before := lockCase(t, kind)
			r := &relay{sent: map[string][]string{}}
			senders, setAside, err := buildSenders("ntfy,pushover", withPushover, &http.Client{Transport: r}, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			policy := &pagingPolicy{session: true}
			samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}, "ti-adapter-boost.service": {state: "active", invocation: firstRun}}
			type result struct{ soft, hard error }
			done := make(chan result, 1)
			go func() {
				soft, hard := unitStep(path, []string{lockUnit, "ti-adapter-boost.service"}, nil, samples, lockSaturday, systemd.journalctl(), nil, senders, setAside, lockSaturday, func() time.Time { return lockSaturday }, false, time.Hour, nil, nil, nil, policy)
				done <- result{soft, hard}
			}()
			var got result
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the firing waited on the lock past its bound")
			}
			if got.soft != nil {
				t.Errorf("soft error: %v", got.soft)
			}
			checkUnrecordedPage(t, r, got.hard, path, before)
			if n := count(r.to(ntfyHost), "ti-adapter-boost.service"); n != 0 {
				t.Errorf("a unit sampled well was paged or resolved %d times without its record", n)
			}
		})
	}
}

// lockedStep runs one firing's unit check while the record's lock is held
// past its bound, sampling every unit in units as failed under invocation,
// and checks that the firing fails.
func lockedStep(t *testing.T, path string, units []string, invocation string, senders []sender, at time.Time) {
	t.Helper()
	systemd := newStandInSystemd(t)
	samples := map[string]unitSample{}
	for _, unit := range units {
		samples[unit] = unitSample{failed: true, state: "failed", invocation: invocation}
	}
	soft, hard := unitStep(path, units, nil, samples, at, systemd.journalctl(), nil, senders, nil, at, func() time.Time { return at }, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
	if soft != nil {
		t.Errorf("soft error: %v", soft)
	}
	if hard == nil {
		t.Error("the lock failed and the firing returned no error")
	}
}

// Two independent failures systemd named no run for, each paged unrecorded
// by its own firing, are two incidents: the first one's issue, still open,
// never makes the second look delivered.
func TestUnrecordedPagesOfUnnamedRunsAreSeparateIncidents(t *testing.T) {
	shortUnitLockWait(t)
	path, _ := lockCase(t, "held")
	tracker := &fakeTracker{}
	senders := []sender{newIssues(tracker)}
	lockedStep(t, path, []string{lockUnit}, "", senders, lockSaturday)
	lockedStep(t, path, []string{lockUnit}, "", senders, lockSaturday.Add(time.Hour))
	open := 0
	for _, i := range tracker.issues {
		if i.open {
			open++
		}
	}
	if len(tracker.issues) != 2 || open != 2 {
		t.Errorf("%d issues (%d open) for two unnamed failures, want 2 open", len(tracker.issues), open)
	}
}

// A unit named twice among a firing's units is paged once by the unrecorded
// fallback, beside each other failed unit paged once.
func TestAnUnrecordedFiringPagesARepeatedUnitOnce(t *testing.T) {
	shortUnitLockWait(t)
	path, _ := lockCase(t, "held")
	r := &relay{sent: map[string][]string{}}
	senders, _, err := buildSenders("ntfy", withPushover, &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	const other = "ti-adapter-boost.service"
	lockedStep(t, path, []string{lockUnit, lockUnit, other}, firstRun, senders, lockSaturday)
	for _, unit := range []string{lockUnit, other} {
		if n := count(r.to(ntfyHost), unit+" failed"); n != 1 {
			t.Errorf("%s paged %d times, want 1", unit, n)
		}
	}
}

// The unit-failure page's lock bound leaves the page's own delivery inside the
// hook's TimeoutStartSec, counted at its worst: a systemctl call naming the
// failed run when systemd did not, the lock's wait, the page's reason with
// the wait for the run's own late line (the run's own line and systemd's
// read first, about unitReasonWait of re-reads and one more read, then
// systemd's again for a run with no line of its own), each command's second
// to end after its timeout, the cancellation of a Pushover emergency, tried
// before the page or, for a window begun during the wait, after it (one at
// most: a receipt's life is shorter than the reminders' spacing, and the
// route after the wait tries none already tried),
// and a full send attempt on each of the three channels, one after another.
// So a held lock or a slow journal never costs a channel its attempt. Closing
// the incidents of earlier episodes comes after the page is sent and saved
// (closeOver) and is not counted: one cut off by the timeout is tried again
// by the next firing. The Gateway's bound is its own.
func TestTheUnitFailureLockBoundLeavesThePageItsDeliveryBudget(t *testing.T) {
	values := directive(t, hookUnitPath, "[Service]", "TimeoutStartSec")
	if len(values) != 1 {
		t.Fatalf("%s: TimeoutStartSec = %v", hookUnitPath, values)
	}
	timeout, err := time.ParseDuration(strings.TrimSuffix(values[0], "in"))
	if err != nil {
		t.Fatalf("%s: TimeoutStartSec=%s: %v", hookUnitPath, values[0], err)
	}
	const commands = 5 // systemctl show, the run's own line, systemd's, one more read of the run's own and systemd's again
	const cancels = 1  // a Pushover emergency of this page's key, cancelled once
	if pushoverExpire+receiptMargin >= unitReminderInterval {
		t.Errorf("a Pushover receipt lives %s, not less than the reminders' spacing %s: more than one can be cancelled before a page", pushoverExpire+receiptMargin, unitReminderInterval)
	}
	budget := unitLockWait + unitReasonWait + commands*(unitCommandTimeout+time.Second) + (cancels+3)*unitSendTimeout
	if budget >= timeout {
		t.Errorf("worst case: unitLockWait %s + unitReasonWait %s + %d commands of %s (and a second each to end) + %d cancellation and three sends of %s = %s, not inside %s TimeoutStartSec %s",
			unitLockWait, unitReasonWait, commands, unitCommandTimeout, cancels, unitSendTimeout, budget, hookUnitPath, timeout)
	}
	if gatewayBookkeepingWait != 10*time.Second {
		t.Errorf("the Gateway's bound changed to %s", gatewayBookkeepingWait)
	}
}

// unreadableRecord writes a unit-failure record that cannot be read (not the
// record's format) and returns its path and bytes.
func unreadableRecord(t *testing.T) (path string, before []byte) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "unit-failures.json")
	before = []byte("{not the record")
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, before
}

// A record the hook cannot read never withholds its page: the page goes to
// every channel unrecorded, says the record could not be read, and the hook
// fails with the read's error, leaving the file for the owner to move aside
// (ADR 0019, "Alerting": a duplicate is better than a missed failure;
// alerts-and-dashboard.md, "Maintenance windows").
func TestTheHookPagesAFailedUnitWhoseRecordIsUnreadable(t *testing.T) {
	systemd := newStandInSystemd(t)
	path, before := unreadableRecord(t)
	dir := t.TempDir()
	settings := map[string]string{"TI_ESCALATE_AFTER": "session", "TI_REPORTER_CONFIG": filepath.Join(dir, "reporter.env"), "TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "schedule.json")}
	get := func(k string) string {
		if v := settings[k]; v != "" {
			return v
		}
		if v := monitored(lockUnit, firstRun)(k); v != "" {
			return v
		}
		return withPushover(k)
	}
	r := &relay{sent: map[string][]string{}}
	err := notifyUnitFailed([]string{"-state", path, "-channel", "ntfy,pushover", "-maintenance", filepath.Join(dir, "maintenance.json"), "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), lockUnit}, get, func() time.Time { return lockSaturday }, io.Discard, &http.Client{Transport: r})
	checkUnrecordedPageFor(t, r, err, path, before, "unreadable", "could not be read")
}

// The firing's unit check pages a failed trading unit unrecorded when the
// record cannot be read, as it does when the lock cannot be got, and fails.
func TestTheFiringPagesAFailedUnitWhoseRecordIsUnreadable(t *testing.T) {
	systemd := newStandInSystemd(t)
	path, before := unreadableRecord(t)
	r := &relay{sent: map[string][]string{}}
	senders, setAside, err := buildSenders("ntfy,pushover", withPushover, &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	soft, hard := unitStep(path, []string{lockUnit}, nil, samples, lockSaturday, systemd.journalctl(), nil, senders, setAside, lockSaturday, func() time.Time { return lockSaturday }, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
	if soft != nil {
		t.Errorf("soft error: %v", soft)
	}
	checkUnrecordedPageFor(t, r, hard, path, before, "unreadable", "could not be read")
}

// fifoRecord puts a FIFO with no writer where the unit-failure record goes
// and returns its path. A blocking open of it never returns; the cleanup
// opens it for writing and closes it, which ends such an open, so a call the
// test gave up on does not outlive it.
func fifoRecord(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	})
	return path
}

// boundedCall runs call and fails the test if it does not return within a
// few seconds, so a call that blocks on the record fails rather than hangs.
func boundedCall(t *testing.T, call func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the call blocked on a FIFO at the record's path; want it read without blocking and refused")
		return nil
	}
}

// checkStillFIFO checks the call left the FIFO in place, as it leaves any
// record it cannot read.
func checkStillFIFO(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Type() != os.ModeNamedPipe {
		t.Errorf("the FIFO at the record's path was not left in place (%v, %v)", info, err)
	}
}

// A FIFO with no writer at the record's path never holds the hook: the
// record is opened without blocking and refused as not a regular file, so the
// page goes out unrecorded, saying the record could not be read, and the hook
// fails (ADR 0019, "Alerting": a duplicate is better than a missed failure;
// alerts-and-dashboard.md, "Maintenance windows").
func TestTheHookPagesAFailedUnitWhoseRecordIsAFIFO(t *testing.T) {
	systemd := newStandInSystemd(t)
	path := fifoRecord(t)
	dir := t.TempDir()
	settings := map[string]string{"TI_ESCALATE_AFTER": "session", "TI_REPORTER_CONFIG": filepath.Join(dir, "reporter.env"), "TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "schedule.json")}
	get := func(k string) string {
		if v := settings[k]; v != "" {
			return v
		}
		if v := monitored(lockUnit, firstRun)(k); v != "" {
			return v
		}
		return withPushover(k)
	}
	r := &relay{sent: map[string][]string{}}
	err := boundedCall(t, func() error {
		return notifyUnitFailed([]string{"-state", path, "-channel", "ntfy,pushover", "-maintenance", filepath.Join(dir, "maintenance.json"), "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), lockUnit}, get, func() time.Time { return lockSaturday }, io.Discard, &http.Client{Transport: r})
	})
	checkUnrecordedPagesSent(t, r, err, "unreadable", "could not be read")
	checkStillFIFO(t, path)
}

// The firing's unit check reads the record the same way: a FIFO at its path
// pages the failed trading unit unrecorded and fails the firing.
func TestTheFiringPagesAFailedUnitWhoseRecordIsAFIFO(t *testing.T) {
	systemd := newStandInSystemd(t)
	path := fifoRecord(t)
	r := &relay{sent: map[string][]string{}}
	senders, setAside, err := buildSenders("ntfy,pushover", withPushover, &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	var soft error
	hard := boundedCall(t, func() error {
		var hard error
		soft, hard = unitStep(path, []string{lockUnit}, nil, samples, lockSaturday, systemd.journalctl(), nil, senders, setAside, lockSaturday, func() time.Time { return lockSaturday }, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
		return hard
	})
	if soft != nil {
		t.Errorf("soft error: %v", soft)
	}
	checkUnrecordedPagesSent(t, r, hard, "unreadable", "could not be read")
	checkStillFIFO(t, path)
}

// heldLock holds the lock of the unit-failure record at path on a separately
// opened descriptor and returns the function that releases it.
func heldLock(t *testing.T, path string) (release func()) {
	t.Helper()
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
			t.Error(err)
		}
	}
}

// selfResolveRecord saves a record with one paged failure of unit and returns
// its path, the failure's key and the record's bytes.
func selfResolveRecord(t *testing.T, unit string) (path, key string, before []byte) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "unit-failures.json")
	key = "ntfy|unit-failed:" + unit + "/" + firstRun
	if err := saveState(path, map[string]bool{key: true}, map[string]time.Time{key: lockSaturday.Add(-time.Hour)}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, key, before
}

// A self-resolve that cannot get the lock within its bound fails the firing,
// within the bound, and leaves the record as it was: a firing that succeeded
// without recording its recovery would leave the episode open, so the unit's
// next failure would be taken for the same episode and not paged. The failed
// firing is paged by its own failure hook, and a later firing with the lock
// free resolves (ADR 0019, "Alerting"; manual, "Alerts, the daily summary and
// the dashboard").
func TestTheSelfResolveFailsOnAHeldLockAndALaterFiringResolves(t *testing.T) {
	shortUnitLockWait(t)
	const unit = "ti-adapter-boost.service"
	path, key, before := selfResolveRecord(t, unit)
	release := heldLock(t, path)
	done := make(chan error, 1)
	go func() { done <- clearUnit(path, unit, "", "", nil, nil, nil, lockSaturday, nil, time.Hour, nil) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a self-resolve that did not get the lock let the firing succeed; want it failed")
		} else if !strings.Contains(err.Error(), "lock") {
			t.Errorf("the error does not name the lock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the self-resolve waited on the lock past its bound")
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the record changed (%v):\nbefore %s\nafter  %s", err, before, after)
	}
	release()
	if err := clearUnit(path, unit, "", "", nil, nil, nil, lockSaturday.Add(5*time.Minute), nil, time.Hour, nil); err != nil {
		t.Fatalf("the later self-resolve failed: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || strings.Contains(string(after), key) {
		t.Errorf("the later firing left the failure unresolved (%v): %s", err, after)
	}
}

// A lock released within the bound is got by the same self-resolve, which
// resolves and succeeds: only a holder past unitLockWait fails the firing.
func TestTheSelfResolveGetsALockReleasedWithinItsBound(t *testing.T) {
	was := unitLockWait
	unitLockWait = 5 * time.Second
	t.Cleanup(func() { unitLockWait = was })
	const unit = "ti-adapter-boost.service"
	path, key, _ := selfResolveRecord(t, unit)
	release := heldLock(t, path)
	// The holder releases from its own goroutine, and the test waits for it
	// before the cleanup closes the lock, so the release happens before it.
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(200 * time.Millisecond)
		release()
	}()
	err := clearUnit(path, unit, "", "", nil, nil, nil, lockSaturday, nil, time.Hour, nil)
	<-released
	if err != nil {
		t.Fatalf("a lock released within the bound failed the self-resolve: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || strings.Contains(string(after), key) {
		t.Errorf("the self-resolve left the failure unresolved (%v): %s", err, after)
	}
}

// TestTheSelfResolveFailsWhenTheLockCannotBeOpened: a lock that cannot be
// opened at all fails the firing (fail closed; alerts-and-dashboard.md,
// "Maintenance windows").
func TestTheSelfResolveFailsWhenTheLockCannotBeOpened(t *testing.T) {
	shortUnitLockWait(t)
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := clearUnit(path, "ti-adapter-boost.service", "", "", nil, nil, nil, lockSaturday, nil, time.Hour, nil); err == nil {
		t.Fatal("a lock that cannot be opened let the firing succeed; want it failed")
	}
}

// TestTheSelfResolveFailsOnAnUnreadableRecord: a record that cannot be read
// under the lock fails the firing (fail closed; alerts-and-dashboard.md,
// "Maintenance windows").
func TestTheSelfResolveFailsOnAnUnreadableRecord(t *testing.T) {
	shortUnitLockWait(t)
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	if err := os.WriteFile(path, []byte("{not the record"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := clearUnit(path, "ti-adapter-boost.service", "", "", nil, nil, nil, lockSaturday, nil, time.Hour, nil); err == nil {
		t.Fatal("an unreadable record let the firing succeed; want it failed")
	}
}

// fakeUnitLockClock replaces the bounded lock wait's clock and pause with a
// clock that each pause advances by exactly its length; onSleep sees the new
// time after each pause.
func fakeUnitLockClock(t *testing.T, start time.Time, onSleep func(now time.Time)) {
	t.Helper()
	overshootingUnitLockClock(t, start, 0, func(now time.Time, _ time.Duration) { onSleep(now) })
}

// overshootingUnitLockClock is fakeUnitLockClock with each pause ending over
// past its length, as a real sleep ends a little late; onSleep sees the new
// time and the length asked for.
func overshootingUnitLockClock(t *testing.T, start time.Time, over time.Duration, onSleep func(now time.Time, d time.Duration)) {
	t.Helper()
	wasNow, wasSleep := unitLockNow, unitLockSleep
	now := start
	unitLockNow = func() time.Time { return now }
	unitLockSleep = func(d time.Duration) {
		now = now.Add(d + over)
		onSleep(now, d)
	}
	t.Cleanup(func() { unitLockNow, unitLockSleep = wasNow, wasSleep })
}

// A lock still held at the wait's deadline is given up on: the try made at
// the deadline fails, the wait returns a lockError with no further pause or
// try, so the page goes unrecorded on time rather than recorded late
// (alerts-and-dashboard.md, "Maintenance windows").
func TestTheUnitLockWaitGivesUpOnALockStillHeldAtItsDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	heldLock(t, path)
	const wait = 120 * time.Millisecond
	start := lockSaturday
	deadline := start.Add(wait)
	var latest time.Time
	fakeUnitLockClock(t, start, func(now time.Time) {
		latest = now
	})
	ran := false
	err := withUnitStateWait(path, lockSaturday, wait, func(*unitState) error {
		ran = true
		return nil
	})
	var le lockError
	if err == nil || !errors.As(err, &le) || le.unreadable {
		t.Errorf("the wait returned %v; want a lockError for a lock not got by its deadline", err)
	}
	if ran {
		t.Error("the callback ran though the lock was held through the wait's deadline")
	}
	if latest.After(deadline) {
		t.Errorf("the wait paused until %s, past its deadline %s", latest.Format(time.StampMilli), deadline.Format(time.StampMilli))
	}
}

// A holder that lets go exactly at the deadline is got by the try made at
// the deadline: each pause is cut to the time left, so the last try lands on
// the deadline and not past it.
func TestTheUnitLockWaitTriesAtItsDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	release := heldLock(t, path)
	const wait = 120 * time.Millisecond
	deadline := lockSaturday.Add(wait)
	released := false
	var latest time.Time
	fakeUnitLockClock(t, lockSaturday, func(now time.Time) {
		latest = now
		if !now.Before(deadline) && !released {
			released = true
			release()
		}
	})
	ran := false
	err := withUnitStateWait(path, lockSaturday, wait, func(*unitState) error {
		ran = true
		return nil
	})
	if err != nil || !ran {
		t.Errorf("a lock let go at the deadline was not got by the try at the deadline (ran %v): %v", ran, err)
	}
	if !latest.Equal(deadline) {
		t.Errorf("the last pause ended at %s; want it cut to the deadline %s", latest.Format(time.StampMilli), deadline.Format(time.StampMilli))
	}
}

// The Gateway's step reads the same record before its outage page, to forget
// a hold: a FIFO at the record's path never holds that page. The page is
// delivered, the record is refused as unreadable and the firing fails (ADR
// 0019, "Alerting": a duplicate is better than a missed failure;
// alerts-and-dashboard.md, "Maintenance windows").
func TestTheGatewayPagesItsOutageWhenTheRecordIsAFIFO(t *testing.T) {
	g, path, _ := pagingGatewayFixture(t)
	g.logout()
	record := fifoRecord(t)
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	p := &policyRecorder{channel: "pushover"}
	step := func(at time.Time) error {
		return boundedCall(t, func() error {
			return gatewayStep(path, gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"}), gatewayUnitSampler(filepath.Join(g.dir, "systemctl")),
				"synthetic", sched, nil, record, nil, []sender{p}, nil, func() time.Time { return at }, &pagingPolicy{session: true})
		})
	}
	_ = step(tuesday(4, 30))
	err = step(tuesday(5, 40))
	if len(p.alerts) != 1 {
		t.Errorf("the Gateway-outage page was sent %d times; want once though the record is a FIFO", len(p.alerts))
	}
	if err == nil {
		t.Error("the firing succeeded on a record it could not read; want it failed")
	}
	checkStillFIFO(t, record)
}

// With a real clock the last pause, cut to the time left, ends a little past
// the deadline. One final try is still made then, so a holder that let go by
// the deadline is got.
func TestTheUnitLockWaitMakesItsFinalTryAfterAnOvershotPause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	release := heldLock(t, path)
	const wait = 120 * time.Millisecond
	deadline := lockSaturday.Add(wait)
	released := false
	overshootingUnitLockClock(t, lockSaturday, 5*time.Millisecond, func(now time.Time, _ time.Duration) {
		if !now.Before(deadline) && !released {
			released = true
			release()
		}
	})
	ran := false
	err := withUnitStateWait(path, lockSaturday, wait, func(*unitState) error {
		ran = true
		return nil
	})
	if err != nil || !ran {
		t.Errorf("a lock let go by the deadline was not got by the final try after an overshot pause (ran %v): %v", ran, err)
	}
}

// A holder that still holds at the final try is not waited on further: the
// wait gives up after that one try, with no pause after the cut one.
func TestTheUnitLockWaitGivesUpAfterItsFinalTry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	heldLock(t, path)
	const wait = 120 * time.Millisecond
	var pauses []time.Duration
	overshootingUnitLockClock(t, lockSaturday, 5*time.Millisecond, func(_ time.Time, d time.Duration) {
		pauses = append(pauses, d)
	})
	ran := false
	err := withUnitStateWait(path, lockSaturday, wait, func(*unitState) error {
		ran = true
		return nil
	})
	var le lockError
	if err == nil || !errors.As(err, &le) || le.unreadable || ran {
		t.Errorf("the wait returned %v (ran %v); want a lockError for a lock still held at the final try", err, ran)
	}
	want := []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 10 * time.Millisecond}
	if len(pauses) != len(want) || pauses[0] != want[0] || pauses[1] != want[1] || pauses[2] != want[2] {
		t.Errorf("the wait paused %v; want %v: no pause after the one cut to the time left", pauses, want)
	}
}

// A full 50 ms pause that ends past the deadline is followed by one final
// try, as the cut pause is: a holder that let go during that pause is got,
// and a holder that still holds at that try is not waited on further.
func TestTheUnitLockWaitMakesItsFinalTryAfterAFullPausePastItsDeadline(t *testing.T) {
	const wait = 120 * time.Millisecond
	deadline := lockSaturday.Add(wait)
	for _, lets := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "unit-failures.json")
		release := heldLock(t, path)
		released := false
		var pauses []time.Duration
		overshootingUnitLockClock(t, lockSaturday, 15*time.Millisecond, func(now time.Time, d time.Duration) {
			pauses = append(pauses, d)
			if lets && now.After(deadline) && !released {
				released = true
				release()
			}
		})
		ran := false
		err := withUnitStateWait(path, lockSaturday, wait, func(*unitState) error {
			ran = true
			return nil
		})
		if lets && (err != nil || !ran) {
			t.Errorf("a lock let go during a full pause past the deadline was not got by the final try (ran %v): %v", ran, err)
		}
		var le lockError
		if !lets && (err == nil || !errors.As(err, &le) || ran) {
			t.Errorf("the wait returned %v (ran %v); want a lockError for a lock still held at the final try", err, ran)
		}
		if want := []time.Duration{50 * time.Millisecond, 50 * time.Millisecond}; len(pauses) != len(want) || pauses[0] != want[0] || pauses[1] != want[1] {
			t.Errorf("the wait paused %v; want %v: no pause after the final try", pauses, want)
		}
	}
}

// A FIFO whose writer holds it open with no data is refused before any read:
// a read of it fails or, where the runtime polls the descriptor, waits for
// data with no bound, holding the lock and the page behind it.
func TestTheUnitRecordReadRefusesAFIFOHeldOpenByAWriter(t *testing.T) {
	path := fifoRecord(t)
	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	err = boundedCall(t, func() error {
		_, _, _, _, err := loadUnitRecord(path)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("the read returned %v; want the FIFO refused as not a regular file", err)
	}
	checkStillFIFO(t, path)
}

// pushoverMessages returns the message field of every Pushover form the relay
// took.
func pushoverMessages(t *testing.T, r *relay) []string {
	t.Helper()
	var messages []string
	for _, m := range r.to("api.pushover.net") {
		_, body, _ := strings.Cut(m, "\n")
		form, err := url.ParseQuery(body)
		if err != nil {
			t.Fatalf("a Pushover post is not a form: %v", err)
		}
		messages = append(messages, form.Get("message"))
	}
	return messages
}

// A page sent without the unit-failure record says so on Pushover too, in
// what to do, which is never cut: Pushover sends no body, so a Pushover-only
// delivery would otherwise carry no warning to acknowledge it by hand
// (alerts-and-dashboard.md, "Pushover details"; ADR 0019, "Alerting").
func TestAPushoverOnlyUnrecordedPageSaysToAcknowledgeItByHand(t *testing.T) {
	for _, kind := range []string{"held", "unreadable"} {
		t.Run(kind, func(t *testing.T) {
			shortUnitLockWait(t)
			systemd := newStandInSystemd(t)
			var path string
			if kind == "unreadable" {
				path, _ = unreadableRecord(t)
			} else {
				path, _ = lockCase(t, kind)
			}
			dir := t.TempDir()
			settings := map[string]string{"TI_ESCALATE_AFTER": "session", "TI_REPORTER_CONFIG": filepath.Join(dir, "reporter.env"), "TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "schedule.json")}
			get := func(k string) string {
				if v := settings[k]; v != "" {
					return v
				}
				if v := monitored(lockUnit, firstRun)(k); v != "" {
					return v
				}
				return withPushover(k)
			}
			r := &relay{sent: map[string][]string{}}
			err := notifyUnitFailed([]string{"-state", path, "-channel", "pushover", "-maintenance", filepath.Join(dir, "maintenance.json"), "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), lockUnit}, get, func() time.Time { return lockSaturday }, io.Discard, &http.Client{Transport: r})
			if err == nil {
				t.Error("the record failed and the hook returned no error")
			}
			messages := pushoverMessages(t, r)
			if len(messages) != 1 {
				t.Fatalf("Pushover took %d pages, want 1", len(messages))
			}
			want := pushoverUnrecordedWarning
			if kind == "unreadable" {
				want = pushoverUnreadableWarning
			}
			if !strings.Contains(messages[0], want) {
				t.Errorf("the Pushover page does not say %q:\n%s", want, messages[0])
			}
			if !strings.Contains(messages[0], "acknowledge it by hand") {
				t.Errorf("the Pushover page does not say to acknowledge it by hand:\n%s", messages[0])
			}
		})
	}
}

// The unrecorded warning on Pushover is part of what to do, so a long title
// (a long host name) or key is cut and the warning is not, the unit's own
// instruction is kept whole beside it, and the message stays within
// Pushover's 1024 characters.
func TestThePushoverUnrecordedWarningSurvivesALongPage(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	senders, _, err := buildSenders("pushover", withPushover, &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 2000)
	for note, want := range map[string]string{unrecordedNote: pushoverUnrecordedWarning, unreadableNote: pushoverUnreadableWarning} {
		a := report.UnitFailedAlert("host"+long, lockUnit, firstRun, long, lockSaturday)
		a.Key += long
		a.Body += note
		if err := senders[0].send(a, 0); err != nil {
			t.Fatal(err)
		}
		messages := pushoverMessages(t, r)
		got := messages[len(messages)-1]
		if !strings.Contains(got, want) {
			t.Errorf("the long Pushover page lost its warning %q:\n%s", want, got)
		}
		if do := report.WhatToDoAbout(a); !strings.Contains(got, do) {
			t.Errorf("the long Pushover page lost the unit's instruction %q:\n%s", do, got)
		}
		if n := utf8.RuneCountInString(got); n > pushoverMessageLimit {
			t.Errorf("the message is %d characters, Pushover refuses over %d", n, pushoverMessageLimit)
		}
	}
}

// Only a failed-unit page ending in the note from pageUnrecorded gets the
// warning (alerts-and-dashboard.md, "Pushover details").
func TestPushoverUnrecordedRequiresUnitFailureAndNoteSuffix(t *testing.T) {
	for _, note := range []string{unrecordedNote, unreadableNote} {
		sale := report.Alert{Kind: report.KindSaleFailed, Body: "Venue message" + note}
		if got := pushoverUnrecorded(sale); got != "" {
			t.Errorf("sale failure ending in the note gained a warning: %q", got)
		}
		unit := report.Alert{Kind: report.KindUnitFailed, Body: "Diagnostic" + note + "\nMore details"}
		if got := pushoverUnrecorded(unit); got != "" {
			t.Errorf("unit failure quoting the note mid-body gained a warning: %q", got)
		}
	}
}

// A page sent with the unit-failure record carries no unrecorded warning on
// Pushover: only a page that could not be recorded may say it can repeat and
// must be acknowledged by hand (alerts-and-dashboard.md, "Pushover
// details").
func TestARecordedPushoverPageCarriesNoUnrecordedWarning(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	senders, _, err := buildSenders("pushover", withPushover, &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	a := report.UnitFailedAlert("host", lockUnit, firstRun, "a reason", lockSaturday)
	if err := senders[0].send(a, 0); err != nil {
		t.Fatal(err)
	}
	messages := pushoverMessages(t, r)
	got := messages[len(messages)-1]
	for _, warning := range []string{pushoverUnrecordedWarning, pushoverUnreadableWarning, "Not recorded"} {
		if strings.Contains(got, warning) {
			t.Errorf("a recorded Pushover page says %q:\n%s", warning, got)
		}
	}
	if pushoverUnrecorded(a) != "" {
		t.Errorf("a recorded page gains a Pushover warning: %q", pushoverUnrecorded(a))
	}
}
