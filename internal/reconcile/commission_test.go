package reconcile_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// buyFill is a synthetic one-dollar TLT buy of quantity shares for order
// client, charged commission.
func buyFill(client, id string, quantity int64, commission float64, minute int) event.TargetWeightFillPayload {
	return event.TargetWeightFillPayload{
		AccountID: "ira", ClientOrderID: client, FillID: id, InstrumentID: "TLT", Side: event.OrderSideBuy,
		Quantity: quantity, Price: 1, Commission: commission, FilledAt: closeAt.Add(time.Duration(minute) * time.Minute),
	}
}

// book is the changes of fills in journal order, each booked after the
// fills of its own order before it: fills applied in the order they were
// made, as the gate books them.
func book(fills ...event.TargetWeightFillPayload) []reconcile.Change {
	changes := make([]reconcile.Change, 0, len(fills))
	earlier := map[string][]event.TargetWeightFillPayload{}
	for _, f := range fills {
		changes = append(changes, reconcile.OrderFillChange(f, earlier[f.ClientOrderID]))
		earlier[f.ClientOrderID] = append(earlier[f.ClientOrderID], f)
	}
	return changes
}

// TestAnOrdersCommissionIsRoundedOnce: an order's commission is booked
// rounded once, on the exact sum of its fills' commissions, not each fill's
// (ADR 0019, amended 2026-12-02). Three partial fills of 0.004 each round to
// nothing one by one, but the order's 0.012 is a cent.
func TestAnOrdersCommissionIsRoundedOnce(t *testing.T) {
	changes := book(
		buyFill("tw-1", "exec-1", 1, 0.004, 1),
		buyFill("tw-1", "exec-2", 1, 0.004, 2),
		buyFill("tw-1", "exec-3", 1, 0.004, 3),
	)
	var commission int64
	for _, c := range changes {
		if c.CashFault != "" {
			t.Fatalf("%s: %s", c.ID, c.CashFault)
		}
		commission += c.Commission
	}
	if commission != 1 {
		t.Errorf("the order's commissions book %d cents, want 1", commission)
	}
	// 512.30 - 3.00 - 0.01 = 509.29.
	r := classify(t, iraBook(), changes, observed(509.29, held("SPY", 147), held("TLT", 23)))
	if r.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
}

// TestSeveralOrdersRoundEachOrderOnce: interleaved partial fills of three
// orders. Rounded fill by fill they cost 0.02; rounded order by order they
// cost 0.03 (0.009, 0.0098 and 0.010 each round to a cent).
func TestSeveralOrdersRoundEachOrderOnce(t *testing.T) {
	commissions := []float64{0.003, 0.0049, 0.005, 0.003, 0.0049, 0.005, 0.003}
	var perFill int64
	for _, f := range commissions {
		c, err := reconcile.Cents(f)
		if err != nil {
			t.Fatal(err)
		}
		perFill += c
	}
	if perFill != 2 {
		t.Fatalf("the fixture no longer separates the rules: per-fill rounding is %d cents", perFill)
	}
	changes := book(
		buyFill("tw-a", "exec-a1", 1, commissions[0], 1),
		buyFill("tw-b", "exec-b1", 1, commissions[1], 2),
		buyFill("tw-c", "exec-c1", 1, commissions[2], 3),
		buyFill("tw-a", "exec-a2", 1, commissions[3], 4),
		buyFill("tw-b", "exec-b2", 1, commissions[4], 5),
		buyFill("tw-c", "exec-c2", 1, commissions[5], 6),
		buyFill("tw-a", "exec-a3", 1, commissions[6], 7),
	)
	// 512.30 - 7.00 - 0.03 = 505.27.
	r := classify(t, iraBook(), changes, observed(505.27, held("SPY", 147), held("TLT", 27)))
	if r.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
}

