package risklimit_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// TestAnIncidentNamingOrdersKeepsTheirInstrumentsFrozen: "an affected order
// freezes its instrument", and a restart resumes "in that same state and
// scope" (ADR 0019, amended 2026-09-24), whether a fresh run's approval
// carries the incident in force or the run's own strategy.engine.state
// record is read back. Neither here states the instrument the order is on, so
// the gate fails closed: such an order freezes every instrument. A sell that a scope of cash alone lets go
// is refused.
func TestAnIncidentNamingOrdersKeepsTheirInstrumentsFrozen(t *testing.T) {
	cash := []string{event.ReconciliationComponentCash}
	approved := gate(t, limits(), event.TradingModeDryRun)
	if err := approved.RestoreIncidentState("engine-state:joint:1", event.EngineStateDegraded, nil, cash, []string{"tw-1"}); err != nil {
		t.Fatal(err)
	}
	recorded := gate(t, limits(), event.TradingModeDryRun)
	if err := recorded.RestoreState("engine-state:joint:1", event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeOrderIDs: []string{"tw-1"},
	}, event.EngineStateScopedVersion); err != nil {
		t.Fatal(err)
	}
	for name, g := range map[string]*risklimit.Gate{"approved": approved, "recorded": recorded} {
		if g.State() != risklimit.StateDegraded {
			t.Fatalf("%s: the gate is %s", name, g.State())
		}
		observe(t, g, "broker:1", broker(10))
		refusedFor(t, check(t, g, order(event.OrderSideSell, 1, 10))[0], event.RefusedEngineDegraded)
	}

	halted := gate(t, limits(), event.TradingModeDryRun)
	if err := halted.RestoreIncidentState("engine-state:joint:1", event.EngineStateHalted, nil, nil, []string{"tw-1"}); err == nil || halted.State() != risklimit.StateNormal {
		t.Errorf("a Halted incident naming an order scope was restored: %v, %s", err, halted.State())
	}
	orders := gate(t, limits(), event.TradingModeDryRun)
	if err := orders.RestoreIncidentState("engine-state:joint:1", event.EngineStateDegraded, nil, nil, []string{"tw-1"}); err != nil || orders.State() != risklimit.StateDegraded {
		t.Errorf("a Degraded incident naming orders alone: %v, %s", err, orders.State())
	}
	// The cash and order arguments are told apart: cash alone lets the sell
	// go, an order alone refuses it.
	cashOnly := gate(t, limits(), event.TradingModeDryRun)
	if err := cashOnly.RestoreIncidentState("engine-state:joint:1", event.EngineStateDegraded, nil, cash, nil); err != nil {
		t.Fatal(err)
	}
	observe(t, cashOnly, "broker:1", broker(10))
	released(t, check(t, cashOnly, order(event.OrderSideSell, 1, 10))[0])
	observe(t, orders, "broker:1", broker(10))
	refusedFor(t, check(t, orders, order(event.OrderSideSell, 1, 10))[0], event.RefusedEngineDegraded)
}

