package reconcile_test

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// The cost seam (ADR 0019, amended 2026-12-04): a cost the Flex reader
// journalled moves the expected cash as IBKR states it, windowed as a
// transfer. The amounts are synthetic.

// cost is a journalled cost of the Flex reader's costs ledger, dated at.
func cost(id, kind string, amount float64, at time.Time) reconcile.Change {
	return reconcile.CostChange(event.FlexLedgerIDPrefix+id, event.CostPayload{
		Kind: kind, Amount: amount, Currency: "USD", AsOf: at, TransactionID: id,
	})
}

func TestACostMovesTheCashAsIBKRStatesIt(t *testing.T) {
	changes := []reconcile.Change{
		cost("I1", event.CostInterestReceived, 12.34, midnight),
		cost("F1", event.CostFee, -2.5, midnight),
		cost("R1", event.CostFee, 0, midnight), // reversed: counts as nothing and is not named
	}
	r := classify(t, iraBook(), changes, observed(522.14, held("SPY", 147), held("TLT", 20)))
	if r.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
	if c := component(t, r, ""); !slices.Equal(c.Explanations, []string{"ibkr-flex:I1", "ibkr-flex:F1"}) {
		t.Errorf("cash: %+v", c)
	}
	off := classify(t, iraBook(), changes, observed(523.14, held("SPY", 147), held("TLT", 20)))
	if !strings.Contains(off.Detail, "broker interest, fees and commission adjustments 9.84") {
		t.Errorf("the detail lists the costs: %q", off.Detail)
	}
	if !reconcile.MovesCashAlone(changes[0]) || reconcile.MovesCashAlone(reconcile.Change{Kind: reconcile.ChangeFill}) {
		t.Error("a cost moves cash alone; a fill does not")
	}
}

func TestACostTheBookHoldsIsNotCountedAgain(t *testing.T) {
	// The close's book holds the rest of its New York day.
	r := classify(t, iraBook(), []reconcile.Change{cost("I0", event.CostInterestReceived, 12.34, closeAt.Add(time.Hour))}, observed(512.3, held("SPY", 147), held("TLT", 20)))
	if r.Classification != event.ReconciliationMatched {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
}

func TestACostWithNoCentCountIsUnverifiable(t *testing.T) {
	huge := cost("H1", event.CostFee, -1e300, midnight)
	if huge.CashFault == "" {
		t.Fatal("a cost past an int64 of cents has no cent count")
	}
	r := classify(t, iraBook(), []reconcile.Change{huge}, observed(512.3, held("SPY", 147), held("TLT", 20)))
	if r.Classification != event.ReconciliationUnverifiable {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
}

func TestTransfersInCountsCostsAndTheirRestatements(t *testing.T) {
	fill := reconcile.FillChange(event.TargetWeightFillPayload{
		AccountID: "ira", ClientOrderID: "tw-1", FillID: "0001f4e8.t.01.01", InstrumentID: "SPY",
		Side: event.OrderSideBuy, Quantity: 1, Price: 1, Commission: 1, FilledAt: midnight,
	})
	changes := []reconcile.Change{
		fill,
		transfer("T1", 100, midnight),
		cost("I1", event.CostInterestReceived, 12.34, midnight),      // counted at 10.00: adds 2.34
		cost("I2", event.CostInterestReceived, 5, midnight),          // counted at 5.00: adds nothing
		cost("0001f4e8.t.01.02", event.CostCommission, -1, midnight), // the fill's own: counted at -1.00, now nothing
		cost("0001f4e8.t.01.01", event.CostCommission, -1, midnight), // the fill's own, never counted: nothing
		cost("R1", event.CostFee, 0, midnight),                       // reversed, never counted: not named
		cost("F1", event.CostFee, -2.5, midnight),                    // new: -2.50
		cost("X1", event.CostFee, -2.5, midnight.Add(-24*time.Hour)), // before the window
		cost("900000106", event.CostCommission, -0.25, midnight),     // an adjustment of its own: -0.25
	}
	counted := map[string]int64{"ibkr-flex:T1": 0, "ibkr-flex:I1": 1000, "ibkr-flex:I2": 500, "ibkr-flex:0001f4e8.t.01.02": -100}
	sum, ids, err := reconcile.TransfersIn(changes, midnight, morning, counted, "USD")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ibkr-flex:I1", "ibkr-flex:0001f4e8.t.01.02", "ibkr-flex:F1", "ibkr-flex:900000106"}; sum != 234+100-250-25 || !slices.Equal(ids, want) {
		t.Errorf("sum %d, ids %v", sum, ids)
	}
	if _, _, err := reconcile.TransfersIn(changes[2:3], midnight, morning, map[string]int64{"ibkr-flex:I1": math.MinInt64}, "USD"); err == nil {
		t.Error("a restatement's difference past an int64 of cents is refused")
	}
}

func TestACountedCostRestatedOutOfTheWindowComesOff(t *testing.T) {
	// A $10 credit counted for a pending difference that IBKR restates to a
	// date beyond the reading, or before the window, now contributes nothing
	// there: the $10 counted comes off. A cost moved out of the window that
	// was never counted, and a transfer counted that is out of the window,
	// add nothing: only what was counted before is removed.
	later, earlier := morning.Add(time.Hour), midnight.Add(-24*time.Hour)
	changes := []reconcile.Change{
		cost("I1", event.CostInterestReceived, 10, later),
		cost("I2", event.CostInterestReceived, 7, earlier),
		cost("I3", event.CostInterestReceived, 3, later), // never counted
		transfer("T1", 100, later),                       // counted, a transfer
	}
	counted := map[string]int64{"ibkr-flex:I1": 1000, "ibkr-flex:I2": 700, "ibkr-flex:T1": 0}
	sum, ids, err := reconcile.TransfersIn(changes, midnight, morning, counted, "USD")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ibkr-flex:I1", "ibkr-flex:I2"}; sum != -1700 || !slices.Equal(ids, want) {
		t.Errorf("sum %d, ids %v", sum, ids)
	}
}
