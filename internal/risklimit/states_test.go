package risklimit_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

var at = time.Date(2025, time.March, 5, 15, 0, 0, 0, time.UTC)

// broker is a broker snapshot of the order fixture's account: SPY held at a
// mark of 1 against net liquidation 10,000, so exposures read as held/10,000,
// with Excess Liquidity at 60% of net liquidation.
func broker(held int64, orders ...event.BrokerOrder) event.BrokerSnapshotPayload {
	s := event.BrokerSnapshotPayload{AccountID: "joint", AsOf: at, MarketOpen: true, NetLiquidation: 10000, ExcessLiquidity: 6000, OpenOrders: append([]event.BrokerOrder{}, orders...)}
	if held != 0 {
		s.Positions = []event.BrokerPosition{{InstrumentID: "SPY", Quantity: held, Mark: 1, MarkSet: true}}
	}
	return s
}

// boosted is ADR 0019's 2026-10-15 worked example: 147 shares, $4,700
// borrowed, a mark of $90.
func boosted(orders ...event.BrokerOrder) event.BrokerSnapshotPayload {
	return event.BrokerSnapshotPayload{
		AccountID: "joint", AsOf: at, MarketOpen: true, NetLiquidation: 8530, ExcessLiquidity: 5222.5,
		Positions:  []event.BrokerPosition{{InstrumentID: "SPY", Quantity: 147, Mark: 90, MarkSet: true}},
		OpenOrders: append([]event.BrokerOrder{}, orders...),
	}
}

// clock is each gate's latest broker snapshot time: a test's trigger is at
// it, or at the fixture time before any snapshot, so the latest snapshot is
// never taken after the trigger unless a test says so.
var clock = map[*risklimit.Gate]time.Time{}

// now is g's trigger time.
func now(g *risklimit.Gate) time.Time {
	if c, ok := clock[g]; ok && c.After(at) {
		return c
	}
	return at
}

func observe(t *testing.T, g *risklimit.Gate, id string, s event.BrokerSnapshotPayload) risklimit.Observation {
	t.Helper()
	obs, err := g.ObserveBroker(id, s)
	if err != nil {
		t.Fatal(err)
	}
	clock[g] = s.AsOf
	if obs.Alarm != nil {
		if err := obs.Alarm.Validate(); err != nil {
			t.Fatalf("invalid alarm: %v", err)
		}
	}
	return obs
}

func kill(t *testing.T, g *risklimit.Gate, id string, engaged bool) {
	t.Helper()
	if err := g.SetKillSwitch(id, event.KillSwitchPayload{AccountID: "joint", AsOf: at, Engaged: engaged, Operator: "owner", Detail: "test"}); err != nil {
		t.Fatal(err)
	}
}

func requestSale(t *testing.T, g *risklimit.Gate, trigger string) (orderplan.Sale, bool) {
	t.Helper()
	s, ok, err := g.Sale(trigger, "SPY", now(g), 0.98, 0.05)
	if err != nil {
		t.Fatal(err)
	}
	return s, ok
}

// saleOrder wraps a planned sale for the gate.
func saleOrder(p *event.OrderPlannedPayload) risklimit.Order {
	return risklimit.Order{PlanID: "order-planned:" + p.ClientOrderID, Planned: *p}
}

// degrade breaches the order size on SPY, so the account is Degraded naming SPY.
func degrade(t *testing.T, g *risklimit.Gate) risklimit.Outcome {
	t.Helper()
	o := check(t, g, order(event.OrderSideBuy, 5001, 0))[0]
	if o.State == nil || o.State.State != event.EngineStateDegraded {
		t.Fatalf("setup: not degraded: %+v", o)
	}
	return o
}

// halt refuses an untagged order, so the account is Halted.
func halt(t *testing.T, g *risklimit.Gate) risklimit.Outcome {
	t.Helper()
	o := order(event.OrderSideSell, 1, 10)
	o.Planned.Tag, o.Planned.ClientOrderID = "", "tw-untagged"
	out := check(t, g, o)[0]
	if out.State == nil || out.State.State != event.EngineStateHalted {
		t.Fatalf("setup: not halted: %+v", out)
	}
	return out
}

func TestAStateChangeIsNamedForTheOrderThatCausedIt(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	if o := degrade(t, g); o.StateID != "engine-state:joint:tw-buy" {
		t.Errorf("state id %q", o.StateID)
	}
	if o := halt(t, g); o.StateID != "engine-state:joint:tw-untagged" {
		t.Errorf("state id %q", o.StateID)
	}
	if g.Incident() != "engine-state:joint:tw-buy" {
		t.Errorf("the incident is the record that left Normal, not a later one: %q", g.Incident())
	}
}

func TestRiskReducingSellsAreExemptFromCountSizeAndBand(t *testing.T) {
	l := limits()
	l.MaxOrdersPerDecision = 1
	g := gate(t, l, event.TradingModeDryRun)
	observe(t, g, "broker:1", broker(16000))
	// 6,000 of SPY at 60% of V: over the size limit; its mark is missing and
	// the plan is over the count. Within the broker's holding, so it goes.
	sell := order(event.OrderSideSell, 6000, 16000)
	sell.Mark, sell.MarkSet = 0, false
	other := order(event.OrderSideSell, 10, 100)
	other.Planned.InstrumentID, other.Planned.ClientOrderID = "IEF", "tw-ief"
	out := check(t, g, sell, other)
	released(t, out[0])
	f := out[0].Released.Figures
	if !f.RiskReducing || !f.BrokerSet || f.BrokerHolding != 16000 || f.WorkingSells != 0 {
		t.Errorf("figures: %+v", f)
	}
	// IEF is not held at the broker, so that sell is not risk-reducing; it is
	// a sell beyond the holding.
	refusedFor(t, out[1], event.RefusedBrokerHolding)

	// Exactly the holding net of a working sell is within it; one more is not.
	g = gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", broker(5000, event.BrokerOrder{
		BrokerOrderID: "ib-1", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderCancelPending, RemainingQuantity: 1000,
	}))
	released(t, check(t, g, order(event.OrderSideSell, 4000, 5000))[0])
	over := check(t, g, order(event.OrderSideSell, 4001, 5000))[0]
	refusedFor(t, over, event.RefusedBrokerHolding)
	// The journal records why: beyond the holding net of working sells, a
	// sell is not risk-reducing (ADR 0026, point 4).
	if over.Refused.Figures.RiskReducing {
		t.Errorf("a sell beyond the holding net of working sells is recorded as risk-reducing: %+v", over.Refused.Figures)
	}
	if over.State == nil || over.State.State != event.EngineStateDegraded {
		t.Errorf("a sell beyond the broker's holding is a breach: %+v", over.State)
	}

	// No buy is risk-reducing: the band still applies.
	g = gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", broker(100))
	buy := order(event.OrderSideBuy, 10, 100)
	buy.Mark = 2
	refusedFor(t, check(t, g, buy)[0], event.RefusedPriceBand)
}

// TestWithoutABrokerSnapshotASellIsExemptWithinTheAccountHolding: with no
// readable broker snapshot, a Normal account's sell is risk-reducing within
// the account snapshot's holding it was sized from (ADR 0026, point 4), and
// its figures record the exemption and no broker snapshot, so the journal
// alone explains why the mark, band and size were not checked.
func TestWithoutABrokerSnapshotASellIsExemptWithinTheAccountHolding(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	o := check(t, g, order(event.OrderSideSell, 5001, 9800))[0]
	released(t, o)
	if !o.Released.Figures.RiskReducing || o.Released.Figures.BrokerSet {
		t.Errorf("the exemption is recorded, without a broker snapshot: %+v", o.Released.Figures)
	}
	if err := o.Released.ValidateSchema(o.Released.SchemaVersion()); err != nil {
		t.Errorf("the figures journal: %v", err)
	}
	// Beyond the holding it is not exempt, and the book's holding refuses it
	// before the size is reached.
	refusedFor(t, check(t, g, order(event.OrderSideSell, 5001, 5000))[0], event.RefusedSellExceedsHolding)
}

func TestDegradedSellsElsewhereAreSizedFromTheBroker(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	degrade(t, g)
	ief := func(quantity int64) risklimit.Order {
		o := order(event.OrderSideSell, quantity, 300)
		o.Planned.InstrumentID, o.Planned.ClientOrderID = "IEF", "tw-ief"
		return o
	}
	// No broker snapshot: nothing to size the sale from.
	refusedFor(t, check(t, g, ief(100))[0], event.RefusedBrokerHolding)
	s := broker(200)
	s.Positions = append([]event.BrokerPosition{{InstrumentID: "IEF", Quantity: 250, Mark: 1, MarkSet: true}}, s.Positions...)
	observe(t, g, "broker:1", s)
	got := check(t, g, ief(250))[0]
	released(t, got)
	if !got.Released.Figures.RiskReducing || got.Released.Figures.BrokerHolding != 250 {
		t.Errorf("figures: %+v", got.Released.Figures)
	}
	// The planner believed 300; the broker holds 250. The broker governs.
	refusedFor(t, check(t, g, ief(251))[0], event.RefusedBrokerHolding)
	// SPY stays frozen and no buy goes anywhere.
	refusedFor(t, check(t, g, order(event.OrderSideSell, 1, 200))[0], event.RefusedEngineDegraded)
	buy := ief(1)
	buy.Planned.Side, buy.Planned.Phase, buy.Planned.LimitPrice = event.OrderSideBuy, event.OrderSideBuy, 1.05
	refusedFor(t, check(t, g, buy)[0], event.RefusedEngineDegraded)
}

func TestKillSwitchRefusesEveryRoutineOrderAndLeavesTheState(t *testing.T) {
	for kind, g := range map[string]*risklimit.Gate{"margin": gate(t, limits(), event.TradingModeDryRun), "ira": iraGate(t, 0)} {
		observe(t, g, "broker:1", broker(9800))
		kill(t, g, "kill:1", true)
		for _, o := range []risklimit.Order{order(event.OrderSideBuy, 1, 9800), order(event.OrderSideSell, 1, 9800)} {
			got := check(t, g, o)[0]
			refusedFor(t, got, event.RefusedKillSwitch)
			if got.State != nil || g.State() != risklimit.StateNormal {
				t.Errorf("%s: the kill switch changes no state: %+v", kind, got.State)
			}
		}
		kill(t, g, "kill:2", false)
		released(t, check(t, g, order(event.OrderSideSell, 1, 9800))[0])
	}
}

// TestAKillSwitchEngagementAlertsAtItsFirstRefusalOnly: the kill switch
// alerts once per engagement (ADR 0026, point 3, limits table, kill switch:
// "alert once"): its first refusal carries the alert flag and every later
// refusal under the same engagement is recorded without it, so a switch left
// on is not paged at every close. An engaged input while already engaged is
// the same engagement; engaging again after a release is a new one and
// alerts again.
func TestAKillSwitchEngagementAlertsAtItsFirstRefusalOnly(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", broker(9800))
	var alerts []bool
	refuse := func() {
		t.Helper()
		got := check(t, g, order(event.OrderSideBuy, 1, 9800))[0]
		refusedFor(t, got, event.RefusedKillSwitch)
		alerts = append(alerts, got.Refused.Alert)
	}
	kill(t, g, "kill:1", true)
	refuse()
	refuse()
	kill(t, g, "kill:2", true)
	refuse()
	kill(t, g, "kill:3", false)
	kill(t, g, "kill:4", true)
	refuse()
	refuse()
	if want := []bool{true, false, false, true, false}; !slices.Equal(alerts, want) {
		t.Errorf("alert flags %v, want %v", alerts, want)
	}
}

// TestAKillSwitchStatingAnEarlierTimeIsRefused: the owner's instructions
// are ordered by the time they state, so a kill switch stating a time
// earlier than the one the gate last applied for its account is refused,
// naming that one, and the switch stays as the later instruction left it.
// The refusal is the gate's, so its input is journalled and a replay refuses
// it again. One stating the same time is applied: the later recorded wins.
func TestAKillSwitchStatingAnEarlierTimeIsRefused(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", broker(9800))
	kill(t, g, "kill:engaged", true)
	err := g.SetKillSwitch("kill:stale", event.KillSwitchPayload{AccountID: "joint", AsOf: at.Add(-time.Hour), Engaged: false, Operator: "owner", Detail: "backdated"})
	if err == nil || !strings.Contains(err.Error(), "kill:engaged") {
		t.Fatalf("SetKillSwitch(earlier) = %v, want a refusal naming kill:engaged", err)
	}
	refusedFor(t, check(t, g, order(event.OrderSideBuy, 1, 9800))[0], event.RefusedKillSwitch)
	kill(t, g, "kill:same-time", false)
	released(t, check(t, g, order(event.OrderSideBuy, 1, 9800))[0])
}

func TestKillSwitchRefusesARoutineIRASellAndPassesTheSaleBackTo98(t *testing.T) {
	ira := iraGate(t, 0)
	observe(t, ira, "broker:1", boosted())
	kill(t, ira, "kill:1", true)
	refusedFor(t, check(t, ira, order(event.OrderSideSell, 10, 147))[0], event.RefusedKillSwitch)
	if _, ok := requestSale(t, ira, event.SaleTriggerExit); ok {
		t.Error("ADR 0019's sale is for a margin account, never an IRA")
	}

	margin := gate(t, limits(), event.TradingModeDryRun)
	observe(t, margin, "broker:1", boosted())
	kill(t, margin, "kill:1", true)
	refusedFor(t, check(t, margin, order(event.OrderSideSell, 54, 147))[0], event.RefusedKillSwitch)
	s, ok := requestSale(t, margin, event.SaleTriggerExit)
	if !ok || s.Order == nil {
		t.Fatalf("the sale back to 98%% goes through the kill switch: %+v %v", s, ok)
	}
	if s.Order.Tag != "kill:1" || s.Order.Quantity != 54 || s.Order.Sale.Kind != event.SaleKindIncident {
		t.Errorf("sale: %+v", s.Order)
	}
	got := check(t, margin, saleOrder(s.Order))[0]
	released(t, got)
	if !got.Released.Figures.RiskReducing || margin.State() != risklimit.StateNormal {
		t.Errorf("figures %+v state %s", got.Released.Figures, margin.State())
	}
	// Once per engagement: a repeated engagement is the same one.
	kill(t, margin, "kill:2", true)
	if _, ok := requestSale(t, margin, event.SaleTriggerExit); ok {
		t.Error("attempted once per engagement")
	}
}

