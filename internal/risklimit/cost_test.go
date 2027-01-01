package risklimit_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// The cost seam (ADR 0019, amended 2026-12-04): broker interest, a fee or a
// commission adjustment the Flex reader journalled explains the cash it
// moved to the cent, as a transfer does. IBKR states each amount with its
// own sign, money in positive and money out negative, so the amount is the
// cash's change whatever its kind. The amounts are synthetic.

// posted records a cost the Flex reader journalled: kind, amount dollars
// as IBKR states it, minutes after the fixture time, under the ledger ID of
// IBKR's transaction id.
func posted(t *testing.T, g *risklimit.Gate, id, kind string, amount float64, minutes int) {
	t.Helper()
	if err := g.ObserveCost(event.FlexLedgerIDPrefix+id, costOf(id, kind, amount, minutes)); err != nil {
		t.Fatal(err)
	}
}

// restated records the cost id's nth restatement to amount.
func restated(t *testing.T, g *risklimit.Gate, id, n, kind string, amount float64, minutes int) {
	t.Helper()
	if err := g.ObserveCost(event.FlexLedgerIDPrefix+id+event.FlexCostRestated+n, costOf(id, kind, amount, minutes)); err != nil {
		t.Fatal(err)
	}
}

func costOf(id, kind string, amount float64, minutes int) event.CostPayload {
	return event.CostPayload{Kind: kind, Amount: amount, Currency: "USD", AsOf: at.Add(time.Duration(minutes) * time.Minute), TransactionID: id}
}

// pendingAt is a booked gate whose reader covered the day before, and whose
// first reconciliation found IBKR's cash at cash, a difference pending a
// reading.
func pendingAt(t *testing.T, cash float64) *risklimit.Gate {
	t.Helper()
	g := booked(t)
	flexRead(t, g, "20250304", at.Add(-12*time.Hour))
	if r := reconcileWith(t, g, "reconciliation:1", morningOf(cash, 10)); r.Result.Classification != event.ReconciliationPendingCashRead {
		t.Fatalf("setup: %s: %s", r.Result.Classification, r.Result.Detail)
	}
	return g
}

func TestOneInterestPostingExplainsTheWholePendingIncrease(t *testing.T) {
	// IBKR credits a month's interest; the morning reconciliation finds it
	// before the reader has read the day. The reader then records it and
	// covers the day: the next reconciliation settles the difference
	// explained by the posting, and the account stays Normal.
	g := pendingAt(t, 1012.34)
	posted(t, g, "I1", event.CostInterestReceived, 12.34, 30)
	flexRead(t, g, "20250305", at.Add(36*time.Hour))
	next := reconcileWith(t, g, "reconciliation:2", day(2, 1012.34))
	if next.Result.Classification != event.ReconciliationExplained {
		t.Fatalf("the next reconciliation: %s: %s", next.Result.Classification, next.Result.Detail)
	}
	if len(next.Settled) != 1 {
		t.Fatalf("want the pending difference settled once, got %+v", next.Settled)
	}
	s := next.Settled[0]
	if s.Result.Classification != event.ReconciliationExplained || s.State != nil {
		t.Fatalf("settled %s, state %+v: %s", s.Result.Classification, s.State, s.Result.Detail)
	}
	if cash := s.Result.Components[0]; !slices.Contains(cash.Explanations, "ibkr-flex:I1") || cash.Residual != 0 {
		t.Errorf("the interest explains it: %+v", cash)
	}
	if g.State() != risklimit.StateNormal {
		t.Errorf("an explained interest posting leaves the account %s", g.State())
	}
}

func TestAPostingThatExplainsPartOfTheDifferenceLeavesTheRestDegraded(t *testing.T) {
	g := pendingAt(t, 1012.34)
	posted(t, g, "I1", event.CostInterestReceived, 10, 30)
	flexRead(t, g, "20250305", at.Add(36*time.Hour))
	next := reconcileWith(t, g, "reconciliation:2", day(2, 1012.34))
	if len(next.Settled) != 1 {
		t.Fatalf("want the pending difference decided, got %+v", next.Settled)
	}
	s := next.Settled[0]
	if s.Result.Classification != event.ReconciliationUnexplained || s.State == nil || s.State.State != event.EngineStateDegraded {
		t.Fatalf("got %s, state %+v", s.Result.Classification, s.State)
	}
	if cash := s.Result.Components[0]; cash.Residual != 234 || !slices.Contains(cash.Explanations, "ibkr-flex:I1") {
		t.Errorf("the remainder, 2.34, is the difference: %+v", cash)
	}
	if !strings.Contains(s.Result.Detail, "2.34") || !strings.Contains(next.Result.Detail, "broker interest, fees and commission adjustments 10.00") {
		t.Errorf("the details name the remainder and the posting's part: %q; %q", s.Result.Detail, next.Result.Detail)
	}
	if c := next.Result.Classification; c == event.ReconciliationExplained || c == event.ReconciliationMatched {
		t.Errorf("the reading itself still finds 2.34 unexplained: %s: %s", c, next.Result.Detail)
	}
	if g.State() != risklimit.StateDegraded {
		t.Errorf("the account is %s", g.State())
	}
}

