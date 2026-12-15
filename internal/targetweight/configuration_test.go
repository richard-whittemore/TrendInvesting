package targetweight_test

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

func shippedConfiguration(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/etc/engines/" + name)
	if err != nil {
		t.Fatal(err)
	}
	// The shipped IRA example leaves the owner's birth month to be filled in.
	return strings.Replace(string(raw), `"YYYY-MM"`, `"1985-01"`, 1)
}

func TestLoadConfigurationReadsTheShippedConfigurationsAndRefusesAnyOther(t *testing.T) {
	boost, ira := shippedConfiguration(t, "boost.config"), shippedConfiguration(t, "trad-ira.config")
	for name, raw := range map[string]string{"boost": boost, "ira": ira} {
		if _, err := targetweight.LoadConfiguration("x.config", []byte(raw)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	cfg, err := targetweight.LoadConfiguration("x.config", []byte(strings.Replace(ira, `"cash_buffer_fraction": 0.01,`, "", 1)))
	if err != nil || cfg.Execution.CashBufferFraction == nil {
		t.Errorf("the load-time cash buffer default was not applied: %+v, %v", cfg.Execution, err)
	}
	for name, raw := range map[string]string{
		"empty":            "",
		"not JSON":         "{",
		"trailing data":    boost + "{}",
		"trailing text":    boost + " x",
		"unknown field":    strings.Replace(boost, `"mode"`, `"surprise": 1, "mode"`, 1),
		"unknown strategy": strings.Replace(boost, `"strategy_id": "boost"`, `"strategy_id": "other"`, 1),
		"no limits":        strings.Replace(boost, `"max_exposure": 1.5`, `"max_exposure": 0`, 1),
		"unfilled birth":   strings.Replace(ira, `"1985-01"`, `"YYYY-MM"`, 1),
	} {
		if _, err := targetweight.LoadConfiguration("x.config", []byte(raw)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// TestDecodeConfigurationRefusesWhatItDoesNotKnow: the decoder a recorded
// configuration is read back with fails closed on an unknown field and on
// anything after the one value (ADR 0015), and applies no default (ADR 0026,
// amendment of 2026-10-31).
func TestDecodeConfigurationRefusesWhatItDoesNotKnow(t *testing.T) {
	ira := shippedConfiguration(t, "trad-ira.config")
	cfg, err := targetweight.DecodeConfiguration([]byte(strings.Replace(ira, `"cash_buffer_fraction": 0.01,`, "", 1)))
	if err != nil || cfg.Execution.CashBufferFraction != nil {
		t.Errorf("a recorded configuration was refused or given a default: %+v, %v", cfg.Execution, err)
	}
	for name, trailing := range map[string]string{"a second value": "{}", "text": " x", "a stray brace": "}"} {
		if _, err := targetweight.DecodeConfiguration([]byte(ira + trailing)); !errors.Is(err, event.ErrTrailingData) {
			t.Errorf("%s after the configuration: %v, want %v", name, err, event.ErrTrailingData)
		}
	}
	if _, err := targetweight.DecodeConfiguration([]byte(strings.Replace(ira, `"mode"`, `"surprise": 1, "mode"`, 1))); err == nil {
		t.Error("an unknown field was decoded")
	}
}

// TestNewGateHoldsTheConfigurationsLimits: the gate the handler runs and
// the one a check builds come from one constructor (ADR 0026, point 3), set
// with the configured limits, quantity scale and rounding slack.
func TestNewGateHoldsTheConfigurationsLimits(t *testing.T) {
	cfg, err := targetweight.LoadConfiguration("x.config", []byte(shippedConfiguration(t, "trad-ira.config")))
	if err != nil {
		t.Fatal(err)
	}
	slack := 0.5
	cfg.Execution.RoundingSlackPerOrder = &slack
	gate, err := targetweight.NewGate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	gate.RecordDecision("d")
	out, err := gate.Check(risklimit.Book{QuantityScale: event.FractionalQuantityScale, CashAvailable: 1000, At: time.Unix(1, 0)},
		[]risklimit.Order{{PlanID: "p", Mark: 10, MarkSet: true, Planned: event.OrderPlannedPayload{
			AccountID: cfg.AccountID, Tag: "d", ClientOrderID: "c", InstrumentID: "AAA", Side: event.OrderSideBuy, Phase: event.OrderSideBuy,
			OrderType: event.OrderTypeLimit, Quantity: 61 * event.FractionalQuantityScale, QuantityScale: event.FractionalQuantityScale,
			FractionalIncrement: "1", LimitPrice: 10.5, ReferencePrice: 10, NetLiquidation: 1000, PriceBand: 0.05}}})
	if err != nil {
		t.Fatal(err)
	}
	if r := out[0].Refused; r == nil || r.Reason != event.RefusedOrderSize || r.Figures.RoundingSlack != slack {
		t.Errorf("61%% of the account against a limit of 60%%: %+v", out[0])
	}

	boost, err := targetweight.LoadConfiguration("x.config", []byte(shippedConfiguration(t, "boost.config")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := targetweight.NewGate(boost); err != nil {
		t.Errorf("boost: %v", err)
	}
	boost.StrategyID = "other"
	if _, err := targetweight.NewGate(boost); err == nil {
		t.Error("a gate was built for an unknown strategy")
	}
}

// TestNewGateWordsItsErrorsAsTheHandlerAlwaysHas: a refused limit names this
// package; a refused quantity scale or rounding slack is the gate's own.
func TestNewGateWordsItsErrorsAsTheHandlerAlwaysHas(t *testing.T) {
	cfg, err := targetweight.LoadConfiguration("x.config", []byte(shippedConfiguration(t, "trad-ira.config")))
	if err != nil {
		t.Fatal(err)
	}
	slack := 2.0
	cfg.Execution.RoundingSlackPerOrder = &slack
	if _, err := targetweight.NewGate(cfg); err == nil || err.Error() != "risklimit: IRA rounding slack must be in [0.01, 1.00] dollars" {
		t.Errorf("slack: %v", err)
	}
	cfg.Execution.MaxSnapshotAge = 0
	if _, err := targetweight.NewGate(cfg); err == nil ||
		err.Error() != "targetweight: risklimit: the maximum broker snapshot age must be positive: no permissive default" {
		t.Errorf("snapshot age: %v", err)
	}
	boost, err := targetweight.LoadConfiguration("x.config", []byte(shippedConfiguration(t, "boost.config")))
	if err != nil {
		t.Fatal(err)
	}
	boost.Limits.ExcessLiquidityWarning, boost.Limits.ExcessLiquidityUrgent, boost.Limits.ExcessLiquidityStaleMinutes = 0, 0, 0
	if gate, err := targetweight.NewGate(boost); gate != nil || err == nil ||
		err.Error() != "targetweight: risklimit: a margin account's limits set the excess liquidity thresholds" {
		t.Errorf("boost without its margin cushion: %v", err)
	}
}
