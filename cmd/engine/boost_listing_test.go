package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// A paper Boost broker snapshot of the joint account that lists an order the
// run retired as never sent proves the retirement wrong: the engine refuses
// it, marks it, applies no later input, and stops for a person, so the
// margin account's sale back to 98% and exit do not run until a person acts.
// Neither -resume nor a fresh run's -approval starts on that log, a log
// holding the listing without its mark does not resume, and a replay of the
// log under the earlier rules stops at the listing (ADR 0026, note of
// 2026-12-26; docs/manual/boost.md, "IBKR lists a retired order";
// docs/manual/restart.md, "When the engine refuses a broker snapshot or
// reconciliation").
func TestAListingOfARetiredBoostOrderStopsTheRunAndBothStarts(t *testing.T) {
	dir := t.TempDir()
	opts, cfg := paperBoostOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
	session := feedUntilReleased(t, feed)
	order := feed.released[0]
	at := boostSession(session).Add(time.Minute)
	retirement := event.OrderRetiredPayload{
		AccountID: order.AccountID, ClientOrderID: order.ClientOrderID, InstrumentID: order.InstrumentID, Side: order.Side,
		QuantityScale: order.QuantityScale, Quantity: order.Quantity, LimitPrice: order.LimitPrice, Reason: event.OrderRetiredSessionOver,
		Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at,
	}
	if err := feed.trySend(event.OrderRetiredEventType, retirement.SchemaVersion(), "retired:"+order.ClientOrderID, at, retirement); err != nil {
		t.Fatalf("setup: the retirement was refused: %v", err)
	}
	at = at.Add(time.Minute)
	listing := event.BrokerSnapshotPayload{
		AccountID: order.AccountID, AsOf: at, MarketOpen: true, Unreadable: []string{}, NetLiquidation: 10000, ExcessLiquidity: 10000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{{BrokerOrderID: "ib-1", ClientOrderID: order.ClientOrderID,
			InstrumentID: order.InstrumentID, Side: order.Side, Status: event.BrokerOrderWorking, RemainingQuantity: order.Quantity}},
	}
	const want = "retired as never sent"
	if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:listed", at, listing); err == nil ||
		!strings.Contains(err.Error(), want) {
		t.Fatalf("the listing = %v, want it refused as %s", err, want)
	}
	later := listing
	later.AsOf, later.OpenOrders = at.Add(time.Minute), []event.BrokerOrder{}
	if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:later", at.Add(time.Minute), later); err == nil {
		t.Error("an input after the refused listing was applied")
	}
	_ = feed.client.Close()
	var failed *event.ProcessingFailedError
	if err := stop(); !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("run = %v, want the refusal to stop it", err)
	}

	log := recoverFile(t, opts.logPath)
	last, input := log.Entries[len(log.Entries)-1], log.Entries[len(log.Entries)-2].Envelope
	if input.ID != "broker:listed" || last.Envelope.Type != event.InputRefusedEventType {
		t.Fatalf("the log ends %s %s, %s; want the listing and its mark", input.Type, input.ID, last.Envelope.Type)
	}
	reason, err := event.RefusalMarkReason(input, last.Envelope)
	if err != nil || last.Envelope.SchemaVersion != 1 || !strings.Contains(reason, order.ClientOrderID) || !strings.Contains(reason, want) {
		t.Errorf("snapshot refusal = %q, %v, want a v1 mark naming %s as %s", reason, err, order.ClientOrderID, want)
	}

	resume := boostOptions(t, dir)
	resume.mode, resume.configPath, resume.resumePath = modePaper, opts.configPath, opts.logPath
	resume.outPath, resume.logPath = filepath.Join(dir, "resume.journal"), filepath.Join(dir, "resume.log")
	refuse(t, "resume", resume, "the run stopped for a person")

	fresh := boostOptions(t, dir)
	fresh.mode, fresh.configPath = modePaper, opts.configPath
	fresh.outPath, fresh.logPath = filepath.Join(dir, "fresh.journal"), filepath.Join(dir, "fresh.log")
	fresh.approvalPath = writeJSON(t, "fresh-approval.json", event.OperatorRunApprovedPayload{
		AccountID: cfg.AccountID, PreviousLog: filepath.Base(opts.logPath), PreviousLogFinalHash: log.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: at.Add(time.Hour), Boost: event.BoostStateInForce{Latched: new(false)},
	})
	refuse(t, "fresh run", fresh, "the run stopped for a person")
	// `operator approve -log` reads the log's end state by
	// restart.ReadEndState, which refuses the marked listing too, in its own
	// wording: a Boost log has no rebalance in progress.
	if _, err := restart.ReadEndState(log.Entries, cfg.AccountID, filepath.Base(opts.logPath)); err == nil ||
		!strings.Contains(err.Error(), order.ClientOrderID) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "rebalance") {
		t.Errorf("the end state of the marked log = %v, want a refusal naming %s as %s and no rebalance", err, order.ClientOrderID, want)
	}

	// A log holding the listing without its mark (a stop before the mark was
	// written, or an older build's log) does not resume: this build refuses
	// the listing, so the replay diverges (ADR 0027).
	unmarkedLog := log
	unmarkedLog.Entries = log.Entries[:len(log.Entries)-1]
	unmarked := rewriteLog(t, "unmarked.log", unmarkedLog, unmarkedLog.Header, nil, nil)
	retry := boostOptions(t, filepath.Dir(unmarked))
	retry.mode, retry.configPath, retry.resumePath = modePaper, opts.configPath, unmarked
	if got := refusal(t, retry); !strings.Contains(got, "broker:listed did not reproduce") {
		t.Errorf("an unmarked listing resumed without the expected divergence: %s", got)
	}
	// Nor does a fresh run start after it: the read-back applies the same
	// listing rule to the log, so a fresh -approval and `operator approve
	// -log`, whose end-state read is restart.ReadEndState, both stop for a
	// person, as on the marked log (ADR 0026, note of 2026-12-26).
	unmarkedRecovery := recoverFile(t, unmarked)
	if _, err := restart.ReadEndState(unmarkedRecovery.Entries, cfg.AccountID, filepath.Base(unmarked)); err == nil ||
		!strings.Contains(err.Error(), order.ClientOrderID) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "rebalance") {
		t.Errorf("the end state of the unmarked log = %v, want a refusal naming %s as %s and no rebalance", err, order.ClientOrderID, want)
	}
	freshAfter := boostOptions(t, filepath.Dir(unmarked))
	freshAfter.mode, freshAfter.configPath, freshAfter.asOf = modePaper, opts.configPath, laterAsOf
	freshAfter.outPath, freshAfter.logPath = filepath.Join(filepath.Dir(unmarked), "fresh.journal"), filepath.Join(filepath.Dir(unmarked), "fresh.log")
	freshAfter.approvalPath = writeJSON(t, "fresh-after-unmarked.json", event.OperatorRunApprovedPayload{
		AccountID: cfg.AccountID, PreviousLog: filepath.Base(unmarked), PreviousLogFinalHash: unmarkedRecovery.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: at.Add(time.Hour), Boost: event.BoostStateInForce{Latched: new(false)},
	})
	refuse(t, "fresh run after the unmarked log", freshAfter, want)

	// Under the earlier rules the listing was read; replayed on this build
	// it stops, and no declaration can make it pass (docs/manual/shadow-replay.md).
	before := rewriteLog(t, "before.log", unmarkedLog, underRules(t, unmarkedLog.Header, "1.50.0"), nil, nil)
	if report, err := shadowReplayOf(t, before); err == nil || !strings.Contains(report, "stopped:") || !strings.Contains(report, "broker:listed") {
		t.Errorf("shadow replay of the 1.50.0 log = %v, want a stop at the listing:\n%s", err, report)
	}
}
