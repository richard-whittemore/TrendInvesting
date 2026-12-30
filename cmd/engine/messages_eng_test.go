package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A missing journal proves neither a crash nor where recording ended
// (ADR 0027, amended 2026-10-17; docs/manual/restart.md, the stop sentence).
func TestMissingJournalNamesTheDurableLogAndRecovery(t *testing.T) {
	cause := errors.New("disk full")
	err := journalWriteFailure(false, "runs/example.log", cause)
	if !errors.Is(err, cause) {
		t.Fatalf("missing journal write failure in %v", err)
	}
	requireBriefText(t, err, "engine: the journal was not written; the durable log runs/example.log holds the decisions committed before the failure",
		"Read the stop sentence (docs/manual/restart.md) first",
		"Fix the cause (often a full disk) and recover the log to see where it ends",
		"Follow docs/manual/engine.md for any earlier failure or adapter timeout",
		"A deliberate stop (SIGTERM or normal reboot) requires a fresh approved run",
		"Resume only if you independently confirm a resumable crash")
	if strings.Contains(err.Error(), "treat it as a crash") {
		t.Fatalf("the message advises a resume on its own: %v", err)
	}
}

// A failed directory flush leaves the journal installed (ADR 0018).
// Real IRA journals must stay private (docs/manual/glide-path.md).
func TestUnflushedJournalGivesPreservationSteps(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions cannot force a flush failure here")
	}
	dir := t.TempDir()
	startCheck(t, os.Chmod(dir, 0o300))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if file, err := os.Open(dir); err == nil {
		_ = file.Close()
		t.Skip("this user can read the directory despite its permissions")
	}
	installed, err := writeJournal(filepath.Join(dir, "run.journal"), func(w io.Writer) error {
		_, err := io.WriteString(w, "record\n")
		return err
	})
	if !installed {
		t.Fatalf("journal was not installed: %v", err)
	}
	const want = "name may not survive a power loss; keep the journal in private server storage and check it reads with journal-query"
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "commit it") {
		t.Fatalf("writeJournal = %v, want %q", err, want)
	}
}

// Only an approval after an earlier run names a previous log (ADR 0027).
func TestApprovalReportDistinguishesFirstAndFreshRuns(t *testing.T) {
	for _, tc := range []struct{ variant, want string }{
		{"empty", "recorded the owner's approval of the account's first run at sequence 2; the adapter's first input carries sequence 3"},
		{"latched", "recorded the owner's approval of a fresh run after run.log at sequence 2; the adapter's first input carries sequence 3"},
	} {
		t.Run(tc.variant, func(t *testing.T) {
			opts := firstFixture(t, "boost", tc.variant).isolated(t)
			// Capture the approval and stop before the listener opens.
			var line string
			out := shadowWriteFunc(func(p []byte) (int, error) {
				line = string(p)
				return 0, io.ErrClosedPipe
			})
			if err := run(t.Context(), opts, out); !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("expected to stop at the approval report, got %v", err)
			}
			if line != tc.want+"\n" {
				t.Errorf("approval report = %q, want %q", line, tc.want)
			}
		})
	}
}
