package journalquery_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

func operatorJournal(t *testing.T) []byte {
	t.Helper()
	d := at(time.March, 2)
	approval := event.OperatorRunApprovedPayload{
		AccountID: "A", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: d, Boost: event.BoostStateInForce{Latched: new(true)},
		IncidentInForce: &event.IncidentInForce{IncidentID: "engine-state:A:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"}, SaleAttempted: new(false)},
	}
	cleared := approval
	cleared.IncidentID, cleared.IncidentInForce = "engine-state:A:1", nil
	normal := approval
	normal.IncidentInForce = nil
	return build(t,
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, approval},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, cleared},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, normal},
		rec{journal.KindInput, event.KillSwitchEventType, event.KillSwitchSchemaVersion, d.Add(time.Hour),
			event.KillSwitchPayload{AccountID: "A", AsOf: d.Add(time.Hour), Engaged: true, Operator: "owner", Detail: "news"}},
		dec(event.EngineStateEventType, event.EngineStateScopedVersion, d.Add(time.Hour),
			event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "not an operator input"}),
		rec{journal.KindInput, event.KillSwitchEventType, event.KillSwitchSchemaVersion, at(time.March, 3),
			event.KillSwitchPayload{AccountID: "A", AsOf: at(time.March, 3), Engaged: false, Operator: "owner", Detail: "clear"}},
		rec{journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, at(time.March, 4),
			event.RebalanceClearedPayload{AccountID: "B", AsOf: at(time.March, 4), DecisionID: "targets-decided:B:1", ClientOrderIDs: []string{"o1", "o2"}, Operator: "owner", Detail: "cancelled"}},
	)
}

