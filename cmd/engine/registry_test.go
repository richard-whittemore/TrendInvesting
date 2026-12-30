package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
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

// refusedStart runs opts, bounded so a run that wrongly starts serving fails
// the test rather than hanging it, and checks it is refused saying want and
// leaves nothing behind. A regular file holding a sentinel stands at the
// socket path first: the listener refuses a path that is not a socket, so a
// run that reaches it returns the listener's error, not want, and the file
// must come back unchanged (fail closed, AGENTS.md: a refused start never
// serves).
func refusedStart(t *testing.T, opts options, want string) {
	t.Helper()
	const sentinel = "not a socket: a refused start never listens\n"
	if opts.socketPath != "" {
		if err := os.WriteFile(opts.socketPath, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := run(ctx, opts, io.Discard)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("run() = %v, want a refusal saying %q", err, want)
	}
	for _, path := range []string{opts.logPath, opts.outPath} {
		if path == "" {
			continue
		}
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Errorf("the refused run left %s behind", path)
		}
	}
	if opts.socketPath != "" {
		info, statErr := os.Lstat(opts.socketPath)
		if statErr != nil || !info.Mode().IsRegular() {
			t.Fatalf("the refused run replaced the sentinel at %s: %v, %v", opts.socketPath, info, statErr)
		}
		if got, readErr := os.ReadFile(opts.socketPath); readErr != nil || string(got) != sentinel {
			t.Errorf("the refused run changed the sentinel at %s: %q, %v", opts.socketPath, got, readErr)
		}
	}
}

func TestRunRefusesMissingRecorderBeforeCreatingLog(t *testing.T) {
	type writer struct{ journal.AccountStateWriter }
	plain, err := compose(boostConfigPath, "test-build", mustTestAsOf(t))
	startCheck(t, err)
	for _, tc := range []struct {
		name    string
		kind    recorderKind
		handler replay.Handler
		want    string
	}{
		{"unset", 0, plain.handler, "composition chose no recorder"},
		{"unknown", 255, plain.handler, "composition chose no recorder"},
		{"missing writer", accountStateRecorder, plain.handler, "requires an account-state writer"},
		{"nil handler", plainDurableRecorder, nil, "requires a handler"},
		{"typed nil handler", plainDurableRecorder, replay.HandlerFunc(nil), "requires a handler"},
		{"promoted writer", plainDurableRecorder, writer{}, journal.ErrAccountStateRecorderRequired.Error()},
		{"typed nil writer", accountStateRecorder, (*writer)(nil), "requires a handler"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := liveStrategies
			defer func() { liveStrategies = original }()
			liveStrategies = slices.Clone(original)
			for i, strategy := range original {
				liveStrategies[i].compose = func(path string, raw []byte, build string, at time.Time) (composition, error) {
					c, err := strategy.compose(path, raw, build, at)
					c.recorder = tc.kind
					c.handler = tc.handler
					return c, err
				}
			}
			refusedStart(t, boostOptions(t, t.TempDir()), tc.want)
		})
	}
}

// Both recorder choices must flush the approval and its decisions to the
// run's log before the engine can listen (ADR 0027 §4, ADR 0030 §1).
func TestRunBindsEachRecorderToItsLog(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("account state %t", enabled), func(t *testing.T) {
			f := firstFixture(t, "momentum", "empty")
			var trace startTrace
			restore := f.install(t, enabled, false, &trace)
			startCheck(t, os.WriteFile(f.opts.socketPath, nil, 0o600))
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := run(ctx, f.opts, &trace)
			restore()
			requireText(t, err, "is not a socket")
			f.checkStart(t, recoverFile(t, f.opts.logPath), trace.probe, enabled, false)
		})
	}
}

// TestTheBacktestModeIsRefused: the retired backtest mode (ADR 0029, point 4)
// is refused as any unknown mode is, with and without a durable log, whatever
// the configuration names.
func TestTheBacktestModeIsRefused(t *testing.T) {
	for _, config := range []string{boostConfigPath, testConfigPath} {
		for _, withLog := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, log %t", filepath.Base(config), withLog), func(t *testing.T) {
				opts := boostOptions(t, t.TempDir())
				opts.mode, opts.configPath = "backtest", config
				if !withLog {
					opts.logPath = ""
				}
				refusedStart(t, opts, `-mode must be one of dry-run, paper or live, not "backtest"`)
			})
		}
	}
}

// TestARetiredTurtleConfigurationIsRefusedInEveryMode: the engine composes no
// retired strategy in any mode, and the refusal offers no mode that does
// (ADR 0029, points 2 and 4).
func TestARetiredTurtleConfigurationIsRefusedInEveryMode(t *testing.T) {
	for _, mode := range []string{modeDryRun, modePaper, modeLive} {
		t.Run(mode, func(t *testing.T) {
			opts := boostOptions(t, t.TempDir())
			opts.mode, opts.configPath = mode, testConfigPath
			refusedStart(t, opts, "is not a live strategy: the engine runs only boost or momentum (ADR 0029, point 2)")
			if _, err := compose(testConfigPath, "test-build", mustTestAsOf(t)); err == nil || strings.Contains(err.Error(), "backtest") {
				t.Errorf("compose() = %v, want a refusal naming no backtest mode", err)
			}
		})
	}
}
