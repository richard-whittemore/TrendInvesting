package report_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// fractionalCash is the journalled cash difference of the fractional
// examples: its text is in cents and the alert carries it unchanged.
const fractionalCash = "total cash: book -4700.00, fills 0.00, commissions 0.00, dividends 0.00, cash in lieu 0.00, expected -4700.00 USD, broker -4712.30 (residual -12.30)"

// netCash is the closing clause every compared-cash detail carries.
const netCash = "; cash is compared as one net total, IBKR's TotalCashValue, so unjournalled cash activities that offset one another are not detected"

// fractionalMismatch records an unexplained result at four-place fixed point
// (quantity scale 10000) with the given position components and the cash
// difference, its journalled detail in integer ticks as the reconciliation
// writes it (docs/manual/reconciliation.md, "What you see").
func (s *stream) fractionalMismatch(detail string, positions ...event.ReconciliationComponent) {
	components := []event.ReconciliationComponent{
		{Component: event.ReconciliationComponentCash, Book: -470000, Expected: -470000, Observed: -471230, Residual: -1230, Explanations: []string{}},
	}
	var scope []string
	for _, c := range positions {
		c.Component, c.Explanations = event.ReconciliationComponentPosition, []string{}
		components = append(components, c)
		scope = append(scope, c.InstrumentID)
	}
	s.add(event.ReconciliationResultEventType, event.ReconciliationResultFractionalVersion, "reconciliation-result:joint:r", day(1), event.ReconciliationResultPayload{
		QuantityScale: event.FractionalQuantityScale,
		AccountID:     "joint", ReconciliationID: "morning:r", InputID: "r", AnchorID: "snapshot:0",
		Classification: event.ReconciliationUnexplained, Action: event.ReconciliationActionDegrade, CashCompared: true, Currency: "USD",
		Components: components, ScopeInstrumentIDs: scope, ScopeCashComponents: []string{event.ReconciliationComponentCash},
		Detail: detail,
	})
}

// reconciliationBody is the private body of the one reconciliation alert s
// raises.
func reconciliationBody(t *testing.T, s *stream) string {
	t.Helper()
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Kind != report.KindReconciliation {
		t.Fatalf("alerts = %+v", got)
	}
	return got[0].Body
}

// TestAFractionalUnexplainedDifferenceReadsInShares: the owner's alert states
// a fractional holding's unexplained difference in shares, as the
// unverifiable result does, while the journalled detail keeps its integer
// ticks for replay (ADR 0016; docs/manual/reconciliation.md, "What you
// see"). The cash difference stays in cents, as journalled.
func TestAFractionalUnexplainedDifferenceReadsInShares(t *testing.T) {
	s := newStream(t)
	s.fractionalMismatch("unexplained: "+fractionalCash+"; QQQ: book 50000, expected 50000, broker 50250 (residual +250); SPY: book 123456, expected 123456, broker 123455 (residual -1)"+netCash,
		event.ReconciliationComponent{InstrumentID: "QQQ", Book: 50000, Expected: 50000, Observed: 50250, Residual: 250},
		event.ReconciliationComponent{InstrumentID: "SPY", Book: 123456, Expected: 123456, Observed: 123455, Residual: -1},
	)
	body := reconciliationBody(t, s)
	want := "unexplained: " + fractionalCash + "; QQQ: book 5, expected 5, broker 5.025 (residual +0.025); SPY: book 12.3456, expected 12.3456, broker 12.3455 (residual -0.0001)" + netCash + "."
	if !strings.Contains(body, want) {
		t.Errorf("body =\n%s\nwant it to contain\n%s", body, want)
	}
	for _, ticks := range []string{"123456", "123455", "residual -1)", "50250", "+250"} {
		if strings.Contains(body, ticks) {
			t.Errorf("body shows the integer ticks %q:\n%s", ticks, body)
		}
	}
}

