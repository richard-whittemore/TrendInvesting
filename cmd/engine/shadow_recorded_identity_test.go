package main

import (
	"os"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// restamp is a change that gives the first record pick selects, in the first
// group holding one, a strategy version made from the version it carries.
func restamp(t *testing.T, pick func(journal.Entry) bool, version func(id, rules, build string) string) func([]journal.Entry) {
	changed := false
	return func(g []journal.Entry) {
		for i := range g {
			if changed || !pick(g[i]) {
				continue
			}
			id, rules, build, err := event.DecomposeStrategyVersion(g[i].Envelope.StrategyVersion)
			if err != nil {
				t.Fatal(err)
			}
			g[i].Envelope.StrategyVersion = version(id, rules, build)
			changed = true
		}
	}
}

// TestShadowRefusesARecordedIdentityThatDisagreesWithItsHeader: a log whose
// opening configuration or a decision carries another strategy or rules than
// its header, its record hash chain intact, cannot pass by the candidate
// taking the recorded version. It fails the replay alone, and as an
// older-rules log beside a passing current run, where it sets no rules
// version; a build difference alone still passes (ADR 0016;
// docs/manual/shadow-replay.md, "What can go wrong").
func TestShadowRefusesARecordedIdentityThatDisagreesWithItsHeader(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	configuration := func(e journal.Entry) bool {
		return e.Kind == journal.KindInput && isLiveConfigurationType(e.Envelope.Type)
	}
	decision := func(e journal.Entry) bool { return e.Kind == journal.KindDecision }
	otherStrategy := func(_, rules, build string) string {
		return event.ComposeStrategyVersion(event.TargetWeightStrategyMomentum, rules, build)
	}
	otherRules := func(id, rules, build string) string { return event.ComposeStrategyVersion(id, rules+".0", build) }
	unreadable := func(string, string, string) string { return "garbage" }
	otherBuild := func(id, rules, _ string) string { return event.ComposeStrategyVersion(id, rules, "another-build") }
	for name, tc := range map[string]struct {
		pick    func(journal.Entry) bool
		version func(id, rules, build string) string
		refused bool
	}{
		"configuration, another strategy": {configuration, otherStrategy, true},
		"configuration, other rules":      {configuration, otherRules, true},
		"configuration, unreadable":       {configuration, unreadable, true},
		"configuration, another build":    {configuration, otherBuild, false},
		"decision, another strategy":      {decision, otherStrategy, true},
		"decision, other rules":           {decision, otherRules, true},
		"decision, unreadable":            {decision, unreadable, true},
		"decision, another build":         {decision, otherBuild, false},
	} {
		t.Run(name, func(t *testing.T) {
			alone := rewriteLog(t, "alone.log", recovery, recovery.Header, nil, restamp(t, tc.pick, tc.version))
			report, err := shadowReplayOf(t, alone)
			if !tc.refused {
				if err != nil || !strings.Contains(report, "PASS") {
					t.Fatalf("a build difference alone failed the replay: %v\n%s", err, report)
				}
				return
			}
			if err == nil || strings.Contains(report, "PASS") || !strings.Contains(report, "does not carry its header's strategy identity") {
				t.Fatalf("want the recorded identity refused, got %v\n%s", err, report)
			}
			older := rewriteLog(t, "older.log", recovery, underRules(t, recovery.Header, "1.20.0"), nil, restamp(t, tc.pick, tc.version))
			report, err = shadowReplayOf(t, current, older)
			if err == nil || strings.Contains(report, "PASS") || strings.Contains(report, "Logs recorded under older rules") ||
				!strings.Contains(report, "FAIL: 1 log(s) cannot be replayed") {
				t.Fatalf("an older-rules log with a refused recorded identity did not fail beside a passing run: %v\n%s", err, report)
			}
			// Under newer rules it would make the current run older, so its
			// rules must never be classified.
			newer := rewriteLog(t, "newer.log", recovery, underRules(t, recovery.Header, "99.0.0"), nil, restamp(t, tc.pick, tc.version))
			report, err = shadowReplayOf(t, current, newer)
			if err == nil || strings.Contains(report, "Logs recorded under older rules") || strings.Contains(report, "older than") {
				t.Fatalf("a log with a refused recorded identity made the current run older: %v\n%s", err, report)
			}
		})
	}
}

// TestShadowJudgesOnlyCommittedRecordsIdentity: a group never committed is
// a torn tail, left out of the replay as a resume leaves it (ADR 0027), so
// a decision in it carrying another identity is not judged.
func TestShadowJudgesOnlyCommittedRecordsIdentity(t *testing.T) {
	recovery := recoverFile(t, boostDryRunLog(t))
	// The tail is the last group holding a decision; the groups after it
	// are left out.
	last, group, lastGroup := 0, -1, 0
	for i, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			group++
		} else if recovery.Entries[i-1].Kind == journal.KindInput {
			last, lastGroup = i-1, group
		}
	}
	restamped := false
	tail := func(g []journal.Entry) {
		if g[0].Envelope.ID == recovery.Entries[last].Envelope.ID {
			restamped = true
			restamp(t, func(e journal.Entry) bool { return e.Kind == journal.KindDecision },
				func(_, rules, build string) string {
					return event.ComposeStrategyVersion(event.TargetWeightStrategyMomentum, rules, build)
				})(g)
		}
	}
	path := rewriteLog(t, "torn.log", recovery, recovery.Header, func(i int) bool { return i <= lastGroup }, tail)
	if !restamped {
		t.Fatal("no decision was restamped")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Drop the last group's commit line, leaving its complete records.
	cut := strings.LastIndexByte(strings.TrimSuffix(string(raw), "\n"), '\n') + 1
	if err := os.WriteFile(path, raw[:cut], 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := shadowReplayOf(t, path)
	if err != nil || !strings.Contains(report, "left out a torn tail of") || !strings.Contains(report, "PASS") {
		t.Fatalf("an uncommitted group's identity was judged: %v\n%s", err, report)
	}
}
