package risklimit_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

const tag = "targets-decided:joint:2025-03-04"

func limits() event.MarginLimits {
	return event.MarginLimits{
		MaxExposure: 1.5, MaxOrdersPerDecision: 1, MaxOrderFraction: 0.5, PriceBand: 0.05,
		ExcessLiquidityWarning: 0.4, ExcessLiquidityUrgent: 0.2, ExcessLiquidityStaleMinutes: 30,
	}
}

func gate(t *testing.T, l event.MarginLimits, mode string) *risklimit.Gate {
	t.Helper()
	g, err := risklimit.NewGate("joint", l, mode, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	g.RecordDecision(tag)
	return g
}

// order is a planned order on SPY at price 1 against net liquidation 10,000,
// so exposures are exact: held/10,000.
func order(side string, quantity, held int64) risklimit.Order {
	return risklimit.Order{
		PlanID: "order-planned:" + side,
		Planned: event.OrderPlannedPayload{
			AccountID: "joint", Tag: tag, ClientOrderID: "tw-" + side, InstrumentID: "SPY", Side: side, Phase: side,
			OrderType: event.OrderTypeLimit, Quantity: quantity, LimitPrice: 1, TargetWeight: 1,
			NetLiquidation: 10000, HeldQuantity: held, ReferencePrice: 1, PriceBand: 0.05,
		},
		Mark: 1, MarkSet: true,
	}
}

// bookOf is the book the orders were planned against: each order's held
// quantity of its instrument at its reference price, and nothing else held.
func bookOf(plan ...risklimit.Order) risklimit.Book {
	book := risklimit.Book{Holdings: map[string]int64{}, Prices: map[string]float64{}, At: at}
	for _, o := range plan {
		if o.Planned.HeldQuantity != 0 {
			book.Holdings[o.Planned.InstrumentID] = o.Planned.HeldQuantity
			book.Prices[o.Planned.InstrumentID] = o.Planned.ReferencePrice
		}
	}
	return book
}

// holding is a book holding n of id at price 1, and nothing else.
func holding(id string, n int64) risklimit.Book {
	return risklimit.Book{Holdings: map[string]int64{id: n}, Prices: map[string]float64{id: 1}}
}

func check(t *testing.T, g *risklimit.Gate, plan ...risklimit.Order) []risklimit.Outcome {
	t.Helper()
	book := bookOf(plan...)
	book.At = now(g)
	outcomes, err := g.Check(book, plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != len(plan) {
		t.Fatalf("%d outcomes for %d orders", len(outcomes), len(plan))
	}
	for _, o := range outcomes {
		if o.Released != nil {
			if err := o.Released.Validate(); err != nil {
				t.Fatalf("invalid release: %v", err)
			}
		}
		if o.Refused != nil {
			if err := o.Refused.Validate(); err != nil {
				t.Fatalf("invalid refusal: %v", err)
			}
		}
		if o.State != nil {
			if err := o.State.ValidateSchema(o.StateSchemaVersion); err != nil {
				t.Fatalf("invalid engine state: %v", err)
			}
		}
	}
	return outcomes
}

func refusedFor(t *testing.T, o risklimit.Outcome, reason string) {
	t.Helper()
	if o.Refused == nil {
		t.Fatalf("released, want refused for %s: %+v", reason, o.Released)
	}
	if o.Refused.Reason != reason {
		t.Fatalf("refused for %s (%s), want %s", o.Refused.Reason, o.Refused.Detail, reason)
	}
}

func released(t *testing.T, o risklimit.Outcome) {
	t.Helper()
	if o.Released == nil {
		t.Fatalf("refused for %s: %s", o.Refused.Reason, o.Refused.Detail)
	}
}

func TestCheckRejectsNegativeWorkingSellsBeforeRelease(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	sell := order(event.OrderSideSell, 2, 1)
	book := bookOf(sell)
	book.WorkingSells = map[string]int64{"SPY": -1}
	out, err := g.Check(book, []risklimit.Order{sell})
	if err == nil || len(out) != 0 || g.State() != risklimit.StateNormal || g.PendingSells("SPY") != 0 {
		t.Fatalf("negative working sells: %d outcomes, %d pending, state %s, error %v", len(out), g.PendingSells("SPY"), g.State(), err)
	}
}

func TestMarginExposureAtBelowAndAbove(t *testing.T) {
	// From 140% held: a buy to 149.99%, to 150% exactly, and to 150.01%.
	released(t, check(t, gate(t, limits(), event.TradingModeDryRun), order(event.OrderSideBuy, 999, 14000))[0])
	released(t, check(t, gate(t, limits(), event.TradingModeDryRun), order(event.OrderSideBuy, 1000, 14000))[0])
	g := gate(t, limits(), event.TradingModeDryRun)
	o := check(t, g, order(event.OrderSideBuy, 1001, 14000))[0]
	refusedFor(t, o, event.RefusedMarginExposure)
	if o.Refused.Figures.ExposureAfter != 1.5001 || o.Refused.Figures.ExposureBefore != 1.4 {
		t.Errorf("figures: %+v", o.Refused.Figures)
	}
	if o.State == nil || o.State.State != event.EngineStateDegraded || o.State.Reason != event.EngineStateReasonRiskLimitBreached {
		t.Fatalf("a margin breach degrades the account: %+v", o.State)
	}
	if o.StateSchemaVersion != event.EngineStateScopedVersion || len(o.State.ScopeInstrumentIDs) != 1 || o.State.ScopeInstrumentIDs[0] != "SPY" {
		t.Errorf("degraded scope: %+v at schema %d", o.State, o.StateSchemaVersion)
	}
	if g.State() != risklimit.StateDegraded {
		t.Errorf("gate state %s, want degraded", g.State())
	}
}

func TestASellIsNeverRefusedByTheExposureCheck(t *testing.T) {
	// 160% to 155%: still above 150%, but the sale reduces exposure (ADR 0026, point 3).
	o := check(t, gate(t, limits(), event.TradingModeDryRun), order(event.OrderSideSell, 500, 16000))[0]
	released(t, o)
	if o.Released.Figures.ExposureBefore != 1.6 || o.Released.Figures.ExposureAfter != 1.55 {
		t.Errorf("figures: %+v", o.Released.Figures)
	}
}

func TestMaxOrderSizeAtBelowAndAbove(t *testing.T) {
	released(t, check(t, gate(t, limits(), event.TradingModeDryRun), order(event.OrderSideBuy, 4999, 0))[0])
	released(t, check(t, gate(t, limits(), event.TradingModeDryRun), order(event.OrderSideBuy, 5000, 0))[0])
	refusedFor(t, check(t, gate(t, limits(), event.TradingModeDryRun), order(event.OrderSideBuy, 5001, 0))[0], event.RefusedOrderSize)
	// A sell beyond the holding it was sized from is not risk-reducing, so the
	// size limit applies; the book holds more, so it is not refused first for
	// exceeding the book's holding.
	beyond := order(event.OrderSideSell, 5001, 100)
	refusedFor(t, checkBook(t, gate(t, limits(), event.TradingModeDryRun), holding("SPY", 10000), beyond)[0], event.RefusedOrderSize)
	refusedFor(t, check(t, gate(t, limits(), event.TradingModeDryRun), beyond)[0], event.RefusedSellExceedsHolding)
}

func TestMaxOrderCountAtBelowAndAbove(t *testing.T) {
	l := limits()
	l.MaxOrdersPerDecision = 2
	buy := order(event.OrderSideBuy, 10, 100)
	sell := order(event.OrderSideSell, 10, 100)
	sell.Planned.InstrumentID = "IEF"
	sell.Planned.ClientOrderID = "tw-ief"
	released(t, check(t, gate(t, l, event.TradingModeDryRun), buy)[0])
	for _, o := range check(t, gate(t, l, event.TradingModeDryRun), sell, buy) {
		released(t, o)
	}
	l.MaxOrdersPerDecision = 1
	// A risk-reducing sell is exempt from the count (ADR 0026, point 3,
	// lines 188-189), so it does not push the plan's buy over it.
	for _, o := range check(t, gate(t, l, event.TradingModeDryRun), sell, buy) {
		released(t, o)
	}
	// A sell beyond the holding it was sized from is counted; over the count,
	// the plan's buys are refused and its sells are checked as usual. The
	// book holds more, so the sell is within the book's holding and released.
	short := sell
	short.Planned.Quantity = 101
	book := holding("IEF", 1000)
	book.Holdings["SPY"], book.Prices["SPY"] = 100, 1
	outcomes := checkBook(t, gate(t, l, event.TradingModeDryRun), book, short, buy)
	released(t, outcomes[0])
	refusedFor(t, outcomes[1], event.RefusedOrderCount)
	if outcomes[1].Refused.Figures.OrdersInDecision != 2 {
		t.Errorf("figures: %+v", outcomes[1].Refused.Figures)
	}
}

func TestPriceBandAtBelowAndAbove(t *testing.T) {
	for _, tc := range []struct {
		mark    float64
		refused bool
	}{{1, false}, {0.95, true}, {1.06, true}, {1.04, false}} {
		o := order(event.OrderSideBuy, 10, 0)
		o.Mark = tc.mark
		got := check(t, gate(t, limits(), event.TradingModeDryRun), o)[0]
		if tc.refused {
			refusedFor(t, got, event.RefusedPriceBand)
		} else {
			released(t, got)
		}
	}
	// Exactly at the band: reference 105 against mark 100 is 5%.
	o := order(event.OrderSideBuy, 10, 0)
	o.Planned.ReferencePrice, o.Planned.LimitPrice, o.Planned.NetLiquidation, o.Mark = 105, 110.25, 1e6, 100
	released(t, check(t, gate(t, limits(), event.TradingModeDryRun), o)[0])
}

func TestMissingMarkIsRefused(t *testing.T) {
	o := order(event.OrderSideBuy, 10, 0)
	o.Mark, o.MarkSet = 0, false
	refusedFor(t, check(t, gate(t, limits(), event.TradingModeDryRun), o)[0], event.RefusedMissingMark)
}

func TestAnUntaggedOrderIsRefusedAndHalts(t *testing.T) {
	var g *risklimit.Gate
	for _, badTag := range []string{"targets-decided:joint:never", ""} {
		g = gate(t, limits(), event.TradingModeDryRun)
		o := order(event.OrderSideSell, 10, 100)
		o.Planned.Tag = badTag
		got := check(t, g, o)[0]
		refusedFor(t, got, event.RefusedUndecidedOrder)
		// Schema version 2: risk-limit-breached is not a version-1 reason.
		if got.State == nil || got.State.State != event.EngineStateHalted || got.StateSchemaVersion != event.EngineStateScopedVersion {
			t.Fatalf("an order with no journalled decision halts: %+v", got.State)
		}
	}
	if g.State() != risklimit.StateHalted {
		t.Fatalf("gate state %s, want halted", g.State())
	}
	got := check(t, g, order(event.OrderSideSell, 10, 100))[0]
	refusedFor(t, got, event.RefusedEngineHalted)
	if got.State != nil {
		t.Error("a halted gate does not announce the state again")
	}
}

func TestDegradedAllowsNoBuyAndFreezesItsScope(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	check(t, g, order(event.OrderSideBuy, 5001, 0))
	refusedFor(t, check(t, g, order(event.OrderSideBuy, 1, 0))[0], event.RefusedEngineDegraded)
	refusedFor(t, check(t, g, order(event.OrderSideSell, 1, 10))[0], event.RefusedEngineDegraded)
	other := order(event.OrderSideSell, 1, 10)
	other.Planned.InstrumentID = "IEF"
	// A sell elsewhere continues, sized within the broker's holding (ADR
	// 0019, amended 2026-09-24): first with no broker snapshot to size it
	// from, then with one.
	refusedFor(t, check(t, g, other)[0], event.RefusedBrokerHolding)
	ief := broker(0)
	ief.Positions = []event.BrokerPosition{{InstrumentID: "IEF", Quantity: 10, Mark: 1, MarkSet: true}}
	observe(t, g, "broker:1", ief)
	released(t, check(t, g, other)[0])
	// A sell beyond the broker's holding would open a short: refused, not
	// resized (ADR 0019, amendment of 2026-10-17: a sell above the broker
	// quantity is refused, not resized), and IEF is frozen.
	otherShort := order(event.OrderSideSell, 11, 10)
	otherShort.Planned.InstrumentID = "IEF"
	refusedFor(t, check(t, g, otherShort)[0], event.RefusedBrokerHolding)
	otherBuy := order(event.OrderSideBuy, 1, 10)
	otherBuy.Planned.InstrumentID = "IEF"
	refusedFor(t, check(t, g, otherBuy)[0], event.RefusedEngineDegraded)
}

// TestDegradedKeepsManagingInstrumentsItDoesNotName: while Degraded,
// "risk-reducing sells continue for instruments the discrepancy does not
// name" (ADR 0026, point 4), sized within the broker's holding (ADR 0019,
// amended 2026-09-24), and they stay exempt from the mark, band and size
// checks (point 3), so a late mark on one of them neither refuses it nor
// widens the scope.
func TestDegradedKeepsManagingInstrumentsItDoesNotName(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	check(t, g, order(event.OrderSideBuy, 5001, 0))
	ief := broker(0)
	ief.Positions = []event.BrokerPosition{{InstrumentID: "IEF", Quantity: 100, Mark: 1, MarkSet: true}}
	observe(t, g, "broker:1", ief)
	o := order(event.OrderSideSell, 60, 100)
	o.Planned.InstrumentID = "IEF"
	o.MarkSet, o.Mark = false, 0
	got := check(t, g, o)[0]
	released(t, got)
	if got.State != nil || g.State() != risklimit.StateDegraded {
		t.Errorf("a released sell changes no state: %+v, gate %s", got.State, g.State())
	}
	// A snapshot recorded after the release shows the sell filled; the next
	// sell is sized within what it shows.
	ief.AsOf = ief.AsOf.Add(time.Minute)
	ief.Positions[0].Quantity = 40
	observe(t, g, "broker:2", ief)
	o.Planned.Quantity, o.Planned.HeldQuantity = 40, 40
	o.MarkSet, o.Mark = true, 2
	released(t, check(t, g, o)[0])
}

// TestDegradedSellAboveTheBrokerHoldingIsRefusedNotResized: a Degraded sell
// above the broker quantity is refused (broker-holding) and the account
// degrades further, naming the instrument; the gate never resizes it (ADR
// 0019, amendment of 2026-10-17: the planner, not the gate, chooses
// quantities).
func TestDegradedSellAboveTheBrokerHoldingIsRefusedNotResized(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	check(t, g, order(event.OrderSideBuy, 5001, 0))
	ief := broker(0)
	ief.Positions = []event.BrokerPosition{{InstrumentID: "IEF", Quantity: 5, Mark: 1, MarkSet: true}}
	observe(t, g, "broker:1", ief)
	o := order(event.OrderSideSell, 10, 100)
	o.Planned.InstrumentID = "IEF"
	got := check(t, g, o)[0]
	refusedFor(t, got, event.RefusedBrokerHolding)
	if got.Refused.Quantity != 10 {
		t.Errorf("refused quantity %d, want the planned 10", got.Refused.Quantity)
	}
	if got.State == nil || len(got.State.ScopeInstrumentIDs) != 2 {
		t.Fatalf("scope should name IEF and SPY: %+v", got.State)
	}
	again := check(t, g, o)[0]
	refusedFor(t, again, event.RefusedEngineDegraded)
	if again.State != nil {
		t.Error("a frozen instrument's refusal does not restate the scope")
	}
}

func TestDryRunReleasesWithoutSending(t *testing.T) {
	o := check(t, gate(t, limits(), event.TradingModeDryRun), order(event.OrderSideBuy, 10, 0))[0]
	released(t, o)
	if o.Released.Send || o.Released.Mode != event.TradingModeDryRun {
		t.Errorf("dry-run release: send %v mode %s", o.Released.Send, o.Released.Mode)
	}
	o = check(t, gate(t, limits(), event.TradingModePaper), order(event.OrderSideBuy, 10, 0))[0]
	if !o.Released.Send {
		t.Error("a paper release is marked to send")
	}
	if o.Released.PlanID != "order-planned:buy" || o.Released.Tag != tag || o.Released.ClientOrderID != "tw-buy" {
		t.Errorf("identity: %+v", o.Released)
	}
}

func TestGateRefusesBadConstructionAndInput(t *testing.T) {
	invalid := limits()
	invalid.MaxExposure = 0
	if _, err := risklimit.NewGate("joint", invalid, event.TradingModeDryRun, 30*time.Minute); err == nil {
		t.Error("invalid limits accepted")
	}
	if _, err := risklimit.NewGate("joint", limits(), "yolo", 30*time.Minute); err == nil {
		t.Error("invalid mode accepted")
	}
	if _, err := risklimit.NewGate("", limits(), event.TradingModeDryRun, 30*time.Minute); err == nil {
		t.Error("missing account accepted")
	}
	if _, err := risklimit.NewGate("joint", limits(), event.TradingModeDryRun, 0); err == nil {
		t.Error("a margin gate without a maximum broker snapshot age")
	}
	g := gate(t, limits(), event.TradingModeDryRun)
	bad := order(event.OrderSideBuy, 0, 0)
	if _, err := g.Check(risklimit.Book{}, []risklimit.Order{bad}); err == nil {
		t.Error("an invalid planned order must be an error, not a refusal")
	}
	wrongAccount := order(event.OrderSideBuy, 1, 0)
	wrongAccount.Planned.AccountID = "ira"
	if _, err := g.Check(risklimit.Book{}, []risklimit.Order{wrongAccount}); err == nil {
		t.Error("another account's order must be an error")
	}
	noPlan := order(event.OrderSideBuy, 1, 0)
	noPlan.PlanID = ""
	if _, err := g.Check(risklimit.Book{}, []risklimit.Order{noPlan}); err == nil {
		t.Error("an order without its plan ID must be an error")
	}
	badMark := order(event.OrderSideBuy, 1, 0)
	badMark.Mark = -1
	if _, err := g.Check(risklimit.Book{}, []risklimit.Order{badMark}); err == nil {
		t.Error("a negative recorded mark must be an error")
	}
	if g.State() != risklimit.StateNormal {
		t.Errorf("errors change no state: %s", g.State())
	}
}

// sellFrom147 is Boost's exit: 14,700 shares at 1 against net liquidation
// 10,000 (147%) sold back to 9,800 (98%), 49% of net liquidation.
func sellFrom147() risklimit.Order {
	o := order(event.OrderSideSell, 4900, 14700)
	o.Planned.TargetWeight = 0.98
	return o
}

// TestARiskReducingSellIsExemptFromMarkBandAndSize: risk-reducing orders
// "are exempt from the order count, the order size and the price band"
// (ADR 0026, point 3, lines 188-191), and a risk-reducing order is "a sell
// that moves the account's exposure toward 98% or lower, sized within the
// broker-reported holding" (point 4, lines 195-200). The mark is the band's
// only input, so a missing mark cannot refuse it either: one late mark does
// not refuse Boost's exit back to 98%, nor degrade the account and freeze it.
func TestARiskReducingSellIsExemptFromMarkBandAndSize(t *testing.T) {
	l := limits()
	l.MaxOrderFraction = 0.4 // the exit is 49% of net liquidation
	for name, mutate := range map[string]func(*risklimit.Order){
		"no mark":         func(o *risklimit.Order) { o.Mark, o.MarkSet = 0, false },
		"outside band":    func(o *risklimit.Order) { o.Mark = 1.2 },
		"over size":       func(*risklimit.Order) {},
		"to below 98%":    func(o *risklimit.Order) { o.Planned.Quantity = 14700; o.Planned.TargetWeight = 0 },
		"no mark, sell 1": func(o *risklimit.Order) { o.Planned.Quantity, o.Mark, o.MarkSet = 1, 0, false },
	} {
		g := gate(t, l, event.TradingModeDryRun)
		o := sellFrom147()
		mutate(&o)
		got := check(t, g, o)[0]
		if got.Released == nil {
			t.Errorf("%s: refused for %s: %s", name, got.Refused.Reason, got.Refused.Detail)
			continue
		}
		if got.State != nil || g.State() != risklimit.StateNormal {
			t.Errorf("%s: a released sell changes no state", name)
		}
	}
}

// TestOnlyARiskReducingOrderIsExempt: no buy is risk-reducing (ADR 0026,
// point 4, lines 199-200), and a sell beyond the holding is not "sized within
// the broker-reported holding" (line 197); both stay subject to the mark, the
// band and the size.
func TestOnlyARiskReducingOrderIsExempt(t *testing.T) {
	l := limits()
	l.MaxOrderFraction = 0.4
	buy := order(event.OrderSideBuy, 10, 9800)
	buy.Mark, buy.MarkSet = 0, false
	refusedFor(t, check(t, gate(t, l, event.TradingModeDryRun), buy)[0], event.RefusedMissingMark)
	// The book holds more than each sell was sized from, so neither is
	// refused first for exceeding the book's holding.
	beyond := order(event.OrderSideSell, 101, 100)
	beyond.Mark, beyond.MarkSet = 0, false
	refusedFor(t, checkBook(t, gate(t, l, event.TradingModeDryRun), holding("SPY", 10000), beyond)[0], event.RefusedMissingMark)
	beyond.Mark, beyond.MarkSet = 1.2, true
	refusedFor(t, checkBook(t, gate(t, l, event.TradingModeDryRun), holding("SPY", 10000), beyond)[0], event.RefusedPriceBand)
	big := order(event.OrderSideSell, 4001, 4000)
	refusedFor(t, checkBook(t, gate(t, l, event.TradingModeDryRun), holding("SPY", 10000), big)[0], event.RefusedOrderSize)
}

// TestTheNamedInstrumentStaysFrozen: while Degraded, "named instruments are
// frozen"; the only order on one that may go is ADR 0019's one sale back to
// 98% (ADR 0026, point 4, lines 205-212; ADR 0019, amended 2026-10-16),
// which is sized from IBKR's own holding, net liquidation and open orders,
// and "no order is sent" when those cannot be read (ADR 0019, amended
// 2026-10-15). This gate reads no open orders, so it sends no such sale:
// every order on a named instrument is refused, risk-reducing or not. While
// Halted, likewise, no order goes (lines 213-217).
func TestTheNamedInstrumentStaysFrozen(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	check(t, g, order(event.OrderSideBuy, 5001, 0))
	exit := sellFrom147()
	refusedFor(t, check(t, g, exit)[0], event.RefusedEngineDegraded)

	h := gate(t, limits(), event.TradingModeDryRun)
	untagged := order(event.OrderSideBuy, 1, 0)
	untagged.Planned.Tag = "targets-decided:joint:never"
	check(t, h, untagged)
	refusedFor(t, check(t, h, exit)[0], event.RefusedEngineHalted)
}

// TestRestoreState: a restart while Degraded or Halted "resumes in that same
// state and scope, read back from the run's durable record" (ADR 0019,
// amended 2026-09-24, "The state survives a restart"; ADR 0026, point 5,
// line 242). Leaving either is never automatic, so a restored state never
// loosens: Halted stays Halted, and a scope only widens.
func TestRestoreState(t *testing.T) {
	degraded := func(ids ...string) event.EngineStatePayload {
		return event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "recorded", ScopeInstrumentIDs: ids}
	}
	halted := event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "recorded"}

	g := gate(t, limits(), event.TradingModeDryRun)
	if err := g.RestoreState("engine-state:joint:a", degraded("SPY"), event.EngineStateScopedVersion); err != nil {
		t.Fatal(err)
	}
	if g.State() != risklimit.StateDegraded {
		t.Fatalf("restored state %s", g.State())
	}
	refusedFor(t, check(t, g, sellFrom147())[0], event.RefusedEngineDegraded)
	refusedFor(t, check(t, g, order(event.OrderSideBuy, 1, 0))[0], event.RefusedEngineDegraded)
	other := order(event.OrderSideSell, 1, 10)
	other.Planned.InstrumentID = "IEF"
	ief := broker(0)
	ief.Positions = []event.BrokerPosition{{InstrumentID: "IEF", Quantity: 10, Mark: 1, MarkSet: true}}
	observe(t, g, "broker:1", ief)
	released(t, check(t, g, other)[0])
	// A later record naming only IEF keeps SPY frozen.
	if err := g.RestoreState("engine-state:joint:b", degraded("IEF"), event.EngineStateScopedVersion); err != nil {
		t.Fatal(err)
	}
	refusedFor(t, check(t, g, sellFrom147())[0], event.RefusedEngineDegraded)
	refusedFor(t, check(t, g, other)[0], event.RefusedEngineDegraded)

	if err := g.RestoreState("engine-state:joint:c", halted, event.EngineStateScopedVersion); err != nil {
		t.Fatal(err)
	}
	refusedFor(t, check(t, g, other)[0], event.RefusedEngineHalted)
	if err := g.RestoreState("engine-state:joint:d", degraded("SPY"), event.EngineStateScopedVersion); err == nil || g.State() != risklimit.StateHalted {
		t.Errorf("a Degraded record after a Halted one must be refused: %v, %s", err, g.State())
	}

	for name, bad := range map[string]struct {
		id      string
		p       event.EngineStatePayload
		version uint32
	}{
		"invalid":          {"engine-state:joint:x", event.EngineStatePayload{State: "dazed"}, event.EngineStateScopedVersion},
		"degraded at v1":   {"engine-state:joint:x", degraded("SPY"), event.EngineStateSchemaVersion},
		"risk limit at v1": {"engine-state:joint:x", halted, event.EngineStateSchemaVersion},
		"no envelope id":   {"", halted, event.EngineStateScopedVersion},
	} {
		n := gate(t, limits(), event.TradingModeDryRun)
		if err := n.RestoreState(bad.id, bad.p, bad.version); err == nil {
			t.Errorf("%s: restored", name)
		}
		if n.State() != risklimit.StateNormal || n.Incident() != "" {
			t.Errorf("%s: a refused record changes no state and names no incident", name)
		}
	}
}

