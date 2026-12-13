package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/buildinfo"
	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/registry"
	"github.com/richard-whittemore/TrendInvesting/internal/strategy"
)

// writeConfiguration writes cfg to a file the command can be pointed at.
func writeConfiguration(t *testing.T, dir string, cfg event.ConfigurationPayload) string {
	t.Helper()

	path := filepath.Join(dir, "configuration.json")
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write the configuration: %v", err)
	}
	return path
}

// verifyJournal is what the journal at path says about itself: the chain
// head and record count the registry anchors (ADR 0017).
func verifyJournal(t *testing.T, path string) journal.Verification {
	t.Helper()

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open the journal: %v", err)
	}
	defer func() { _ = file.Close() }()

	verification, err := journal.Verify(file)
	if err != nil {
		t.Fatalf("journal.Verify() error = %v", err)
	}
	return verification
}

// runsUnder is every run the registry at root holds for cfg.
func runsUnder(t *testing.T, root string, cfg event.ConfigurationPayload) []registry.Entry {
	t.Helper()

	found, err := registry.Runs(registryStore{root: root}, event.ConfigurationHash(cfg))
	if err != nil {
		t.Fatalf("registry.Runs() error = %v", err)
	}
	return found
}

// TestARunIsRecordedUnderItsConfigurationHash pins ADR 0012's provenance
// rule: the command that produces a result is the command that records it, so
// the record cannot be the part someone forgets.
func TestARunIsRecordedUnderItsConfigurationHash(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	journalPath := filepath.Join(dir, "journal.jsonl")

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configurationFixture,
		"-bars", barsFixture,
		"-out", journalPath,
		"-registry", root,
		"-run-id", "baseline-2026-09-13",
	}, &log)
	if err != nil {
		t.Fatalf("run() error = %v\n%s", err, log.String())
	}

	cfg := fixtureConfiguration(t)
	found := runsUnder(t, root, cfg)
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the one just performed", len(found))
	}
	entry := found[0]

	if entry.RunID != "baseline-2026-09-13" {
		t.Errorf("run id = %q, want the one the invocation declared", entry.RunID)
	}
	if entry.Status != registry.StatusCompleted {
		t.Errorf("status = %q, want %q", entry.Status, registry.StatusCompleted)
	}
	if entry.Variant != registry.Baseline {
		t.Errorf("variant = %q, want %q by default", entry.Variant, registry.Baseline)
	}
	if want := "+" + buildinfo.Version; !strings.HasSuffix(entry.StrategyVersion, want) {
		t.Errorf("strategy version = %q, want it to end with %q", entry.StrategyVersion, want)
	}
	if entry.Configuration != cfg {
		t.Errorf("the recorded configuration differs from the one run:\n%+v\n%+v", entry.Configuration, cfg)
	}
	if entry.SpanStart.IsZero() || entry.SpanEnd.IsZero() {
		t.Errorf("span = %s..%s, want the span the run covered", entry.SpanStart, entry.SpanEnd)
	}

	// The journal's own chain head, anchored outside the journal (ADR 0017).
	verification := verifyJournal(t, journalPath)
	if entry.Artefacts.JournalPath == "" {
		t.Fatal("the entry records no journal")
	}
	if entry.Artefacts.FinalRecordHash != verification.FinalRecordHash {
		t.Errorf("recorded final record hash = %q, want the journal's own %q", entry.Artefacts.FinalRecordHash, verification.FinalRecordHash)
	}
	if entry.Artefacts.RecordCount != verification.RecordCount {
		t.Errorf("recorded record count = %d, want the journal's own %d", entry.Artefacts.RecordCount, verification.RecordCount)
	}
}

// TestARunLocatedByItsConfigurationHashReplays closes ADR 0012's loop: a
// configuration hash finds the run, and the run names the journal that
// `-replay` then reproduces byte for byte.
func TestARunLocatedByItsConfigurationHashReplays(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configurationFixture,
		"-bars", barsFixture,
		"-out", filepath.Join(dir, "journal.jsonl"),
		"-registry", root,
		"-run-id", "replayable",
	}, &log)
	if err != nil {
		t.Fatalf("run() error = %v\n%s", err, log.String())
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want one", len(found))
	}

	// The journal path is recorded relative to the registry root, so a caller
	// resolves it against the root it read the entry from.
	journalPath := filepath.Join(root, filepath.FromSlash(found[0].Artefacts.JournalPath))
	if filepath.IsAbs(found[0].Artefacts.JournalPath) {
		t.Fatalf("the entry records journal %q, an absolute path that means nothing on another machine", found[0].Artefacts.JournalPath)
	}

	var replayLog bytes.Buffer
	if err := run(context.Background(), []string{"-replay", journalPath}, &replayLog); err != nil {
		t.Fatalf("replaying the located run: %v\n%s", err, replayLog.String())
	}
	if !strings.Contains(replayLog.String(), "replays byte-identically") {
		t.Fatalf("replay reported %q", replayLog.String())
	}
}

// TestAFailedRunIsRecordedWithItsPartialEvidence: the run halts part way
// through, and both the failure and the journal it left behind are retained.
// A registry that only recorded runs that finished would be the curated
// record ADR 0012 exists to prevent.
func TestAFailedRunIsRecordedWithItsPartialEvidence(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	journalPath := filepath.Join(dir, "journal.jsonl")

	// A Notional Account large enough that the first Unit sized against it
	// exceeds the exactly representable range, which halts the run at the
	// first Breakout rather than at the first bar.
	cfg := fixtureConfiguration(t)
	cfg.NotionalAccount.StartingEquity = 1e21
	configPath := writeConfiguration(t, dir, cfg)

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configPath,
		"-bars", barsFixture,
		"-out", journalPath,
		"-registry", root,
		"-run-id", "halted",
	}, &log)
	if err == nil {
		t.Fatal("run() error = nil, want the run to have failed")
	}

	found := runsUnder(t, root, cfg)
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the failed one retained", len(found))
	}
	entry := found[0]

	if entry.Status != registry.StatusFailed {
		t.Errorf("status = %q, want %q", entry.Status, registry.StatusFailed)
	}
	if entry.Detail == "" {
		t.Error("the failed run records no reason; a status with no reason is not evidence of anything")
	}
	if entry.Artefacts.JournalPath == "" {
		t.Error("the failed run records no journal; the partial journal is exactly what a reviewer reads")
	}
	if _, statErr := os.Stat(journalPath); statErr != nil {
		t.Errorf("os.Stat(%s) error = %v, want the partial journal to have been written", journalPath, statErr)
	}
}

// TestARunWhoseJournalCouldNotBeWrittenIsStillRecorded: the run itself
// finished and its evidence did not land. Recording nothing would leave the
// registry claiming the run never happened, so it is recorded as failed, with
// no artefacts and the reason its journal is missing.
func TestARunWhoseJournalCouldNotBeWrittenIsStillRecorded(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	var log bytes.Buffer
	err := backtest(context.Background(), options{
		configPath:   configurationFixture,
		barsPath:     barsFixture,
		outPath:      filepath.Join(dir, "no-such-directory", "journal.jsonl"),
		registryPath: root,
		runID:        "journal-lost",
		variant:      registry.Baseline,
		build:        testBuild,
	}, &log)
	if err == nil {
		t.Fatal("backtest() error = nil, want the journal it could not write to be reported")
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the run recorded regardless", len(found))
	}
	if found[0].Status != registry.StatusFailed {
		t.Errorf("status = %q, want %q", found[0].Status, registry.StatusFailed)
	}
	if found[0].Artefacts.JournalPath != "" {
		t.Errorf("the entry names journal %q, which was never written", found[0].Artefacts.JournalPath)
	}
	if !strings.Contains(found[0].Detail, "create the journal") {
		t.Errorf("detail = %q, want it to say why no journal survives the run", found[0].Detail)
	}
}

