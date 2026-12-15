package parity

import (
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestAFractionalBuyCarriesTheConfiguredRoundingSlack: the engine plans each
// D7-F buy with the configuration's rounding slack, and no sell with any
// (ADR 0026, "Per-execution rounding reserve"), so the checked order does too.
func TestAFractionalBuyCarriesTheConfiguredRoundingSlack(t *testing.T) {
	slack := 0.25
	var cfg event.TargetWeightConfigurationPayload
	cfg.Execution.ShareQuantity, cfg.Execution.FractionalIncrement = event.ShareQuantityFractional, "1"
	cfg.Execution.RoundingSlackPerOrder = &slack
	row := []IRAOrder{{Ticker: "AAA", Shares: 1, Limit: 10}}
	c := monthLimits{cfg: cfg, m: &IRAMonth{Placed: map[int]string{1: "AAA"}, Prices: map[string]float64{"AAA": 10}, Sells: row, Buys: row}}
	for phase, want := range map[string]float64{PhaseBuy: slack, PhaseSell: 0} {
		quantity := 1.0
		if phase == PhaseSell {
			quantity = -1
		}
		if o, err := c.order(phase, Order{ID: 1, Quantity: quantity}); err != nil || o.Planned.RoundingSlack != want {
			t.Errorf("%s: slack %v, %v; want %v", phase, o.Planned.RoundingSlack, err, want)
		}
	}
}

// TestAMonthWithNoGateIsAnError: a configuration the gate refuses stops the
// check with the gate's reason, before any order is counted.
func TestAMonthWithNoGateIsAnError(t *testing.T) {
	r := LimitReport{}
	cfg := event.TargetWeightConfigurationPayload{StrategyID: event.TargetWeightStrategyMomentum, AccountID: "DU0000000"}
	err := r.month(cfg, &IRAMonth{Month: "2020-04"}, map[string][]Order{PhaseBuy: {{ID: 1, Quantity: 1}}})
	if err == nil || err.Error() != "parity: limits: targetweight: risklimit: the maximum broker snapshot age must be positive: no permissive default" {
		t.Errorf("error %v", err)
	}
	if r.Released != 0 || len(r.Refused) != 0 || len(r.Unevaluated) != 0 {
		t.Errorf("an order was counted with no gate: %+v", r)
	}
}
