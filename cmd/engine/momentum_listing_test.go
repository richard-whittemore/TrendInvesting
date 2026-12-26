package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// trySend sends one input of the given type, stamped as the feed stamps the
// month's, and returns the engine's answer instead of failing on a refusal.
func (f *momentumFeed) trySend(eventType string, version uint32, id string, at time.Time, payload any) error {
	f.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatalf("encode %s: %v", id, err)
	}
	env := event.Envelope{
		ID: id, Type: eventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: version,
		EventTime: at, RecordedAt: at, Sequence: f.sequence, Source: feedSource(f.t, eventType),
		StrategyVersion: f.version, ConfigurationHash: f.hash, PayloadHash: event.HashPayload(raw), Payload: raw,
	}
	reply, err := f.client.Decide(context.Background(), env)
	if err != nil {
		return err
	}
	f.sequence = reply.Sequence + 1
	return nil
}

// A paper IRA's broker snapshot that lists an order the run retired as never
// sent proves the retirement wrong: the engine refuses it, marks it, applies
// no later input, and stops for a person, and neither -resume nor a fresh
// run's -approval starts on that log (ADR 0026, point 2, note of 2026-12-24;
// docs/manual/momentum.md, "IBKR lists an order, and its retirement";
// docs/manual/restart.md, "When the engine refuses a broker snapshot or
// reconciliation").
func TestAListingOfARetiredMomentumOrderStopsTheRunAndBothStarts(t *testing.T) {
	testMomentumListingStop(t, false)
}

// A fresh paper run has no release for the preceding run's retired order
// (ADR 0026, points 2 and 5). Its first snapshot alone must stop both starts.
func TestMomentumListingFromPreviousRunStopsBothStarts(t *testing.T) {
	testMomentumListingStop(t, true)
}

