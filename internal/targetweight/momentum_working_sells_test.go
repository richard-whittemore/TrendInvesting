package targetweight_test

import (
	"bytes"
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// fractional is D7-F at its finest increment (ADR 0026, point 2, "D7-F").
func fractional(c *event.TargetWeightConfigurationPayload) {
	c.Execution.ShareQuantity = event.ShareQuantityFractional
}

// besideWorkingSells runs to February's decision with the
// rebalance-in-progress rule disabled while January's two sells still work:
// part of AAA, trimmed to its target, and the whole of HHH, never targeted.
// February exits both. lateFill fills part of AAA's working sell after
// February's snapshot was taken. It returns the run and January's AAA sell.
func besideWorkingSells(t *testing.T, mutate func(*event.TargetWeightConfigurationPayload), lateFill bool) (momentumResult, event.OrderReleasedPayload) {
	t.Helper()
	opts := momentumOptions{mutate: mutate, silentVenue: true, held: map[string]int64{"AAA": 300, "HHH": 100}}
	sellOf := func(r momentumResult) event.OrderReleasedPayload {
		for _, o := range released(t, r.decisions) {
			if o.InstrumentID == "AAA" && o.Side == event.OrderSideSell {
				return o
			}
		}
		t.Fatal("setup: January sold no AAA")
		return event.OrderReleasedPayload{}
	}
	january := opts
	january.stopAfter = "2025-01-31"
	working := sellOf(simulateMomentum(t, january))

	opts.stopAfter = "2025-02-28"
	opts.beforeClose = func(s *stream, session string) []event.Envelope {
		if session != "2025-02-28" || !lateFill {
			return nil
		}
		at, version := closeOf(session).Add(time.Minute), event.FillTargetWeightVersion
		if working.QuantityScale != 0 {
			version = event.FillTargetWeightFractionalVersion
		}
		return []event.Envelope{s.envelope(t, event.FillEventType, version, "late-fill", at, event.TargetWeightFillPayload{
			AccountID: iraAccount, ClientOrderID: working.ClientOrderID, FillID: "late-fill", InstrumentID: "AAA", Side: event.OrderSideSell,
			Quantity: working.Quantity / 2, QuantityScale: working.QuantityScale, Price: working.LimitPrice, FilledAt: at,
		})}
	}
	opts.beforeDecision = func(h *targetweight.Handler, session string) {
		if session == "2025-02-28" {
			targetweight.ForgetWorkingOrders(h)
		}
	}
	return simulateMomentum(t, opts), working
}

// replaysFromItsJournal writes r's journal, reads it back and requires a
// fresh handler to decide the same from its inputs alone: the shares counted
// as being sold are never journalled as such, so a restart rebuilds them
// (ADR 0016, ADR 0017).
func replaysFromItsJournal(t *testing.T, r momentumResult) {
	t.Helper()
	header, records, err := journal.Read(bytes.NewReader(writeJournal(t, r.run)))
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.CheckIdentity(header, records); err != nil {
		t.Fatal(err)
	}
	inputs, decisions, err := journal.Split(records)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := targetweight.New(strategyVersion, momentumConfiguration(), targetweight.Options{DecideFrom: closeOf("2025-01-02")})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := replay.New(handler)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := engine.Run(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if d := replay.Equivalent(decisions, replayed); d != nil {
		t.Fatalf("replay diverged: %+v", d)
	}
}

// TestAnIRAPlanBesideAWorkingSellSellsOnlyTheRest: no IRA sell exceeds the
// holding net of every working or pending sell (ADR 0026, point 2.5), even
// were a rebalance planned while an earlier one's sells still work. A part of
// the working sell filled since the snapshot is in the snapshot's holding
// still, so it is netted with the rest of the sell, once.
func TestAnIRAPlanBesideAWorkingSellSellsOnlyTheRest(t *testing.T) {
	for name, c := range map[string]struct {
		mutate   func(*event.TargetWeightConfigurationPayload)
		unit     int64
		lateFill bool
	}{
		"whole shares":                        {nil, 1, false},
		"whole shares, part filled since":     {nil, 1, true},
		"fractional ticks":                    {fractional, event.FractionalQuantityScale, false},
		"fractional ticks, part filled since": {fractional, event.FractionalQuantityScale, true},
	} {
		t.Run(name, func(t *testing.T) {
			r, working := besideWorkingSells(t, c.mutate, c.lateFill)
			held := 300 * c.unit
			if working.Quantity <= 0 || working.Quantity >= held {
				t.Fatalf("setup: working sell of %d of %d", working.Quantity, held)
			}
			var sells []event.OrderPlannedPayload
			for _, o := range planned(t, r.decisions) {
				if o.Side == event.OrderSideSell && o.Tag != working.Tag {
					sells = append(sells, o)
				}
			}
			if len(sells) != 1 || sells[0].InstrumentID != "AAA" || sells[0].Quantity != held-working.Quantity {
				t.Errorf("February's sells %+v, want one of AAA for %d: %d held less %d working", sells, held-working.Quantity, held, working.Quantity)
			}
			var skipped []event.OrderSkippedPayload
			for _, e := range ofType(r.decisions, event.OrderSkippedEventType) {
				var p event.OrderSkippedPayload
				decode(t, e, &p)
				if p.Side == event.OrderSideSell {
					skipped = append(skipped, p)
				}
			}
			if len(skipped) != 1 || skipped[0].InstrumentID != "HHH" || skipped[0].Reason != event.OrderSkippedHeldByWorkingSells || skipped[0].HeldQuantity != 100*c.unit {
				t.Errorf("skipped sells %+v, want HHH's whole 100 held by working sells", skipped)
			}
			// The gate nets the same figure, so it releases what is planned.
			if n := len(ofType(r.decisions, event.OrderRefusedEventType)); n != 0 {
				t.Errorf("%d refusals, want none", n)
			}
		})
	}
}

// TestTheIRAGateBookNetsWorkingSells: the gate refuses a sell the planner
// should never have sized, of the whole holding beside a working sell, from
// its own book when no broker snapshot is recorded (ADR 0026, points 2.5 and
// 3).
func TestTheIRAGateBookNetsWorkingSells(t *testing.T) {
	r, working := besideWorkingSells(t, nil, false)
	var over event.OrderPlannedPayload
	for _, o := range planned(t, r.decisions) {
		if o.InstrumentID == "AAA" && o.Tag != working.Tag {
			over = o
		}
	}
	if over.ClientOrderID == "" {
		t.Fatal("setup: February planned no AAA sell")
	}
	in := r.inputs[len(r.inputs)-1]
	over.ClientOrderID, over.Quantity = over.ClientOrderID+"-over", over.HeldQuantity-working.Quantity+1
	out, err := targetweight.CheckSells(r.handler, in, over)
	if err != nil {
		t.Fatal(err)
	}
	refused := ofType(out, event.OrderRefusedEventType)
	if len(refused) != 1 {
		t.Fatalf("a sell one share beyond the holding net of working sells: %d refusals, %d releases", len(refused), len(ofType(out, event.OrderReleasedEventType)))
	}
	var p event.OrderRefusedPayload
	decode(t, refused[0], &p)
	if p.Reason != event.RefusedSellExceedsHolding {
		t.Errorf("refused %s (%s), want %s", p.Reason, p.Detail, event.RefusedSellExceedsHolding)
	}
}

// TestAnIRAPlanNetsASellTheRunDidNotRelease: a sell the owner placed by
// hand, which the broker snapshot lists, is a working sell too (ADR 0026,
// point 2.5), so the exit is sized from what it leaves and the gate releases
// it. The rebalance-in-progress rule reads only the run's own orders.
func TestAnIRAPlanNetsASellTheRunDidNotRelease(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{held: map[string]int64{"HHH": 100}, stopAfter: "2025-01-31",
		beforeClose: func(s *stream, session string) []event.Envelope {
			if session != "2025-01-31" {
				return nil
			}
			at := closeOf(session)
			return []event.Envelope{s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker", at, event.BrokerSnapshotPayload{
				AccountID: iraAccount, AsOf: at, Unreadable: []string{}, NetLiquidation: 12500, ExcessLiquidity: 12500,
				Positions:  []event.BrokerPosition{{InstrumentID: "HHH", Quantity: 100, Mark: 25, MarkSet: true}},
				OpenOrders: []event.BrokerOrder{{BrokerOrderID: "hand-1", InstrumentID: "HHH", Side: event.OrderSideSell, RemainingQuantity: 30, Status: event.BrokerOrderWorking}},
			})}
		}})
	var sold []event.OrderReleasedPayload
	for _, o := range released(t, r.decisions) {
		if o.InstrumentID == "HHH" {
			sold = append(sold, o)
		}
	}
	if len(sold) != 1 || sold[0].Quantity != 70 || sold[0].Figures.WorkingSells != 30 {
		t.Errorf("HHH released %+v, want 70 of 100 beside the owner's working 30", sold)
	}
	replaysFromItsJournal(t, r)
}

