package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// foldsCase reports whether dir's file system folds letter case: it creates
// a probe name in dir, stats the probe in another case, and removes the
// probe again before the caller makes its logs. Any answer but "exists" or
// "does not exist" fails the test, so folding is never assumed.
func foldsCase(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "case-probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "CASE-PROBE"))
	if rmErr := os.Remove(probe); rmErr != nil {
		t.Fatal(rmErr)
	}
	switch {
	case err == nil:
		return true
	case errors.Is(err, fs.ErrNotExist):
		return false
	default:
		t.Fatalf("probe %s for case folding: %v", dir, err)
		return false
	}
}

// crashedThenResumed records a Boost run as dir/older, takes its clean
// stop's mark off, and resumes it as dir/newer. With more, the resume
// commits further inputs and is then left crashed too; without, it is
// stopped cleanly before any new input. The newer log is then modified
// strictly later than the older one, so it is the latest run (ADR 0027,
// the restart model).
func crashedThenResumed(t *testing.T, dir, older, newer string, more bool) {
	t.Helper()
	first, cfg := boostOptions(t, dir), boostConfiguration(t, boostConfigPath)
	first.logPath, first.outPath = filepath.Join(dir, older), filepath.Join(dir, older+".journal")
	stop := startEngine(t, first)
	feed := newBoostFeed(t, first.socketPath, cfg, "test-build", 2)
	feed.sessions(0, 3)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	asCrashed(t, first.logPath)

	resumed := boostOptions(t, dir)
	resumed.logPath, resumed.outPath = filepath.Join(dir, newer), filepath.Join(dir, newer+".journal")
	resumed.resumePath = first.logPath
	stop = startEngine(t, resumed)
	if more {
		after := newBoostFeed(t, resumed.socketPath, cfg, "test-build", feed.sequence)
		after.sessions(3, 4)
		_ = after.client.Close()
	}
	if err := stop(); err != nil {
		t.Fatalf("the resumed run: %v", err)
	}
	if more {
		asCrashed(t, resumed.logPath)
	}
	base := time.Now()
	for name, at := range map[string]time.Time{older: base.Add(-2 * time.Hour), newer: base.Add(-time.Hour)} {
		if err := os.Chtimes(filepath.Join(dir, name), at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// refusedLeavingNothing requires opts to be refused with every one of want,
// leaving neither its durable log nor its journal behind.
func refusedLeavingNothing(t *testing.T, opts options, want ...string) {
	t.Helper()
	got := refusal(t, opts)
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("refusal %q does not say %q", got, w)
		}
	}
	for _, path := range []string{opts.logPath, opts.outPath} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the refused start left %s behind (%v)", path, err)
		}
	}
}

// TestAResumeOfAnOlderLogWhoseNameFoldsToTheLatestIsRefused: the latest run
// is the log the case-sensitive listing names, so a -resume of an older log
// whose name matches it only with case folded is refused, naming the latest
// run, and the exact name still resumes (ADR 0027, the restart model). Two
// such logs can exist only where the file system keeps case apart.
func TestAResumeOfAnOlderLogWhoseNameFoldsToTheLatestIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, older, newer, resume string
		more                       bool
		want                       []string
	}{
		{"extended crash", "A.log", "a.log", "A.log", true, []string{`is "a.log"`, "resume that log"}},
		{"clean stop", "Run.log", "run.log", "Run.log", false, []string{`is "run.log"`, "stopped cleanly"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if foldsCase(t, dir) {
				t.Skip("the temp file system folds case, so two logs whose names differ only in case cannot both exist")
			}
			crashedThenResumed(t, dir, tc.older, tc.newer, tc.more)
			again := nextRun(t, dir, "3")
			again.resumePath = filepath.Join(dir, tc.resume)
			refusedLeavingNothing(t, again, tc.want...)
		})
	}
	t.Run("exact latest", func(t *testing.T) {
		dir := t.TempDir()
		if foldsCase(t, dir) {
			t.Skip("the temp file system folds case, so two logs whose names differ only in case cannot both exist")
		}
		crashedThenResumed(t, dir, "A.log", "a.log", true)
		again := nextRun(t, dir, "3")
		again.resumePath = filepath.Join(dir, "a.log")
		if err := startEngine(t, again)(); err != nil {
			t.Fatalf("a resume naming the latest run exactly: %v", err)
		}
	})
}

