package targetweight_test

import (
	"bytes"
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

const dormantDividend = "strictly decoded but not counted: no rules version counts a dividend yet"

// oldDividendHandler preserves the preamble and takes the former default
// dispatch. Only the handler sees the substitution, never the recorder.
func oldDividendHandler(h replay.Handler) replay.Handler {
	return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		if in.Type == event.DividendEventType {
			in.Type = "unread.dividend"
		}
		return h.Apply(ctx, in)
	})
}

func dividendInput(t *testing.T, s *stream, at time.Time, tax bool) event.Envelope {
	t.Helper()
	p := event.DividendPayload{Posting: "dividend", Symbol: "AAA", Amount: 123.45, Currency: "USD", AsOf: at, TransactionID: "T-1001"}
	if tax {
		p.Posting, p.Amount, p.TransactionID = "withholding-tax", -18.52, "T-1002"
	}
	in := s.envelope(t, event.DividendEventType, 1, "ibkr-flex:"+p.TransactionID, at, p)
	in.Source = event.FlexSource
	return in
}

func mustRefuseWithNoOutput(t *testing.T, h replay.Handler, in event.Envelope, want string) {
	t.Helper()
	out, err := h.Apply(t.Context(), in)
	if len(out) != 0 || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s %s: %d outputs, %v, want only refusal %q", in.ID, in.Payload, len(out), err, want)
	}
}

func sameDividendDecisions(t *testing.T, got, want []event.Envelope) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d decisions, old dispatch gave %d", len(got), len(want))
	}
	for i, e := range got {
		if !bytes.Equal(event.CanonicalEnvelopeBytes(e), event.CanonicalEnvelopeBytes(want[i])) {
			t.Fatalf("decision %d differs: %s vs %s", i, e.Payload, want[i].Payload)
		}
	}
}

func compareDividendInput(t *testing.T, h, old replay.Handler, in event.Envelope) []event.Envelope {
	t.Helper()
	if in.Type == event.DividendEventType {
		mustRefuseWithNoOutput(t, old, in, "unread.dividend")
		mustRefuseWithNoOutput(t, h, in, dormantDividend)
		return nil
	}
	out, err := h.Apply(t.Context(), in)
	before, oldErr := old.Apply(t.Context(), in)
	if err != nil || oldErr != nil {
		t.Fatalf("%s: %v, old dispatch: %v", in.ID, err, oldErr)
	}
	sameDividendDecisions(t, out, before)
	return out
}

func checkDividendResidual(t *testing.T, e event.Envelope, id, class, action string) event.ReconciliationResultPayload {
	t.Helper()
	r := resultOf(t, e)
	if e.Type != event.ReconciliationResultEventType || r.InputID != id || !r.CashCompared || r.Classification != class || r.Action != action {
		t.Fatalf("result for %s: %+v", id, r)
	}
	found := false
	for _, c := range r.Components {
		if c.Component == event.ReconciliationComponentCash {
			found = c.Residual == 10493
		}
		for _, explanation := range c.Explanations {
			if strings.Contains(explanation, "ibkr-flex:T-100") {
				t.Fatalf("dividend counted: %+v", c)
			}
		}
	}
	if !found {
		t.Fatalf("want 10493 cents pending or unexplained: %+v", r)
	}
	return r
}

type dividendBook struct {
	account string
	book    func(*testing.T) (*targetweight.Handler, *stream)
	shares  int64
	cash    float64
}

func dividendBooks() []dividendBook {
	ira := func(t *testing.T) (*targetweight.Handler, *stream) {
		h, s, _ := bookedIRA(t)
		return h, s
	}
	return []dividendBook{{iraAccount, ira, 10, 1000}, {"joint", cashBookedBoost, 147, -4700}}
}