// TestTheOperatorReportListsEveryOperatorInput: each recorded operator
// input, the kill switch, a fresh run's approval and a rebalance clearance,
// is visible in the log as what it did, who recorded it and why (ADR 0026,
// points 3 and 5; ADR 0027, amended 2026-10-17).
func TestTheOperatorReportListsEveryOperatorInput(t *testing.T) {
	js := []journalquery.Journal{load(t, "run.journal", operatorJournal(t))}
	table, err := journalquery.Operator(js, journalquery.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(table.Rows) != 6 {
		t.Fatalf("rows %v, want 6", table.Rows)
	}
	for i, want := range []struct{ input, action, by, detail, account string }{
		{"run-approved", "after run-1.log, latched true; incident engine-state:A:1 in force, degraded on SPY, sale attempted false", "owner", "-", "A"},
		{"run-approved", "after run-1.log, latched true; clears incident engine-state:A:1", "owner", "-", "A"},
		{"run-approved", "after run-1.log, latched true; no incident", "owner", "-", "A"},
		{"kill-switch", "engaged", "owner", "news", "A"},
		{"kill-switch", "released", "owner", "clear", "A"},
		{"rebalance-cleared", "cleared targets-decided:B:1: o1;o2", "owner", "cancelled", "B"},
	} {
		got := struct{ input, action, by, detail, account string }{cell(table, i, "input"), cell(table, i, "action"), cell(table, i, "by"), cell(table, i, "detail"), cell(table, i, "account")}
		if got != want {
			t.Errorf("row %d: %+v, want %+v", i, got, want)
		}
	}
	if cell(table, 3, "time") != "2026-03-02T22:00:00Z" {
		t.Errorf("the kill switch's time is %s, to the second", cell(table, 3, "time"))
	}

	f, err := journalquery.NewFilter("B", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if table, err = journalquery.Operator(js, f); err != nil || len(table.Rows) != 1 {
		t.Errorf("account B: %v %v", table.Rows, err)
	}
	if f, err = journalquery.NewFilter("", "", "2026-03-03", "2026-03-03"); err != nil {
		t.Fatal(err)
	}
	if table, err = journalquery.Operator(js, f); err != nil || len(table.Rows) != 1 || cell(table, 0, "action") != "released" {
		t.Errorf("the third of March: %v %v", table.Rows, err)
	}
}

// TestAnUnreadableOperatorInputIsRefusedByEveryReport: an operator input
// that cannot be read refuses the report, as every other record does.
func TestAnUnreadableOperatorInputIsRefusedByEveryReport(t *testing.T) {
	d := at(time.March, 2)
	for _, r := range []rec{
		{journal.KindInput, event.KillSwitchEventType, event.KillSwitchSchemaVersion, d, map[string]any{"account_id": "A"}},
		{journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, d, "x"},
		{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, map[string]any{}},
		{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion + 1, d, map[string]any{}},
		{journal.KindInput, event.KillSwitchEventType, 9, d, map[string]any{}},
	} {
		js := []journalquery.Journal{load(t, "j", build(t, r))}
		for name, fn := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
			"operator": journalquery.Operator, "orders": journalquery.Orders, "refusals": journalquery.Refusals,
		} {
			if _, err := fn(js, journalquery.Filter{}); err == nil {
				t.Errorf("%s at version %d: %s accepted", r.typ, r.schema, name)
			}
		}
	}
	if _, err := journalquery.Operator([]journalquery.Journal{load(t, "a", operatorJournal(t)), load(t, "a", operatorJournal(t))}, journalquery.Filter{}); err == nil {
		t.Error("two copies of one journal are reported")
	}
}

// TestAnApprovalIsReadAtTheVersionItWasRecordedAt: a log an earlier build
// wrote holds its approval at schema version 1, which could not state an
// incident's cash scope, so the query reads it at that version, as every
// reader of a recorded approval does (ADR 0015); one naming a cash scope at
// version 1 is refused.
func TestAnApprovalIsReadAtTheVersionItWasRecordedAt(t *testing.T) {
	d := at(time.March, 2)
	v1 := map[string]any{
		"account_id": "A", "previous_log": "run-1.log", "previous_log_final_hash": "sha256:" + strings.Repeat("0", 64),
		"incident_id": "", "approved_by": "owner", "approved_at": d, "boost": map[string]any{"latched": true},
		"incident_in_force": map[string]any{"incident_id": "engine-state:A:1", "state": event.EngineStateDegraded, "scope_instrument_ids": []string{"SPY"}, "sale_attempted": false},
	}
	table, err := journalquery.Operator([]journalquery.Journal{load(t, "old.journal", build(t,
		rec{journal.KindInput, event.OperatorRunApprovedEventType, 1, d, v1}))}, journalquery.Filter{})
	if err != nil {
		t.Fatalf("a version 1 approval: %v", err)
	}
	if want := "after run-1.log, latched true; incident engine-state:A:1 in force, degraded on SPY, sale attempted false"; len(table.Rows) != 1 || cell(table, 0, "action") != want {
		t.Errorf("rows %v, want one: %s", table.Rows, want)
	}

	v1["incident_in_force"].(map[string]any)["scope_cash_components"] = []string{event.ReconciliationComponentCash}
	if _, err := journalquery.Operator([]journalquery.Journal{load(t, "bad.journal", build(t,
		rec{journal.KindInput, event.OperatorRunApprovedEventType, 1, d, v1}))}, journalquery.Filter{}); err == nil {
		t.Error("a version 1 approval naming a cash scope is read")
	}
}

// TestAnIncidentInForceShowsItsCashScope: a reconciliation can carry an
// account Degraded on a cash component alone (ADR 0019, amended
// 2026-09-24), so the approval's incident in force is shown with its whole
// scope, instruments then cash components, as the operator tool describes it,
// then the orders it names and what they freeze: each its own instrument,
// or every one when an order's is not stated or the orders are unknown
// (risklimit.Gate.frozen; ADR 0019, amended 2026-09-24).
func TestAnIncidentInForceShowsItsCashScope(t *testing.T) {
	d := at(time.March, 2)
	approval := event.OperatorRunApprovedPayload{
		AccountID: "A", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: d, Boost: event.BoostStateInForce{Latched: new(false)},
		IncidentInForce: &event.IncidentInForce{IncidentID: "engine-state:A:1", State: event.EngineStateDegraded, ScopeCashComponents: []string{event.ReconciliationComponentCash}, SaleAttempted: new(false)},
	}
	both := approval
	in := *approval.IncidentInForce
	in.ScopeInstrumentIDs = []string{"SPY"}
	both.IncidentInForce = &in
	withOrders := approval
	ordered := *approval.IncidentInForce
	ordered.ScopeOrderIDs = []string{"tw-1"}
	withOrders.IncidentInForce = &ordered
	placed, unknown := approval, approval
	on, lost := ordered, *approval.IncidentInForce
	on.ScopeOrderInstruments, lost.OrdersUnknown = []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}, true
	placed.IncidentInForce, unknown.IncidentInForce = &on, &lost
	table, err := journalquery.Operator([]journalquery.Journal{load(t, "run.journal", build(t,
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, approval},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, both},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, withOrders},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, placed},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, unknown},
		dec(event.EngineStateEventType, 3, d, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x",
			ScopeOrderIDs: []string{"tw-1"}, ScopeOrderInstruments: on.ScopeOrderInstruments})))}, journalquery.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{
		"after run-1.log, latched false; incident engine-state:A:1 in force, degraded on " + event.ReconciliationComponentCash + ", sale attempted false",
		"after run-1.log, latched false; incident engine-state:A:1 in force, degraded on SPY;" + event.ReconciliationComponentCash + ", sale attempted false",
		"after run-1.log, latched false; incident engine-state:A:1 in force, degraded on " + event.ReconciliationComponentCash + ", orders tw-1 (every instrument frozen while one is named), sale attempted false",
		"after run-1.log, latched false; incident engine-state:A:1 in force, degraded on " + event.ReconciliationComponentCash + ", orders tw-1 (SPY) (each freezing its instrument), sale attempted false",
		"after run-1.log, latched false; incident engine-state:A:1 in force, degraded on " + event.ReconciliationComponentCash + ", orders no record states (every instrument frozen), sale attempted false",
	} {
		if got := cell(table, i, "action"); got != want {
			t.Errorf("row %d: %s, want %s", i, got, want)
		}
	}
}