func TestDegradedOnSPYWhileBoostedStillSellsBackTo98(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	degraded := degrade(t, g)
	observe(t, g, "broker:1", boosted())
	// Boost's exit fires; the planned exit on the named instrument is frozen.
	refusedFor(t, check(t, g, order(event.OrderSideSell, 54, 147))[0], event.RefusedEngineDegraded)
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Order == nil {
		t.Fatalf("ADR 0019's 2026-10-16 sale: %+v %v", s, ok)
	}
	if s.Order.Tag != degraded.StateID || s.Order.ClientOrderID != orderplan.SaleClientOrderID(degraded.StateID, "SPY") {
		t.Errorf("tagged with the incident: %+v", s.Order)
	}
	if s.Order.Quantity != 54 || s.Order.ReferencePrice != 90 || s.Order.NetLiquidation != 8530 {
		t.Errorf("sized from the broker snapshot: %+v", s.Order)
	}
	got := check(t, g, saleOrder(s.Order))[0]
	released(t, got)
	if g.State() != risklimit.StateDegraded {
		t.Error("the account stays Degraded until recovery")
	}
	// Every other order on SPY stays frozen, and there is no second sale.
	refusedFor(t, check(t, g, order(event.OrderSideSell, 1, 93))[0], event.RefusedEngineDegraded)
	if _, ok := requestSale(t, g, event.SaleTriggerMarginUrgent); ok {
		t.Error("one attempt per incident, whatever the trigger")
	}
	refusedFor(t, check(t, g, saleOrder(s.Order))[0], event.RefusedSaleAttempted)
}

func TestNoIncidentSaleForAnUnnamedInstrumentOrInNormal(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", boosted())
	if _, ok := requestSale(t, g, event.SaleTriggerExit); ok {
		t.Error("in Normal the exit is an ordinary order, not a sale")
	}
	l := limits()
	g = gate(t, l, event.TradingModeDryRun)
	ief := order(event.OrderSideBuy, 5001, 0)
	ief.Planned.InstrumentID, ief.Planned.ClientOrderID = "IEF", "tw-ief"
	check(t, g, ief)
	observe(t, g, "broker:1", boosted())
	if _, ok := requestSale(t, g, event.SaleTriggerExit); ok {
		t.Error("Degraded on IEF: SPY's exit is an ordinary risk-reducing sell")
	}
}

func TestHaltedSendsOnlyTheSaleOncePerIncident(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	halted := halt(t, g)
	observe(t, g, "broker:1", boosted())
	refusedFor(t, check(t, g, order(event.OrderSideSell, 54, 147))[0], event.RefusedEngineHalted)
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Order == nil || s.Order.Tag != halted.StateID {
		t.Fatalf("Halted sale: %+v %v", s, ok)
	}
	released(t, check(t, g, saleOrder(s.Order))[0])
	if _, ok := requestSale(t, g, event.SaleTriggerExit); ok {
		t.Error("attempted once only")
	}
	if g.State() != risklimit.StateHalted {
		t.Error("the account stays Halted until recovery")
	}

	ira := iraGate(t, 0)
	halt(t, ira)
	observe(t, ira, "broker:1", boosted())
	if _, ok := requestSale(t, ira, event.SaleTriggerExit); ok {
		t.Error("not for IRAs")
	}
}

func TestHaltedSaleChecks(t *testing.T) {
	ours := event.BrokerOrder{BrokerOrderID: "ib-1", ClientOrderID: "tw-ours", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 20}
	t.Run("beside its own released sell", func(t *testing.T) {
		// Listed, even a sell the gate released withholds and spends the
		// attempt (ADR 0019, note of 2026-12-25).
		g := gate(t, limits(), event.TradingModeDryRun)
		mine := order(event.OrderSideSell, 20, 147)
		mine.Planned.ClientOrderID = "tw-ours"
		released(t, check(t, g, mine)[0])
		halt(t, g)
		observe(t, g, "broker:1", boosted(ours))
		s, _ := requestSale(t, g, event.SaleTriggerExit)
		if s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell || !s.Withheld.Attempted() {
			t.Fatalf("sale: %+v", s)
		}
		observe(t, g, "broker:2", func() event.BrokerSnapshotPayload { b := boosted(); b.AsOf = at.Add(time.Minute); return b }())
		if s, ok := requestSale(t, g, event.SaleTriggerExit); ok {
			t.Errorf("planned again after the listing cleared: %+v", s)
		}
	})
	t.Run("an unknown working sell", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		halt(t, g)
		observe(t, g, "broker:1", boosted(ours))
		s, ok := requestSale(t, g, event.SaleTriggerExit)
		if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell {
			t.Fatalf("withheld: %+v", s)
		}
		// The alert has told the owner to act by hand: never attempted again.
		observe(t, g, "broker:2", func() event.BrokerSnapshotPayload { b := boosted(); b.AsOf = at.Add(time.Minute); return b }())
		if _, ok := requestSale(t, g, event.SaleTriggerExit); ok {
			t.Error("a withheld sale that asked for a person is not retried")
		}
	})
	t.Run("no readable broker values", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		halt(t, g)
		s, ok := requestSale(t, g, event.SaleTriggerExit)
		if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnreadable {
			t.Fatalf("withheld: %+v", s)
		}
		if _, ok := requestSale(t, g, event.SaleTriggerExit); ok {
			t.Error("not retried")
		}
	})
	t.Run("the latest snapshot, never an older readable one", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		halt(t, g)
		observe(t, g, "broker:1", boosted())
		blind := boosted()
		blind.AsOf, blind.Unreadable = at.Add(time.Minute), []string{event.BrokerComponentOpenOrders}
		observe(t, g, "broker:2", blind)
		s, ok := requestSale(t, g, event.SaleTriggerExit)
		if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnreadable || s.Withheld.SnapshotID != "broker:2" {
			t.Fatalf("the latest snapshot is unreadable; the older readable one is not used: %+v", s)
		}
	})
	t.Run("nothing to sell is not an attempt", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		halt(t, g)
		low := boosted()
		low.Positions[0].Quantity = 90
		observe(t, g, "broker:1", low)
		s, _ := requestSale(t, g, event.SaleTriggerExit)
		if s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldNothingToSell {
			t.Fatalf("withheld: %+v", s)
		}
		later := boosted()
		later.AsOf = at.Add(time.Minute)
		observe(t, g, "broker:2", later)
		if s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent); !ok || s.Order == nil {
			t.Fatalf("a later trigger in the incident may still sell: %+v", s)
		}
	})
	t.Run("a forged sale halts", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		observe(t, g, "broker:1", boosted())
		forged, err := orderplan.PlanSale(orderplan.SaleInput{
			AccountID: "joint", Tag: "engine-state:joint:never", InstrumentID: "SPY", Kind: event.SaleKindIncident,
			Trigger: event.SaleTriggerExit, Target: 0.98, PriceBand: 0.05, SnapshotID: "broker:1", Snapshot: ptr(boosted()),
			At: at, MaxSnapshotAge: 30 * time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		got := check(t, g, saleOrder(forged.Order))[0]
		refusedFor(t, got, event.RefusedUndecidedOrder)
		if g.State() != risklimit.StateHalted {
			t.Error("a sale no incident issued is a defect in the order path")
		}
	})
	t.Run("a sale beyond a later snapshot's holding", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		halt(t, g)
		observe(t, g, "broker:1", boosted())
		s, _ := requestSale(t, g, event.SaleTriggerExit)
		smaller := boosted()
		smaller.AsOf, smaller.Positions[0].Quantity = at.Add(time.Minute), 40
		observe(t, g, "broker:2", smaller)
		refusedFor(t, check(t, g, saleOrder(s.Order))[0], event.RefusedBrokerHolding)
	})
}

func ptr[T any](v T) *T { return &v }

func TestMarginAlarmLevels(t *testing.T) {
	for _, tc := range []struct {
		excess float64
		level  string
	}{{4000, event.MarginAlarmClear}, {3999, event.MarginAlarmWarning}, {2000, event.MarginAlarmWarning}, {1999, event.MarginAlarmUrgent}, {-500, event.MarginAlarmUrgent}} {
		g := gate(t, limits(), event.TradingModeDryRun)
		s := broker(14700)
		s.ExcessLiquidity = tc.excess
		obs := observe(t, g, "broker:1", s)
		if tc.level == event.MarginAlarmClear {
			if obs.Alarm != nil {
				t.Errorf("excess %v: a clear first reading changes nothing: %+v", tc.excess, obs.Alarm)
			}
			continue
		}
		if obs.Alarm == nil || obs.Alarm.Level != tc.level || obs.Alarm.Cause != event.MarginAlarmCauseRatio {
			t.Errorf("excess %v: alarm %+v, want %s", tc.excess, obs.Alarm, tc.level)
			continue
		}
		if obs.AlarmID != "margin-alarm:joint:broker:1" || obs.Urgent != (tc.level == event.MarginAlarmUrgent) {
			t.Errorf("excess %v: id %q urgent %v", tc.excess, obs.AlarmID, obs.Urgent)
		}
		if obs.Alarm.Warning != 0.4 || obs.Alarm.Urgent != 0.2 || obs.Alarm.StaleMinutes != 30 {
			t.Errorf("thresholds: %+v", obs.Alarm)
		}
	}
}

// TestBrokerFiresTellsWhatObservingWouldFireAndChangesNothing: BrokerFires
// reads, by ObserveBroker's own rules, which sale back to 98% a broker
// snapshot would fire, and changes nothing, so a caller that refuses the
// snapshot on it leaves the alarm for the next one (fail closed, AGENTS.md).
func TestBrokerFiresTellsWhatObservingWouldFireAndChangesNothing(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	blind := broker(14700)
	blind.Unreadable, blind.ExcessLiquidity = []string{event.BrokerComponentExcessLiquidity}, 0
	if urgent, exit, err := g.BrokerFires("broker:0", blind); err != nil || urgent || exit {
		t.Errorf("a first snapshot with no reading starts the stale clock: %v %v %v, want nothing fired", urgent, exit, err)
	}
	s := broker(14700)
	s.ExcessLiquidity = 1000
	for range 2 {
		if urgent, exit, err := g.BrokerFires("broker:1", s); err != nil || !urgent || exit {
			t.Fatalf("an urgent reading: %v %v %v, want the urgent sale", urgent, exit, err)
		}
	}
	if obs := observe(t, g, "broker:1", s); !obs.Urgent || obs.Alarm == nil {
		t.Fatalf("observed after BrokerFires: %+v, want the urgent alarm and its sale", obs)
	}
	s.AsOf = at.Add(time.Minute)
	if urgent, _, err := g.BrokerFires("broker:2", s); err != nil || urgent {
		t.Errorf("the level stands: %v %v, want nothing fired", urgent, err)
	}
	other := s
	other.AccountID = "ira"
	if _, _, err := g.BrokerFires("broker:3", other); err == nil {
		t.Error("a snapshot ObserveBroker refuses was read")
	}
	if urgent, exit, err := iraGate(t, 0).BrokerFires("broker:1", s); err != nil || urgent || exit {
		t.Errorf("an IRA has no margin alarm: %v %v %v", urgent, exit, err)
	}
}

func TestMarginAlarmChangesOnlyOnANewLevel(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	s := broker(14700)
	s.ExcessLiquidity = 1000
	if obs := observe(t, g, "broker:1", s); !obs.Urgent {
		t.Fatal("urgent")
	}
	s.AsOf = at.Add(time.Minute)
	if obs := observe(t, g, "broker:2", s); obs.Alarm != nil || obs.Urgent {
		t.Errorf("still urgent: no new alarm: %+v", obs)
	}
	s.AsOf, s.ExcessLiquidity = at.Add(2*time.Minute), 5000
	if obs := observe(t, g, "broker:3", s); obs.Alarm == nil || obs.Alarm.Level != event.MarginAlarmClear {
		t.Errorf("cleared: %+v", obs.Alarm)
	}
}

