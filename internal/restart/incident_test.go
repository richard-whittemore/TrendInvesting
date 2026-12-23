package restart_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// engineStateEntry is a recorded strategy.engine.state decision.
func engineStateEntry(t *testing.T, p event.EngineStatePayload) journal.Entry {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return journal.Entry{Kind: journal.KindDecision, Envelope: event.Envelope{
		ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion, Payload: raw,
	}}
}

// TestAnApprovalNeverLoosensThePreviousRunsState: the previous log's
// strategy.engine.state records are the evidence of the state it ended in,
// and a fresh run resumes in that state and scope; leaving Degraded or
// Halted is never automatic (ADR 0019, amended 2026-09-24, "The state
// survives a restart"). So an approval of a run that ended Degraded or
// Halted either clears the incident by its ID (ADR 0019's recovery
// procedure) or carries it in force at least as tight as it ended.
func TestAnApprovalNeverLoosensThePreviousRunsState(t *testing.T) {
	degraded := func(ids ...string) journal.Entry {
		return engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: ids})
	}
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	inForce := func(state string, ids ...string) *event.IncidentInForce {
		return &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: state, ScopeInstrumentIDs: ids, SaleAttempted: new(false)}
	}
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		clears  string
		in      *event.IncidentInForce
		refusal string
	}{
		{"normal, none in force", nil, "", nil, ""},
		{"degraded, cleared", []journal.Entry{degraded("SPY")}, "engine-state:joint:1", nil, ""},
		{"degraded, carried", []journal.Entry{degraded("SPY")}, "", inForce(event.EngineStateDegraded, "SPY"), ""},
		{"degraded, carried halted", []journal.Entry{degraded("SPY")}, "", inForce(event.EngineStateHalted), ""},
		{"degraded, scopes merged", []journal.Entry{degraded("SPY"), degraded("TLT")}, "", inForce(event.EngineStateDegraded, "SPY", "TLT"), ""},
		{"halted after degraded, carried", []journal.Entry{degraded("SPY"), halted}, "", inForce(event.EngineStateHalted), ""},
		{"degraded, dropped", []journal.Entry{degraded("SPY")}, "", nil, "ended degraded"},
		{"halted, dropped", []journal.Entry{halted}, "", nil, "ended halted"},
		{"halted, carried degraded", []journal.Entry{halted}, "", inForce(event.EngineStateDegraded, "SPY"), "ended halted"},
		{"degraded, scope narrowed", []journal.Entry{degraded("SPY"), degraded("TLT")}, "", inForce(event.EngineStateDegraded, "SPY"), "TLT"},
		{"degraded, another incident cleared", []journal.Entry{degraded("SPY")}, "incident-9", nil, "engine-state:joint:1"},
		{"halted, another incident cleared", []journal.Entry{halted}, "incident-9", nil, "engine-state:joint:1"},
		{"halted, carried under another id", []journal.Entry{halted}, "", otherIncident(event.EngineStateHalted), "engine-state:joint:1"},
		{"normal, an incident cleared", nil, "incident-9", nil, "no incident"},
		{"normal, an incident carried in force", nil, "", otherIncident(event.EngineStateHalted), "no incident"},
		{"normal, the would-be ID carried in force", nil, "", inForce(event.EngineStateDegraded, "SPY"), "no incident"},
	} {
		approval := event.OperatorRunApprovedPayload{IncidentID: c.clears, IncidentInForce: c.in}
		err := restart.CheckIncidentInForce(started(c.entries...), approval, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
}

// otherIncident is an incident in force under an ID the logs in these
// tests never record.
func otherIncident(state string, ids ...string) *event.IncidentInForce {
	return &event.IncidentInForce{IncidentID: "engine-state:joint:9", State: state, ScopeInstrumentIDs: ids, SaleAttempted: new(false)}
}

// approvalEntry is a recorded operator.run.approved input.
func approvalEntry(t *testing.T, p event.OperatorRunApprovedPayload) journal.Entry {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{
		ID: "operator-run-approved:x", Type: event.OperatorRunApprovedEventType, SchemaVersion: event.OperatorRunApprovedSchemaVersion, Source: "engine", Sequence: 2, StrategyVersion: boostVersion, Payload: raw,
	}}
}

