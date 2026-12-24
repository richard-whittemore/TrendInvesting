package reconcile

import (
	"errors"
	"fmt"
	"math/big"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// fillsAt is when the synthetic fills of these tests are made, give or take
// seconds and minutes.
var fillsAt = time.Date(2025, time.March, 4, 21, 0, 0, 0, time.UTC)

// referenceOrderFillChanges is the booking rule of OrderFillChanges written
// out the long way, as it stood before OrderFillChanges carried each order's
// running commission: sort the fills by FilledAt to the second, stably, and
// book each with referenceOrderFillChange after every fill before it in that
// order (ADR 0019, amended 2026-12-02). OrderFillChanges must return exactly
// what this returns for every input, faults included.
func referenceOrderFillChanges(fills []event.TargetWeightFillPayload) []Change {
	booking := make([]int, len(fills))
	for i := range booking {
		booking[i] = i
	}
	slices.SortStableFunc(booking, func(a, b int) int {
		return fills[a].FilledAt.Truncate(time.Second).Compare(fills[b].FilledAt.Truncate(time.Second))
	})
	changes := make([]Change, len(fills))
	earlier := make([]event.TargetWeightFillPayload, 0, len(fills))
	for _, i := range booking {
		changes[i] = referenceOrderFillChange(fills[i], earlier)
		earlier = append(earlier, fills[i])
	}
	return changes
}

// referenceOrderFillChange is OrderFillChange's rule kept whole, sharing none
// of the helpers OrderFillChanges books with: the fill's value rounded to
// the cent, and its commission the order's rounded running commission
// through it less that before it, summed over earlier afresh.
func referenceOrderFillChange(p event.TargetWeightFillPayload, earlier []event.TargetWeightFillPayload) Change {
	value, valueErr := roundCents(new(big.Rat).Mul(decimal(p.Price), new(big.Rat).SetFrac64(p.Quantity, event.QuantityUnits(p.QuantityScale))))
	before := new(big.Rat)
	for _, f := range earlier {
		if f.ClientOrderID == p.ClientOrderID {
			before.Add(before, decimal(f.Commission))
		}
	}
	through := new(big.Rat).Add(before, decimal(p.Commission))
	roundedBefore, beforeErr := roundCents(before)
	roundedThrough, throughErr := roundCents(through)
	commission, commissionErr := int64(0), errors.Join(beforeErr, throughErr)
	if commissionErr == nil {
		commission, commissionErr = subCents(roundedThrough, roundedBefore)
	}
	c := Change{QuantityScale: p.QuantityScale, ID: p.FillID, Kind: ChangeFill, InstrumentID: p.InstrumentID, At: p.FilledAt, Shares: p.Quantity, Commission: commission}
	var sumErr error
	if p.Side == event.OrderSideSell {
		c.Shares = -p.Quantity
		c.Cash, sumErr = subCents(value, commission)
	} else {
		var cost int64
		if cost, sumErr = addCents(value, commission); sumErr == nil {
			c.Cash, sumErr = subCents(0, cost)
		}
	}
	if err := errors.Join(valueErr, commissionErr, sumErr); err != nil {
		c.CashFault = fmt.Sprintf("fill %s: %v", p.FillID, err)
	}
	return c
}

// oneDollarBuy is a synthetic one-dollar TLT buy of quantity shares for
// order client, charged commission, made minute minutes after fillsAt.
func oneDollarBuy(client, id string, quantity int64, commission float64, minute int) event.TargetWeightFillPayload {
	return event.TargetWeightFillPayload{
		AccountID: "ira", ClientOrderID: client, FillID: id, InstrumentID: "TLT", Side: event.OrderSideBuy,
		Quantity: quantity, Price: 1, Commission: commission, FilledAt: fillsAt.Add(time.Duration(minute) * time.Minute),
	}
}

// randomFills is n synthetic partial fills drawn from r: up to three
// orders interleaved, both sides, whole and fractional quantity scales, fills
// reported out of the order they were made, several in one second, zero and
// sub-cent commissions, and commissions and prices large enough that an
// order's running commission or a fill's value no longer fits a book's cents.
// It also draws inputs event.TargetWeightFillPayload.Validate refuses before
// any fill is booked (an empty client order ID, a negative commission, a
// sub-second FilledAt): deliberately wider than the journal admits, so the
// two bookings are compared on more than the valid domain.
func randomFills(r *rand.Rand, n int) []event.TargetWeightFillPayload {
	commissions := []float64{0, 0, 0.004, 0.0049, 0.005, 0.35, 1.2345, -0.004, -0.005, -0.35, 3e16, 4.6e16, -4.6e16}
	clients := []string{"tw-0", "tw-1", ""}
	scales := []int64{0, event.FractionalQuantityScale}
	prices := []float64{1, 0.0001, 101.37, 512.3051, 9e16}
	fills := make([]event.TargetWeightFillPayload, n)
	for i := range fills {
		side := event.OrderSideBuy
		if r.IntN(2) == 0 {
			side = event.OrderSideSell
		}
		commission := commissions[r.IntN(len(commissions))]
		if r.IntN(3) == 0 {
			commission = float64(r.IntN(200000)-100000) / 10000
		}
		fills[i] = event.TargetWeightFillPayload{
			AccountID: "ira", ClientOrderID: clients[r.IntN(len(clients))], FillID: fmt.Sprintf("exec-%d", i),
			QuantityScale: scales[r.IntN(len(scales))],
			InstrumentID:  "TLT", Side: side, Quantity: 1 + r.Int64N(30000), Price: prices[r.IntN(len(prices))],
			Commission: commission,
			FilledAt:   fillsAt.Add(time.Duration(r.IntN(8))*time.Second + time.Duration(r.IntN(1000))*time.Millisecond),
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
		got := OrderFillChanges(fills)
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
			oneDollarBuy("tw-big", fmt.Sprintf("big-%d", i), 1, 3e16, 5-i),
			oneDollarBuy("tw-small", fmt.Sprintf("small-%d", i), 1, 0.004, i))
	}
	got := OrderFillChanges(fills)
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
		// big-1's running commission through it is four fills of 3e16.
		if want := "fill big-1: 120000000000000000.00 dollars is more cents than a book can count"; c.ID == "big-1" && c.CashFault != want {
			t.Errorf("big-1 fault %q, want %q", c.CashFault, want)
		}
	}
}

