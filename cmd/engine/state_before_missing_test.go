package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestStateBeforeRefusesANamedLogNoLongerInItsDirectory: the state still in
// force is read from the runs older than the approved cut-short log (ADR
// 0027, the restart model). When the directory no longer lists that log, the
// engine cannot tell which runs are older, so it refuses rather than read no
// older state (fail closed).
func TestStateBeforeRefusesANamedLogNoLongerInItsDirectory(t *testing.T) {
	dir := t.TempDir()
	craftedLog(t, filepath.Join(dir, "state.log"), previousBoost(t, modePaper, "DU1234567", 0))
	opts := options{logPath: filepath.Join(dir, "run.log"), mode: modePaper}
	_, _, err := stateBefore(opts, "gone.log", journal.Recovery{})
	if err == nil || !strings.Contains(err.Error(), "gone.log") {
		t.Fatalf("stateBefore = %v, want a refusal naming gone.log", err)
	}
}
