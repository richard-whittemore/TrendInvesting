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

// The placement of a cost IBKR dates by day alone (ADR 0019, amended
// 2026-12-04, "A cost dated by day alone"): the Flex reader stamps it at
// 00:00 New York on its day, but IBKR posts it with that day's end-of-day
// processing, so a book read during that day cannot hold it. Against a book
// stamped at its reading time on the cost's day it counts after the book; a
// book stamped at the close holds the rest of its day, the cost included.

// dayAfterClose is the close of 5 March 2025, the New York day midnight
// starts.
var dayAfterClose = closeAt.Add(24 * time.Hour)

// bookAt is iraBook stamped at asOf.
func bookAt(asOf time.Time) *reconcile.Book {
	b := iraBook()
	b.AsOf = asOf
	return b
}

// observedNextMorning is the reading of cash on the morning of 6 March.
func observedNextMorning(cash float64) event.ReconciliationPayload {
	o := observed(cash, held("SPY", 147), held("TLT", 20))
	o.AsOf = morning.Add(24 * time.Hour)
	return o
}

func TestADayOnlyCostCountsAfterAReadTimeBookOfItsDay(t *testing.T) {
	// A post-close reading withheld for its drift, stamped when it was read,
	// 20 minutes after the close: IBKR posts the day's interest that evening.
	book := bookAt(dayAfterClose.Add(20 * time.Minute))
	interest := []reconcile.Change{cost("I1", event.CostInterestReceived, 12.34, midnight)}
	r := classify(t, book, interest, observedNextMorning(524.64))
	if r.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
	if c := component(t, r, ""); !slices.Equal(c.Explanations, []string{"ibkr-flex:I1"}) {
		t.Errorf("cash: %+v", c)
	}
	sum, ids, err := reconcile.TransfersIn(interest, book.AsOf, morning.Add(24*time.Hour), nil, "USD")
	if err != nil || sum != 1234 || !slices.Equal(ids, []string{"ibkr-flex:I1"}) {
		t.Errorf("a pending difference's window counts it too: sum %d, ids %v, err %v", sum, ids, err)
	}
}

func TestADayOnlyCostCountsAfterAnApprovalStatedBookOfItsDay(t *testing.T) {
	// The owner states the starting book at a 10:00 New York approval on the
	// posting day: the book was read before the day's business.
	book := bookAt(midnight.Add(10 * time.Hour))
	r := classify(t, book, []reconcile.Change{cost("F1", event.CostFee, -2.5, midnight)}, observedNextMorning(509.8))
	if r.Classification != event.ReconciliationExplained {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
}

func TestADayOnlyCostIsInACloseStampedBookOfItsDay(t *testing.T) {
	// Unchanged: the day's close holds the rest of its day.
	book := bookAt(dayAfterClose)
	interest := []reconcile.Change{cost("I1", event.CostInterestReceived, 12.34, midnight)}
	r := classify(t, book, interest, observedNextMorning(512.3))
	if r.Classification != event.ReconciliationMatched {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
	until, err := reconcile.HeldUntil(*book)
	if err != nil {
		t.Fatal(err)
	}
	if sum, ids, err := reconcile.TransfersIn(interest, until, morning.Add(24*time.Hour), nil, "USD"); err != nil || sum != 0 || len(ids) != 0 {
		t.Errorf("sum %d, ids %v, err %v", sum, ids, err)
	}
}

func TestOnlyADayOnlyCostOfTheBooksOwnDayIsPlacedAfterIt(t *testing.T) {
	// A cost IBKR timed before the read-time book, and a day-only cost of
	// the day before, are in the book as before; so is a transfer dated by
	// day alone, which the Flex reader places itself.
	book := bookAt(dayAfterClose.Add(20 * time.Minute))
	changes := []reconcile.Change{
		cost("I2", event.CostInterestReceived, 12.34, midnight.Add(9*time.Hour)),
		cost("I3", event.CostInterestReceived, 12.34, midnight.Add(-24*time.Hour)),
		transfer("T1", 100, midnight),
	}
	r := classify(t, book, changes, observedNextMorning(512.3))
	if r.Classification != event.ReconciliationMatched {
		t.Fatalf("got %s: %s", r.Classification, r.Detail)
	}
}

// TestTransfersInRefusesACostWithNoCentCount: a cost whose amount has no cent
// count carries 0 cents and its fault; it is no real 0, so a pending
// difference's window cannot pass over it and take the rest as the whole
// explanation (ADR 0019, "Explained means"), whether it was never counted or
// was counted at 0 before IBKR restated it.
func TestTransfersInRefusesACostWithNoCentCount(t *testing.T) {
	huge := cost("H1", event.CostFee, -1e300, midnight)
	if huge.CashFault == "" || huge.Cash != 0 {
		t.Fatalf("a cost past an int64 of cents carries 0 cents and a fault: %+v", huge)
	}
	changes := []reconcile.Change{transfer("T1", 100, midnight), huge}
	for name, counted := range map[string]map[string]int64{
		"never counted":    nil,
		"counted at 0":     {"ibkr-flex:H1": 0},
		"counted at -2.50": {"ibkr-flex:H1": -250},
		"transfer counted": {"ibkr-flex:T1": 0},
	} {
		sum, ids, err := reconcile.TransfersIn(changes, midnight, morning, counted, "USD")
		if err == nil || err.Error() != huge.CashFault {
			t.Errorf("%s: sum %d, ids %v, err %v; want the fault %q", name, sum, ids, err, huge.CashFault)
		}
	}
}

// TestTransfersInStillPassesOverWhatAddsNothing: a real 0 never counted is
// not named; a journalled fill's own commission adds nothing even when its
// amount has no cent count, as Classify skips it; a counted cost dated out of
// the window comes off.
func TestTransfersInStillPassesOverWhatAddsNothing(t *testing.T) {
	fill := reconcile.FillChange(event.TargetWeightFillPayload{
		AccountID: "ira", ClientOrderID: "tw-1", FillID: "0001f4e8.t.01.01", InstrumentID: "SPY",
		Side: event.OrderSideBuy, Quantity: 1, Price: 1, Commission: 1, FilledAt: midnight,
	})
	own := cost("0001f4e8.t.01.01", event.CostCommission, -1e300, midnight)
	if own.CashFault == "" {
		t.Fatal("the fill's own commission has no cent count")
	}
	changes := []reconcile.Change{
		fill,
		transfer("T1", 100, midnight),
		cost("R1", event.CostFee, 0, midnight),
		own,
		cost("I1", event.CostInterestReceived, 10, morning.Add(time.Hour)),
	}
	sum, ids, err := reconcile.TransfersIn(changes, midnight, morning, map[string]int64{"ibkr-flex:I1": 1000}, "USD")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ibkr-flex:T1", "ibkr-flex:I1"}; sum != 10000-1000 || !slices.Equal(ids, want) {
		t.Errorf("sum %d, ids %v", sum, ids)
	}
	r := classify(t, iraBook(), []reconcile.Change{fill, own}, observed(511.3, held("SPY", 148), held("TLT", 20)))
	if r.Classification == event.ReconciliationUnverifiable {
		t.Errorf("Classify skips a fill's own commission whatever its amount: %s: %s", r.Classification, r.Detail)
	}
}
