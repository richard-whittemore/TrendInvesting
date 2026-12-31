package main

import (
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
	got := unitReason(systemd.journalctl(), unit, secondRun, nil)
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
	got := unitReason(systemd.journalctl(), unit, secondRun, nil)
	if !strings.Contains(got, "Failed to load environment files") {
		t.Errorf("a refused start is not explained by systemd's line: %q", got)
	}
	if *pauses != 0 || ownReads(systemd) != 1 {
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
	got := unitReason(systemd.journalctl(), unit, secondRun, nil)
	if !strings.Contains(got, "Failed with result 'exit-code'") {
		t.Errorf("the page lost systemd's line: %q", got)
	}
	if *pauses == 0 || time.Duration(*pauses)*unitReasonPause > unitReasonWait {
		t.Errorf("the wait for own lines is not bounded: %d pauses of %v", *pauses, unitReasonPause)
	}
	if ownReads(systemd) != *pauses+1 {
		t.Errorf("want one own read per pause plus the first: %d reads, %d pauses", ownReads(systemd), *pauses)
	}
}

func TestUnitReasonUnreadableJournal(t *testing.T) {
	systemd := newStandInSystemd(t)
	lateJournal(t, systemd, "", 0)
	_ = os.Remove(systemd.journalctl())
	got := unitReason(systemd.journalctl(), "ti-engine@boost.service", secondRun, nil)
	if got != "(the unit's journal could not be read)" {
		t.Errorf("an unreadable journal gives %q", got)
	}
}