func TestADividendIsCountedNeitherDirectlyNorWhenLate(t *testing.T) {
	for _, tc := range dividendBooks() {
		for _, when := range []string{"direct", "pending"} {
			t.Run(tc.account+"/"+when, func(t *testing.T) {
				h, s := tc.book(t)
				control, _ := tc.book(t)
				old := oldDividendHandler(control)
				apply := func(in event.Envelope) []event.Envelope { return compareDividendInput(t, h, old, in) }
				status := func(day string, at time.Time) {
					apply(s.envelope(t, event.FlexStatusEventType, event.FlexStatusSchemaVersion, "status:"+day, at, event.FlexStatusPayload{AccountID: tc.account, State: event.FlexStateRead, CheckedAt: at, CoveredTo: day}))
				}
				day := newYorkDay("2025-01-03")
				obs := observation(tc.account, tc.shares, tc.cash+104.93)
				obs.AsOf = day.Add(17 * time.Hour)
				id := "reconciliation:1"
				if when == "pending" {
					status("20250102", sessionEnd(0).Add(30*time.Minute))
					pending := apply(reconciliationInput(t, s, id, obs))
					if len(pending) != 1 {
						t.Fatalf("pending moved state: %+v", pending)
					}
					checkDividendResidual(t, pending[0], id, event.ReconciliationPendingCashRead, event.ReconciliationActionAlert)
					obs.AsOf, obs.ReconciliationID = obs.AsOf.Add(2*time.Hour), "morning:2"
					id = "reconciliation:2"
				}
				apply(dividendInput(t, s, day, false))
				apply(dividendInput(t, s, day, true))
				status("20250103", obs.AsOf.Add(-time.Hour))
				out := apply(reconciliationInput(t, s, id, obs))
				if len(out) < 2 || out[1].Type != event.EngineStateEventType {
					t.Fatalf("expected cash degradation: %+v", out)
				}
				first := checkDividendResidual(t, out[0], "reconciliation:1", event.ReconciliationUnexplained, event.ReconciliationActionDegrade)
				var state event.EngineStatePayload
				decode(t, out[1], &state)
				if state.State != event.EngineStateDegraded || len(state.ScopeInstrumentIDs)+len(state.ScopeOrderIDs) != 0 || !slices.Equal(state.ScopeCashComponents, []string{event.ReconciliationComponentCash}) {
					t.Fatalf("state %+v", state)
				}
				if when == "pending" {
					if len(out) != 3 || !strings.Contains(first.Detail, "covered 20250103 and its records do not explain it") || !strings.Contains(out[1].ID, "pending-cash:reconciliation:1") {
						t.Fatalf("settlement %s, state %s, %d outputs", first.Detail, out[1].ID, len(out))
					}
					checkDividendResidual(t, out[2], id, event.ReconciliationUnexplained, event.ReconciliationActionDegrade)
				} else if len(out) != 2 {
					t.Fatalf("direct: %d outputs", len(out))
				}
			})
		}
	}
}

func TestPositionsOnlyBoostIgnoresADividend(t *testing.T) {
	h, s := bookedBoost(t)
	control, _ := bookedBoost(t)
	old := oldDividendHandler(control)
	compareDividendInput(t, h, old, dividendInput(t, s, newYorkDay("2025-01-03"), false))
	out := compareDividendInput(t, h, old, reconciliationInput(t, s, "reconciliation:1", observation("joint", 147, -4595.07)))
	if len(out) != 1 || resultOf(t, out[0]).CashCompared || resultOf(t, out[0]).Classification != event.ReconciliationMatched {
		t.Fatalf("positions only: %+v", out)
	}
}

func TestALateDividendLeavesAPendingIncreaseUninvested(t *testing.T) {
	const day = "2025-02-28"
	base := released(t, simulateMomentum(t, momentumOptions{}).decisions)
	pending := simulateMomentum(t, momentumOptions{deposit: map[string]float64{day: 104.93}})
	h, err := targetweight.New(strategyVersion, momentumConfiguration(), targetweight.Options{DecideFrom: sessionEnd(0)})
	if err != nil {
		t.Fatal(err)
	}
	control, err := targetweight.New(strategyVersion, momentumConfiguration(), targetweight.Options{DecideFrom: sessionEnd(0)})
	if err != nil {
		t.Fatal(err)
	}
	old := oldDividendHandler(control)
	s := &stream{hash: pending.hash}
	var decisions []event.Envelope
	for _, in := range pending.inputs {
		s.sequence++
		in.Sequence = s.sequence
		out := compareDividendInput(t, h, old, in)
		decisions = append(decisions, out...)
		if in.ID == "reconciliation:"+day {
			checkDividendResidual(t, out[0], in.ID, event.ReconciliationPendingCashRead, event.ReconciliationActionAlert)
			compareDividendInput(t, h, old, dividendInput(t, s, newYorkDay(day), false))
			compareDividendInput(t, h, old, dividendInput(t, s, newYorkDay(day), true))
		}
	}
	if s.sequence != uint64(len(pending.inputs)+2) {
		t.Fatal("late postings missing")
	}
	buys := released(t, decisions)
	if len(base) <= 4 || len(buys) <= 4 || math.Abs(buys[4].Figures.CashAvailable-base[4].Figures.CashAvailable) > 1e-6 {
		t.Fatal("the pending increase changed the buy budget")
	}
}