// TestAnInheritedIncidentSurvivesARunThatRecordsNoStateChange: a fresh run
// restores the incident its approval carries in force without recording a
// strategy.engine.state decision, and refusing orders while held records
// none either, so the approved log's own approval is evidence of the state
// it ended in. An approval of that log must clear the incident or carry it
// at least as tight; leaving Degraded or Halted is never automatic (ADR
// 0019, amended 2026-09-24, "The state survives a restart").
func TestAnInheritedIncidentSurvivesARunThatRecordsNoStateChange(t *testing.T) {
	inForce := func(state string, ids ...string) *event.IncidentInForce {
		return &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: state, ScopeInstrumentIDs: ids, SaleAttempted: new(false)}
	}
	inherited := func(in *event.IncidentInForce) journal.Entry {
		return approvalEntry(t, event.OperatorRunApprovedPayload{
			AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
			ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
			Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: in,
		})
	}
	degradedTLT := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: []string{"TLT"}})
	degradedTLT.Envelope.ID = "engine-state:joint:2"
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		clears  string
		in      *event.IncidentInForce
		refusal string
	}{
		{"inherited none", []journal.Entry{inherited(nil)}, "", nil, ""},
		{"inherited halted, dropped", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "", nil, "ended halted"},
		{"inherited halted, carried degraded", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "", inForce(event.EngineStateDegraded, "SPY"), "ended halted"},
		{"inherited halted, carried", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "", inForce(event.EngineStateHalted), ""},
		{"inherited halted, cleared", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "engine-state:joint:1", nil, ""},
		{"inherited degraded, dropped", []journal.Entry{inherited(inForce(event.EngineStateDegraded, "SPY"))}, "", nil, "ended degraded"},
		{"inherited degraded, widened later", []journal.Entry{inherited(inForce(event.EngineStateDegraded, "SPY")), degradedTLT}, "", inForce(event.EngineStateDegraded, "TLT"), "SPY"},
		{"inherited degraded, widened later, carried", []journal.Entry{inherited(inForce(event.EngineStateDegraded, "SPY")), degradedTLT}, "", inForce(event.EngineStateDegraded, "SPY", "TLT"), ""},
		{"inherited halted, degraded later", []journal.Entry{inherited(inForce(event.EngineStateHalted)), degradedTLT}, "", inForce(event.EngineStateDegraded, "TLT"), "ended halted"},
		{"inherited halted, another incident cleared", []journal.Entry{inherited(inForce(event.EngineStateHalted))}, "engine-state:joint:9", nil, "engine-state:joint:1"},
		{"inherited degraded, widened later, the later record cleared", []journal.Entry{inherited(inForce(event.EngineStateDegraded, "SPY")), degradedTLT}, "engine-state:joint:2", nil, "engine-state:joint:1"},
	} {
		approval := event.OperatorRunApprovedPayload{IncidentID: c.clears, IncidentInForce: c.in}
		err := restart.CheckIncidentInForce(started(c.entries...), approval, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
}

// TestAnUndecodableRecordRefusesTheIncidentCheck: the approved log's own
// approval and its strategy.engine.state decisions are the evidence of the
// state it ended in, so one that cannot be decoded refuses the approval
// rather than being read as Normal (ADR 0019, amended 2026-09-24, "The
// state survives a restart").
func TestAnUndecodableRecordRefusesTheIncidentCheck(t *testing.T) {
	brokenApproval := approvalEntry(t, event.OperatorRunApprovedPayload{})
	brokenApproval.Envelope.Payload = json.RawMessage(`{}`)
	brokenState := engineStateEntry(t, event.EngineStatePayload{})
	brokenState.Envelope.Payload = json.RawMessage(`not json`)
	for name, entry := range map[string]journal.Entry{"approval": brokenApproval, "engine state": brokenState} {
		err := restart.CheckIncidentInForce(started(entry), event.OperatorRunApprovedPayload{}, "run-1.log")
		if err == nil || !strings.Contains(err.Error(), entry.Envelope.ID) || !strings.Contains(err.Error(), "run-1.log") {
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal naming %s in run-1.log", name, err, entry.Envelope.ID)
		}
	}
}

// TestAnApprovalNeverDropsTheCashScope: a reconciliation's unexplained cash
// Degrades the account on its cash, which blocks buys, and a fresh run
// resumes in that same scope (ADR 0019, amended 2026-09-24, "The state
// survives a restart"), so an approval carrying the incident Degraded must
// name the cash scope the log ended in, whether the log recorded it or
// inherited it from its own approval; one recorded by an earlier build, at
// schema version 1, could carry none.
func TestAnApprovalNeverDropsTheCashScope(t *testing.T) {
	cash := []string{event.ReconciliationComponentCash}
	degraded := func(ids, cashScope []string) journal.Entry {
		return engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeInstrumentIDs: ids, ScopeCashComponents: cashScope})
	}
	inForce := func(ids, cashScope []string) *event.IncidentInForce {
		return &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: ids, ScopeCashComponents: cashScope, SaleAttempted: new(false)}
	}
	inherited := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: inForce(nil, cash),
	})
	version1 := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: inForce([]string{"SPY"}, nil),
	})
	var keys map[string]json.RawMessage
	var incident map[string]json.RawMessage
	if err := json.Unmarshal(version1.Envelope.Payload, &keys); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(keys["incident_in_force"], &incident); err != nil {
		t.Fatal(err)
	}
	delete(incident, "scope_cash_components")
	delete(keys, "starting_book") // version 3's
	var err error
	if keys["incident_in_force"], err = json.Marshal(incident); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	version1.Envelope.Payload, version1.Envelope.SchemaVersion = raw, 1
	// Nor could it state the incident's orders, so they are unknown.
	unknownOrders := inForce([]string{"SPY"}, nil)
	unknownOrders.OrdersUnknown = true
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		in      *event.IncidentInForce
		refusal string
	}{
		{"cash recorded, carried", []journal.Entry{degraded(nil, cash)}, inForce(nil, cash), ""},
		{"cash recorded, dropped", []journal.Entry{degraded(nil, cash)}, inForce([]string{"SPY"}, nil), "total-cash"},
		{"instrument and cash recorded, cash dropped", []journal.Entry{degraded([]string{"SPY"}, cash)}, inForce([]string{"SPY"}, nil), "total-cash"},
		{"cash inherited, dropped", []journal.Entry{inherited}, inForce([]string{"SPY"}, nil), "total-cash"},
		{"cash inherited, carried", []journal.Entry{inherited}, inForce(nil, cash), ""},
		{"version 1 cannot establish the scope", []journal.Entry{version1}, unknownOrders, "schema version 1"},
	} {
		err := restart.CheckIncidentInForce(started(c.entries...), event.OperatorRunApprovedPayload{IncidentInForce: c.in}, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
}

// TestAnApprovalNeverDropsAnIncidentsOrders: a Degraded scope can name
// orders, and "an affected order freezes its instrument" (ADR 0019, amended
// 2026-09-24); a restart resumes "in that same state and scope", so an
// approval carrying the incident in force names at least the orders the log
// ended with, whether a strategy.engine.state record or the log's own
// approval named them, and one that drops an order is refused.
func TestAnApprovalNeverDropsAnIncidentsOrders(t *testing.T) {
	recorded := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: []string{"SPY"}, ScopeOrderIDs: []string{"tw-1"}})
	inForce := func(orders ...string) *event.IncidentInForce {
		return &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"}, ScopeOrderIDs: orders, SaleAttempted: new(false)}
	}
	inherited := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: inForce("tw-1"),
	})
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		in      *event.IncidentInForce
		refusal string
	}{
		{"recorded, carried", []journal.Entry{recorded}, inForce("tw-1"), ""},
		{"recorded, widened", []journal.Entry{recorded}, inForce("tw-1", "tw-2"), ""},
		{"recorded, dropped", []journal.Entry{recorded}, inForce(), "tw-1"},
		{"inherited, carried", []journal.Entry{inherited}, inForce("tw-1"), ""},
		{"inherited, dropped", []journal.Entry{inherited}, inForce(), "tw-1"},
	} {
		err := restart.CheckIncidentInForce(started(c.entries...), event.OperatorRunApprovedPayload{IncidentInForce: c.in}, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal naming %q", c.name, err, c.refusal)
		}
	}
}