// TestARunThatLostTheJournalRaceClaimsNoEvidence is the failure mode that
// corrupts the audit trail rather than merely losing from it.
//
// The run finished, and its journal lost the hard-link race to a concurrent
// run of the same configuration. A complete, valid, VERIFIABLE journal is
// therefore sitting at this run's own destination — and it belongs to the
// other run. Recording it here would produce an entry asserting that this run
// produced evidence it did not produce, anchored to another run's chain head.
// The header cannot tell them apart: two runs of one configuration have
// identical headers, and a header carries no run id. So the only safe answer
// is to record no artefacts at all.
func TestARunThatLostTheJournalRaceClaimsNoEvidence(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	// The winner's journal: a real one, written by a run of the same
	// configuration, so it verifies perfectly and names the same header.
	winner := filepath.Join(dir, "winner.jsonl")
	var log bytes.Buffer
	if err := backtest(context.Background(), options{configPath: configurationFixture, barsPath: barsFixture, outPath: winner, build: testBuild}, &log); err != nil {
		t.Fatalf("write the winning journal: %v", err)
	}
	winning := verifyJournal(t, winner)

	cfg := fixtureConfiguration(t)
	header := journal.NewHeader(event.ConfigurationHash(cfg), winning.Header.StrategyVersion, winning.Header.SpanStart, winning.Header.SpanEnd)

	// The loser: the same run, whose own link to that destination failed.
	err := registerRun(options{
		outPath:      winner,
		registryPath: root,
		runID:        "lost-the-race",
		variant:      registry.Baseline,
		build:        testBuild,
	}, cfg, winning.Header.StrategyVersion, outcome{
		header:     header,
		journalErr: journalExistsError(winner),
	})
	if err != nil {
		t.Fatalf("registerRun() error = %v, want the losing run recorded", err)
	}

	found := runsUnder(t, root, cfg)
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the losing run recorded", len(found))
	}
	entry := found[0]

	if entry.Status != registry.StatusFailed {
		t.Errorf("status = %q, want %q", entry.Status, registry.StatusFailed)
	}
	if entry.Artefacts != (registry.Artefacts{}) {
		t.Fatalf("the losing run claims artefacts %+v; the journal at its destination is another run's", entry.Artefacts)
	}
	if entry.Artefacts.FinalRecordHash == winning.FinalRecordHash {
		t.Fatalf("the losing run anchored the winner's chain head %q as its own", winning.FinalRecordHash)
	}
}

// TestARecordedJournalPathIsRelativeToTheRegistryRoot: the registry is
// committed to git and read wherever it is cloned, so an absolute path in it
// names a location that exists on exactly one machine.
func TestARecordedJournalPathIsRelativeToTheRegistryRoot(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	journalPath := filepath.Join(dir, "journal.jsonl")

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configurationFixture,
		"-bars", barsFixture,
		"-out", journalPath,
		"-registry", root,
		"-run-id", "portable",
	}, &log)
	if err != nil {
		t.Fatalf("run() error = %v\n%s", err, log.String())
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want one", len(found))
	}
	recorded := found[0].Artefacts.JournalPath

	if filepath.IsAbs(recorded) || strings.Contains(recorded, dir) {
		t.Fatalf("recorded journal path = %q, want one relative to the registry root", recorded)
	}
	if resolved := filepath.Join(root, filepath.FromSlash(recorded)); resolved != journalPath {
		t.Fatalf("the recorded path resolves to %q, want %q", resolved, journalPath)
	}
}

// TestAJournalThatCannotBeRecordedRelativeToTheRegistryIsRefused: one
// absolute and one relative path cannot be expressed relative to one another
// at all, and recording the absolute one anyway is what this refusal exists
// to prevent.
func TestAJournalThatCannotBeRecordedRelativeToTheRegistryIsRefused(t *testing.T) {
	dir := t.TempDir()

	var log bytes.Buffer
	err := backtest(context.Background(), options{
		configPath:   configurationFixture,
		barsPath:     barsFixture,
		outPath:      filepath.Join(dir, "journal.jsonl"),
		registryPath: "runs",
		runID:        "unexpressible",
		variant:      registry.Baseline,
		build:        testBuild,
	}, &log)
	if err == nil {
		t.Fatal("backtest() error = nil, want the path that cannot be recorded portably to be refused")
	}
	if !strings.Contains(err.Error(), "relative") {
		t.Errorf("backtest() error = %v, want it to say what it could not express", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "journal.jsonl")); !os.IsNotExist(statErr) {
		t.Errorf("the journal exists (%v), want the invocation refused before the run, so no journal is left without an entry", statErr)
	}
	if strings.Contains(log.String(), "wrote") {
		t.Errorf("log = %q, want no run reported", log.String())
	}
}

// TestAZeroSlippageRunIsRefusedAndNothingIsRegistered: ADR 0013 makes the run
// invalid by construction, so it is refused before it happens — not recorded
// as a failure, which would imply it was performed.
func TestAZeroSlippageRunIsRefusedAndNothingIsRegistered(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	cfg := fixtureConfiguration(t)
	cfg.SlippageN = 0
	configPath := writeConfiguration(t, dir, cfg)

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configPath,
		"-bars", barsFixture,
		"-out", filepath.Join(dir, "journal.jsonl"),
		"-registry", root,
		"-run-id", "zero-slippage",
	}, &log)
	if err == nil {
		t.Fatal("run() error = nil, want a zero-slippage run to be refused")
	}
	if !strings.Contains(err.Error(), "ADR 0013") {
		t.Errorf("run() error = %v, want it to cite the rule", err)
	}
	if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
		t.Errorf("os.Stat(%s) = %v, want nothing to have been registered at all", root, statErr)
	}
}

// TestConcurrentRunsAreEachRecorded is the concurrency question the registry
// answers by its layout: one file per run under a directory named for the
// configuration. Two runs never write the same path, so neither clobbers the
// other and neither waits for the other.
func TestConcurrentRunsAreEachRecorded(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	const runs = 8
	var wait sync.WaitGroup
	errs := make([]error, runs)
	for i := range runs {
		wait.Add(1)
		go func() {
			defer wait.Done()
			var log bytes.Buffer
			errs[i] = backtest(context.Background(), options{
				configPath:   configurationFixture,
				barsPath:     barsFixture,
				outPath:      filepath.Join(dir, fmt.Sprintf("journal-%d.jsonl", i)),
				registryPath: root,
				runID:        fmt.Sprintf("concurrent-%d", i),
				variant:      registry.Baseline,
				build:        testBuild,
			}, &log)
		}()
	}
	wait.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent run %d: %v", i, err)
		}
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != runs {
		t.Fatalf("the registry holds %d runs, want all %d recorded", len(found), runs)
	}
	seen := map[string]bool{}
	for _, entry := range found {
		if seen[entry.RunID] {
			t.Errorf("run %q was recorded twice", entry.RunID)
		}
		seen[entry.RunID] = true
	}
}