// TestAWholeShareUnexplainedDifferenceReadsAsJournalled pins the whole-share
// alert's text: at quantity scale 0 a tick is a share, so the body carries
// the journalled detail exactly.
func TestAWholeShareUnexplainedDifferenceReadsAsJournalled(t *testing.T) {
	s := newStream(t)
	s.mismatch(1, "reconciliation:1")
	got, err := report.Alerts(s.out, "boost")
	if err != nil || len(got) != 1 {
		t.Fatalf("alerts = %+v, %v", got, err)
	}
	const want = "Reconciliation morning:reconciliation:1 at 2024-01-03T21:00:00Z against the book snapshot:0 found an unexplained difference in [SPY,total-cash]. " +
		"unexplained: total cash: expected -4700.00 USD, broker -4712.30 (residual -12.30); SPY: book 147, expected 147, broker 140 (residual -7). " +
		"The account is Degraded on instruments [SPY] and cash [total-cash]: it opens no new risk and refuses buys; the named instruments are frozen, except, on the instrument Boost holds, the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-16); sells of other instruments continue. " +
		"Check the named positions and cash at the broker. Leaving the state is never automatic. Recovery is a person's: docs/runbooks/reconciliation.md. " +
		"This alert repeats until you acknowledge it; acknowledge with alert key: reconciliation:reconciliation-result:joint:reconciliation:1@joint"
	if got[0].Body != want {
		t.Errorf("body =\n%s\nwant\n%s", got[0].Body, want)
	}
}

// TestAFractionalDetailThatCannotBeMatchedReadsAsJournalled: when a
// component's journalled text is not found exactly once in the detail, the
// alert carries the journalled detail unchanged rather than invent a figure.
func TestAFractionalDetailThatCannotBeMatchedReadsAsJournalled(t *testing.T) {
	spy := event.ReconciliationComponent{InstrumentID: "SPY", Book: 123456, Expected: 123456, Observed: 123455, Residual: -1}
	for name, detail := range map[string]string{
		"missing":   "unexplained: " + fractionalCash + "; SPY: book 123456, expected 123456, broker 123454 (residual -2)" + netCash,
		"twice":     "unexplained: " + fractionalCash + "; SPY: book 123456, expected 123456, broker 123455 (residual -1); SPY: book 123456, expected 123456, broker 123455 (residual -1)" + netCash,
		"no prefix": fractionalCash + "; SPY: book 123456, expected 123456, broker 123455 (residual -1)" + netCash,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.fractionalMismatch(detail, spy)
			body := reconciliationBody(t, s)
			if !strings.Contains(body, detail+".") || strings.Contains(body, "12.3455") {
				t.Errorf("body =\n%s\nwant the journalled detail unchanged:\n%s", body, detail)
			}
		})
	}
}

// TestTheReconciliationsOwnFractionalDetailReadsInShares feeds the
// reconciliation's own unexplained result through the alert, so the shares
// form follows the journalled text as the reconciliation writes it: a
// fractional book of 12.3456 SPY and $4,700.00 that the broker reports as
// 12.3455 SPY and $4,712.30.
func TestTheReconciliationsOwnFractionalDetailReadsInShares(t *testing.T) {
	asOf := day(1)
	book := reconcile.Book{QuantityScale: event.FractionalQuantityScale, AnchorID: "snapshot:0", AsOf: day(0), Positions: map[string]int64{"SPY": 123456}, CashSet: true, Cash: 470000, Currency: "USD"}
	result := reconcile.Classify(&book, nil, "r", event.ReconciliationPayload{
		QuantityScale: event.FractionalQuantityScale, AccountID: "joint", ReconciliationID: "morning:r", Trigger: event.ReconciliationTriggerMorning, AsOf: asOf,
		Unreadable: []string{}, Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 123455}}, TotalCash: 4712.3, Currency: "USD",
	})
	if result.Classification != event.ReconciliationUnexplained || !strings.Contains(result.Detail, "SPY: book 123456, expected 123456, broker 123455 (residual -1)") {
		t.Fatalf("the reconciliation's result: %+v", result)
	}
	s := newStream(t)
	s.add(event.ReconciliationResultEventType, result.SchemaVersion(), "reconciliation-result:joint:r", asOf, result)
	body := reconciliationBody(t, s)
	if !strings.Contains(body, "SPY: book 12.3456, expected 12.3456, broker 12.3455 (residual -0.0001)") || !strings.Contains(body, "(residual 12.30)") || strings.Contains(body, "123455") {
		t.Errorf("body =\n%s", body)
	}
}

