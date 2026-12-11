package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestTheRegistryListsExactlyTheLiveStrategies: the engine selects from one
// fixed list of live strategies, today Boost and Momentum (ADR 0029, point
// 2). A strategy is live only once it has its own entry here.
func TestTheRegistryListsExactlyTheLiveStrategies(t *testing.T) {
	want := []string{"boost", "momentum"}
	if got := liveStrategyIDs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("liveStrategyIDs() = %q, want %q", got, want)
	}
}

// writeStrategyConfiguration writes the dry-run Boost fixture with its
// strategy_id replaced, and returns its path.
func writeStrategyConfiguration(t *testing.T, id string) string {
	t.Helper()
	raw, err := os.ReadFile(boostConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(raw), `"strategy_id": "boost"`, `"strategy_id": "`+id+`"`, 1)
	if changed == string(raw) {
		t.Fatalf("the fixture %s names no boost strategy_id to replace", boostConfigPath)
	}
	path := filepath.Join(t.TempDir(), "configuration.json")
	if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestAnUnknownStrategyIDIsRefused: an id the registry does not hold is
// refused, with a message naming the id and the live strategies; there is
// no fallback strategy (ADR 0029, point 2). The retired Turtle fixture is
// one such configuration: it names no live strategy.
func TestAnUnknownStrategyIDIsRefused(t *testing.T) {
	asOf := time.Date(2024, 1, 2, 21, 0, 0, 0, time.UTC)
	for name, path := range map[string]string{
		"an unknown id":           writeStrategyConfiguration(t, "mean-reversion"),
		"an empty id":             writeStrategyConfiguration(t, ""),
		"a differently cased id":  writeStrategyConfiguration(t, "Boost"),
		"the retired Turtle file": testConfigPath,
	} {
		_, err := compose(path, "test-build", asOf)
		if err == nil {
			t.Errorf("%s: compose() composed a strategy, want a refusal", name)
			continue
		}
		for _, want := range []string{"not a live strategy", "boost", "momentum"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: compose() = %v, want it to say %q", name, err, want)
			}
		}
	}
}

// TestAnUnknownStrategyIDIsRefusedAtStart: a run naming an unknown strategy
// stops before it serves or writes anything (fail closed, AGENTS.md).
func TestAnUnknownStrategyIDIsRefusedAtStart(t *testing.T) {
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.configPath = writeStrategyConfiguration(t, "mean-reversion")
	// Bounded, so a run that wrongly starts serving fails the test rather
	// than hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := run(ctx, opts, io.Discard)
	if err == nil || !strings.Contains(err.Error(), `strategy_id "mean-reversion" is not a live strategy: the engine runs only boost or momentum (ADR 0029, point 2)`) {
		t.Fatalf("run() = %v, want a refusal naming the unknown strategy", err)
	}
	for _, path := range []string{opts.logPath, opts.outPath} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Errorf("the refused run left %s behind", path)
		}
	}
}

// In -mode backtest a configuration that is neither a live strategy nor a
// valid Turtle configuration names the registry's refusal, not only Turtle's
// validation errors (ADR 0029, point 2).
func TestAnUnknownStrategyIDInBacktestNamesTheRegistryRefusal(t *testing.T) {
	path := writeStrategyConfiguration(t, "mean-reversion")
	_, err := composeForMode(path, "test", modeBacktest, time.Now().UTC())
	if err == nil || !errors.Is(err, errNotLiveStrategy) ||
		!strings.Contains(err.Error(), `strategy_id "mean-reversion" is not a live strategy`) {
		t.Fatalf("composeForMode(backtest) = %v, want the registry's refusal among its errors", err)
	}
}