// TestTwoRunsClaimingOneRunIDLeaveExactlyOneEntry: same configuration, same
// run id, at the same moment. Nothing in the registry is ever overwritten
// (ADR 0018), so the second is refused rather than replacing the
// first — and the refusal is the exclusive create itself, not a check
// something can race past.
func TestTwoRunsClaimingOneRunIDLeaveExactlyOneEntry(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	const attempts = 6
	var wait sync.WaitGroup
	errs := make([]error, attempts)
	for i := range attempts {
		wait.Add(1)
		go func() {
			defer wait.Done()
			var log bytes.Buffer
			errs[i] = backtest(context.Background(), options{
				configPath:   configurationFixture,
				barsPath:     barsFixture,
				outPath:      filepath.Join(dir, fmt.Sprintf("journal-%d.jsonl", i)),
				registryPath: root,
				runID:        "contested",
				variant:      registry.Baseline,
				build:        testBuild,
			}, &log)
		}()
	}
	wait.Wait()

	var succeeded int
	for i, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case !strings.Contains(err.Error(), "contested"):
			t.Errorf("attempt %d failed without naming the run it lost: %v", i, err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("%d of %d attempts recorded the run, want exactly one", succeeded, attempts)
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want exactly one", len(found))
	}
}

// TestARecordedRunIsNeverOverwritten, even long after the fact: re-running
// under an id the registry already holds is refused, so a result cannot be
// quietly replaced by a later, better-looking one.
func TestARecordedRunIsNeverOverwritten(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	record := func(journal string) error {
		var log bytes.Buffer
		return backtest(context.Background(), options{
			configPath:   configurationFixture,
			barsPath:     barsFixture,
			outPath:      filepath.Join(dir, journal),
			registryPath: root,
			runID:        "once-only",
			variant:      registry.Baseline,
			build:        testBuild,
		}, &log)
	}

	if err := record("first.jsonl"); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	err := record("second.jsonl")
	if err == nil {
		t.Fatal("the second run error = nil, want the recorded run to be left alone")
	}
	if !strings.Contains(err.Error(), "once-only") {
		t.Errorf("the second run error = %v, want it to name the run already recorded", err)
	}

	if found := runsUnder(t, root, fixtureConfiguration(t)); len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the original one only", len(found))
	}
}

// TestTheCommandListsTheRunsRecordedUnderAConfigurationHash: an operator with
// a hash gets the journals to replay, without reading the layout by hand.
func TestTheCommandListsTheRunsRecordedUnderAConfigurationHash(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	journalPath := filepath.Join(dir, "journal.jsonl")

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configurationFixture,
		"-bars", barsFixture,
		"-out", journalPath,
		"-registry", root,
		"-run-id", "listed",
	}, &log)
	if err != nil {
		t.Fatalf("run() error = %v\n%s", err, log.String())
	}

	var listing bytes.Buffer
	hash := event.ConfigurationHash(fixtureConfiguration(t))
	if err := run(context.Background(), []string{"-registry", root, "-runs", hash}, &listing); err != nil {
		t.Fatalf("run(-runs) error = %v\n%s", err, listing.String())
	}
	for _, want := range []string{"listed", string(registry.StatusCompleted), journalPath} {
		if !strings.Contains(listing.String(), want) {
			t.Errorf("the listing does not mention %q:\n%s", want, listing.String())
		}
	}
}

// TestAnInvocationThatCannotBeRecordedIsRefused. Each of these would
// otherwise perform a run and record it under a name nobody chose, or read a
// registry that was never named.
func TestAnInvocationThatCannotBeRecordedIsRefused(t *testing.T) {
	dir := t.TempDir()

	tests := []struct {
		name string
		args []string
	}{
		{
			name: "a registry with no run id",
			args: []string{"-config", configurationFixture, "-bars", barsFixture, "-out", filepath.Join(dir, "a.jsonl"), "-registry", filepath.Join(dir, "runs")},
		},
		{
			name: "a run id with no registry",
			args: []string{"-config", configurationFixture, "-bars", barsFixture, "-out", filepath.Join(dir, "b.jsonl"), "-run-id", "orphan"},
		},
		{
			name: "listing runs with no registry",
			args: []string{"-runs", "sha256:0"},
		},
		{
			name: "listing runs and performing one",
			args: []string{"-registry", filepath.Join(dir, "runs"), "-runs", "sha256:0", "-config", configurationFixture},
		},
		{
			name: "a registry alongside a journal to verify",
			args: []string{"-verify", goldenJournal, "-registry", filepath.Join(dir, "runs")},
		},
		{
			name: "a registry alongside a journal to replay",
			args: []string{"-replay", goldenJournal, "-registry", filepath.Join(dir, "runs")},
		},
		// A declared Variant that nothing records is the failure that matters
		// most for a registry whose point is that the graveyard of failed
		// Variants survives: the operator believes they declared one.
		{
			name: "a Variant alongside a journal to verify",
			args: []string{"-verify", goldenJournal, "-variant", "recompute-n-per-add"},
		},
		{
			name: "a Variant alongside a listing of recorded runs",
			args: []string{"-registry", filepath.Join(dir, "runs"), "-runs", "sha256:0", "-variant", "recompute-n-per-add"},
		},
		{
			name: "a Variant on a run with no registry",
			args: []string{"-config", configurationFixture, "-bars", barsFixture, "-out", filepath.Join(dir, "c.jsonl"), "-variant", "recompute-n-per-add"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var log bytes.Buffer
			if err := run(context.Background(), test.args, &log); err == nil {
				t.Fatalf("run(%v) error = nil, want the invocation refused", test.args)
			}
		})
	}
}

// TestARunUnderADeclaredVariantIsRecordedAsThatVariant: a Variant's results
// and the Baseline's are distinguishable in the record, which is the whole
// point of keeping the graveyard (ADR 0012).
func TestARunUnderADeclaredVariantIsRecordedAsThatVariant(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configurationFixture,
		"-bars", barsFixture,
		"-out", filepath.Join(dir, "journal.jsonl"),
		"-registry", root,
		"-run-id", "variant-run",
		"-variant", "recompute-n-per-add",
	}, &log)
	if err != nil {
		t.Fatalf("run() error = %v\n%s", err, log.String())
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want one", len(found))
	}
	if found[0].Variant != "recompute-n-per-add" {
		t.Fatalf("variant = %q, want the declared one", found[0].Variant)
	}
}

// entryFor is a valid entry for the fixture configuration, recorded under
// runID and pointing at journalPath. Two entries differing only in their
// journal path are two different runs claiming one id.
func entryFor(t *testing.T, runID, journalPath string) registry.Entry {
	t.Helper()

	cfg := fixtureConfiguration(t)
	span := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	entry, err := registry.NewEntry(registry.Run{
		RunID:           runID,
		Variant:         registry.Baseline,
		Status:          registry.StatusCompleted,
		StrategyVersion: event.ComposeStrategyVersion(cfg.StrategyID, strategy.RulesVersion, testBuild),
		SpanStart:       span,
		SpanEnd:         span,
		Configuration:   cfg,
		Artefacts: registry.Artefacts{
			JournalPath:     journalPath,
			RecordCount:     1,
			FinalRecordHash: "sha256:" + strings.Repeat("0", 64),
		},
	})
	if err != nil {
		t.Fatalf("registry.NewEntry() error = %v", err)
	}
	return entry
}

// entryPath is the file entry occupies in the registry rooted at root.
func entryPath(t *testing.T, root string, entry registry.Entry) string {
	t.Helper()

	relative, err := entry.Path()
	if err != nil {
		t.Fatalf("Entry.Path() error = %v", err)
	}
	return filepath.Join(root, filepath.FromSlash(relative))
}

