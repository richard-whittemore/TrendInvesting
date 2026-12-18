package report

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func TestStandingSeedsRecoveredExecutionsOnce(t *testing.T) {
	r := newBoostRejections("joint", event.TargetWeightStrategyBoost)
	order := func(id string) event.BoostWatchedOrder {
		return event.BoostWatchedOrder{ClientOrderID: id, Side: event.OrderSideSell, Released: 5, LimitPrice: 100, Filled: 2,
			Fills: []event.BoostWatchedFill{{FillID: "fill:" + id, Quantity: 2, Price: 100, FilledAt: time.Unix(1, 0)}}}
	}
	w := order("sale")
	b := event.BoostFigures{InstrumentID: "SPY", Watched: order("watch"), WorkingOrders: []event.BoostWatchedOrder{order("working")},
		RestoredSale: &event.BoostRestoredSale{IncidentID: "incident", Attempted: true, Order: &event.BoostRestoredSaleOrder{ClientOrderID: "sale", Side: w.Side, Released: w.Released, LimitPrice: w.LimitPrice, Filled: w.Filled, Fills: w.Fills, Named: true, Attempt: 1, Trigger: event.SaleTriggerExit}}}
	r.decided("decision", b, 10)
	r.decided("next", b, 10)
	for _, id := range []string{"watch", "working", "sale"} {
		r.release(r.released[id])
		if got := r.fills.orders[id]; got == nil || got.Reported != 2 || !r.fills.holds(order(id).Fill("joint", "SPY", order(id).Fills[0])) || !r.named[id] {
			t.Errorf("%s: restored order %+v, named %t", id, got, r.named[id])
		}
	}
}

func TestStandingRestoresLegacySale(t *testing.T) {
	r := newBoostRejections("joint", event.TargetWeightStrategyBoost)
	r.mode = event.TradingModeDryRun
	r.decided("decision", event.BoostFigures{InstrumentID: "SPY", RestoredSale: &event.BoostRestoredSale{IncidentID: "incident", Attempted: true, Order: &event.BoostRestoredSaleOrder{ClientOrderID: "sale", Released: 5, LimitPrice: 100, Trigger: event.SaleTriggerExit}}}, 7)
	if o := r.released["sale"]; o.Side != event.OrderSideSell || o.Tag != "incident" || r.neverSent("sale") == nil {
		t.Errorf("incomplete restored sale: %+v", o)
	}
}