func testMomentumListingStop(t *testing.T, nextRun bool) {
	t.Helper()
	dir := t.TempDir()
	opts, cfg := paperMomentumOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	var buy *event.OrderReleasedPayload
	for _, d := range feed.decisions {
		if d.Type != event.OrderReleasedEventType {
			continue
		}
		var p event.OrderReleasedPayload
		if err := json.Unmarshal(d.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p.Side == event.OrderSideBuy && p.Send {
			buy = &p
			break
		}
	}
	if buy == nil {
		t.Fatal("setup: the month released no buy to send")
	}
	at := time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC)
	retirement := event.OrderRetiredPayload{
		AccountID: buy.AccountID, ClientOrderID: buy.ClientOrderID, InstrumentID: buy.InstrumentID, Side: buy.Side, Quantity: buy.Quantity,
		QuantityScale: buy.QuantityScale, LimitPrice: buy.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "the session was over",
		RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at,
	}
	if err := feed.trySend(event.OrderRetiredEventType, retirement.SchemaVersion(), "retired:"+buy.ClientOrderID, at, retirement); err != nil {
		t.Fatalf("setup: the retirement was refused: %v", err)
	}
	want := "retired as never sent"
	if nextRun {
		_ = feed.client.Close()
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		previous := recoverFile(t, opts.logPath)
		name := filepath.Base(opts.logPath)
		end, err := restart.ReadEndState(previous.Entries, cfg.AccountID, name)
		if err != nil {
			t.Fatal(err)
		}
		approval, err := restart.ProposeApproval(end, restart.ApprovalRequest{
			AccountID: cfg.AccountID, PreviousLog: name, PreviousLogFinalHash: previous.FinalRecordHash,
			ApprovedBy: "owner", ApprovedAt: at.Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		at = at.Add(2 * time.Hour)
		opts.asOf = at.Format(time.RFC3339)
		opts.logPath, opts.outPath = filepath.Join(dir, "second.log"), filepath.Join(dir, "second.journal")
		opts.approvalPath = writeJSON(t, "second.json", approval)
		stop = startEngine(t, opts)
		feed = newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
		want = "this run has no release for " + buy.ClientOrderID
	}
	listing := event.BrokerSnapshotPayload{
		AccountID: buy.AccountID, AsOf: at.Add(time.Minute), MarketOpen: true, Unreadable: []string{}, NetLiquidation: 10000, ExcessLiquidity: 10000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{{BrokerOrderID: "ib-1", ClientOrderID: buy.ClientOrderID,
			InstrumentID: buy.InstrumentID, Side: buy.Side, Status: event.BrokerOrderWorking, RemainingQuantity: buy.Quantity}},
	}
	if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:listed", at.Add(time.Minute), listing); err == nil ||
		!strings.Contains(err.Error(), want) {
		t.Fatalf("the listing = %v, want %s", err, want)
	}
	later := listing
	later.OpenOrders = []event.BrokerOrder{}
	if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:later", at.Add(2*time.Minute), later); err == nil {
		t.Error("an input after the refused listing was applied")
	}
	_ = feed.client.Close()
	var failed *event.ProcessingFailedError
	if err := stop(); !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("run = %v, want the refusal to stop it", err)
	}

	log := recoverFile(t, opts.logPath)
	last := log.Entries[len(log.Entries)-1]
	if before := log.Entries[len(log.Entries)-2]; before.Envelope.ID != "broker:listed" || last.Envelope.Type != event.InputRefusedEventType ||
		!strings.Contains(journal.Refusals(log.Entries)[len(log.Entries)-2].Reason, buy.ClientOrderID) {
		t.Fatalf("the log ends %s %s, %s; want the listing and its mark naming %s", before.Envelope.Type, before.Envelope.ID, last.Envelope.Type, buy.ClientOrderID)
	}

	input := log.Entries[len(log.Entries)-2].Envelope
	reason, err := event.RefusalMarkReason(input, last.Envelope)
	if err != nil || last.Envelope.ID != "input-refused:"+input.ID || last.Envelope.SchemaVersion != 1 || !strings.Contains(reason, want) {
		t.Errorf("snapshot refusal = %q, %v, want a matching v1 mark with %q", reason, err, want)
	}
	if report, err := shadowReplayOf(t, opts.logPath); err == nil || !strings.Contains(report, "stopped:") || !strings.Contains(report, input.ID) || strings.Contains(report, "undeclared difference") {
		t.Errorf("shadow replay = %v, want a stop at the listing: %s", err, report)
	}

	resume := momentumOptions(t, dir)
	resume.mode, resume.configPath, resume.resumePath = modePaper, opts.configPath, opts.logPath
	resume.outPath, resume.logPath = filepath.Join(dir, "resume.journal"), filepath.Join(dir, "resume.log")
	refuse(t, "resume", resume, "the run stopped for a person")

	fresh := momentumOptions(t, dir)
	fresh.mode, fresh.configPath, fresh.asOf = modePaper, opts.configPath, "2025-02-03T21:00:00Z"
	fresh.outPath, fresh.logPath = filepath.Join(dir, "fresh.journal"), filepath.Join(dir, "fresh.log")
	fresh.approvalPath = writeJSON(t, "fresh-approval.json", event.OperatorRunApprovedPayload{
		AccountID: cfg.AccountID, PreviousLog: filepath.Base(opts.logPath), PreviousLogFinalHash: log.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC), Momentum: &event.MomentumStateInForce{},
	})
	refuse(t, "fresh run", fresh, "the run stopped for a person")
}

