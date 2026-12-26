package report_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// stateAlert is the one alert s raises for instance, failing the test
// otherwise.
func stateAlert(t *testing.T, s *stream, instance string) report.Alert {
	t.Helper()
	got, err := report.Alerts(s.out, instance)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("kinds = %v", kinds(got))
	}
	return got[0]
}

// TestTheDegradedAlertTextForARiskLimitBreach is the golden text of a
// Degraded alert the risk gate raised: its scope is the instruments whose
// orders broke a hard limit (ADR 0026, point 3), not a difference a
// reconciliation found, and its recovery is the halted-account runbook
// (docs/manual/states-and-kill-switch.md, "The account's state").
func TestTheDegradedAlertTextForARiskLimitBreach(t *testing.T) {
	s := newStream(t)
	s.engineState(0, event.EngineStateDegraded, event.EngineStateReasonRiskLimitBreached, "SPY")
	a := stateAlert(t, s, "boost")
	if a.Kind != report.KindDegraded {
		t.Fatalf("kind = %v", a.Kind)
	}
	const want = "Engine degraded since 2024-01-02T21:00:00Z: risk-limit-breached. figures. " +
		"The risk gate refused an order that broke a hard limit; the order-refused alert names it. " +
		"Scope: instruments [SPY], orders [], cash []. Account: joint. " +
		"Withheld: every buy, and every order on the named instruments, except, on the instrument Boost holds, the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-16). " +
		"Still going: sells of other instruments, sized from IBKR's latest holding. " +
		"Recovery is a person's: docs/runbooks/halted-account.md, \"First, in every case\". " +
		"This alert repeats until you acknowledge it; acknowledge with alert key: engine-state:degraded:risk-limit-breached:SPY||:2024-01-02T21:00:00Z@joint"
	if a.Body != want {
		t.Errorf("degraded body =\n%s\nwant\n%s", a.Body, want)
	}
}

// TestAHaltedRiskLimitAlertPointsAtTheHaltedAccountRunbook: an order with no
// journalled decision halts the account (ADR 0026, point 3); no
// reconciliation ran, so the page points at the halted-account runbook.
func TestAHaltedRiskLimitAlertPointsAtTheHaltedAccountRunbook(t *testing.T) {
	s := newStream(t)
	s.engineState(0, event.EngineStateHalted, event.EngineStateReasonRiskLimitBreached)
	a := stateAlert(t, s, "boost")
	if !contains(a.Body, "docs/runbooks/halted-account.md") || contains(a.Body, "reconciliation.md") {
		t.Errorf("halted body points at the wrong runbook: %q", a.Body)
	}
}

// TestAnIRADegradedAlertNamesNoSaleBackTo98: the sale back to 98% does not
// apply to the IRAs (ADR 0019, amended 2026-10-16: "It does not apply ...
// to the IRAs"; ADR 0026, point 4, "Halted"), so neither an IRA's Degraded
// page nor its Halted page names it.
func TestAnIRADegradedAlertNamesNoSaleBackTo98(t *testing.T) {
	s := newIRAStream(t)
	s.engineState(0, event.EngineStateDegraded, event.EngineStateReasonRiskLimitBreached, "AAA")
	a := stateAlert(t, s, iraInstance)
	const want = "Withheld: every buy, and every order on the named instruments. " +
		"Still going: sells of other instruments, sized from IBKR's latest holding. "
	if !contains(a.Body, want) || contains(a.Body, "98%") || contains(a.Body, "margin") {
		t.Errorf("IRA degraded body =\n%s\nwant it to contain\n%s\nand name no sale back to 98%%", a.Body, want)
	}

	h := newIRAStream(t)
	h.engineState(0, event.EngineStateHalted, event.EngineStateReasonRiskLimitBreached)
	if a := stateAlert(t, h, iraInstance); contains(a.Body, "98%") || !contains(a.Body, "no new orders") {
		t.Errorf("IRA halted body names the sale back to 98%%: %q", a.Body)
	}
}

