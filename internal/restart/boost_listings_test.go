package restart_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// boostOrderReleased is a Boost sell of order client the run released.
func boostOrderReleased(t *testing.T, client string) journal.Entry {
	return recorded(t, journal.KindDecision, "order-released:"+client, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, event.OrderReleasedPayload{
		AccountID: "joint", PlanID: "order-planned:" + client, Tag: "session:1", ClientOrderID: client, InstrumentID: "SPY", Side: event.OrderSideSell,
		Quantity: 5, LimitPrice: 90, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 90, OrdersInDecision: 1},
	})
}

// boostListing is a full broker snapshot of account listing order client
// working at IBKR on instrument.
func boostListing(t *testing.T, client, account, instrument string) journal.Entry {
	return recorded(t, journal.KindInput, "broker:"+account+":"+client, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, event.BrokerSnapshotPayload{
		AccountID: account, AsOf: time.Date(2026, time.October, 17, 15, 0, 0, 0, time.UTC), MarketOpen: true, Unreadable: []string{}, NetLiquidation: 10000, ExcessLiquidity: 10000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{{BrokerOrderID: "7", ClientOrderID: client, InstrumentID: instrument,
			Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 5}}})
}

// TestABoostLogListingARetiredOrderUnmarkedIsRefused: a Boost log that
// holds a broker snapshot listing, by account, client order ID and
// instrument, an order it released and then retired as never sent is
// refused by the read-back even without the run's refusal mark, as a stop
// before the mark leaves it, so `operator approve -log` and a fresh run's
// -approval stop for a person on it (ADR 0026, note of 2026-12-26; fail
// closed, AGENTS.md). A listing of another account or instrument, or one
// before the retirement, is not refused.
func TestABoostLogListingARetiredOrderUnmarkedIsRefused(t *testing.T) {
	const client = "tw-1"
	refused := started(boostOrderReleased(t, client), retiredEntry(t, client), boostListing(t, client, "joint", "SPY"))
	for name, read := range map[string]func([]journal.Entry) error{
		"CheckBoostListings": func(e []journal.Entry) error { return restart.CheckBoostListings(e, "run-1.log") },
		"ReadEndState":       func(e []journal.Entry) error { _, err := restart.ReadEndState(e, "joint", "run-1.log"); return err },
	} {
		if err := read(refused); err == nil || !strings.Contains(err.Error(), client) || !strings.Contains(err.Error(), "retired as never sent") ||
			!strings.Contains(err.Error(), "run-1.log") || !strings.Contains(err.Error(), "docs/manual/boost.md") {
			t.Errorf("%s of the unmarked listing = %v, want a refusal naming %s as retired as never sent in run-1.log", name, err, client)
		}
		for label, entries := range map[string][]journal.Entry{
			"other account":     started(boostOrderReleased(t, client), retiredEntry(t, client), boostListing(t, client, "other", "SPY")),
			"other instrument":  started(boostOrderReleased(t, client), retiredEntry(t, client), boostListing(t, client, "joint", "QQQ")),
			"before retirement": started(boostOrderReleased(t, client), boostListing(t, client, "joint", "SPY")),
		} {
			if err := read(entries); err != nil {
				t.Errorf("%s, %s: = %v, want no refusal", name, label, err)
			}
		}
	}
}

// TestCheckBoostListingsRefusesAnUndecodableRelease: a release record it
// must read and cannot decode refuses, naming it and the log, never nil
// (fail closed, AGENTS.md).
func TestCheckBoostListingsRefusesAnUndecodableRelease(t *testing.T) {
	broken := boostOrderReleased(t, "tw-1")
	broken.Envelope.Payload = json.RawMessage(`not json`)
	if err := restart.CheckBoostListings(started(broken), "run-1.log"); err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
		t.Errorf("CheckBoostListings = %v, want a refusal naming %s in run-1.log", err, broken.Envelope.ID)
	}
}

