package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// corpusShape is a committed log's opening configuration shape: its
// strategy, run mode, whether it sets a cash buffer, and the schema version
// it was recorded at.
type corpusShape struct {
	strategy   string
	mode       string
	cashBuffer bool
	schema     uint32
}

// TestPreviousRunCorpusAcceptsEveryCommittedLog: every engine-written log
// committed under shadowLogsDir is accepted as the previous run of the
// account its opening configuration records, naming the strategy its file
// name does (docs/manual/restart.md, "A previous run of another account").
// A build that would newly refuse a configuration shape the engine has
// recorded, because a later Validate rejects it or its struct no longer
// knows a recorded field, fails here; the corpus covers only the shapes it
// holds (dry-run Boost at schema 7, Momentum with a cash buffer at schemas 7
// and 8). A refused log is reported, never edited (AGENTS.md rule 6).
func TestPreviousRunCorpusAcceptsEveryCommittedLog(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(shadowLogsDir, "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	// A check that verified nothing fails.
	if len(paths) == 0 {
		t.Fatalf("no committed log under %s to check", shadowLogsDir)
	}
	seen := map[corpusShape]int{}
	for _, path := range paths {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			recovery, err := recoverLogFile(path)
			if err != nil {
				t.Fatalf("recover %s: %v", name, err)
			}
			if recovery.Torn != nil {
				t.Fatalf("%s has a torn tail of %d bytes after its last commit", name, recovery.Torn.Length)
			}
			if len(recovery.Entries) == 0 {
				t.Fatalf("%s holds no entry", name)
			}
			opening := recovery.Entries[0].Envelope
			var cfg event.TargetWeightConfigurationPayload
			if err := json.Unmarshal(opening.Payload, &cfg); err != nil {
				t.Fatalf("%s: decode its opening configuration: %v", name, err)
			}
			strategy, err := restart.PreviousRun(recovery, cfg.AccountID, name)
			if err != nil {
				t.Fatalf("%s is refused as its own account's previous run: %v", name, err)
			}
			if want, _, _ := strings.Cut(name, "-"); strategy != want {
				t.Fatalf("%s is accepted as strategy %q, but its file name names %q", name, strategy, want)
			}
			seen[corpusShape{strategy, cfg.Mode, cfg.Execution.CashBufferFraction != nil, opening.SchemaVersion}]++
		})
	}
	// A corpus that lost a shape, or logs of one, would guard less than it
	// claims. Each floor is today's count of that shape: it is raised when
	// logs are added and never lowered, since committed evidence is never
	// deleted (AGENTS.md rule 6).
	for _, want := range []struct {
		shape corpusShape
		min   int
	}{
		{corpusShape{event.TargetWeightStrategyBoost, event.TradingModeDryRun, false, 7}, 38},
		{corpusShape{event.TargetWeightStrategyMomentum, event.TradingModeDryRun, true, 7}, 20},
		{corpusShape{event.TargetWeightStrategyMomentum, event.TradingModeDryRun, true, 8}, 4},
	} {
		if got := seen[want.shape]; got < want.min {
			t.Errorf("%d accepted committed logs of shape %+v, want at least %d", got, want.shape, want.min)
		}
	}
	t.Logf("accepted shapes: %v", seen)
}
