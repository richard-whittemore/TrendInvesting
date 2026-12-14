package risklimit_test

import (
	"testing"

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
}