// TestAnOrderScopeKeepsTheSaleBackTo98: a scope naming an order freezes
// every instrument (TestAnIncidentNamingOrdersKeepsTheirInstrumentsFrozen),
// so the margin account refuses Boost's exit on the instrument Boost holds,
// and the one sale back toward 98% is planned under the incident's own tag,
// once (ADR 0019, amended 2026-10-15 and 2026-10-16), whether the incident
// was restored from the approval or from the run's own record; the incident
// is the one a decision records for that sale's attempt (ADR 0026, point 5).
func TestAnOrderScopeKeepsTheSaleBackTo98(t *testing.T) {
	restore := map[string]func(*risklimit.Gate) error{
		"approved": func(g *risklimit.Gate) error {
			return g.RestoreIncidentState("engine-state:joint:1", event.EngineStateDegraded, nil, nil, []string{"tw-1"})
		},
		"recorded": func(g *risklimit.Gate) error {
			return g.RestoreState("engine-state:joint:1", event.EngineStatePayload{
				State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeOrderIDs: []string{"tw-1"},
			}, event.EngineStateScopedVersion)
		},
	}
	for name, r := range restore {
		for _, trigger := range []string{event.SaleTriggerExit, event.SaleTriggerMarginUrgent} {
			g := gate(t, limits(), event.TradingModeDryRun)
			if err := r(g); err != nil {
				t.Fatal(err)
			}
			observe(t, g, "broker:1", boosted())
			if tag := g.SaleTag(trigger, "SPY"); tag != g.Incident() || tag == "" {
				t.Errorf("%s %s: sale tag %q, want the incident's %q", name, trigger, tag, g.Incident())
			}
			if id, attempted, _, ok := g.RestoredSaleAttempt("SPY"); !ok || id != g.Incident() || attempted {
				t.Errorf("%s %s: restored attempt %q %v %v, want the incident's, not attempted", name, trigger, id, attempted, ok)
			}
			s, ok := requestSale(t, g, trigger)
			if !ok || s.Order == nil || s.Order.Tag != g.Incident() {
				t.Fatalf("%s %s: sale %+v %v, want one under the incident's tag", name, trigger, s, ok)
			}
			if s, ok := requestSale(t, g, trigger); ok && s.Order != nil {
				t.Errorf("%s %s: the incident's sale was planned twice: %+v", name, trigger, s)
			}
		}
		// The account refuses Boost's exit, so an exit sale withheld from a
		// stale snapshot is retried on the next readable, positive one.
		g := gate(t, limits(), event.TradingModeDryRun)
		if err := r(g); err != nil {
			t.Fatal(err)
		}
		observe(t, g, "broker:1", boosted())
		if s, ok, err := g.Sale(event.SaleTriggerExit, "SPY", at.Add(time.Hour), 0.98, 0.05); err != nil || !ok || s.Withheld == nil {
			t.Fatalf("%s: setup: %+v %v %v", name, s, ok, err)
		}
		fresh := boosted()
		fresh.AsOf = at.Add(63 * time.Minute)
		if obs := observe(t, g, "broker:2", fresh); !obs.RetryExit {
			t.Errorf("%s: the exit's withheld sale is not retried while an order scope refuses the exit", name)
		}
	}
}

// sellOf is a sell of 1 of 10 held of id, sized from broker(10)'s
// shape on that instrument.
func sellOf(id string) risklimit.Order {
	o := order(event.OrderSideSell, 1, 10)
	o.Planned.InstrumentID, o.Planned.ClientOrderID, o.PlanID = id, "tw-sell-"+id, "order-planned:"+id
	return o
}

