package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// writeJSON writes v as JSON at a new path in a temporary folder.
func writeJSON(t *testing.T, name string, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// paperIRA writes the momentum fixture as a paper IRA's configuration, and
// returns its path and payload.
func paperIRA(t *testing.T) (string, event.TargetWeightConfigurationPayload) {
	t.Helper()
	cfg := boostConfiguration(t, momentumConfigPath)
	cfg.Mode, cfg.AccountID = modePaper, "DUIRA"
	return writeJSON(t, "paper-ira.json", cfg), cfg
}

// paperMomentumOptions is a paper IRA's first run, approved, writing into dir.
func paperMomentumOptions(t *testing.T, dir string) (options, event.TargetWeightConfigurationPayload) {
	t.Helper()
	path, cfg := paperIRA(t)
	opts := momentumOptions(t, dir)
	opts.mode, opts.configPath = modePaper, path
	opts.approvalPath = writeJSON(t, "first-run.json", event.OperatorRunApprovedPayload{
		AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.January, 2, 13, 0, 0, 0, time.UTC),
		Momentum:     &event.MomentumStateInForce{},
		StartingBook: &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"},
	})
	return opts, cfg
}

// runPaperMonthMidRebalance runs a paper IRA's first run over the synthetic
// month with no venue reporting on its orders, so it ends with the month's
// buys working, and returns the log directory and the log.
func runPaperMonthMidRebalance(t *testing.T) (dir, log string, cfg event.TargetWeightConfigurationPayload, path string) {
	t.Helper()
	dir = t.TempDir()
	opts, cfg := paperMomentumOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the first run: %v", err)
	}
	return dir, opts.logPath, cfg, opts.configPath
}

// TestAFreshIRARunStartsOnlyFromTheRebalanceItsPreviousLogEndsWith: a fresh
// run cannot see the earlier run's working orders, so a restart
// mid-rebalance would decide as if nothing were working (ADR 0026, point 5:
// "A restart mid-rebalance sends nothing for that decision time until the
// owner clears it"). The engine checks the approval's rebalance in progress
// against the previous log before it starts: one stating none where the log
// ends mid-rebalance, one naming a rebalance the log does not hold, and a
// Boost-shaped one are refused, leaving nothing behind; the approval
// `operator approve` writes from the log starts the run, which records it.
func TestAFreshIRARunStartsOnlyFromTheRebalanceItsPreviousLogEndsWith(t *testing.T) {
	dir, log, cfg, path := runPaperMonthMidRebalance(t)
	recovery := recoverFile(t, log)
	end, err := restart.ReadEndState(recovery.Entries, cfg.AccountID, "run.log")
	if err != nil {
		t.Fatal(err)
	}
	if end.Rebalance == nil || end.Rebalance.Phase != event.RebalancePhaseBuysWorking {
		t.Fatalf("setup: the first run ends with %+v in progress, want the month's buys working", end.Rebalance)
	}
	proposed, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: cfg.AccountID, PreviousLog: "run.log", PreviousLogFinalHash: recovery.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	fresh := func(name string, approval event.OperatorRunApprovedPayload) (options, error) {
		opts := momentumOptions(t, dir)
		opts.mode, opts.configPath, opts.asOf = modePaper, path, "2025-02-03T21:00:00Z"
		opts.outPath, opts.logPath = filepath.Join(dir, name+".journal"), filepath.Join(dir, name+".log")
		opts.approvalPath = writeJSON(t, name+"-approval.json", approval)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return opts, run(ctx, opts, io.Discard)
	}
	none := proposed
	none.Momentum = &event.MomentumStateInForce{}
	other := proposed
	r := *proposed.Momentum.RebalanceInProgress
	r.ClientOrderIDs = []string{"DUIRA-not-an-order"}
	other.Momentum = &event.MomentumStateInForce{RebalanceInProgress: &r}
	boost := proposed
	boost.Momentum, boost.Boost = nil, event.BoostStateInForce{Latched: new(false)}
	// A Boost-shaped first-run approval after an earlier run is told to
	// approve from that run's log, never to write another first run's.
	boostFirst := boost
	boostFirst.PreviousLog, boostFirst.PreviousLogFinalHash = "", ""
	boostFirst.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"}
	if !boostFirst.FirstRun() {
		t.Fatal("setup: the approval is not a first run's")
	}
	for name, c := range map[string]struct {
		approval event.OperatorRunApprovedPayload
		want     string
	}{
		"boost-first": {boostFirst, "momentum run's; write it with `operator approve`, which reads the strategy from the previous log"},
		"none":        {none, "ends mid-rebalance"}, "other": {other, "cannot find"}, "boost": {boost, "Boost-shaped: it states Boost's latch and no momentum state, so it says nothing of a rebalance in progress, and this configuration is a momentum run's; write it with `operator approve`, which reads the strategy from the previous log"},
	} {
		opts, err := fresh(name, c.approval)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: run() = %v, want a refusal saying %q", name, err, c.want)
		}
		if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
			t.Errorf("%s: the refused run left a durable log behind", name)
		}
	}

	opts := momentumOptions(t, dir)
	opts.mode, opts.configPath, opts.asOf = modePaper, path, "2025-02-03T21:00:00Z"
	opts.outPath, opts.logPath = filepath.Join(dir, "fresh.journal"), filepath.Join(dir, "fresh.log")
	opts.approvalPath = writeJSON(t, "fresh-approval.json", proposed)
	if err := startEngine(t, opts)(); err != nil {
		t.Fatalf("the approval operator approve proposes: %v", err)
	}
	second := recoverFile(t, opts.logPath).Entries[1]
	if second.Kind != journal.KindInput || second.Envelope.Type != event.OperatorRunApprovedEventType || second.Envelope.SchemaVersion != event.OperatorRunApprovedSchemaVersion {
		t.Fatalf("the fresh run's second record is %s %s v%d, want the approval", second.Kind, second.Envelope.Type, second.Envelope.SchemaVersion)
	}
}

