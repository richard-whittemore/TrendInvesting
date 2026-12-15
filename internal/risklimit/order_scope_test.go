package risklimit_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// TestAnIncidentNamingOrdersKeepsTheirInstrumentsFrozen: "an affected order
// freezes its instrument", and a restart resumes "in that same state and
// scope" (ADR 0019, amended 2026-09-24), whether a fresh run's approval
// carries the incident in force or the run's own strategy.engine.state
// record is read back. Neither names the instrument an order is on, so the
// gate cannot narrow the freeze to it: it fails closed, and a scope naming an
// order freezes every instrument. A sell that a scope of cash alone lets go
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
