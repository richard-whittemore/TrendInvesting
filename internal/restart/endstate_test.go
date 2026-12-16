package restart_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// recorded is a journal entry of kind holding p as eventType, under id.
func recorded(t *testing.T, kind, id, eventType string, version uint32, p any) journal.Entry {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return journal.Entry{Kind: kind, Envelope: event.Envelope{ID: id, Type: eventType, SchemaVersion: version, Payload: raw}}
}

func killSwitchEntry(t *testing.T, id string, engaged bool) journal.Entry {
	return recorded(t, journal.KindInput, id, event.KillSwitchEventType, event.KillSwitchSchemaVersion, event.KillSwitchPayload{
		AccountID: "joint", AsOf: time.Date(2026, time.October, 17, 14, 0, 0, 0, time.UTC), Engaged: engaged, Operator: "owner", Detail: "x",
	})
}

// otherKillSwitchEntry is a kill switch for account, which may be another
// account than the log's.
func otherKillSwitchEntry(t *testing.T, id, account string, engaged bool) journal.Entry {
	return recorded(t, journal.KindInput, id, event.KillSwitchEventType, event.KillSwitchSchemaVersion, event.KillSwitchPayload{
		AccountID: account, AsOf: time.Date(2026, time.October, 17, 14, 0, 0, 0, time.UTC), Engaged: engaged, Operator: "owner", Detail: "x",
	})
}

// backdatedKillSwitchEntry is a kill switch for the log's account stating a
// time before killSwitchEntry's.
func backdatedKillSwitchEntry(t *testing.T, id string, engaged bool) journal.Entry {
	return recorded(t, journal.KindInput, id, event.KillSwitchEventType, event.KillSwitchSchemaVersion, event.KillSwitchPayload{
		AccountID: "joint", AsOf: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC), Engaged: engaged, Operator: "owner", Detail: "x",
	})
}

// incidentSale is a planned sale back to 98% under the incident's tag.
func incidentSale(t *testing.T, tag string) journal.Entry {
	return recorded(t, journal.KindDecision, "order-planned:sale", event.OrderPlannedEventType, event.OrderPlannedSafetyVersion, event.OrderPlannedPayload{
		AccountID: "joint", Tag: tag, ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90,
		Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, NetLiquidation: 4000, HeldQuantity: 5, ReferencePrice: 90, PriceBand: 0.05,
		Sale: event.SaleFigures{Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, SnapshotID: "broker:1", ToTarget: 5, WithinHolding: 5, NeverBelow: 5},
	})
}

// saleReleased is the release of order client, a sale of 5 SPY at 90.
func saleReleased(t *testing.T, client string) journal.Entry {
	return recorded(t, journal.KindDecision, "order-released:"+client, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, event.OrderReleasedPayload{
		AccountID: "joint", PlanID: "order-planned:" + client, Tag: incidentID, ClientOrderID: client, InstrumentID: "SPY", Side: event.OrderSideSell,
		Quantity: 5, LimitPrice: 90, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 90, OrdersInDecision: 1},
	})
}

// saleReported is a venue's report on order client, which names it.
func saleReported(t *testing.T, client string) journal.Entry {
	return recorded(t, journal.KindInput, "lifecycle:"+client, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, event.LimitOrderLifecyclePayload{
		AccountID: "joint", ClientOrderID: client, OrderID: "ib-1", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.OrderLifecycleStatusSubmitted,
		Quantity: 5, LimitPrice: 90, OccurredAt: time.Date(2026, time.October, 17, 13, 30, 0, 0, time.UTC),
	})
}

func saleWithheldEntry(t *testing.T, tag, reason string) journal.Entry {
	return recorded(t, journal.KindDecision, "sale-withheld:"+reason, event.SaleWithheldEventType, event.SaleWithheldSchemaVersion, event.SaleWithheldPayload{
		AccountID: "joint", Tag: tag, ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Reason: reason,
		Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, Detail: "x",
	})
}

const incidentID = "engine-state:joint:1"

// retiredEntry is the adapter's retirement of order client as never sent.
func retiredEntry(t *testing.T, client string) journal.Entry {
	return recorded(t, journal.KindInput, "retired:"+client, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, event.OrderRetiredPayload{
		AccountID: "joint", ClientOrderID: client, InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90,
		Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter,
		RetiredAt: time.Date(2026, time.October, 17, 14, 0, 0, 0, time.UTC),
	})
}

// saleListed is a broker snapshot listing order client open at IBKR.
func saleListed(t *testing.T, client string) journal.Entry {
	return recorded(t, journal.KindInput, "broker:"+client, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, map[string]any{
		"account_id": "joint", "open_orders": []map[string]any{{"broker_order_id": "7", "client_order_id": client, "instrument_id": "SPY"}},
	})
}

// saleCleared is the owner's clearance of order client as never sent.
func saleCleared(t *testing.T, client string) journal.Entry {
	return recorded(t, journal.KindInput, "cleared:"+client, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, map[string]any{
		"account_id": "joint", "client_order_ids": []string{client},
	})
}

// otherRetiredEntry is a retirement of order client for account, of
// quantity shares.
func otherRetiredEntry(t *testing.T, client, account string, quantity int64) journal.Entry {
	return recorded(t, journal.KindInput, "retired:"+client, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, event.OrderRetiredPayload{
		AccountID: account, ClientOrderID: client, InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: quantity, LimitPrice: 90,
		Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter,
		RetiredAt: time.Date(2026, time.October, 17, 14, 0, 0, 0, time.UTC),
	})
}