// TestAnIRAApprovalListsItsRebalanceInProgress: an IRA approval states no
// latch; the query lists the rebalance in progress it carries, or none
// (ADR 0026, point 5).
func TestAnIRAApprovalListsItsRebalanceInProgress(t *testing.T) {
	d := at(time.March, 2)
	ira := func(rebalance any) map[string]any {
		return map[string]any{
			"account_id": "A", "previous_log": "run-1.log", "previous_log_final_hash": "sha256:" + strings.Repeat("0", 64),
			"incident_id": "", "approved_by": "owner", "approved_at": d, "boost": nil, "incident_in_force": nil, "starting_book": nil,
			"momentum": map[string]any{"rebalance_in_progress": rebalance},
		}
	}
	working := map[string]any{"decision_id": "targets-decided:A:2026-02-27T21:00:00Z", "decision_time": "2026-02-27T21:00:00Z", "phase": event.RebalancePhaseSellsWorking, "client_order_ids": []string{"A-1", "A-2"}}
	table, err := journalquery.Operator([]journalquery.Journal{load(t, "ira.journal", build(t,
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, ira(nil)},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, ira(working)}))}, journalquery.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{
		"after run-1.log, no rebalance in progress; no incident",
		"after run-1.log, rebalance targets-decided:A:2026-02-27T21:00:00Z in progress (sells-working: A-1;A-2); no incident",
	} {
		if len(table.Rows) != 2 || cell(table, i, "action") != want {
			t.Errorf("rows %v, want row %d: %s", table.Rows, i, want)
		}
	}
}