// TestEachFillsCentsAreTheOrdersRunningRoundedTotal: a fill books the
// order's rounded running commission less what its earlier fills booked, so
// the cents are whole, never negative for a nonnegative commission, and any
// run of an order's fills books the rounded total at its end less the
// rounded total before it: a book taken between two fills of an order
// bridges by the later fills alone.
func TestEachFillsCentsAreTheOrdersRunningRoundedTotal(t *testing.T) {
	changes := book(
		buyFill("tw-1", "exec-1", 1, 0.004, 1), // running 0.004 -> 0
		buyFill("tw-1", "exec-2", 1, 0.004, 2), // running 0.008 -> 1
		buyFill("tw-1", "exec-3", 1, 0.004, 3), // running 0.012 -> 1
		buyFill("tw-1", "exec-4", 1, 1.0, 4),   // running 1.012 -> 101
	)
	want := []int64{0, 1, 0, 100}
	for i, c := range changes {
		if c.Commission != want[i] || c.Cash != -100-want[i] {
			t.Errorf("%s: commission %d cash %d, want commission %d cash %d", c.ID, c.Commission, c.Cash, want[i], -100-want[i])
		}
	}
	if first := reconcile.FillChange(buyFill("tw-1", "exec-1", 1, 0.004, 1)); first != changes[0] {
		t.Errorf("an order's first fill is FillChange's: %+v, %+v", first, changes[0])
	}
	// A fill of another order before it does not count toward this one's.
	other := reconcile.OrderFillChange(buyFill("tw-2", "exec-9", 1, 0.004, 5), []event.TargetWeightFillPayload{buyFill("tw-1", "exec-1", 1, 0.004, 1)})
	if other.Commission != 0 {
		t.Errorf("another order's fill counted: %+v", other)
	}
}

// TestASellsCommissionIsRoundedPerOrderToo: a sell's proceeds are credited
// less the order's once-rounded commission.
func TestASellsCommissionIsRoundedPerOrderToo(t *testing.T) {
	sell := func(id string, commission float64, minute int) event.TargetWeightFillPayload {
		f := buyFill("tw-s", id, 1, commission, minute)
		f.Side, f.InstrumentID = event.OrderSideSell, "SPY"
		return f
	}
	changes := book(sell("exec-1", 0.004, 1), sell("exec-2", 0.004, 2))
	// 512.30 + 2.00 - 0.01 = 514.29.
	r := classify(t, iraBook(), changes, observed(514.29, held("SPY", 145), held("TLT", 20)))
	if r.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
}

// TestAnOrdersCommissionIsBookedInTheOrderItsFillsWereMade: a
// reconciliation counts the fills dated inside its window, to the second,
// so an order's commission is booked through its fills in the order they
// were made, by FilledAt to the second, and in the order applied within one
// second; applied in another order, the cents still follow the times (ADR
// 0019, amended 2026-12-02). Here the fill made first is applied second: it
// books the order's running 0.004, nothing, and the fill made after it the
// cent the running total reaches, so a book between them is bridged by the
// later fill alone.
func TestAnOrdersCommissionIsBookedInTheOrderItsFillsWereMade(t *testing.T) {
	made := []event.TargetWeightFillPayload{
		buyFill("tw-1", "exec-late", 1, 0.004, 3),  // applied first, made at minute 3
		buyFill("tw-1", "exec-early", 1, 0.004, 1), // applied second, made at minute 1
		buyFill("tw-1", "exec-same", 1, 0.004, 3),  // applied third, made in exec-late's second
	}
	changes := reconcile.OrderFillChanges(made)
	want := map[string]int64{"exec-early": 0, "exec-late": 1, "exec-same": 0}
	for i, c := range changes {
		if c.ID != made[i].FillID || c.Commission != want[c.ID] {
			t.Errorf("change %d: %s books commission %d, want %s booking %d", i, c.ID, c.Commission, made[i].FillID, want[made[i].FillID])
		}
	}
	// A book between the two minutes holds the earlier fill: 512.30 - 1.00
	// = 511.30. Only the later fills bridge it, booking the order's 0.012
	// rounded less its 0.004 rounded, a cent: 511.30 - 2.00 - 0.01 = 509.29.
	between := iraBook()
	between.AsOf = closeAt.Add(2 * time.Minute)
	between.Positions["TLT"] = 21
	between.Cash = 51130
	r := classify(t, between, changes, observed(509.29, held("SPY", 147), held("TLT", 23)))
	if r.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
}