// reportOn is a venue's report on order client for account, of quantity
// shares.
func reportOn(t *testing.T, client, account string, quantity int64) journal.Entry {
	return recorded(t, journal.KindInput, "lifecycle:"+account+":"+client, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, event.LimitOrderLifecyclePayload{
		AccountID: account, ClientOrderID: client, OrderID: "ib-1", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.OrderLifecycleStatusSubmitted,
		Quantity: quantity, LimitPrice: 90, OccurredAt: time.Date(2026, time.October, 17, 13, 30, 0, 0, time.UTC),
	})
}

// fillOf is a venue's execution of one share of order client for account.
func fillOf(t *testing.T, client, account string) journal.Entry {
	return recorded(t, journal.KindInput, "fill:"+account+":"+client, event.FillEventType, event.FillTargetWeightVersion, event.TargetWeightFillPayload{
		AccountID: account, ClientOrderID: client, FillID: "x-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 1, Price: 90,
		FilledAt: time.Date(2026, time.October, 17, 13, 30, 0, 0, time.UTC),
	})
}

// listingOf is account's broker snapshot listing order client open under
// instrument.
func listingOf(t *testing.T, client, account, instrument string) journal.Entry {
	return recorded(t, journal.KindInput, "broker:"+account+":"+client, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, map[string]any{
		"account_id": account, "open_orders": []map[string]any{{"broker_order_id": "7", "client_order_id": client, "instrument_id": instrument}},
	})
}

// incidentSaleAgain is the incident's sale attempted again, after an
// earlier attempt was retired, under a client order ID of its own.
func incidentSaleAgain(t *testing.T, tag string) journal.Entry {
	return recorded(t, journal.KindDecision, "order-planned:sale-2", event.OrderPlannedEventType, event.OrderPlannedSafetyVersion, event.OrderPlannedPayload{
		AccountID: "joint", Tag: tag, ClientOrderID: "joint-sale-2", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90,
		Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, NetLiquidation: 4000, HeldQuantity: 5, ReferencePrice: 90, PriceBand: 0.05,
		Sale: event.SaleFigures{Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, SnapshotID: "broker:1", ToTarget: 5, WithinHolding: 5, NeverBelow: 5},
	})
}