// TestANamedOrderFreezesOnlyItsInstrument: "an affected order freezes its
// instrument", and risk-reducing sells of the instruments the incident does
// not name continue (ADR 0019, amended 2026-09-24; ADR 0026, point 4),
// whether the approval or the run's own record states the order's
// instrument. An order whose instrument is not stated, beside one that is
// or alone, and orders stated unknown, freeze every instrument (fail
// closed, AGENTS.md). Every buy stays refused.
func TestANamedOrderFreezesOnlyItsInstrument(t *testing.T) {
	spy := []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}
	for name, c := range map[string]struct {
		orders      []string
		instruments []event.OrderInstrument
		unknown     bool
		iefFrozen   bool
	}{
		"stated":             {[]string{"tw-1"}, spy, false, false},
		"not stated":         {[]string{"tw-1"}, nil, false, true},
		"one of two stated":  {[]string{"tw-1", "tw-2"}, spy, false, true},
		"stated but unknown": {[]string{"tw-1"}, spy, true, true},
	} {
		for how, restore := range map[string]func(*risklimit.Gate) error{
			"approved": func(g *risklimit.Gate) error {
				return g.RestoreIncident(event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded,
					ScopeOrderIDs: c.orders, ScopeOrderInstruments: c.instruments, OrdersUnknown: c.unknown})
			},
			"recorded": func(g *risklimit.Gate) error {
				return g.RestoreState("engine-state:joint:1", event.EngineStatePayload{State: event.EngineStateDegraded,
					Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x",
					ScopeOrderIDs: c.orders, ScopeOrderInstruments: c.instruments, OrdersUnknown: c.unknown}, 3)
			},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				g := gate(t, limits(), event.TradingModeDryRun)
				if err := restore(g); err != nil {
					t.Fatal(err)
				}
				snap := broker(10)
				snap.Positions = append([]event.BrokerPosition{{InstrumentID: "IEF", Quantity: 10, Mark: 1, MarkSet: true}}, snap.Positions...)
				observe(t, g, "broker:1", snap)
				refusedFor(t, check(t, g, sellOf("SPY"))[0], event.RefusedEngineDegraded)
				refusedFor(t, check(t, g, order(event.OrderSideBuy, 1, 10))[0], event.RefusedEngineDegraded)
				ief := check(t, g, sellOf("IEF"))[0]
				if c.iefFrozen {
					refusedFor(t, ief, event.RefusedEngineDegraded)
				} else {
					released(t, ief)
				}
			})
		}
	}
}

// TestTwoInstrumentsForOneOrderFreezeEverything: records that state
// different instruments for one order leave its instrument unknown, so every
// instrument stays frozen whatever a later record says (fail closed,
// AGENTS.md), and the gate states none for it.
func TestTwoInstrumentsForOneOrderFreezeEverything(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	for i, id := range []string{"SPY", "IEF", "SPY"} {
		if err := g.RestoreState(fmt.Sprintf("engine-state:joint:%d", i), event.EngineStatePayload{State: event.EngineStateDegraded,
			Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x", ScopeOrderIDs: []string{"tw-1"},
			ScopeOrderInstruments: []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: id}}}, 3); err != nil {
			t.Fatal(err)
		}
	}
	observe(t, g, "broker:1", broker(10))
	refusedFor(t, check(t, g, sellOf("TLT"))[0], event.RefusedEngineDegraded)
}

// TestAStateRecordNamesItsOrdersInstruments: the record of a widened
// Degraded scope states the whole scope, each order's instrument and unknown
// orders included, at schema version 3, and a gate restored from it freezes
// the same instruments ("The state survives a restart", ADR 0019, amended
// 2026-09-24). Without an order it stays the version 2 record.
func TestAStateRecordNamesItsOrdersInstruments(t *testing.T) {
	spy := []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}
	for name, c := range map[string]struct {
		in      event.IncidentInForce
		version uint32
	}{
		"stated":   {event.IncidentInForce{ScopeOrderIDs: []string{"tw-1", "tw-2"}, ScopeOrderInstruments: spy}, 3},
		"no order": {event.IncidentInForce{ScopeInstrumentIDs: []string{"SPY"}}, 2},
		"unknown":  {event.IncidentInForce{ScopeInstrumentIDs: []string{"SPY"}, OrdersUnknown: true}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			g := gate(t, limits(), event.TradingModeDryRun)
			c.in.IncidentID, c.in.State = "engine-state:joint:1", event.EngineStateDegraded
			if err := g.RestoreIncident(c.in); err != nil {
				t.Fatal(err)
			}
			r := g.Consequence("r", event.ReconciliationResultPayload{ReconciliationID: "r", Detail: "x",
				Action: event.ReconciliationActionDegrade, ScopeCashComponents: []string{event.ReconciliationComponentCash}})
			if r.State == nil || r.StateSchemaVersion != c.version {
				t.Fatalf("state %+v at version %d, want version %d", r.State, r.StateSchemaVersion, c.version)
			}
			if err := r.State.ValidateSchema(r.StateSchemaVersion); err != nil {
				t.Error(err)
			}
			if !slices.Equal(r.State.ScopeOrderInstruments, c.in.ScopeOrderInstruments) || r.State.OrdersUnknown != c.in.OrdersUnknown {
				t.Errorf("state %+v, want the orders' instruments %v, unknown %v", r.State, c.in.ScopeOrderInstruments, c.in.OrdersUnknown)
			}
		})
	}
}

