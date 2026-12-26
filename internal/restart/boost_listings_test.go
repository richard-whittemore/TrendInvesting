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