// orderEntry is a journalled order of account joint on instrument: a
// strategy.order.planned when planned, else a risk.order.released.
func orderEntry(t *testing.T, planned bool, client, instrument string) journal.Entry {
	t.Helper()
	if planned {
		return recorded(t, journal.KindDecision, "order-planned:"+client, event.OrderPlannedEventType, event.OrderPlannedSchemaVersion, event.OrderPlannedPayload{
			AccountID: "joint", Tag: "d", ClientOrderID: client, InstrumentID: instrument, Side: event.OrderSideSell, Phase: event.OrderSideSell,
			OrderType: event.OrderTypeLimit, Quantity: 1, LimitPrice: 1, NetLiquidation: 100, HeldQuantity: 1, ReferencePrice: 1, PriceBand: 0.05})
	}
	return recorded(t, journal.KindDecision, "order-released:"+client, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, event.OrderReleasedPayload{
		AccountID: "joint", PlanID: "order-planned:" + client, Tag: "d", ClientOrderID: client, InstrumentID: instrument, Side: event.OrderSideSell,
		Quantity: 1, LimitPrice: 1, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 100, ReferencePrice: 1, OrdersInDecision: 1}})
}

// proposed is the approval the operator tool proposes for a log of entries,
// checked by the engine's own rule against that log.
func proposed(t *testing.T, entries []journal.Entry) *event.IncidentInForce {
	t.Helper()
	end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log")
	if err != nil {
		t.Fatal(err)
	}
	p, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 15, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := restart.CheckIncidentInForce(started(entries...), p, "run-1.log"); err != nil {
		t.Errorf("CheckIncidentInForce refuses the proposed approval: %v", err)
	}
	return p.IncidentInForce
}

