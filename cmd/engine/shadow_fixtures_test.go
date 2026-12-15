package main

import (
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

var addShadowLogs = flag.Bool("add-shadow-logs", false,
	"record a synthetic durable log for each live strategy whose current rules version has none in testdata/shadow-replay; an existing log is never rewritten")

// shadowLogsDir holds the committed synthetic durable logs the release and
// the nightly run on main shadow-replay (docs/manual/shadow-replay.md, "In
// the release and nightly on main"). Each was recorded by the real engine
// from invented inputs, so it names no broker account and holds no market
// price; each is named <strategy>-<rules version>.log.
const shadowLogsDir = "testdata/shadow-replay"

// shadowLogsExpected is the declarations file the committed logs are
// replayed with when it exists: a change that decides a committed log
// differently under the same rules version declares it there, tied to its
// ADR or manual section (docs/manual/shadow-replay.md, "Declaring an
// expected difference").
const shadowLogsExpected = shadowLogsDir + "/expected.json"

// currentRulesOf is the rules version this build records for strategy id,
// read from the strategy version it composes (ADR 0016).
func currentRulesOf(t *testing.T, id string) string {
	t.Helper()
	path, ok := recordedConfigurations[id]
	if !ok {
		t.Fatalf("no synthetic configuration for the registry entry %q", id)
	}
	comp, err := compose(path, "fixture", time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("compose %s: %v", path, err)
	}
	_, rules, _, err := event.DecomposeStrategyVersion(comp.strategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

// TestEveryLiveStrategyHasACommittedLogUnderItsCurrentRules: the committed
// logs hold, for every strategy in the registry (ADR 0029, point 2), a run
// recorded under the rules version this build decides by, so the release's
// replay gates the current rules and not only older ones
// (docs/manual/shadow-replay.md, "Logs recorded under older rules"). A
// rules version change adds its log with -add-shadow-logs; the logs of
// older rules stay, replayed and reported (AGENTS.md rule 6).
func TestEveryLiveStrategyHasACommittedLogUnderItsCurrentRules(t *testing.T) {
	for _, s := range liveStrategies {
		rules := currentRulesOf(t, s.id)
		path := filepath.Join(shadowLogsDir, s.id+"-"+rules+".log")
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) && *addShadowLogs {
			record, ok := shadowRecorders[s.id]
			if !ok {
				t.Fatalf("the registry entry %q has no synthetic run to record", s.id)
			}
			raw, readErr := os.ReadFile(record(t))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if mkErr := os.MkdirAll(shadowLogsDir, 0o755); mkErr != nil {
				t.Fatal(mkErr)
			}
			// O_EXCL: a committed log is evidence and is never rewritten.
			file, openErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if openErr != nil {
				t.Fatal(openErr)
			}
			if _, writeErr := file.Write(raw); writeErr != nil {
				t.Fatal(writeErr)
			}
			if closeErr := file.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			_, err = os.Stat(path)
		}
		if err != nil {
			t.Errorf("%s: no committed log under the current rules %s (record it with go test ./cmd/engine -run %s -add-shadow-logs): %v",
				s.id, rules, t.Name(), err)
			continue
		}
		header := recoverFile(t, path).Header
		if id, recorded, _, err := event.DecomposeStrategyVersion(header.StrategyVersion); err != nil || id != s.id || recorded != rules {
			t.Errorf("%s records %q, want %s under rules %s", path, header.StrategyVersion, s.id, rules)
		}
	}
}

// TestTheCommittedShadowLogsPassOnThisBuild: this build re-decides every
// committed log as the release and the nightly run will, with the
// committed declarations when there are any, and every live strategy is
// compared. A change that decides them differently fails here, in its own
// pull request, before a release is ever built from it.
func TestTheCommittedShadowLogsPassOnThisBuild(t *testing.T) {
	args := []string{"-repo", filepath.Join("..", "..")}
	if _, err := os.Stat(shadowLogsExpected); err == nil {
		args = append(args, "-expected", shadowLogsExpected)
	}
	report, err := shadowReplayOf(t, append(args, shadowLogsDir)...)
	if err != nil {
		t.Fatalf("shadow-replay of the committed logs = %v\n%s", err, report)
	}
	for _, s := range liveStrategies {
		if !strings.Contains(report, "("+s.id+")") {
			t.Errorf("no session of %s was compared:\n%s", s.id, report)
		}
	}
	if !strings.Contains(report, "PASS") {
		t.Errorf("the report does not pass:\n%s", report)
	}
}