// TestAnIncidentsSaleIsAttemptedOnce: ADR 0019's sale back to 98% (amended
// 2026-10-15) is attempted once per incident and never retried
// automatically. The gate keeps one attempt record per incident: the
// owner's approval of a fresh run restores it, and Sale consults and
// records it. An incident's attempt is restored once, before any order is
// checked, so a sale this run already attempted can never be restored as
// not attempted.
func TestAnIncidentsSaleIsAttemptedOnce(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", boosted())
	halted := halt(t, g)
	if s, ok := requestSale(t, g, event.SaleTriggerExit); !ok || s.Order == nil {
		t.Fatalf("the incident's first sale = %+v, %v; want an order", s, ok)
	}
	if err := g.RestoreSaleAttempt(halted.StateID, false, 0); err == nil {
		t.Error("an incident whose sale this run attempted was restored as not attempted")
	}
	if s, ok := requestSale(t, g, event.SaleTriggerExit); ok {
		t.Errorf("the incident's sale was attempted twice: %+v", s)
	}

	twice := gate(t, limits(), event.TradingModeDryRun)
	if err := twice.RestoreSaleAttempt("incident-1", false, 0); err != nil {
		t.Fatal(err)
	}
	if err := twice.RestoreSaleAttempt("incident-1", false, 0); err == nil {
		t.Error("an incident's attempt was restored twice")
	}
	if err := twice.RestoreSaleAttempt("", false, 0); err == nil {
		t.Error("an attempt was restored for no incident")
	}
}

