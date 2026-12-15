package parity_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/parity"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// shippedLimits loads a configuration of deploy/etc/engines as the engine
// does, with the IRA example's birth month, which no limit reads, filled in.
func shippedLimits(t *testing.T, name string) event.TargetWeightConfigurationPayload {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/etc/engines/" + name)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := targetweight.LoadConfiguration(name, []byte(strings.Replace(string(raw), `"YYYY-MM"`, `"1985-01"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// limitsRun is iraRun with each order's price at submission: its month's
// reference price, so no order is off its mark. Its months are sized as the
// shipped trad-ira.config trades: D7-F at increment "1".
func limitsRun() ([]parity.IRAMonth, []parity.Order) {
	ms, orders := iraRun()
	for i := range ms {
		ms[i].Placed = map[int]string{}
		ms[i].ShareQuantity, ms[i].FractionalIncrement = event.ShareQuantityFractional, "1"
		ms[i].CashBufferFraction, ms[i].RoundingSlack = 0.01, event.DefaultRoundingSlack
	}
	for i, o := range orders {
		for _, m := range ms {
			if strings.HasPrefix(o.Tag, "IRAORD1 "+m.Month) {
				m.Placed[o.ID] = o.Ticker
				orders[i].SubmittedPrice = m.Prices[o.Ticker]
			}
		}
	}
	return ms, orders
}

// wholeShare sizes cfg and ms alike in whole shares, with no cash buffer or
// rounding slack, as the whole-share exports were.
func wholeShare(cfg *event.TargetWeightConfigurationPayload, ms []parity.IRAMonth) {
	none := 0.0
	e := &cfg.Execution
	e.ShareQuantity, e.FractionalIncrement, e.CashBufferFraction, e.RoundingSlackPerOrder = event.ShareQuantityMinimumLot, "", &none, nil
	for i := range ms {
		ms[i].ShareQuantity, ms[i].FractionalIncrement, ms[i].CashBufferFraction, ms[i].RoundingSlack = "", "", 0, 0
	}
}

func TestEveryBacktestedIRAOrderWithinTheLimitsPasses(t *testing.T) {
	for _, whole := range []bool{false, true} {
		cfg := shippedLimits(t, "trad-ira.config")
		ms, orders := limitsRun()
		if whole {
			wholeShare(&cfg, ms)
		}
		r, err := parity.CheckIRALimits(cfg, "I", ms, orders)
		if err != nil {
			t.Fatal(err)
		}
		if !r.Pass() || r.Read != 7 || r.Carriers != 1 || r.Released != 6 {
			t.Errorf("whole %v: pass %v: %+v", whole, r.Pass(), r)
		}
	}
}

// TestAMonthSizedOtherwiseThanTheConfigurationIsNotEvaluated: a month whose
// price band, fee allowance or share sizing is not the configuration's was
// not planned as the account trades, so its orders are not judged under it;
// the other month still is.
func TestAMonthSizedOtherwiseThanTheConfigurationIsNotEvaluated(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*parity.IRAMonth)
		why    string
	}{
		"price band": {func(m *parity.IRAMonth) { m.PriceBand = 0.04 }, "price band 0.04, the configuration 0.05"},
		"fees":       {func(m *parity.IRAMonth) { m.MaxFees = 1 }, "fee allowance 1, the configuration 2"},
		"increment":  {func(m *parity.IRAMonth) { m.FractionalIncrement = "0.0001" }, `fractional increment "0.0001", the configuration "1"`},
		"buffer":     {func(m *parity.IRAMonth) { m.CashBufferFraction = 0.02 }, "cash buffer fraction 0.02, the configuration 0.01"},
		"slack":      {func(m *parity.IRAMonth) { m.RoundingSlack = 0.2 }, "rounding slack 0.2, the configuration 0.1"},
		"whole shares": {func(m *parity.IRAMonth) {
			m.ShareQuantity, m.FractionalIncrement, m.CashBufferFraction, m.RoundingSlack = "", "", 0, 0
		}, `records no share quantity, increment, cash buffer or rounding slack (a whole-share run), the configuration is "fractional"`},
	} {
		ms, orders := limitsRun()
		c.change(&ms[0])
		r, err := parity.CheckIRALimits(shippedLimits(t, "trad-ira.config"), "I", ms, orders)
		if err != nil {
			t.Fatal(err)
		}
		if r.Pass() || r.Released != 2 || len(r.Refused) != 0 || len(r.Unevaluated) != 4 {
			t.Errorf("%s: %+v", name, r)
			continue
		}
		for _, f := range r.Unevaluated {
			if f.Month != "2020-04" || !strings.Contains(f.Detail, c.why) {
				t.Errorf("%s: %+v, want %q", name, f, c.why)
			}
		}
		if !strings.Contains(r.Markdown(), "Not evaluated by reason:") {
			t.Errorf("%s: no count by reason:\n%s", name, r.Markdown())
		}
	}
}