// TestAResumeSpelledInAnotherCaseIsRefusedNamingTheListedName: a -resume
// that names the only crashed log in another letter case is refused on
// either kind of file system, with the name as the listing spells it, so
// every resume carries the spelling the folder lists (ADR 0027, the restart
// model; docs/manual/restart.md).
func TestAResumeSpelledInAnotherCaseIsRefusedNamingTheListedName(t *testing.T) {
	dir := t.TempDir()
	first, cfg := boostOptions(t, dir), boostConfiguration(t, boostConfigPath)
	first.logPath, first.outPath = filepath.Join(dir, "Run.log"), filepath.Join(dir, "Run.journal")
	stop := startEngine(t, first)
	feed := newBoostFeed(t, first.socketPath, cfg, "test-build", 2)
	feed.sessions(0, 3)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	asCrashed(t, first.logPath)
	again := nextRun(t, dir, "2")
	again.resumePath = filepath.Join(dir, "run.log")
	refusedLeavingNothing(t, again, `is "Run.log"`, "resume that log")
}

// TestACutShortResumeSpelledExactlyStillResumesWithItsApproval: a fresh run
// cut short before its approval was recorded is resumed, named exactly as
// listed, with the approval naming the run before it (ADR 0027, the restart
// model; ADR 0026, point 5).
func TestACutShortResumeSpelledExactlyStillResumesWithItsApproval(t *testing.T) {
	dir := t.TempDir()
	_, log := firstBoostRun(t, dir)
	latch, _ := lastLatch(t, log.Entries)
	cut := configurationOnlyLog(t, dir, "Run-2.log", laterAsOf, time.Now().Add(time.Hour))
	resumed := nextRun(t, dir, "3")
	resumed.resumePath, resumed.asOf = cut, laterAsOf
	resumed.approvalPath = writeApproval(t, dir, "run-1.log", log.FinalRecordHash, latch)
	if err := startEngine(t, resumed)(); err != nil {
		t.Fatalf("the exact resume of the cut-short run: %v", err)
	}
}

// crashedBesideAbandoned records a Boost run as dir/latest and leaves it
// crashed, then installs dir/abandoned, modified later, as the first groups
// committed groups of it: with none, an abandoned start; with some, a resume
// of it abandoned partway (ADR 0027 §6). Neither is a run, so dir/latest is
// still the latest run (ADR 0027, the restart model).
func crashedBesideAbandoned(t *testing.T, dir, latest, abandoned string, groups int) {
	t.Helper()
	first, cfg := boostOptions(t, dir), boostConfiguration(t, boostConfigPath)
	first.logPath, first.outPath = filepath.Join(dir, latest), filepath.Join(dir, latest+".journal")
	stop := startEngine(t, first)
	feed := newBoostFeed(t, first.socketPath, cfg, "test-build", 2)
	feed.sessions(0, 3)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	asCrashed(t, first.logPath)
	committedPrefix(t, first.logPath, dir, abandoned, groups, time.Now().Add(time.Hour))
}

// TestTheExactLatestResumesBesideAnAbandonedLogNamedAlikeButForCase: the
// abandoned-start and abandoned-attempt refusals match -resume exactly, as
// the latest-run check does, so on a file system that keeps case apart a
// -resume naming the crashed latest run exactly is not refused for an
// abandoned log whose name differs from it only in case; that refusal's
// own step, to resume the latest run, would otherwise send the operator
// back to the same refusal (ADR 0027, the restart model;
// docs/manual/restart.md).
func TestTheExactLatestResumesBesideAnAbandonedLogNamedAlikeButForCase(t *testing.T) {
	for _, tc := range []struct {
		name   string
		groups int
	}{
		{"abandoned start", 0},
		{"abandoned attempt", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if foldsCase(t, dir) {
				t.Skip("the temp file system folds case, so two logs whose names differ only in case cannot both exist")
			}
			crashedBesideAbandoned(t, dir, "a.log", "A.log", tc.groups)
			again := nextRun(t, dir, "3")
			again.resumePath = filepath.Join(dir, "a.log")
			if err := startEngine(t, again)(); err != nil {
				t.Fatalf("a resume naming the latest run exactly beside the %s A.log: %v", tc.name, err)
			}
		})
	}
}