// unexplainedCash records a reconciliation that found only the cash
// unexplained on account, its result, and the Degraded state it caused.
func (s *stream) unexplainedCash(n int, account, input string) {
	s.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:"+input, day(n), event.ReconciliationResultPayload{
		AccountID: account, ReconciliationID: "morning:" + input, InputID: input, AnchorID: "snapshot:0",
		Classification: event.ReconciliationUnexplained, Action: event.ReconciliationActionDegrade, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{
			{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 98770, Residual: -1230, Explanations: []string{}},
		},
		ScopeCashComponents: []string{event.ReconciliationComponentCash},
		Detail:              "unexplained: total cash",
	})
	s.caused(input)
	s.add(event.EngineStateEventType, event.EngineStateScopedVersion, "engine-state:"+input, day(n), event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "reconciliation morning " + input,
		ScopeCashComponents: []string{event.ReconciliationComponentCash},
	})
	s.caused(input)
}

// TestACashOnlyReconciliationPageFreezesNoInstrument: a cash-only
// discrepancy names no instrument (ADR 0019, amended 2026-09-24), so the page
// a reconciliation sends withholds every buy and leaves every sell going,
// as the engine-state text does; it names no frozen instrument and no sale
// back to 98%.
func TestACashOnlyReconciliationPageFreezesNoInstrument(t *testing.T) {
	s := newIRAStream(t)
	s.unexplainedCash(1, iraInstance, "reconciliation:1")
	a := stateAlert(t, s, iraInstance)
	if a.Kind != report.KindReconciliation {
		t.Fatalf("kind = %v", a.Kind)
	}
	const want = "The account is Degraded on cash [total-cash]: it opens no new risk and refuses every buy; every sell continues, sized from IBKR's latest holding."
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !strings.Contains(body, want) || strings.Contains(body, "frozen") || strings.Contains(body, "98%") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s", name, body, want)
		}
	}
}

// TestAnIRAReconciliationPageNamesNoSaleBackTo98: an IRA Degraded on an
// instrument, or Halted, by a reconciliation keeps no sale back to 98%
// (ADR 0019, amended 2026-10-15 and 2026-10-16), so its page names none.
func TestAnIRAReconciliationPageNamesNoSaleBackTo98(t *testing.T) {
	s := newIRAStream(t)
	s.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:r", day(1), event.ReconciliationResultPayload{
		AccountID: iraInstance, ReconciliationID: "morning:r", InputID: "r", AnchorID: "snapshot:0",
		Classification: event.ReconciliationUnexplained, Action: event.ReconciliationActionDegrade,
		Components: []event.ReconciliationComponent{
			{Component: event.ReconciliationComponentPosition, InstrumentID: "AAA", Book: 10, Expected: 10, Observed: 9, Residual: -1, Explanations: []string{}},
		},
		ScopeInstrumentIDs: []string{"AAA"}, Detail: "unexplained: AAA",
	})
	s.caused("r")
	a := stateAlert(t, s, iraInstance)
	if !contains(a.Body, "the named instruments are frozen; sells of other instruments continue") || contains(a.Body, "98%") || contains(a.Body, "joint") {
		t.Errorf("IRA degraded reconciliation body: %q", a.Body)
	}

	h := newIRAStream(t)
	h.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:r", day(1), event.ReconciliationResultPayload{
		AccountID: iraInstance, ReconciliationID: "morning:r", InputID: "r", Classification: event.ReconciliationUnverifiable, Action: event.ReconciliationActionHalt,
		Components: []event.ReconciliationComponent{}, Unverifiable: []string{"the broker's positions could not be read"}, Detail: "unverifiable",
	})
	h.caused("r")
	if a := stateAlert(t, h, iraInstance); !contains(a.Body, "The account is Halted: no order is released.") || contains(a.Body, "98%") {
		t.Errorf("IRA halted reconciliation body: %q", a.Body)
	}
}

// TestABoostReconciliationPageNamesTheSaleOnlyForBoostsInstrument: the joint
// account Degraded on an instrument keeps the one sale back toward 98% on
// the instrument Boost holds (ADR 0026, point 4, "Degraded"; ADR 0019,
// amended 2026-10-16). Halted keeps it too (amended 2026-10-15), which
// TestABoostHaltedPageKeepsTheSaleBackTo98 pins.
func TestABoostReconciliationPageNamesTheSaleOnlyForBoostsInstrument(t *testing.T) {
	s := newStream(t)
	s.mismatch(1, "reconciliation:1")
	a := stateAlert(t, s, "boost")
	if want := "the named instruments are frozen, except, on the instrument Boost holds, the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-16); sells of other instruments continue."; !contains(a.Body, want) {
		t.Errorf("boost degraded reconciliation body =\n%s\nwant it to contain\n%s", a.Body, want)
	}
}