// TestAnEntryThatCouldNotBeFlushedIsReportedAsRecorded. The hard link is the
// commit point and the flush after it is a second, separate fact, so a flush
// that fails leaves the entry installed. Reporting only "registration failed"
// would tell the operator the opposite of the truth about a record that is
// sitting there, and send them to record the same run under another id —
// which would put two entries in the registry for one run.
func TestAnEntryThatCouldNotBeFlushedIsReportedAsRecorded(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	// Writable and traversable but not readable: the entry links into the
	// configuration-hash directory below it, and the flush of the root's own
	// handle cannot open it.
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatalf("create the registry root: %v", err)
	}
	if err := os.Chmod(root, 0o300); err != nil {
		t.Fatalf("chmod the registry root: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o750) })
	if file, err := os.Open(root); err == nil {
		_ = file.Close()
		t.Skip("this user reads a directory it has no read permission on, so the flush cannot be made to fail here")
	}

	var log bytes.Buffer
	err := backtest(context.Background(), options{
		configPath:   configurationFixture,
		barsPath:     barsFixture,
		outPath:      filepath.Join(dir, "journal.jsonl"),
		registryPath: root,
		runID:        "unflushed",
		variant:      registry.Baseline,
		build:        testBuild,
	}, &log)
	if err == nil {
		t.Fatal("backtest() error = nil, want the flush that failed to be reported")
	}
	for _, want := range []string{"unflushed", "recorded", root} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("backtest() error = %v, want it to mention %q", err, want)
		}
	}

	// The state the message claims: the entry is there and readable.
	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the entry the link installed", len(found))
	}
	if found[0].RunID != "unflushed" {
		t.Errorf("run id = %q, want the one the invocation declared", found[0].RunID)
	}
}

// TestReRecordingTheIdenticalEntryIsNotAnOverwrite: a run id the registry
// already holds with byte-identical content is the same record, so recording
// it again writes nothing and is not refused. Nothing on disk changes, which
// is what keeps ADR 0018 intact.
func TestReRecordingTheIdenticalEntryIsNotAnOverwrite(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runs")
	entry := entryFor(t, "recorded-twice", "journal.jsonl")

	if err := installEntry(root, entry); err != nil {
		t.Fatalf("installEntry() error = %v", err)
	}
	destination := entryPath(t, root, entry)
	before, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read the recorded entry: %v", err)
	}

	if err := installEntry(root, entry); err != nil {
		t.Fatalf("installEntry() error = %v, want the identical entry already recorded to be accepted", err)
	}

	after, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read the recorded entry: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("the recorded entry was rewritten:\n%s\n%s", before, after)
	}
	if found := runsUnder(t, root, fixtureConfiguration(t)); len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the one record", len(found))
	}

	names, err := os.ReadDir(filepath.Dir(destination))
	if err != nil {
		t.Fatalf("os.ReadDir() error = %v", err)
	}
	if len(names) != 1 {
		t.Errorf("the configuration's directory holds %d files, want the entry alone", len(names))
	}
}

// TestARunIDHoldingADifferentRunIsRefused: identical content is the same
// record, and anything else is a genuine collision. The recorded run is
// evidence and is left exactly as it was (ADR 0018).
func TestARunIDHoldingADifferentRunIsRefused(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runs")
	first := entryFor(t, "one-id-two-runs", "first.jsonl")
	second := entryFor(t, "one-id-two-runs", "second.jsonl")

	if err := installEntry(root, first); err != nil {
		t.Fatalf("installEntry() error = %v", err)
	}
	destination := entryPath(t, root, first)
	before, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read the recorded entry: %v", err)
	}

	err = installEntry(root, second)
	if err == nil {
		t.Fatal("installEntry() error = nil, want the recorded run left alone")
	}
	if !strings.Contains(err.Error(), "one-id-two-runs") {
		t.Errorf("installEntry() error = %v, want it to name the run already recorded", err)
	}

	after, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("read the recorded entry: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("the recorded entry was replaced by the second run:\n%s\n%s", before, after)
	}
	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the original one only", len(found))
	}
	if found[0].Artefacts.JournalPath != "first.jsonl" {
		t.Errorf("recorded journal = %q, want the first run's", found[0].Artefacts.JournalPath)
	}
}

// TestARunIsNotRecordedWhenNoRegistryIsNamed: the registry is where results
// are kept, and pointing at one is the operator's decision. The zero-slippage
// refusal therefore does not live here alone — see readConfiguration.
func TestARunIsNotRecordedWhenNoRegistryIsNamed(t *testing.T) {
	dir := t.TempDir()

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configurationFixture,
		"-bars", barsFixture,
		"-out", filepath.Join(dir, "journal.jsonl"),
	}, &log)
	if err != nil {
		t.Fatalf("run() error = %v\n%s", err, log.String())
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir() error = %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("the run left %d files behind, want only its journal", len(entries))
	}
}

// TestARunThatFailedAfterItsConfigurationWasAcceptedIsRecorded. The registry's
// promise is that every run is recorded, successful or not (ADR 0012), and a
// failure between accepting the configuration and finishing the run used to
// return before anything was written — so an unreadable bar fixture under a
// perfectly valid configuration left no entry at all, which is the shape a
// curated record takes.
func TestARunThatFailedAfterItsConfigurationWasAcceptedIsRecorded(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configurationFixture,
		"-bars", filepath.Join(dir, "no-such-bars.json"),
		"-out", filepath.Join(dir, "journal.jsonl"),
		"-registry", root,
		"-run-id", "bars-unreadable",
	}, &log)
	if err == nil {
		t.Fatal("run() error = nil, want the bars it could not read to be reported")
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the run that failed before its first bar", len(found))
	}
	entry := found[0]

	if entry.Status != registry.StatusFailed {
		t.Errorf("status = %q, want %q", entry.Status, registry.StatusFailed)
	}
	if !strings.Contains(entry.Detail, "read the bars") {
		t.Errorf("detail = %q, want it to say why the run never started", entry.Detail)
	}
	if entry.Artefacts != (registry.Artefacts{}) {
		t.Errorf("the run claims artefacts %+v; it processed no input at all", entry.Artefacts)
	}
	if !entry.SpanStart.IsZero() || !entry.SpanEnd.IsZero() {
		t.Errorf("span = %s..%s, want none: the run covered no input", entry.SpanStart, entry.SpanEnd)
	}
}

// TestARunRefusedBeforeItsConfigurationWasAcceptedIsNotRecorded draws the
// other side of that line. Registration begins once the configuration has
// been read and accepted; a refusal before that produced nothing, and an
// entry for it would assert that a run was performed.
//
// Two refusals sit there: the zero-slippage one, which ADR 0013 makes invalid
// by construction (TestAZeroSlippageRunIsRefusedAndNothingIsRegistered), and
// an occupied journal path, which is refused before the configuration is even
// read.
func TestARunRefusedBeforeItsConfigurationWasAcceptedIsNotRecorded(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	journalPath := filepath.Join(dir, "journal.jsonl")
	if err := os.WriteFile(journalPath, []byte("an earlier run's evidence\n"), 0o600); err != nil {
		t.Fatalf("write the journal already there: %v", err)
	}

	var log bytes.Buffer
	err := run(context.Background(), []string{
		"-config", configurationFixture,
		"-bars", barsFixture,
		"-out", journalPath,
		"-registry", root,
		"-run-id", "path-taken",
	}, &log)
	if err == nil {
		t.Fatal("run() error = nil, want the occupied journal path to be refused")
	}
	if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
		t.Errorf("os.Stat(%s) = %v, want nothing to have been registered at all", root, statErr)
	}
}