func TestAFeeExplainsACashDecrease(t *testing.T) {
	// A pending decrease withholds every buy; the reader's fee explains it
	// and the buys go again.
	g := pendingAt(t, 995)
	posted(t, g, "F1", event.CostFee, -5, 30)
	flexRead(t, g, "20250305", at.Add(36*time.Hour))
	next := reconcileWith(t, g, "reconciliation:2", day(2, 995))
	if next.Result.Classification != event.ReconciliationExplained || len(next.Settled) != 1 || next.Settled[0].Result.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s, settled %+v", next.Result.Classification, next.Settled)
	}
	if g.State() != risklimit.StateNormal {
		t.Errorf("the account is %s", g.State())
	}
	released(t, check(t, g, order(event.OrderSideBuy, 1, 0))[0])
}

func TestInterestPaidSubtractsAsIBKRStatesIt(t *testing.T) {
	g := booked(t)
	posted(t, g, "P1", event.CostInterestPaid, -3.21, 30)
	r := reconcileWith(t, g, "reconciliation:1", morningOf(996.79, 10))
	if r.Result.Classification != event.ReconciliationExplained || r.State != nil {
		t.Fatalf("got %s: %s", r.Result.Classification, r.Result.Detail)
	}
}

func TestARestatedPostingCountsAtItsLatestValue(t *testing.T) {
	for _, tx := range []string{"I1", "restated:7", "T:restated"} {
		t.Run(tx, func(t *testing.T) {
			g := pendingAt(t, 1012.34)
			posted(t, g, tx, event.CostInterestReceived, 10, 30)
			restated(t, g, tx, "1", event.CostInterestReceived, 12.34, 30)
			flexRead(t, g, "20250305", at.Add(36*time.Hour))
			next := reconcileWith(t, g, "reconciliation:2", day(2, 1012.34))
			if len(next.Settled) != 1 || next.Settled[0].Result.Classification != event.ReconciliationExplained || next.Result.Classification != event.ReconciliationExplained {
				t.Fatalf("got %s, settled %+v", next.Result.Classification, next.Settled)
			}
			if cash := next.Settled[0].Result.Components[0]; cash.Residual != 0 || !slices.Equal(cash.Explanations, []string{"ibkr-flex:" + tx}) {
				t.Errorf("want one posting at its corrected amount under its own ID, got %+v", cash)
			}
			if g.State() != risklimit.StateNormal {
				t.Errorf("the account is %s", g.State())
			}
		})
	}
}

func TestARestatementToNothingReversesThePosting(t *testing.T) {
	g := pendingAt(t, 1012.34)
	posted(t, g, "I1", event.CostInterestReceived, 12.34, 30)
	restated(t, g, "I1", "1", event.CostInterestReceived, 0, 30)
	flexRead(t, g, "20250305", at.Add(36*time.Hour))
	next := reconcileWith(t, g, "reconciliation:2", day(2, 1012.34))
	if len(next.Settled) != 1 || next.Settled[0].Result.Classification != event.ReconciliationUnexplained {
		t.Fatalf("a reversed posting explains nothing: %+v", next.Settled)
	}
	if cash := next.Settled[0].Result.Components[0]; cash.Residual != 1234 {
		t.Errorf("the whole difference remains: %+v", cash)
	}
}