// TestARestoredOrderWithNoInstrumentIsNeverPlaced: an order a restored
// incident or state names without an instrument is on none the gate may
// know, since records disagreed or none stated it, so it freezes every
// instrument until the owner clears the incident (fail closed, AGENTS.md;
// ADR 0019, amended 2026-09-24, "The state survives a restart"): not the one
// an order of the same ID restored from an earlier run is on, whichever is
// restored first, nor the one another record states later. Its record leaves
// it without one too, so a gate restored from that stays as frozen.
func TestARestoredOrderWithNoInstrumentIsNeverPlaced(t *testing.T) {
	recovered := func(t *testing.T, g *risklimit.Gate) {
		t.Helper()
		if err := g.RestoreReleased(event.OrderReleasedPayload{AccountID: "joint", PlanID: "order-planned:old", Tag: "d0", ClientOrderID: "tw-old", InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: 1, LimitPrice: 1, Mode: event.TradingModeDryRun,
			Figures: event.RiskFigures{NetLiquidation: 10000, ReferencePrice: 1, OrdersInDecision: 1}}, nil, time.Time{}, ""); err != nil {
			t.Fatal(err)
		}
	}
	incident := event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeOrderIDs: []string{"tw-old"}}
	approved := func(t *testing.T, g *risklimit.Gate) {
		t.Helper()
		if err := g.RestoreIncident(incident); err != nil {
			t.Fatal(err)
		}
	}
	recorded := func(named []event.OrderInstrument) func(*testing.T, *risklimit.Gate) {
		return func(t *testing.T, g *risklimit.Gate) {
			t.Helper()
			if err := g.RestoreState("engine-state:joint:1", event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained,
				Detail: "x", ScopeOrderIDs: []string{"tw-old"}, ScopeOrderInstruments: named}, event.EngineStateOrderInstrumentsVersion); err != nil {
				t.Fatal(err)
			}
		}
	}
	spy := []event.OrderInstrument{{OrderID: "tw-old", InstrumentID: "SPY"}}
	for name, restore := range map[string][]func(*testing.T, *risklimit.Gate){
		"recovery, then the incident":  {recovered, approved},
		"the incident, then recovery":  {approved, recovered},
		"recovery, then the state":     {recovered, recorded(nil)},
		"a later record states one":    {approved, recorded(spy)},
		"an earlier record stated one": {recorded(spy), approved},
	} {
		t.Run(name, func(t *testing.T) {
			g := gate(t, limits(), event.TradingModeDryRun)
			for _, r := range restore {
				r(t, g)
			}
			// Twice: the second gate is restored from the first's record.
			for run := 1; run <= 2; run++ {
				snap := broker(10)
				snap.Positions = append([]event.BrokerPosition{{InstrumentID: "IEF", Quantity: 10, Mark: 1, MarkSet: true}}, snap.Positions...)
				observe(t, g, "broker:1", snap)
				refusedFor(t, check(t, g, sellOf("IEF"))[0], event.RefusedEngineDegraded)
				r := g.Consequence("r", event.ReconciliationResultPayload{ReconciliationID: "r", Detail: "x",
					Action: event.ReconciliationActionDegrade, ScopeInstrumentIDs: []string{fmt.Sprintf("TLT%d", run)}})
				if r.State == nil || !slices.Equal(r.State.ScopeOrderIDs, []string{"tw-old"}) || len(r.State.ScopeOrderInstruments) != 0 {
					t.Fatalf("run %d: state %+v, want tw-old on no instrument", run, r.State)
				}
				g = gate(t, limits(), event.TradingModeDryRun)
				recovered(t, g)
				if err := g.RestoreState("engine-state:joint:1", *r.State, r.StateSchemaVersion); err != nil {
					t.Fatal(err)
				}
			}
		})
	}

	// An incident the gate cannot restore leaves it as it was.
	normal := gate(t, limits(), event.TradingModeDryRun)
	if err := normal.RestoreIncident(event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, OrdersUnknown: true}); err == nil || normal.State() != risklimit.StateNormal {
		t.Errorf("a Degraded incident with no scope was restored: %v, %s", err, normal.State())
	}
}