// stopAfter is a context that reports itself cancelled once it has been
// consulted more than n times.
//
// A run consults its context once per input event (fills.Simulator checks it
// before each delivery), so this stops a run at a fixed point in its own
// stream rather than at a moment the scheduler chooses — which is what makes
// the partial journal an interrupted run leaves behind assertable at all.
type stopAfter struct {
	context.Context
	consulted *int
	n         int
}

func (s stopAfter) Err() error {
	*s.consulted++
	if *s.consulted > s.n {
		return context.Canceled
	}
	return nil
}

// TestAnInterruptedRunIsRecordedAsAbandoned. An operator who stops a run has
// deliberately not carried it through, which is what StatusAbandoned records,
// and ADR 0012 retains it beside the completed ones — the acceptance
// criterion is that failed AND abandoned runs survive. The interrupt cancels
// the run rather than ending the process, so whatever the run did produce is
// installed and anchored as its own.
func TestAnInterruptedRunIsRecordedAsAbandoned(t *testing.T) {
	t.Run("part way through its stream, keeping what it produced", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "runs")
		journalPath := filepath.Join(dir, "journal.jsonl")

		consulted := 0
		ctx := stopAfter{Context: context.Background(), consulted: &consulted, n: 12}

		var log bytes.Buffer
		err := run(ctx, []string{
			"-config", configurationFixture,
			"-bars", barsFixture,
			"-out", journalPath,
			"-registry", root,
			"-run-id", "stopped-part-way",
		}, &log)
		if err == nil {
			t.Fatal("run() error = nil, want the interruption to be reported")
		}

		entry := onlyRun(t, root)
		if entry.Status != registry.StatusAbandoned {
			t.Fatalf("status = %q, want %q", entry.Status, registry.StatusAbandoned)
		}
		if entry.Detail == "" {
			t.Error("the abandoned run records no reason; a status with no reason is not evidence of anything")
		}

		// What it did produce, anchored as its own (ADR 0017).
		if entry.Artefacts.JournalPath == "" {
			t.Fatal("the abandoned run records no journal; the partial one is exactly what a reviewer reads")
		}
		verification := verifyJournal(t, journalPath)
		if entry.Artefacts.FinalRecordHash != verification.FinalRecordHash {
			t.Errorf("recorded final record hash = %q, want the partial journal's own %q", entry.Artefacts.FinalRecordHash, verification.FinalRecordHash)
		}
		if complete := verifyJournal(t, mustCompleteJournal(t)); verification.RecordCount >= complete.RecordCount {
			t.Errorf("the abandoned run recorded %d records, want fewer than the %d a complete run writes", verification.RecordCount, complete.RecordCount)
		}
	})

	t.Run("before its first input, with nothing to show for it", func(t *testing.T) {
		dir := t.TempDir()
		root := filepath.Join(dir, "runs")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var log bytes.Buffer
		err := run(ctx, []string{
			"-config", configurationFixture,
			"-bars", barsFixture,
			"-out", filepath.Join(dir, "journal.jsonl"),
			"-registry", root,
			"-run-id", "stopped-at-once",
		}, &log)
		if err == nil {
			t.Fatal("run() error = nil, want the interruption to be reported")
		}

		entry := onlyRun(t, root)
		if entry.Status != registry.StatusAbandoned {
			t.Fatalf("status = %q, want %q", entry.Status, registry.StatusAbandoned)
		}
		if entry.Artefacts != (registry.Artefacts{}) {
			t.Errorf("the run claims artefacts %+v; it produced none", entry.Artefacts)
		}
		if entry.Detail == "" {
			t.Error("the abandoned run records no reason")
		}
	})
}

// onlyRun is the single run the registry at root holds for the fixture
// configuration.
func onlyRun(t *testing.T, root string) registry.Entry {
	t.Helper()

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want exactly one", len(found))
	}
	return found[0]
}

// mustCompleteJournal is the journal an uninterrupted run of the fixture
// writes, for a test that needs to say what "the whole stream" looks like.
func mustCompleteJournal(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "complete.jsonl")
	var log bytes.Buffer
	if err := backtest(context.Background(), options{
		configPath: configurationFixture,
		barsPath:   barsFixture,
		outPath:    path,
		build:      testBuild,
	}, &log); err != nil {
		t.Fatalf("backtest() error = %v\n%s", err, log.String())
	}
	return path
}

// unreadableDir makes dir writable and traversable but not readable, so that
// a name can still be created in it and syncDir's own open of it fails. A
// user who can read such a directory anyway skips the test rather than
// letting it pass without exercising anything.
func unreadableDir(t *testing.T, dir string) {
	t.Helper()

	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("create %s: %v", dir, err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatalf("chmod %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) })
	if file, err := os.Open(dir); err == nil {
		_ = file.Close()
		t.Skip("this user reads a directory it has no read permission on, so the flush cannot be made to fail here")
	}
}

// TestAJournalWhoseDirectoryCouldNotBeFlushedIsStillTheRunsOwnEvidence. The
// journal is installed by hard link and its directory's own entry is flushed
// after it, exactly as the registry entry's is: a crash between the two would
// otherwise leave the registry anchoring a journal whose name did not survive
// (ADR 0017).
//
// The link is the commit point, so a flush that fails leaves the journal
// installed BY THIS RUN — which is what decides whether its chain head may be
// anchored here. The command reports the flush and the entry still carries
// the artefacts.
func TestAJournalWhoseDirectoryCouldNotBeFlushedIsStillTheRunsOwnEvidence(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	journals := filepath.Join(dir, "journals")
	unreadableDir(t, journals)
	journalPath := filepath.Join(journals, "journal.jsonl")

	var log bytes.Buffer
	err := backtest(context.Background(), options{
		configPath:   configurationFixture,
		barsPath:     barsFixture,
		outPath:      journalPath,
		registryPath: root,
		runID:        "journal-unflushed",
		variant:      registry.Baseline,
		build:        testBuild,
	}, &log)
	if err == nil {
		t.Fatal("backtest() error = nil, want the flush that failed to be reported")
	}
	for _, want := range []string{journalPath, journals} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("backtest() error = %v, want it to mention %q", err, want)
		}
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the run recorded", len(found))
	}
	entry := found[0]
	if entry.Status != registry.StatusCompleted {
		t.Errorf("status = %q, want %q: the run reached the end of its stream and installed its journal", entry.Status, registry.StatusCompleted)
	}
	if entry.Detail == "" {
		t.Error("the entry records nothing about the flush that failed")
	}
	verification := verifyJournal(t, journalPath)
	if entry.Artefacts.FinalRecordHash != verification.FinalRecordHash {
		t.Errorf("recorded final record hash = %q, want the journal this run installed %q", entry.Artefacts.FinalRecordHash, verification.FinalRecordHash)
	}
}

