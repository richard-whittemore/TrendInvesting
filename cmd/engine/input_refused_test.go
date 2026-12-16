package main

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// refusedReportsExpected declares, for the server's logs recorded under
// rules before 1.43.0, the one record each refused venue report gains
// (docs/manual/shadow-replay.md, "Declaring an expected difference").
var refusedReportsExpected = filepath.Join("testdata", "shadow-replay-declared", "1.43.0.json")

// sendRefusedFill sends feed's engine a fill of an order it never released
// and returns the refusal.
func sendRefusedFill(t *testing.T, feed *boostFeed, at time.Time) string {
	t.Helper()
	err := feed.trySend(event.FillEventType, event.FillTargetWeightVersion, "fill:refused", at, event.TargetWeightFillPayload{
		AccountID: feed.account, ClientOrderID: "tw-unknown", FillID: "0001f4e8.refused.01.01", InstrumentID: "SPY",
		Side: event.OrderSideBuy, Quantity: 1, Price: 400, Commission: 1, FilledAt: at})
	if err == nil {
		t.Fatal("the engine read a fill of an order it never released")
	}
	return err.Error()
}

// refusedFillLog records a synthetic Boost paper run whose last input is a
// fill the engine refuses, and returns its options and durable log.
func refusedFillLog(t *testing.T) (opts options, refusal string) {
	t.Helper()
	dir := t.TempDir()
	opts = boostOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 3)
	refusal = sendRefusedFill(t, feed, boostSession(2).Add(time.Hour))
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts, refusal
}

// refusalsIn are the records of refused inputs in the log at path.
func refusalsIn(t *testing.T, path string) []journal.Entry {
	t.Helper()
	return slices.DeleteFunc(slices.Clone(recoverFile(t, path).Entries), func(e journal.Entry) bool {
		return e.Envelope.Type != event.InputRefusedEventType
	})
}

// TestALogHoldingARefusedFillResumesUnderTheSameBuild: the engine's durable
// log holds its refusal of a fill in the fill's own group, and the same
// build resumes that log, making the same records again (ADR 0027).
func TestALogHoldingARefusedFillResumesUnderTheSameBuild(t *testing.T) {
	opts, refusal := refusedFillLog(t)
	refusals := refusalsIn(t, opts.logPath)
	if len(refusals) != 1 || refusals[0].Kind != journal.KindDecision || refusals[0].Envelope.CausationID != "fill:refused" {
		t.Fatalf("the log holds %+v, want one record refusing the fill", refusals)
	}
	if !strings.Contains(string(refusals[0].Envelope.Payload), "tw-unknown") || !strings.Contains(refusal, "tw-unknown") {
		t.Errorf("the refusal %q is recorded as %s", refusal, refusals[0].Envelope.Payload)
	}
	asCrashed(t, opts.logPath)
	second := opts
	second.resumePath, second.logPath = opts.logPath, filepath.Join(filepath.Dir(opts.logPath), "second.log")
	second.outPath = filepath.Join(t.TempDir(), "second.jsonl")
	run := resumeEngine(t, second)
	if err := run.stop(); err != nil {
		t.Fatalf("resume: %v\n%s", err, run.out.String())
	}
	if !bytes.HasPrefix(readFile(t, second.logPath), readFile(t, opts.logPath)) {
		t.Fatal("the resumed log does not begin with the log it resumed from")
	}
}

// TestTheDeclaredRefusalRecordPassesALogOfTheRulesBefore: a log recorded
// under 1.42.0, or any rules before it, holds a refused fill with no record of
// the refusal, so this build adds one record: undeclared it fails the shadow
// replay, and with the committed declaration it passes.
func TestTheDeclaredRefusalRecordPassesALogOfTheRulesBefore(t *testing.T) {
	opts, _ := refusedFillLog(t)
	recovery := recoverFile(t, opts.logPath)
	recovery.Entries = slices.DeleteFunc(recovery.Entries, func(e journal.Entry) bool { return e.Envelope.Type == event.InputRefusedEventType })
	for _, rules := range []string{"1.40.0", "1.41.0", "1.42.0"} {
		before := rewriteLog(t, "before-"+rules+".log", recovery, underRules(t, recovery.Header, rules), nil, nil)
		report, err := shadowReplayOf(t, "-repo", filepath.Join("..", ".."), before)
		if err == nil || !strings.Contains(report, "FAIL: 1 undeclared difference(s)") || !strings.Contains(report, event.InputRefusedEventType) {
			t.Fatalf("%s undeclared: %v\n%s", rules, err, report)
		}
		report, err = shadowReplayOf(t, "-repo", filepath.Join("..", ".."), "-expected", refusedReportsExpected, before)
		if err != nil || !strings.Contains(report, "1 declared difference(s)") {
			t.Fatalf("%s declared: %v\n%s", rules, err, report)
		}
	}
}