// TestAWholeShareConfigurationRefusesAFractionalMonthAndABuffer: the same
// the other way round, and a buffer the whole-share export cannot show.
func TestAWholeShareConfigurationRefusesAFractionalMonthAndABuffer(t *testing.T) {
	cfg := shippedLimits(t, "trad-ira.config")
	wholeShare(&cfg, nil)
	ms, orders := limitsRun()
	r, err := parity.CheckIRALimits(cfg, "I", ms, orders)
	if err != nil || r.Released != 0 || len(r.Unevaluated) != 6 || !strings.Contains(r.Unevaluated[0].Detail, "share quantity") {
		t.Errorf("fractional months: %+v, %v", r, err)
	}
	wholeShare(&cfg, ms)
	buffer := 0.01
	cfg.Execution.CashBufferFraction = &buffer
	r, err = parity.CheckIRALimits(cfg, "I", ms, orders)
	if err != nil || r.Released != 0 || len(r.Unevaluated) != 6 || !strings.Contains(r.Unevaluated[0].Detail, "records no cash buffer fraction, the configuration 0.01") {
		t.Errorf("no buffer recorded: %+v, %v", r, err)
	}
}

// TestARefusedBacktestedOrderFailsNamingTheOrderAndTheReason: each limit of
// ADR 0026 point 3 that a backtested order can breach, by the gate's own
// reason.
func TestARefusedBacktestedOrderFailsNamingTheOrderAndTheReason(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*event.TargetWeightConfigurationPayload, []parity.IRAMonth, []parity.Order)
		id     int
		ticker string
		reason string
	}{
		"price band": {func(_ *event.TargetWeightConfigurationPayload, _ []parity.IRAMonth, o []parity.Order) {
			o[2].SubmittedPrice = 40
		},
			3, "BBB", event.RefusedPriceBand},
		"no mark": {func(_ *event.TargetWeightConfigurationPayload, _ []parity.IRAMonth, o []parity.Order) {
			o[2].SubmittedPrice = 0
		},
			3, "BBB", event.RefusedMissingMark},
		"order size": {func(c *event.TargetWeightConfigurationPayload, _ []parity.IRAMonth, _ []parity.Order) {
			c.Limits.MaxOrderFraction = 0.235
		}, 2, "AAA", event.RefusedOrderSize},
		"order count": {func(c *event.TargetWeightConfigurationPayload, _ []parity.IRAMonth, _ []parity.Order) {
			c.Limits.MaxOrdersPerDecision = 2
		}, 2, "AAA", event.RefusedOrderCount},
		"exposure": {func(c *event.TargetWeightConfigurationPayload, _ []parity.IRAMonth, _ []parity.Order) {
			c.Limits.MaxExposure = 0.9
		},
			4, "IEF", event.RefusedIRAExposure},
		"cash": {func(_ *event.TargetWeightConfigurationPayload, m []parity.IRAMonth, _ []parity.Order) {
			m[0].Budget = 7000
		},
			4, "IEF", event.RefusedInsufficientCash},
		"sell beyond the holding": {func(_ *event.TargetWeightConfigurationPayload, _ []parity.IRAMonth, o []parity.Order) {
			o[0].Quantity = -41
		},
			1, "CCC", event.RefusedSellExceedsHolding},
		"sell net of a working sell": {func(_ *event.TargetWeightConfigurationPayload, m []parity.IRAMonth, _ []parity.Order) {
			m[0].Working = map[string]int64{"CCC": 1}
		}, 1, "CCC", event.RefusedSellExceedsHolding},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := shippedLimits(t, "trad-ira.config")
			ms, orders := limitsRun()
			c.change(&cfg, ms, orders)
			r, err := parity.CheckIRALimits(cfg, "I", ms, orders)
			if err != nil {
				t.Fatal(err)
			}
			if r.Pass() || len(r.Refused) == 0 {
				t.Fatalf("passed: %+v", r)
			}
			f := r.Refused[0]
			if f.OrderID != c.id || f.Month != "2020-04" || f.Ticker != c.ticker || f.Reason != c.reason || f.Detail == "" {
				t.Errorf("first refusal %+v, want order %d (%s) %s", f, c.id, c.ticker, c.reason)
			}
			if text := r.Markdown(); !strings.Contains(text, c.reason) || !strings.Contains(text, c.ticker) || !strings.Contains(text, "FAIL") {
				t.Errorf("the report names no order and reason:\n%s", text)
			}
		})
	}
}