// Boost and Momentum carry separate rules versions (ADR 0016): Momentum's
// 1.48.0 boundary is ADR 0026 points 2 and 5; Boost's 1.49.0 is ADR 0019,
// note of 2026-12-25; Boost's 1.50.0 and Momentum's 1.51.0 refuse an input
// that repeats a key at any depth (ADR 0027, "How it is read"); Momentum's
// 1.52.0 is the cash-account rule (ADR 0026, amendment of 2026-12-25);
// Boost's 1.53.0 refuses a joint listing of an order it retired as never
// sent (ADR 0026, note of 2026-12-26).
func TestMomentumListingRulesByStrategy(t *testing.T) {
	for id, want := range map[string]string{"boost": "1.53.0", "momentum": "1.52.0"} {
		if got := currentRulesOf(t, id); got != want {
			t.Errorf("%s rules = %s, want %s", id, got, want)
		}
	}
}

// A changed delivery under a committed ID never reaches Momentum. The same
// listing under a new ID stops even after resume (ADR 0027, re-delivery on
// request and section 6, ADR 0026 points 2 and 5).
func TestMomentumListingRedeliveryAndResume(t *testing.T) {
	dir := t.TempDir()
	opts, cfg := paperMomentumOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	at := time.Date(2025, time.January, 3, 15, 0, 0, 0, time.UTC)
	p := event.BrokerSnapshotPayload{AccountID: cfg.AccountID, AsOf: at, MarketOpen: true,
		NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	send := func(id string) error {
		return feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, id, at, p)
	}
	for range 2 {
		feed.sequence = approvalSequence + 1
		if err := send("broker:first"); err != nil {
			t.Fatal(err)
		}
	}
	p.OpenOrders = []event.BrokerOrder{{BrokerOrderID: "broker", ClientOrderID: "tw-old", InstrumentID: "AAA",
		Side: event.OrderSideBuy, Status: event.BrokerOrderWorking, RemainingQuantity: 1}}
	feed.sequence = approvalSequence + 1
	if err := send("broker:first"); err == nil || !strings.Contains(err.Error(), "committed with different content") {
		t.Fatalf("changed delivery = %v", err)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	resume := momentumOptions(t, dir)
	resume.mode, resume.configPath, resume.resumePath = modePaper, opts.configPath, asCrashed(t, opts.logPath)
	resume.outPath, resume.logPath = filepath.Join(dir, "resume.journal"), filepath.Join(dir, "resume.log")
	stop = startEngine(t, resume)
	feed = newMomentumFeed(t, resume.socketPath, cfg, "test-build", approvalSequence+2)
	const id = "ibkr:account.broker.snapshot:second"
	at = at.Add(time.Minute)
	p.AsOf = at
	if err := send(id); err == nil || !strings.Contains(err.Error(), "this run has no release for tw-old") {
		t.Fatalf("new listing after resume = %v", err)
	}
	_ = feed.client.Close()
	var failed *event.ProcessingFailedError
	if err := stop(); !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("stop = %v", err)
	}

	// The earlier rules accepted this snapshot. Declaring its new mark
	// cannot make a stopped replay pass (docs/manual/shadow-replay.md).
	log := recoverFile(t, resume.logPath)
	log.Entries = log.Entries[:len(log.Entries)-1]
	unmarked := rewriteLog(t, "unmarked.log", log, log.Header, nil, nil)
	retry := momentumOptions(t, filepath.Dir(unmarked))
	retry.mode, retry.configPath, retry.resumePath = modePaper, opts.configPath, unmarked
	if got := refusal(t, retry); !strings.Contains(got, id+" did not reproduce") {
		t.Errorf("unmarked listing resumed without the expected divergence: %s", got)
	}

	before := rewriteLog(t, "before.log", log, underRules(t, log.Header, "1.47.0"), nil, nil)
	report, err := shadowReplayOf(t, "-repo", filepath.Join("..", ".."), "-expected",
		filepath.Join("testdata", "shadow-replay-declared", "1.48.0.json"), before)
	if err == nil || !strings.Contains(report, "stopped:") || !strings.Contains(report, "  declared difference: account") ||
		!strings.Contains(report, "input-refused:"+id) {
		t.Fatalf("expected a declared mark and a stopped replay, got %v\n%s", err, report)
	}
}