// TestTheRegistryRootThisCommandCreatedIsFlushedWhereItsNameLives. MkdirAll
// creates the registry root when it is not there, and a name is only durable
// once the directory HOLDING it is flushed. Flushing the root and the
// configuration-hash directory below it leaves the root's own entry in the
// page cache, so a power loss could come back with the whole registry gone
// and the command having reported success.
func TestTheRegistryRootThisCommandCreatedIsFlushedWhereItsNameLives(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "evidence")
	unreadableDir(t, parent)
	root := filepath.Join(parent, "runs")

	var log bytes.Buffer
	err := backtest(context.Background(), options{
		configPath:   configurationFixture,
		barsPath:     barsFixture,
		outPath:      filepath.Join(dir, "journal.jsonl"),
		registryPath: root,
		runID:        "root-created",
		variant:      registry.Baseline,
		build:        testBuild,
	}, &log)
	if err == nil {
		t.Fatal("backtest() error = nil, want the flush of the directory holding the new root to be reported")
	}
	if !strings.Contains(err.Error(), parent) {
		t.Errorf("backtest() error = %v, want it to mention %q, where the root's own name lives", err, parent)
	}

	found := runsUnder(t, root, fixtureConfiguration(t))
	if len(found) != 1 {
		t.Fatalf("the registry holds %d runs, want the entry the link installed", len(found))
	}
}

// TestARecordedJournalPathNamesWhereTheJournalLanded: a ".." after a
// symbolic link climbs from the link's target, so link/../run.journal lands
// in the target's parent (POSIX pathname resolution). Cleaning the path lexically would name
// the link's parent instead, so the registry entry would anchor a location
// that holds no journal; the recorded path must resolve, from the registry
// root, to the journal this run installed.
func TestARecordedJournalPathNamesWhereTheJournalLanded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links differ on Windows")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	nested := filepath.Join(dir, "other", "nested")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("make the link's target: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(nested, link); err != nil {
		t.Fatalf("link: %v", err)
	}
	sep := string(filepath.Separator)
	journalPath := link + sep + ".." + sep + "run.journal"

	header := journal.NewHeader("sha256:abc", "turtle-baseline/1.1.0+test", time.Unix(0, 0).UTC(), time.Unix(0, 0).UTC())
	entries := []journal.Entry{{Kind: journal.KindInput, Envelope: validEnvelopeForWrite()}}
	if _, err := writeJournal(journalPath, header, entries); err != nil {
		t.Fatalf("writeJournal(%s) = %v", journalPath, err)
	}

	artefacts, err := anchorJournal(root, journalPath)
	if err != nil {
		t.Fatalf("anchorJournal(%s, %s) = %v", root, journalPath, err)
	}
	if filepath.IsAbs(artefacts.JournalPath) {
		t.Fatalf("recorded journal path = %q, want one relative to the registry root", artefacts.JournalPath)
	}
	recorded := filepath.Join(root, filepath.FromSlash(artefacts.JournalPath))
	landed, err := os.Stat(filepath.Join(dir, "other", "run.journal"))
	if err != nil {
		t.Fatalf("the journal is not in the link target's parent: %v", err)
	}
	named, err := os.Stat(recorded)
	if err != nil || !os.SameFile(named, landed) {
		t.Fatalf("the recorded path %q resolves to %q (%v), want the journal that landed in %s", artefacts.JournalPath, recorded, err, filepath.Join(dir, "other"))
	}
}

// TestTheRecordedPathClimbsFromALinksTarget: a ".." after a symbolic link
// climbs from the link's target, relative targets included, as POSIX pathname
// resolution climbs; a path with no such ".." is recorded as cleaning gives
// it; and a cycle of links is reported rather than followed forever.
func TestTheRecordedPathClimbsFromALinksTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links differ on Windows")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b", "c"), 0o700); err != nil {
		t.Fatalf("make the tree: %v", err)
	}
	if err := os.Symlink(filepath.Join("a", "b", "c"), filepath.Join(dir, "rel")); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := os.Symlink("loop", filepath.Join(dir, "loop")); err != nil {
		t.Fatalf("link: %v", err)
	}
	sep := string(filepath.Separator)
	for _, tc := range []struct{ path, want string }{
		{dir + sep + "rel" + sep + ".." + sep + "x", "a/b/x"},
		{dir + sep + "rel" + sep + "y", "a/b/c/y"},
		{dir + sep + "a" + sep + "." + sep + "b" + sep + ".." + sep + "z", "a/z"},
	} {
		got, err := recordedJournalPath(dir, tc.path)
		if err != nil || filepath.ToSlash(got) != tc.want {
			t.Errorf("recordedJournalPath(%s, %s) = (%s, %v), want %s", dir, tc.path, got, err, tc.want)
		}
	}
	if got, err := recordedJournalPath(dir, dir+sep+"loop"+sep+".."+sep+"x"); err == nil {
		t.Errorf("recordedJournalPath through a cycle of links = %s, want an error", got)
	}
}

// TestARelativeJournalPathIsRecordedFromThePhysicalWorkingDirectory: a
// working directory entered through a symbolic link is spelled through the
// link ($PWD), but a relative path is opened from the physical directory, so
// a ".." that climbs past the link climbs from its target (POSIX pathname resolution). The
// registry root and the journal must be resolved from the same, physical,
// base, or the recorded path names a location that holds no journal. The
// recorded path is read back as the reader reads it: joined onto the root as
// given, and opened from the working directory.
func TestARelativeJournalPathIsRecordedFromThePhysicalWorkingDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links differ on Windows")
	}
	for _, tc := range []struct {
		name, root, journalPath string
		throughLink             bool
	}{
		{"plain working directory", "runs", "run.journal", false},
		{"plain working directory, journal above it", "runs", filepath.Join("..", "run.journal"), false},
		{"linked working directory, journal above it", "runs", filepath.Join("..", "run.journal"), true},
		{"linked working directory, registry and journal above it", filepath.Join("..", "runs"), filepath.Join("..", "run.journal"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			repo := filepath.Join(dir, "a", "b", "c", "repo")
			if err := os.MkdirAll(repo, 0o700); err != nil {
				t.Fatalf("make the working directory: %v", err)
			}
			working := repo
			if tc.throughLink {
				working = filepath.Join(dir, "lnk")
				if err := os.Symlink(repo, working); err != nil {
					t.Fatalf("link: %v", err)
				}
			}
			t.Chdir(working)
			if got, err := os.Getwd(); err != nil || got != working {
				t.Fatalf("os.Getwd() = (%s, %v), want the spelling %s", got, err, working)
			}

			header := journal.NewHeader("sha256:abc", "turtle-baseline/1.1.0+test", time.Unix(0, 0).UTC(), time.Unix(0, 0).UTC())
			entries := []journal.Entry{{Kind: journal.KindInput, Envelope: validEnvelopeForWrite()}}
			if _, err := writeJournal(tc.journalPath, header, entries); err != nil {
				t.Fatalf("writeJournal(%s) = %v", tc.journalPath, err)
			}

			artefacts, err := anchorJournal(tc.root, tc.journalPath)
			if err != nil {
				t.Fatalf("anchorJournal(%s, %s) = %v", tc.root, tc.journalPath, err)
			}
			if filepath.IsAbs(artefacts.JournalPath) {
				t.Fatalf("recorded journal path = %q, want one relative to the registry root", artefacts.JournalPath)
			}
			landed, err := os.Stat(tc.journalPath)
			if err != nil {
				t.Fatalf("stat the journal: %v", err)
			}
			recorded := filepath.Join(tc.root, filepath.FromSlash(artefacts.JournalPath))
			named, err := os.Stat(recorded)
			if err != nil || !os.SameFile(named, landed) {
				t.Fatalf("the recorded path %q read back as %q is (%v), want the journal this run installed", artefacts.JournalPath, recorded, err)
			}
		})
	}
}

