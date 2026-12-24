package momentum_test

import (
	"math"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/targetweight/momentum"
)

// TestLengthsAtTheOperationalCeilingAreAccepted: 100000 sessions, about 400
// years of daily bars, is the longest window Validate accepts; it is an
// operational limit on what can be allocated, not a strategy parameter.
func TestLengthsAtTheOperationalCeilingAreAccepted(t *testing.T) {
	cfg := momentum.FCombo()
	cfg.ScoreLookback, cfg.TrendCloses = 100_000, 100_000
	if err := cfg.Validate(); err != nil {
		t.Fatalf("lengths at the ceiling refused: %v", err)
	}
}

// TestLengthsAboveTheOperationalCeilingAreRefused: a length past the
// ceiling, up to math.MaxInt whose ScoreLookback+1 overflows, is refused by
// Validate and by every scorer as an error, never a panic or an attempted
// allocation.
func TestLengthsAboveTheOperationalCeilingAreRefused(t *testing.T) {
	cases := map[string]func(*momentum.Config){
		"lookback past ceiling": func(c *momentum.Config) { c.ScoreLookback = 100_001 },
		"lookback max int":      func(c *momentum.Config) { c.ScoreLookback = math.MaxInt },
		"trend past ceiling":    func(c *momentum.Config) { c.TrendCloses = 100_001 },
		"trend max int":         func(c *momentum.Config) { c.TrendCloses = math.MaxInt },
	}
	cal := calendar(300)
	closes := series(cal, alternating(300))
	scorers := map[string]func(momentum.Config, []string, map[string]float64) (momentum.History, error){
		"Score":         momentum.Score,
		"ScoreHeld":     momentum.ScoreHeld,
		"BacktestScore": momentum.BacktestScore,
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := momentum.FCombo()
			mutate(&cfg)
			if cfg.Validate() == nil {
				t.Error("Validate: want an error")
			}
			for sname, score := range scorers {
				if _, err := score(cfg, cal, closes); err == nil {
					t.Errorf("%s: want an error", sname)
				}
			}
			if _, _, err := momentum.EvaluateTrend(cfg, cal, closes); err == nil {
				t.Error("EvaluateTrend: want an error")
			}
			if _, err := momentum.BacktestTrend(cfg, cal, closes); err == nil {
				t.Error("BacktestTrend: want an error")
			}
		})
	}
}