// TestAHandSellIBKRNoLongerListsIsNotNetted: a sell the owner placed by hand
// stops being counted once a broker snapshot no longer lists it, so the exit
// is of the whole holding (ADR 0026, point 2.5).
func TestAHandSellIBKRNoLongerListsIsNotNetted(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{held: map[string]int64{"HHH": 100}, stopAfter: "2025-01-31",
		beforeClose: func(s *stream, session string) []event.Envelope {
			open := []event.BrokerOrder{}
			switch session {
			case "2025-01-30":
				open = append(open, event.BrokerOrder{BrokerOrderID: "hand-1", InstrumentID: "HHH", Side: event.OrderSideSell, RemainingQuantity: 30, Status: event.BrokerOrderWorking})
			case "2025-01-31":
			default:
				return nil
			}
			at := closeOf(session)
			return []event.Envelope{s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:"+session, at, event.BrokerSnapshotPayload{
				AccountID: iraAccount, AsOf: at, Unreadable: []string{}, NetLiquidation: 12500, ExcessLiquidity: 12500,
				Positions: []event.BrokerPosition{{InstrumentID: "HHH", Quantity: 100, Mark: 25, MarkSet: true}}, OpenOrders: open,
			})}
		}})
	for _, o := range released(t, r.decisions) {
		if o.InstrumentID == "HHH" && o.Quantity == 100 {
			return
		}
	}
	t.Errorf("released %+v, want HHH's whole 100: IBKR lists no open sell", released(t, r.decisions))
}