func TestADividendBeforeTheApprovalCountsAsAPrelude(t *testing.T) {
	for _, cfg := range []event.TargetWeightConfigurationPayload{testConfiguration(), momentumConfiguration()} {
		for _, armed := range []bool{false, true} {
			for _, legacy := range []bool{false, true} {
				h, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: sessionEnd(0)})
				if err != nil {
					t.Fatal(err)
				}
				if armed {
					h.AwaitApproval()
				}
				s := &stream{hash: h.ConfigurationHash()}
				at := sessionEnd(0)
				mustApply(t, h, s.envelope(t, event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), "configuration", at, cfg))
				var dispatch replay.Handler = h
				reason := dormantDividend
				if legacy {
					dispatch = oldDividendHandler(h)
					reason = "unread.dividend"
				}
				if armed {
					reason = "before the owner's approval"
				}
				mustRefuseWithNoOutput(t, dispatch, dividendInput(t, s, at, false), reason)
				p := approval(false)
				if cfg.AccountID == iraAccount {
					p = *iraApproval(nil)
				}
				in := s.envelope(t, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", at, p)
				if armed {
					mustApply(t, h, in)
				} else {
					mustRefuseWithNoOutput(t, h, in, "straight after the configuration")
				}
			}
		}
	}
}

func replaceDividend(in event.Envelope, from, to string) event.Envelope {
	in.Payload = bytes.Replace(in.Payload, []byte(from), []byte(to), 1)
	in.PayloadHash = event.HashPayload(in.Payload)
	return in
}

// Compare independent runs after each attempt, including the gate's entire
// cash history and the approval prelude (ADRs 0019, 0027).
func dividendRefusals(t *testing.T, start func(*testing.T) (*targetweight.Handler, *stream)) (s *stream, refuse func(event.Envelope, string)) {
	t.Helper()
	h, s := start(t)
	control, _ := start(t)
	old := oldDividendHandler(control)
	return s, func(in event.Envelope, want string) {
		t.Helper()
		mustRefuseWithNoOutput(t, old, in, "unread.dividend")
		mustRefuseWithNoOutput(t, h, in, want)
		if !targetweight.SameState(h, control) {
			t.Fatalf("%s changed handler state relative to the old dispatch", in.ID)
		}
	}
}

func TestBothEnginesRefuseAMalformedDividendWithNoOutputAndStoreNothing(t *testing.T) {
	for _, start := range []func(*testing.T) (*targetweight.Handler, *stream){configured, momentumHandler} {
		s, refuse := dividendRefusals(t, start)
		in := dividendInput(t, s, sessionEnd(0), false)
		retry := replaceDividend(in, "123.45", "99.00")
		for _, tc := range []struct{ from, to, want string }{
			{`"amount":123.45,`, "", "states no amount"}, {"123.45", "null", "states no amount"}, {"123.45", "true", "amount"},
			{`"amount"`, `"Amount"`, "Amount"}, {`"amount"`, `"amount":123.45,"\u0061mount"`, "twice"},
			{`"amount"`, `"cash_amount":1,"amount"`, "cash_amount"}, {"}", "}}", "trailing"},
			{"USD", "usd", "currency"}, {"AAA", "A\xff", "UTF-8"}, {"AAA", `\ud800`, "surrogate"},
			{"00Z", "00.0000000001Z", "RFC 3339"}, {"123.45", "0", "non-zero"},
			{"T-1001", "T-1002", "record ID"}, {"123.45", "1.0049999999999999", "differs in value"}, {"123.45", "9007199254740993", "differs in value"},
		} {
			refuse(replaceDividend(in, tc.from, tc.to), tc.want)
			refuse(retry, dormantDividend)
		}
		for _, v := range []uint32{0, 2} {
			bad := in
			bad.SchemaVersion = v
			refuse(bad, "schema version")
			refuse(retry, dormantDividend)
		}
		for _, id := range []string{"ibkr-flex:T-1002", in.ID + ":restated:0", in.ID + ":restated:01", in.ID + ":restated:x"} {
			bad := in
			bad.ID = id
			refuse(bad, "record ID")
			refuse(retry, dormantDividend)
		}
		bad := in
		bad.Source = "fixture"
		refuse(bad, "source")
		bad = in
		bad.EventTime = in.EventTime.Add(time.Second)
		refuse(bad, "event time")
	}
}

