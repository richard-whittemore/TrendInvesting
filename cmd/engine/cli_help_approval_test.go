package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// flagHelp returns the usage text the engine prints for one flag, from the
// line naming it to the line naming the next flag.
func flagHelp(t *testing.T, name string) string {
	t.Helper()
	var out bytes.Buffer
	err := parseAndRunWithBuild(context.Background(), []string{"-h"}, &out, "test-build")
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("engine -h = %v, want flag.ErrHelp", err)
	}
	for _, block := range strings.Split(out.String(), "\n  -") {
		if strings.HasPrefix(block, name+" ") || strings.HasPrefix(block, name+"\n") {
			return strings.Join(strings.Fields(block), " ")
		}
	}
	t.Fatalf("engine -h prints no -%s flag:\n%s", name, out.String())
	return ""
}

// TestTheApprovalHelpStatesTheCutShortResume: -approval is refused with a
// -resume of a log whose start is complete, but the latest run, crashed with
// its configuration its only committed record (an empty log or an abandoned
// resume is refused, checkResumesLatest), resumes with the approval its
// start was given, and
// a first paper or live run needs the first run's approval, as does a dry
// run the IBKR adapter feeds, which halts on its first reading without the
// starting book (ADR 0027, the restart model; docs/manual/restart.md,
// "Resuming after a crash"; docs/runbooks/first-dry-run-day.md, step 2).
// The help states these, and never that -approval is never given with
// -resume.
func TestTheApprovalHelpStatesTheCutShortResume(t *testing.T) {
	approval := flagHelp(t, "approval")
	if strings.Contains(approval, "never with -resume") {
		t.Errorf("-approval help = %q, which says it is never given with -resume", approval)
	}
	for _, want := range []string{"the latest run, crashed with its configuration its only committed record before its approval was recorded", "operator approve -first-run", "paper or live", "a dry run the IBKR adapter feeds"} {
		if !strings.Contains(approval, want) {
			t.Errorf("-approval help = %q, want it to say %q", approval, want)
		}
	}
	if want := "required then if an earlier run precedes it or the run is paper or live; a dry run the IBKR adapter feeds needs it too, or halts on its first reading"; !strings.Contains(approval, want) {
		t.Errorf("-approval help = %q, want the cut-short resume to say %q", approval, want)
	}
	if resume := flagHelp(t, "resume"); !strings.Contains(resume, "the latest run, crashed with its configuration its only committed record before its approval was recorded") {
		t.Errorf("-resume help = %q, want it to name the cut-short resume that takes -approval", resume)
	}
}

// emptyLogAlone returns a directory holding one empty log, an abandoned
// start with no earlier run beside it, and the options of a resume of it.
func emptyLogAlone(t *testing.T) (string, options) {
	t.Helper()
	first, _ := firstBoostRun(t, t.TempDir())
	dir := t.TempDir()
	empty := committedPrefix(t, first.logPath, dir, "run-1.log", 0, time.Now())
	resumed := boostOptions(t, dir)
	resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	resumed.resumePath = empty
	return dir, resumed
}

// TestAResumeOfAnEmptyFirstLogGivesTheModesApprovalStep: a resume of an
// empty log beside no earlier run is refused with the step to start the
// first run again. A paper or live first run decides nothing until the
// owner's first-run approval states its starting book (ADR 0019 and ADR
// 0027, amended 2026-10-18; docs/runbooks/first-paper-order.md), so the step
// never says it needs no approval. The engine starts a first dry run without
// one, but a dry run the IBKR adapter feeds halts on its first reading
// without the starting book (docs/runbooks/first-dry-run-day.md, step 2), so
// the dry-run step says so and never that it needs none.
func TestAResumeOfAnEmptyFirstLogGivesTheModesApprovalStep(t *testing.T) {
	t.Run("paper", func(t *testing.T) {
		dir, paper := emptyLogAlone(t)
		paper.mode, paper.configPath = modePaper, writeBoostConfiguration(t, dir, modePaper, "DU1234567")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := run(ctx, paper, io.Discard)
		cancel()
		requiresFirstRunApproval(t, modePaper, err)
	})
	t.Run("live", func(t *testing.T) {
		// A live run is refused before its approval is read
		// (checkSendingGate), so the step is checked where it is built.
		_, live := emptyLogAlone(t)
		live.mode = modeLive
		requiresFirstRunApproval(t, modeLive, checkResumesLatest(live))
	})
	t.Run("dry-run", func(t *testing.T) {
		_, dry := emptyLogAlone(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := run(ctx, dry, io.Discard)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "holds no committed record") {
			t.Fatalf("a dry-run resume of an empty first log: run() = %v, want its refusal", err)
		}
		for _, wrong := range []string{"needs no approval", "only a dry run starts without an approval"} {
			if strings.Contains(err.Error(), wrong) {
				t.Errorf("a dry-run resume of an empty first log: %v, which says the dry run needs no approval", err)
			}
		}
		// An IRA's first run is approved with -strategy momentum (the
		// IRA's step I-2), for checkApprovalFor refuses Boost's approval
		// for a Momentum run.
		for _, want := range []string{"the IBKR adapter feeds", "operator approve -first-run", "docs/runbooks/first-dry-run-day.md", "step 2", "with -strategy momentum for an IRA", "step I-2"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("a dry-run resume of an empty first log: %v, want it to say %q", err, want)
			}
		}
	})
}

func requiresFirstRunApproval(t *testing.T, mode string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "holds no committed record") {
		t.Fatalf("a %s resume of an empty first log: %v, want its refusal", mode, err)
	}
	if strings.Contains(err.Error(), "needs no approval") {
		t.Errorf("a %s resume of an empty first log: %v, which waives the first run's approval", mode, err)
	}
	for _, want := range []string{"operator approve -first-run", "docs/runbooks/first-paper-order.md", "-mode " + mode} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("a %s resume of an empty first log: %v, want it to say %q", mode, err, want)
		}
	}
}