// TestABoostHaltedPageKeepsTheSaleBackTo98: the joint account Halted keeps
// the one sale back toward 98% when Boost's exit fires or the margin alarm is
// urgent (ADR 0019, amended 2026-10-15; ADR 0026, point 4, "Halted"), so both
// the page a reconciliation sends and the engine-state page name it, as ADR
// 0019's "Every alert states" list requires of what the system still does.
func TestABoostHaltedPageKeepsTheSaleBackTo98(t *testing.T) {
	r := newStream(t)
	r.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:r", day(1), event.ReconciliationResultPayload{
		AccountID: "joint", ReconciliationID: "morning:r", InputID: "r", Classification: event.ReconciliationUnverifiable, Action: event.ReconciliationActionHalt,
		Components: []event.ReconciliationComponent{}, Unverifiable: []string{"the broker's positions could not be read"}, Detail: "unverifiable",
	})
	r.caused("r")
	const reconciliationWant = "The account is Halted: no order is released, except the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-15)."
	a := stateAlert(t, r, "boost")
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !contains(body, reconciliationWant) {
			t.Errorf("boost halted reconciliation %s =\n%s\nwant it to contain\n%s", name, body, reconciliationWant)
		}
	}

	h := newStream(t)
	h.engineState(0, event.EngineStateHalted, event.EngineStateReasonRiskLimitBreached)
	const stateWant = "It places no new orders; the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent is the only exception (ADR 0019 amendment, 2026-10-15)."
	if a := stateAlert(t, h, "boost"); !contains(a.Body, stateWant) {
		t.Errorf("boost halted engine-state body =\n%s\nwant it to contain\n%s", a.Body, stateWant)
	}
}

// TestACashOnlyReconciliationOverAnOrderScopeKeepsTheOrdersInstrumentFrozen:
// an affected order freezes its instrument (ADR 0019, amended 2026-09-24,
// "An affected order freezes its instrument"), so when a state naming an
// order is in force and a cash-only reconciliation moves nothing, the page
// names the order in the state and keeps its instrument frozen; it never
// says every sell continues.
func TestACashOnlyReconciliationOverAnOrderScopeKeepsTheOrdersInstrumentFrozen(t *testing.T) {
	s := newStream(t)
	s.add(event.EngineStateEventType, event.EngineStateScopedVersion, "state:0", day(0), event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "figures",
		ScopeOrderIDs: []string{"order-1"}})
	s.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:r", day(1), event.ReconciliationResultPayload{
		AccountID: "joint", ReconciliationID: "morning:r", InputID: "r", AnchorID: "snapshot:0",
		Classification: event.ReconciliationUnexplained, Action: event.ReconciliationActionDegrade, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{
			{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 98770, Residual: -1230, Explanations: []string{}},
		},
		ScopeCashComponents: []string{event.ReconciliationComponentCash},
		Detail:              "unexplained: total cash",
	})
	s.caused("r")
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Kind != report.KindReconciliation {
		t.Fatalf("kinds = %v", kinds(got))
	}
	const want = "The account is Degraded on orders [order-1] and cash [total-cash]: it opens no new risk and refuses buys; every instrument is frozen while an order is named"
	for name, body := range map[string]string{"body": got[1].Body, "public body": got[1].PublicBody} {
		if !contains(body, want) || contains(body, "every sell continues") || contains(body, "sells of other instruments") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s\nand never say every sell or other instruments' sells continue", name, body, want)
		}
	}
}

// cashOnlyResult records a cash-only reconciliation result that degrades the
// account, caused by input.
func (s *stream) cashOnlyResult(n int, input string) {
	s.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:"+input, day(n), event.ReconciliationResultPayload{
		AccountID: s.accountID(), ReconciliationID: "morning:" + input, InputID: input, AnchorID: "snapshot:0",
		Classification: event.ReconciliationUnexplained, Action: event.ReconciliationActionDegrade, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{
			{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 98770, Residual: -1230, Explanations: []string{}},
		},
		ScopeCashComponents: []string{event.ReconciliationComponentCash},
		Detail:              "unexplained: total cash",
	})
	s.caused(input)
}