// TestTheApprovalNamesEachOrdersInstrument: the approval states the
// instrument of each order its incident's scope names, taken from the log's
// own order records (planned or released) and from what its records and its
// own approval already stated ("an affected order freezes its instrument",
// ADR 0019, amended 2026-09-24). An order no record places, or that records
// place on two instruments, is left without one, which freezes every
// instrument.
func TestTheApprovalNamesEachOrdersInstrument(t *testing.T) {
	scope := func(named ...event.OrderInstrument) journal.Entry {
		e := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x",
			ScopeOrderIDs: []string{"tw-1", "tw-2"}, ScopeOrderInstruments: named})
		if named != nil {
			e.Envelope.SchemaVersion = 3
		}
		return e
	}
	on := func(order, instrument string) event.OrderInstrument {
		return event.OrderInstrument{OrderID: order, InstrumentID: instrument}
	}
	for name, c := range map[string]struct {
		entries []journal.Entry
		want    []event.OrderInstrument
	}{
		"planned and released":              {[]journal.Entry{orderEntry(t, true, "tw-1", "SPY"), orderEntry(t, false, "tw-2", "IEF"), scope()}, []event.OrderInstrument{on("tw-1", "SPY"), on("tw-2", "IEF")}},
		"recorded after the scope":          {[]journal.Entry{scope(), orderEntry(t, false, "tw-2", "IEF")}, []event.OrderInstrument{on("tw-2", "IEF")}},
		"one order twice, agreeing":         {[]journal.Entry{orderEntry(t, true, "tw-1", "SPY"), orderEntry(t, false, "tw-1", "SPY"), scope()}, []event.OrderInstrument{on("tw-1", "SPY")}},
		"one order on two instruments":      {[]journal.Entry{orderEntry(t, true, "tw-1", "SPY"), orderEntry(t, false, "tw-1", "IEF"), orderEntry(t, false, "tw-1", "SPY"), scope()}, nil},
		"stated by the record":              {[]journal.Entry{scope(on("tw-1", "SPY"))}, []event.OrderInstrument{on("tw-1", "SPY")}},
		"the record and the order disagree": {[]journal.Entry{orderEntry(t, false, "tw-1", "IEF"), scope(on("tw-1", "SPY"))}, nil},
		"no record places them":             {[]journal.Entry{orderEntry(t, false, "tw-9", "IEF"), scope()}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			in := proposed(t, c.entries)
			if in == nil || !slices.Equal(in.ScopeOrderIDs, []string{"tw-1", "tw-2"}) || !slices.Equal(in.ScopeOrderInstruments, c.want) || in.OrdersUnknown {
				t.Fatalf("incident in force %+v, want the orders on %v", in, c.want)
			}
			// The next run's approval keeps what this one stated.
			next := event.OperatorRunApprovedPayload{AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
				ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC), Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: in}
			if again := proposed(t, []journal.Entry{approvalEntry(t, next)}); !slices.Equal(again.ScopeOrderInstruments, c.want) {
				t.Errorf("carried again %v, want %v", again.ScopeOrderInstruments, c.want)
			}
		})
	}

	// An order record of a scope that cannot be read refuses, never read as
	// an order placed nowhere.
	broken := orderEntry(t, false, "tw-1", "SPY")
	broken.Envelope.Payload = json.RawMessage(`{}`)
	if _, err := restart.ReadEndState(started(broken, scope()), "joint", "run-1.log"); err == nil {
		t.Error("an unreadable order record was passed over")
	}
	broken = orderEntry(t, true, "tw-1", "SPY")
	broken.Envelope.Payload = json.RawMessage(`{}`)
	if _, err := restart.ReadEndState(started(broken, scope()), "joint", "run-1.log"); err == nil {
		t.Error("an unreadable planned order was passed over")
	}
	// Nor is a state record of a version this build does not read.
	later := scope()
	later.Envelope.SchemaVersion = 4
	if _, err := restart.ReadEndState(started(later), "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), "schema version 4") {
		t.Errorf("a later engine-state version: %v", err)
	}
}

