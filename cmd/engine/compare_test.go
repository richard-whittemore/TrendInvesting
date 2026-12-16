package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/strategy"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// comparableDecision is the part of a Setup-evaluated decision that is a
// fact about what the reducer decided for a given bar, independent of
// which INPUT STREAM carried that bar to it. Sequence, CausationID and
// CorrelationID are deliberately excluded: those are stamped from the
// input that caused the decision (internal/replay.Stamp), and
// the recorded backtest's input stream is not this command's — a backtest
// also delivers a starting account.snapshot and a closing
// replay.run.completed, neither of which this command's -config/-socket
// composition sends at all (decision 2's own comment in engine.go). Two
// engines agreeing on every field below, for the same bar, is the whole
// claim this file makes: one reducer, so one decision per bar, whichever
// command drove it. Disagreeing on Sequence would not be a finding about
// the reducer, only
// about how many OTHER inputs surrounded the bar in each run.
type comparableDecision struct {
	ID                string
	Type              string
	SchemaVersion     uint32
	EventTime         time.Time
	RecordedAt        time.Time
	StrategyVersion   string
	ConfigurationHash string
	PayloadHash       string
}

func comparableDecisions(t *testing.T, path string) []comparableDecision {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = file.Close() }()
	_, records, err := journal.Read(file)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	_, decisions, err := journal.Split(records)
	if err != nil {
		t.Fatalf("split %s: %v", path, err)
	}
	var out []comparableDecision
	for _, decision := range decisions {
		if decision.Type != event.SetupEvaluatedEventType {
			continue
		}
		out = append(out, comparableDecision{
			ID:                decision.ID,
			Type:              decision.Type,
			SchemaVersion:     decision.SchemaVersion,
			EventTime:         decision.EventTime,
			RecordedAt:        decision.RecordedAt,
			StrategyVersion:   decision.StrategyVersion,
			ConfigurationHash: decision.ConfigurationHash,
			PayloadHash:       decision.PayloadHash,
		})
	}
	return out
}

// backtestGoldenPath is the journal the retired cmd/backtest (kept at the
// turtle-final tag, ADR 0029) wrote on an unstamped build for testConfigPath
// over the 25 flat bars this test sends. The bars are synthetic. It is
// recorded evidence and is never regenerated from this engine, which would
// make the comparison agree with itself.
const backtestGoldenPath = "testdata/backtest-flat-bars.golden.jsonl"

// TestServerDecisionsMatchBacktestForTheSameBars runs this command's engine
// over the bars of a recorded backtest and compares the Setup-evaluated
// decisions the two journals hold: the same reducer over the same inputs
// must decide the same (ADR 0017).
// Covers the retired Turtle reducer (ADR 0002).
func TestServerDecisionsMatchBacktestForTheSameBars(t *testing.T) {
	dir := t.TempDir()
	const instrument = "TEST"
	const barCount = 25
	bars := make([]event.CompletedBarPayload, 0, barCount)
	for day := range barCount {
		bars = append(bars, flatBar(instrument, day))
	}

	cfg := testConfiguration(t)
	strategyVersion := event.ComposeStrategyVersion(cfg.StrategyID, strategy.RulesVersion, "dev")
	configurationHash := event.ConfigurationHash(cfg)

	socketPath := filepath.Join(shortSocketDir(t), "engine.sock")
	engineJournal := filepath.Join(dir, "engine.journal.jsonl")

	stop := startEngine(t, options{
		mode:       modeBacktest,
		socketPath: socketPath,
		configPath: testConfigPath,
		asOf:       testAsOf,
		outPath:    engineJournal,
		// The recorded backtest ran on an unstamped build, so the two runs
		// compose an identical StrategyVersion.
		build: "dev",
	})

	client, err := transport.Dial(socketPath)
	if err != nil {
		t.Fatalf("dial the engine: %v", err)
	}
	for day, bar := range bars {
		// The engine's own configuration input occupies Sequence
		// configurationSequence; the adapter's numbering continues from
		// there (engine.go's package doc comment).
		// Each bar is followed by the close of its Session (ADR 0021), so
		// every day occupies two sequence numbers.
		sequence := configurationSequence + 1 + 2*uint64(day)
		envelope := barEnvelope(t, bar, sequence, strategyVersion, configurationHash)
		if _, err := client.Decide(context.Background(), envelope); err != nil {
			t.Fatalf("bar %d: decide: %v", day, err)
		}
		if _, err := client.Decide(context.Background(), sessionClosedEnvelope(t, bar, sequence+1, strategyVersion, configurationHash)); err != nil {
			t.Fatalf("bar %d: session close: %v", day, err)
		}
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatalf("run returned an error: %v", err)
	}

	want := comparableDecisions(t, backtestGoldenPath)
	got := comparableDecisions(t, engineJournal)
	if len(want) != barCount {
		t.Fatalf("the recorded backtest holds %d setup-evaluated decision(s), want %d — it no longer holds what this test assumes", len(want), barCount)
	}
	if len(got) != len(want) {
		t.Fatalf("this engine recorded %d setup-evaluated decision(s), the recorded backtest %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("bar %d diverges between the engine and the recorded backtest:\n engine:   %+v\n backtest: %+v", i, got[i], want[i])
		}
	}
}
