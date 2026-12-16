package targetweight_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// TestBoostsExitAboveTheLatestSnapshotIsRefused: the account snapshot sizes
// Boost's exit, and the gate caps it at the latest broker snapshot's holding.
// One share past it, the exit is refused whole and SPY is Degraded (ADR 0019,
// amendment of 2026-10-17, reading 10). The refusal fires the sale back to 98%
// at once (reading 7), which here has nothing to sell: the snapshot's holding
// is already below the shares 98% keeps (reading 4). At the holding exactly,
// the exit goes.
func TestBoostsExitAboveTheLatestSnapshotIsRefused(t *testing.T) {
	const session = 20
	exitOf := func(r run) (sold []event.OrderReleasedPayload) {
		for _, o := range releasedBy(t, r.decisions, session) {
			if o.Side == event.OrderSideSell {
				sold = append(sold, o)
			}
		}
		return sold
	}
	full := exitOf(simulate(t, options{brokers: true}))
	if len(full) != 1 {
		t.Fatalf("setup: session %d released %+v, want Boost's exit", session, full)
	}
	showing := func(shares int64) run {
		return simulate(t, options{brokers: true, brokerMutate: map[int]func(*event.BrokerSnapshotPayload){
			session: func(b *event.BrokerSnapshotPayload) { b.Positions[0].Quantity = shares },
		}})
	}
	if got := exitOf(showing(full[0].Quantity)); len(got) != 1 || got[0].Quantity != full[0].Quantity {
		t.Errorf("IBKR holds exactly the exit's %d shares: released %+v", full[0].Quantity, got)
	}

	r := showing(full[0].Quantity - 1)
	for _, e := range ofType(r.decisions, event.OrderReleasedEventType) {
		var p event.OrderReleasedPayload
		decode(t, e, &p)
		if p.Side == event.OrderSideSell && e.EventTime.Equal(sessionEnd(session)) {
			t.Errorf("released a sell of %d with %d held at IBKR", p.Quantity, full[0].Quantity-1)
		}
	}
	refused := ofType(r.decisions, event.OrderRefusedEventType)
	if len(refused) == 0 {
		t.Fatal("the exit past IBKR's holding was not refused")
	}
	var p event.OrderRefusedPayload
	decode(t, refused[0], &p)
	if p.ClientOrderID != full[0].ClientOrderID || p.Reason != event.RefusedBrokerHolding || p.Figures.BrokerHolding != full[0].Quantity-1 {
		t.Errorf("refusal: %+v", p)
	}
	withheld := ofType(r.decisions, event.SaleWithheldEventType)
	if len(withheld) != 1 {
		t.Fatalf("%d sales withheld, want the one the refusal fired", len(withheld))
	}
	var sale event.SaleWithheldPayload
	decode(t, withheld[0], &sale)
	if !withheld[0].EventTime.Equal(sessionEnd(session)) || sale.Trigger != event.SaleTriggerExit || sale.Reason != event.SaleWithheldNothingToSell {
		t.Errorf("withheld at %s: %+v", withheld[0].EventTime, sale)
	}
	states := ofType(r.decisions, event.EngineStateEventType)
	if len(states) != 1 {
		t.Fatalf("%d engine states, want one Degraded", len(states))
	}
	var state event.EngineStatePayload
	decode(t, states[0], &state)
	if state.State != event.EngineStateDegraded || len(state.ScopeInstrumentIDs) != 1 || state.ScopeInstrumentIDs[0] != "SPY" {
		t.Errorf("state: %+v", state)
	}
}