// TestReadEndStateFindsWhatAFreshRunMustBeToldOf: the state a fresh run
// cannot recompute from bars is read from the approved log's own records:
// Boost's latch (ADR 0026, point 5), the incident it ended in with its
// state and scope (ADR 0019, amended 2026-09-24, "The state survives a
// restart"), whether that incident's one sale back to 98% was attempted, a
// sale planned or withheld for a person (ADR 0019, amended 2026-10-15), and
// whether the kill switch was left engaged (ADR 0026, point 3).
func TestReadEndStateFindsWhatAFreshRunMustBeToldOf(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	degraded := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: []string{"SPY"}})
	inherited := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC), Boost: event.BoostStateInForce{Latched: new(true)},
		IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(true), SaleClientOrderID: "joint-sale-0"},
	})
	inheritedRetired := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC), Boost: event.BoostStateInForce{Latched: new(true)},
		IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false), SaleRetiredAttempts: 1},
	})
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		want    restart.EndState
	}{
		{"nothing", nil, restart.EndState{}},
		{"latched, switch left on", []journal.Entry{decidedEntry(t, true), killSwitchEntry(t, "k1", true)}, restart.EndState{Latched: true, KillSwitchEngaged: true}},
		{"switch turned off again", []journal.Entry{killSwitchEntry(t, "k1", true), killSwitchEntry(t, "k2", false)}, restart.EndState{}},
		{"another account's release, which the gate refused", []journal.Entry{killSwitchEntry(t, "k1", true), otherKillSwitchEntry(t, "k2", "ira", false)}, restart.EndState{KillSwitchEngaged: true}},
		{"an engagement the gate refused", []journal.Entry{otherKillSwitchEntry(t, "k1", "ira", true)}, restart.EndState{}},
		{"a backdated release, which the gate refused", []journal.Entry{killSwitchEntry(t, "k1", true), backdatedKillSwitchEntry(t, "k2", false)}, restart.EndState{KillSwitchEngaged: true}},
		{"degraded, no sale", []journal.Entry{degraded}, restart.EndState{IncidentID: incidentID, State: event.EngineStateDegraded, Scope: []string{"SPY"}}},
		{"halted, sale sent", []journal.Entry{halted, incidentSale(t, incidentID)},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, sale withheld for a person", []journal.Entry{halted, saleWithheldEntry(t, incidentID, event.SaleWithheldUnreadable)},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true}},
		{"halted, sale withheld from a stale snapshot", []journal.Entry{halted, saleWithheldEntry(t, incidentID, event.SaleWithheldStaleBrokerSnapshot)},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted}},
		{"halted, the sale retired as never sent", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 1}},
		{"halted, the sale's retirement for another account", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), otherRetiredEntry(t, "joint-sale-1", "ira", 5)},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, a retirement not describing the sale", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), otherRetiredEntry(t, "joint-sale-1", "joint", 6)},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, the retirement of a sale a venue named", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), saleReported(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, the retirement of a sale IBKR listed", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), saleListed(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		// The engine refuses a clearance of a sale back to 98%, which never
		// awaits a decided session's verdict (BoostVerdicts.ClearNeverSent),
		// so the sale's retirement after it is applied.
		{"halted, the retirement of a sale the owner's refused clearance named", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), saleCleared(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 1}},
		{"halted, two sales retired, the first after a refused clearance", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), saleCleared(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1"),
			incidentSaleAgain(t, incidentID), saleReleased(t, "joint-sale-2"), retiredEntry(t, "joint-sale-2")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 2}},
		// A venue report or listing the engine refuses names no order.
		{"halted, a sale's retirement after another account's report on it", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), reportOn(t, "joint-sale-1", "ira", 5), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 1}},
		{"halted, a sale's retirement after a report not describing it", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), reportOn(t, "joint-sale-1", "joint", 6), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 1}},
		{"halted, the retirement of a sale a venue reported executed", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), fillOf(t, "joint-sale-1", "joint"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, a sale's retirement after another account's execution of it", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), fillOf(t, "joint-sale-1", "ira"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 1}},
		{"halted, a sale's retirement after another account's listing of it", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), listingOf(t, "joint-sale-1", "ira", "SPY"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 1}},
		{"halted, a sale's retirement after a listing under another instrument", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), listingOf(t, "joint-sale-1", "joint", "QQQ"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 1}},
		{"halted, the retirement of a sale never released", []journal.Entry{halted, incidentSale(t, incidentID), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"an inherited retired attempt, and one more retired", []journal.Entry{inheritedRetired, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{Latched: true, IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 2}},
		{"halted, another order retired", []journal.Entry{halted, incidentSale(t, incidentID), retiredEntry(t, "tw-other")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, the sale retired and attempted again", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1"), incidentSaleAgain(t, incidentID)},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-2", SaleRetiredAttempts: 1}},
		{"halted, the engagement's sale", []journal.Entry{halted, incidentSale(t, "k1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted}},
		{"an inherited incident whose sale was attempted", []journal.Entry{inherited},
			restart.EndState{Latched: true, IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-0"}},
	} {
		got, err := restart.ReadEndState(c.entries, "joint", "run-1.log")
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.Latched != c.want.Latched || got.IncidentID != c.want.IncidentID || got.State != c.want.State || !slices.Equal(got.Scope, c.want.Scope) ||
			got.SaleAttempted != c.want.SaleAttempted || got.SaleClientOrderID != c.want.SaleClientOrderID || got.KillSwitchEngaged != c.want.KillSwitchEngaged ||
			got.SaleRetiredAttempts != c.want.SaleRetiredAttempts {
			t.Errorf("%s: ReadEndState = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestReadEndStateRefusesAnUndecodableRecord: a record that is evidence of
// the end state and cannot be decoded refuses, naming it, rather than being
// read as nothing.
func TestReadEndStateRefusesAnUndecodableRecord(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	for _, broken := range []journal.Entry{decidedEntry(t, true), killSwitchEntry(t, "k1", true), incidentSale(t, incidentID), saleWithheldEntry(t, incidentID, event.SaleWithheldUnreadable), retiredEntry(t, "joint-sale-1"),
		saleReleased(t, "joint-sale-1"), saleReported(t, "joint-sale-1"), saleListed(t, "joint-sale-1"), fillOf(t, "joint-sale-1", "joint")} {
		broken.Envelope.Payload = json.RawMessage(`not json`)
		if _, err := restart.ReadEndState([]journal.Entry{halted, broken}, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
			t.Errorf("%s: ReadEndState = %v, want a refusal naming it in run-1.log", broken.Envelope.ID, err)
		}
	}
	state := halted
	state.Envelope.Payload = json.RawMessage(`not json`)
	if _, err := restart.ReadEndState([]journal.Entry{state}, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), state.Envelope.ID) {
		t.Errorf("ReadEndState = %v, want the undecodable state refused", err)
	}
}

// TestReadEndStateReadsAnEngineOrderRecordOnlyAtItsSchema: an order record
// the engine wrote is the evidence of the incident's one sale, attempted once
// and never retried (ADR 0019, amended 2026-10-15), so one at a schema
// version this build does not read, or that does not validate at it, refuses
// by its ID (ADR 0015): a null record would otherwise read as no attempt.
func TestReadEndStateReadsAnEngineOrderRecordOnlyAtItsSchema(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	for _, record := range []journal.Entry{incidentSale(t, incidentID), saleWithheldEntry(t, incidentID, event.SaleWithheldUnreadable), saleReleased(t, "joint-sale-1")} {
		null, unknown := record, record
		null.Envelope.Payload = json.RawMessage(`null`)
		unknown.Envelope.SchemaVersion = 99
		for name, broken := range map[string]journal.Entry{"null": null, "at version 99": unknown} {
			end, err := restart.ReadEndState([]journal.Entry{halted, broken}, "joint", "run-1.log")
			if err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
				t.Errorf("%s %s: ReadEndState = %+v, %v, want a refusal naming it in run-1.log", broken.Envelope.ID, name, end, err)
			}
		}
	}
}

// TestARetirementTheEngineCannotReadLeavesTheSaleAttempted: the log keeps an
// input the engine refused, and the engine refuses a retirement at a schema
// version it does not read or that does not validate (ADR 0015), so the sale
// it names stays the incident's one attempt (ADR 0019, amended 2026-10-15).
func TestARetirementTheEngineCannotReadLeavesTheSaleAttempted(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	unknown := retiredEntry(t, "joint-sale-1")
	unknown.Envelope.SchemaVersion = 99
	invalid := recorded(t, journal.KindInput, "retired:joint-sale-1", event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, event.OrderRetiredPayload{
		AccountID: "joint", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90,
	})
	for name, retired := range map[string]journal.Entry{"at version 99": unknown, "stating no reason": invalid} {
		end, err := restart.ReadEndState([]journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retired}, "joint", "run-1.log")
		if err != nil || !end.SaleAttempted || end.SaleClientOrderID != "joint-sale-1" || end.SaleRetiredAttempts != 0 {
			t.Errorf("a retirement %s: ReadEndState = %+v, %v, want the sale still attempted", name, end, err)
		}
	}
}

// TestAVersion2RetirementLeavesABoostSaleAttempted: Boost's engine reads a
// retirement at version 1 only, and a sale back to 98% is released in whole
// shares, so a version 2 retirement, which holds fractional quantities (ADR
// 0026, D7-F), retires none, whatever quantity it states (ADR 0015; ADR 0019,
// amended 2026-10-15).
func TestAVersion2RetirementLeavesABoostSaleAttempted(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	whole := retiredEntry(t, "joint-sale-1")
	whole.Envelope.SchemaVersion = event.OrderRetiredFractionalVersion
	fractional := func(quantity int64) journal.Entry {
		return recorded(t, journal.KindInput, "retired:joint-sale-1", event.OrderRetiredEventType, event.OrderRetiredFractionalVersion, event.OrderRetiredPayload{
			AccountID: "joint", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: quantity, QuantityScale: event.FractionalQuantityScale, LimitPrice: 90,
			Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter,
			RetiredAt: time.Date(2026, time.October, 17, 14, 0, 0, 0, time.UTC),
		})
	}
	for name, retired := range map[string]journal.Entry{"in whole shares": whole, "of the same shares": fractional(5 * event.FractionalQuantityScale), "of the same number": fractional(5)} {
		end, err := restart.ReadEndState([]journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retired}, "joint", "run-1.log")
		if err != nil || !end.SaleAttempted || end.SaleClientOrderID != "joint-sale-1" || end.SaleRetiredAttempts != 0 {
			t.Errorf("a version 2 retirement %s: ReadEndState = %+v, %v, want the sale still attempted", name, end, err)
		}
	}
}

// TestAVenueRecordTheEngineCannotReadStillNamesTheSale: a venue's report at
// a version the engine reads, or its execution or listing at any, is evidence
// that the sale it names was sent, whatever else in it does not validate, so
// the sale's retirement is never applied and the sale never attempted twice
// (fail closed, AGENTS.md; ADR 0019, amended 2026-10-15).
func TestAVenueRecordTheEngineCannotReadStillNamesTheSale(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	fill, listing := fillOf(t, "joint-sale-1", "joint"), saleListed(t, "joint-sale-1")
	fill.Envelope.SchemaVersion, listing.Envelope.SchemaVersion = 99, 99
	report := event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90}
	if report.ValidateSchema(event.OrderLifecycleLimitVersion) == nil {
		t.Fatal("setup: a report with no venue order, status or time validates")
	}
	for name, named := range map[string]journal.Entry{
		"execution at version 99":                    fill,
		"listing at version 99":                      listing,
		"report with no venue order, status or time": recorded(t, journal.KindInput, "lifecycle:joint-sale-1", event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, report),
	} {
		end, err := restart.ReadEndState([]journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), named, retiredEntry(t, "joint-sale-1")}, "joint", "run-1.log")
		if err != nil || !end.SaleAttempted || end.SaleRetiredAttempts != 0 {
			t.Errorf("a venue's %s: ReadEndState = %+v, %v, want the sale still attempted", name, end, err)
		}
	}
}

// TestALaterAttemptShowsTheEarlierSaleWasRetired: the engine plans an
// incident's sale again only once it has applied the retirement of the one
// before (risklimit.Gate.Sale and RetireSale). So where a venue record the
// engine refused, and went on from, names the first sale, the second
// attempt's plan counts the first as retired: otherwise the next attempt
// would reuse the second's client order ID (ADR 0026, point 2, "Order
// identity"). Each is counted once, a repeated retirement the engine refused
// included, and the operator's reading and the engine's check agree.
func TestALaterAttemptShowsTheEarlierSaleWasRetired(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	fill := fillOf(t, "joint-sale-1", "joint")
	fill.Envelope.SchemaVersion = 99
	first := []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1")}
	again := []journal.Entry{retiredEntry(t, "joint-sale-1"), incidentSaleAgain(t, incidentID), saleReleased(t, "joint-sale-2")}
	repeated := retiredEntry(t, "joint-sale-1")
	repeated.Envelope.ID = "retired-again:joint-sale-1"
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		retired int
		live    string // the attempt still in force, "" when none
	}{
		{"the second attempt live", slices.Concat(first, []journal.Entry{fill}, again), 1, "joint-sale-2"},
		{"the second attempt retired too", slices.Concat(first, []journal.Entry{fill}, again, []journal.Entry{retiredEntry(t, "joint-sale-2")}), 2, ""},
		{"the first's retirement repeated", slices.Concat(first, []journal.Entry{fill}, again, []journal.Entry{repeated, retiredEntry(t, "joint-sale-2")}), 2, ""},
		{"no refused record", slices.Concat(first, again, []journal.Entry{retiredEntry(t, "joint-sale-2")}), 2, ""},
	} {
		end, err := restart.ReadEndState(c.entries, "joint", "run-1.log")
		if err != nil || end.SaleRetiredAttempts != c.retired || end.SaleAttempted != (c.live != "") || end.SaleClientOrderID != c.live {
			t.Errorf("%s: ReadEndState = %+v, %v, want %d retired and %q in force", c.name, end, err, c.retired, c.live)
		}
		if c.live != "" {
			continue
		}
		for stated := range c.retired + 1 {
			err := restart.CheckSaleAttempt(c.entries, event.OperatorRunApprovedPayload{AccountID: "joint", IncidentInForce: &event.IncidentInForce{
				IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false), SaleRetiredAttempts: stated}}, "run-1.log")
			if (err != nil) != (stated < c.retired) {
				t.Errorf("%s: CheckSaleAttempt of an approval stating %d retired = %v, want a refusal only below %d", c.name, stated, err, c.retired)
			}
		}
	}
}