// TestAnEngineStateIsReadUnderItsVersionsRules: journal-query refuses a
// strategy.engine.state record stating what its schema version cannot, as
// the engine does (ADR 0015).
func TestAnEngineStateIsReadUnderItsVersionsRules(t *testing.T) {
	d := at(time.March, 2)
	p := event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x",
		ScopeOrderIDs: []string{"tw-1"}, ScopeOrderInstruments: []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}}
	_, err := journalquery.Operator([]journalquery.Journal{load(t, "run.journal", build(t, snap(d), dec(event.EngineStateEventType, 2, d, p), snap(at(time.March, 3))))}, journalquery.Filter{})
	if err == nil || !strings.Contains(err.Error(), "scope_order_instruments") {
		t.Errorf("a version 2 record stating an order's instrument: %v", err)
	}
}

// TestAFirstRunsApprovalNamesNoPreviousLogAndItsBook: a first run's
// approval names no previous log and states the starting book the adapter
// compares its first reading with, so the report says so rather than
// leaving the previous log blank; a fresh run's approval stating a book
// shows it too (ADR 0019 and ADR 0027, amended 2026-10-18). Only Boost's
// approval shows the one sale back to 98%, the joint account's margin rule,
// which an IRA never makes (docs/manual/states-and-kill-switch.md).
func TestAFirstRunsApprovalNamesNoPreviousLogAndItsBook(t *testing.T) {
	d := at(time.March, 2)
	first := event.OperatorRunApprovedPayload{
		AccountID: "A", ApprovedBy: "owner", ApprovedAt: d, Boost: event.BoostStateInForce{Latched: new(false)},
		StartingBook: &event.StartingBook{Positions: []event.AccountPosition{{InstrumentID: "IEF", Quantity: 3}, {InstrumentID: "SPY", Quantity: 147}}, TotalCash: -4211.37, Currency: "USD"},
	}
	ira := first
	ira.Boost, ira.Momentum = event.BoostStateInForce{}, &event.MomentumStateInForce{}
	ira.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 10000, Currency: "USD"}
	stated := first
	stated.PreviousLog, stated.PreviousLogFinalHash = "run-1.log", "sha256:"+strings.Repeat("0", 64)
	carried := stated
	carried.StartingBook, carried.Boost, carried.Momentum = nil, event.BoostStateInForce{}, &event.MomentumStateInForce{}
	carried.IncidentInForce = &event.IncidentInForce{IncidentID: "engine-state:A:1", State: event.EngineStateHalted, SaleAttempted: new(false)}
	js := []journalquery.Journal{load(t, "run.journal", build(t,
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, first},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, ira},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, stated},
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, carried},
	))}
	table, err := journalquery.Operator(js, journalquery.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{
		"first run, no previous log, latched false; no incident; starting book holdings IEF 3;SPY 147, total cash -4211.37 USD",
		"first run, no previous log, no rebalance in progress; no incident; starting book holdings none, total cash 10000 USD",
		"after run-1.log, latched false; no incident; starting book holdings IEF 3;SPY 147, total cash -4211.37 USD",
		"after run-1.log, no rebalance in progress; incident engine-state:A:1 in force, halted",
	} {
		if got := cell(table, i, "action"); got != want {
			t.Errorf("row %d: %q, want %q", i, got, want)
		}
	}

	// An IRA approval stating the sale attempted is refused, never listed
	// with the sale left unsaid.
	attempted := carried
	attempted.IncidentInForce = &event.IncidentInForce{IncidentID: "engine-state:A:1", State: event.EngineStateHalted, SaleAttempted: new(true)}
	if _, err := journalquery.Operator([]journalquery.Journal{load(t, "ira.journal", build(t,
		rec{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, attempted}))}, journalquery.Filter{}); err == nil ||
		!strings.Contains(err.Error(), "an IRA has no sale back to 98%") {
		t.Errorf("an IRA approval stating the sale attempted: %v", err)
	}
}