// ADR 0019: the engine's own division is not guarded, so an individually
// finite pair whose ratio overflows yields an alarm that fails Validate; the
// refusal is the adapter's alone (docs/manual/ibkr-adapter.md, "The margin
// ratio"). The records the IBKR adapter's broker_snapshot_record builds for
// such a pair, and for a positive net liquidation that underflows to 0.0,
// mark the balance unreadable (its fixtures); the adapter never delivers
// one, refusing the snapshot instead. Were one to reach the gate it would be
// no reading: the level stands and, while the market is open, is urgent once
// there has been no reading for the stale period (ADR 0019, amended
// 2026-10-18: an unavailable balance is not zero).
func TestAnOverflowingRatioIsRefusedOnlyWhenExcessIsMarkedUnreadable(t *testing.T) {
	s := broker(14700)
	s.NetLiquidation, s.ExcessLiquidity = 1e-307, -100
	g := gate(t, limits(), event.TradingModeDryRun)
	obs, err := g.ObserveBroker("broker:raw", s)
	if err != nil || obs.Alarm == nil {
		t.Fatalf("individually finite balances: %+v, %v", obs, err)
	}
	if err := obs.Alarm.Validate(); err == nil || !strings.Contains(err.Error(), "ratio must be finite") {
		t.Fatalf("ratio %v: want a non-finite ratio error, got %v", obs.Alarm.Ratio, err)
	}

	for _, name := range []string{"broker_snapshot_ratio_overflow.json", "broker_snapshot_net_underflow.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		var s event.BrokerSnapshotPayload
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		g, err := risklimit.NewGate(s.AccountID, limits(), event.TradingModeDryRun, 30*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if obs := observe(t, g, "broker:0", s); obs.Alarm != nil || obs.Urgent {
			t.Fatalf("%s gave a reading: %+v", name, obs)
		}
		first := s.AsOf
		s.AsOf, s.ReadAt = first.Add(29*time.Minute), first.Add(29*time.Minute)
		if obs := observe(t, g, "broker:29", s); obs.Alarm != nil {
			t.Errorf("%s, 29 minutes on: %+v", name, obs.Alarm)
		}
		s.AsOf, s.ReadAt = first.Add(30*time.Minute), first.Add(30*time.Minute)
		obs := observe(t, g, "broker:30", s)
		if obs.Alarm == nil || !obs.Urgent || obs.Alarm.Cause != event.MarginAlarmCauseNoReading || obs.Alarm.LastReadingSet {
			t.Errorf("%s, 30 minutes on: want no reading since the first snapshot, got %+v", name, obs.Alarm)
		}
	}
}

func TestNoReadingForThirtyMinutesWhileOpenIsUrgent(t *testing.T) {
	blind := func(minutes int, open bool) event.BrokerSnapshotPayload {
		s := broker(14700)
		s.AsOf, s.MarketOpen = at.Add(time.Duration(minutes)*time.Minute), open
		s.Unreadable, s.ExcessLiquidity = []string{event.BrokerComponentExcessLiquidity}, 0
		return s
	}
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", broker(14700))
	if obs := observe(t, g, "broker:29", blind(29, true)); obs.Alarm != nil {
		t.Errorf("29 minutes: %+v", obs.Alarm)
	}
	if obs := observe(t, g, "broker:31", blind(31, false)); obs.Alarm != nil {
		t.Errorf("market closed: %+v", obs.Alarm)
	}
	obs := observe(t, g, "broker:32", blind(32, true))
	if obs.Alarm == nil || !obs.Urgent || obs.Alarm.Cause != event.MarginAlarmCauseNoReading || !obs.Alarm.LastReadingAt.Equal(at) {
		t.Fatalf("32 minutes open: %+v", obs.Alarm)
	}
	// Exactly 30 minutes counts.
	g = gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", broker(14700))
	if obs := observe(t, g, "broker:30", blind(30, true)); !obs.Urgent {
		t.Error("30 minutes open is urgent")
	}
	// With no reading since the run began, the run's first snapshot starts
	// the clock: urgent once the stale period has passed since it, not at once.
	g = gate(t, limits(), event.TradingModeDryRun)
	if obs := observe(t, g, "broker:0", blind(0, true)); obs.Alarm != nil {
		t.Errorf("the run's first snapshot, without a reading: %+v", obs.Alarm)
	}
	if obs := observe(t, g, "broker:29", blind(29, true)); obs.Alarm != nil {
		t.Errorf("29 minutes since the first snapshot: %+v", obs.Alarm)
	}
	if obs := observe(t, g, "broker:30", blind(30, true)); !obs.Urgent || obs.Alarm.LastReadingSet {
		t.Errorf("never read in 30 minutes: %+v", obs.Alarm)
	}
	// An unreadable net liquidation is no reading either.
	g = gate(t, limits(), event.TradingModeDryRun)
	s := blind(0, true)
	s.Unreadable, s.NetLiquidation, s.ExcessLiquidity = []string{event.BrokerComponentNetLiquidation}, 0, 100
	observe(t, g, "broker:0", s)
	s.AsOf = at.Add(30 * time.Minute)
	if obs := observe(t, g, "broker:30", s); !obs.Urgent {
		t.Error("no net liquidation, no ratio")
	}
	// An IRA has no margin alarm.
	ira := iraGate(t, 0)
	if obs := observe(t, ira, "broker:0", blind(0, true)); obs.Alarm != nil {
		t.Errorf("IRA alarm: %+v", obs.Alarm)
	}
}

func TestUrgentAlarmSellsBackTo98InNormal(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	s := boosted()
	s.ExcessLiquidity = 1500
	obs := observe(t, g, "broker:1", s)
	if !obs.Urgent {
		t.Fatal("urgent")
	}
	sale, ok := requestSale(t, g, event.SaleTriggerMarginUrgent)
	if !ok || sale.Order == nil || sale.Order.Sale.Kind != event.SaleKindUrgent || sale.Order.Tag != obs.AlarmID || sale.Order.Quantity != 54 {
		t.Fatalf("urgent sale: %+v %v", sale, ok)
	}
	got := check(t, g, saleOrder(sale.Order))[0]
	released(t, got)
	if got.State != nil || g.State() != risklimit.StateNormal {
		t.Error("the urgent sale changes no state")
	}
	if _, ok := requestSale(t, g, event.SaleTriggerMarginUrgent); ok {
		t.Error("once per urgent alarm")
	}
	// Without an urgent alarm there is no urgent sale.
	g = gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", boosted())
	if _, ok := requestSale(t, g, event.SaleTriggerMarginUrgent); ok {
		t.Error("no alarm, no sale")
	}
}

func TestBrokerAndKillSwitchInputsAreChecked(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	other := broker(1)
	other.AccountID = "ira"
	if _, err := g.ObserveBroker("broker:1", other); err == nil {
		t.Error("another account's snapshot accepted")
	}
	bad := broker(1)
	bad.Unreadable = []string{"no-such-component"}
	if _, err := g.ObserveBroker("broker:1", bad); err == nil {
		t.Error("an invalid snapshot accepted")
	}
	if _, err := g.ObserveBroker("", broker(1)); err == nil {
		t.Error("a snapshot without its ID accepted")
	}
	observe(t, g, "broker:1", broker(1))
	if _, err := g.ObserveBroker("broker:2", broker(1)); err == nil || !strings.Contains(err.Error(), "follow") {
		t.Errorf("a snapshot not after the last: %v", err)
	}
	if err := g.SetKillSwitch("kill:1", event.KillSwitchPayload{AccountID: "ira", AsOf: at, Engaged: true, Operator: "o", Detail: "d"}); err == nil {
		t.Error("another account's switch accepted")
	}
	if err := g.SetKillSwitch("kill:1", event.KillSwitchPayload{AccountID: "joint"}); err == nil {
		t.Error("an invalid switch accepted")
	}
	if err := g.SetKillSwitch("", event.KillSwitchPayload{AccountID: "joint", AsOf: at, Engaged: true, Operator: "o", Detail: "d"}); err == nil {
		t.Error("a switch without its ID accepted")
	}
	noCushion := limits()
	noCushion.ExcessLiquidityWarning, noCushion.ExcessLiquidityUrgent, noCushion.ExcessLiquidityStaleMinutes = 0, 0, 0
	if _, err := risklimit.NewGate("joint", noCushion, event.TradingModeDryRun, 30*time.Minute); err == nil || !strings.Contains(err.Error(), "excess liquidity") {
		t.Errorf("a margin gate without the alarm's thresholds: %v", err)
	}
	cushioned := iraLimits()
	cushioned.ExcessLiquidityWarning, cushioned.ExcessLiquidityUrgent, cushioned.ExcessLiquidityStaleMinutes = 0.4, 0.2, 30
	if _, err := risklimit.NewIRAGate("joint", cushioned, event.TradingModeDryRun, 0, 30*time.Minute); err == nil || !strings.Contains(err.Error(), "no margin cushion") {
		t.Errorf("an IRA gate with a margin cushion: %v", err)
	}
	if _, _, err := g.Sale("whim", "SPY", at, 0.98, 0.05); err == nil {
		t.Error("an unknown trigger accepted")
	}
	halt(t, g)
	if _, _, err := g.Sale(event.SaleTriggerExit, "SPY", at, 0, 0.05); err == nil {
		t.Error("a sale to no target accepted")
	}
}

// TestARestoredStateNamesTheIncident: the first restored record out of
// Normal is the incident, and a later one (Degraded to Halted) is the same
// incident (ADR 0019, amendment of 2026-10-17: Degraded to Halted is one
// incident), so the restored run's
// one sale back to 98% is tagged with the first.
func TestARestoredStateNamesTheIncident(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	degraded := degrade(t, g)
	halted := halt(t, g)

	r := gate(t, limits(), event.TradingModeDryRun)
	if err := r.RestoreState(degraded.StateID, *degraded.State, degraded.StateSchemaVersion); err != nil {
		t.Fatal(err)
	}
	if err := r.RestoreState(halted.StateID, *halted.State, halted.StateSchemaVersion); err != nil {
		t.Fatal(err)
	}
	if r.State() != risklimit.StateHalted || r.Incident() != degraded.StateID {
		t.Fatalf("state %s incident %s, want halted and %s", r.State(), r.Incident(), degraded.StateID)
	}
	observe(t, r, "broker:1", boosted())
	s, ok := requestSale(t, r, event.SaleTriggerExit)
	if !ok || s.Order == nil || s.Order.Tag != degraded.StateID {
		t.Fatalf("restored incident's sale: %+v %v", s, ok)
	}
	released(t, check(t, r, saleOrder(s.Order))[0])
	if _, ok := requestSale(t, r, event.SaleTriggerExit); ok {
		t.Error("the incident's sale is attempted once")
	}
}

// TestASellReleasedSinceTheSnapshotIsCountedAsWorking: a released sell is
// counted against every later sell, beside every other sell the broker
// reports working, so two sells never both take the same shares (ADR 0019,
// amended 2026-10-15, "back to 98% of net liquidation and never below it").
func TestASellReleasedSinceTheSnapshotIsCountedAsWorking(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", broker(100, event.BrokerOrder{
		BrokerOrderID: "ib-1", ClientOrderID: "tw-x", InstrumentID: "SPY", Side: event.OrderSideSell,
		Status: event.BrokerOrderWorking, RemainingQuantity: 10,
	}))
	if got := g.PendingSells("SPY"); got != 10 {
		t.Fatalf("pending sells before any release: %d", got)
	}
	released(t, check(t, g, order(event.OrderSideSell, 60, 100))[0])
	if got := g.PendingSells("SPY"); got != 70 {
		t.Fatalf("the released sell is pending beside the broker's: %d", got)
	}
	again := order(event.OrderSideSell, 31, 100)
	again.Planned.ClientOrderID = "tw-again"
	refusedFor(t, check(t, g, again)[0], event.RefusedBrokerHolding)
}

// TestASaleIsNeverSizedFromAStaleBrokerSnapshot: the sale is sized from the
// latest broker snapshot only while it is no older than the configured
// maximum age at the trigger (ADR 0019: "a stale matching snapshot is not
// success"; the maximum snapshot age is required configuration). The last
// snapshot shows 147 at 15:00; the owner sells 100 by hand before Boost's
// exit fires at 23:00, so selling 54 from the 15:00 figures would open a
// short. The sale is withheld instead, the state unchanged; the withhold is
// not the attempt, so the next fresh snapshot is sized from again.
func TestASaleIsNeverSizedFromAStaleBrokerSnapshot(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", boosted())
	incident := halt(t, g).StateID
	trigger := at.Add(8 * time.Hour)
	s, ok, err := g.Sale(event.SaleTriggerExit, "SPY", trigger, 0.98, 0.05)
	if err != nil || !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldStaleBrokerSnapshot {
		t.Fatalf("a snapshot 8 hours old at the trigger: %+v %v %v", s, ok, err)
	}
	if err := s.Withheld.Validate(); err != nil {
		t.Errorf("withheld record: %v", err)
	}
	if g.State() != risklimit.StateHalted || g.Incident() != incident {
		t.Errorf("state %s incident %s: unchanged by the withhold", g.State(), g.Incident())
	}
	// Not the attempt: a fresh snapshot at the next trigger sells.
	fresh := boosted()
	fresh.AsOf = trigger
	observe(t, g, "broker:2", fresh)
	if s, ok, _ := g.Sale(event.SaleTriggerExit, "SPY", trigger, 0.98, 0.05); !ok || s.Order == nil || s.Order.Tag != incident {
		t.Errorf("re-evaluated on a fresh snapshot under the same tag: %+v", s)
	}
	// Exactly the maximum age is still fresh.
	g = gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", boosted())
	halt(t, g)
	s, ok, err = g.Sale(event.SaleTriggerExit, "SPY", at.Add(30*time.Minute), 0.98, 0.05)
	if err != nil || !ok || s.Order == nil || s.Order.Quantity != 54 {
		t.Fatalf("a snapshot 30 minutes old: %+v %v %v", s, ok, err)
	}
}