// TestOrderFillChangesNamesTheValueThatOverflows: two shares at 9e16
// dollars are worth more cents than a book can count, so the fill carries a
// fault naming the fill and its exact dollars, as the reference booking
// does.
func TestOrderFillChangesNamesTheValueThatOverflows(t *testing.T) {
	fill := oneDollarBuy("tw-1", "dear", 2, 0, 0)
	fill.Price = 9e16
	fills := []event.TargetWeightFillPayload{fill}
	got := OrderFillChanges(fills)
	if want := referenceOrderFillChanges(fills); !reflect.DeepEqual(got, want) {
		t.Fatalf("OrderFillChanges differs from the reference booking\n got %+v\nwant %+v", got, want)
	}
	if want := "fill dear: 180000000000000000.00 dollars is more cents than a book can count"; got[0].CashFault != want {
		t.Fatalf("fault %q, want %q", got[0].CashFault, want)
	}
}

// BenchmarkOrderFillChanges books one order of many partial fills, reported
// in reverse of the order they were made.
func BenchmarkOrderFillChanges(b *testing.B) {
	for _, n := range []int{200, 1000, 2000} {
		fills := make([]event.TargetWeightFillPayload, n)
		for i := range fills {
			fills[i] = oneDollarBuy("tw-1", fmt.Sprintf("exec-%d", i), 1, 0.0049, n-i)
		}
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				OrderFillChanges(fills)
			}
		})
	}
}