// TestARefusalInOneMonthDoesNotHideTheNext: a refusal degrades the account,
// whose later buys that month the gate then refuses too; the next month is
// checked by a Normal gate of its own.
func TestARefusalInOneMonthDoesNotHideTheNext(t *testing.T) {
	ms, orders := limitsRun()
	orders[2].SubmittedPrice = 40
	orders[6].SubmittedPrice = 200
	r, err := parity.CheckIRALimits(shippedLimits(t, "trad-ira.config"), "I", ms, orders)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range r.Refused {
		got = append(got, f.Ticker+" "+f.Reason)
	}
	if want := []string{"BBB price-band", "IEF engine-degraded", "IEF price-band"}; !slices.Equal(got, want) || r.Released != 3 {
		t.Errorf("refused %v, released %d; want %v, 3", got, r.Released, want)
	}
}

// TestAnOrderTheCheckCannotEvaluateFails: an order with an input missing is
// a failure naming it, never a pass (fail closed, AGENTS.md).
func TestAnOrderTheCheckCannotEvaluateFails(t *testing.T) {
	type change func([]parity.IRAMonth, []parity.Order) ([]parity.IRAMonth, []parity.Order)
	on := func(f func([]parity.IRAMonth, []parity.Order)) change {
		return func(m []parity.IRAMonth, o []parity.Order) ([]parity.IRAMonth, []parity.Order) { f(m, o); return m, o }
	}
	for name, c := range map[string]struct {
		change change
		id     int
		why    string
	}{
		"no limit price":      {on(func(m []parity.IRAMonth, _ []parity.Order) { m[0].Sells = nil }), 1, "limit price"},
		"no reference price":  {on(func(m []parity.IRAMonth, _ []parity.Order) { delete(m[0].Prices, "AAA") }), 2, "reference price"},
		"no net liquidation":  {on(func(m []parity.IRAMonth, _ []parity.Order) { m[0].NLV = 0 }), 1, "net liquidation"},
		"no placed name":      {on(func(m []parity.IRAMonth, _ []parity.Order) { delete(m[0].Placed, 3) }), 3, "names no stock"},
		"unpriced phase":      {on(func(_ []parity.IRAMonth, o []parity.Order) { o[0].Tag = "IRAORD1 2020-04 unpriced" }), 1, "reference price"},
		"unknown phase":       {on(func(_ []parity.IRAMonth, o []parity.Order) { o[0].Tag = "IRAORD1 2020-04 swap" }), 1, "phase"},
		"untagged":            {on(func(_ []parity.IRAMonth, o []parity.Order) { o[0].Tag = "" }), 1, "not an order of the IRA plan"},
		"delisting":           {on(func(_ []parity.IRAMonth, o []parity.Order) { o[0].Tag = parity.LEANDelistingTag }), 1, "not an order of the IRA plan"},
		"fraction of a share": {on(func(_ []parity.IRAMonth, o []parity.Order) { o[1].Quantity = 48.5 }), 2, "whole"},
		"against its phase":   {on(func(_ []parity.IRAMonth, o []parity.Order) { o[1].Quantity = -48 }), 2, "direction"},
		"too many shares":     {on(func(_ []parity.IRAMonth, o []parity.Order) { o[1].Quantity = 1 << 52 }), 2, "units"},
		"a carrier that filled": {on(func(_ []parity.IRAMonth, o []parity.Order) { o[4].FilledQuantity = 1 }), 5,
			"not shown never to have filled"},
		"a carrier whose fills are unknown": {on(func(_ []parity.IRAMonth, o []parity.Order) { o[4].FillsKnown = false }), 5,
			"not shown never to have filled"},
		"a holding with no price": {on(func(m []parity.IRAMonth, _ []parity.Order) { m[0].Unpriced = []string{"ZZZ"} }), 2, "ZZZ"},
		"no buy session":          {on(func(m []parity.IRAMonth, _ []parity.Order) { m[0].BuySession = "" }), 2, "session"},
		"no export for the month": {func(m []parity.IRAMonth, o []parity.Order) ([]parity.IRAMonth, []parity.Order) { return m[1:], o }, 1, "no export"},
		"a placed order not listed": {func(m []parity.IRAMonth, o []parity.Order) ([]parity.IRAMonth, []parity.Order) { return m, o[1:] }, 1,
			"not in the orders listing"},
	} {
		t.Run(name, func(t *testing.T) {
			ms, orders := limitsRun()
			ms, orders = c.change(ms, orders)
			r, err := parity.CheckIRALimits(shippedLimits(t, "trad-ira.config"), "I", ms, orders)
			if err != nil {
				t.Fatal(err)
			}
			if r.Pass() {
				t.Fatal("passed")
			}
			found := false
			for _, f := range r.Unevaluated {
				found = found || f.OrderID == c.id && strings.Contains(f.Detail, c.why)
			}
			if !found {
				t.Errorf("unevaluated %+v; want order %d, %q", r.Unevaluated, c.id, c.why)
			}
		})
	}
}