// TestALaterWithholdShowsTheEarlierSaleWasRetired: while the incident's one
// attempt is spent the engine decides its sale no further, so a withhold
// under a later attempt's client order ID shows, as a later plan does, that
// it retired the sale before (risklimit.Gate.Sale and RetireSale), even where
// a venue record the engine refused names that sale. The later attempt is
// spent only when the sale was withheld for a person
// (event.SaleWithheldPayload.Attempted). A withhold under the sale's own ID
// shows nothing, and nor does a lapse, which restates an earlier withhold: the
// sale stays attempted (fail closed, AGENTS.md; ADR 0019, amended 2026-10-15).
func TestALaterWithholdShowsTheEarlierSaleWasRetired(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	fill := fillOf(t, "joint-sale-1", "joint")
	fill.Envelope.SchemaVersion = 99
	withheld := func(id, tag, reason string) journal.Entry {
		return edited(t, saleWithheldEntry(t, tag, reason), event.SaleWithheldSchemaVersion, func(keys map[string]any) { keys["client_order_id"] = id })
	}
	stale := withheld("joint-sale-2", incidentID, event.SaleWithheldStaleBrokerSnapshot)
	for _, c := range []struct {
		name      string
		after     []journal.Entry
		attempted bool
		id        string
		retired   int
	}{
		{"stale", []journal.Entry{stale}, false, "", 1},
		{"not positive", []journal.Entry{withheld("joint-sale-2", incidentID, event.SaleWithheldNotPositive)}, false, "", 1},
		{"nothing to sell", []journal.Entry{withheld("joint-sale-2", incidentID, event.SaleWithheldNothingToSell)}, false, "", 1},
		{"unreadable, for a person", []journal.Entry{withheld("joint-sale-2", incidentID, event.SaleWithheldUnreadable)}, true, "", 1},
		{"an unknown working sell, for a person", []journal.Entry{withheld("joint-sale-2", incidentID, event.SaleWithheldUnknownWorkingSell)}, true, "", 1},
		{"stale twice, then planned", []journal.Entry{stale, stale, incidentSaleAgain(t, incidentID)}, true, "joint-sale-2", 1},
		{"stale, then lapsed", []journal.Entry{stale, withheld("joint-sale-2", incidentID, event.SaleWithheldLapsed)}, false, "", 1},
		{"stale under the sale's own ID", []journal.Entry{withheld("joint-sale-1", incidentID, event.SaleWithheldStaleBrokerSnapshot)}, true, "joint-sale-1", 0},
		{"unreadable under the sale's own ID", []journal.Entry{withheld("joint-sale-1", incidentID, event.SaleWithheldUnreadable)}, true, "joint-sale-1", 0},
		{"a lapse alone", []journal.Entry{withheld("joint-sale-2", incidentID, event.SaleWithheldLapsed)}, true, "joint-sale-1", 0},
		{"stale under another tag", []journal.Entry{withheld("joint-sale-2", "k1", event.SaleWithheldStaleBrokerSnapshot)}, true, "joint-sale-1", 0},
	} {
		entries := slices.Concat([]journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), fill, retiredEntry(t, "joint-sale-1")}, c.after)
		end, err := restart.ReadEndState(entries, "joint", "run-1.log")
		if err != nil || end.SaleAttempted != c.attempted || end.SaleClientOrderID != c.id || end.SaleRetiredAttempts != c.retired {
			t.Errorf("%s: ReadEndState = attempted %t, %q, %d retired, %v; want %t, %q, %d", c.name, end.SaleAttempted, end.SaleClientOrderID, end.SaleRetiredAttempts, err, c.attempted, c.id, c.retired)
		}
		for stated := range 2 {
			err := restart.CheckSaleAttempt(entries, event.OperatorRunApprovedPayload{AccountID: "joint", IncidentInForce: &event.IncidentInForce{
				IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false), SaleRetiredAttempts: stated}}, "run-1.log")
			if want := c.attempted || stated < c.retired; (err != nil) != want {
				t.Errorf("%s: CheckSaleAttempt of an approval stating no attempt and %d retired = %v, want refused %t", c.name, stated, err, want)
			}
		}
	}
}