// fractionalDegraded records the fractional SPY difference's unexplained
// result and the Degraded state it caused, the state's detail given (the
// risk gate's form is "reconciliation", the reconciliation ID and the
// journalled detail). The state names no cause, so the reconciliation alert
// does not stand in for it.
func (s *stream) fractionalDegraded(stateDetail func(event.ReconciliationResultPayload) string) {
	s.t.Helper()
	book := reconcile.Book{QuantityScale: event.FractionalQuantityScale, AnchorID: "snapshot:0", AsOf: day(0), Positions: map[string]int64{"SPY": 123456}, CashSet: true, Cash: 470000, Currency: "USD"}
	result := reconcile.Classify(&book, nil, "r", event.ReconciliationPayload{
		QuantityScale: event.FractionalQuantityScale, AccountID: "joint", ReconciliationID: "morning:r", Trigger: event.ReconciliationTriggerMorning, AsOf: day(1),
		Unreadable: []string{}, Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 123455}}, TotalCash: 4712.3, Currency: "USD",
	})
	s.add(event.ReconciliationResultEventType, result.SchemaVersion(), "reconciliation-result:joint:r", day(1), result)
	s.add(event.EngineStateEventType, event.EngineStateScopedVersion, "engine-state:joint:r", day(1), event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: stateDetail(result),
		ScopeInstrumentIDs: []string{"SPY"}, ScopeCashComponents: []string{event.ReconciliationComponentCash},
	})
}

// riskGateDetail is the Degraded state's detail as the risk gate writes it.
func riskGateDetail(r event.ReconciliationResultPayload) string {
	return "reconciliation " + r.ReconciliationID + " " + r.Detail
}

const spyInShares = "SPY: book 12.3456, expected 12.3456, broker 12.3455 (residual -0.0001)"

// stateBodies is the private text of the Degraded state's own alert and of
// the session-start state alert, for s.
func stateBodies(t *testing.T, s *stream) (degraded, start string) {
	t.Helper()
	got, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range got {
		if a.Kind == report.KindDegraded {
			degraded = a.Body
		}
	}
	if degraded == "" {
		t.Fatalf("no Degraded alert: %v", kinds(got))
	}
	a, ok, err := report.StateAtStartAlert(s.out, nil)
	if err != nil || !ok {
		t.Fatalf("state at start: %+v, %v, %v", a, ok, err)
	}
	return degraded, a.Body
}

// TestADegradedStateFromAFractionalDifferenceReadsInShares: the Degraded
// state's own alert and the session-start state alert state the difference
// in shares, as the reconciliation alert does, so one difference reads the
// same in every alert (docs/manual/reconciliation.md, "What you see").
func TestADegradedStateFromAFractionalDifferenceReadsInShares(t *testing.T) {
	s := newStream(t)
	s.fractionalDegraded(riskGateDetail)
	degraded, start := stateBodies(t, s)
	for name, body := range map[string]string{"degraded": degraded, "state at start": start} {
		if !strings.Contains(body, "reconciliation morning:r unexplained: ") || !strings.Contains(body, spyInShares) || strings.Contains(body, "123455") {
			t.Errorf("%s body =\n%s\nwant it to contain\n%s", name, body, spyInShares)
		}
	}
}

// TestADegradedStateThatCannotBeMatchedReadsAsJournalled: a state detail that
// is not exactly the risk gate's form of a result in the journal read is
// shown as recorded, never converted by guesswork.
func TestADegradedStateThatCannotBeMatchedReadsAsJournalled(t *testing.T) {
	for name, detail := range map[string]func(event.ReconciliationResultPayload) string{
		"another id":   func(r event.ReconciliationResultPayload) string { return "reconciliation morning:other " + r.Detail },
		"edited":       func(r event.ReconciliationResultPayload) string { return riskGateDetail(r) + " (edited)" },
		"no lead word": func(r event.ReconciliationResultPayload) string { return r.ReconciliationID + " " + r.Detail },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.fractionalDegraded(detail)
			degraded, start := stateBodies(t, s)
			for which, body := range map[string]string{"degraded": degraded, "state at start": start} {
				if !strings.Contains(body, "123455") || strings.Contains(body, spyInShares) {
					t.Errorf("%s body =\n%s\nwant the recorded detail unchanged", which, body)
				}
			}
		})
	}
}