// TestAnUnfilledSellStaysHeld: only the shares a sell filled leave the
// account its month's buys are checked against, so a sell that never filled
// still counts toward exposure.
func TestAnUnfilledSellStaysHeld(t *testing.T) {
	cfg := shippedLimits(t, "trad-ira.config")
	ms, orders := limitsRun()
	orders[0].Status, orders[0].FillsKnown = 1, true
	r, err := parity.CheckIRALimits(cfg, "I", ms, orders)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Refused) != 1 || r.Refused[0].Reason != event.RefusedIRAExposure || r.Refused[0].Ticker != "IEF" {
		t.Errorf("refused %+v; want IEF over 100%% with CCC still held", r.Refused)
	}
}

func TestTheLimitsCheckRefusesWhatProvesNothing(t *testing.T) {
	cfg := shippedLimits(t, "trad-ira.config")
	ms, orders := limitsRun()
	if r, err := parity.CheckIRALimits(cfg, "I", nil, nil); err != nil || r.Pass() {
		t.Errorf("no order read: %+v, %v", r, err)
	}
	if r, err := parity.CheckIRALimits(cfg, "I", ms, orders[4:5]); err != nil || r.Pass() {
		t.Errorf("only a carrier read: %+v, %v", r, err)
	}
	if _, err := parity.CheckIRALimits(shippedLimits(t, "boost.config"), "I", ms, orders); err == nil {
		t.Error("IRA orders were checked under Boost's configuration")
	}
	bad := cfg
	bad.Limits.PriceBand = 0
	if _, err := parity.CheckIRALimits(bad, "I", ms, orders); err == nil {
		t.Error("an invalid configuration was used")
	}
	if _, err := parity.CheckIRALimits(cfg, "I", append(ms, ms[0]), orders); err == nil {
		t.Error("a month exported twice was accepted")
	}
	if _, err := parity.CheckIRALimits(cfg, "I", ms, append(orders, orders[0])); err == nil {
		t.Error("an order listed twice was accepted")
	}
}