// TestACashOnlyReconciliationWhoseStateNamesAnOrderKeepsItsInstrumentFrozen:
// the state a cash-only reconciliation moved the account to names an order,
// so that order's instrument is frozen (ADR 0019, amended 2026-09-24, "An
// affected order freezes its instrument") and the page never says every sell
// continues.
func TestACashOnlyReconciliationWhoseStateNamesAnOrderKeepsItsInstrumentFrozen(t *testing.T) {
	s := newStream(t)
	s.cashOnlyResult(1, "r")
	s.add(event.EngineStateEventType, event.EngineStateScopedVersion, "engine-state:r", day(1), event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "reconciliation morning r",
		ScopeOrderIDs: []string{"order-1"}, ScopeCashComponents: []string{event.ReconciliationComponentCash},
	})
	s.caused("r")
	a := stateAlert(t, s, "boost")
	if a.Kind != report.KindReconciliation {
		t.Fatalf("kind = %v", a.Kind)
	}
	const want = "The account is Degraded on orders [order-1] and cash [total-cash]: it opens no new risk and refuses buys; every instrument is frozen while an order is named"
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !contains(body, want) || contains(body, "every sell continues") || contains(body, "sells of other instruments") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s\nand never say every sell or other instruments' sells continue", name, body, want)
		}
	}
}

// approveIncident records the owner's approval of a fresh run at day(n)
// carrying an incident in force in state, on instruments and cash; a
// Halted incident names neither (event.IncidentInForce). It is recorded at
// schema version 6, which could not state the incident's orders, so they
// are unknown. The incident's ID is the stream account's, as
// risklimit.Gate.move derives it.
func (s *stream) approveIncident(n int, id, state string, instruments, cash []string) {
	s.approveIncidentAt(n, 6, id, state, instruments, nil, cash)
}

// approveIncidentAt is approveIncident at schema version, naming orders in
// the incident's scope too (from version 7); on an IRA's log the momentum
// run records its acceptance after it (acceptIfMomentum).
func (s *stream) approveIncidentAt(n int, version uint32, id, state string, instruments, orders, cash []string) {
	p := event.OperatorRunApprovedPayload{
		AccountID: s.accountID(), PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: day(n), Boost: event.BoostStateInForce{Latched: new(false)},
		IncidentInForce: &event.IncidentInForce{
			IncidentID: "engine-state:" + s.accountID() + ":0", State: state,
			ScopeInstrumentIDs: instruments, ScopeOrderIDs: orders, ScopeCashComponents: cash, SaleAttempted: new(true),
		},
	}
	if s.momentum() {
		// An IRA makes no sale back to 98% (ADR 0026, point 4).
		p.Boost, p.Momentum = event.BoostStateInForce{}, &event.MomentumStateInForce{}
		p.IncidentInForce.SaleAttempted = new(false)
	}
	s.add(event.OperatorRunApprovedEventType, version, id, day(n), p)
	s.acceptIfMomentum(day(n))
}

// unknownOrdersNote is the sentence a joint-account page ends its effect
// with when the state's orders are unknown: the approval that carried the
// incident states none (event.IncidentInForce), and the gate restores none
// (risklimit.Gate.RestoreIncidentState), so the engine's own sells of their
// instruments may continue. It says what the kill switch would stop: every
// order, every sell included, except in the margin account the one sale
// back toward 98% (ADR 0026, point 3, the kill switch's row), and nothing
// already at IBKR (docs/runbooks/reconciliation.md, "First, in every case",
// step 4). The effect before it already says to treat those instruments as
// frozen, so the note does not say it again. It says where the orders are
// recorded: every strategy.engine.state record of the incident, from the one
// whose ID is the incident's onward, in the run log where it opened and in
// every later run's log up to this one, since the incident keeps its ID
// through each carried run (risklimit.Gate.RestoreIncidentState) and a later
// record widens a Degraded scope (ADR 0019, amended 2026-09-24). It never
// asserts a freeze.
const unknownOrdersNote = unknownOrdersHead + ", except the one sale back toward 98%" + unknownOrdersTail

