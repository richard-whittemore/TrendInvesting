package risklimit_test

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// The gate's book is the snapshot CheckBook adopted, read back detached so
// a state writer can state it without changing it (ADR 0030 §2, the gate
// basis; ADR 0019, amended 2026-10-21).
func TestGateBookSnapshot(t *testing.T) {
	positions := event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: at, Currency: "USD", NetLiquidation: 10000,
		Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 147}}}
	cash := func(total float64) reconcile.Book {
		return reconcile.CashBook("snapshot:1", event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: positions, TotalCash: total, SettledCash: new(total)})
	}
	t.Run("none", func(t *testing.T) {
		if b, ok := gate(t, limits(), "paper").BookSnapshot(); ok || !reflect.DeepEqual(b, reconcile.Book{}) {
			t.Fatalf("fresh gate states a book: %+v", b)
		}
	})
	for _, tc := range []struct {
		name string
		book reconcile.Book
	}{
		{"v3", reconcile.PositionsBook("snapshot:1", positions)},
		{"v4", cash(8530.004)},
		{"fault", cash(math.MaxFloat64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gate(t, limits(), "paper")
			if _, _, err := g.CheckBook(tc.book); err != nil {
				t.Fatal(err)
			}
			b, ok := g.BookSnapshot()
			if !ok || !reflect.DeepEqual(b, tc.book) {
				t.Fatalf("book = %+v, want %+v", b, tc.book)
			}
			if tc.name == "fault" && (b.Fault == "" || !b.CashSet) {
				t.Fatal("lost the unreadable cash")
			}
			if tc.name == "v4" && (b.Cash != 853000 || b.Fault != "") {
				t.Fatalf("cents %d, fault %q", b.Cash, b.Fault)
			}
		})
	}
	t.Run("detached", func(t *testing.T) {
		g := gate(t, limits(), "paper")
		if _, _, err := g.CheckBook(cash(10)); err != nil {
			t.Fatal(err)
		}
		b, _ := g.BookSnapshot()
		b.Positions["SPY"] = 1
		b.Positions["NEW"] = 2
		if again, _ := g.BookSnapshot(); !reflect.DeepEqual(again.Positions, map[string]int64{"SPY": 147}) {
			t.Fatalf("a caller changed the gate's book: %+v", again.Positions)
		}
	})
	t.Run("no_mutation", func(t *testing.T) {
		g := gate(t, limits(), "paper")
		if _, _, err := g.CheckBook(cash(10)); err != nil {
			t.Fatal(err)
		}
		standing := g.StandingSnapshot()
		first, _ := g.BookSnapshot()
		second, _ := g.BookSnapshot()
		if !reflect.DeepEqual(first, second) || !reflect.DeepEqual(standing, g.StandingSnapshot()) {
			t.Fatal("reading the book changed the gate")
		}
	})
}

