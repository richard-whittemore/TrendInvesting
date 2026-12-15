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