// iraUnknownOrdersNote is unknownOrdersNote for an IRA, which makes no sale
// back toward 98% (ADR 0019, amended 2026-10-16), so its kill switch refuses
// every order without exception.
const iraUnknownOrdersNote = unknownOrdersHead + unknownOrdersTail

const unknownOrdersHead = " The approval that carried the incident in force records none of its orders, so this run's gate was not told them: " +
	"the engine's own sells of their instruments may continue. " +
	"To stop them, engage the kill switch (docs/runbooks/reconciliation.md, \"First, in every case\", step 4): it refuses every order of the account, every sell included"

const unknownOrdersTail = ", and cancels nothing already at IBKR, which you cancel in IBKR's own app. " +
	"The orders are the scope_order_ids of the incident's strategy.engine.state records from the one whose ID is the incident's onward, " +
	"in the run log where the incident opened and in every later run's log up to this one, since a later record widens the scope; " +
	"journal-query operator on this run's log shows the incident's ID."

// reconciliationAlerts is every reconciliation alert s raises for Boost.
func reconciliationAlerts(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	var out []report.Alert
	for _, a := range got {
		if a.Kind == report.KindReconciliation {
			out = append(out, a)
		}
	}
	return out
}

// TestACashOnlyReconciliationAfterAnApprovedIncidentFailsClosed: a fresh
// run's approval recorded before schema version 7 carries the incident in
// force without its order scope (event.IncidentInForce), so the reporter
// cannot know the incident named no order. An order freezes its instrument
// (ADR 0019, amended 2026-09-24, "An affected order freezes its
// instrument"), so a cash-only reconciliation that moves nothing never says
// every sell continues; and since the gate was given no order either
// (risklimit.Gate.RestoreIncidentState), the page says to treat those
// orders' instruments as frozen and check them, never that the gate freezes
// them. The state's name is never an empty scope list.
func TestACashOnlyReconciliationAfterAnApprovedIncidentFailsClosed(t *testing.T) {
	s := newStream(t)
	s.approveIncident(0, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{event.ReconciliationComponentCash})
	s.cashOnlyResult(1, "r")
	a := stateAlert(t, s, "boost")
	const want = "The account is Degraded on cash [total-cash] and any orders the incident in force named: it opens no new risk and refuses buys; " +
		"treat the instruments of any orders the incident in force named as frozen, except, on the instrument Boost holds, the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-16); " +
		"sells of other instruments continue." + unknownOrdersNote
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !contains(body, want) || contains(body, "every sell continues") || contains(body, "Degraded on :") || contains(body, "are frozen") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s\nand never say every sell continues or that the gate freezes them", name, body, want)
		}
	}
}

// TestAnIRACashOnlyReconciliationAfterAnApprovedIncidentFailsClosed is the
// IRA's whole effect for a carried Degraded incident whose orders are
// unknown: as on the joint account it never says every sell continues and
// says to treat those orders' instruments as frozen, but it names no sale
// back toward 98%, which applies to Boost's margin account alone (ADR 0026,
// point 4, "Degraded"; ADR 0019, amended 2026-10-16).
func TestAnIRACashOnlyReconciliationAfterAnApprovedIncidentFailsClosed(t *testing.T) {
	s := newIRAStream(t)
	s.approveIncident(0, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{event.ReconciliationComponentCash})
	s.cashOnlyResult(1, "r")
	a := stateAlert(t, s, iraInstance)
	if a.Kind != report.KindReconciliation {
		t.Fatalf("kind = %v", a.Kind)
	}
	const want = "The account is Degraded on cash [total-cash] and any orders the incident in force named: it opens no new risk and refuses buys; " +
		"treat the instruments of any orders the incident in force named as frozen; " +
		"sells of other instruments continue." + iraUnknownOrdersNote
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !contains(body, want) || contains(body, "every sell continues") || contains(body, "98%") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s\nand never say every sell continues or name the sale back toward 98%%", name, body, want)
		}
		if n := strings.Count(body, "as frozen"); n != 1 {
			t.Errorf("%s says to treat instruments as frozen %d times, want once:\n%s", name, n, body)
		}
	}
}