// TestTheRecordedPathFailsClosed: a component before a ".." that cannot be
// examined may be a link whose target the ".." climbs from, so the path is
// reported rather than planned lexically.
func TestTheRecordedPathFailsClosed(t *testing.T) {
	dir := t.TempDir()
	sep := string(filepath.Separator)
	path := dir + sep + "missing" + sep + ".." + sep + "x"
	if got, err := recordedJournalPath(dir, path); err == nil {
		t.Errorf("recordedJournalPath(%s, %s) = %s, want an error", dir, path, got)
	}
}

// TestAJournalBesideTheRegistryIsRecordedWhateverPrefixALinkSpellsItUnder: a
// symbolic link whose absolute target is spelled under a second spelling of
// the same directory (macOS's /private/var for /var, or Linux's
// /proc/self/root) still lands the journal beside the registry root. The
// recorded path names that physical relationship, never the second
// spelling, which exists on this machine alone (docs/running-a-backtest.md,
// "Recording the run in the registry").
func TestAJournalBesideTheRegistryIsRecordedWhateverPrefixALinkSpellsItUnder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links differ on Windows")
	}
	dir := t.TempDir()
	alias := ""
	if physical, err := filepath.EvalSymlinks(dir); err == nil && physical != dir {
		alias = physical
	} else if _, err := os.Stat("/proc/self/root" + dir); err == nil {
		// dir is absolute, so prefixing it spells the same directory
		// through Linux's view of the process's own root.
		alias = "/proc/self/root" + dir
	} else {
		t.Skip("no second spelling of the temporary directory on this system")
	}
	root := filepath.Join(dir, "runs")
	if err := os.MkdirAll(filepath.Join(dir, "other", "nested"), 0o700); err != nil {
		t.Fatalf("make the link's target: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(alias, "other", "nested"), link); err != nil {
		t.Fatalf("link: %v", err)
	}
	sep := string(filepath.Separator)
	journalPath := link + sep + ".." + sep + "run.journal"

	header := journal.NewHeader("sha256:abc", "turtle-baseline/1.1.0+test", time.Unix(0, 0).UTC(), time.Unix(0, 0).UTC())
	entries := []journal.Entry{{Kind: journal.KindInput, Envelope: validEnvelopeForWrite()}}
	if _, err := writeJournal(journalPath, header, entries); err != nil {
		t.Fatalf("writeJournal(%s) = %v", journalPath, err)
	}

	artefacts, err := anchorJournal(root, journalPath)
	if err != nil {
		t.Fatalf("anchorJournal(%s, %s) = %v, want the journal beside the registry recorded", root, journalPath, err)
	}
	if want := "../other/run.journal"; artefacts.JournalPath != want {
		t.Errorf("recorded journal path = %q, want %q", artefacts.JournalPath, want)
	}
}

// TestALinkTargetSpelledThroughTheLinkedWorkingDirectoryIsRecordedPhysically:
// a working directory entered through a symbolic link ($PWD) gives a second
// spelling of everything under it, and a link whose absolute target uses that
// spelling must not carry it into the registry. The recorded path climbs only
// as far as the registry root's nearest directory that physically holds the
// journal, then descends by physical names, so it reads the same on a clone.
func TestALinkTargetSpelledThroughTheLinkedWorkingDirectoryIsRecordedPhysically(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links differ on Windows")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "a", "repo")
	if err := os.MkdirAll(filepath.Join(repo, "c", "nested"), 0o700); err != nil {
		t.Fatalf("make the working directory: %v", err)
	}
	working := filepath.Join(dir, "lnk")
	if err := os.Symlink(repo, working); err != nil {
		t.Fatalf("link: %v", err)
	}
	t.Chdir(working)
	if err := os.Symlink(filepath.Join(working, "c", "nested"), filepath.Join(repo, "out")); err != nil {
		t.Fatalf("link: %v", err)
	}
	// Joined by hand: filepath.Join would clean away the ".." under test.
	journalPath := "out" + string(filepath.Separator) + ".." + string(filepath.Separator) + "run.journal"

	header := journal.NewHeader("sha256:abc", "turtle-baseline/1.1.0+test", time.Unix(0, 0).UTC(), time.Unix(0, 0).UTC())
	entries := []journal.Entry{{Kind: journal.KindInput, Envelope: validEnvelopeForWrite()}}
	if _, err := writeJournal(journalPath, header, entries); err != nil {
		t.Fatalf("writeJournal(%s) = %v", journalPath, err)
	}

	artefacts, err := anchorJournal("runs", journalPath)
	if err != nil {
		t.Fatalf("anchorJournal(runs, %s) = %v", journalPath, err)
	}
	if want := "../c/run.journal"; artefacts.JournalPath != want {
		t.Errorf("recorded journal path = %q, want %q, which names no second spelling", artefacts.JournalPath, want)
	}
}

// TestAJournalBesideALinkedRegistryRootIsRecordedFromItsSpelling:
// a registry root that is itself a symbolic link is read back as spelled, so a
// ".." from it climbs to the spelling's parent; the recorded path climbs from
// the root as spelled, not from the link's target.
func TestAJournalBesideALinkedRegistryRootIsRecordedFromItsSpelling(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links differ on Windows")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "real", "runs"), 0o700); err != nil {
		t.Fatalf("make the registry: %v", err)
	}
	root := filepath.Join(dir, "registry")
	if err := os.Symlink(filepath.Join(dir, "real", "runs"), root); err != nil {
		t.Fatalf("link: %v", err)
	}
	journalPath := filepath.Join(dir, "run.journal")
	header := journal.NewHeader("sha256:abc", "turtle-baseline/1.1.0+test", time.Unix(0, 0).UTC(), time.Unix(0, 0).UTC())
	entries := []journal.Entry{{Kind: journal.KindInput, Envelope: validEnvelopeForWrite()}}
	if _, err := writeJournal(journalPath, header, entries); err != nil {
		t.Fatalf("writeJournal(%s) = %v", journalPath, err)
	}

	artefacts, err := anchorJournal(root, journalPath)
	if err != nil {
		t.Fatalf("anchorJournal(%s, %s) = %v", root, journalPath, err)
	}
	if want := "../run.journal"; artefacts.JournalPath != want {
		t.Errorf("recorded journal path = %q, want %q", artefacts.JournalPath, want)
	}
}

// TestAJournalThatCannotBeAnchoredAfterItsCheckIsReportedAsNotRecorded: the
// anchor is checked before the run, so the only refusal left after it is a
// change the file system made in between, or a journal that cannot be read
// back. The error says the journal stays on disk and the run is not in the
// registry, and nothing is recorded that anchors what could not be verified.
func TestAJournalThatCannotBeAnchoredAfterItsCheckIsReportedAsNotRecorded(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	journalPath := filepath.Join(dir, "vanished.journal")
	cfg := fixtureConfiguration(t)

	err := registerRun(options{
		registryPath: root,
		outPath:      journalPath,
		runID:        "vanished",
		variant:      registry.Baseline,
	}, cfg, "turtle-baseline/1.1.0+test", outcome{
		installed: true,
		header:    journal.NewHeader("sha256:abc", "turtle-baseline/1.1.0+test", time.Unix(0, 0).UTC(), time.Unix(86400, 0).UTC()),
	})
	if err == nil {
		t.Fatal("registerRun() error = nil, want the journal it could not read back refused")
	}
	for _, want := range []string{journalPath, "not recorded"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("registerRun() error = %v, want it to say %q", err, want)
		}
	}
	if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
		t.Errorf("the registry root exists (%v), want nothing recorded", statErr)
	}
}