// TestARestoredSaleAttemptIsReportedAsRestored: the gate reports the sale
// attempt the owner's approval restored, as restored, so a decision records
// it and a run restarted from the decision restores it (ADR 0026, point 2,
// "Order identity", and point 5); a gate that restored none reports the
// attempt of the incident in force as this run holds it, so its own attempt
// is recorded too and never made again after a restart (ADR 0019, amended
// 2026-10-15: one attempt), and a Normal gate that restored none reports
// none.
func TestARestoredSaleAttemptIsReportedAsRestored(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:1", boosted())
	if id, _, _, ok := g.RestoredSaleAttempt("SPY"); ok {
		t.Errorf("a Normal gate that restored no attempt reports %q", id)
	}
	halt(t, g)
	if id, attempted, _, ok := g.RestoredSaleAttempt("SPY"); !ok || id != g.Incident() || attempted {
		t.Errorf("a Halted gate before its sale reports %q %v %v, want the incident's, not attempted", id, attempted, ok)
	}
	if _, ok := requestSale(t, g, event.SaleTriggerExit); !ok {
		t.Fatal("setup: no sale")
	}
	if id, attempted, retired, ok := g.RestoredSaleAttempt("SPY"); !ok || id != g.Incident() || !attempted || retired != 0 {
		t.Errorf("a Halted gate after its own sale reports %q %v %d %v, want the incident's, attempted, none retired", id, attempted, retired, ok)
	}
	if g.RestoredIncident() != "" {
		t.Errorf("a gate that restored no attempt names %q restored", g.RestoredIncident())
	}
	if tag := g.SaleTag(event.SaleTriggerExit, "SPY"); tag != g.Incident() {
		t.Errorf("a Halted gate names sale tag %q, want the incident's %q", tag, g.Incident())
	}
	restored := gate(t, limits(), event.TradingModeDryRun)
	if err := restored.RestoreSaleAttempt("incident-1", true, 2); err != nil {
		t.Fatal(err)
	}
	if id, attempted, retired, ok := restored.RestoredSaleAttempt("SPY"); !ok || id != "incident-1" || !attempted || retired != 2 {
		t.Errorf("restored attempt %q %v %d %v, want incident-1, attempted, 2 retired", id, attempted, retired, ok)
	}
}