// TestAnInstrumentResultAfterAnApprovedIncidentJoinsKnownAndUnknownScope:
// a reconciliation that names an instrument and moves nothing widens the
// carried incident's scope to the union (ADR 0019, amended 2026-09-24),
// which keeps its unknown orders; the page names both parts of the state
// and freezes the named instrument while saying to treat the unknown
// orders' instruments as frozen too.
func TestAnInstrumentResultAfterAnApprovedIncidentJoinsKnownAndUnknownScope(t *testing.T) {
	s := newStream(t)
	s.approveIncident(0, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{event.ReconciliationComponentCash})
	s.mismatchAlone(1, "reconciliation:1")
	a := stateAlert(t, s, "boost")
	const want = "The account is Degraded on instruments [SPY] and cash [total-cash] and any orders the incident in force named: it opens no new risk and refuses buys; " +
		"the named instruments are frozen; treat the instruments of any orders the incident in force named as frozen too, except, on the instrument Boost holds, the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-16); " +
		"sells of other instruments continue." + unknownOrdersNote
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !contains(body, want) || contains(body, "every sell continues") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s", name, body, want)
		}
	}
}

// TestAPendingCashReadAfterAnApprovedIncidentNamesItsUnknownOrders: a
// pending cash read moves no state (ADR 0019, amended 2026-10-21), so the
// account stays in the carried incident's state, unknown orders included;
// a carried Halted incident names no scope, so nothing is added to it. A
// kill-switch record that does not read leaves the switch possibly off, so
// the advice to stop the unknown orders with it stays.
func TestAPendingCashReadAfterAnApprovedIncidentNamesItsUnknownOrders(t *testing.T) {
	const frozen = "treat the instruments of any orders the incident in force named as frozen, except, on the instrument Boost holds, the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-16); " +
		"sells of other instruments continue"
	const staysOnCash = "it remains Degraded on cash if unexplained after the Flex reader covers 2024-01-03 or more than 2 sessions close since, whichever comes first."
	for _, c := range []struct {
		state string
		cash  []string
		kill  string
		want  string
	}{
		{event.EngineStateDegraded, []string{event.ReconciliationComponentCash}, "", "the account stays Degraded on cash [total-cash] and any orders the incident in force named; while it is Degraded every buy is refused; " +
			frozen + "; " + staysOnCash + unknownOrdersNote},
		{event.EngineStateDegraded, []string{event.ReconciliationComponentCash}, "unread", "the account stays Degraded on cash [total-cash] and any orders the incident in force named; while it is Degraded every buy is refused; " +
			frozen + "; the kill switch's latest record cannot be read, so it may be engaged, and if it is, every order is refused but the one sale back to 98%: buys and every other sell; " +
			staysOnCash + unknownOrdersNote},
		// An engaged switch already stops those orders, so the note
		// advising it is left out.
		{event.EngineStateDegraded, []string{event.ReconciliationComponentCash}, "engaged", "the account stays Degraded on cash [total-cash] and any orders the incident in force named; the kill switch is engaged, so every order is refused but the one sale back to 98%: buys and every other sell; " +
			staysOnCash},
		{event.EngineStateHalted, nil, "", "the account stays Halted; while it is Halted every order is refused but the one sale back to 98%: buys and every other sell;"},
	} {
		s := newStream(t)
		s.approveIncident(0, "operator-run-approved:x", c.state, nil, c.cash)
		if c.kill != "" {
			s.add(event.KillSwitchEventType, event.KillSwitchSchemaVersion, "kill:0", day(0),
				event.KillSwitchPayload{AccountID: s.accountID(), AsOf: day(0), Engaged: c.kill == "engaged", Operator: "owner", Detail: "by hand"})
			if c.kill == "unread" {
				s.out[len(s.out)-1].SchemaVersion = 99
			}
		}
		s.pendingRead(1, "reconciliation:1", -1230, "")
		got := reconciliationAlerts(t, s)
		if len(got) != 1 {
			t.Fatalf("%s: reconciliation alerts = %d", c.state, len(got))
		}
		for name, body := range map[string]string{"body": got[0].Body, "public body": got[0].PublicBody} {
			if !contains(body, c.want) || (c.kill == "engaged" && strings.Contains(body, unknownOrdersHead)) {
				t.Errorf("%s %s =\n%s\nwant it to contain\n%s", c.state, name, body, c.want)
			}
		}
	}
}

