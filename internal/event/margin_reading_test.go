package event_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func validMarginReading() event.MarginReadingPayload {
	return event.MarginReadingPayload{
		AccountID: "joint", AsOf: time.Date(2026, time.December, 15, 14, 35, 0, 0, time.UTC), Currency: "USD",
		NetLiquidation: 4000, ExcessLiquidity: 2500,
	}
}

// TestMarginReadingValidate: a margin reading states its account, a
// whole-second time, US dollars and two finite amounts. Net liquidation of
// zero or less and negative Excess Liquidity are readings, since the alarm
// treats them as the worst ones (ADR 0026, point 6, note of 2026-12-15).
func TestMarginReadingValidate(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*event.MarginReadingPayload){
		"as read":                      func(*event.MarginReadingPayload) {},
		"zero net liquidation":         func(p *event.MarginReadingPayload) { p.NetLiquidation = 0 },
		"negative net liquidation":     func(p *event.MarginReadingPayload) { p.NetLiquidation = -10 },
		"a margin deficit":             func(p *event.MarginReadingPayload) { p.ExcessLiquidity = -10 },
		"zero excess liquidity stated": func(p *event.MarginReadingPayload) { p.ExcessLiquidity = 0 },
	} {
		p := validMarginReading()
		change(&p)
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		change func(*event.MarginReadingPayload)
		want   string
	}{
		"no account":             {func(p *event.MarginReadingPayload) { p.AccountID = "" }, "account id is required"},
		"no time":                {func(p *event.MarginReadingPayload) { p.AsOf = time.Time{} }, "as of"},
		"a fraction of a second": {func(p *event.MarginReadingPayload) { p.AsOf = p.AsOf.Add(time.Millisecond) }, "as of"},
		"no currency":            {func(p *event.MarginReadingPayload) { p.Currency = "" }, "currency"},
		"another currency":       {func(p *event.MarginReadingPayload) { p.Currency = "EUR" }, "currency"},
		"net liquidation NaN":    {func(p *event.MarginReadingPayload) { p.NetLiquidation = math.NaN() }, "net liquidation must be finite"},
		"excess liquidity Inf":   {func(p *event.MarginReadingPayload) { p.ExcessLiquidity = math.Inf(1) }, "excess liquidity must be finite"},
	} {
		p := validMarginReading()
		c.change(&p)
		if err := p.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want one naming %q", name, err, c.want)
		}
	}
}

// TestMarginReadingStatesBothAmounts: an amount left out or null is not zero
// (ADR 0019, "An unavailable balance is not zero"): the record is refused,
// never read as a net liquidation of zero, which is urgent.
func TestMarginReadingStatesBothAmounts(t *testing.T) {
	t.Parallel()

	const whole = `{"account_id":"joint","as_of":"2026-12-15T14:35:00Z","currency":"USD","net_liquidation":4000,"excess_liquidity":2500}`
	var p event.MarginReadingPayload
	if err := json.Unmarshal([]byte(whole), &p); err != nil || p != validMarginReading() {
		t.Fatalf("decoded %+v, %v", p, err)
	}
	if raw, err := json.Marshal(p); err != nil || string(raw) != whole {
		t.Fatalf("encoded %s, %v", raw, err)
	}
	for name, raw := range map[string]string{
		"net liquidation left out":  strings.Replace(whole, `"net_liquidation":4000,`, "", 1),
		"net liquidation null":      strings.Replace(whole, "4000", "null", 1),
		"excess liquidity left out": strings.Replace(whole, `,"excess_liquidity":2500`, "", 1),
		"excess liquidity null":     strings.Replace(whole, "2500", "null", 1),
	} {
		if err := json.Unmarshal([]byte(raw), &p); err == nil || !strings.Contains(err.Error(), "must be stated") {
			t.Errorf("%s: error %v, want a refusal", name, err)
		}
	}
	if err := json.Unmarshal([]byte(`{"account_id":1}`), &p); err == nil {
		t.Error("an account ID that is not a string was read")
	}
}