func TestAMomentumFirstRunWithoutApprovalNamesTheStrategy(t *testing.T) {
	opts := momentumOptions(t, t.TempDir())
	opts.mode = modePaper
	opts.configPath, _ = paperIRA(t)
	refuse(t, "no approval", opts, "`operator approve -first-run -strategy momentum` writes (docs/runbooks/first-dry-run-day.md, step I-2)")
}

// TestABoostFirstRunWithoutApprovalNamesThePlainCommand: Boost is the
// operator's default strategy, so its refusal names the command without
// -strategy (docs/manual/operator.md, "An account's first run").
func TestABoostFirstRunWithoutApprovalNamesThePlainCommand(t *testing.T) {
	opts, _ := paperBoostOptions(t, t.TempDir())
	opts.approvalPath = ""
	refuse(t, "no approval", opts, "`operator approve -first-run` writes (docs/runbooks/first-paper-order.md)")
}

// TestTheFirstRunCommandIsTheConfiguredStrategys pins the command each
// strategy's first-run refusals name: -strategy momentum for an IRA only.
func TestTheFirstRunCommandIsTheConfiguredStrategys(t *testing.T) {
	for strategy, want := range map[string]string{
		event.TargetWeightStrategyBoost:    "operator approve -first-run",
		event.TargetWeightStrategyMomentum: "operator approve -first-run -strategy momentum",
		"":                                 "operator approve -first-run",
	} {
		if got := firstRunApprovalCommand(strategy); got != want {
			t.Errorf("firstRunApprovalCommand(%q) = %q, want %q", strategy, got, want)
		}
	}
}

// TestAMomentumFirstRunRefusesABoostShapedApproval: a first run's approval
// states its strategy's state too, so a Boost-shaped one is refused for a
// momentum configuration, and the reverse.
func TestAMomentumFirstRunRefusesABoostShapedApproval(t *testing.T) {
	path, _ := paperIRA(t)
	opts := momentumOptions(t, t.TempDir())
	opts.mode, opts.configPath = modePaper, path
	opts.approvalPath = writeFirstRunApproval(t, "DUIRA")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := run(ctx, opts, io.Discard)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "Boost-shaped") ||
		!strings.Contains(err.Error(), "`operator approve -first-run -strategy momentum`") || strings.Contains(err.Error(), "previous log") {
		t.Fatalf("a momentum first run with a Boost-shaped approval, want the first-run remedy and no previous log named: %v", err)
	}

	// A Boost-shaped approval naming an earlier run, in a folder holding
	// none, is told the first-run command with the IRA's strategy.
	chained := momentumOptions(t, t.TempDir())
	chained.mode, chained.configPath = modePaper, path
	chained.approvalPath = writeJSON(t, "chained-boost.json", event.OperatorRunApprovedPayload{
		AccountID: "DUIRA", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + event.HashPayload([]byte("synthetic run-0")),
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.January, 2, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)},
	})
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	err = run(ctx, chained, io.Discard)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "names an earlier run") || !strings.Contains(err.Error(), "`operator approve -first-run -strategy momentum`") {
		t.Fatalf("a momentum first start with an approval naming an earlier run, want the first-run command with the strategy: %v", err)
	}
	if _, statErr := os.Stat(chained.logPath); !os.IsNotExist(statErr) {
		t.Error("the refused first start left a durable log behind")
	}

	dir := t.TempDir()
	boost := boostOptions(t, dir)
	boost.mode, boost.configPath = modePaper, writeBoostConfiguration(t, dir, modePaper, "DU1234567")
	boost.approvalPath = writeJSON(t, "ira-first-run.json", event.OperatorRunApprovedPayload{
		AccountID: "DU1234567", ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.January, 2, 13, 0, 0, 0, time.UTC),
		Momentum:     &event.MomentumStateInForce{},
		StartingBook: &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 4000, Currency: "USD"},
	})
	ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
	err = run(ctx, boost, io.Discard)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "momentum") {
		t.Fatalf("a Boost first run with an IRA approval: %v", err)
	}
}

