package restart_test

import (
	"encoding/json"
	"errors"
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
		// A venue report the engine refuses still names its order, whose
		// retirement the engine then refuses; a listing it refuses names none.
		{"halted, a sale's retirement after another account's report on it", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), reportOn(t, "joint-sale-1", "ira", 5), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, a sale's retirement after a report not describing it", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), reportOn(t, "joint-sale-1", "joint", 6), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, the retirement of a sale a venue reported executed", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), fillOf(t, "joint-sale-1", "joint"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
		{"halted, a sale's retirement after another account's execution of it", []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), fillOf(t, "joint-sale-1", "ira"), retiredEntry(t, "joint-sale-1")},
			restart.EndState{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: true, SaleClientOrderID: "joint-sale-1"}},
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
		got, err := restart.ReadEndState(started(c.entries...), "joint", "run-1.log")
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
		if _, err := restart.ReadEndState(started(halted, broken), "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
			t.Errorf("%s: ReadEndState = %v, want a refusal naming it in run-1.log", broken.Envelope.ID, err)
		}
	}
	state := halted
	state.Envelope.Payload = json.RawMessage(`not json`)
	if _, err := restart.ReadEndState(started(state), "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), state.Envelope.ID) {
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
			end, err := restart.ReadEndState(started(halted, broken), "joint", "run-1.log")
			if err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
				t.Errorf("%s %s: ReadEndState = %+v, %v, want a refusal naming it in run-1.log", broken.Envelope.ID, name, end, err)
			}
		}
	}
}

func refusalMark(t *testing.T, input journal.Entry) journal.Entry {
	t.Helper()
	return recorded(t, journal.KindDecision, "refused:"+input.Envelope.ID, event.InputRefusedEventType, event.InputRefusedSchemaVersion,
		event.InputRefusedPayload{InputID: input.Envelope.ID, InputType: input.Envelope.Type, Reason: "refused by the gate"})
}

func failedRetirementMark(t *testing.T, retired journal.Entry) journal.Entry {
	t.Helper()
	return recorded(t, journal.KindDecision, "failed:"+retired.Envelope.ID, event.InputRefusedEventType, event.InputProcessingFailedVersion,
		event.InputProcessingFailedPayload{InputID: retired.Envelope.ID, InputType: retired.Envelope.Type, Outcome: event.OutcomeProcessingFailed, Reason: "failed to count retirement"})
}

// A marked retirement leaves the incident's attempt spent even if the adapter
// later settles the sale (ADR 0019, amended 2026-10-17, reading 4; ADR 0027,
// note of 2026-12-17, "a refused venue report is marked in the log").
func TestRefusedRetirementLeavesSaleAttempted(t *testing.T) {
	const sale = "joint-sale-1"
	released := endedWithAnUnsentSale(t)
	retired := retiredEntry(t, sale)
	t.Run("settlement after marked retirement", func(t *testing.T) {
		entries := append(slices.Clone(released), retired, refusalMark(t, retired))
		settlement := startedNeverSent(sale)
		end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log", settlement)
		if err == nil || !strings.Contains(err.Error(), "settlement of order "+sale) || !strings.Contains(err.Error(), "marks its retirement as refused") {
			t.Errorf("ReadEndState: attempted=%v retired=%d err=%v, want settlement of %s refused", end.SaleAttempted, end.SaleRetiredAttempts, err, sale)
		}
		approval := saleApproval(false, 1)
		approval.IncidentInForce.SaleSettlements = []event.NeverSentSettlement{settlement}
		if err := restart.CheckSaleAttempt(started(entries...), approval, "run-1.log"); err == nil || !strings.Contains(err.Error(), "settlement of order "+sale) || !strings.Contains(err.Error(), "marks its retirement as refused") {
			t.Errorf("CheckSaleAttempt = %v, want settlement of %s refused", err, sale)
		}
	})
	again := retired
	again.Envelope.ID = "retired:again"
	unknown := atVersion(retired, 99)
	report := saleReported(t, sale)
	fill := fillOf(t, sale, "joint")
	for _, c := range []struct {
		name  string
		tail  []journal.Entry
		count int
	}{
		{"marked retirement", []journal.Entry{retired, refusalMark(t, retired)}, 0},
		{"later matching retirement", []journal.Entry{retired, refusalMark(t, retired), again}, 0},
		{"marked unknown version then matching retirement", []journal.Entry{unknown, refusalMark(t, unknown), again}, 0},
		{"second sale retired", []journal.Entry{retired, refusalMark(t, retired), sessionInput(t, "session:2"),
			incidentSaleAgain(t, incidentID), saleReleased(t, "joint-sale-2"), retiredEntry(t, "joint-sale-2")}, 2},
		{"marked lifecycle still names sale", []journal.Entry{report, refusalMark(t, report), retired}, 0},
		{"marked fill still names sale", []journal.Entry{fill, refusalMark(t, fill), retired}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			entries := append(slices.Clone(released), c.tail...)
			end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log")
			if err != nil || !end.SaleAttempted || end.SaleClientOrderID != sale || end.SaleRetiredAttempts != c.count {
				t.Errorf("attempted=%v order=%q retired=%d err=%v, want %s attempted and %d retired", end.SaleAttempted, end.SaleClientOrderID, end.SaleRetiredAttempts, err, sale, c.count)
			}
			if err := restart.CheckSaleAttempt(started(entries...), saleApproval(false, 2), "run-1.log"); err == nil || !strings.Contains(err.Error(), sale) {
				t.Errorf("CheckSaleAttempt = %v, want refusal naming %s", err, sale)
			}
		})
	}
}

func saleApproval(attempted bool, retired int) event.OperatorRunApprovedPayload {
	return event.OperatorRunApprovedPayload{AccountID: "joint", IncidentInForce: &event.IncidentInForce{
		IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(attempted), SaleRetiredAttempts: retired}}
}