// TestAnAbandonedLogNamedExactlyIsStillRefusedWithItsOwnStep: beside a
// crashed latest run whose name differs only in case, a -resume naming the
// abandoned start or abandoned attempt exactly is still refused with the
// refusal for that log (ADR 0027, the restart model; ADR 0027 §6).
func TestAnAbandonedLogNamedExactlyIsStillRefusedWithItsOwnStep(t *testing.T) {
	for _, tc := range []struct {
		name   string
		groups int
		want   []string
	}{
		{"abandoned start", 0, []string{"holds no committed record", `naming the latest run, "a.log"`}},
		{"abandoned attempt", 3, []string{"a resume of a.log abandoned partway", `resume the latest run, "a.log"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if foldsCase(t, dir) {
				t.Skip("the temp file system folds case, so two logs whose names differ only in case cannot both exist")
			}
			crashedBesideAbandoned(t, dir, "a.log", "A.log", tc.groups)
			again := nextRun(t, dir, "3")
			again.resumePath = filepath.Join(dir, "A.log")
			refusedLeavingNothing(t, again, tc.want...)
		})
	}
}

// TestAWrongCaseSpellingOfAnAbandonedLogGetsTheLatestRunRefusal: a -resume
// spelling an abandoned start or abandoned attempt in another letter case
// matches no log exactly, so it falls through to the latest-run check,
// which is exact, and is refused there naming the latest run on either
// kind of file system: every spelling but the exact latest is refused
// (fail closed, ADR 0027, the restart model; docs/manual/restart.md).
func TestAWrongCaseSpellingOfAnAbandonedLogGetsTheLatestRunRefusal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		groups int
	}{
		{"abandoned start", 0},
		{"abandoned attempt", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			crashedBesideAbandoned(t, dir, "run-1.log", "run-2.log", tc.groups)
			again := nextRun(t, dir, "3")
			again.resumePath = filepath.Join(dir, "RUN-2.log")
			refusedLeavingNothing(t, again, `is "run-1.log"`, "resume that log")
			if got := refusal(t, again); strings.Contains(got, "holds no committed record") || strings.Contains(got, "abandoned partway") {
				t.Errorf("refusal %q gives the abandoned log's step for a spelling that matches it only with case folded", got)
			}
		})
	}
}

// TestAWrongCaseSpellingOfALoneAbandonedStartGetsTheFirstRunStep: beside
// only an abandoned start, a -resume spelling it in another letter case
// matches no log exactly and the directory holds no run, so the latest-run
// refusal says there is no run to resume and gives the first-run step the
// abandoned start's own refusal gives, never a latest run named "" (fail
// closed, ADR 0027, the restart model; ADR 0019; docs/manual/restart.md).
func TestAWrongCaseSpellingOfALoneAbandonedStartGetsTheFirstRunStep(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want []string
	}{
		{modeDryRun, []string{"operator approve -first-run", "docs/runbooks/first-dry-run-day.md"}},
		{modeLive, []string{"operator approve -first-run", "docs/runbooks/first-paper-order.md", "-mode " + modeLive}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir, opts := emptyLogAlone(t)
			opts.mode = tc.mode
			opts.resumePath = filepath.Join(dir, "RUN-1.log")
			err := checkResumesLatest(opts)
			if err == nil {
				t.Fatal("checkResumesLatest() = nil, want a refusal")
			}
			got := err.Error()
			for _, w := range append([]string{"holds no run to resume", "as the account's first run"}, tc.want...) {
				if !strings.Contains(got, w) {
					t.Errorf("refusal %q does not say %q", got, w)
				}
			}
			for _, wrong := range []string{`is ""`, "resume that log", "holds no committed record"} {
				if strings.Contains(got, wrong) {
					t.Errorf("refusal %q says %q", got, wrong)
				}
			}
		})
	}
}

// TestAResumeOfALogOutsideAnEmptyLogDirectoryIsNotGivenTheFirstRunStep: a
// -resume naming a run in another directory, while the directory of -log
// holds no run, is refused with the step to pass -log in the folder of the
// run being resumed, never the first-run step: a resume continues the
// crashed run in its own folder, and a first run would abandon that run's
// recorded state (fail closed, ADR 0027, the restart model;
// docs/manual/restart.md).
func TestAResumeOfALogOutsideAnEmptyLogDirectoryIsNotGivenTheFirstRunStep(t *testing.T) {
	first, _ := firstBoostRun(t, t.TempDir())
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.logPath, opts.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	opts.resumePath = first.logPath
	err := checkResumesLatest(opts)
	if err == nil {
		t.Fatal("checkResumesLatest() = nil, want a refusal")
	}
	got := err.Error()
	for _, w := range []string{"a log outside the directory of -log", "the directory of -log, holds no run", "continues the crashed run in its own folder", "pass -log in the folder of the run being resumed", "ADR 0027, the restart model"} {
		if !strings.Contains(got, w) {
			t.Errorf("refusal %q does not say %q", got, w)
		}
	}
	for _, wrong := range []string{"operator approve -first-run", "as the account's first run"} {
		if strings.Contains(got, wrong) {
			t.Errorf("refusal %q says %q", got, wrong)
		}
	}
}