// TestCheckSaleAttemptRefusesAnUnreadableInheritedApproval: the approved
// log's own approval may carry the incident's sale as attempted, so one that
// cannot be read refuses by its ID, with no other check before this one,
// rather than reading as no attempt (ADR 0019, amended 2026-10-15; fail
// closed, AGENTS.md).
func TestCheckSaleAttemptRefusesAnUnreadableInheritedApproval(t *testing.T) {
	broken := approvalEntry(t, event.OperatorRunApprovedPayload{})
	err := restart.CheckSaleAttempt([]journal.Entry{broken}, event.OperatorRunApprovedPayload{
		AccountID: "joint", IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false)},
	}, "run-1.log")
	if err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
		t.Errorf("CheckSaleAttempt = %v, want a refusal naming %s in run-1.log", err, broken.Envelope.ID)
	}
}

// TestAnApprovalNeverUnderstatesTheSaleAttempt: a fresh run learns of an
// earlier attempt of the incident's one sale only from the approval, and
// never attempts it again when told (ADR 0019, amended 2026-10-15: one
// attempt per incident, never retried automatically). So an approval
// carrying the incident in force with the sale not attempted is refused
// when the approved log records an attempt; stating it attempted is always
// accepted, since the owner may have sold by hand.
func TestAnApprovalNeverUnderstatesTheSaleAttempt(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	carried := func(attempted bool) event.OperatorRunApprovedPayload {
		return event.OperatorRunApprovedPayload{IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(attempted)}}
	}
	retiredCarried := func(retired int) event.OperatorRunApprovedPayload {
		return event.OperatorRunApprovedPayload{AccountID: "joint", IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted,
			SaleAttempted: new(false), SaleRetiredAttempts: retired}}
	}
	for _, c := range []struct {
		name     string
		entries  []journal.Entry
		approval event.OperatorRunApprovedPayload
		refusal  string
	}{
		{"cleared", []journal.Entry{halted, incidentSale(t, incidentID)}, event.OperatorRunApprovedPayload{IncidentID: incidentID}, ""},
		{"attempted, stated attempted", []journal.Entry{halted, incidentSale(t, incidentID)}, carried(true), ""},
		{"attempted, stated not attempted", []journal.Entry{halted, incidentSale(t, incidentID)}, carried(false), "joint-sale-1"},
		{"withheld for a person, stated not attempted", []journal.Entry{halted, saleWithheldEntry(t, incidentID, event.SaleWithheldUnknownWorkingSell)}, carried(false), "attempted"},
		{"not attempted, stated attempted", []journal.Entry{halted}, carried(true), ""},
		{"not attempted, stated not attempted", []journal.Entry{halted}, carried(false), ""},
		{"a retired attempt, stated", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1")}, retiredCarried(1), ""},
		{"a retired attempt, not stated", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retiredEntry(t, "joint-sale-1")}, retiredCarried(0), "retired"},
	} {
		err := restart.CheckSaleAttempt(c.entries, c.approval, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal) || !strings.Contains(err.Error(), "run-1.log")):
			t.Errorf("%s: CheckSaleAttempt = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
	broken := incidentSale(t, incidentID)
	broken.Envelope.Payload = json.RawMessage(`not json`)
	if err := restart.CheckSaleAttempt([]journal.Entry{halted, broken}, carried(false), "run-1.log"); err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) {
		t.Errorf("CheckSaleAttempt = %v, want the undecodable record refused", err)
	}
}

