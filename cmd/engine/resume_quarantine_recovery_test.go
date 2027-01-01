package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// recoveryAfterRefusal is the state directory after a -resume of A was
// refused beside B, a set-aside log that continued A: A crashed in the
// root, B in quarantine/, A's mtime an hour back so a later run is the
// latest. It returns the directory's setAside.
func recoveryAfterRefusal(t *testing.T, strategy string) *setAside {
	t.Helper()
	s := newSetAside(t, strategy)
	a := filepath.Join(s.dir, "run-1.log")
	s.at(t, s.groups/2, a, time.Now().Add(-time.Hour))
	s.crashed(t, s.groups, s.quarantine(t, "run-2.log"))
	refusedResume(t, s.resume(t, modeDryRun), []string{continuedText}, nil)
	return s
}

// moveQuarantineOut moves every entry of s's quarantine/, unchanged, to an
// evidence folder outside the state directory (docs/manual/restart.md, "A
// log set aside in quarantine").
func moveQuarantineOut(t *testing.T, s *setAside) {
	t.Helper()
	q := filepath.Join(s.dir, "quarantine")
	entries, err := os.ReadDir(q)
	if err != nil {
		t.Fatal(err)
	}
	evidence := t.TempDir()
	for _, e := range entries {
		if err := os.Rename(filepath.Join(q, e.Name()), filepath.Join(evidence, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

// recoveryFreshRun is the named recovery's fresh run F, run-3.log, with
// -approval naming A as operator approve -log A proposes it from A's end
// state (docs/runbooks/durable-log.md, "An unrecoverable log", step 3). It
// starts, decides nothing and stops; it returns F's options.
func recoveryFreshRun(t *testing.T, s *setAside) options {
	t.Helper()
	a := recoverFile(t, filepath.Join(s.dir, "run-1.log"))
	var opts options
	var account string
	if s.strategy == "momentum" {
		opts = momentumOptions(t, s.dir)
		opts.asOf = "2025-02-03T21:00:00Z"
		account = boostConfiguration(t, momentumConfigPath).AccountID
	} else {
		opts = boostOptions(t, s.dir)
		opts.asOf = laterAsOf
		account = boostConfiguration(t, boostConfigPath).AccountID
	}
	end, err := restart.ReadEndState(a.Entries, account, "run-1.log")
	if err != nil {
		t.Fatal(err)
	}
	approval, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: account, PreviousLog: "run-1.log", PreviousLogFinalHash: a.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 3, 13, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	opts.approvalPath = writeJSON(t, "recovery-approval.json", approval)
	opts.logPath, opts.outPath = filepath.Join(s.dir, "run-3.log"), filepath.Join(s.dir, "run-3.journal")
	if err := startEngine(t, opts)(); err != nil {
		t.Fatalf("the recovery's fresh run: %v", err)
	}
	return opts
}

// crashFreshRun rewrites F's log without its clean stop's mark, as a crash
// leaves it, and returns -resume of F with a new -log beside it.
func crashFreshRun(t *testing.T, f options) options {
	t.Helper()
	rec := recoverFile(t, f.logPath)
	moveTo(t, rewriteLog(t, "run-3.log", rec, rec.Header, nil, nil), f.logPath)
	if got := recoverFile(t, f.logPath); got.Stopped {
		t.Fatal("setup: the crashed fresh run still ends in a clean stop's mark")
	}
	opts := f
	opts.approvalPath = ""
	opts.resumePath = f.logPath
	opts.logPath, opts.outPath = filepath.Join(filepath.Dir(f.logPath), "run-4.log"), filepath.Join(filepath.Dir(f.logPath), "run-4.journal")
	return opts
}

// After a -resume of A is refused beside a set-aside continuation, the named
// recovery goes on for both strategies, since the check is resume-only:
// every quarantine entry moved to an evidence folder, a fresh run F approved from A, and a later -resume of a crashed F
// (ADR 0027, "An unrecoverable log is set aside", note of 2026-12-26).
func TestTheRecoveryFreshRunAndItsResumeGoOnOnceQuarantineIsEmptied(t *testing.T) {
	for _, strategy := range []string{"momentum", "boost"} {
		t.Run(strategy, func(t *testing.T) {
			s := recoveryAfterRefusal(t, strategy)
			moveQuarantineOut(t, s)
			resume := crashFreshRun(t, recoveryFreshRun(t, s))
			if err := startEngine(t, resume)(); err != nil {
				t.Fatalf("-resume of the recovery's crashed fresh run: %v", err)
			}
		})
	}
}

// For an IRA the recovery's fresh run is not checked against the
// quarantine folder, so it goes on with B still there; the refusal of a
// -resume of A never blocks it (docs/manual/restart.md, "Resuming after a
// crash").
func TestAnIRARecoveryFreshRunGoesOnBesideTheSetAsideContinuation(t *testing.T) {
	s := recoveryAfterRefusal(t, "momentum")
	recoveryFreshRun(t, s)
}

// With B, A's set-aside continuation, left in quarantine/, a
// -resume of the IRA recovery's crashed fresh run F is refused: B is
// another start than F's, so it is not shown to hold nothing beyond F, and
// the refusal says to move every entry out before the resume (ADR 0027,
// "An unrecoverable log is set aside", note of 2026-12-26; fail closed,
// AGENTS.md).
func TestAnIRAResumeOfTheRecoveryFreshRunIsRefusedWhileTheSetAsideContinuationStays(t *testing.T) {
	s := recoveryAfterRefusal(t, "momentum")
	resume := crashFreshRun(t, recoveryFreshRun(t, s))
	refusedResume(t, resume, []string{
		unprovenText, filepath.Join(s.dir, "quarantine", "run-2.log"), "a log of another start", "no IRA resume goes on",
		`: move every entry in quarantine, unchanged, to an evidence folder outside the state directory (docs/manual/restart.md, "A log set aside in quarantine"), then start a fresh run from a reconciled baseline`,
		"an entry left there gets that run's own crash resume refused too.",
		"move every entry to an evidence folder outside the state directory",
	}, []string{continuedText})
}

// modeSetAside is newSetAside's state directory for a run of strategy in
// mode: dry-run is newSetAside's own; paper is an approved first run on a
// paper account, its configuration kept outside the state directory. It
// returns the directory and the configuration a resume of it names.
func modeSetAside(t *testing.T, strategy, mode string) (s *setAside, configPath string) {
	t.Helper()
	if mode == modeDryRun {
		s = newSetAside(t, strategy)
		if strategy == "momentum" {
			return s, momentumConfigPath
		}
		return s, boostConfigPath
	}
	src := t.TempDir()
	var opts options
	if strategy == "momentum" {
		var cfg event.TargetWeightConfigurationPayload
		opts, cfg = paperMomentumOptions(t, src)
		stop := startEngine(t, opts)
		feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
		for _, in := range readMonth(t, momentumMonthPath) {
			feed.send(in)
		}
		_ = feed.client.Close()
		if err := stop(); err != nil {
			t.Fatalf("the synthetic paper IRA run: %v", err)
		}
	} else {
		var cfg event.TargetWeightConfigurationPayload
		opts, cfg = paperBoostOptions(t, t.TempDir())
		opts.logPath, opts.outPath = filepath.Join(src, "run.log"), filepath.Join(src, "run.journal")
		stop := startEngine(t, opts)
		feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
		feed.sessions(0, 3)
		_ = feed.client.Close()
		if err := stop(); err != nil {
			t.Fatalf("the synthetic paper Boost run: %v", err)
		}
	}
	s = &setAside{dir: t.TempDir(), stopped: opts.logPath, full: recoverFile(t, opts.logPath), strategy: strategy}
	for _, e := range s.full.Entries {
		if e.Kind == journal.KindInput {
			s.groups++
		}
	}
	if s.groups < 4 {
		t.Fatalf("the synthetic paper run commits %d groups, want at least 4", s.groups)
	}
	return s, opts.configPath
}

// Dry-run and paper apply the same rule. A -resume of A beside a set-aside
// continuation is refused as one for both strategies, and beside a set-aside
// fresh run that followed A an IRA resume is
// refused as unproven while a Boost resume keeps its presence refusal
// (ADR 0027, "An unrecoverable log is set aside", note of 2026-12-26).
func TestTheSetAsideRefusalIsTheSameInDryRunAndPaper(t *testing.T) {
	for _, mode := range []string{modeDryRun, modePaper} {
		for _, strategy := range []string{"momentum", "boost"} {
			t.Run(mode+"/"+strategy, func(t *testing.T) {
				s, configPath := modeSetAside(t, strategy, mode)
				resume := func(t *testing.T) options {
					opts := s.resume(t, mode)
					opts.configPath = configPath
					return opts
				}
				s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
				t.Run("continuation", func(t *testing.T) {
					q := s.quarantine(t, "run-2.log")
					s.crashed(t, s.groups, q)
					t.Cleanup(func() { _ = os.Remove(q) })
					refusedResume(t, resume(t), []string{continuedText, q, "Stop for a person", "never resume it"}, []string{presenceText})
				})
				t.Run("a fresh run that followed it", func(t *testing.T) {
					q := s.quarantine(t, "g.log")
					moveTo(t, rewriteLog(t, "g.log", s.full, underRules(t, s.full.Header, "1.47.0"), nil, nil), q)
					t.Cleanup(func() { _ = os.Remove(q) })
					if strategy == "boost" {
						refusedResume(t, resume(t), []string{presenceText, `"g.log"`}, []string{continuedText})
						return
					}
					refusedResume(t, resume(t), []string{unprovenText, q, "a log of another start", "no IRA resume goes on"}, []string{continuedText})
				})
			})
		}
	}
}

// -mode live is refused by the sending gate before any log is
// read, so the set-aside check has no mode branch of its own: beside a
// set-aside continuation a live -resume says only the gate's refusal and
// writes nothing (AGENTS.md rule 5).
func TestALiveResumeIsRefusedByTheSendingGateBeforeTheSetAsideCheck(t *testing.T) {
	s := newSetAside(t, "boost")
	s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
	s.crashed(t, s.groups, s.quarantine(t, "run-2.log"))
	opts := s.resume(t, modeLive)
	opts.configPath = writeBoostConfiguration(t, t.TempDir(), modeLive, "U1234567")
	refusedResume(t, opts, []string{"-mode live is refused until the limited-live gate"}, []string{continuedText, presenceText, unprovenText})
}
