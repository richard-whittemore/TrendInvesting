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
// strategy and the schema version it was recorded at.
type corpusShape struct {
	strategy string
	schema   uint32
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
			seen[corpusShape{strategy, opening.SchemaVersion}]++
		})
	}
	// A corpus that silently lost a shape would leave it unguarded.
	for _, want := range []corpusShape{
		{event.TargetWeightStrategyBoost, 7},
		{event.TargetWeightStrategyMomentum, 7},
		{event.TargetWeightStrategyMomentum, 8},
	} {
		if seen[want] == 0 {
			t.Errorf("no accepted committed log of strategy %q at schema version %d", want.strategy, want.schema)
		}
	}
	t.Logf("accepted shapes: %v", seen)
}