// A mark that leaves the sale's state unknown refuses both readings, even
// when the approval clears the incident or states the attempt spent (ADR
// 0027, notes of 2026-12-17; journal.Refusals).
func TestDamagedSaleMarkRefusesApprovalAndStart(t *testing.T) {
	const sale = "joint-sale-1"
	retired := retiredEntry(t, sale)
	wrong := refusalMark(t, saleReported(t, "other"))
	for _, c := range []struct {
		name             string
		input, mark      journal.Entry
		processingFailed bool
	}{
		{"retirement", retired, wrong, false},
		{"processing failed", retired, failedRetirementMark(t, retired), true},
		{"fill", fillOf(t, sale, "joint"), wrong, false},
		{"lifecycle", saleReported(t, sale), wrong, false},
		{"unknown order may name the sale", saleReported(t, "unknown"), wrong, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			entries := append(endedWithAnUnsentSale(t), c.input, c.mark)
			check := func(reader string, err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "the sale attempt in run-1.log cannot be read back") || errors.Is(err, journal.ErrProcessingFailed) != c.processingFailed {
					t.Errorf("%s = %v, want unreadable sale attempt in run-1.log (processing failure %v)", reader, err, c.processingFailed)
				}
			}
			_, err := restart.ReadEndState(started(entries...), "joint", "run-1.log")
			check("ReadEndState", err)
			check("unspent", restart.CheckSaleAttempt(started(entries...), saleApproval(false, 1), "run-1.log"))
			check("spent", restart.CheckSaleAttempt(started(entries...), saleApproval(true, 0), "run-1.log"))
			cleared := event.OperatorRunApprovedPayload{AccountID: "joint", IncidentID: incidentID}
			check("clear", restart.CheckSaleAttempt(started(entries...), cleared, "run-1.log"))
		})
	}
}

// A misplaced mark puts the evidence it names in doubt even when its own
// group has nothing to do with the sale (ADR 0027, notes of 2026-12-17).
func TestMisplacedMarkNamesSaleEvidence(t *testing.T) {
	const sale = "joint-sale-1"
	retired := retiredEntry(t, sale)
	fill := fillOf(t, sale, "joint")
	report := saleReported(t, sale)
	released := endedWithAnUnsentSale(t)
	unrelated := sessionInput(t, "session:2")
	afterRelease := func(tail ...journal.Entry) []journal.Entry {
		return append(slices.Clone(released), tail...)
	}
	numericType := recorded(t, journal.KindDecision, "refused:numeric", event.InputRefusedEventType, event.InputRefusedSchemaVersion,
		map[string]any{"input_id": retired.Envelope.ID, "input_type": 7, "reason": "refused by the gate"})
	missingType := recorded(t, journal.KindDecision, "refused:missing", event.InputRefusedEventType, event.InputRefusedSchemaVersion,
		map[string]any{"input_id": retired.Envelope.ID, "reason": "refused by the gate"})
	unreadable := func(payload any) journal.Entry {
		return recorded(t, journal.KindDecision, "refused:unreadable", event.InputRefusedEventType, event.InputRefusedSchemaVersion, payload)
	}
	numericID := unreadable(map[string]any{"input_id": 7, "input_type": event.OrderRetiredEventType, "reason": "refused by the gate"})
	// twice states a mark's input ID twice, first under key first with value
	// firstID and then under second with secondID; encoding/json keeps one
	// copy, so a reader could take either for the mark's input.
	twice := func(id, first, firstID, second, secondID string) journal.Entry {
		raw := fmt.Sprintf(`{%q:%q,%q:%q,"input_type":%q,"reason":"refused by the gate"}`, first, firstID, second, secondID, unrelated.Envelope.Type)
		return recorded(t, journal.KindDecision, id, event.InputRefusedEventType, event.InputRefusedSchemaVersion, json.RawMessage(raw))
	}
	saleIDFirst := twice("refused:sale-first", "input_id", retired.Envelope.ID, "input_id", unrelated.Envelope.ID)
	ownIDFirst := twice("refused:own-first", "input_id", unrelated.Envelope.ID, "input_id", retired.Envelope.ID)
	caseVariant := twice("refused:case-variant", "Input_ID", retired.Envelope.ID, "input_id", unrelated.Envelope.ID)
	upperVariant := twice("refused:upper-variant", "input_id", unrelated.Envelope.ID, "INPUT_ID", retired.Envelope.ID)
	// typeTwice states a mark's input type twice, in two cases, and names
	// idMember, a raw member, as its input ID (no member when empty).
	typeTwice := func(id, idMember string) journal.Entry {
		raw := fmt.Sprintf(`{%s"input_type":%q,"Input_Type":%q,"reason":"refused by the gate"}`, idMember, unrelated.Envelope.Type, event.OrderRetiredEventType)
		return recorded(t, journal.KindDecision, id, event.InputRefusedEventType, event.InputRefusedSchemaVersion, json.RawMessage(raw))
	}
	typeTwiceNoID := typeTwice("refused:type-twice-no-id", "")
	typeTwiceSaleID := typeTwice("refused:type-twice-sale-id", fmt.Sprintf(`"input_id":%q,`, retired.Envelope.ID))
	wrongType := retired
	wrongType.Envelope.Type = fill.Envelope.Type
	for _, c := range []struct {
		name        string
		before      []journal.Entry
		mark        journal.Entry
		after       []journal.Entry
		settlements []event.NeverSentSettlement
	}{
		{"retirement", afterRelease(retired, unrelated), refusalMark(t, retired), nil, nil},
		{"misplaced mark has no readable input ID", afterRelease(retired, unrelated), numericID, nil, nil},
		{"missing ID before sale", []journal.Entry{unrelated}, unreadable(map[string]any{}), released, nil},
		{"empty ID", afterRelease(unrelated), unreadable(map[string]any{"input_id": ""}), nil, nil},
		{"non-object mark", afterRelease(unrelated), unreadable("refused"), nil, nil},
		{"unreadable ID with settlement only", []journal.Entry{released[0], saleReleased(t, sale), unrelated}, numericID, nil, []event.NeverSentSettlement{neverSent(sale)}},
		{"numeric input type", afterRelease(retired, unrelated), numericType, nil, nil},
		{"missing input type", afterRelease(retired, unrelated), missingType, nil, nil},
		{"processing failed", afterRelease(retired, unrelated), failedRetirementMark(t, retired), nil, nil},
		{"fill", afterRelease(fill, unrelated), refusalMark(t, fill), nil, nil},
		{"lifecycle", afterRelease(report, unrelated), refusalMark(t, report), nil, nil},
		{"before retirement", afterRelease(unrelated), refusalMark(t, retired), []journal.Entry{retired}, nil},
		{"before fill", afterRelease(unrelated), refusalMark(t, fill), []journal.Entry{fill}, nil},
		{"before lifecycle", afterRelease(unrelated), refusalMark(t, report), []journal.Entry{report}, nil},
		{"right ID but wrong type", afterRelease(retired), refusalMark(t, wrongType), nil, nil},
		{"before any input", nil, refusalMark(t, retired), afterRelease(retired), nil},
		{"settlement release", afterRelease(unrelated), refusalMark(t, released[0]), nil, []event.NeverSentSettlement{neverSent(sale)}},
		{"input ID twice, sale's first", afterRelease(retired, unrelated), saleIDFirst, nil, nil},
		{"input ID twice, own first", afterRelease(retired, unrelated), ownIDFirst, nil, nil},
		{"input ID in another case before its own", afterRelease(retired, unrelated), caseVariant, nil, nil},
		{"input ID in another case after its own", afterRelease(retired, unrelated), upperVariant, nil, nil},
		{"input ID twice, before the retirement", afterRelease(unrelated), saleIDFirst, []journal.Entry{retired}, nil},
		{"input type twice, no input ID, before sale", []journal.Entry{unrelated}, typeTwiceNoID, released, nil},
		{"input type twice, the sale's input ID", afterRelease(retired, unrelated), typeTwiceSaleID, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			entries := slices.Concat(c.before, []journal.Entry{c.mark}, c.after)
			if len(c.before) == 0 && entries[0].Envelope.ID != c.mark.Envelope.ID {
				t.Fatal("the refusal mark must precede every input")
			}
			approval := saleApproval(false, 1)
			approval.IncidentInForce.SaleSettlements = c.settlements
			check := func(reader string, err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "engine: the sale attempt in run-1.log cannot be read back:") || !strings.Contains(err.Error(), c.mark.Envelope.ID) {
					t.Errorf("%s = %v, want unreadable sale attempt naming %s", reader, err, c.mark.Envelope.ID)
				}
			}
			_, err := restart.ReadEndState(entries, "joint", "run-1.log", c.settlements...)
			check("ReadEndState", err)
			if c.mark.Envelope.ID == missingType.Envelope.ID && (err == nil || !strings.Contains(err.Error(), "unreadable type "+retired.Envelope.ID)) {
				t.Errorf("ReadEndState = %v, want unreadable type and the retirement ID", err)
			}
			check("unspent", restart.CheckSaleAttempt(entries, approval, "run-1.log"))
			// The release input matters only to an approval carrying its settlement.
			if c.settlements == nil {
				check("spent", restart.CheckSaleAttempt(entries, saleApproval(true, 0), "run-1.log"))
				cleared := event.OperatorRunApprovedPayload{AccountID: "joint", IncidentID: incidentID}
				check("clear", restart.CheckSaleAttempt(entries, cleared, "run-1.log"))
			}
		})
	}
}