// TestProposeApprovalStatesTheEndStateOrClearsTheIncident: the operator
// tool's approval states what the log ends in and nothing else: the latch,
// and the incident in force with its state, scope and sale attempt, or,
// when the owner clears the incident by its ID (ADR 0019's recovery
// procedure), that incident cleared and none in force. Clearing an incident
// the log did not end in is refused.
func TestProposeApprovalStatesTheEndStateOrClearsTheIncident(t *testing.T) {
	request := restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 15, 0, 0, 0, time.UTC),
	}
	halted := restart.EndState{Latched: true, IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}

	retired := restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleRetiredAttempts: 2}
	if p, err := restart.ProposeApproval(retired, request); err != nil || p.IncidentInForce == nil || p.IncidentInForce.SaleRetiredAttempts != 2 {
		t.Errorf("retired attempts carried: %+v %v, want 2", p.IncidentInForce, err)
	}
	p, err := restart.ProposeApproval(halted, request)
	if err != nil {
		t.Fatal(err)
	}
	in := p.IncidentInForce
	if !*p.Boost.Latched || p.IncidentID != "" || in == nil || in.IncidentID != incidentID || in.State != event.EngineStateHalted ||
		!*in.SaleAttempted || in.SaleClientOrderID != "joint-sale-1" || p.PreviousLog != "run-1.log" || p.ApprovedBy != "owner" {
		t.Errorf("carried: %+v %+v", p, in)
	}

	cleared := request
	cleared.ClearIncident = incidentID
	if p, err = restart.ProposeApproval(halted, cleared); err != nil || p.IncidentID != incidentID || p.IncidentInForce != nil {
		t.Errorf("cleared: %+v %v", p, err)
	}
	if p, err = restart.ProposeApproval(restart.EndState{}, request); err != nil || p.IncidentInForce != nil || *p.Boost.Latched {
		t.Errorf("normal: %+v %v", p, err)
	}

	other := request
	other.ClearIncident = "engine-state:joint:9"
	if _, err := restart.ProposeApproval(halted, other); err == nil || !strings.Contains(err.Error(), incidentID) {
		t.Errorf("clearing another incident: %v", err)
	}
	if _, err := restart.ProposeApproval(restart.EndState{}, other); err == nil || !strings.Contains(err.Error(), "no incident") {
		t.Errorf("clearing an incident in a normal log: %v", err)
	}
	invalid := request
	invalid.ApprovedBy = ""
	if _, err := restart.ProposeApproval(halted, invalid); err == nil || !strings.Contains(err.Error(), "approved by") {
		t.Errorf("an approval without its approver: %v", err)
	}
}

// TestAnIncidentDegradedOnCashIsCarriedInForceWithItsCashScope: a
// reconciliation's unexplained cash degrades the account on a cash component
// (ADR 0019, amended 2026-09-24), and a restart never narrows a Degraded
// scope, so the approval the operator tool proposes carries that cash scope
// in force, and the engine accepts it against the log it was read from.
func TestAnIncidentDegradedOnCashIsCarriedInForceWithItsCashScope(t *testing.T) {
	cash := []string{event.ReconciliationComponentCash}
	degraded := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeCashComponents: cash})
	entries := []journal.Entry{degraded}

	end, err := restart.ReadEndState(entries, "joint", "run-1.log")
	if err != nil {
		t.Fatal(err)
	}
	if end.State != event.EngineStateDegraded || len(end.Scope) != 0 || !slices.Equal(end.ScopeCash, cash) {
		t.Fatalf("ReadEndState = %+v, want Degraded on the cash component %v", end, cash)
	}
	p, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 15, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ProposeApproval = %v, want the cash scope carried in force", err)
	}
	if in := p.IncidentInForce; in == nil || !slices.Equal(in.ScopeCashComponents, cash) {
		t.Fatalf("incident in force %+v, want scope cash components %v", p.IncidentInForce, cash)
	}
	if err := restart.CheckIncidentInForce(entries, p, "run-1.log"); err != nil {
		t.Errorf("CheckIncidentInForce = %v, want the proposed approval accepted", err)
	}
}

