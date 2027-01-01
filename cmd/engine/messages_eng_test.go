package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// A refusal while an abandoned decision still runs forbids a resume and
// directs the operator to the stop sentence first, never to a fresh run
// first (docs/manual/restart.md, "The stop sentence" and ADR 0027).
func TestRefusedDuringDecisionDirectsOperatorToStopSentenceFirst(t *testing.T) {
	requireBriefText(t, errRefusedDuringDecision,
		"follow the stop sentence (docs/manual/restart.md) first",
		"never resume this run")
	if strings.Contains(errRefusedDuringDecision.Error(), "start a fresh run") {
		t.Errorf("refusal directs the operator to start a fresh run: %v", errRefusedDuringDecision)
	}
}

// A refusal arriving after the abandoned decision has poisoned the guard
// takes the deadline cause. That cause must direct the operator to the stop
// sentence first and forbid a resume (docs/manual/restart.md, "The stop
// sentence" and ADR 0027).
func TestDeadlinePassedCauseDirectsOperatorToStopSentenceFirst(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		cancel()
		return nil, nil
	}))
	decide := newDecider(guard, engine, recorder, "stub/1.0.0+test", "sha256:stub", nil)

	_, err := decide(ctx, stubInput(t, "first"))

	if !errors.Is(err, context.Canceled) {
		t.Errorf("deadline cause does not wrap the context's error: %v", err)
	}
	guard.beforeRefusal(errors.New(duplicateFrameReason))
	for _, cause := range []error{err, guard.failure()} {
		requireBriefText(t, cause,
			"this decision's deadline passed while it was still running",
			"follow the stop sentence (docs/manual/restart.md) first",
			"never resume this run",
			"no further decisions will be made")
		if cause != nil && strings.Contains(cause.Error(), "start a fresh run") {
			t.Errorf("deadline cause directs the operator to start a fresh run: %v", cause)
		}
	}
}

// Only a crash permits a resume, even when another error preceded the
// missing journal (ADR 0027, amended 2026-10-17 and 2026-12-15).
func TestMissingJournalNamesTheDurableLogAndRecovery(t *testing.T) {
	earlier := errors.New(`engine: input "a" of type "bar" names source "foreign"`)
	cause := errors.New("disk full")
	err := errors.Join(earlier, journalWriteFailure(false, "runs/example.log", cause))
	if !errors.Is(err, cause) {
		t.Fatalf("missing journal write failure in %v", err)
	}
	requireBriefText(t, err, earlier.Error()+"\nengine: the journal was not written; the durable log runs/example.log holds the decisions committed before the failure",
		"Follow the stop sentence (docs/manual/restart.md) first",
		"Fix the cause (often a full disk) and recover the log to see where it ends",
		"The engine reports this only after it stops serving, never after a crash",
		"Whatever error came before, never resume this run",
		"Once all stop conditions are resolved, the next start is a fresh run with the owner's approval (ADR 0027")
	rest := strings.Replace(err.Error(), "never resume this run", "", 1)
	for _, offer := range []string{"resume", "treat it as a crash", "follow docs/manual/engine.md"} {
		if strings.Contains(strings.ToLower(rest), offer) {
			t.Fatalf("the message offers a resume (%q): %v", offer, err)
		}
	}
}

// A directory flush failure cannot clear an earlier recording failure
// (docs/manual/restart.md, "The stop sentence").
func TestUnflushedJournalStopsForEarlierError(t *testing.T) {
	earlier := errors.New("engine: recording failed, so the run stops; recover the log to see where it ends")
	cause := errors.New("directory flush failed")
	err := errors.Join(earlier, journalWriteFailure(true, "runs/example.log", cause))
	requireBriefText(t, err, earlier.Error()+"\nengine: the journal was written, but its name is not yet durable",
		"Follow the stop sentence (docs/manual/restart.md) first",
		"If any earlier error was reported, stop for a person and do not approve a fresh run until it is resolved")
	requireNoJournalResume(t, err)
}

// Alone, the unflushed-journal stop still leaves the durable log unmarked, so
// the message refuses a resume and names the owner-approved fresh run
// (ADR 0027, amended 2026-10-17 and 2026-12-15).
func TestUnflushedJournalAloneRefusesAResume(t *testing.T) {
	err := journalWriteFailure(true, "runs/example.log", errors.New("directory flush failed"))
	requireBriefText(t, err, "engine: the journal was written, but its name is not yet durable",
		"the next start is a fresh run with the owner's approval")
	requireNoJournalResume(t, err)
}

// requireNoJournalResume requires "never resume this run" and no other
// mention of a resume in any form ("resum" covers resuming, resumable): an unflushed journal leaves the log unmarked, and only
// a crash is resumed (ADR 0027, amended 2026-12-15).
func requireNoJournalResume(t *testing.T, err error) {
	t.Helper()
	const warning = "never resume this run"
	if err == nil {
		t.Fatal("expected an unflushed-journal error")
	}
	message := strings.ToLower(err.Error())
	rest := strings.Replace(message, warning, "", 1)
	if rest == message || strings.Contains(rest, "resum") {
		t.Fatalf("want %q as the only mention of resume: %v", warning, err)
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
	const want = "name may not survive a power loss. Keep a copy in private server storage, never committed, even if journal-query verification fails"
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