// TestARestoredIncidentsEarlierAttemptIsNotRepeated: a fresh run that
// restores an incident from the owner's approval also restores whether its
// sale was attempted (ADR 0026, point 5: "Whether the incident sale has been
// attempted"), so the one sale is never attempted twice across a restart
// (ADR 0019, amended 2026-10-15: "A failed or cancelled attempt is not
// retried automatically"); an incident whose sale was not attempted still
// sells once, under the incident's tag.
func TestARestoredIncidentsEarlierAttemptIsNotRepeated(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	halted := halt(t, g)

	restored := func(attempted bool) *risklimit.Gate {
		r := gate(t, limits(), event.TradingModeDryRun)
		if err := r.RestoreSaleAttempt(halted.StateID, attempted, 0); err != nil {
			t.Fatal(err)
		}
		if err := r.RestoreIncidentState(halted.StateID, event.EngineStateHalted, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		observe(t, r, "broker:1", boosted())
		return r
	}
	if s, ok := requestSale(t, restored(true), event.SaleTriggerExit); ok {
		t.Fatalf("the restored incident's sale was attempted again: %+v", s)
	}
	r := restored(false)
	if r.Incident() != halted.StateID {
		t.Fatalf("Incident() = %q, want the approved incident %q", r.Incident(), halted.StateID)
	}
	if s, ok := requestSale(t, r, event.SaleTriggerExit); !ok || s.Order == nil || s.Order.Tag != halted.StateID {
		t.Fatalf("the approved incident's unattempted sale = %+v, %v; want one order tagged %q", s, ok, halted.StateID)
	}
}

// TestAnOrdinarySellIsNeverCheckedAgainstAStaleSnapshot: the latest broker
// snapshot gates only the broker-holding check. A sell checked against one
// older than MaxSnapshotAge at its planned time is refused
// (stale-broker-snapshot) with no state change, and the first such refusal
// for that snapshot raises the urgent alert; a later snapshot is a new
// condition. A net liquidation or mark that is not positive does not refuse
// an ordinary sell: only the sale's keep reads them.
func TestAnOrdinarySellIsNeverCheckedAgainstAStaleSnapshot(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", broker(100))
	sell := order(event.OrderSideSell, 10, 100)
	at31 := bookOf(sell)
	at31.At = at.Add(31 * time.Minute)
	refused := func(g *risklimit.Gate, book risklimit.Book, o risklimit.Order) *event.OrderRefusedPayload {
		t.Helper()
		out, err := g.Check(book, []risklimit.Order{o})
		if err != nil {
			t.Fatal(err)
		}
		refusedFor(t, out[0], event.RefusedStaleBrokerSnapshot)
		if out[0].State != nil {
			t.Errorf("the refusal changes no state: %+v", out[0].State)
		}
		if err := out[0].Refused.ValidateSchema(out[0].Refused.SchemaVersion()); err != nil {
			t.Error(err)
		}
		return out[0].Refused
	}
	if r := refused(g, at31, sell); !r.Alert {
		t.Errorf("the first refusal for the stale snapshot raises the alert: %+v", r)
	}
	again := sell
	again.Planned.ClientOrderID = "tw-again"
	if r := refused(g, at31, again); r.Alert {
		t.Error("once per snapshot condition")
	}
	next := broker(100)
	next.AsOf = at.Add(time.Minute)
	observe(t, g, "broker:2", next)
	third := sell
	third.Planned.ClientOrderID = "tw-third"
	at40 := at31
	at40.At = at.Add(40 * time.Minute)
	if r := refused(g, at40, third); !r.Alert {
		t.Error("a later stale snapshot is a new condition")
	}
	if g.State() != risklimit.StateNormal {
		t.Errorf("state %s", g.State())
	}
	// A broker snapshot taken after the sell was planned is stale too, never
	// fresh, and the refusal records the skew.
	ahead := gate(t, limits(), event.TradingModeDryRun)
	future := broker(100)
	future.AsOf = at.Add(5 * time.Minute)
	observe(t, ahead, "broker:1", future)
	if r := refused(ahead, bookOf(sell), sell); !strings.Contains(r.Detail, "after") {
		t.Errorf("the skew is recorded: %s", r.Detail)
	}
	for name, mutate := range map[string]func(*event.BrokerSnapshotPayload){
		"net liquidation": func(s *event.BrokerSnapshotPayload) { s.NetLiquidation = -1 },
		"mark":            func(s *event.BrokerSnapshotPayload) { s.Positions[0].Mark = 0 },
	} {
		g := gate(t, limits(), event.TradingModeDryRun)
		s := broker(100)
		mutate(&s)
		observe(t, g, "broker:1", s)
		if o := check(t, g, order(event.OrderSideSell, 10, 100))[0]; o.Released == nil {
			t.Errorf("%s not positive: an ordinary sell is not refused for it: %+v", name, o.Refused)
		}
	}
	if _, err := g.Check(risklimit.Book{}, []risklimit.Order{sell}); err == nil {
		t.Error("a check without its planned time")
	}
	blind := gate(t, limits(), event.TradingModeDryRun)
	unread := broker(100)
	unread.Unreadable = []string{event.BrokerComponentOpenOrders}
	observe(t, blind, "broker:1", unread)
	if out, err := blind.Check(at31, []risklimit.Order{sell}); err != nil || out[0].Released == nil {
		t.Errorf("an unreadable snapshot sizes as without one: %+v %v", out, err)
	}
}

// TestTheStateAndKillSwitchAreCheckedBeforeTheSnapshot: the engine-state and
// kill-switch refusals come before the snapshot checks, so a stale snapshot
// never stops Boost's exit from firing the sale back to 98%.
func TestTheStateAndKillSwitchAreCheckedBeforeTheSnapshot(t *testing.T) {
	late := func(g *risklimit.Gate) risklimit.Outcome {
		t.Helper()
		observe(t, g, "broker:9", func() event.BrokerSnapshotPayload { b := boosted(); b.AsOf = at.Add(-time.Hour); return b }())
		exit := order(event.OrderSideSell, 54, 147)
		exit.Planned.ClientOrderID = "tw-exit"
		book := bookOf(exit)
		out, err := g.Check(book, []risklimit.Order{exit})
		if err != nil {
			t.Fatal(err)
		}
		return out[0]
	}
	halted := gate(t, limits(), event.TradingModeDryRun)
	halt(t, halted)
	refusedFor(t, late(halted), event.RefusedEngineHalted)
	degraded := gate(t, limits(), event.TradingModeDryRun)
	degrade(t, degraded)
	refusedFor(t, late(degraded), event.RefusedEngineDegraded)
	killed := gate(t, limits(), event.TradingModeDryRun)
	kill(t, killed, "kill:1", true)
	refusedFor(t, late(killed), event.RefusedKillSwitch)
	if s, ok := requestSale(t, killed, event.SaleTriggerExit); !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldStaleBrokerSnapshot {
		t.Errorf("the exit fired; the sale is withheld as stale: %+v %v", s, ok)
	}
}

// TestAWithheldExitSaleIsRetriedWhileTheExitIsInForce: a sale Boost's exit
// fired, withheld from a stale snapshot, is decided again on the next
// readable, positive broker snapshot while the account still refuses the
// exit; it lapses, attempt unspent, once a decision no longer plans the sell
// or the state that refused the exit has ended.
func TestAWithheldExitSaleIsRetriedWhileTheExitIsInForce(t *testing.T) {
	stale := func(g *risklimit.Gate) {
		t.Helper()
		observe(t, g, "broker:1", boosted())
		s, ok, err := g.Sale(event.SaleTriggerExit, "SPY", at.Add(time.Hour), 0.98, 0.05)
		if err != nil || !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldStaleBrokerSnapshot {
			t.Fatalf("setup: %+v %v %v", s, ok, err)
		}
	}
	snap := func(minutes int, mutate func(*event.BrokerSnapshotPayload)) event.BrokerSnapshotPayload {
		b := boosted()
		b.AsOf = at.Add(time.Duration(minutes) * time.Minute)
		if mutate != nil {
			mutate(&b)
		}
		return b
	}
	g := gate(t, limits(), event.TradingModeDryRun)
	incident := halt(t, g).StateID
	stale(g)
	blind := func(b *event.BrokerSnapshotPayload) {
		b.Unreadable, b.OpenOrders = []string{event.BrokerComponentOpenOrders}, nil
	}
	if obs := observe(t, g, "broker:2", snap(61, blind)); obs.RetryExit {
		t.Error("an unreadable snapshot does not retry")
	}
	if obs := observe(t, g, "broker:3", snap(62, func(b *event.BrokerSnapshotPayload) { b.NetLiquidation = -1 })); obs.RetryExit {
		t.Error("a non-positive snapshot does not retry")
	}
	if obs := observe(t, g, "broker:4", snap(63, nil)); !obs.RetryExit {
		t.Fatal("the next readable, positive snapshot retries the exit's sale")
	}
	s, ok, err := g.Sale(event.SaleTriggerExit, "SPY", at.Add(63*time.Minute), 0.98, 0.05)
	if err != nil || !ok || s.Order == nil || s.Order.Tag != incident {
		t.Fatalf("retried under the incident: %+v %v %v", s, ok, err)
	}
	if obs := observe(t, g, "broker:5", snap(64, nil)); obs.RetryExit {
		t.Error("once planned, not retried")
	}

	// A decision that no longer plans the sell ends it.
	g = gate(t, limits(), event.TradingModeDryRun)
	halt(t, g)
	stale(g)
	g.LapseExitSale()
	if obs := observe(t, g, "broker:2", snap(61, nil)); obs.RetryExit {
		t.Error("lapsed with the decision")
	}

	// The state that refused the exit ending ends it.
	g = gate(t, limits(), event.TradingModeDryRun)
	kill(t, g, "kill:1", true)
	stale(g)
	kill(t, g, "kill:2", false)
	if obs := observe(t, g, "broker:2", snap(61, nil)); obs.RetryExit {
		t.Error("lapsed when the kill switch was turned off")
	}
}

// TestANonPositiveSnapshotWithholdsTheSaleUntilAPositiveOne: the sale is
// withheld (non-positive-broker-values), the state is unchanged and no
// attempt is spent, so the next readable, positive, fresh snapshot sizes it.
func TestANonPositiveSnapshotWithholdsTheSaleUntilAPositiveOne(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	incident := halt(t, g).StateID
	deficit := boosted()
	deficit.NetLiquidation = -200
	observe(t, g, "broker:1", deficit)
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldNotPositive {
		t.Fatalf("withheld: %+v", s)
	}
	if g.State() != risklimit.StateHalted || g.Incident() != incident {
		t.Errorf("unchanged by the withhold: %s %s", g.State(), g.Incident())
	}
	positive := boosted()
	positive.AsOf = at.Add(time.Minute)
	observe(t, g, "broker:2", positive)
	s, ok = requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Order == nil || s.Order.Quantity != 54 || s.Order.Tag != incident {
		t.Fatalf("re-evaluated from the positive snapshot: %+v", s)
	}
}

// TestAnUrgentAlarmStillInForceRetriesAWithheldSale: a sale the urgent alarm
// fired, withheld because the latest snapshot reported a net liquidation
// that is not positive, is decided again on the next snapshot while the
// alarm is still urgent, though the alarm's level has not changed.
func TestAnUrgentAlarmStillInForceRetriesAWithheldSale(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", boosted())
	deficit := boosted()
	deficit.AsOf, deficit.NetLiquidation = at.Add(30*time.Minute), -200
	if obs := observe(t, g, "broker:30", deficit); !obs.Urgent {
		t.Fatalf("no reading for 30 minutes: %+v", obs.Alarm)
	}
	s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent)
	if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldNotPositive {
		t.Fatalf("withheld: %+v", s)
	}
	low := boosted()
	low.AsOf, low.ExcessLiquidity = at.Add(31*time.Minute), 1500
	obs := observe(t, g, "broker:31", low)
	if obs.Alarm != nil || !obs.Urgent {
		t.Fatalf("still urgent, no new alarm, the sale decided again: %+v", obs)
	}
	if s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent); !ok || s.Order == nil || s.Order.Quantity != 54 {
		t.Fatalf("re-evaluated: %+v", s)
	}
	later := boosted()
	later.AsOf, later.ExcessLiquidity = at.Add(32*time.Minute), 1500
	if obs := observe(t, g, "broker:32", later); obs.Urgent {
		t.Error("once planned, the alarm's sale is not decided again")
	}
}

// TestAnUrgentSaleIsRetriedFromASnapshotWithoutAMarginReading: a sale the
// urgent alarm fired, withheld because the snapshot's mark was zero, is
// decided again on a later snapshot that can size it though it carries no
// Excess Liquidity reading: without a reading the level stands, so the alarm
// is still urgent and what fired the sale is still in force (ADR 0019,
// amendment of 2026-10-17, reading 1).
func TestAnUrgentSaleIsRetriedFromASnapshotWithoutAMarginReading(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	unmarked := boosted()
	unmarked.ExcessLiquidity = 1500
	unmarked.Positions = []event.BrokerPosition{{InstrumentID: "SPY", Quantity: 147, Mark: 0, MarkSet: true}}
	if obs := observe(t, g, "broker:0", unmarked); !obs.Urgent {
		t.Fatalf("setup: a low reading is urgent: %+v", obs.Alarm)
	}
	s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent)
	if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldNotPositive {
		t.Fatalf("withheld from the zero mark: %+v", s)
	}
	for _, open := range []bool{false, true} {
		g := gate(t, limits(), event.TradingModeDryRun)
		observe(t, g, "broker:0", unmarked)
		requestSale(t, g, event.SaleTriggerMarginUrgent)
		marked := later(boosted(), 1)
		marked.MarketOpen = open
		marked.Unreadable, marked.ExcessLiquidity = []string{event.BrokerComponentExcessLiquidity}, 0
		obs := observe(t, g, "broker:1", marked)
		if obs.Alarm != nil || !obs.Urgent {
			t.Fatalf("market open %v: no reading, the alarm stays urgent and the sale is decided again: %+v", open, obs)
		}
		if s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent); !ok || s.Order == nil || s.Order.Quantity != 54 {
			t.Fatalf("market open %v: sent from the restored mark: %+v", open, s)
		}
	}
}

// TestTheSaleIsSizedNetOfEveryPendingSellTheGateKnows: the sale back to 98%
// nets every sell the gate counts pending against the broker snapshot, by the
// same rule as the broker-holding check, not only the sells that snapshot
// lists. Holding 147, V 8,530, mark 90: keep 93. Boost's exit of 54 is
// released; the next broker snapshot does not list it yet and turns the alarm
// urgent. The exit and a sale of 54 would sell 108 of 147, leaving 39, far
// below 98%: with the exit's 54 netted, nothing is left to sell.
func TestTheSaleIsSizedNetOfEveryPendingSellTheGateKnows(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", boosted())
	exit := order(event.OrderSideSell, 54, 147)
	exit.Planned.ClientOrderID = "tw-exit"
	released(t, check(t, g, exit)[0])
	urgent := later(boosted(), 1)
	urgent.ExcessLiquidity = 1500
	if !observe(t, g, "broker:2", urgent).Urgent {
		t.Fatal("setup: not urgent")
	}
	s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent)
	if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldNothingToSell {
		t.Fatalf("the released, unlisted exit already sells the excess: %+v", s)
	}
	// The sale is not an attempt, and a smaller holding sells only the rest.
	g = gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", boosted())
	small := order(event.OrderSideSell, 20, 147)
	small.Planned.ClientOrderID = "tw-small"
	released(t, check(t, g, small)[0])
	observe(t, g, "broker:2", urgent)
	s, ok = requestSale(t, g, event.SaleTriggerMarginUrgent)
	if !ok || s.Order == nil || s.Order.Quantity != 34 || s.Order.Sale.WorkingSells != 20 {
		t.Fatalf("54 to target less the 20 pending: %+v", s)
	}
}

// TestANonPositiveNetLiquidationIsAnUrgentReading: a readable net liquidation
// of zero or less, with Excess Liquidity readable, is a reading, and the most
// alarming one: below every threshold. It turns the alarm urgent at once,
// even with the market closed, and is not "no reading" waiting 30 minutes.
func TestANonPositiveNetLiquidationIsAnUrgentReading(t *testing.T) {
	for _, nl := range []float64{0, -200} {
		g := gate(t, limits(), event.TradingModeDryRun)
		s := broker(100)
		s.NetLiquidation, s.ExcessLiquidity, s.MarketOpen = nl, -500, false
		obs := observe(t, g, "broker:0", s)
		if !obs.Urgent || obs.Alarm == nil || obs.Alarm.Level != event.MarginAlarmUrgent || obs.Alarm.Cause != event.MarginAlarmCauseNonPositive {
			t.Fatalf("net liquidation %v: urgent at once: %+v", nl, obs.Alarm)
		}
		if !obs.Alarm.ReadingSet || obs.Alarm.NetLiquidation != nl || obs.Alarm.ExcessLiquidity != -500 || obs.Alarm.Ratio != 0 {
			t.Errorf("net liquidation %v: the reading is recorded, with no ratio: %+v", nl, obs.Alarm)
		}
		if !obs.Alarm.LastReadingSet || !obs.Alarm.LastReadingAt.Equal(at) {
			t.Errorf("net liquidation %v: it is the last reading: %+v", nl, obs.Alarm)
		}
	}
}