// recoveredRetirement is a recovered strategy.targets.decided input, the
// earlier run's decision a run restarted from, recording order client as
// retired as never sent (BoostFigures.RetiredOrders).
func recoveredRetirement(t *testing.T, client string) journal.Entry {
	t.Helper()
	closed := time.Date(2026, time.October, 16, 20, 0, 0, 0, time.UTC)
	return recorded(t, journal.KindInput, "targets-decided:joint:recovered", event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, event.TargetsDecidedPayload{
		AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: closed, SessionPeriodEnd: closed,
		Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 1}},
		Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100, RetiredOrders: []event.BoostRetiredOrder{{
			ClientOrderID: client, Side: event.OrderSideSell, Released: 5, LimitPrice: 90, RetiredAt: closed}}},
	})
}

// TestABoostLogListingAnOrderARecoveredDecisionRetiredIsRefused: the engine
// restores a recovered decision's retired orders as released and retired,
// and refuses a later listing of one, so the read-back refuses that listing
// unmarked too; a listing of another account's order of the same ID is not
// refused (ADR 0026, point 5 and note of 2026-12-26; fail closed,
// AGENTS.md).
func TestABoostLogListingAnOrderARecoveredDecisionRetiredIsRefused(t *testing.T) {
	const client = "tw-1"
	err := restart.CheckBoostListings(started(recoveredRetirement(t, client), boostListing(t, client, "joint", "SPY")), "run-1.log")
	if err == nil || !strings.Contains(err.Error(), client) || !strings.Contains(err.Error(), "retired as never sent") {
		t.Errorf("CheckBoostListings = %v, want a refusal naming %s as retired as never sent", err, client)
	}
	if err := restart.CheckBoostListings(started(recoveredRetirement(t, client), boostListing(t, client, "other", "SPY")), "run-1.log"); err != nil {
		t.Errorf("CheckBoostListings of another account's listing = %v, want no refusal", err)
	}
	broken := recoveredRetirement(t, client)
	broken.Envelope.Payload = json.RawMessage(`not json`)
	if err := restart.CheckBoostListings(started(broken), "run-1.log"); err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) {
		t.Errorf("CheckBoostListings of an undecodable recovered decision = %v, want a refusal naming %s", err, broken.Envelope.ID)
	}
}

// TestCheckBoostListingsRefusesAnUndecodableSnapshot: a broker snapshot it
// cannot decode may list a retired order the engine refused, so it refuses,
// naming the snapshot and the log, never nil (fail closed, AGENTS.md).
func TestCheckBoostListingsRefusesAnUndecodableSnapshot(t *testing.T) {
	broken := boostListing(t, "tw-1", "joint", "SPY")
	broken.Envelope.Payload = json.RawMessage(`{"account_id":"joint","open_orders":"x"}`)
	if err := restart.CheckBoostListings(started(broken), "run-1.log"); err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
		t.Errorf("CheckBoostListings = %v, want a refusal naming %s in run-1.log", err, broken.Envelope.ID)
	}
	// A field of the wrong type elsewhere hides no row listing a retired
	// order.
	mistyped := boostListing(t, "tw-1", "joint", "SPY")
	mistyped.Envelope.Payload = json.RawMessage(`{"account_id":"joint","net_liquidation":"x","open_orders":[{"client_order_id":"tw-1","instrument_id":"SPY"}]}`)
	if err := restart.CheckBoostListings(started(boostOrderReleased(t, "tw-1"), retiredEntry(t, "tw-1"), mistyped), "run-1.log"); err == nil || !strings.Contains(err.Error(), "retired as never sent") {
		t.Errorf("CheckBoostListings of a mistyped snapshot listing tw-1 = %v, want a refusal of the retired listing", err)
	}
}

