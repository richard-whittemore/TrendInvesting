package risklimit_test

import (
	"math"
	"reflect"
	"testing"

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
