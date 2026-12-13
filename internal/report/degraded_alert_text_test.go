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
	const want = "The account is Degraded on orders [order-1] and cash [total-cash]: it opens no new risk and refuses buys; the named instruments and the named orders' instruments are frozen"
	for name, body := range map[string]string{"body": got[1].Body, "public body": got[1].PublicBody} {
		if !contains(body, want) || contains(body, "every sell continues") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s\nand never say every sell continues", name, body, want)
		}
	}
}

// cashOnlyResult records a cash-only reconciliation result that degrades the
// account, caused by input.
func (s *stream) cashOnlyResult(n int, input string) {
	s.add(event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "reconciliation-result:"+input, day(n), event.ReconciliationResultPayload{
		AccountID: "joint", ReconciliationID: "morning:" + input, InputID: input, AnchorID: "snapshot:0",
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
	const want = "The account is Degraded on orders [order-1] and cash [total-cash]: it opens no new risk and refuses buys; the named instruments and the named orders' instruments are frozen"
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !contains(body, want) || contains(body, "every sell continues") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s\nand never say every sell continues", name, body, want)
		}
	}
}

// TestACashOnlyReconciliationAfterAnApprovedIncidentFailsClosed: a fresh
// run's approval carries the incident in force without its order scope
// (event.IncidentInForce names instruments and cash only), so the reporter
// cannot know the incident named no order. An order freezes its instrument
// (ADR 0019, amended 2026-09-24, "An affected order freezes its
// instrument"), so a cash-only reconciliation that moves nothing gets the
// frozen wording, true whatever the orders were, never "every sell
// continues", and the state's name is never an empty scope list.
func TestACashOnlyReconciliationAfterAnApprovedIncidentFailsClosed(t *testing.T) {
	s := newStream(t)
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:x", day(0), event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: day(0), Boost: event.BoostStateInForce{Latched: new(false)},
		IncidentInForce: &event.IncidentInForce{
			IncidentID: "engine-state:joint:0", State: event.EngineStateDegraded,
			ScopeCashComponents: []string{event.ReconciliationComponentCash}, SaleAttempted: new(true),
		},
	})
	s.cashOnlyResult(1, "r")
	a := stateAlert(t, s, "boost")
	const want = "The account is Degraded on cash [total-cash] and any orders the incident in force named: it opens no new risk and refuses buys; the instruments of any orders the incident in force named are frozen"
	for name, body := range map[string]string{"body": a.Body, "public body": a.PublicBody} {
		if !contains(body, want) || contains(body, "every sell continues") || contains(body, "Degraded on :") {
			t.Errorf("%s =\n%s\nwant it to contain\n%s\nand never say every sell continues", name, body, want)
		}
	}
}