// A mark stating its input ID or type more than once, in any case, has no
// readable identity, so it is misplaced for every input any copy names and
// matches no group's input (ADR 0015, fail closed; docs/manual/engine.md, "A
// venue report the engine refuses").
func TestRepeatedMarkIdentityIsMisplacedForEveryInput(t *testing.T) {
	own := sessionInput(t, "session:2")
	for _, c := range []struct {
		name       string
		payload    string
		want       []string
		unreadable bool // the second result names the mark
	}{
		{"ID twice", fmt.Sprintf(`{"input_id":"sale","input_id":%q,"input_type":%q,"reason":"r"}`, own.Envelope.ID, own.Envelope.Type), []string{"sale", own.Envelope.ID}, false},
		{"ID in three cases", fmt.Sprintf(`{"Input_ID":"sale","input_id":%q,"INPUT_ID":"fill","input_type":%q,"reason":"r"}`, own.Envelope.ID, own.Envelope.Type), []string{"sale", own.Envelope.ID, "fill"}, false},
		{"type in two cases", fmt.Sprintf(`{"input_id":%q,"Input_Type":"order.retired","input_type":%q,"reason":"r"}`, own.Envelope.ID, own.Envelope.Type), []string{own.Envelope.ID}, false},
		{"ID twice, one copy unreadable", fmt.Sprintf(`{"input_id":7,"input_id":"sale","input_type":%q,"reason":"r"}`, own.Envelope.Type), []string{"sale"}, true},
		{"type twice, no ID", `{"input_type":"a","Input_Type":"b","reason":"r"}`, nil, true},
		{"type twice, ID unreadable", fmt.Sprintf(`{"input_id":7,"input_type":%q,"INPUT_TYPE":"b","reason":"r"}`, own.Envelope.Type), nil, true},
		{"payload not JSON", `{"input_id":"sale","input_id":`, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Built by hand: json.Marshal refuses a payload that is not JSON.
			m := journal.Entry{Kind: journal.KindDecision, Envelope: event.Envelope{ID: "refused:repeated", Type: event.InputRefusedEventType,
				SchemaVersion: event.InputRefusedSchemaVersion, Payload: json.RawMessage(c.payload)}}
			misplaced, unreadableID := restart.MisplacedRefusalMarks([]journal.Entry{own, m})
			for _, id := range c.want {
				if err := misplaced[id]; err == nil || !strings.Contains(err.Error(), m.Envelope.ID) {
					t.Errorf("misplaced[%s] = %v, want an error naming %s", id, err, m.Envelope.ID)
				}
			}
			if len(misplaced) != len(c.want) {
				t.Errorf("misplaced = %v, want exactly %v", misplaced, c.want)
			}
			if named := unreadableID != nil && strings.Contains(unreadableID.Error(), m.Envelope.ID); named != c.unreadable {
				t.Errorf("unreadable ID = %v, want one naming %s: %v", unreadableID, m.Envelope.ID, c.unreadable)
			}
		})
	}
}