// TestAMarginReadingLeavesTheOrderFreeze: an intraday margin reading moves
// the margin-cushion alarm alone (ADR 0026, point 6, note of 2026-12-15), so
// whatever level it sets, the account stays Degraded on the same orders: each
// freezes its instrument, or every one when its own is not stated or the
// orders are unknown (ADR 0019, amended 2026-09-24), and the next state
// record states the same scope.
func TestAMarginReadingLeavesTheOrderFreeze(t *testing.T) {
	spy := []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}
	for name, c := range map[string]struct {
		in        event.IncidentInForce
		iefFrozen bool
	}{
		"stated":     {event.IncidentInForce{ScopeOrderIDs: []string{"tw-1"}, ScopeOrderInstruments: spy}, false},
		"not stated": {event.IncidentInForce{ScopeOrderIDs: []string{"tw-1"}}, true},
		"unknown":    {event.IncidentInForce{ScopeCashComponents: []string{event.ReconciliationComponentCash}, OrdersUnknown: true}, true},
	} {
		for level, excess := range map[string]float64{event.MarginAlarmClear: 5000, event.MarginAlarmWarning: 3000, event.MarginAlarmUrgent: 1000} {
			t.Run(name+"/"+level, func(t *testing.T) {
				g := gate(t, limits(), event.TradingModeDryRun)
				c.in.IncidentID, c.in.State = "engine-state:joint:1", event.EngineStateDegraded
				if err := g.RestoreIncident(c.in); err != nil {
					t.Fatal(err)
				}
				snap := broker(10)
				snap.Positions = append([]event.BrokerPosition{{InstrumentID: "IEF", Quantity: 10, Mark: 1, MarkSet: true}}, snap.Positions...)
				observe(t, g, "broker:1", snap)
				obs := observeReading(t, g, "margin:1", reading(1, excess))
				if moved := level != event.MarginAlarmClear; moved != (obs.Alarm != nil) || moved && obs.Alarm.Level != level {
					t.Fatalf("setup: alarm %+v, want %s", obs.Alarm, level)
				}
				if g.State() != risklimit.StateDegraded || g.Incident() != c.in.IncidentID {
					t.Fatalf("the reading left the gate %s in %q", g.State(), g.Incident())
				}
				refusedFor(t, check(t, g, sellOf("SPY"))[0], event.RefusedEngineDegraded)
				refusedFor(t, check(t, g, order(event.OrderSideBuy, 1, 10))[0], event.RefusedEngineDegraded)
				ief := check(t, g, sellOf("IEF"))[0]
				if c.iefFrozen {
					refusedFor(t, ief, event.RefusedEngineDegraded)
				} else {
					released(t, ief)
				}
				r := g.Consequence("r", event.ReconciliationResultPayload{ReconciliationID: "r", Detail: "x",
					Action: event.ReconciliationActionDegrade, ScopeInstrumentIDs: []string{"TLT"}})
				if r.State == nil || !slices.Equal(r.State.ScopeOrderIDs, c.in.ScopeOrderIDs) ||
					!slices.Equal(r.State.ScopeOrderInstruments, c.in.ScopeOrderInstruments) || r.State.OrdersUnknown != c.in.OrdersUnknown {
					t.Errorf("state %+v, want the orders of %+v", r.State, c.in)
				}
			})
		}
	}
}