// The gate's account observation is the latest snapshot ObserveAccount
// recorded, the one PendingSells nets for, read back detached so a state
// writer can compare it with the stated snapshot without changing it
// (ADR 0030 §2, the gate basis; ADR 0026 D7-F).
func TestGateAccountObservation(t *testing.T) {
	positions := event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: at, Currency: "USD", NetLiquidation: 10000,
		Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 147}}}
	t.Run("none", func(t *testing.T) {
		if asOf, held, ok := gate(t, limits(), "paper").AccountObservation(); ok || !asOf.IsZero() || held != nil {
			t.Fatalf("fresh gate states an observation: %v %v", asOf, held)
		}
	})
	t.Run("observed", func(t *testing.T) {
		g := gate(t, limits(), "paper")
		if err := g.ObserveAccount(positions); err != nil {
			t.Fatal(err)
		}
		asOf, held, ok := g.AccountObservation()
		if !ok || !asOf.Equal(at) || !reflect.DeepEqual(held, map[string]int64{"SPY": 147}) {
			t.Fatalf("observation = %v %v %v", asOf, held, ok)
		}
	})
	t.Run("latest", func(t *testing.T) {
		g := gate(t, limits(), "paper")
		later := positions
		later.AsOf = at.Add(time.Hour)
		later.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: 120}}
		for _, p := range []event.AccountPositionsSnapshotPayload{positions, later} {
			if err := g.ObserveAccount(p); err != nil {
				t.Fatal(err)
			}
		}
		if asOf, held, ok := g.AccountObservation(); !ok || !asOf.Equal(later.AsOf) || held["SPY"] != 120 {
			t.Fatalf("observation = %v %v %v", asOf, held, ok)
		}
	})
	t.Run("detached", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		sale := urgentSale(t, g)
		if _, _, err := g.CheckBook(reconcile.PositionsBook("snapshot:1", positions)); err != nil {
			t.Fatal(err)
		}
		if err := g.ObserveAccount(positions); err != nil {
			t.Fatal(err)
		}
		book, ok := g.BookSnapshot()
		if !ok {
			t.Fatal("missing gate book before reading the observation")
		}
		standing := g.StandingSnapshot()
		pendingIs(t, g, 54, "before reading the observation")
		_, held, _ := g.AccountObservation()
		held["SPY"] = 1
		held["NEW"] = 2
		if _, again, _ := g.AccountObservation(); !reflect.DeepEqual(again, map[string]int64{"SPY": 147}) {
			t.Fatalf("a caller changed the gate's observation: %v", again)
		}
		pendingIs(t, g, 54, "after reading the observation")
		if got, ok := g.UnlistedPendingSell(sale.ClientOrderID, sale.InstrumentID); !ok || got != sale.Quantity {
			t.Fatal("reading the observation lost the sell reservation")
		}
		if after, ok := g.BookSnapshot(); !ok || !reflect.DeepEqual(after, book) || !reflect.DeepEqual(g.StandingSnapshot(), standing) {
			t.Fatal("reading the observation changed the gate book or standing")
		}
	})
}

// A venue order ID alone does not remove a sell from PendingSells.
// The state record cannot describe a sell the venue has named, so
// UnlistedPendingSell certifies the remainder under the sell's own client
// and instrument IDs only while it is open and has neither a listing nor
// a venue order ID (ADR 0030 §2, ADR 0026 point 2.5).
func TestUnlistedPendingSell(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int64
		ok   bool
	}{
		{"unknown_id", 0, false},
		{"wrong_instrument", 0, false},
		{"ended", 0, false},
		{"listed", 0, false},
		{"venue_submitted", 0, false},
		{"open_remainder", 24, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gate(t, limits(), event.TradingModeDryRun)
			sale := urgentSale(t, g)
			id, instrument := sale.ClientOrderID, sale.InstrumentID
			switch tc.name {
			case "unknown_id":
				id = "unknown"
			case "wrong_instrument":
				instrument = "QQQ"
			case "ended":
				sellStatus(t, g, id, event.OrderLifecycleStatusCanceled, sale.Quantity, sale.LimitPrice, 1)
			case "listed":
				observe(t, g, "broker:2", later(boosted(listed(id, event.BrokerOrderWorking, sale.Quantity)), 1))
			case "venue_submitted":
				pendingIs(t, g, 54, "before the submitted report")
				sellStatus(t, g, id, event.OrderLifecycleStatusSubmitted, sale.Quantity, sale.LimitPrice, 1)
				pendingIs(t, g, 54, "after the submitted report names the order")
			case "open_remainder":
				sellFill(t, g, id, "fill", 30, 1)
			}
			if got, ok := g.UnlistedPendingSell(id, instrument); got != tc.want || ok != tc.ok {
				t.Fatalf("UnlistedPendingSell(%q, %q) = (%d, %t), want (%d, %t)", id, instrument, got, ok, tc.want, tc.ok)
			}
		})
	}
}