// Only marks on evidence for the incident's sales or a supplied settlement
// affect this reading (ADR 0019, amended 2026-10-17, reading 4). An unknown
// order may name every earlier release (ADR 0026, point 2, "Boost").
func TestDamagedMarkOutsideTheSaleAttempt(t *testing.T) {
	const sale = "joint-sale-1"
	wrong := refusalMark(t, saleReported(t, "wrong"))
	checkRetired := func(t *testing.T, entries []journal.Entry) {
		t.Helper()
		end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log")
		if err != nil || end.SaleAttempted || end.SaleRetiredAttempts != 1 {
			t.Errorf("ReadEndState: attempted=%v retired=%d err=%v, want only the sale retired", end.SaleAttempted, end.SaleRetiredAttempts, err)
		}
		if err := restart.CheckSaleAttempt(started(entries...), saleApproval(false, 1), "run-1.log"); err != nil {
			t.Errorf("CheckSaleAttempt = %v, want no error", err)
		}
	}
	t.Run("misplaced mark names another released order's fill", func(t *testing.T) {
		other := fillOf(t, "other", "joint")
		entries := append(endedWithAnUnsentSale(t), saleReleased(t, "other"), other, sessionInput(t, "session:2"), refusalMark(t, other), retiredEntry(t, sale))
		checkRetired(t, entries)
	})
	t.Run("unreadable input ID without an incident sale or settlement", func(t *testing.T) {
		mark := recorded(t, journal.KindDecision, "refused:unreadable", event.InputRefusedEventType, event.InputRefusedSchemaVersion,
			map[string]any{"input_id": 7, "input_type": event.OrderRetiredEventType, "reason": "refused by the gate"})
		entries := slices.Clone(endedWithAnUnsentSale(t)[:2])
		entries = append(entries, sessionInput(t, "session:2"), mark)
		end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log")
		if err != nil || end.IncidentID != incidentID || end.SaleAttempted || end.SaleRetiredAttempts != 0 {
			t.Errorf("ReadEndState = %+v, %v, want the incident with no sale", end, err)
		}
	})
	for _, input := range []journal.Entry{saleCleared(t, "other"), retiredEntry(t, "other"), fillOf(t, "other", "joint"), saleReported(t, "other")} {
		t.Run(input.Envelope.Type, func(t *testing.T) {
			entries := append(endedWithAnUnsentSale(t), saleReleased(t, "other"), input, wrong, retiredEntry(t, sale))
			checkRetired(t, entries)
		})
	}
	t.Run("Normal", func(t *testing.T) {
		entries := []journal.Entry{sessionInput(t, "session:1"), saleReleased(t, sale), retiredEntry(t, sale), wrong}
		end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log")
		if err != nil || end.IncidentID != "" || end.SaleAttempted {
			t.Errorf("ReadEndState = %+v, %v, want Normal", end, err)
		}
	})
}

// A settlement is checked even for a log ending Normal (ADR 0019, refinement
// of 2026-10-22, "A sale an ended run never sent"). A damaged mark on its
// order refuses the reading and the start of a run carrying the settlement.
func TestDamagedMarkOnASettledOrder(t *testing.T) {
	const sale = "joint-sale-1"
	wrong := refusalMark(t, saleReported(t, "wrong"))
	checkStart := func(t *testing.T, tail ...journal.Entry) {
		t.Helper()
		entries := append(endedWithAnUnsentSale(t), tail...)
		approval := saleApproval(false, 1)
		approval.IncidentInForce.SaleSettlements = []event.NeverSentSettlement{startedNeverSent(sale)}
		if err := restart.CheckSaleAttempt(started(entries...), approval, "run-1.log"); err == nil || !strings.Contains(err.Error(), "the sale attempt in run-1.log cannot be read back") {
			t.Errorf("CheckSaleAttempt = %v, want unreadable sale attempt in run-1.log", err)
		}
	}
	t.Run("release input", func(t *testing.T) {
		entries := []journal.Entry{sessionInput(t, "session:1"), saleReleased(t, sale), wrong}
		if _, err := restart.ReadEndState(started(entries...), "joint", "run-1.log", startedNeverSent(sale)); err == nil || !strings.Contains(err.Error(), "the sale attempt in run-1.log cannot be read back") {
			t.Errorf("ReadEndState = %v, want unreadable sale attempt in run-1.log", err)
		}
		checkStart(t, wrong)
	})
	t.Run("unrelated mark before release", func(t *testing.T) {
		entries := []journal.Entry{saleReported(t, "unknown"), wrong, sessionInput(t, "session:1"), saleReleased(t, sale)}
		if _, err := restart.ReadEndState(started(entries...), "joint", "run-1.log", startedNeverSent(sale)); err != nil {
			t.Errorf("ReadEndState = %v, want the settlement accepted", err)
		}
	})
	for _, input := range []journal.Entry{retiredEntry(t, sale), fillOf(t, sale, "joint"), saleReported(t, sale)} {
		t.Run(input.Envelope.Type, func(t *testing.T) {
			entries := []journal.Entry{sessionInput(t, "session:1"), saleReleased(t, sale), input, wrong}
			_, err := restart.ReadEndState(started(entries...), "joint", "run-1.log", startedNeverSent(sale))
			if err == nil || !strings.Contains(err.Error(), "the sale attempt in run-1.log cannot be read back") {
				t.Errorf("ReadEndState = %v, want unreadable sale attempt in run-1.log", err)
			}
			checkStart(t, input, wrong)
		})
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
		end, err := restart.ReadEndState(started(halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retired), "joint", "run-1.log")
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
		end, err := restart.ReadEndState(started(halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), retired), "joint", "run-1.log")
		if err != nil || !end.SaleAttempted || end.SaleClientOrderID != "joint-sale-1" || end.SaleRetiredAttempts != 0 {
			t.Errorf("a version 2 retirement %s: ReadEndState = %+v, %v, want the sale still attempted", name, end, err)
		}
	}
}

