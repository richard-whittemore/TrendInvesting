package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A run's own stderr can reach the journal after systemd's "Failed with
// result" line and after the hook first reads it; the reason still names the
// run's own line once it lands, within a bounded wait, and otherwise
// systemd's (docs/manual/server.md, "A failed unit").

// lateJournal makes the stand-in journalctl answer the run's own lines only
// from the after-th pause on, and counts the pauses and the reads of them.
func lateJournal(t *testing.T, systemd standInSystemd, line string, after int) *int {
	t.Helper()
	pauses := 0
	clock := time.Unix(0, 0)
	prevSleep, prevNow := unitReasonSleep, unitReasonNow
	t.Cleanup(func() { unitReasonSleep, unitReasonNow = prevSleep, prevNow })
	unitReasonNow = func() time.Time { return clock }
	unitReasonSleep = func(d time.Duration) {
		pauses++
		clock = clock.Add(d)
		if after > 0 && pauses == after {
			_ = os.WriteFile(filepath.Join(systemd.dir, "own-"+systemd.current()), []byte(line+"\n"), 0o600)
		}
	}
	return &pauses
}

// hookReason is the reason as the hook reads it: the run's own lines are
// settled first, outside the record's lock, then read once under it.
func hookReason(journalctl, unit, invocation string) string {
	settleOwnLines(journalctl, unit, invocation)
	return unitReason(journalctl, unit, invocation, nil)
}

func ownReads(systemd standInSystemd) int {
	return strings.Count(systemd.calls(), "_SYSTEMD_INVOCATION_ID=")
}

func TestUnitReasonWaitsForTheRunsOwnLateLine(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Main process exited, code=exited, status=1/FAILURE",
		unit+": Failed with result 'exit-code'.",
	)
	lateJournal(t, systemd, "marker-I", 2)
	got := hookReason(systemd.journalctl(), unit, secondRun)
	if !strings.Contains(got, "marker-I") || strings.Contains(got, "Failed with result") {
		t.Errorf("the reason is not the run's own late line: %q\njournalctl %s", got, systemd.calls())
	}
}

func TestUnitReasonRefusedStartReadsOnce(t *testing.T) {
	const unit = "ti-engine@boost.service"
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Failed to load environment files: No such file or directory",
		unit+": Failed with result 'resources'.",
	)
	pauses := lateJournal(t, systemd, "", 0)
	got := hookReason(systemd.journalctl(), unit, secondRun)
	if !strings.Contains(got, "Failed to load environment files") {
		t.Errorf("a refused start is not explained by systemd's line: %q", got)
	}
	if *pauses != 0 || ownReads(systemd) != 2 {
		t.Errorf("a refused start waited for own lines: %d pauses, %d reads", *pauses, ownReads(systemd))
	}
}

func TestUnitReasonRunThatNeverWritesFallsBackBounded(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Main process exited, code=exited, status=1/FAILURE",
		unit+": Failed with result 'exit-code'.",
	)
	pauses := lateJournal(t, systemd, "", 0)
	got := hookReason(systemd.journalctl(), unit, secondRun)
	if !strings.Contains(got, "Failed with result 'exit-code'") {
		t.Errorf("the page lost systemd's line: %q", got)
	}
	if *pauses == 0 || time.Duration(*pauses)*unitReasonPause > unitReasonWait {
		t.Errorf("the wait for own lines is not bounded: %d pauses of %v", *pauses, unitReasonPause)
	}
	if ownReads(systemd) != *pauses+2 {
		t.Errorf("want one own read per pause, the first and the reason's: %d reads, %d pauses", ownReads(systemd), *pauses)
	}
}

func TestUnitReasonUnreadableJournal(t *testing.T) {
	systemd := newStandInSystemd(t)
	lateJournal(t, systemd, "", 0)
	_ = os.Remove(systemd.journalctl())
	got := hookReason(systemd.journalctl(), "ti-engine@boost.service", secondRun)
	if got != "(the unit's journal could not be read)" {
		t.Errorf("an unreadable journal gives %q", got)
	}
}

// A run that had already logged an earlier line and whose final line lands
// late is explained by the final line: the wait goes on while the run's own
// last line keeps changing.
func TestUnitReasonWaitsWhileTheRunsOwnLineChanges(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Main process exited, code=exited, status=1/FAILURE",
		unit+": Failed with result 'exit-code'.",
	)
	_ = os.WriteFile(filepath.Join(systemd.dir, "own-"+systemd.current()), []byte("marker-early\n"), 0o600)
	lateJournal(t, systemd, "marker-final", 1)
	got := hookReason(systemd.journalctl(), unit, secondRun)
	if !strings.Contains(got, "marker-final") {
		t.Errorf("the reason is an older line of the run, not its late final one: %q", got)
	}
}