// TestBoostOrdersAreNotEvaluatedWithoutNetLiquidation: the Boost export
// records no net liquidation, which every limit on a buy is a share of, so
// each order fails as not evaluated rather than being given a made-up one.
//
// Only the template's own carrier, a limit buy of 1 share at 1% of the price,
// cancelled unfilled, is set aside; every real order carries the same tag, so
// one cancelled unfilled is still listed.
func TestBoostOrdersAreNotEvaluatedWithoutNetLiquidation(t *testing.T) {
	cfg := shippedLimits(t, "boost.config")
	carrier := parity.Order{ID: 1, Ticker: "SPY", Quantity: 1, Status: parity.OrderCanceled, Time: "2020-04-02T20:00:00Z", Tag: "BPARITY1 {}",
		FillsKnown: true, Type: parity.OrderLimit, LimitPrice: 1.23, SubmittedPrice: 123.4}
	for name, c := range map[string]struct {
		change  func(*parity.Order)
		carrier bool
	}{
		"the carrier":              {func(*parity.Order) {}, true},
		"a carrier under a dollar": {func(o *parity.Order) { o.LimitPrice, o.SubmittedPrice = 0.01, 0.5 }, true},
		"a filled order": {func(o *parity.Order) {
			o.Status, o.Quantity, o.Type, o.FilledQuantity = parity.OrderFilled, 100, 4, 100
		}, false},
		"a cancelled real order":   {func(o *parity.Order) { o.Quantity, o.Type, o.LimitPrice = 100, 4, 0 }, false},
		"one share, not a limit":   {func(o *parity.Order) { o.Type, o.LimitPrice = 4, 0 }, false},
		"one share near the price": {func(o *parity.Order) { o.LimitPrice = 123 }, false},
		"a limit of many shares":   {func(o *parity.Order) { o.Quantity = 2 }, false},
		"a sell":                   {func(o *parity.Order) { o.Quantity = -1 }, false},
		"refused, not cancelled":   {func(o *parity.Order) { o.Status = parity.OrderInvalid }, false},
		"no price at submission":   {func(o *parity.Order) { o.SubmittedPrice = 0 }, false},
		"fills unknown":            {func(o *parity.Order) { o.FillsKnown = false }, false},
		"no export tag":            {func(o *parity.Order) { o.Tag = "" }, false},
	} {
		o := carrier
		c.change(&o)
		r, err := parity.CheckBoostLimits(cfg, "B", []parity.Order{o})
		if err != nil {
			t.Fatal(err)
		}
		if r.Pass() || r.Read != 1 || (r.Carriers == 1) != c.carrier || (len(r.Unevaluated) == 0) != c.carrier {
			t.Errorf("%s: %+v", name, r)
			continue
		}
		if !c.carrier && !strings.Contains(r.Unevaluated[0].Detail, "net liquidation") {
			t.Errorf("%s: %+v", name, r.Unevaluated)
		}
	}
	if _, err := parity.CheckBoostLimits(shippedLimits(t, "trad-ira.config"), "B", []parity.Order{carrier}); err == nil {
		t.Error("Boost orders were checked under the IRA's configuration")
	}
}

func TestOrdersDecodeTheirPriceAtSubmission(t *testing.T) {
	orders, err := parity.DecodeOrders([]byte(`[{"id":1,"type":1,"limitPrice":0.13,"orderSubmissionData":{"bidPrice":1,"askPrice":2,"lastPrice":12.5}},{"id":2}]`))
	if err != nil || orders[0].SubmittedPrice != 12.5 || orders[0].Type != parity.OrderLimit || orders[0].LimitPrice != 0.13 || orders[1].SubmittedPrice != 0 {
		t.Errorf("%+v, %v", orders, err)
	}
}