// TestAClearedSellNoReportEndedIsStillNetted: the owner's clearance ends the
// rebalance-in-progress hold but not the gate's count of a cleared sell,
// which an IBKR end report alone ends (ADR 0026, point 2.5, clarified
// 2026-12-15). With IBKR's snapshot showing the holding unchanged and no
// order open, February's exit is held back, the account stays Normal, the
// month's buys are released within the cash, and the reporter pages.
func TestAClearedSellNoReportEndedIsStillNetted(t *testing.T) {
	opts := momentumOptions{silentVenue: true, held: map[string]int64{"HHH": 100}, stopAfter: "2025-01-31"}
	var orders []string
	for _, o := range released(t, simulateMomentum(t, opts).decisions) {
		orders = append(orders, o.ClientOrderID)
	}
	opts.stopAfter = "2025-02-28"
	opts.beforeClose = func(s *stream, session string) []event.Envelope {
		if session != "2025-02-28" {
			return nil
		}
		at := closeOf(session)
		return []event.Envelope{
			clearedAt(t, s, "cleared", session, iraAccount, januaryDecision, orders),
			s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker", at, event.BrokerSnapshotPayload{
				AccountID: iraAccount, AsOf: at, Unreadable: []string{}, NetLiquidation: 12500, ExcessLiquidity: 12500,
				Positions: []event.BrokerPosition{{InstrumentID: "HHH", Quantity: 100, Mark: 25, MarkSet: true}}, OpenOrders: []event.BrokerOrder{},
			}),
		}
	}
	r := simulateMomentum(t, opts)
	var sells, held int
	for _, o := range planned(t, r.decisions) {
		if o.Side == event.OrderSideSell {
			sells++
		}
	}
	for _, e := range ofType(r.decisions, event.OrderSkippedEventType) {
		var p event.OrderSkippedPayload
		decode(t, e, &p)
		if p.InstrumentID == "HHH" && p.Reason == event.OrderSkippedHeldByWorkingSells {
			held++
		}
	}
	if sells != 1 || held != 1 {
		t.Errorf("%d sells planned and %d held by working sells, want January's one sell and February's one skip", sells, held)
	}
	if states, refused := len(ofType(r.decisions, event.EngineStateEventType)), len(ofType(r.decisions, event.OrderRefusedEventType)); states != 0 || refused != 0 {
		t.Errorf("%d engine-state records and %d refusals, want none: the account stays Normal", states, refused)
	}
	var buys int
	var cost float64
	for _, o := range released(t, r.decisions) {
		if o.Side == event.OrderSideBuy {
			buys++
			cost += float64(float64(o.Quantity) * o.LimitPrice)
		}
	}
	if buys == 0 || cost > 10000 {
		t.Errorf("%d buys released costing %.2f, want some within the 10000 of cash", buys, cost)
	}
	alerts, err := report.Alerts(append([]event.Envelope{r.inputs[0]}, r.decisions...), "trad-ira")
	if err != nil {
		t.Fatal(err)
	}
	var pages []report.Alert
	for _, a := range alerts {
		if a.Kind == report.KindSellHeldBack {
			pages = append(pages, a)
		}
	}
	if len(pages) != 1 || !strings.Contains(pages[0].Title, "sell of HHH held back, 100 of its 100 shares") {
		t.Errorf("pages %+v, want one naming HHH and the 100 shares counted", pages)
	}
	replaysFromItsJournal(t, r)
}