// A final line that lands more than one pause after an earlier line is still
// waited for: the run's own last line counts as settled only once it has
// stayed the same for unitReasonQuiet, within the same bounded wait.
func TestUnitReasonWaitsForAFinalLineSeveralPausesLate(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	for _, after := range []int{2, 3, 4} {
		systemd := newStandInSystemd(t)
		systemd.invoke(secondRun)
		systemd.systemdSays(
			unit+": Main process exited, code=exited, status=1/FAILURE",
			unit+": Failed with result 'exit-code'.",
		)
		_ = os.WriteFile(filepath.Join(systemd.dir, "own-"+systemd.current()), []byte("marker-early\n"), 0o600)
		lateJournal(t, systemd, "marker-final", after)
		if got := hookReason(systemd.journalctl(), unit, secondRun); !strings.Contains(got, "marker-final") {
			t.Errorf("final line at pause %d: the reason is an older line of the run: %q", after, got)
		}
	}
}

// A run whose own last line stays the same ends the wait once it has been
// quiet for unitReasonQuiet, not at the end of unitReasonWait.
func TestUnitReasonSettledLineEndsTheWaitAfterTheQuietPeriod(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Main process exited, code=exited, status=1/FAILURE",
		unit+": Failed with result 'exit-code'.",
	)
	_ = os.WriteFile(filepath.Join(systemd.dir, "own-"+systemd.current()), []byte("marker-only\n"), 0o600)
	pauses := lateJournal(t, systemd, "", 0)
	got := hookReason(systemd.journalctl(), unit, secondRun)
	if !strings.Contains(got, "marker-only") {
		t.Errorf("the reason is not the run's own line: %q", got)
	}
	if want := int(unitReasonQuiet / unitReasonPause); *pauses != want {
		t.Errorf("a settled line waited %d pauses, want %d (unitReasonQuiet)", *pauses, want)
	}
}

// A re-read that fails ends the wait after its one pause; the page is then
// explained by systemd's line.
func TestUnitReasonFailedReReadEndsTheWait(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Main process exited, code=exited, status=1/FAILURE",
		unit+": Failed with result 'exit-code'.",
	)
	pauses := lateJournal(t, systemd, "", 0)
	stub := systemd.journalctl()
	sleep := unitReasonSleep
	unitReasonSleep = func(d time.Duration) {
		sleep(d)
		_ = os.Chmod(stub, 0o600)
	}
	settleOwnLines(stub, unit, secondRun)
	_ = os.Chmod(stub, 0o700)
	if *pauses != 1 {
		t.Errorf("a failed re-read did not end the wait: %d pauses", *pauses)
	}
	if got := unitReason(stub, unit, secondRun, nil); !strings.Contains(got, "Failed with result 'exit-code'") {
		t.Errorf("the page lost systemd's line: %q", got)
	}
}

// The wait for the run's own lines happens before the hook takes the
// record's lock, so the lock covers only the record and the sends, and
// several units failing together do not push later hooks past
// unitLockWait (docs/manual/server.md, "A failed unit").
func TestTheHookWaitsForOwnLinesBeforeTheLock(t *testing.T) {
	systemd := newStandInSystemd(t)
	systemd.invoke(firstRun)
	systemd.systemdSays(
		lockUnit+": Main process exited, code=exited, status=1/FAILURE",
		lockUnit+": Failed with result 'exit-code'.",
	)
	pauses := lateJournal(t, systemd, "marker-L", 2)
	locked := false
	prevNow := unitLockNow
	t.Cleanup(func() { unitLockNow = prevNow })
	unitLockNow = func() time.Time { locked = true; return prevNow() }
	sleep := unitReasonSleep
	underLock := 0
	unitReasonSleep = func(d time.Duration) {
		if locked {
			underLock++
		}
		sleep(d)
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
	_ = notifyUnitFailed([]string{"-state", filepath.Join(dir, "unit-failures.json"), "-channel", "ntfy,pushover", "-maintenance", filepath.Join(dir, "maintenance.json"), "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), lockUnit}, get, func() time.Time { return lockSaturday }, io.Discard, &http.Client{Transport: r})
	if *pauses == 0 || underLock != 0 {
		t.Errorf("the hook waited for own lines under the record's lock: %d pauses, %d under it", *pauses, underLock)
	}
	if !locked {
		t.Errorf("the hook never took the record's lock")
	}
}