// TestAStateRecordAfterAnApprovedIncidentKeepsItsOrdersUnknown: the gate
// restores an approved incident's instruments and cash only
// (risklimit.Gate.RestoreIncidentState), and every state record it writes
// restates its own scope (risklimit.Gate.consequence, degrade), so a record
// of the same run carries the incident forward without its orders, never
// with them proven none. For the rest of the run, the page keeps failing
// closed, whether the state comes from the record a reconciliation caused
// or from an earlier record in force; the next run's approval carrying no
// incident starts it clear, and the cash-only wording returns.
func TestAStateRecordAfterAnApprovedIncidentKeepsItsOrdersUnknown(t *testing.T) {
	s := newStream(t)
	s.approveIncident(0, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{event.ReconciliationComponentCash})
	s.cashOnlyResult(1, "r1")
	s.add(event.EngineStateEventType, event.EngineStateScopedVersion, "engine-state:r1", day(1), event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "reconciliation morning r1",
		ScopeCashComponents: []string{event.ReconciliationComponentCash},
	})
	s.caused("r1")
	s.cashOnlyResult(2, "r2")
	got := reconciliationAlerts(t, s)
	if len(got) != 2 {
		t.Fatalf("reconciliation alerts = %d", len(got))
	}
	const want = "The account is Degraded on cash [total-cash] and any orders the incident in force named: it opens no new risk and refuses buys; treat the instruments of any orders the incident in force named as frozen"
	for i, a := range got {
		for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
			if !contains(body, want) || !contains(body, unknownOrdersNote) || contains(body, "every sell continues") {
				t.Errorf("page %d %s =\n%s\nwant it to contain\n%s", i, name, body, want)
			}
		}
	}

	// The next run's log opens with its own approval (ADR 0027, amended
	// 2026-10-17); one carrying no incident starts it clear.
	fresh := newStream(t)
	fresh.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:y", day(3), event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("1", 64),
		ApprovedBy: "owner", ApprovedAt: day(3), Boost: event.BoostStateInForce{Latched: new(false)},
	})
	fresh.cashOnlyResult(4, "r3")
	got = reconciliationAlerts(t, fresh)
	if len(got) != 1 {
		t.Fatalf("reconciliation alerts = %d", len(got))
	}
	const cashOnlyText = "The account is Degraded on cash [total-cash]: it opens no new risk and refuses every buy; every sell continues"
	if !contains(got[0].Body, cashOnlyText) || contains(got[0].Body, "any orders the incident in force named") {
		t.Errorf("after an approval with no incident =\n%s\nwant it to contain\n%s", got[0].Body, cashOnlyText)
	}
}

// TestACarriedIncidentsOrdersAreNamedFrozen: from schema version 7 a fresh
// run's approval states the orders its incident in force names
// (event.IncidentInForce.ScopeOrderIDs), and the gate restores them
// (risklimit.Gate.RestoreIncidentState), so the orders are known: an order
// freezes its instrument (ADR 0019, amended 2026-09-24, "An affected order
// freezes its instrument"), and version 7 does not state the order's
// instrument, so the gate freezes every instrument while it is named
// (risklimit.Gate.frozen): the page says so, never that other instruments'
// sells continue or that the orders are unknown, and a cash-only
// reconciliation never says every sell continues.
func TestACarriedIncidentsOrdersAreNamedFrozen(t *testing.T) {
	s := newStream(t)
	s.approveIncidentAt(0, 7, "operator-run-approved:x", event.EngineStateDegraded, nil, []string{"tw-1"}, []string{event.ReconciliationComponentCash})
	s.cashOnlyResult(1, "r")
	a := stateAlert(t, s, "boost")
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !contains(body, "every instrument is frozen while an order is named") || contains(body, "sells of other instruments") || contains(body, unknownOrdersHead) || contains(body, "any orders the incident in force named") || contains(body, "every sell continues") {
			t.Errorf("%s =\n%s\nwant every instrument frozen, never other instruments' sells continuing, the orders unknown or every sell continuing", name, body)
		}
	}
}