// TestProposeApprovalStatesAHandSaleAsAttempted: for an incident whose sale
// the log does not record, the owner's hand sale is stated attempted; the
// statement is refused where there is no such sale to state (ADR 0019,
// amended 2026-10-15).
func TestProposeApprovalStatesAHandSaleAsAttempted(t *testing.T) {
	request := restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 15, 0, 0, 0, time.UTC), SaleAttempted: true,
	}
	halted := restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted}
	p, err := restart.ProposeApproval(halted, request)
	if err != nil || p.IncidentInForce == nil || !*p.IncidentInForce.SaleAttempted || p.IncidentInForce.SaleClientOrderID != "" {
		t.Errorf("stated: %+v %v", p, err)
	}
	cleared := request
	cleared.ClearIncident = incidentID
	for name, c := range map[string]struct {
		end  restart.EndState
		req  restart.ApprovalRequest
		want string
	}{
		"clearing the incident":      {halted, cleared, "-clear-incident"},
		"a log that ended normal":    {restart.EndState{}, request, "no incident"},
		"an attempt the log records": {restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true}, request, "already records"},
	} {
		if _, err := restart.ProposeApproval(c.end, c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want it to mention %q", name, err, c.want)
		}
	}
}

// ADR 0026 D7-F: only a venue report at its declared scale names an order.
func TestFractionalLifecyclePreventsRetirement(t *testing.T) {
	for _, tc := range []struct {
		name             string
		version          uint32
		scale            int64
		synthetic, named bool
	}{
		{"venue", 4, 10000, false, true}, {"wrong scale", 4, 0, false, false},
		{"legacy version with fractional scale", 2, 10000, false, false},
		{"synthetic", 5, 10000, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := saleReleased(t, "joint-sale-1")
			var r event.OrderReleasedPayload
			if err := json.Unmarshal(release.Envelope.Payload, &r); err != nil {
				t.Fatal(err)
			}
			r.Quantity, r.QuantityScale = 72500, 10000
			release = recorded(t, journal.KindDecision, "release", event.OrderReleasedEventType, r.SchemaVersion(), r)
			life := saleReported(t, r.ClientOrderID)
			var l event.LimitOrderLifecyclePayload
			if err := json.Unmarshal(life.Envelope.Payload, &l); err != nil {
				t.Fatal(err)
			}
			l.Quantity, l.QuantityScale, l.Synthetic = r.Quantity, tc.scale, tc.synthetic
			life = recorded(t, journal.KindInput, "life", event.OrderLifecycleEventType, tc.version, l)
			retired := retiredEntry(t, r.ClientOrderID)
			var p event.OrderRetiredPayload
			if err := json.Unmarshal(retired.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			p.Quantity, p.QuantityScale = r.Quantity, r.QuantityScale
			retired = recorded(t, journal.KindInput, "retired", event.OrderRetiredEventType, p.SchemaVersion(), p)
			halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "synthetic"})
			got, err := restart.ReadEndState([]journal.Entry{halted, incidentSale(t, incidentID), release, life, retired}, r.AccountID, "synthetic.log")
			if err != nil {
				t.Fatal(err)
			}
			if got.SaleAttempted != tc.named {
				t.Fatalf("venue named=%v, end state=%+v", tc.named, got)
			}
		})
	}
}

func TestLatestSnapshotMissingCash(t *testing.T) {
	snapshot := func(id, account string) journal.Entry {
		return recorded(t, journal.KindInput, id, event.AccountSnapshotEventType, event.AccountSnapshotCashVersion,
			map[string]string{"account_id": account})
	}
	reading := recorded(t, journal.KindInput, "a:account.reconciliation", event.ReconciliationEventType, event.ReconciliationSchemaVersion,
		event.ReconciliationPayload{Unreadable: []string{}, TotalCash: 0})
	for _, tc := range []struct {
		name    string
		entries []journal.Entry
		missing bool
	}{
		{"none", nil, false},
		{"other account", []journal.Entry{snapshot("a:account.snapshot", "other")}, true},
		{"unpaired", []journal.Entry{snapshot("a:account.snapshot", "joint")}, true},
		{"suffix required", []journal.Entry{snapshot("a", "joint"), reading}, true},
		{"paired before snapshot", []journal.Entry{reading, snapshot("a:account.snapshot", "joint")}, false},
		{"later other account", []journal.Entry{snapshot("a:account.snapshot", "joint"), reading, snapshot("b:account.snapshot", "other")}, true},
		{"decision is not a reading", []journal.Entry{snapshot("a:account.snapshot", "joint"), func() journal.Entry { e := reading; e.Kind = journal.KindDecision; return e }()}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end, err := restart.ReadEndState(tc.entries, "joint", "run.log")
			if err != nil {
				t.Fatal(err)
			}
			if end.LatestSnapshotMissingCash != tc.missing {
				t.Errorf("missing cash = %v, want %v", end.LatestSnapshotMissingCash, tc.missing)
			}
		})
	}
}