// TestAFreshIRARunAfterAStartCutShortReadsThatLogsConfiguration: the latest
// log holds nothing past its configuration and no earlier run holds more,
// so the state the approval is checked against is that log's own: it holds
// the configuration, and so no rebalance in progress, as Boost's check reads
// no latch from it (ADR 0026, point 5; ADR 0027, the restart model).
func TestAFreshIRARunAfterAStartCutShortReadsThatLogsConfiguration(t *testing.T) {
	dir := t.TempDir()
	opts := momentumOptions(t, dir)
	opts.logPath, opts.outPath = filepath.Join(dir, "cut.log"), filepath.Join(dir, "cut.journal")
	if err := startEngine(t, opts)(); err != nil {
		t.Fatalf("the start cut short: %v", err)
	}
	recovery := recoverFile(t, opts.logPath)
	if len(recovery.Entries) != 1 {
		t.Fatalf("setup: the cut-short start holds %d records, want its configuration alone", len(recovery.Entries))
	}
	fresh := momentumOptions(t, dir)
	fresh.asOf = "2025-01-03T21:00:00Z"
	fresh.logPath, fresh.outPath = filepath.Join(dir, "fresh.log"), filepath.Join(dir, "fresh.journal")
	fresh.approvalPath = writeJSON(t, "approval.json", event.OperatorRunApprovedPayload{
		AccountID: fixtureAccount, PreviousLog: "cut.log", PreviousLogFinalHash: recovery.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.January, 3, 13, 0, 0, 0, time.UTC),
		Momentum: &event.MomentumStateInForce{},
	})
	if err := startEngine(t, fresh)(); err != nil {
		t.Fatalf("a fresh IRA run after a start cut short: %v", err)
	}
}

// TestAPaperFirstStartCutShortIsResumedNotApprovedWithoutABook: a paper
// account's first run that crashed before its approval was recorded holds
// its configuration alone, and no earlier run holds more. A fresh run
// approved by hand after it, with no starting book, would start the account
// from a book nobody checked (ADR 0019 and ADR 0027, amended 2026-10-18), so
// it is refused, naming -resume with the first run's approval; one stating
// the starting book starts, and a dry-run needs none.
func TestAPaperFirstStartCutShortIsResumedNotApprovedWithoutABook(t *testing.T) {
	dir := t.TempDir()
	path, _ := paperIRA(t)
	asOf := time.Date(2025, time.January, 2, 21, 0, 0, 0, time.UTC)
	comp, err := compose(path, "test-build", asOf)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(filepath.Join(dir, "cut.log"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	log, err := journal.CreateLog(durableLogSink(file), logHeader(comp))
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: comp.configEnvelope}}); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	recovery := recoverFile(t, filepath.Join(dir, "cut.log"))
	approval := event.OperatorRunApprovedPayload{
		AccountID: "DUIRA", PreviousLog: "cut.log", PreviousLogFinalHash: recovery.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.January, 3, 13, 0, 0, 0, time.UTC), Momentum: &event.MomentumStateInForce{},
	}
	fresh := func(t *testing.T, name string, a event.OperatorRunApprovedPayload) options {
		t.Helper()
		opts := momentumOptions(t, dir)
		opts.mode, opts.configPath, opts.asOf = modePaper, path, "2025-01-03T21:00:00Z"
		opts.logPath, opts.outPath = filepath.Join(dir, name+".log"), filepath.Join(dir, name+".journal")
		opts.approvalPath = writeJSON(t, name+".json", a)
		return opts
	}
	t.Run("no-book", func(t *testing.T) {
		refuse(t, "no starting book", fresh(t, "no-book", approval),
			"-resume and the first run's approval (`operator approve -first-run -strategy momentum`), or state the starting book")
	})
	t.Run("with-book", func(t *testing.T) {
		withBook := approval
		withBook.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"}
		if err := startEngine(t, fresh(t, "with-book", withBook))(); err != nil {
			t.Fatalf("an approval stating the starting book: %v", err)
		}
	})
}
