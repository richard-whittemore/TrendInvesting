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
	listing := event.BrokerSnapshotPayload{
		AccountID: buy.AccountID, AsOf: at.Add(time.Minute), MarketOpen: true, Unreadable: []string{}, NetLiquidation: 10000, ExcessLiquidity: 10000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{{BrokerOrderID: "ib-1", ClientOrderID: buy.ClientOrderID,
			InstrumentID: buy.InstrumentID, Side: buy.Side, Status: event.BrokerOrderWorking, RemainingQuantity: buy.Quantity}},
	}
	if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:listed", at.Add(time.Minute), listing); err == nil ||
		!strings.Contains(err.Error(), "retired as never sent") {
		t.Fatalf("the listing = %v, want it refused", err)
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
