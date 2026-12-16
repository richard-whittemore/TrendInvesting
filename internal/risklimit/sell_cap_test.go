package risklimit_test

import (
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// TestASaleBackTo98AboveTheLatestSnapshotIsRefused: every kind of sale back
// to 98% is checked again as it is released, so one sized from a snapshot
// that a smaller holding has replaced is refused whole, never cut down, and
// its one attempt is spent: asked for again from a snapshot that could size
// it, no sale is planned (ADR 0019, amended 2026-10-15; ADR 0026, point 4).
// One exactly at the latest holding goes.
func TestASaleBackTo98AboveTheLatestSnapshotIsRefused(t *testing.T) {
	urgently := func(s event.BrokerSnapshotPayload) event.BrokerSnapshotPayload {
		s.ExcessLiquidity = 0.1 * s.NetLiquidation
		return s
	}
	for name, c := range map[string]struct {
		setup   func(t *testing.T, g *risklimit.Gate)
		trigger string
		urgent  bool
	}{
		"halted, the exit":            {func(t *testing.T, g *risklimit.Gate) { halt(t, g) }, event.SaleTriggerExit, false},
		"degraded on SPY, the exit":   {func(t *testing.T, g *risklimit.Gate) { degrade(t, g) }, event.SaleTriggerExit, false},
		"kill switch, the exit":       {func(t *testing.T, g *risklimit.Gate) { kill(t, g, "kill:1", true) }, event.SaleTriggerExit, false},
		"normal, the urgent alarm":    {func(*testing.T, *risklimit.Gate) {}, event.SaleTriggerMarginUrgent, true},
		"degraded, the urgent alarm":  {func(t *testing.T, g *risklimit.Gate) { degrade(t, g) }, event.SaleTriggerMarginUrgent, true},
		"kill switch, the urgent one": {func(t *testing.T, g *risklimit.Gate) { kill(t, g, "kill:1", true) }, event.SaleTriggerMarginUrgent, true},
	} {
		for _, short := range []int64{0, 1} {
			g := gate(t, limits(), event.TradingModeLive)
			c.setup(t, g)
			s := boosted()
			if c.urgent {
				s = urgently(s)
			}
			observe(t, g, "broker:1", s)
			sale, ok := requestSale(t, g, c.trigger)
			if !ok || sale.Order == nil {
				t.Fatalf("%s: setup: no sale: %+v", name, sale)
			}
			smaller := later(s, 1)
			smaller.Positions = []event.BrokerPosition{{InstrumentID: "SPY", Quantity: sale.Order.Quantity - short, Mark: 90, MarkSet: true}}
			observe(t, g, "broker:2", smaller)
			got := check(t, g, saleOrder(sale.Order))[0]
			if short == 0 {
				if got.Released == nil || got.Released.Quantity != sale.Order.Quantity {
					t.Errorf("%s: a sale exactly at the latest holding: %+v", name, got.Refused)
				}
				continue
			}
			if got.Refused == nil || got.Refused.Reason != event.RefusedBrokerHolding {
				t.Errorf("%s: a sale of %d against a latest holding of %d: released %+v, refused %+v", name, sale.Order.Quantity, sale.Order.Quantity-1, got.Released, got.Refused)
				continue
			}
			observe(t, g, "broker:3", later(s, 2))
			if again, ok := requestSale(t, g, c.trigger); ok {
				t.Errorf("%s: the refused sale is decided again: %+v", name, again)
			}
		}
	}
}

// TestAnOrdinarySellAboveTheLatestSnapshotIsRefusedInEitherUnit: both
// accounts' ordinary sells are capped at the latest snapshot's holding, whole
// shares and four-place fractions alike, whatever larger holding the book
// states (ADR 0019, amendment of 2026-10-17, reading 10; ADR 0026, D7-F).
func TestAnOrdinarySellAboveTheLatestSnapshotIsRefusedInEitherUnit(t *testing.T) {
	for name, c := range map[string]struct {
		gate  func(*testing.T) *risklimit.Gate
		scale int64
	}{
		"margin, whole":   {func(t *testing.T) *risklimit.Gate { return gate(t, limits(), event.TradingModeLive) }, 0},
		"IRA, whole":      {func(t *testing.T) *risklimit.Gate { return iraGate(t, 0) }, 0},
		"IRA, fractional": {func(t *testing.T) *risklimit.Gate { return fractionalGate(t, 0) }, event.FractionalQuantityScale},
	} {
		sell := func(quantity int64) (*risklimit.Gate, risklimit.Outcome) {
			g := c.gate(t)
			s := broker(1200)
			s.QuantityScale = c.scale
			observe(t, g, "broker:1", s)
			o := order(event.OrderSideSell, quantity, 5000)
			o.Planned.QuantityScale = c.scale
			return g, checkBook(t, g, risklimit.Book{QuantityScale: c.scale, Holdings: map[string]int64{"SPY": 5000}, Prices: map[string]float64{"SPY": 1}}, o)[0]
		}
		if _, got := sell(1200); got.Released == nil {
			t.Errorf("%s: a sell of exactly the holding: %+v", name, got.Refused)
		}
		g, got := sell(1201)
		if got.Refused == nil || got.Refused.Reason != event.RefusedBrokerHolding || g.State() != risklimit.StateDegraded {
			t.Errorf("%s: a sell one past the holding: released %+v, refused %+v, state %s", name, got.Released, got.Refused, g.State())
		}
	}
}

// TestWithNoReadableSnapshotTheBookIsTheCap: a latest snapshot that could not
// be read gives no holding to check against, and an older one is never used
// in its place, so a Normal account's sell is held to the account book and a
// Degraded account's is refused (ADR 0019, amendment of 2026-10-17, reading
// 10). A sale back to 98% is refused too.
func TestWithNoReadableSnapshotTheBookIsTheCap(t *testing.T) {
	unreadable := func(g *risklimit.Gate) {
		// Enough IEF for the Degraded sell below, so only leaving this
		// snapshot unused refuses it.
		older := broker(100)
		older.Positions = append([]event.BrokerPosition{{InstrumentID: "IEF", Quantity: 5000, Mark: 1, MarkSet: true}}, older.Positions...)
		observe(t, g, "broker:1", older)
		s := later(broker(0), 1)
		s.Unreadable = []string{event.BrokerComponentPositions}
		observe(t, g, "broker:2", s)
	}
	for name, see := range map[string]func(*risklimit.Gate){"none yet": func(*risklimit.Gate) {}, "the latest unreadable": unreadable} {
		t.Run(name, func(t *testing.T) {
			fresh := func() *risklimit.Gate { return gate(t, limits(), event.TradingModeLive) }
			g := fresh()
			see(g)
			refusedFor(t, check(t, g, order(event.OrderSideSell, 5001, 5000))[0], event.RefusedSellExceedsHolding)

			g = fresh()
			see(g)
			released(t, check(t, g, order(event.OrderSideSell, 5000, 5000))[0])

			g = fresh()
			degrade(t, g)
			see(g)
			elsewhere := order(event.OrderSideSell, 1, 5000)
			elsewhere.Planned.InstrumentID = "IEF"
			refusedFor(t, check(t, g, elsewhere)[0], event.RefusedBrokerHolding)
		})
	}

	g := gate(t, limits(), event.TradingModeLive)
	halt(t, g)
	observe(t, g, "broker:1", boosted())
	sale, _ := requestSale(t, g, event.SaleTriggerExit)
	s := later(boosted(), 1)
	s.Positions, s.Unreadable = nil, []string{event.BrokerComponentPositions}
	observe(t, g, "broker:2", s)
	refusedFor(t, check(t, g, saleOrder(sale.Order))[0], event.RefusedBrokerHolding)
}