func TestARestatementOfACostAlreadyCountedMovesTheDifference(t *testing.T) {
	// The posting is journalled before the reading, which counts it at its
	// first value and finds 2.34 pending; IBKR's restatement to the full
	// amount explains that remainder.
	g := booked(t)
	flexRead(t, g, "20250304", at.Add(-12*time.Hour))
	posted(t, g, "I1", event.CostInterestReceived, 10, 30)
	if r := reconcileWith(t, g, "reconciliation:1", morningOf(1012.34, 10)); r.Result.Classification != event.ReconciliationPendingCashRead {
		t.Fatalf("setup: %s: %s", r.Result.Classification, r.Result.Detail)
	}
	restated(t, g, "I1", "1", event.CostInterestReceived, 12.34, 30)
	flexRead(t, g, "20250305", at.Add(36*time.Hour))
	next := reconcileWith(t, g, "reconciliation:2", day(2, 1012.34))
	if len(next.Settled) != 1 || next.Settled[0].Result.Classification != event.ReconciliationExplained {
		t.Fatalf("the restatement explains the remainder: %+v", next.Settled)
	}
	if cash := next.Settled[0].Result.Components[0]; cash.Residual != 0 {
		t.Errorf("settled: %+v", cash)
	}
}

func TestAPostingDatedBeforeTheBookIsInTheBook(t *testing.T) {
	// The book's cash already holds a posting dated before it: counting it
	// again would invent a difference.
	g := booked(t)
	posted(t, g, "I0", event.CostInterestReceived, 12.34, -60)
	r := reconcileWith(t, g, "reconciliation:1", morningOf(1000, 10))
	if r.Result.Classification != event.ReconciliationMatched {
		t.Fatalf("got %s: %s", r.Result.Classification, r.Result.Detail)
	}
}

func TestACommissionAdjustmentThatIsAJournalledFillsCommissionIsNotCountedTwice(t *testing.T) {
	// The fill already books its 0.50 commission; a commission posting under
	// the fill's execution ID, or a correction of it, is that same
	// commission. One under another ID is an adjustment and counts.
	for _, tc := range []struct {
		name, id string
		cash     float64
	}{
		{"the fill's execution ID", "0001f4e8.t.01.01", 1003.5},
		{"a correction of the execution", "0001f4e8.t.01.02", 1003.5},
		{"an adjustment of its own", "900000106", 1003.25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := booked(t)
			released(t, check(t, g, order(event.OrderSideSell, 4, 10))[0])
			if err := g.ObserveFill(event.TargetWeightFillPayload{
				AccountID: "joint", ClientOrderID: "tw-sell", FillID: "0001f4e8.t.01.01", InstrumentID: "SPY",
				Side: event.OrderSideSell, Quantity: 4, Price: 1, Commission: 0.5, FilledAt: at.Add(time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
			amount := -0.5
			if tc.id == "900000106" {
				amount = -0.25
			}
			posted(t, g, tc.id, event.CostCommission, amount, 30)
			// 1000 + 4 - 0.50 = 1003.50, less 0.25 for the adjustment.
			r := reconcileWith(t, g, "reconciliation:1", morningOf(tc.cash, 6))
			if r.Result.Classification != event.ReconciliationExplained {
				t.Fatalf("got %s: %s", r.Result.Classification, r.Result.Detail)
			}
		})
	}
}

func TestCostInputsAreOneFactUnderTheirID(t *testing.T) {
	g := booked(t)
	posted(t, g, "I1", event.CostInterestReceived, 12.34, 30)
	// A redelivery changes nothing.
	posted(t, g, "I1", event.CostInterestReceived, 12.34, 30)
	if err := g.ObserveCost("ibkr-flex:I1", costOf("I1", event.CostInterestReceived, 99, 30)); err == nil || !strings.Contains(err.Error(), "reused") {
		t.Errorf("the ID stating another amount: %v", err)
	}
	if err := g.ObserveCost("ibkr-flex:I2:restated:1", costOf("I2", event.CostFee, -1, 30)); err == nil {
		t.Error("a restatement of a cost never recorded was accepted")
	}
	if err := g.ObserveCost("ibkr-flex:I1:restated:2", costOf("I1", event.CostInterestReceived, 1, 30)); err == nil {
		t.Error("a restatement out of turn was accepted")
	}
	if err := g.ObserveCost("ibkr-flex:I9", costOf("I1", event.CostInterestReceived, 1, 30)); err == nil {
		t.Error("an ID not the posting's was accepted")
	}
	restated(t, g, "I1", "1", event.CostInterestReceived, 12, 30)
	restated(t, g, "I1", "1", event.CostInterestReceived, 12, 30)
	// The first record delivered again after its restatement: the
	// restatement stands.
	posted(t, g, "I1", event.CostInterestReceived, 12.34, 30)
	if r := reconcileWith(t, g, "reconciliation:1", morningOf(1012, 10)); r.Result.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s: %s", r.Result.Classification, r.Result.Detail)
	}
}