// TestTheStaleAlertIsOncePerEpisode: one urgent alert per stale episode for
// the account, carried by the episode's first stale-broker-snapshot refusal
// or withhold. The episode ends at the first fresh broker snapshot journalled
// or the first gate check whose latest snapshot is fresh, so a later outage
// alerts again, even on the same snapshot.
func TestTheStaleAlertIsOncePerEpisode(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	// Taken five minutes after the first check: stale (skew) until then.
	ahead := broker(100)
	ahead.AsOf = at.Add(5 * time.Minute)
	if _, err := g.ObserveBroker("broker:1", ahead); err != nil {
		t.Fatal(err)
	}
	checkAt := func(id string, minutes int) risklimit.Outcome {
		t.Helper()
		sell := order(event.OrderSideSell, 1, 100)
		sell.Planned.ClientOrderID = id
		book := bookOf(sell)
		book.At = at.Add(time.Duration(minutes) * time.Minute)
		out, err := g.Check(book, []risklimit.Order{sell})
		if err != nil {
			t.Fatal(err)
		}
		return out[0]
	}
	if o := checkAt("tw-1", 0); o.Refused == nil || !o.Refused.Alert {
		t.Fatalf("the first stale refusal opens the episode with the alert: %+v", o)
	}
	if !g.StaleEpisodeOpen() {
		t.Error("the episode is open")
	}
	halt(t, g)
	s, ok, err := g.Sale(event.SaleTriggerExit, "SPY", at.Add(time.Minute), 0.98, 0.05)
	if err != nil || !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldStaleBrokerSnapshot || s.Withheld.Alert {
		t.Fatalf("a stale withhold in the open episode raises no second alert: %+v %v %v", s, ok, err)
	}
	if err := s.Withheld.Validate(); err != nil {
		t.Error(err)
	}

	// A fresh gate check ends the episode; the next stale one opens another.
	g = gate(t, limits(), event.TradingModeDryRun)
	if _, err := g.ObserveBroker("broker:1", ahead); err != nil {
		t.Fatal(err)
	}
	if o := checkAt("tw-1", 0); o.Refused == nil || !o.Refused.Alert {
		t.Fatalf("opened: %+v", o)
	}
	if o := checkAt("tw-2", 10); o.Released == nil {
		t.Fatalf("fresh at ten minutes: %+v", o)
	}
	if g.StaleEpisodeOpen() {
		t.Error("a fresh check ends the episode")
	}
	if o := checkAt("tw-3", 50); o.Refused == nil || !o.Refused.Alert {
		t.Fatalf("a later outage on the same snapshot alerts again: %+v", o)
	}
	if o := checkAt("tw-4", 51); o.Refused == nil || o.Refused.Alert {
		t.Fatalf("once per episode: %+v", o)
	}
	// A fresh broker snapshot journalled ends it too.
	next := broker(100)
	next.AsOf = at.Add(52 * time.Minute)
	observe(t, g, "broker:2", next)
	if g.StaleEpisodeOpen() {
		t.Error("a fresh journalled snapshot ends the episode")
	}
	halt(t, g)
	s, ok, err = g.Sale(event.SaleTriggerExit, "SPY", at.Add(90*time.Minute), 0.98, 0.05)
	if err != nil || !ok || s.Withheld == nil || !s.Withheld.Alert {
		t.Fatalf("a stale withhold can open the episode: %+v %v %v", s, ok, err)
	}

	// The episode's state survives a restart, so a restart does not alert
	// again within it.
	r := gate(t, limits(), event.TradingModeDryRun)
	if _, err := r.ObserveBroker("broker:1", ahead); err != nil {
		t.Fatal(err)
	}
	r.RestoreStaleEpisode(true)
	sell := order(event.OrderSideSell, 1, 100)
	if out, err := r.Check(bookOf(sell), []risklimit.Order{sell}); err != nil || out[0].Refused == nil || out[0].Refused.Alert {
		t.Fatalf("a restored open episode has spent its alert: %+v %v", out, err)
	}
	q := gate(t, limits(), event.TradingModeDryRun)
	q.RestoreStaleEpisode(true)
	if !q.StaleEpisodeOpen() {
		t.Error("restored open")
	}
	q.RestoreStaleEpisode(false)
	if q.StaleEpisodeOpen() {
		t.Error("restored closed")
	}
}

// TestAWithheldSaleThatLapsesIsJournalledLapsed: when what fired a sale
// withheld from a snapshot that could not size it is no longer in force,
// the gate returns one risk.sale.withheld with reason lapsed, the attempt
// unspent: on the exit's decision no longer planning the sell, on the
// account no longer refusing the exit, and on the urgent alarm clearing.
func TestAWithheldSaleThatLapsesIsJournalledLapsed(t *testing.T) {
	staleExit := func(g *risklimit.Gate) event.SaleWithheldPayload {
		t.Helper()
		observe(t, g, "broker:1", boosted())
		s, ok, err := g.Sale(event.SaleTriggerExit, "SPY", at.Add(time.Hour), 0.98, 0.05)
		if err != nil || !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldStaleBrokerSnapshot {
			t.Fatalf("setup: %+v %v %v", s, ok, err)
		}
		return *s.Withheld
	}
	lapsedFrom := func(w event.SaleWithheldPayload, got *event.SaleWithheldPayload, why string) {
		t.Helper()
		if got == nil {
			t.Fatalf("%s: no lapse", why)
		}
		if got.Reason != event.SaleWithheldLapsed || got.Tag != w.Tag || got.ClientOrderID != w.ClientOrderID || got.Trigger != w.Trigger || got.Kind != w.Kind || got.Attempted() {
			t.Errorf("%s: %+v from %+v", why, got, w)
		}
		if err := got.Validate(); err != nil {
			t.Errorf("%s: %v", why, err)
		}
	}
	g := gate(t, limits(), event.TradingModeDryRun)
	halt(t, g)
	w := staleExit(g)
	lapsedFrom(w, g.LapseExitSale(), "the decision no longer plans the sell")
	if again := g.LapseExitSale(); again != nil {
		t.Errorf("one lapse: %+v", again)
	}

	g = gate(t, limits(), event.TradingModeDryRun)
	kill(t, g, "kill:1", true)
	w = staleExit(g)
	kill(t, g, "kill:2", false)
	obs := observe(t, g, "broker:2", later(boosted(), 61))
	if len(obs.Lapsed) != 1 {
		t.Fatalf("the kill switch released: %+v", obs)
	}
	lapsedFrom(w, &obs.Lapsed[0], "the exit is no longer refused")

	// Planned on the retry: nothing lapses.
	g = gate(t, limits(), event.TradingModeDryRun)
	halt(t, g)
	staleExit(g)
	if obs := observe(t, g, "broker:2", later(boosted(), 61)); !obs.RetryExit {
		t.Fatal("retried")
	}
	if s, ok, _ := g.Sale(event.SaleTriggerExit, "SPY", at.Add(61*time.Minute), 0.98, 0.05); !ok || s.Order == nil {
		t.Fatalf("planned: %+v", s)
	}
	if l := g.LapseExitSale(); l != nil {
		t.Errorf("a planned sale never lapses: %+v", l)
	}

	// The urgent alarm clearing lapses its withheld sale.
	g = gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", boosted())
	urgent := later(boosted(), 1)
	urgent.ExcessLiquidity = 1500
	urgent.Positions[0].Mark = 0
	if !observe(t, g, "broker:1", urgent).Urgent {
		t.Fatal("setup: not urgent")
	}
	s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent)
	if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldNotPositive {
		t.Fatalf("setup: %+v", s)
	}
	obs = observe(t, g, "broker:2", later(boosted(), 2))
	if obs.Alarm == nil || obs.Alarm.Level != event.MarginAlarmClear || len(obs.Lapsed) != 1 {
		t.Fatalf("cleared: %+v", obs)
	}
	lapsedFrom(*s.Withheld, &obs.Lapsed[0], "the alarm cleared")
}

// TestASaleWithheldUnderOneTriggerIsDisarmedWhenTheOtherPlansIt: Halted, the
// exit and the urgent alarm fire the same sale, under the incident's tag and
// one client order ID. Withheld under one trigger and planned under the
// other, it is decided: neither trigger retries it, and nothing journals it
// lapsed, since a lapse says the sale was not decided again.
func TestASaleWithheldUnderOneTriggerIsDisarmedWhenTheOtherPlansIt(t *testing.T) {
	urgentAt := func(minutes int, mark float64) event.BrokerSnapshotPayload {
		s := later(boosted(), minutes)
		s.ExcessLiquidity, s.Positions[0].Mark = 1500, mark
		return s
	}

	// Withheld under the exit, planned under the alarm.
	g := gate(t, limits(), event.TradingModeDryRun)
	incident := halt(t, g).StateID
	observe(t, g, "broker:1", boosted())
	if s, ok, err := g.Sale(event.SaleTriggerExit, "SPY", at.Add(time.Hour), 0.98, 0.05); err != nil || !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldStaleBrokerSnapshot {
		t.Fatalf("setup: %+v %v %v", s, ok, err)
	}
	if !observe(t, g, "broker:2", urgentAt(61, 90)).Urgent {
		t.Fatal("setup: not urgent")
	}
	s, ok, err := g.Sale(event.SaleTriggerMarginUrgent, "SPY", at.Add(61*time.Minute), 0.98, 0.05)
	if err != nil || !ok || s.Order == nil || s.Order.Tag != incident {
		t.Fatalf("planned under the alarm: %+v %v %v", s, ok, err)
	}
	if obs := observe(t, g, "broker:3", later(boosted(), 62)); obs.RetryExit || len(obs.Lapsed) != 0 {
		t.Errorf("the planned sale is neither retried for the exit nor lapsed: %+v", obs)
	}
	if l := g.LapseExitSale(); l != nil {
		t.Errorf("a sale planned under the alarm never lapses for the exit: %+v", l)
	}

	// Withheld under the alarm, planned under the exit.
	g = gate(t, limits(), event.TradingModeDryRun)
	incident = halt(t, g).StateID
	observe(t, g, "broker:0", boosted())
	if !observe(t, g, "broker:1", urgentAt(1, 0)).Urgent {
		t.Fatal("setup: not urgent")
	}
	if s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent); !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldNotPositive {
		t.Fatalf("setup: %+v", s)
	}
	observe(t, g, "broker:2", urgentAt(2, 90))
	if s, ok := requestSale(t, g, event.SaleTriggerExit); !ok || s.Order == nil || s.Order.Tag != incident {
		t.Fatalf("planned under the exit: %+v", s)
	}
	if obs := observe(t, g, "broker:3", later(boosted(), 3)); obs.Urgent || len(obs.Lapsed) != 0 {
		t.Errorf("the planned sale is neither retried for the alarm nor lapsed: %+v", obs)
	}
}

// TestASaleWithheldUnderBothTriggersLapsesOnce: with the kill switch engaged
// the exit and the urgent alarm fire the same sale, both withheld stale.
// One snapshot that ends both (the switch released, the alarm clear) lapses
// the sale once: one risk.sale.withheld per sale, never two records of one.
func TestASaleWithheldUnderBothTriggersLapsesOnce(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	urgent := boosted()
	urgent.ExcessLiquidity = 1500
	if !observe(t, g, "broker:1", urgent).Urgent {
		t.Fatal("setup: not urgent")
	}
	kill(t, g, "kill:1", true)
	var client string
	for _, trigger := range []string{event.SaleTriggerExit, event.SaleTriggerMarginUrgent} {
		s, ok, err := g.Sale(trigger, "SPY", at.Add(time.Hour), 0.98, 0.05)
		if err != nil || !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldStaleBrokerSnapshot {
			t.Fatalf("setup %s: %+v %v %v", trigger, s, ok, err)
		}
		if client != "" && s.Withheld.ClientOrderID != client {
			t.Fatalf("setup: one sale under both triggers: %s and %s", client, s.Withheld.ClientOrderID)
		}
		client = s.Withheld.ClientOrderID
	}
	kill(t, g, "kill:2", false)
	obs := observe(t, g, "broker:2", later(boosted(), 61))
	if len(obs.Lapsed) != 1 || obs.Lapsed[0].ClientOrderID != client {
		t.Fatalf("one lapse for the one sale: %+v", obs.Lapsed)
	}
	if l := g.LapseExitSale(); l != nil {
		t.Errorf("already lapsed: %+v", l)
	}
}

// TestAPostCloseSnapshotsAlarmIsOnIBKRsOwnReading: a broker snapshot as of
// the close values its net liquidation at the official close, the basis of
// the sale back to 98%; the margin alarm divides IBKR's Excess Liquidity at
// the read by IBKR's net liquidation at the same read, so each rule has one
// price basis (ADR 0019, amended 2026-10-18).
func TestAPostCloseSnapshotsAlarmIsOnIBKRsOwnReading(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	s := broker(14700)
	s.MarketOpen = false
	s.ReadAt, s.AsOfClose = s.AsOf.Add(70*time.Minute), true
	// 30% of the close's 10000 would warn; it is 60% of IBKR's 5000 at the read.
	s.ExcessLiquidity, s.ReadNetLiquidation = 3000, 5000
	if obs := observe(t, g, "broker:1", s); obs.Alarm != nil {
		t.Fatalf("alarm %+v: the ratio was taken on the close's net liquidation", obs.Alarm)
	}
	later := s
	later.AsOf, later.ReadAt = s.AsOf.Add(24*time.Hour), s.ReadAt.Add(24*time.Hour)
	later.ExcessLiquidity = 1500 // 15% of IBKR's 10000 at the read below: urgent
	later.ReadNetLiquidation = 10000
	later.NetLiquidation = 3000 // 50% of the close's: clear on the wrong basis
	obs := observe(t, g, "broker:2", later)
	if obs.Alarm == nil || obs.Alarm.Level != event.MarginAlarmUrgent || obs.Alarm.NetLiquidation != 10000 {
		t.Fatalf("alarm %+v, want urgent on IBKR's net liquidation at the read", obs.Alarm)
	}
}