// TestThePageSaysWhatAnIncidentsOrdersFreeze: "an affected order freezes
// its instrument" (ADR 0019, amended 2026-09-24), so the pages say that the
// orders' instruments alone are frozen when every order's is stated (from
// approval version 8 and engine-state version 3), and that every instrument
// is when one is not or the orders are stated unknown (risklimit.Gate.frozen),
// whether the state came from the approval or from the run's own record.
func TestThePageSaysWhatAnIncidentsOrdersFreeze(t *testing.T) {
	spy := []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}
	for name, c := range map[string]struct {
		on      []string
		orders  []string
		placed  []event.OrderInstrument
		unknown bool
		want    []string
		not     []string
	}{
		"stated": {nil, []string{"tw-1"}, spy, false,
			[]string{"orders [tw-1 (SPY)]", "the instruments of the named orders are frozen", "ells of other instruments"}, []string{"every instrument is frozen", "no other sell"}},
		"stated, with an instrument": {[]string{"IEF"}, []string{"tw-1"}, spy, false,
			[]string{"orders [tw-1 (SPY)]", "the named instruments and the instruments of the named orders", "ells of other instruments"}, []string{"every instrument is frozen", "no other sell"}},
		"one not stated": {nil, []string{"tw-1", "tw-2"}, spy, false,
			[]string{"orders [tw-1 (SPY),tw-2]", "no other sell"}, []string{"sells of other instruments"}},
		"unknown": {nil, nil, nil, true,
			[]string{"orders no record states", "no other sell"}, []string{"sells of other instruments", "very sell continues", "every sell,"}},
	} {
		cash := []string{event.ReconciliationComponentCash}
		approved := newStream(t)
		approved.add(event.OperatorRunApprovedEventType, 8, "operator-run-approved:x", day(0), event.OperatorRunApprovedPayload{
			AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
			ApprovedBy: "owner", ApprovedAt: day(0), Boost: event.BoostStateInForce{Latched: new(false)},
			IncidentInForce: &event.IncidentInForce{IncidentID: "engine-state:joint:0", State: event.EngineStateDegraded, SaleAttempted: new(true),
				ScopeInstrumentIDs: c.on, ScopeCashComponents: cash, ScopeOrderIDs: c.orders, ScopeOrderInstruments: c.placed, OrdersUnknown: c.unknown},
		})
		start, ok, err := report.StateAtStartAlert(approved.out, nil)
		if err != nil || !ok || !strings.Contains(start.Body, c.want[0]) {
			t.Errorf("%s: the state at the start %q, %v, want it to name %q", name, start.Body, err, c.want[0])
		}
		approved.cashOnlyResult(1, "r")
		state := event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x",
			ScopeInstrumentIDs: c.on, ScopeCashComponents: cash, ScopeOrderIDs: c.orders, ScopeOrderInstruments: c.placed, OrdersUnknown: c.unknown}
		recorded := newStream(t)
		recorded.add(event.EngineStateEventType, 3, "state:0", day(0), state)
		widened := newStream(t)
		widened.add(event.EngineStateEventType, 3, "state:0", day(0), state)
		widened.cashOnlyResult(1, "r")
		for how, a := range map[string]report.Alert{
			"approved": stateAlert(t, approved, "boost"), "recorded": stateAlert(t, recorded, "boost"), "reconciled": reconciliationAlerts(t, widened)[0],
		} {
			for _, want := range c.want {
				if how == "recorded" && strings.HasPrefix(want, "the instruments of") {
					want = "instruments of the named orders"
				}
				if !contains(a.Body, want) {
					t.Errorf("%s, %s: body =\n%s\nwant it to contain %q", name, how, a.Body, want)
				}
			}
			for _, not := range append(c.not, unknownOrdersHead) {
				if contains(a.Body, not) {
					t.Errorf("%s, %s: body =\n%s\nwant it without %q", name, how, a.Body, not)
				}
			}
		}
	}
}

// TestTheReporterReadsAStateUnderItsVersionsRules: a strategy.engine.state
// record stating what its schema version cannot is refused, as the engine
// refuses it (ADR 0015).
func TestTheReporterReadsAStateUnderItsVersionsRules(t *testing.T) {
	s := newStream(t)
	s.add(event.EngineStateEventType, event.EngineStateScopedVersion, "state:0", day(0), event.EngineStatePayload{State: event.EngineStateDegraded,
		Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x", ScopeInstrumentIDs: []string{"SPY"}, OrdersUnknown: true})
	if _, err := report.Alerts(s.out, "boost"); err == nil || !strings.Contains(err.Error(), "orders_unknown") {
		t.Errorf("a version 2 record stating its orders unknown: %v", err)
	}
}