func TestLatestSnapshotMissingCashRefusesUndecodableEvidence(t *testing.T) {
	snapshot := recorded(t, journal.KindInput, "a:account.snapshot", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion,
		map[string]string{"account_id": "joint"})
	reading := recorded(t, journal.KindInput, "a:account.reconciliation", event.ReconciliationEventType, event.ReconciliationSchemaVersion,
		event.ReconciliationPayload{Unreadable: []string{}, TotalCash: 0})
	brokenReading := reading
	brokenReading.Envelope.Payload = json.RawMessage(`not json`)
	for name, entries := range map[string][]journal.Entry{
		"reconciliation": {snapshot, brokenReading},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := restart.ReadEndState(entries, "joint", "run.log"); err == nil || !strings.Contains(err.Error(), "decode") {
				t.Errorf("ReadEndState = %v, want the undecodable %s refused", err, name)
			}
		})
	}
}

// TestAnIncidentDegradedOnAnOrderIsCarriedInForceWithItsOrderScope: a
// Degraded scope can name orders, and "an affected order freezes its
// instrument" (ADR 0019, amended 2026-09-24); a restart never narrows a
// Degraded scope, so the approval the operator tool proposes carries the
// order scope in force, and the engine accepts it against the log it was
// read from.
func TestAnIncidentDegradedOnAnOrderIsCarriedInForceWithItsOrderScope(t *testing.T) {
	orders := []string{"tw-1"}
	degraded := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeOrderIDs: orders})
	entries := []journal.Entry{degraded}

	end, err := restart.ReadEndState(entries, "joint", "run-1.log")
	if err != nil {
		t.Fatal(err)
	}
	if end.State != event.EngineStateDegraded || !slices.Equal(end.ScopeOrders, orders) {
		t.Fatalf("ReadEndState = %+v, want Degraded on the orders %v", end, orders)
	}
	p, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 15, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ProposeApproval = %v, want the order scope carried in force", err)
	}
	if in := p.IncidentInForce; in == nil || !slices.Equal(in.ScopeOrderIDs, orders) {
		t.Fatalf("incident in force %+v, want scope order ids %v", p.IncidentInForce, orders)
	}
	if err := restart.CheckIncidentInForce(entries, p, "run-1.log"); err != nil {
		t.Errorf("CheckIncidentInForce = %v, want the proposed approval accepted", err)
	}
	// A refusal for a narrowed instrument or cash scope names the log's whole
	// scope, its orders included.
	wide := []journal.Entry{engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x",
		ScopeInstrumentIDs: []string{"SPY"}, ScopeOrderIDs: orders, ScopeCashComponents: []string{event.ReconciliationComponentCash}})}
	for name, in := range map[string]event.IncidentInForce{
		"instrument": {ScopeOrderIDs: orders, ScopeCashComponents: []string{event.ReconciliationComponentCash}},
		"cash":       {ScopeInstrumentIDs: []string{"SPY"}, ScopeOrderIDs: orders},
	} {
		narrowed := p
		in.IncidentID, in.State, in.SaleAttempted = p.IncidentInForce.IncidentID, event.EngineStateDegraded, p.IncidentInForce.SaleAttempted
		narrowed.IncidentInForce = &in
		if err := restart.CheckIncidentInForce(wide, narrowed, "run-1.log"); err == nil || !strings.Contains(err.Error(), "tw-1") {
			t.Errorf("%s narrowed: CheckIncidentInForce = %v, want a refusal naming the order tw-1", name, err)
		}
	}
}

// TestAKillSwitchAtAnUnknownVersionRefusesTheReading: a kill switch this
// build cannot read may have engaged or released it, so it is never read as
// this build's version would be (ADR 0015; ADR 0026, point 3). Whatever
// account it seems to name: that too is read only at a known version.
func TestAKillSwitchAtAnUnknownVersionRefusesTheReading(t *testing.T) {
	for _, version := range []uint32{0, event.KillSwitchSchemaVersion + 1} {
		for _, entry := range []journal.Entry{killSwitchEntry(t, "k2", false), otherKillSwitchEntry(t, "k2", "ira", false)} {
			entry.Envelope.SchemaVersion = version
			want := fmt.Sprintf("k2 in run-1.log is at schema version %d", version)
			if _, err := restart.ReadEndState([]journal.Entry{killSwitchEntry(t, "k1", true), entry}, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("version %d: ReadEndState = %v, want a refusal saying %q", version, err, want)
			}
		}
	}
}

// TestACashReadingAtAnUnknownVersionRefusesTheReading: the latest
// snapshot's paired reconciliation is cash evidence only at a schema version
// this build reads (ADR 0015; ADR 0019), and both it reads are accepted.
func TestACashReadingAtAnUnknownVersionRefusesTheReading(t *testing.T) {
	read := func(version uint32) error {
		_, err := restart.ReadEndState([]journal.Entry{
			recorded(t, journal.KindInput, "a:account.snapshot", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, map[string]string{"account_id": "joint"}),
			recorded(t, journal.KindInput, "a:account.reconciliation", event.ReconciliationEventType, version, event.ReconciliationPayload{Unreadable: []string{}}),
		}, "joint", "run-1.log")
		return err
	}
	for _, version := range event.ReconciliationVersions() {
		if err := read(version); err != nil {
			t.Errorf("version %d: %v", version, err)
		}
	}
	for _, version := range []uint32{0, event.ReconciliationFractionalVersion + 1} {
		want := fmt.Sprintf("a:account.reconciliation in run-1.log is at schema version %d", version)
		if err := read(version); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("version %d: ReadEndState = %v, want a refusal saying %q", version, err, want)
		}
	}
}