// TestAPostCloseSnapshotWithoutIBKRsNetLiquidationNeverAlarms: a snapshot
// as of the close that leaves out IBKR's net liquidation at the read is
// refused, so the margin alarm never divides by an absent figure and never
// fires the sale back to 98% for it (ADR 0019, "An unavailable balance is
// not zero").
func TestAPostCloseSnapshotWithoutIBKRsNetLiquidationNeverAlarms(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	s := broker(14700)
	s.MarketOpen = false
	s.ReadAt, s.AsOfClose = s.AsOf.Add(70*time.Minute), true
	if obs, err := g.ObserveBroker("broker:1", s); err == nil || obs.Alarm != nil || obs.Urgent {
		t.Fatalf("observation %+v, err %v: want the snapshot refused with no alarm", obs, err)
	}
}

// retireUnsent ends the released sale p as the engine does when it reads
// its retirement as never sent, a synthetic cancel with nothing filled, and
// tells the gate (RetireSale).
func retireUnsent(t *testing.T, g *risklimit.Gate, p *event.OrderPlannedPayload) bool {
	t.Helper()
	end := event.LimitOrderLifecyclePayload{AccountID: p.AccountID, ClientOrderID: p.ClientOrderID, InstrumentID: p.InstrumentID, Side: p.Side,
		Status: event.OrderLifecycleStatusCanceled, Quantity: p.Quantity, LimitPrice: p.LimitPrice, OccurredAt: now(g), Synthetic: true, Message: "retired unsent"}
	if err := g.ObserveLifecycle(end); err != nil {
		t.Fatal(err)
	}
	_, _, ok := g.RetireSale(p.ClientOrderID)
	return ok
}

// TestARetiredSaleSpendsNoAttempt: a sale back to 98% retired as never sent
// spent nothing, so it is attempted again under its own rule at the next
// readable broker snapshot while what fired it is in force, for the same
// shares and under a client order ID of its own; once what fired it is no
// longer in force, nothing is retried and nothing lapses, since nothing was
// withheld (ADR 0019, amended 2026-10-17, readings 1 and 4, as the owner's
// decision of 2026-10-22 reads them). Only a sale this gate released is one.
func TestARetiredSaleSpendsNoAttempt(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	kill(t, g, "kill:1", true)
	observe(t, g, "broker:0", boosted())
	refusedFor(t, check(t, g, order(event.OrderSideSell, 54, 147))[0], event.RefusedKillSwitch)
	_, _, sell := g.RetireSale("tw-sell")
	_, _, nothing := g.RetireSale("tw-nothing")
	if sell || nothing {
		t.Error("an order that is not a sale this gate released was read as a retired sale")
	}
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Order == nil {
		t.Fatalf("setup: the exit's sale: %+v", s)
	}
	first := s.Order
	released(t, check(t, g, saleOrder(first))[0])
	if !retireUnsent(t, g, first) {
		t.Fatal("the released sale was not read as a retired sale")
	}
	next := boosted()
	next.AsOf = at.Add(time.Minute)
	if obs := observe(t, g, "broker:1", next); !obs.RetryExit {
		t.Fatalf("the next snapshot does not attempt the retired sale again: %+v", obs)
	}
	s, ok = requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Order == nil || s.Order.Quantity != first.Quantity || s.Order.Tag != first.Tag {
		t.Fatalf("second attempt %+v, want %d shares under %s", s, first.Quantity, first.Tag)
	}
	if want := orderplan.SaleAttemptClientOrderID(first.Tag, "SPY", 1); s.Order.ClientOrderID != want || want == first.ClientOrderID {
		t.Errorf("second attempt %s, want %s, an ID of its own", s.Order.ClientOrderID, want)
	}
	second := s.Order
	released(t, check(t, g, saleOrder(second))[0])
	kill(t, g, "kill:2", false)
	if !retireUnsent(t, g, second) {
		t.Fatal("the second attempt was not read as a retired sale")
	}
	later := boosted()
	later.AsOf = at.Add(2 * time.Minute)
	if obs := observe(t, g, "broker:2", later); obs.RetryExit || len(obs.Lapsed) != 0 {
		t.Errorf("with the exit no longer refused: %+v, want no retry and nothing lapsed", obs)
	}

	// Armed while the exit is refused, then the switch released: the retry
	// ends, and nothing lapses, since nothing was withheld.
	g = gate(t, limits(), event.TradingModeDryRun)
	kill(t, g, "kill:1", true)
	observe(t, g, "broker:0", boosted())
	refusedFor(t, check(t, g, order(event.OrderSideSell, 54, 147))[0], event.RefusedKillSwitch)
	s, _ = requestSale(t, g, event.SaleTriggerExit)
	released(t, check(t, g, saleOrder(s.Order))[0])
	retireUnsent(t, g, s.Order)
	kill(t, g, "kill:2", false)
	if obs := observe(t, g, "broker:1", next); obs.RetryExit || len(obs.Lapsed) != 0 {
		t.Errorf("the switch released after the retirement: %+v, want no retry and nothing lapsed", obs)
	}
}

// TestARetiredUrgentSaleIsAttemptedAgainWhileTheAlarmIsUrgent: the urgent
// alarm's sale, retired as never sent, is attempted again at the next
// snapshot while the alarm is still urgent; retired once the alarm has
// cleared, it is not (ADR 0019, amended 2026-10-17, readings 1 and 4, as
// the owner's decision of 2026-10-22 reads them).
func TestARetiredUrgentSaleIsAttemptedAgainWhileTheAlarmIsUrgent(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", boosted())
	low := func(minutes int) event.BrokerSnapshotPayload {
		s := boosted()
		s.AsOf, s.ExcessLiquidity = at.Add(time.Duration(minutes)*time.Minute), 1500
		return s
	}
	if obs := observe(t, g, "broker:1", low(1)); !obs.Urgent {
		t.Fatalf("setup: not urgent: %+v", obs.Alarm)
	}
	s, _ := requestSale(t, g, event.SaleTriggerMarginUrgent)
	if s.Order == nil {
		t.Fatalf("setup: the urgent sale: %+v", s)
	}
	released(t, check(t, g, saleOrder(s.Order))[0])
	retireUnsent(t, g, s.Order)
	if obs := observe(t, g, "broker:2", low(2)); !obs.Urgent {
		t.Fatalf("the alarm still urgent, the retired sale is not attempted again: %+v", obs)
	}
	again, _ := requestSale(t, g, event.SaleTriggerMarginUrgent)
	if again.Order == nil || again.Order.ClientOrderID == s.Order.ClientOrderID {
		t.Fatalf("second attempt %+v, want an order with an ID of its own", again)
	}
	released(t, check(t, g, saleOrder(again.Order))[0])
	calm := boosted()
	calm.AsOf = at.Add(3 * time.Minute)
	observe(t, g, "broker:3", calm)
	retireUnsent(t, g, again.Order)
	calm.AsOf = at.Add(4 * time.Minute)
	if obs := observe(t, g, "broker:4", calm); obs.Urgent {
		t.Error("retired after the alarm cleared, the sale was attempted again")
	}
}

// TestARetiredUrgentSaleIsAttemptedAgainWhateverItsTag: the urgent alarm's
// sale fired while the account is Halted, Degraded on the instrument or
// under the kill switch carries the incident's or the engagement's tag, not
// the alarm's; retired as never sent while the alarm stays urgent, it is
// attempted again at the next snapshot all the same, since what fired it is
// still in force (ADR 0019, amended 2026-10-17, readings 1 and 4, as the
// owner's decision of 2026-10-22 reads them).
func TestARetiredUrgentSaleIsAttemptedAgainWhateverItsTag(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, g *risklimit.Gate){
		"halted":          func(t *testing.T, g *risklimit.Gate) { halt(t, g) },
		"degraded on SPY": func(t *testing.T, g *risklimit.Gate) { degrade(t, g) },
		"kill switch on":  func(t *testing.T, g *risklimit.Gate) { kill(t, g, "kill:1", true) },
	} {
		t.Run(name, func(t *testing.T) {
			g := gate(t, limits(), event.TradingModeDryRun)
			observe(t, g, "broker:0", boosted())
			setup(t, g)
			low := func(minutes int) event.BrokerSnapshotPayload {
				s := boosted()
				s.AsOf, s.ExcessLiquidity = at.Add(time.Duration(minutes)*time.Minute), 1500
				return s
			}
			if obs := observe(t, g, "broker:1", low(1)); !obs.Urgent {
				t.Fatalf("setup: not urgent: %+v", obs.Alarm)
			}
			s, _ := requestSale(t, g, event.SaleTriggerMarginUrgent)
			if s.Order == nil || s.Order.Sale.Kind != event.SaleKindIncident {
				t.Fatalf("setup: the urgent sale under the incident's or engagement's tag: %+v", s)
			}
			released(t, check(t, g, saleOrder(s.Order))[0])
			retireUnsent(t, g, s.Order)
			if obs := observe(t, g, "broker:2", low(2)); !obs.Urgent {
				t.Fatalf("the alarm still urgent, the retired sale under %s is not attempted again: %+v", s.Order.Tag, obs)
			}
			again, _ := requestSale(t, g, event.SaleTriggerMarginUrgent)
			if again.Order == nil || again.Order.ClientOrderID == s.Order.ClientOrderID || again.Order.Tag != s.Order.Tag {
				t.Errorf("second attempt %+v, want an order under %s with an ID of its own", again, s.Order.Tag)
			}
		})
	}
}

// TestARestoredRetiredSaleGivesTheNextAttemptAnIDOfItsOwn: the attempts an
// earlier run retired as never sent, restored from the owner's approval or
// from a recovered decision, are counted before the next attempt, so its
// client order ID is never a retired order's (ADR 0026, point 2, "Order
// identity"). A restore that names no tag, no instrument, an attempt below
// the first, or fewer than none retired is refused.
func TestARestoredRetiredSaleGivesTheNextAttemptAnIDOfItsOwn(t *testing.T) {
	for name, restore := range map[string]func(t *testing.T, g *risklimit.Gate, incident string){
		"from the approval": func(t *testing.T, g *risklimit.Gate, incident string) {
			if err := g.RestoreSaleAttempt(incident, false, 1); err != nil {
				t.Fatal(err)
			}
		},
		"from a recovered decision": func(t *testing.T, g *risklimit.Gate, incident string) {
			if err := g.RestoreRetiredSale(incident, "SPY", 1); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := gate(t, limits(), event.TradingModeDryRun)
			const incident = "engine-state:joint:1"
			restore(t, g, incident)
			if err := g.RestoreIncidentState(incident, event.EngineStateHalted, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			observe(t, g, "broker:0", boosted())
			s, ok := requestSale(t, g, event.SaleTriggerExit)
			if want := orderplan.SaleAttemptClientOrderID(incident, "SPY", 1); !ok || s.Order == nil || s.Order.ClientOrderID != want {
				t.Fatalf("the sale %+v, want the second attempt's ID %s", s, want)
			}
		})
	}
	g := gate(t, limits(), event.TradingModeDryRun)
	for _, c := range []struct {
		tag, instrument string
		attempt         int
	}{{"", "SPY", 1}, {"kill:1", "", 1}, {"kill:1", "SPY", 0}} {
		if err := g.RestoreRetiredSale(c.tag, c.instrument, c.attempt); err == nil {
			t.Errorf("a retired sale restored as %+v", c)
		}
	}
	if err := g.RestoreSaleAttempt("engine-state:joint:1", false, -1); err == nil {
		t.Error("fewer than none retired was restored")
	}
}