// TestAnIncidentCarriedFromVersion6HasItsOrdersUnknown: an approval at
// schema version 6 or earlier could not state the orders its Degraded
// incident named, so the next approval states them unknown, which freezes
// every instrument until the owner clears the incident, and every later one
// keeps saying so (ADR 0015; scope is never inferred from absence, ADR 0019,
// amended 2026-09-24). An incident opened in the log itself, or carried by a
// version 7 approval, is not unknown, and Halted names no scope.
func TestAnIncidentCarriedFromVersion6HasItsOrdersUnknown(t *testing.T) {
	carried := func(version uint32, state string, unknown bool) journal.Entry {
		in := &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: state, SaleAttempted: new(false), OrdersUnknown: unknown}
		if state == event.EngineStateDegraded {
			in.ScopeCashComponents = []string{event.ReconciliationComponentCash}
		}
		e := approvalEntry(t, event.OperatorRunApprovedPayload{
			AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
			ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
			Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: in,
		})
		e.Envelope.SchemaVersion = version
		return e
	}
	wider := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: []string{"SPY"}})
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	for name, c := range map[string]struct {
		entries []journal.Entry
		unknown bool
	}{
		"version 6":                     {[]journal.Entry{carried(6, event.EngineStateDegraded, false)}, true},
		"version 3":                     {[]journal.Entry{carried(3, event.EngineStateDegraded, false)}, true},
		"version 6, widened in the run": {[]journal.Entry{carried(6, event.EngineStateDegraded, false), wider}, true},
		"version 6, then halted":        {[]journal.Entry{carried(6, event.EngineStateDegraded, false), halted}, false},
		"version 6 halted":              {[]journal.Entry{carried(6, event.EngineStateHalted, false)}, false},
		"version 7":                     {[]journal.Entry{carried(7, event.EngineStateDegraded, false)}, false},
		"version 8 stating it":          {[]journal.Entry{carried(8, event.EngineStateDegraded, true)}, true},
		"opened in the log":             {[]journal.Entry{wider}, false},
	} {
		t.Run(name, func(t *testing.T) {
			in := proposed(t, c.entries)
			if in == nil || in.OrdersUnknown != c.unknown {
				t.Fatalf("incident in force %+v, want orders unknown %v", in, c.unknown)
			}
			if !c.unknown {
				return
			}
			loosened := *in
			loosened.OrdersUnknown = false
			if err := restart.CheckIncidentInForce(started(c.entries...), event.OperatorRunApprovedPayload{IncidentInForce: &loosened}, "run-1.log"); err == nil || !strings.Contains(err.Error(), "orders_unknown") {
				t.Errorf("an approval that drops orders_unknown: %v", err)
			}
		})
	}
}