func TestDividendRepeatsAndCorrectionsRemainDormant(t *testing.T) {
	for _, start := range []func(*testing.T) (*targetweight.Handler, *stream){configured, momentumHandler} {
		s, refuse := dividendRefusals(t, start)
		in := dividendInput(t, s, sessionEnd(0), false)
		tax := dividendInput(t, s, sessionEnd(0), true)
		correction := replaceDividend(in, "123.45", "99.00")
		correction.ID += ":restated:1"
		reversal := replaceDividend(in, "123.45", "0")
		reversal.ID += ":restated:2"
		orphan := replaceDividend(correction, "T-1001", "T-1003")
		orphan.ID = "ibkr-flex:T-1003:restated:1"
		for _, e := range []event.Envelope{in, in, tax, orphan, reversal} {
			refuse(e, dormantDividend)
		}
		for _, tc := range []struct{ raw, want string }{
			{"", "states no amount"}, {"null", "states no amount"}, {"1e-400", "differs in value"}, {"-1e-400", "differs in value"}, {"1e-1000001", "exponent outside"},
			{"1e999", "amount"}, {"-1e999", "amount"}, {"1.7976931348623157e+308", "more cents"}, {"-1.7976931348623157e+308", "more cents"},
		} {
			field := `"amount":` + tc.raw + ","
			if tc.raw == "" {
				field = ""
			}
			bad := replaceDividend(correction, `"amount":99.00,`, field)
			refuse(bad, tc.want)
			refuse(correction, dormantDividend)
		}
		tax.ID += ":restated:1"
		for _, e := range []event.Envelope{replaceDividend(tax, "-18.52", "-10"), reversal, in, correction} {
			refuse(e, dormantDividend)
		}
		for _, e := range []event.Envelope{in, correction} {
			amount := "123.45"
			if e.ID == correction.ID {
				amount = "99.00"
			}
			for from, to := range map[string]string{"dividend": "withholding-tax", "AAA": "BBB", "USD": "CAD", amount: "9.99"} {
				refuse(replaceDividend(e, from, to), dormantDividend)
			}
			later := replaceDividend(e, "21:00:00Z", "21:00:01Z")
			later.EventTime = later.EventTime.Add(time.Second)
			refuse(later, dormantDividend)
			refuse(replaceDividend(e, "21:00:00Z", "16:00:00-05:00"), dormantDividend)
			refuse(replaceDividend(e, "T-1001", "T-1002"), "record ID")
		}
	}
}

func TestAForeignCurrencyDividendRemainsUncounted(t *testing.T) {
	for _, tc := range dividendBooks() {
		h, s := tc.book(t)
		control, _ := tc.book(t)
		old := oldDividendHandler(control)
		cad := replaceDividend(replaceDividend(dividendInput(t, s, newYorkDay("2025-01-03"), false), "USD", "CAD"), "123.45", "9.99")
		compareDividendInput(t, h, old, cad)
		obs := observation(tc.account, tc.shares, tc.cash+9.99)
		out := compareDividendInput(t, h, old, reconciliationInput(t, s, "reconciliation:1", obs))
		if r := resultOf(t, out[0]); !r.CashCompared || r.Classification != event.ReconciliationUnexplained {
			t.Fatalf("CAD: %+v", r)
		}
	}
}