// TestADegradedIRANetsWorkingSellsOutsideItsOrdersInstrument: the two rules
// hold together. An IRA Degraded on an order freezes that order's instrument
// alone (ADR 0019, amended 2026-09-24, "An affected order freezes its
// instrument"), and a sell of any other is still sized and released net of
// the sell the owner placed by hand there (ADR 0026, point 2.5). With the
// order on no stated instrument nothing is released, however much the plan
// was cut.
func TestADegradedIRANetsWorkingSellsOutsideItsOrdersInstrument(t *testing.T) {
	for name, c := range map[string]struct {
		on   []event.OrderInstrument
		sold map[string]int64 // released sells
	}{
		"the order on AAA":                  {[]event.OrderInstrument{{OrderID: "tw-earlier", InstrumentID: "AAA"}}, map[string]int64{"HHH": 70}},
		"the order on no stated instrument": {nil, map[string]int64{}},
	} {
		t.Run(name, func(t *testing.T) {
			approval := iraApproval(nil)
			approval.IncidentInForce = &event.IncidentInForce{IncidentID: "engine-state:" + iraAccount + ":1", State: event.EngineStateDegraded,
				ScopeInstrumentIDs: []string{}, ScopeOrderIDs: []string{"tw-earlier"}, ScopeOrderInstruments: c.on, ScopeCashComponents: []string{}, SaleAttempted: new(false)}
			r := simulateMomentum(t, momentumOptions{approval: approval, held: map[string]int64{"AAA": 300, "HHH": 100}, stopAfter: "2025-01-31",
				beforeClose: func(s *stream, session string) []event.Envelope {
					if session != "2025-01-31" {
						return nil
					}
					at := closeOf(session)
					return []event.Envelope{s.envelope(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker", at, event.BrokerSnapshotPayload{
						AccountID: iraAccount, AsOf: at, Unreadable: []string{}, NetLiquidation: 12500, ExcessLiquidity: 12500,
						Positions: []event.BrokerPosition{
							{InstrumentID: "AAA", Quantity: 300, Mark: 25, MarkSet: true}, {InstrumentID: "HHH", Quantity: 100, Mark: 25, MarkSet: true},
						},
						OpenOrders: []event.BrokerOrder{{BrokerOrderID: "hand-1", InstrumentID: "HHH", Side: event.OrderSideSell, RemainingQuantity: 30, Status: event.BrokerOrderWorking}},
					})}
				}})
			planSells := map[string]int64{}
			for _, o := range planned(t, r.decisions) {
				if o.Side == event.OrderSideSell {
					planSells[o.InstrumentID] = o.Quantity
				}
			}
			if planSells["AAA"] == 0 || planSells["HHH"] != 70 {
				t.Fatalf("planned sells %v, want some of AAA and 70 of HHH beside the owner's working 30", planSells)
			}
			sold := map[string]int64{}
			for _, o := range released(t, r.decisions) {
				if o.Side == event.OrderSideBuy {
					t.Errorf("a Degraded IRA released a buy: %+v", o)
					continue
				}
				sold[o.InstrumentID] = o.Quantity
			}
			if !maps.Equal(sold, c.sold) {
				t.Errorf("released sells %v, want %v", sold, c.sold)
			}
			refused := map[string]string{}
			for _, e := range ofType(r.decisions, event.OrderRefusedEventType) {
				var p event.OrderRefusedPayload
				decode(t, e, &p)
				if p.Side == event.OrderSideSell {
					refused[p.InstrumentID] = p.Reason
				}
			}
			if refused["AAA"] != event.RefusedEngineDegraded || len(refused)+len(sold) != 2 {
				t.Errorf("refused sells %v, want AAA's %s and every sell either released or refused", refused, event.RefusedEngineDegraded)
			}
		})
	}
}
