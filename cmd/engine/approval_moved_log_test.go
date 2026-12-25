package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestAFreshRunRefusesWhenTheApprovedCutShortLogLeavesTheFolder: an approved
// log holding its configuration only decided nothing, so the state in force
// is read from the runs older than it (ADR 0027, the restart model). If the
// folder stops listing the approved log while the engine checks the
// approval, which runs are older cannot be told, so the run refuses before
// creating its log or opening its socket (fail closed; docs/manual/restart.md,
// the refusal "is no longer among the runs").
func TestAFreshRunRefusesWhenTheApprovedCutShortLogLeavesTheFolder(t *testing.T) {
	dir := t.TempDir()
	first := boostOptions(t, dir)
	first.logPath, first.outPath = filepath.Join(dir, "run-1.log"), filepath.Join(dir, "run-1.journal")
	stop := startEngine(t, first)
	feed := newBoostFeed(t, first.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 3)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	latch, _ := lastLatch(t, recoverFile(t, first.logPath).Entries)
	cut := configurationOnlyLog(t, dir, "run-2.log", laterAsOf, time.Now().Add(time.Hour))
	cutHash := recoverFile(t, cut).FinalRecordHash

	fresh := boostOptions(t, dir)
	fresh.logPath, fresh.outPath = filepath.Join(dir, "run-3.log"), filepath.Join(dir, "run-3.journal")
	fresh.asOf = boostSession(4).Format(time.RFC3339)
	fresh.approvalPath = writeApproval(t, dir, "run-2.log", cutHash, latch)

	// The start opens the approved log once listing the folder and again
	// checking it against the approval; the second open moves it out of
	// the folder, as an operator moving it during the start would. The
	// open file stays readable, so the approval check itself passes.
	aside := filepath.Join(t.TempDir(), "run-2.log")
	opened, opens := openDurableLog, 0
	t.Cleanup(func() { openDurableLog = opened })
	openDurableLog = func(path string) (io.ReadCloser, error) {
		file, err := opened(path)
		if err != nil || path != cut {
			return file, err
		}
		opens++
		if opens == 2 {
			if err := os.Rename(cut, aside); err != nil {
				t.Errorf("move the approved log aside: %v", err)
			}
		}
		return file, err
	}

	want := "engine: -approval: run-2.log is no longer among the runs in " + dir + string(filepath.Separator) + "; check the log folder before approving again"
	refuse(t, "the approved log moved out of the folder", fresh, want)
	if opens < 2 {
		t.Fatalf("the approved log was opened %d time(s), never moved aside", opens)
	}
	if _, err := os.Stat(fresh.socketPath); !os.IsNotExist(err) {
		t.Errorf("the refused run opened its socket at %s (stat: %v)", fresh.socketPath, err)
	}
	logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0] != first.logPath {
		t.Errorf("the folder holds %v after the refusal, want only %s", logs, first.logPath)
	}
}