// TestAMomentumSellAboveTheLatestSnapshotIsRefusedInEitherUnit: the sells of
// the IRA's rebalance are capped at the latest broker snapshot's holding,
// whole shares or fractions (ADR 0019, amendment of 2026-10-17, reading 10;
// ADR 0026, point 2.5 and D7-F). The sells are put through the rebalance's
// own gate check whatever the planner sized.
func TestAMomentumSellAboveTheLatestSnapshotIsRefusedInEitherUnit(t *testing.T) {
	const session = "2025-01-31"
	for name, mutate := range map[string]func(*event.TargetWeightConfigurationPayload){"whole": nil, "fractional": fractional} {
		t.Run(name, func(t *testing.T) {
			opts := momentumOptions{mutate: mutate, silentVenue: true, held: map[string]int64{"AAA": 300, "HHH": 100}, stopAfter: session}
			var sell event.OrderPlannedPayload
			for _, o := range planned(t, simulateMomentum(t, opts).decisions) {
				if o.InstrumentID == "HHH" && o.Side == event.OrderSideSell {
					sell = o
				}
			}
			if sell.Quantity < 2 {
				t.Fatalf("setup: the rebalance planned no sell of HHH: %+v", sell)
			}
			for _, short := range []int64{0, 1} {
				opts := opts
				opts.beforeClose = func(s *stream, day string) []event.Envelope {
					if day != session {
						return nil
					}
					snap := event.BrokerSnapshotPayload{AccountID: iraAccount, AsOf: closeOf(day), ReadAt: closeOf(day), NotAsOfClose: "synthetic", NetLiquidation: sell.NetLiquidation, ReadNetLiquidation: sell.NetLiquidation, ExcessLiquidity: sell.NetLiquidation,
						QuantityScale: sell.QuantityScale, OpenOrders: []event.BrokerOrder{},
						Positions: []event.BrokerPosition{{InstrumentID: "HHH", Quantity: sell.Quantity - short, Mark: 1, MarkSet: true}}}
					return []event.Envelope{s.envelope(t, event.BrokerSnapshotEventType, snap.SchemaVersion(), "broker:"+day, closeOf(day), snap)}
				}
				r := simulateMomentum(t, opts)
				var sold bool
				for _, o := range released(t, r.decisions) {
					sold = sold || o.ClientOrderID == sell.ClientOrderID
				}
				var reason string
				for _, e := range ofType(r.decisions, event.OrderRefusedEventType) {
					var p event.OrderRefusedPayload
					decode(t, e, &p)
					if p.ClientOrderID == sell.ClientOrderID {
						reason = p.Reason
					}
				}
				if want := short == 0; sold != want || !want && reason != event.RefusedBrokerHolding {
					t.Errorf("a sell of %d with %d held at IBKR: released %t, refused %q", sell.Quantity, sell.Quantity-short, sold, reason)
				}
			}
		})
	}
}

// marginView is IBKR's view of shares of SPY at 100 with cash, n minutes into
// the test, its Excess Liquidity cushion of net liquidation.
func marginView(n int, shares int64, cash, cushion float64) event.BrokerSnapshotPayload {
	b := (&account{cash: cash, held: shares}).broker(sessionEnd(0).Add(time.Duration(n)*time.Minute), 100)
	b.ExcessLiquidity = cushion * b.NetLiquidation
	return b
}

// see feeds h broker snapshot b and returns the shares of each sale back to
// 98% it released.
func see(t *testing.T, h *targetweight.Handler, s *stream, id string, b event.BrokerSnapshotPayload) (sold []int64) {
	t.Helper()
	for _, o := range released(t, mustApply(t, h, s.broker(t, id, b))) {
		sold = append(sold, o.Quantity)
	}
	return sold
}

// TestARetriedSaleIsSizedFromTheSnapshotThatReleasesIt: an urgent alarm's
// sale withheld from a stale snapshot is decided again from the next one, at
// that one's holding and never the older, larger one's (ADR 0019, amendment
// of 2026-10-17, reading 1). 60 shares would have sold 20; the 50 now held,
// with net liquidation still 4,000, keep 40 and sell 10.
func TestARetriedSaleIsSizedFromTheSnapshotThatReleasesIt(t *testing.T) {
	h, s := configured(t)
	if sold := see(t, h, s, "broker:0", marginView(0, 60, -2000, 0.6)); len(sold) != 0 {
		t.Fatalf("setup: sold %v with the alarm clear", sold)
	}
	out := mustApply(t, h, s.marginReading(t, "reading", marginReading(sessionEnd(0).Add(40*time.Minute), 0.1)))
	if n := len(ofType(out, event.SaleWithheldEventType)); n != 1 || len(released(t, out)) != 0 {
		t.Fatalf("setup: %d withholds, want the sale withheld from the stale snapshot", n)
	}
	if sold := see(t, h, s, "broker:1", marginView(45, 50, -1000, 0.1)); len(sold) != 1 || sold[0] != 10 {
		t.Errorf("sold %v, want the 10 shares the new snapshot supports", sold)
	}
}