// TestCheckBoostListingsRefusesASnapshotItCannotFullyRead: a broker
// snapshot at a schema version this build does not read, with a null
// payload, with no account or with no readable list of open orders may list
// a retired order the engine refused, so it refuses, naming the snapshot and
// the log, never read as listing nothing (ADR 0026, clarification of
// 2026-12-26; ADR 0015; fail closed, AGENTS.md).
func TestCheckBoostListingsRefusesASnapshotItCannotFullyRead(t *testing.T) {
	for name, tc := range map[string]struct {
		version uint32
		payload string
	}{
		"null payload":       {event.BrokerSnapshotSchemaVersion, `null`},
		"no account_id":      {event.BrokerSnapshotSchemaVersion, `{"open_orders":[{"client_order_id":"tw-1","instrument_id":"SPY"}]}`},
		"empty account_id":   {event.BrokerSnapshotSchemaVersion, `{"account_id":"","open_orders":[]}`},
		"null open_orders":   {event.BrokerSnapshotSchemaVersion, `{"account_id":"joint","unreadable":[],"open_orders":null}`},
		"absent open_orders": {event.BrokerSnapshotSchemaVersion, `{"account_id":"joint","unreadable":[]}`},
		"unread version 99":  {99, `{"account":"joint","orders":[{"client_order_id":"tw-1","instrument_id":"SPY"}]}`},
	} {
		snapshot := boostListing(t, "tw-1", "joint", "SPY")
		snapshot.Envelope.SchemaVersion = tc.version
		snapshot.Envelope.Payload = json.RawMessage(tc.payload)
		err := restart.CheckBoostListings(started(boostOrderReleased(t, "tw-1"), retiredEntry(t, "tw-1"), snapshot), "run-1.log")
		if err == nil || !strings.Contains(err.Error(), snapshot.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
			t.Errorf("%s: CheckBoostListings = %v, want a refusal naming %s in run-1.log", name, err, snapshot.Envelope.ID)
		}
	}
}

// TestCheckBoostListingsReadsASnapshotListingNoOrders: a snapshot that
// lists no open order ([]), or whose open orders IBKR could not supply and
// that says so, lists no retired order and is read normally.
func TestCheckBoostListingsReadsASnapshotListingNoOrders(t *testing.T) {
	for name, payload := range map[string]string{
		"empty list":         `{"account_id":"joint","unreadable":[],"open_orders":[]}`,
		"unreadable, null":   `{"account_id":"joint","unreadable":["open-orders"],"open_orders":null}`,
		"unreadable, absent": `{"account_id":"joint","unreadable":["open-orders"]}`,
	} {
		snapshot := boostListing(t, "tw-1", "joint", "SPY")
		snapshot.Envelope.Payload = json.RawMessage(payload)
		if err := restart.CheckBoostListings(started(boostOrderReleased(t, "tw-1"), retiredEntry(t, "tw-1"), snapshot), "run-1.log"); err != nil {
			t.Errorf("%s: CheckBoostListings = %v, want no refusal", name, err)
		}
	}
}

// TestCheckBoostListingsNamesNoRebalance: a Boost log has no rebalance in
// progress, so the refusals of a listing and of an undecodable release name
// none, and point to Boost's remedy, not Momentum's.
func TestCheckBoostListingsNamesNoRebalance(t *testing.T) {
	broken := boostOrderReleased(t, "tw-1")
	broken.Envelope.Payload = json.RawMessage(`not json`)
	for name, entries := range map[string][]journal.Entry{
		"listing": started(boostOrderReleased(t, "tw-1"), retiredEntry(t, "tw-1"), boostListing(t, "tw-1", "joint", "SPY")),
		"release": started(broken),
	} {
		err := restart.CheckBoostListings(entries, "run-1.log")
		if err == nil || !strings.HasPrefix(err.Error(), "engine: run-1.log cannot be read back: ") || strings.Contains(err.Error(), "rebalance") || strings.Contains(err.Error(), "momentum.md") {
			t.Errorf("%s: CheckBoostListings = %v, want \"engine: run-1.log cannot be read back: ...\" naming no rebalance and no Momentum remedy", name, err)
		}
	}
}
