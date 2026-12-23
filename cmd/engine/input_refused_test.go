package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	orderreport "github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// Under 1.46.0 the IRA could retire an order IBKR had listed. Replaying
// that retirement adds one refusal (ADR 0026, point 2, note of 2026-12-18).
func TestShadowReplayDeclaresListedIRARetirement(t *testing.T) {
	run := newReleasingRun(t, event.TargetWeightStrategyMomentum, t.TempDir())
	stop := startEngine(t, run.opts)
	client, next, o, at := run.release(run.opts.socketPath)
	send := func(kind string, version uint32, id string, payload any) error {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		reply, err := client.Decide(context.Background(), event.Envelope{
			ID: id, Type: kind, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: version,
			EventTime: at, RecordedAt: at, Sequence: next, Source: feedSource(t, kind),
			StrategyVersion: run.version, ConfigurationHash: run.hash, PayloadHash: event.HashPayload(raw), Payload: raw,
		})
		next = reply.Sequence + 1
		return err
	}
	err := send(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:listed", event.BrokerSnapshotPayload{
		AccountID: o.AccountID, AsOf: at, NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{},
		OpenOrders: []event.BrokerOrder{{BrokerOrderID: "ib-1", ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
			Side: o.Side, RemainingQuantity: o.Quantity, Status: event.BrokerOrderWorking}},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := "order-retired:" + o.ClientOrderID
	err = send(event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, id, event.OrderRetiredPayload{
		AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
		Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over",
		RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at,
	})
	if err == nil || !strings.Contains(err.Error(), "a venue record names") {
		t.Fatalf("retirement of the listed order: %v", err)
	}
	_ = client.Close()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	r := recoverFile(t, run.opts.logPath)
	end, err := restart.ReadEndState(r.Entries, o.AccountID, "run.log")
	if err != nil || end.Rebalance == nil || !slices.Contains(end.Rebalance.ClientOrderIDs, o.ClientOrderID) {
		t.Fatalf("restart lost the listed order: %+v, %v", end.Rebalance, err)
	}

	// The old engine accepted the retirement and emitted nothing for it.
	r.Entries = slices.DeleteFunc(r.Entries, func(e journal.Entry) bool { return e.Envelope.ID == "input-refused:"+id })
	before := rewriteLog(t, "before.log", r, underRules(t, r.Header, "1.46.0"), nil, nil)
	entries := recoverFile(t, before).Entries
	old, err := restart.ReadEndState(entries, o.AccountID, "before.log")
	if err != nil || old.Rebalance == nil || !slices.Equal(old.Rebalance.ClientOrderIDs, end.Rebalance.ClientOrderIDs) {
		t.Errorf("1.46.0 restart lost the listed order: %+v, %v", old.Rebalance, err)
	}
	approval := event.OperatorRunApprovedPayload{AccountID: o.AccountID, Momentum: &event.MomentumStateInForce{RebalanceInProgress: end.Rebalance}}
	if err := restart.CheckRebalanceInProgress(entries, approval, "before.log"); err != nil {
		t.Errorf("approval carrying the listed order: %v", err)
	}
	omitted := *end.Rebalance
	omitted.ClientOrderIDs = slices.DeleteFunc(slices.Clone(omitted.ClientOrderIDs), func(id string) bool { return id == o.ClientOrderID })
	approval.Momentum.RebalanceInProgress = &omitted
	if err := restart.CheckRebalanceInProgress(entries, approval, "before.log"); err == nil || !strings.Contains(err.Error(), o.ClientOrderID) {
		t.Errorf("approval omitting the listed order: %v", err)
	}
	orders, _, err := orderreport.OrderLifecycles(entries, event.TargetWeightStrategyMomentum)
	if err != nil || !slices.ContainsFunc(orders, func(order orderreport.Order) bool {
		return order.ClientOrderID == o.ClientOrderID && order.State == orderreport.LifecycleReleased
	}) {
		t.Errorf("1.46.0 report lost the listed release: %v", err)
	}

	repo := filepath.Join("..", "..")
	report, err := shadowReplayOf(t, "-repo", repo, before)
	if err == nil || !strings.Contains(report, "FAIL: 1 undeclared difference(s)") || !strings.Contains(report, "input-refused:"+id) {
		t.Fatalf("undeclared: %v\n%s", err, report)
	}
	expected := filepath.Join("testdata", "shadow-replay-declared", "1.47.0.json")
	report, err = shadowReplayOf(t, "-repo", repo, "-expected", expected, before)
	if err != nil || !strings.Contains(report, "1 declared difference(s)") {
		t.Fatalf("declared: %v\n%s", err, report)
	}
}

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
