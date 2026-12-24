package reconcile_test

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// referenceOrderFillChanges is the booking rule of OrderFillChanges written
// out the long way: sort the fills by FilledAt to the second, stably, and
// book each with OrderFillChange after every fill before it in that order
// (ADR 0019, amended 2026-12-02). OrderFillChanges must return exactly what
// this returns for every input, faults included.
func referenceOrderFillChanges(fills []event.TargetWeightFillPayload) []reconcile.Change {
	booking := make([]int, len(fills))
	for i := range booking {
		booking[i] = i
	}
	slices.SortStableFunc(booking, func(a, b int) int {
		return fills[a].FilledAt.Truncate(time.Second).Compare(fills[b].FilledAt.Truncate(time.Second))
	})
	changes := make([]reconcile.Change, len(fills))
	earlier := make([]event.TargetWeightFillPayload, 0, len(fills))
	for _, i := range booking {
		changes[i] = reconcile.OrderFillChange(fills[i], earlier)
		earlier = append(earlier, fills[i])
	}
	return changes
}

// randomFills is n synthetic partial fills drawn from r: up to three
// orders interleaved, both sides, fills reported out of the order they were
// made, several in one second, zero commissions, sub-cent commissions, and
// commissions and prices large enough that an order's running commission or
// a fill's value no longer fits a book's cents.
func randomFills(r *rand.Rand, n int) []event.TargetWeightFillPayload {
	commissions := []float64{0, 0, 0.004, 0.0049, 0.005, 0.35, 1.2345, 3e16, 4.6e16}
	prices := []float64{1, 0.0001, 101.37, 512.3051, 9e16}
	fills := make([]event.TargetWeightFillPayload, n)
	for i := range fills {
		side := event.OrderSideBuy
		if r.IntN(2) == 0 {
			side = event.OrderSideSell
		}
		commission := commissions[r.IntN(len(commissions))]
		if r.IntN(3) == 0 {
			commission = float64(r.IntN(100000)) / 10000
		}
		fills[i] = event.TargetWeightFillPayload{
			AccountID: "ira", ClientOrderID: fmt.Sprintf("tw-%d", r.IntN(3)), FillID: fmt.Sprintf("exec-%d", i),
			InstrumentID: "TLT", Side: side, Quantity: 1 + r.Int64N(3), Price: prices[r.IntN(len(prices))],
			Commission: commission,
			FilledAt:   closeAt.Add(time.Duration(r.IntN(8))*time.Second + time.Duration(r.IntN(1000))*time.Millisecond),
		}
	}
	return fills
}

// TestOrderFillChangesMatchesTheReferenceBooking: across many random runs
// of partial fills, OrderFillChanges books every fill exactly as the rule
// written out the long way does: the same cents, the same faults, each in
// its fill's own place.
func TestOrderFillChangesMatchesTheReferenceBooking(t *testing.T) {
	r := rand.New(rand.NewPCG(20261223, 27))
	faults := 0
	for run := range 400 {
		fills := randomFills(r, r.IntN(40))
		want := referenceOrderFillChanges(fills)
		got := reconcile.OrderFillChanges(fills)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("run %d: OrderFillChanges differs from the reference booking\n got %+v\nwant %+v", run, got, want)
		}
		for _, c := range want {
			if c.CashFault != "" {
				faults++
			}
		}
	}
	if faults == 0 {
		t.Fatal("the fixture no longer reaches a fill whose cents do not fit a book")
	}
}

// TestOrderFillChangesFaultsWhereTheRunningCommissionOverflows: an order's
// fourth fill of 3e16 dollars' commission takes its running commission past
// a book's cents, so that fill, and every later fill of that order, carries
// a fault, while the other order books as before.
func TestOrderFillChangesFaultsWhereTheRunningCommissionOverflows(t *testing.T) {
	var fills []event.TargetWeightFillPayload
	for i := range 5 {
		fills = append(fills,
			buyFill("tw-big", fmt.Sprintf("big-%d", i), 1, 3e16, 5-i),
			buyFill("tw-small", fmt.Sprintf("small-%d", i), 1, 0.004, i))
	}
	got := reconcile.OrderFillChanges(fills)
	if want := referenceOrderFillChanges(fills); !reflect.DeepEqual(got, want) {
		t.Fatalf("OrderFillChanges differs from the reference booking\n got %+v\nwant %+v", got, want)
	}
	for i, c := range got {
		// Booked in the order made, big-4 (minute 1) first, so big-1 and
		// big-0 are the fourth and fifth.
		overflow := c.ID == "big-1" || c.ID == "big-0"
		if (c.CashFault != "") != overflow {
			t.Errorf("fill %d (%s): fault %q, want a fault %v", i, c.ID, c.CashFault, overflow)
		}
	}
}

// BenchmarkOrderFillChanges books one order of many partial fills, reported
// in reverse of the order they were made.
func BenchmarkOrderFillChanges(b *testing.B) {
	for _, n := range []int{200, 1000, 2000} {
		fills := make([]event.TargetWeightFillPayload, n)
		for i := range fills {
			fills[i] = buyFill("tw-1", fmt.Sprintf("exec-%d", i), 1, 0.0049, n-i)
		}
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				reconcile.OrderFillChanges(fills)
			}
		})
	}
}