// TestOnlyARespelledJournalThatClimbsToTheRootIsRefused: a registry root one
// level below the file system root reaches its sibling journal by climbing to
// the root, and that path is as portable as the two paths it joins, so it is
// recorded. Only a journal that a symbolic link took out of every directory
// the registry root is under, so that the climb to the root exists only
// because of the link, is refused (docs/running-a-backtest.md, "Recording the
// run in the registry").
func TestOnlyARespelledJournalThatClimbsToTheRootIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("paths are spelled differently on Windows")
	}
	for _, tc := range []struct {
		name, root, lexical, landed string
		refused                     bool
	}{
		{"sibling of a root below the file system root", "/runs", "/journals/run.journal", "/journals/run.journal", false},
		{"under a root below the file system root", "/runs", "/runs/run.journal", "/runs/run.journal", false},
		{"link to a sibling of a root below the file system root", "/runs", "/link/../run.journal", "/elsewhere/run.journal", false},
		{"link out of every directory the root is under", "/var/tmp/runs", "/var/tmp/link/run.journal", "/elsewhere/run.journal", true},
		{"link within the same prefix", "/var/tmp/runs", "/var/tmp/link/../run.journal", "/var/run.journal", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := respelledThroughTheRoot(tc.root, tc.lexical, tc.landed); got != tc.refused {
				t.Errorf("respelledThroughTheRoot(%s, %s, %s) = %t, want %t", tc.root, tc.lexical, tc.landed, got, tc.refused)
			}
		})
	}
}

// TestAJournalALinkTakesOutOfEveryRegistryDirectoryIsRefusedBeforeTheRun: a
// -out that follows a symbolic link to a directory sharing nothing with the
// registry root but the file system root could be recorded only as a path
// climbing to that root, which means something on this machine alone
// (docs/running-a-backtest.md, "Recording the run in the registry"). The
// refusal is made before the run, so it leaves neither a journal nor an entry
// (ADR 0012).
func TestAJournalALinkTakesOutOfEveryRegistryDirectoryIsRefusedBeforeTheRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links differ on Windows")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve the test directory: %v", err)
	}
	target := linkTargetSharingOnlyTheRoot(t, dir)
	root := filepath.Join(dir, "runs")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("make the registry root: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatalf("link: %v", err)
	}
	landed := filepath.Join(target, "run.journal")

	var log bytes.Buffer
	err = backtest(context.Background(), options{
		configPath:   configurationFixture,
		barsPath:     barsFixture,
		outPath:      filepath.Join(dir, "link", "run.journal"),
		registryPath: root,
		runID:        "linked-out",
		variant:      registry.Baseline,
		build:        testBuild,
	}, &log)
	if err == nil {
		t.Fatal("backtest() error = nil, want the journal a link takes out of every registry directory refused")
	}
	if !strings.Contains(err.Error(), landed) {
		t.Errorf("backtest() error = %v, want it to name %s, where the journal would land", err, landed)
	}
	if _, statErr := os.Stat(landed); !os.IsNotExist(statErr) {
		t.Errorf("the journal exists at %s (%v), want the invocation refused before the run", landed, statErr)
	}
	if runs := runsUnder(t, root, fixtureConfiguration(t)); len(runs) != 0 {
		t.Errorf("the registry holds %d runs, want none", len(runs))
	}
	if strings.Contains(log.String(), "wrote") {
		t.Errorf("log = %q, want no run reported", log.String())
	}
}

// linkTargetSharingOnlyTheRoot makes a fresh directory, outside dir, whose
// resolved path shares nothing with dir but the file system root, so a
// symbolic link to it leads out of every directory a registry under dir is
// under. Machine-wide temporary directories are tried before the user's
// cache and home directories, so the user's own directories are written to
// only when no shared one qualifies. Every directory made is removed when
// the test ends, and one made but not chosen is removed at once. The test is
// skipped, naming every candidate and why it failed, when none qualifies.
func linkTargetSharingOnlyTheRoot(t *testing.T, dir string) string {
	t.Helper()
	sep := string(filepath.Separator)
	top := func(path string) string {
		return strings.SplitN(strings.TrimPrefix(path, sep), sep, 2)[0]
	}
	candidates := []string{"/var/tmp", "/tmp", "/dev/shm"}
	if cache, err := os.UserCacheDir(); err == nil {
		candidates = append(candidates, cache)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, home)
	}
	var rejected []string
	for _, candidate := range candidates {
		made, err := os.MkdirTemp(candidate, "ti-link-target-")
		if err != nil {
			rejected = append(rejected, fmt.Sprintf("%s: %v", candidate, err))
			continue
		}
		resolved, err := filepath.EvalSymlinks(made)
		if err != nil {
			_ = os.RemoveAll(made)
			t.Fatalf("resolve the link target %s: %v", made, err)
		}
		if top(resolved) == top(dir) {
			_ = os.RemoveAll(made)
			rejected = append(rejected, fmt.Sprintf("%s: resolves to %s, sharing /%s with %s", candidate, resolved, top(dir), dir))
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(made) })
		return resolved
	}
	t.Skipf("no writable directory shares only the file system root with the test directory %s, so no link from it leaves every directory a registry there is under; tried %s", dir, strings.Join(rejected, "; "))
	return ""
}

// TestAJournalDirectoryThatCannotBeExaminedIsRefusedBeforeTheRun: a journal
// directory that exists but cannot be examined is neither assumed absent nor
// assumed recordable. checkAnchorable, the registry check, fails closed on it
// by itself. Through the command the path is refused earlier, by its first
// check that the journal path is free, which cannot examine the path either;
// the registry check is therefore not reached there, and the command half
// asserts only that the refusal comes before the run, leaving no journal, no
// entry and no run reported (ADR 0012).
func TestAJournalDirectoryThatCannotBeExaminedIsRefusedBeforeTheRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions differ on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root examines a directory whatever its permissions")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "runs")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("make the registry root: %v", err)
	}
	parent := filepath.Join(dir, "sealed")
	directory := filepath.Join(parent, "journals")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("make the journal directory: %v", err)
	}
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatalf("seal %s: %v", parent, err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	journalPath := filepath.Join(directory, "run.journal")

	if err := checkAnchorable(root, journalPath); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("checkAnchorable() error = %v, want the directory it cannot examine reported as unreadable", err)
	}

	var log bytes.Buffer
	err := backtest(context.Background(), options{
		configPath:   configurationFixture,
		barsPath:     barsFixture,
		outPath:      journalPath,
		registryPath: root,
		runID:        "sealed",
		variant:      registry.Baseline,
		build:        testBuild,
	}, &log)
	if err == nil {
		t.Fatal("backtest() error = nil, want the journal directory it cannot examine refused")
	}
	if !strings.Contains(err.Error(), "check the journal path") {
		t.Errorf("backtest() error = %v, want the journal path refused by the command's first check, that the path is free", err)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatalf("unseal %s: %v", parent, err)
	}
	if _, statErr := os.Stat(journalPath); !os.IsNotExist(statErr) {
		t.Errorf("the journal exists at %s (%v), want the invocation refused before the run", journalPath, statErr)
	}
	if runs := runsUnder(t, root, fixtureConfiguration(t)); len(runs) != 0 {
		t.Errorf("the registry holds %d runs, want none", len(runs))
	}
	if strings.Contains(log.String(), "wrote") {
		t.Errorf("log = %q, want no run reported", log.String())
	}
}