// TestARunsOwnLiveSaleIsHeldAsItsOwnAfterARestart: the incident's sale this
// run released is reported as its own live sale only while it is still
// live, not once the venue ended it, and a gate restored from it holds it as this run's own attempt,
// never one an earlier run spent: it is not attempted again while it
// stands, and its retirement as never sent frees it for an attempt under
// the next client order ID (ADR 0019, amended 2026-10-15 and 2026-10-17,
// reading 4; ADR 0026, point 2, "Order identity", and point 5). A restore
// that does not fit is refused (fail closed, AGENTS.md).
func TestARunsOwnLiveSaleIsHeldAsItsOwnAfterARestart(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", boosted())
	halt(t, g)
	incident := g.Incident()
	if _, ok := g.OwnLiveSale(incident, "SPY"); ok {
		t.Error("a sale not yet attempted is reported live")
	}
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Order == nil {
		t.Fatalf("setup: the incident's sale: %+v", s)
	}
	if _, ok := g.OwnLiveSale(incident, "SPY"); ok {
		t.Error("a sale planned and not yet released is reported live")
	}
	released(t, check(t, g, saleOrder(s.Order))[0])
	live, ok := g.OwnLiveSale(incident, "SPY")
	if !ok || live.Order.ClientOrderID != s.Order.ClientOrderID || live.Order.Sale.Trigger != event.SaleTriggerExit || live.Attempt != 1 {
		t.Fatalf("the released sale is reported as %+v %v, want %s, fired by the exit", live, ok, s.Order.ClientOrderID)
	}
	if _, ok := g.OwnLiveSale("kill:1", "SPY"); ok {
		t.Error("a tag with no attempt reports a live sale")
	}
	ended := gate(t, limits(), event.TradingModeDryRun)
	observe(t, ended, "broker:0", boosted())
	halt(t, ended)
	fs, _ := requestSale(t, ended, event.SaleTriggerExit)
	released(t, check(t, ended, saleOrder(fs.Order))[0])
	if err := ended.ObserveLifecycle(event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: fs.Order.ClientOrderID, OrderID: "ib-1", InstrumentID: "SPY",
		Side: event.OrderSideSell, Status: event.OrderLifecycleStatusCanceled, Quantity: fs.Order.Quantity, LimitPrice: fs.Order.LimitPrice, OccurredAt: at.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, ok := ended.OwnLiveSale(ended.Incident(), "SPY"); ok {
		t.Error("a sale the venue ended is reported live")
	}

	o := event.OrderReleasedPayload{AccountID: "joint", Tag: incident, ClientOrderID: live.Order.ClientOrderID, InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: live.Order.Quantity, LimitPrice: live.Order.LimitPrice}
	restoredAs := func(attempted bool) *risklimit.Gate {
		r := gate(t, limits(), event.TradingModeDryRun)
		if err := r.RestoreSaleAttempt(incident, attempted, 0); err != nil {
			t.Fatal(err)
		}
		if err := r.RestoreIncidentState(incident, event.EngineStateHalted, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		return r
	}
	for name, bad := range map[string]func(*event.OrderReleasedPayload, *string){
		"another tag":          func(p *event.OrderReleasedPayload, _ *string) { p.Tag = "kill:1" },
		"a buy":                func(p *event.OrderReleasedPayload, _ *string) { p.Side = event.OrderSideBuy },
		"another trigger":      func(_ *event.OrderReleasedPayload, tr *string) { *tr = "manual" },
		"another attempt's ID": func(p *event.OrderReleasedPayload, _ *string) { p.ClientOrderID = "tw-other" },
		"another account":      func(p *event.OrderReleasedPayload, _ *string) { p.AccountID = "ira" },
	} {
		p, trigger := o, event.SaleTriggerExit
		bad(&p, &trigger)
		if err := restoredAs(false).RestoreOwnSale(p, trigger, 1, nil, ""); err == nil {
			t.Errorf("a restored own sale under %s was read", name)
		}
	}
	if err := restoredAs(true).RestoreOwnSale(o, event.SaleTriggerExit, 1, nil, ""); err == nil {
		t.Error("an own sale was restored under an attempt an earlier run spent")
	}
	r := restoredAs(false)
	if err := r.RestoreOwnSale(o, event.SaleTriggerExit, 1, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := r.RestoreOwnSale(o, event.SaleTriggerExit, 1, nil, ""); err == nil {
		t.Error("an own sale was restored twice")
	}
	if got, ok := r.OwnLiveSale(incident, "SPY"); !ok || got.Order.ClientOrderID != live.Order.ClientOrderID {
		t.Errorf("the restored gate reports its own live sale as %+v %v", got, ok)
	}
	observe(t, r, "broker:1", boosted())
	if s, ok := requestSale(t, r, event.SaleTriggerExit); ok || s.Order != nil {
		t.Fatalf("the restored gate attempted the standing sale again: %+v", s)
	}
	restoredPlan := live.Order
	if !retireUnsent(t, r, &restoredPlan) {
		t.Fatal("the restored own sale's retirement was not read as a retired sale")
	}
	next := boosted()
	next.AsOf = at.Add(time.Minute)
	observe(t, r, "broker:2", next)
	again, ok := requestSale(t, r, event.SaleTriggerExit)
	if want := orderplan.SaleAttemptClientOrderID(incident, "SPY", 1); !ok || again.Order == nil || again.Order.ClientOrderID != want {
		t.Fatalf("after the retirement the sale is %+v, want it attempted again under %s", again, want)
	}
}

// TestARunsOwnLiveSaleAVenueNamedIsRestoredWithItsExecutions: the
// incident's sale this run released is its own live sale until it ends or
// fills in full, whether or not a venue has named it and whether or not part
// of it has filled, reported with the attempt it is, its venue order ID and
// its executions so far. A gate restored from it holds it released, with
// those executions, so it sells no more than is left: an execution sent
// again changes nothing, the rest of the sale is read, one past its shares
// is refused, and it is not attempted again while it works (ADR 0019,
// "Explained means", and amended 2026-10-15; ADR 0026, point 2, "Order
// identity", and point 5: recovered, never recomputed). A restore under
// another attempt is refused (fail closed, AGENTS.md).
func TestARunsOwnLiveSaleAVenueNamedIsRestoredWithItsExecutions(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", boosted())
	halt(t, g)
	incident := g.Incident()
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Order == nil || s.Order.Quantity < 2 {
		t.Fatalf("setup: the incident's sale: %+v", s)
	}
	released(t, check(t, g, saleOrder(s.Order))[0])
	sale := *s.Order
	fill := func(id string, shares int64, after time.Duration) event.TargetWeightFillPayload {
		return event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: sale.ClientOrderID, FillID: id, InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: shares, Price: sale.LimitPrice, FilledAt: at.Add(after)}
	}
	if err := g.ObserveLifecycle(event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: sale.ClientOrderID, OrderID: "ib-1", InstrumentID: "SPY",
		Side: event.OrderSideSell, Status: event.OrderLifecycleStatusSubmitted, Quantity: sale.Quantity, LimitPrice: sale.LimitPrice, OccurredAt: at.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if live, ok := g.OwnLiveSale(incident, "SPY"); !ok || live.Order.ClientOrderID != sale.ClientOrderID || live.Attempt != 1 || live.VenueOrderID != "ib-1" || len(live.Fills) != 0 {
		t.Fatalf("the acknowledged sale is reported as %+v %v, want it live, attempt 1, under venue order ib-1, nothing filled", live, ok)
	}
	part := fill("exec-1", 1, 2*time.Minute)
	if err := g.ObserveFill(part); err != nil {
		t.Fatal(err)
	}
	live, ok := g.OwnLiveSale(incident, "SPY")
	if !ok || !slices.Equal(live.Fills, []event.TargetWeightFillPayload{part}) {
		t.Fatalf("the part-filled sale is reported as %+v %v, want it live with its one execution", live, ok)
	}

	o := event.OrderReleasedPayload{AccountID: "joint", Tag: incident, ClientOrderID: sale.ClientOrderID, InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: sale.Quantity, LimitPrice: sale.LimitPrice}
	restored := func() *risklimit.Gate {
		r := gate(t, limits(), event.TradingModeDryRun)
		if err := r.RestoreSaleAttempt(incident, false, 0); err != nil {
			t.Fatal(err)
		}
		if err := r.RestoreIncidentState(incident, event.EngineStateHalted, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := restored().RestoreOwnSale(o, event.SaleTriggerExit, 2, live.Fills, live.VenueOrderID); err == nil {
		t.Error("the first attempt's sale was restored as the second attempt")
	}
	// A decision recorded at version 7 states no attempt; the client order
	// ID alone is checked.
	if err := restored().RestoreOwnSale(o, event.SaleTriggerExit, 0, nil, ""); err != nil {
		t.Errorf("a sale recorded with no attempt was refused: %v", err)
	}
	r := restored()
	if err := r.RestoreOwnSale(o, event.SaleTriggerExit, live.Attempt, live.Fills, live.VenueOrderID); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.OwnLiveSale(incident, "SPY"); !ok || got.Order.ClientOrderID != sale.ClientOrderID || got.Attempt != 1 || got.VenueOrderID != "ib-1" ||
		!slices.Equal(got.Fills, live.Fills) || got.Order.Sale.Trigger != event.SaleTriggerExit {
		t.Errorf("the restored gate reports its own live sale as %+v %v, want the full gate's %+v", got, ok, live)
	}
	if got, want := r.PendingSells("SPY"), sale.Quantity-1; got != want {
		t.Errorf("the restored gate counts %d shares still being sold, want %d: the released shares less the one filled", got, want)
	}
	if err := r.ObserveFill(part); err != nil || r.Filled(sale.ClientOrderID) != 1 {
		t.Errorf("the execution sent again was read as %v with %d filled, want a redelivery leaving 1", err, r.Filled(sale.ClientOrderID))
	}
	observe(t, r, "broker:1", boosted())
	if s, ok := requestSale(t, r, event.SaleTriggerExit); ok || s.Order != nil {
		t.Fatalf("the restored gate attempted the working sale again: %+v", s)
	}
	if err := r.ObserveFill(fill("exec-2", sale.Quantity-1, 3*time.Minute)); err != nil {
		t.Fatalf("the rest of the restored sale was refused: %v", err)
	}
	if _, ok := r.OwnLiveSale(incident, "SPY"); ok {
		t.Error("a sale filled in full is reported live")
	}
	if err := r.ObserveFill(fill("exec-3", 1, 4*time.Minute)); err == nil {
		t.Error("an execution past the restored sale's shares was read")
	}
}

// TestARunsOwnEndedSaleIsRestoredAndReadsALateFill: the run's own sale,
// acknowledged under venue order ib-1, executes one share and is canceled;
// the gate reports it ended, canceled, at the cancel's second, with its one
// execution. A gate restored from that record reads the venue's later
// reports on it as the full gate does: an execution after the cancel counts
// once (ADR 0022), the same execution sent again is a redelivery (ADR 0019,
// "Explained means"), a further cancel is read, and an execution past the
// released shares is refused with the full gate's words. The pending count
// is the full gate's throughout, and the sale is never attempted again.
func TestARunsOwnEndedSaleIsRestoredAndReadsALateFill(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", boosted())
	halt(t, g)
	incident := g.Incident()
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Order == nil || s.Order.Quantity < 3 {
		t.Fatalf("setup: the incident's sale: %+v", s)
	}
	released(t, check(t, g, saleOrder(s.Order))[0])
	sale := *s.Order
	fill := func(id string, shares int64, after time.Duration) event.TargetWeightFillPayload {
		return event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: sale.ClientOrderID, FillID: id, InstrumentID: "SPY",
			Side: event.OrderSideSell, Quantity: shares, Price: sale.LimitPrice, Commission: 1, FilledAt: at.Add(after)}
	}
	lifecycle := func(status string, after time.Duration) event.LimitOrderLifecyclePayload {
		return event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: sale.ClientOrderID, OrderID: "ib-1", InstrumentID: "SPY",
			Side: event.OrderSideSell, Status: status, Quantity: sale.Quantity, LimitPrice: sale.LimitPrice, OccurredAt: at.Add(after)}
	}
	for _, err := range []error{
		g.ObserveLifecycle(lifecycle(event.OrderLifecycleStatusSubmitted, time.Minute)),
		g.ObserveFill(fill("exec-1", 1, 2*time.Minute)),
		g.ObserveLifecycle(lifecycle(event.OrderLifecycleStatusCanceled, 3*time.Minute+500*time.Millisecond)),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, live := g.OwnLiveSale(incident, "SPY"); live {
		t.Fatal("a canceled sale is reported live")
	}
	ended, ok := g.OwnReleasedSale(incident, "SPY")
	if !ok || ended.Live() || ended.EndStatus != event.OrderLifecycleStatusCanceled || !ended.Ended.Equal(at.Add(3*time.Minute)) ||
		ended.VenueOrderID != "ib-1" || len(ended.Fills) != 1 || ended.Attempt != 1 {
		t.Fatalf("the canceled sale is reported as %+v %v, want it canceled at %s under venue order ib-1 with its one execution", ended, ok, at.Add(3*time.Minute))
	}
	r := gate(t, limits(), event.TradingModeDryRun)
	if err := r.RestoreIncidentState(incident, event.EngineStateHalted, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	o := event.OrderReleasedPayload{AccountID: "joint", Tag: incident, ClientOrderID: sale.ClientOrderID, InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: sale.Quantity, LimitPrice: sale.LimitPrice}
	if err := r.RestoreRecovery(risklimit.Recovery{
		SaleAttempt: &risklimit.RestoredSaleAttempt{IncidentID: incident},
		OwnSale: &risklimit.RestoredOwnSale{RestoredOrder: risklimit.RestoredOrder{Order: o, Fills: ended.Fills, Ended: ended.Ended, VenueOrderID: ended.VenueOrderID},
			Trigger: event.SaleTriggerExit, Attempt: ended.Attempt, EndStatus: ended.EndStatus},
	}); err != nil {
		t.Fatalf("the canceled sale was not restored: %v", err)
	}
	if got, ok := r.OwnReleasedSale(incident, "SPY"); !ok || !reflectEqualOwnSale(got, ended) {
		t.Errorf("the restored gate reports its own sale as %+v %v, want the full gate's %+v", got, ok, ended)
	}
	both := func(name string, read func(*risklimit.Gate) error) {
		t.Helper()
		want, got := read(g), read(r)
		if (want == nil) != (got == nil) || want != nil && want.Error() != got.Error() {
			t.Errorf("%s: the restored gate read it as %v, want the full gate's %v", name, got, want)
		}
		if w, gp := g.PendingSells("SPY"), r.PendingSells("SPY"); w != gp {
			t.Errorf("%s: the restored gate counts %d shares being sold, want the full gate's %d", name, gp, w)
		}
		if w, gf := g.Filled(sale.ClientOrderID), r.Filled(sale.ClientOrderID); w != gf {
			t.Errorf("%s: the restored gate holds %d filled, want the full gate's %d", name, gf, w)
		}
	}
	late := fill("exec-2", 1, 4*time.Minute)
	both("a fill after the cancel", func(x *risklimit.Gate) error { return x.ObserveFill(late) })
	both("the late fill sent again", func(x *risklimit.Gate) error { return x.ObserveFill(late) })
	both("a further cancel", func(x *risklimit.Gate) error {
		return x.ObserveLifecycle(lifecycle(event.OrderLifecycleStatusCanceled, 5*time.Minute))
	})
	both("a fill past the released shares", func(x *risklimit.Gate) error { return x.ObserveFill(fill("exec-3", sale.Quantity, 6*time.Minute)) })
	if r.Filled(sale.ClientOrderID) != 2 {
		t.Errorf("the restored gate holds %d filled, want each execution once, 2", r.Filled(sale.ClientOrderID))
	}
	observe(t, r, "broker:1", boosted())
	if s, ok := requestSale(t, r, event.SaleTriggerExit); ok || s.Order != nil {
		t.Errorf("the restored gate attempted the ended sale again: %+v", s)
	}
}

// reflectEqualOwnSale reports whether two reports of the run's own sale
// state the same order as a decision records it (its client order ID,
// shares, limit and trigger), attempt, venue order ID, end and executions,
// each instant the same however its offset is written.
func reflectEqualOwnSale(a, b risklimit.OwnSale) bool {
	return a.Order.ClientOrderID == b.Order.ClientOrderID && a.Order.Quantity == b.Order.Quantity && a.Order.LimitPrice == b.Order.LimitPrice &&
		a.Order.Sale.Trigger == b.Order.Sale.Trigger && a.Attempt == b.Attempt && a.VenueOrderID == b.VenueOrderID && a.EndStatus == b.EndStatus &&
		a.Ended.Equal(b.Ended) && slices.Equal(a.Fills, b.Fills)
}

// listedOwnSell is a sell the gate itself released, listed by IBKR.
var listedOwnSell = event.BrokerOrder{BrokerOrderID: "ib-1", ClientOrderID: "tw-ours", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 20}

// releaseOwnSell releases a 20-share sell of SPY as tw-ours.
func releaseOwnSell(t *testing.T, g *risklimit.Gate) {
	t.Helper()
	mine := order(event.OrderSideSell, 20, 147)
	mine.Planned.ClientOrderID = "tw-ours"
	released(t, check(t, g, mine)[0])
}

// cleared is boosted with no listed sell, a minute later.
func cleared() event.BrokerSnapshotPayload {
	b := boosted()
	b.AsOf = at.Add(time.Minute)
	return b
}

// TestAKillSwitchSaleBesideItsOwnListedSellIsWithheldAndSpent: ADR 0019,
// note of 2026-12-25, rules 1 and 2. An engagement's sale beside a listed
// sell the gate released is withheld as unknown-working-sell, which spends
// the engagement's one attempt: a later snapshot with the listing cleared
// decides nothing more.
func TestAKillSwitchSaleBesideItsOwnListedSellIsWithheldAndSpent(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	releaseOwnSell(t, g)
	observe(t, g, "broker:1", boosted(listedOwnSell))
	kill(t, g, "kill:1", true)
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell || !s.Withheld.Attempted() || s.Withheld.Tag != "kill:1" {
		t.Fatalf("engagement sale beside its own listed sell: %+v %v", s, ok)
	}
	observe(t, g, "broker:2", cleared())
	if s, ok := requestSale(t, g, event.SaleTriggerExit); ok {
		t.Fatalf("a spent engagement decided again after the listing cleared: %+v", s)
	}
}

// TestAListedSellBesideANonPositiveSnapshotSpendsTheAttempt: ADR 0019,
// note of 2026-12-25, rule 1. Net liquidation of zero or less with a sell
// listed is withheld as unknown-working-sell, not not-positive, so no retry
// is armed and a later positive snapshot without the listing sells nothing
// under the same engagement; likewise with SPY flat.
func TestAListedSellBesideANonPositiveSnapshotSpendsTheAttempt(t *testing.T) {
	for name, edit := range map[string]func(*event.BrokerSnapshotPayload){
		"non-positive": func(s *event.BrokerSnapshotPayload) { s.NetLiquidation = 0 },
		"flat":         func(s *event.BrokerSnapshotPayload) { s.Positions = []event.BrokerPosition{} },
	} {
		g := gate(t, limits(), event.TradingModeDryRun)
		snap := boosted(listedOwnSell)
		edit(&snap)
		observe(t, g, "broker:1", snap)
		kill(t, g, "kill:1", true)
		s, _ := requestSale(t, g, event.SaleTriggerExit)
		if s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell {
			t.Fatalf("%s: %+v, want unknown-working-sell", name, s)
		}
		observe(t, g, "broker:2", cleared())
		if s, ok := requestSale(t, g, event.SaleTriggerExit); ok {
			t.Errorf("%s: sold after the listing cleared under a spent engagement: %+v", name, s)
		}
	}
}

// TestAListedSellWithholdsAnArmedRetryWhateverTheSnapshotsValues: ADR 0019,
// note of 2026-12-25, rule 1. The listing is read before every sizing check
// on the retry path too: with an incident's or engagement's sale armed to be
// decided again (withheld as not positive, or retired as never sent), a
// readable, fresh snapshot that lists a sell of the instrument decides the
// sale again whatever its net liquidation or mark, and it is withheld as
// unknown-working-sell, spending the attempt, so a later snapshot with the
// listing cleared sells nothing. An unreadable snapshot leaves the retry
// armed. The listing alone never fires the margin alarm's own retry.
func TestAListedSellWithholdsAnArmedRetryWhateverTheSnapshotsValues(t *testing.T) {
	listed := func(minutes int, edit func(*event.BrokerSnapshotPayload)) event.BrokerSnapshotPayload {
		s := boosted(listedOwnSell)
		s.AsOf = at.Add(time.Duration(minutes) * time.Minute)
		edit(&s)
		return s
	}
	armedExit := func(t *testing.T) *risklimit.Gate {
		t.Helper()
		g := gate(t, limits(), event.TradingModeDryRun)
		kill(t, g, "kill:1", true)
		first := boosted()
		first.NetLiquidation = 0
		observe(t, g, "broker:0", first)
		if s, ok := requestSale(t, g, event.SaleTriggerExit); !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldNotPositive {
			t.Fatalf("setup: %+v, want not-positive", s)
		}
		return g
	}
	for name, edit := range map[string]func(*event.BrokerSnapshotPayload){
		"non-positive": func(s *event.BrokerSnapshotPayload) { s.NetLiquidation = 0 },
		"unmarked":     func(s *event.BrokerSnapshotPayload) { s.Positions[0].Mark, s.Positions[0].MarkSet = 0, false },
		"zero mark":    func(s *event.BrokerSnapshotPayload) { s.Positions[0].Mark = 0 },
	} {
		t.Run("exit retry, "+name, func(t *testing.T) {
			g := armedExit(t)
			if obs := observe(t, g, "broker:1", listed(1, edit)); !obs.RetryExit {
				t.Fatalf("a listed sell beside the armed retry decided nothing: %+v", obs)
			}
			s, _ := requestSale(t, g, event.SaleTriggerExit)
			if s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell || !s.Withheld.Attempted() {
				t.Fatalf("%+v, want unknown-working-sell, attempted", s)
			}
			later := boosted()
			later.AsOf = at.Add(2 * time.Minute)
			if obs := observe(t, g, "broker:2", later); obs.RetryExit {
				t.Errorf("a spent engagement is decided again: %+v", obs)
			}
			if s, ok := requestSale(t, g, event.SaleTriggerExit); ok {
				t.Errorf("sold after the listing cleared: %+v", s)
			}
		})
	}
	t.Run("margin alarm with the switch off", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		first := boosted()
		first.NetLiquidation = 0
		if obs := observe(t, g, "broker:0", first); !obs.Urgent {
			t.Fatalf("setup: not urgent: %+v", obs.Alarm)
		}
		s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent)
		if !ok || s.Withheld == nil || s.Withheld.Kind != event.SaleKindUrgent || s.Withheld.Reason != event.SaleWithheldNotPositive {
			t.Fatalf("setup: %+v, want the alarm's own sale withheld as not-positive", s)
		}
		next := listed(1, func(s *event.BrokerSnapshotPayload) { s.NetLiquidation = 0 })
		if obs := observe(t, g, "broker:1", next); obs.Urgent {
			t.Fatalf("a listed sell retried the alarm's own sale with zero net liquidation: %+v", obs)
		}
	})
	t.Run("exit retry with unreadable positions", func(t *testing.T) {
		g := armedExit(t)
		unreadable := listed(1, func(s *event.BrokerSnapshotPayload) {
			s.Unreadable, s.Positions = []string{event.BrokerComponentPositions}, nil
		})
		if obs := observe(t, g, "broker:1", unreadable); obs.RetryExit {
			t.Fatalf("a listed sell retried the exit with unreadable positions: %+v", obs)
		}
		if obs := observe(t, g, "broker:2", later(boosted(), 2)); !obs.RetryExit {
			t.Fatalf("the next readable, positive snapshot did not retry the exit: %+v", obs)
		}
		if s, ok := requestSale(t, g, event.SaleTriggerExit); !ok || s.Order == nil || s.Order.Tag != "kill:1" {
			t.Fatalf("want a sale under the original engagement, got %+v", s)
		}
	})
	t.Run("retired urgent sale under the engagement", func(t *testing.T) {
		g := gate(t, limits(), event.TradingModeDryRun)
		observe(t, g, "broker:0", boosted())
		kill(t, g, "kill:1", true)
		low := boosted()
		low.AsOf, low.ExcessLiquidity = at.Add(time.Minute), 1500
		if obs := observe(t, g, "broker:1", low); !obs.Urgent {
			t.Fatalf("setup: not urgent: %+v", obs.Alarm)
		}
		s, _ := requestSale(t, g, event.SaleTriggerMarginUrgent)
		if s.Order == nil || s.Order.Sale.Kind != event.SaleKindIncident {
			t.Fatalf("setup: %+v", s)
		}
		released(t, check(t, g, saleOrder(s.Order))[0])
		retireUnsent(t, g, s.Order)
		unmarked := listed(2, func(s *event.BrokerSnapshotPayload) {
			s.ExcessLiquidity = 1500
			s.Positions[0].Mark, s.Positions[0].MarkSet = 0, false
		})
		if obs := observe(t, g, "broker:2", unmarked); !obs.Urgent {
			t.Fatalf("a listed sell beside the armed retry decided nothing: %+v", obs)
		}
		again, _ := requestSale(t, g, event.SaleTriggerMarginUrgent)
		if again.Withheld == nil || again.Withheld.Reason != event.SaleWithheldUnknownWorkingSell || !again.Withheld.Attempted() {
			t.Fatalf("%+v, want unknown-working-sell, attempted", again)
		}
		still := boosted()
		still.AsOf, still.ExcessLiquidity = at.Add(3*time.Minute), 1500
		if obs := observe(t, g, "broker:3", still); obs.Urgent {
			t.Errorf("a spent engagement is decided again: %+v", obs)
		}
	})
}

// TestASpentListedWithholdStaysSpentAcrossARestart: ADR 0019, note of
// 2026-12-25, rule 3. Crash resume replays the same inputs into a new gate,
// so it reaches the same withhold and the same spent attempt; a recovery or
// first run learns it from the approval (RestoreSaleAttempt, attempted),
// and after the listing clears neither decides another sale for the
// incident. A spent engagement carries nothing into the incident that
// follows it: that tag decides once from its own latest snapshot.
func TestASpentListedWithholdStaysSpentAcrossARestart(t *testing.T) {
	run := func() (*risklimit.Gate, risklimit.Outcome, event.SaleWithheldPayload) {
		g := gate(t, limits(), event.TradingModeDryRun)
		releaseOwnSell(t, g)
		halted := halt(t, g)
		observe(t, g, "broker:1", boosted(listedOwnSell))
		s, _ := requestSale(t, g, event.SaleTriggerExit)
		if s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell || s.Withheld.Tag != halted.StateID {
			t.Fatalf("incident sale beside its own listed sell: %+v", s)
		}
		return g, halted, *s.Withheld
	}
	// Same-rules crash resume: the recorded inputs replayed into a second,
	// new gate reach the same withhold, and that gate holds it spent. This
	// is the gate-level half; it builds no gate from a journal.
	_, original, withheld := run()
	resumed, halted, replayed := run()
	if halted.StateID != original.StateID || replayed != withheld {
		t.Fatalf("replay reached %+v under %s, want the original's %+v under %s", replayed, halted.StateID, withheld, original.StateID)
	}
	observe(t, resumed, "broker:2", cleared())
	if s, ok := requestSale(t, resumed, event.SaleTriggerExit); ok {
		t.Errorf("resume: sold after the listing cleared: %+v", s)
	}
	// Recovery fresh run or first run carrying the incident: the approval
	// restores the attempt as spent.
	fresh := gate(t, limits(), event.TradingModeDryRun)
	if err := fresh.RestoreSaleAttempt(halted.StateID, true, 0); err != nil {
		t.Fatal(err)
	}
	if err := fresh.RestoreIncidentState(halted.StateID, event.EngineStateHalted, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	observe(t, fresh, "broker:2", cleared())
	if s, ok := requestSale(t, fresh, event.SaleTriggerExit); ok {
		t.Errorf("fresh run: sold after the listing cleared: %+v", s)
	}
	// Re-engaging the switch under the incident supplies no new attempt.
	kill(t, fresh, "kill:1", true)
	if s, ok := requestSale(t, fresh, event.SaleTriggerExit); ok {
		t.Errorf("fresh run: an engagement under the spent incident sold: %+v", s)
	}

	// An engagement withheld beside the listing does not spend the incident
	// that follows: with the sell still listed it withholds once, with the
	// listing cleared it plans a sale.
	for _, still := range []bool{true, false} {
		g := gate(t, limits(), event.TradingModeDryRun)
		releaseOwnSell(t, g)
		observe(t, g, "broker:1", boosted(listedOwnSell))
		kill(t, g, "kill:1", true)
		if s, _ := requestSale(t, g, event.SaleTriggerExit); s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell {
			t.Fatalf("engagement: %+v", s)
		}
		halted := halt(t, g)
		snap := cleared()
		if still {
			snap = boosted(listedOwnSell)
			snap.AsOf = at.Add(time.Minute)
		}
		observe(t, g, "broker:2", snap)
		s, ok := requestSale(t, g, event.SaleTriggerExit)
		switch {
		case still && (s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell || s.Withheld.Tag != halted.StateID):
			t.Errorf("incident with the sell still listed: %+v %v", s, ok)
		case !still && (s.Order == nil || s.Order.Tag != halted.StateID):
			t.Errorf("incident with the listing cleared: %+v %v", s, ok)
		}
	}
}

// TestASaleSentBeforeTheListingIsNotRecalled: ADR 0019, note of 2026-12-25,
// rule 4. A sale already planned is the attempt; a later snapshot listing
// it (or any sell) decides nothing more and recalls nothing: the gate
// returns no withhold for it.
func TestASaleSentBeforeTheListingIsNotRecalled(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	halt(t, g)
	observe(t, g, "broker:1", boosted())
	s, _ := requestSale(t, g, event.SaleTriggerExit)
	if s.Order == nil {
		t.Fatalf("setup: %+v", s)
	}
	released(t, check(t, g, saleOrder(s.Order))[0])
	listing := boosted(event.BrokerOrder{BrokerOrderID: "ib-3", ClientOrderID: s.Order.ClientOrderID, InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: s.Order.Quantity})
	listing.AsOf = at.Add(time.Minute)
	observe(t, g, "broker:2", listing)
	if again, ok := requestSale(t, g, event.SaleTriggerExit); ok {
		t.Errorf("a sale already sent was decided again: %+v", again)
	}
}