// TestAnApprovalMayNotPlaceAnOrderElsewhere: an instrument the approval
// states for an order is the one the log states, since another would leave
// the order's own free; leaving it out freezes every instrument, which is
// never looser (ADR 0019, amended 2026-09-24, "The state survives a
// restart").
func TestAnApprovalMayNotPlaceAnOrderElsewhere(t *testing.T) {
	entries := []journal.Entry{orderEntry(t, false, "tw-1", "SPY"), engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded,
		Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeOrderIDs: []string{"tw-1", "tw-2"}})}
	for name, c := range map[string]struct {
		named   []event.OrderInstrument
		refused string
	}{
		"as the log":         {[]event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}, ""},
		"left out":           {nil, ""},
		"elsewhere":          {[]event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "IEF"}}, "tw-1"},
		"one the log cannot": {[]event.OrderInstrument{{OrderID: "tw-2", InstrumentID: "IEF"}}, "tw-2"},
	} {
		in := &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeOrderIDs: []string{"tw-1", "tw-2"},
			ScopeOrderInstruments: c.named, SaleAttempted: new(false)}
		err := restart.CheckIncidentInForce(started(entries...), event.OperatorRunApprovedPayload{IncidentInForce: in}, "run-1.log")
		if c.refused == "" && err != nil || c.refused != "" && (err == nil || !strings.Contains(err.Error(), c.refused)) {
			t.Errorf("%s: CheckIncidentInForce = %v, want a refusal naming %q", name, err, c.refused)
		}
	}
}

// TestAnOrderLeftUnplacedStaysUnplacedThroughFreshRuns: an order the
// approval left without an instrument, its records disagreeing, stays
// without one through every later fresh run, whatever one log's own order
// or state records then say: it freezes every instrument until the owner
// clears the incident (ADR 0019, amended 2026-09-24, "The state survives a
// restart"; fail closed, AGENTS.md).
func TestAnOrderLeftUnplacedStaysUnplacedThroughFreshRuns(t *testing.T) {
	scope := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeOrderIDs: []string{"tw-1"}})
	in := proposed(t, []journal.Entry{orderEntry(t, true, "tw-1", "SPY"), orderEntry(t, false, "tw-1", "IEF"), scope})
	stated := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x",
		ScopeOrderIDs: []string{"tw-1"}, ScopeOrderInstruments: []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}})
	stated.Envelope.SchemaVersion = event.EngineStateOrderInstrumentsVersion
	for run := 1; run <= 3; run++ {
		if in == nil || !slices.Equal(in.ScopeOrderIDs, []string{"tw-1"}) || len(in.ScopeOrderInstruments) != 0 {
			t.Fatalf("after run %d: %+v, want tw-1 on no instrument", run, in)
		}
		approved := approvalEntry(t, event.OperatorRunApprovedPayload{AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
			ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC), Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: in})
		in = proposed(t, []journal.Entry{approved, orderEntry(t, false, "tw-1", "SPY"), stated})
	}

	// A version 3 record that leaves one out says the gate did not know it.
	unplaced := scope
	unplaced.Envelope.SchemaVersion = event.EngineStateOrderInstrumentsVersion
	if in := proposed(t, []journal.Entry{unplaced, orderEntry(t, false, "tw-1", "SPY")}); len(in.ScopeOrderInstruments) != 0 {
		t.Errorf("a version 3 record's unplaced order was placed: %+v", in)
	}
}

// TestAStateRecordIsReadUnderItsVersionsRules: a strategy.engine.state
// record stating what its schema version cannot is refused, never read as
// if it stated it (ADR 0015).
func TestAStateRecordIsReadUnderItsVersionsRules(t *testing.T) {
	for name, p := range map[string]event.EngineStatePayload{
		"scope_order_instruments": {ScopeOrderIDs: []string{"tw-1"}, ScopeOrderInstruments: []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}},
		"orders_unknown":          {ScopeInstrumentIDs: []string{"SPY"}, OrdersUnknown: true},
	} {
		p.State, p.Reason, p.Detail = event.EngineStateDegraded, event.EngineStateReasonReconciliationUnexplained, "x"
		if _, err := restart.ReadEndState(started(engineStateEntry(t, p)), "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("a version 2 record stating %s: %v", name, err)
		}
	}
}