// TestAnApprovedIncidentRestoresItsState: a fresh run approved with an
// incident in force resumes in the incident's state and scope before any
// order is checked, under the same never-loosen rule as a recorded state
// (ADR 0019, amended 2026-09-24, "The state survives a restart"): Halted
// stays Halted, and a state that is neither Degraded with a scope nor Halted
// is refused, leaving the gate as it was.
func TestAnApprovedIncidentRestoresItsState(t *testing.T) {
	degraded := gate(t, limits(), event.TradingModeDryRun)
	if err := degraded.RestoreIncidentState("engine-state:joint:1", event.EngineStateDegraded, []string{"SPY"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if degraded.State() != risklimit.StateDegraded {
		t.Errorf("an approved Degraded incident leaves the gate %s", degraded.State())
	}
	halted := gate(t, limits(), event.TradingModeDryRun)
	if err := halted.RestoreIncidentState("engine-state:joint:1", event.EngineStateHalted, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if halted.State() != risklimit.StateHalted {
		t.Errorf("an approved Halted incident leaves the gate %s", halted.State())
	}
	if err := halted.RestoreIncidentState("engine-state:joint:1", event.EngineStateDegraded, []string{"SPY"}, nil, nil); err == nil || halted.State() != risklimit.StateHalted {
		t.Errorf("a Degraded incident loosened a Halted gate: %v, %s", err, halted.State())
	}
	for name, c := range map[string]struct {
		state string
		scope []string
	}{
		"normal":                 {risklimit.StateNormal, nil},
		"degraded with no scope": {event.EngineStateDegraded, nil},
		"halted with a scope":    {event.EngineStateHalted, []string{"SPY"}},
	} {
		n := gate(t, limits(), event.TradingModeDryRun)
		if err := n.RestoreIncidentState("engine-state:joint:1", c.state, c.scope, nil, nil); err == nil {
			t.Errorf("%s: restored", name)
		}
		if n.State() != risklimit.StateNormal {
			t.Errorf("%s: a refused incident changes no state", name)
		}
	}
}
