package main

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
	if err == nil {
		t.Error("the lock failed and the call returned no error")
	} else if !strings.Contains(err.Error(), "lock") {
		t.Errorf("the error does not name the lock: %v", err)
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
		if host == ntfyHost && count(pages, "could not be recorded") != 1 {
			t.Errorf("the page on %s does not say it could not be recorded:\n%s", host, strings.Join(pages, "\n"))
		}
	}
	after, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("the record changed:\nbefore %s\nafter  %s", before, after)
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

// The unit-failure page's lock bound outlasts a healthy holder (one send of
// 30 seconds and one journal read), so ordinary contention never sends an
// unrecorded duplicate, and stays inside both the hook's and the firing's
// TimeoutStartSec, so a stalled holder never delays the page past either
// unit's stop. The Gateway's bound is its own.
func TestTheUnitFailureLockBoundOutlastsAHealthyHolderInsideBothUnits(t *testing.T) {
	if healthy := 30*time.Second + unitCommandTimeout; unitLockWait <= healthy {
		t.Errorf("unitLockWait is %s, want longer than a healthy holder's %s", unitLockWait, healthy)
	}
	for _, path := range []string{hookUnitPath, reporterUnitPath} {
		values := directive(t, path, "[Service]", "TimeoutStartSec")
		if len(values) != 1 {
			t.Fatalf("%s: TimeoutStartSec = %v", path, values)
		}
		timeout, err := time.ParseDuration(strings.TrimSuffix(values[0], "in"))
		if err != nil {
			t.Fatalf("%s: TimeoutStartSec=%s: %v", path, values[0], err)
		}
		if unitLockWait >= timeout {
			t.Errorf("%s: unitLockWait %s is not inside TimeoutStartSec %s", path, unitLockWait, timeout)
		}
	}
	if gatewayBookkeepingWait != 10*time.Second {
		t.Errorf("the Gateway's bound changed to %s", gatewayBookkeepingWait)
	}
}