// TestAVenueRecordTheEngineCannotReadStillNamesTheSale: a venue's report at
// a version the engine reads, or its execution at any, is evidence that the
// sale it names was sent, whatever else in it does not validate, so the
// sale's retirement is never applied and the sale never attempted twice. A
// listing at a version the engine does not read refuses the reading
// outright, as it cannot show the sale absent either (fail closed,
// AGENTS.md; ADR 0019, amended 2026-10-15, and 2026-10-17, reading 4).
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
		"report with no venue order, status or time": recorded(t, journal.KindInput, "lifecycle:joint-sale-1", event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, report),
	} {
		end, err := restart.ReadEndState(started(halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), named, retiredEntry(t, "joint-sale-1")), "joint", "run-1.log")
		if err != nil || !end.SaleAttempted || end.SaleRetiredAttempts != 0 {
			t.Errorf("a venue's %s: ReadEndState = %+v, %v, want the sale still attempted", name, end, err)
		}
	}
	_, err := restart.ReadEndState(started(halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"), listing, retiredEntry(t, "joint-sale-1")), "joint", "run-1.log")
	if err == nil || !strings.Contains(err.Error(), "may list order(s) joint-sale-1") || !strings.Contains(err.Error(), "version 99") {
		t.Errorf("a venue's listing at version 99: ReadEndState = %v, want a refusal naming the sale and the version", err)
	}
}

// TestCheckSaleAttemptRefusesAnUnreadableInheritedApproval: the approved
// log's own approval may carry the incident's sale as attempted, so one that
// cannot be read refuses by its ID, with no other check before this one,
// rather than reading as no attempt (ADR 0019, amended 2026-10-15; fail
// closed, AGENTS.md).
func TestCheckSaleAttemptRefusesAnUnreadableInheritedApproval(t *testing.T) {
	broken := approvalEntry(t, event.OperatorRunApprovedPayload{})
	err := restart.CheckSaleAttempt(started(broken), event.OperatorRunApprovedPayload{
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
// when the approved log records an attempt. A readable log need not
// record an attempt the owner made by hand.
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
		err := restart.CheckSaleAttempt(started(c.entries...), c.approval, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal) || !strings.Contains(err.Error(), "run-1.log")):
			t.Errorf("%s: CheckSaleAttempt = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
	broken := incidentSale(t, incidentID)
	broken.Envelope.Payload = json.RawMessage(`not json`)
	if err := restart.CheckSaleAttempt(started(halted, broken), carried(false), "run-1.log"); err == nil || !strings.Contains(err.Error(), broken.Envelope.ID) {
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

	end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log")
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
	if err := restart.CheckIncidentInForce(started(entries...), p, "run-1.log"); err != nil {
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
		{"venue", 4, 10000, false, true}, {"wrong scale", 4, 0, false, true},
		{"legacy version with fractional scale", 2, 10000, false, true},
		{"synthetic, which no venue writes, as an input", 5, 10000, true, true},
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
			got, err := restart.ReadEndState(started(halted, incidentSale(t, incidentID), release, life, retired), r.AccountID, "synthetic.log")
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
		event.ReconciliationPayload{ReconciliationID: "morning:2026-10-20", Unreadable: []string{}, TotalCash: 0})
	// Its own result: a reconciliation with none refuses (ADR 0019, note of
	// 2026-12-25).
	own := caused(resultEntry(t, "reconciliation-result:joint:a:account.reconciliation", "a:account.reconciliation", event.ReconciliationExplained), reading)
	for _, tc := range []struct {
		name    string
		entries []journal.Entry
		missing bool
	}{
		{"none", nil, false},
		{"other account", []journal.Entry{snapshot("a:account.snapshot", "other")}, true},
		{"unpaired", []journal.Entry{snapshot("a:account.snapshot", "joint")}, true},
		{"suffix required", []journal.Entry{snapshot("a", "joint"), reading, own}, true},
		{"paired before snapshot", []journal.Entry{reading, own, snapshot("a:account.snapshot", "joint")}, false},
		{"later other account", []journal.Entry{snapshot("a:account.snapshot", "joint"), reading, own, snapshot("b:account.snapshot", "other")}, true},
		{"decision is not a reading", []journal.Entry{snapshot("a:account.snapshot", "joint"), func() journal.Entry { e := reading; e.Kind = journal.KindDecision; return e }()}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end, err := restart.ReadEndState(started(tc.entries...), "joint", "run.log")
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
		event.ReconciliationPayload{ReconciliationID: "morning:2026-10-20", Unreadable: []string{}, TotalCash: 0})
	brokenReading := reading
	brokenReading.Envelope.Payload = json.RawMessage(`not json`)
	// With its own result and without: a reconciliation with none refuses
	// once it is read (ADR 0019, note of 2026-12-25).
	own := caused(resultEntry(t, "reconciliation-result:joint:a:account.reconciliation", "a:account.reconciliation", event.ReconciliationExplained), reading)
	for name, entries := range map[string][]journal.Entry{
		"reconciliation":                 {snapshot, brokenReading},
		"reconciliation with its result": {snapshot, brokenReading, own},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := restart.ReadEndState(started(entries...), "joint", "run.log"); err == nil || !strings.Contains(err.Error(), "decode") {
				t.Errorf("ReadEndState = %v, want the undecodable %s refused", err, name)
			}
			// The engine's start refuses it too (docs/manual/restart.md).
			if err := restart.CheckPendingCash(started(entries...), event.OperatorRunApprovedPayload{AccountID: "joint"}, "run.log"); err == nil || !strings.Contains(err.Error(), "decode") {
				t.Errorf("CheckPendingCash = %v, want the undecodable %s refused", err, name)
			}
		})
	}
}

// TestAPairedInputOfAnotherTypeIsRefused: the latest snapshot's paired
// reading is found by its ID (docs/manual/reconciliation.md), so an input of
// another type under that ID is a log whose IDs and types disagree: it is
// refused as a broken group whatever its version or payload, never taken as
// cash evidence (ADR 0015; ADR 0019, note of 2026-12-25). The engine's start
// check (CheckPendingCash) refuses it too, with or without a starting book.
func TestAPairedInputOfAnotherTypeIsRefused(t *testing.T) {
	snapshot := recorded(t, journal.KindInput, "a:account.snapshot", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion,
		map[string]string{"account_id": "joint"})
	other := func(version uint32, payload any) journal.Entry {
		return recorded(t, journal.KindInput, "a:account.reconciliation", "synthetic.other", version, payload)
	}
	readable := event.ReconciliationPayload{ReconciliationID: "morning:2026-10-20", Unreadable: []string{}}
	undecodable := other(event.ReconciliationSchemaVersion, readable)
	undecodable.Envelope.Payload = json.RawMessage(`not json`)
	want := "a:account.reconciliation: the latest snapshot a:account.snapshot pairs with it, and it is a synthetic.other input, not account.reconciliation"
	for name, entry := range map[string]journal.Entry{
		"readable":       other(event.ReconciliationSchemaVersion, readable),
		"unread version": other(event.ReconciliationFractionalVersion+1, readable),
		"undecodable":    undecodable,
	} {
		if _, err := restart.ReadEndState(started(snapshot, entry), "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "run-1.log") {
			t.Errorf("%s: ReadEndState = %v, want a refusal saying %q", name, err, want)
		}
		booked := event.OperatorRunApprovedPayload{AccountID: "joint", StartingBook: &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 0, Currency: "USD"}}
		for label, approval := range map[string]event.OperatorRunApprovedPayload{"no book": {AccountID: "joint"}, "book stated": booked} {
			if err := restart.CheckPendingCash(started(snapshot, entry), approval, "run-1.log"); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "run-1.log") {
				t.Errorf("%s, %s: CheckPendingCash = %v, want a refusal saying %q", name, label, err, want)
			}
		}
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

	end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log")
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
	if err := restart.CheckIncidentInForce(started(entries...), p, "run-1.log"); err != nil {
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
		if err := restart.CheckIncidentInForce(started(wide...), narrowed, "run-1.log"); err == nil || !strings.Contains(err.Error(), "tw-1") {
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
			if _, err := restart.ReadEndState(started(killSwitchEntry(t, "k1", true), entry), "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), want) {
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
		_, err := restart.ReadEndState(started(
			recorded(t, journal.KindInput, "a:account.snapshot", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, map[string]string{"account_id": "joint"}),
			recorded(t, journal.KindInput, "a:account.reconciliation", event.ReconciliationEventType, version, event.ReconciliationPayload{ReconciliationID: "morning:2026-10-20", Unreadable: []string{}}),
			// Its own result: a reconciliation with none refuses (ADR 0019,
			// note of 2026-12-25).
			caused(resultEntry(t, "reconciliation-result:joint:a:account.reconciliation", "a:account.reconciliation", event.ReconciliationExplained),
				journal.Entry{Envelope: event.Envelope{ID: "a:account.reconciliation"}}),
		), "joint", "run-1.log")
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

// atVersion is entry recorded at schema version v.
func atVersion(entry journal.Entry, v uint32) journal.Entry {
	entry.Envelope.SchemaVersion = v
	return entry
}

// TestTheReportersReadingOfARetirementIsTheApprovals: SaleRetirements applies
// a retirement of the incident's sale exactly when ReadEndState, which the
// approval is proposed from, takes the same log's sale as retired, and never
// one it cannot show the engine applied: a venue named the order, or the log
// holds no readable release of it (ADR 0019, amended 2026-10-17, reading 4;
// fail closed, AGENTS.md).
func TestTheReportersReadingOfARetirementIsTheApprovals(t *testing.T) {
	const sale = "joint-sale-1"
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	for name, tc := range map[string]struct {
		between []journal.Entry // recorded between the plan and the retirement
		account string          // the retirement's
		shares  int64
		applied bool
	}{
		"released and named by no venue": {[]journal.Entry{saleReleased(t, sale)}, "joint", 5, true},
		"never released":                 {nil, "joint", 5, false},
		"reported by the venue":          {[]journal.Entry{saleReleased(t, sale), saleReported(t, sale)}, "joint", 5, false},
		"executed":                       {[]journal.Entry{saleReleased(t, sale), fillOf(t, sale, "joint")}, "joint", 5, false},
		"listed open at IBKR":            {[]journal.Entry{saleReleased(t, sale), saleListed(t, sale)}, "joint", 5, false},
		"executed, a record the engine refuses as another account's": {[]journal.Entry{saleReleased(t, sale), fillOf(t, sale, "other")}, "joint", 5, false},
		"reported at a version the engine refuses":                   {[]journal.Entry{saleReleased(t, sale), atVersion(saleReported(t, sale), 99)}, "joint", 5, false},
		"a refused report on another order released":                 {[]journal.Entry{saleReleased(t, sale), saleReleased(t, "joint-other"), atVersion(saleReported(t, "joint-other"), 99)}, "joint", 5, true},
		"a report on an order the log did not release":               {[]journal.Entry{saleReleased(t, sale), saleReported(t, "joint-sale")}, "joint", 5, false},
		"an execution of an order the log did not release":           {[]journal.Entry{saleReleased(t, sale), fillOf(t, "joint-sale-1 ", "joint")}, "joint", 5, false},
		"retired for another account":                                {[]journal.Entry{saleReleased(t, sale)}, "other", 5, false},
		"retired in other shares than it released":                   {[]journal.Entry{saleReleased(t, sale)}, "joint", 4, false},
	} {
		t.Run(name, func(t *testing.T) {
			retired := otherRetiredEntry(t, sale, tc.account, tc.shares)
			log := append([]journal.Entry{halted, incidentSale(t, incidentID)}, tc.between...)
			end, err := restart.ReadEndState(started(append(log, retired)...), "joint", "run-1.log")
			if err != nil || (end.SaleRetiredAttempts == 1) != tc.applied || end.SaleAttempted == tc.applied {
				t.Fatalf("ReadEndState = %+v, %v, want the sale retired: %v", end, err, tc.applied)
			}

			r := restart.NewSaleRetirements("joint")
			for _, entry := range log {
				r.Observe(entry.Envelope)
			}
			var p event.OrderRetiredPayload
			if err := json.Unmarshal(retired.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			if got := r.Retire(retired.Envelope.ID, p); got != tc.applied {
				t.Errorf("Retire = %v, want %v as the approval reads it", got, tc.applied)
			}
			if r.Retire("retired:again", p) {
				t.Error("a second retirement of the order was applied: the engine refuses one of an order retired already")
			}
		})
	}
}

// TestARetirementAnEarlierEngineAppliedUsesUpItsSalesID: an engine of an earlier
// rules version applied the retirement of a sale a refused report had named,
// and planned the incident's next sale. This build reads that retirement as
// refused, but its sale's client order ID was used, so it is counted, and the
// next run's attempt never has the ID of a sale retired in this one (ADR
// 0026, point 2, "Order identity"). With no second sale it is not counted. A
// sale counts once however often its retirement is recorded, and whether or
// not one was refused first for another reason. The first sale may have
// reached IBKR, so the incident's attempt stays spent even when the second is
// retired too, and an approval stating it not attempted is refused (ADR 0019,
// amended 2026-10-15; fail closed, AGENTS.md).
func TestARetirementAnEarlierEngineAppliedUsesUpItsSalesID(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	first := []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1"),
		atVersion(saleReported(t, "joint-sale-1"), 99), retiredEntry(t, "joint-sale-1")}
	second := append(slices.Clone(first), incidentSaleAgain(t, incidentID), saleReleased(t, "joint-sale-2"))
	again := retiredEntry(t, "joint-sale-1")
	again.Envelope.ID = "retired:again"
	retiredToo := append(slices.Clone(second), retiredEntry(t, "joint-sale-2"))
	otherShares := otherRetiredEntry(t, "joint-sale-1", "joint", 4)
	otherShares.Envelope.ID = "retired:other-shares"
	unnamed := []journal.Entry{halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1")}
	for name, c := range map[string]struct {
		entries   []journal.Entry
		retired   int
		attempted string // the attempt's client order ID, "" when not attempted
	}{
		"one sale, which stays attempted":                   {first, 0, "joint-sale-1"},
		"the same sale planned again, no earlier one":       {append(slices.Clone(first), incidentSale(t, incidentID)), 0, "joint-sale-1"},
		"a second sale, not retired":                        {second, 1, "joint-sale-2"},
		"a second sale, retired too":                        {retiredToo, 2, "joint-sale-1"},
		"a second sale, retired and planned again":          {append(slices.Clone(retiredToo), incidentSaleAgain(t, incidentID)), 2, "joint-sale-2"},
		"a second sale, the first retired twice":            {append(slices.Clone(append(slices.Clone(first), again)), second[len(first):]...), 1, "joint-sale-2"},
		"a second sale, the first retired after it":         {append(slices.Clone(second), again), 1, "joint-sale-2"},
		"the first retired again, then a sale planned":      {append(slices.Clone(second), again, incidentSaleAgain(t, incidentID)), 1, "joint-sale-2"},
		"a retirement refused, then applied":                {append(slices.Clone(unnamed), otherShares, again), 1, ""},
		"a retirement refused, then applied, then a second": {append(slices.Clone(unnamed), otherShares, again, incidentSaleAgain(t, incidentID)), 1, "joint-sale-2"},
		"a retirement refused, then applied, then a second retired": {append(slices.Clone(unnamed), otherShares, again,
			incidentSaleAgain(t, incidentID), saleReleased(t, "joint-sale-2"), retiredEntry(t, "joint-sale-2")), 2, ""},
	} {
		end, err := restart.ReadEndState(started(c.entries...), "joint", "run-1.log")
		if err != nil || end.SaleRetiredAttempts != c.retired || end.SaleAttempted != (c.attempted != "") || end.SaleClientOrderID != c.attempted {
			t.Errorf("%s: ReadEndState reads %d retired, attempted %v by %q, %v; want %d retired, attempted by %q",
				name, end.SaleRetiredAttempts, end.SaleAttempted, end.SaleClientOrderID, err, c.retired, c.attempted)
		}
	}
	unspent := event.OperatorRunApprovedPayload{AccountID: "joint", IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted,
		SaleAttempted: new(false), SaleRetiredAttempts: 2}}
	if err := restart.CheckSaleAttempt(started(retiredToo...), unspent, "run-1.log"); err == nil || !strings.Contains(err.Error(), "joint-sale-1") {
		t.Errorf("CheckSaleAttempt = %v, want an approval stating the sale not attempted refused over joint-sale-1", err)
	}
}

// TestARecordTheReporterCannotDecodeFreesNoOrder: a release that does not
// decode leaves the order's retirement not applied. A listing that does not
// decode, like a venue's report or execution, may be about any order
// released before it, so their retirements are not applied either (ADR 0019,
// amended 2026-10-17, reading 4; event.VenueReportNames; fail closed,
// AGENTS.md).
func TestARecordTheReporterCannotDecodeFreesNoOrder(t *testing.T) {
	const sale = "joint-sale-1"
	var p event.OrderRetiredPayload
	if err := json.Unmarshal(retiredEntry(t, sale).Envelope.Payload, &p); err != nil {
		t.Fatal(err)
	}
	broken := func(e journal.Entry) event.Envelope {
		e.Envelope.Payload = json.RawMessage(`[]`)
		return e.Envelope
	}

	r := restart.NewSaleRetirements("joint")
	r.Observe(broken(saleReleased(t, sale)))
	if r.Retire("retired:1", p) {
		t.Error("a retirement of an order whose release does not decode was applied")
	}
	r.Observe(saleReleased(t, sale).Envelope)
	r.Observe(broken(saleListed(t, sale)))
	if r.Retire("retired:2", p) {
		t.Error("a retirement after a listing that does not decode was applied")
	}
	for name, record := range map[string]journal.Entry{"report": saleReported(t, sale), "execution": fillOf(t, sale, "joint")} {
		r := restart.NewSaleRetirements("joint")
		r.Observe(saleReleased(t, sale).Envelope)
		r.Observe(broken(record))
		if r.Retire("retired:3", p) {
			t.Errorf("a retirement after a venue's %s that does not decode was applied", name)
		}
	}
}

// TestAmbiguousListingRetainsEarlierReleases: a listing that could name an
// order without identifying it keeps every order released before it as
// possibly named, so no later retirement of one is applied, even after a
// clear listing; an order released after it, or after a listing that
// identifies every row, can still be retired (ADR 0019, amended 2026-10-17,
// reading 4; fail closed, AGENTS.md).
func TestAmbiguousListingRetainsEarlierReleases(t *testing.T) {
	retirement := func(client string) event.OrderRetiredPayload {
		var p event.OrderRetiredPayload
		if err := json.Unmarshal(retiredEntry(t, client).Envelope.Payload, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, raw := range ambiguousListings {
		t.Run(name, func(t *testing.T) {
			r := restart.NewSaleRetirements("joint")
			r.Observe(saleReleased(t, "joint-sale-1").Envelope)
			r.Observe(saleReleased(t, "joint-sale-2").Envelope)
			r.Observe(listingInput(raw).Envelope)
			r.Observe(clearListing().Envelope)
			r.Observe(saleReleased(t, "joint-sale-3").Envelope)
			for _, id := range []string{"joint-sale-1", "joint-sale-2"} {
				if r.Retire("retired:"+id, retirement(id)) {
					t.Errorf("the retirement of %s, released before the listing, was applied", id)
				}
			}
			if !r.Retire("retired:joint-sale-3", retirement("joint-sale-3")) {
				t.Error("the retirement of joint-sale-3, released after the listing, was not applied")
			}
		})
	}
	r := restart.NewSaleRetirements("joint")
	r.Observe(saleReleased(t, "joint-sale-1").Envelope)
	r.Observe(clearListing().Envelope)
	if !r.Retire("retired:joint-sale-1", retirement("joint-sale-1")) {
		t.Error("the retirement after a clear listing was not applied")
	}
}

// TestObserveNamesPossiblyNamedOrdersInOrder: a listing that could name an
// order released before it without identifying it, including one that does
// not decode or is at a snapshot version this build does not read, returns
// every client order ID released before it, in lexical order, so the advice
// a caller builds from them reads the same on every run (ADR 0019, amended
// 2026-10-17, reading 4; docs/manual/restart.md, "A listing that could name
// the sale"). The IDs are unpadded, so "-10" sorts between "-1" and "-2".
func TestObserveNamesPossiblyNamedOrdersInOrder(t *testing.T) {
	listings := map[string]event.Envelope{}
	for name, raw := range ambiguousListings {
		listings[name] = listingInput(raw).Envelope
	}
	listings["no JSON"] = listingInput(`not json`).Envelope
	unknown := clearListing().Envelope
	unknown.SchemaVersion = 999
	listings["an unknown snapshot version"] = unknown
	want := []string{"joint-sale-1", "joint-sale-10", "joint-sale-2"}
	for name, listing := range listings {
		t.Run(name, func(t *testing.T) {
			r := restart.NewSaleRetirements("joint")
			for _, id := range []string{"joint-sale-2", "joint-sale-10", "joint-sale-1"} {
				if got := r.Observe(saleReleased(t, id).Envelope); got != nil {
					t.Errorf("the release of %s returns %v, want nil", id, got)
				}
			}
			if got := r.Observe(listing); !slices.Equal(got, want) {
				t.Errorf("Observe = %v, want %v", got, want)
			}
		})
	}
}

// TestObserveNamesNothingForAClearListing: a listing that identifies every
// row, a release, a venue's report and execution, and a report that does not
// decode return nil: none is a listing that could name an order without
// identifying it (ADR 0019, amended 2026-10-17, reading 4).
func TestObserveNamesNothingForAClearListing(t *testing.T) {
	broken := saleReported(t, "joint-sale-1").Envelope
	broken.Payload = json.RawMessage(`[]`)
	for _, c := range []struct {
		name string
		env  event.Envelope
	}{
		{"a clear listing", clearListing().Envelope},
		{"an exact listing", saleListed(t, "joint-sale-1").Envelope},
		{"a venue's report", saleReported(t, "joint-sale-1").Envelope},
		{"an execution", fillOf(t, "joint-sale-1", "joint").Envelope},
		{"a report that does not decode", broken},
	} {
		// A fresh reader per case, each after the sale's release, so every
		// record is read with an order it could name.
		r := restart.NewSaleRetirements("joint")
		if got := r.Observe(saleReleased(t, "joint-sale-1").Envelope); got != nil {
			t.Errorf("%s: the release returns %v, want nil", c.name, got)
		}
		if got := r.Observe(c.env); got != nil {
			t.Errorf("%s: Observe = %v, want nil", c.name, got)
		}
	}
}