// TestTheCapReadsOneSnapshotNotAnEarlierSale records the limit of the
// holding cap. 120 shares at 100 with 8,000 borrowed (300% of net
// liquidation) keep 40, so the urgent sale is 80, and each urgent alarm has a
// sale of its own (ADR 0019, amendment of 2026-10-17, readings 1 and 5; ADR
// 0026, point 6). A handler with no record of an earlier sale sells 80 from a snapshot that still shows 120 and lists no sale: within the
// 120 the snapshot holds, so the cap passes it, though with the earlier sale
// that comes to 160. It sells nothing once the snapshot shows the earlier
// sale, sold or listed. That handler is new, given an approval written here
// that states no sale; it is not a run started from an ended run's log, so
// these cases do not show what such a start carries over. The run that made
// the first sale counts it until it ends or its fill is reported; a later
// snapshot is then taken at its word, so one still showing 120 sells 80 again
// there too.
func TestTheCapReadsOneSnapshotNotAnEarlierSale(t *testing.T) {
	const held, cash = 120, -8000
	first := func(t *testing.T) (*targetweight.Handler, *stream) {
		h, s := configured(t)
		if sold := see(t, h, s, "broker:0", marginView(0, held, cash, 0.1)); len(sold) != 1 || sold[0] != 80 {
			t.Fatalf("setup: sold %v, want 80", sold)
		}
		return h, s
	}
	unaware := func(t *testing.T) (*targetweight.Handler, *stream) {
		h, s := configured(t)
		mustApply(t, h, s.envelope(t, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", sessionEnd(0), approval(false)))
		return h, s
	}

	t.Run("a new handler, the earlier sale not visible", func(t *testing.T) {
		h, s := unaware(t)
		if sold := see(t, h, s, "broker:1", marginView(5, held, cash, 0.1)); len(sold) != 1 || sold[0] != 80 {
			t.Errorf("sold %v, want 80, which the cap of %d allows", sold, held)
		}
	})
	t.Run("a new handler, the earlier sale shown sold", func(t *testing.T) {
		h, s := unaware(t)
		if sold := see(t, h, s, "broker:1", marginView(5, 40, 0, 0.1)); len(sold) != 0 {
			t.Errorf("sold %v, want none", sold)
		}
	})
	t.Run("a new handler, the earlier sale listed", func(t *testing.T) {
		h, s := unaware(t)
		b := marginView(5, held, cash, 0.1)
		b.OpenOrders = []event.BrokerOrder{{BrokerOrderID: "ib-1", InstrumentID: "SPY", Side: event.OrderSideSell, RemainingQuantity: 80, Status: event.BrokerOrderWorking}}
		if sold := see(t, h, s, "broker:1", b); len(sold) != 0 {
			t.Errorf("sold %v, want none", sold)
		}
	})
	t.Run("the run that sold, urgent again", func(t *testing.T) {
		h, s := first(t)
		for n, cushion := range []float64{0.6, 0.1} {
			if sold := see(t, h, s, []string{"broker:1", "broker:2"}[n], marginView(5+n, held, cash, cushion)); len(sold) != 0 {
				t.Errorf("sold %v, want none: the first sale is still counted", sold)
			}
		}
	})
	t.Run("the run that sold, its fill reported, the holding not yet moved", func(t *testing.T) {
		h, s := configured(t)
		sale := released(t, mustApply(t, h, s.broker(t, "broker:0", marginView(0, held, cash, 0.1))))[0]
		at := sessionEnd(0).Add(2 * time.Minute)
		fill := (&account{}).fill(sale, "exec-1", sale.Quantity, 100, at)
		mustApply(t, h, s.envelope(t, event.FillEventType, event.FillTargetWeightVersion, "fill:exec-1", at, fill))
		if sold := see(t, h, s, "broker:1", marginView(5, held, cash, 0.6)); len(sold) != 0 {
			t.Fatalf("setup: sold %v with the alarm clear", sold)
		}
		if sold := see(t, h, s, "broker:2", marginView(6, held, cash, 0.1)); len(sold) != 1 || sold[0] != 80 {
			t.Errorf("sold %v, want a second 80, which the cap of %d allows", sold, held)
		}
	})
}
