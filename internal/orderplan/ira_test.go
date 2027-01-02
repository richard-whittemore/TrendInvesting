package orderplan_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

const iraTag = "targets-decided:ira:2025-03-04"

// momentumDecision is a momentum decision before the glide path starts (b is
// 0), so each target is the momentum sleeve's alone.
func momentumDecision(targets ...event.TargetWeight) event.TargetsDecidedPayload {
	for i, t := range targets {
		targets[i].Shares = []event.SleeveShare{{Sleeve: event.SleeveMomentum, Weight: t.Weight}}
	}
	return event.TargetsDecidedPayload{
		AccountID: "ira", StrategyID: event.TargetWeightStrategyMomentum,
		DecisionTime: session, SessionPeriodEnd: session, Outcome: event.TargetsOutcomeDecided, Targets: targets,
		Momentum: event.MomentumFigures{CloseSession: "2025-03-04", TrendInstrument: "SPY", TrendCloses: 300, TrendClose: 110, TrendMean: 100},
		Glide:    event.GlideFigures{RebalanceSession: "2025-03-05", AgeMonths: 30 * 12},
	}
}

func iraInput(d event.TargetsDecidedPayload, netLiq float64, prices map[string]float64, held ...event.AccountPosition) orderplan.IRAInput {
	return orderplan.IRAInput{
		Tag: iraTag, Decision: d,
		Snapshot:        event.AccountPositionsSnapshotPayload{AccountID: "ira", AsOf: session, NetLiquidation: netLiq, Currency: "USD", Positions: held},
		ReferencePrices: prices, PriceBand: 0.05, RebalanceBand: 0.25,
	}
}

func planIRA(t *testing.T, in orderplan.IRAInput) orderplan.IRAPlan {
	t.Helper()
	plan, err := orderplan.PlanIRA(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range append(append([]event.OrderPlannedPayload(nil), plan.Sells...), plan.Buys...) {
		if err := o.Validate(); err != nil {
			t.Fatalf("planned order is invalid: %v", err)
		}
	}
	return plan
}

type leg struct {
	instrument string
	side       string
	quantity   int64
}

func legs(orders []event.OrderPlannedPayload) []leg {
	out := make([]leg, len(orders))
	for i, o := range orders {
		out[i] = leg{o.InstrumentID, o.Side, o.Quantity}
	}
	return out
}

func sameLegs(t *testing.T, label string, got []event.OrderPlannedPayload, want ...leg) {
	t.Helper()
	g := legs(got)
	if len(g) != len(want) {
		t.Fatalf("%s: got %v, want %v", label, g, want)
	}
	for i := range want {
		if g[i] != want[i] {
			t.Fatalf("%s: got %v, want %v", label, g, want)
		}
	}
}

func TestIRABandAtExactlyAQuarterOfTheTargetDoesNotTrade(t *testing.T) {
	// V 10,000, price 10: 625 shares is 0.625 against a target of 0.5, off by
	// exactly 0.125 = 0.25 x 0.5, which is not strictly greater: no trade.
	d := momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.5})
	prices := map[string]float64{"AAA": 10}
	at := planIRA(t, iraInput(d, 10000, prices, event.AccountPosition{InstrumentID: "AAA", Quantity: 625}))
	sameLegs(t, "at the band", at.Sells)
	sameLegs(t, "at the band", at.Buys)
	// 626 shares is 0.626, past the band: sell back to 500 shares.
	past := planIRA(t, iraInput(d, 10000, prices, event.AccountPosition{InstrumentID: "AAA", Quantity: 626}))
	sameLegs(t, "past the band", past.Sells, leg{"AAA", event.OrderSideSell, 126})
	// 375 shares is 0.375, exactly at the band below: no trade; 374 buys 126.
	below := planIRA(t, iraInput(d, 10000, prices, event.AccountPosition{InstrumentID: "AAA", Quantity: 375}))
	sameLegs(t, "at the band below", below.Buys)
	under := planIRA(t, iraInput(d, 10000, prices, event.AccountPosition{InstrumentID: "AAA", Quantity: 374}))
	sameLegs(t, "past the band below", under.Buys, leg{"AAA", event.OrderSideBuy, 126})
}

func TestIRAEntriesExitsAndSellsFirstInInstrumentOrder(t *testing.T) {
	// Held: CCC (no target: exit), DDD (on target). Targeted: AAA (new), BBB
	// (new), DDD, and IEF. Prices are chosen so every quantity is exact.
	d := momentumDecision(
		event.TargetWeight{InstrumentID: "AAA", Weight: 0.25}, event.TargetWeight{InstrumentID: "BBB", Weight: 0.24},
		event.TargetWeight{InstrumentID: "DDD", Weight: 0.25}, event.TargetWeight{InstrumentID: "IEF", Weight: 0.24},
	)
	prices := map[string]float64{"AAA": 50, "BBB": 30, "CCC": 20, "DDD": 25, "IEF": 100}
	plan := planIRA(t, iraInput(d, 10000, prices,
		event.AccountPosition{InstrumentID: "CCC", Quantity: 40}, event.AccountPosition{InstrumentID: "DDD", Quantity: 100}))
	sameLegs(t, "sells", plan.Sells, leg{"CCC", event.OrderSideSell, 40})
	// AAA 0.25 x 10,000 / 50 = 50; BBB 2,400 / 30 = 80; IEF 2,400 / 100 = 24.
	sameLegs(t, "buys", plan.Buys, leg{"AAA", event.OrderSideBuy, 50}, leg{"BBB", event.OrderSideBuy, 80}, leg{"IEF", event.OrderSideBuy, 24})
	exit := plan.Sells[0]
	if exit.TargetWeight != 0 || exit.HeldQuantity != 40 || exit.LimitPrice != 19 || exit.Phase != event.OrderSideSell {
		t.Errorf("exit: %+v", exit)
	}
	if exit.ClientOrderID != orderplan.ClientOrderID(iraTag, "CCC", event.OrderSideSell) {
		t.Errorf("exit client order ID %s is not derived from tag, instrument and phase", exit.ClientOrderID)
	}
	if plan.Buys[0].LimitPrice != 52.5 || plan.Buys[0].ReferencePrice != 50 {
		t.Errorf("entry limit %v, want the band's edge 52.5", plan.Buys[0].LimitPrice)
	}
}

func TestIRAPlanWithNoSellsHasOnlyBuys(t *testing.T) {
	// An account holding only cash: every target is a buy, there is no sell
	// phase, so the buys are planned at once.
	d := momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.49}, event.TargetWeight{InstrumentID: "IEF", Weight: 0.49})
	plan := planIRA(t, iraInput(d, 1000, map[string]float64{"AAA": 7, "IEF": 98}))
	sameLegs(t, "sells", plan.Sells)
	// AAA: 490 at 7 is 70 shares; IEF: 490 at 98 is 5.
	sameLegs(t, "buys", plan.Buys, leg{"AAA", event.OrderSideBuy, 70}, leg{"IEF", event.OrderSideBuy, 5})
}

func TestWholeShareIRARejectsNegativeWorkingSells(t *testing.T) {
	d := momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.1})
	in := iraInput(d, 10000, map[string]float64{"AAA": 10}, event.AccountPosition{InstrumentID: "AAA", Quantity: 500})
	in.WorkingSells = map[string]int64{"AAA": -1}
	plan, err := orderplan.PlanIRA(in)
	if err == nil || !strings.Contains(err.Error(), "working sells of AAA must not be negative") {
		t.Fatalf("negative working sells: got sells %v, error %v", legs(plan.Sells), err)
	}
}

func TestIRANeverSellsBeyondTheHoldingNetOfWorkingSells(t *testing.T) {
	d := momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.1})
	in := iraInput(d, 10000, map[string]float64{"AAA": 10, "BBB": 10},
		event.AccountPosition{InstrumentID: "AAA", Quantity: 500}, event.AccountPosition{InstrumentID: "BBB", Quantity: 30})
	// 120 AAA are already in working sells and 30 BBB in a cancel-pending one,
	// which may still execute: AAA can sell 380 (not 400), BBB nothing.
	in.WorkingSells = map[string]int64{"AAA": 120, "BBB": 30}
	plan := planIRA(t, in)
	sameLegs(t, "sells", plan.Sells, leg{"AAA", event.OrderSideSell, 380})
	if len(plan.Skipped) != 1 || plan.Skipped[0].InstrumentID != "BBB" || plan.Skipped[0].Reason != event.OrderSkippedHeldByWorkingSells || plan.Skipped[0].Shares != 30 {
		t.Errorf("skipped %+v", plan.Skipped)
	}
}

// TestSellHeldBackReadsWhatThePlannerCut: the planned sell's own figures say
// whether it was cut for working sells and by how many shares, for an exit
// and a reduction, in whole shares and in ticks (ADR 0026, point 2.5).
func TestSellHeldBackReadsWhatThePlannerCut(t *testing.T) {
	// 500 AAA worth 50% of the account go to 10%: 400 to sell. 30 BBB exit.
	for name, c := range map[string]struct {
		unit      int64
		increment string
		working   map[string]int64
		counted   map[string]int64
	}{
		"none working":                        {1, "", nil, map[string]int64{}},
		"working beside the reduction":        {1, "", map[string]int64{"AAA": 100}, map[string]int64{}},
		"both cut":                            {1, "", map[string]int64{"AAA": 120, "BBB": 1}, map[string]int64{"AAA": 120, "BBB": 1}},
		"ticks, none working":                 {event.FractionalQuantityScale, "", nil, map[string]int64{}},
		"ticks, working beside the reduction": {event.FractionalQuantityScale, "", map[string]int64{"AAA": 1000000}, map[string]int64{}},
		"ticks, both cut":                     {event.FractionalQuantityScale, "", map[string]int64{"AAA": 1000001, "BBB": 1}, map[string]int64{"AAA": 1000001, "BBB": 1}},
		// A count between two increments leaves the sell rounded down, so
		// the count read back is rounded up to the increment.
		"quarter shares": {event.FractionalQuantityScale, "0.25", map[string]int64{"BBB": 1}, map[string]int64{"BBB": 2500}},
	} {
		t.Run(name, func(t *testing.T) {
			d := momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.1})
			in := iraInput(d, 10000, map[string]float64{"AAA": 10, "BBB": 10},
				event.AccountPosition{InstrumentID: "AAA", Quantity: 500 * c.unit}, event.AccountPosition{InstrumentID: "BBB", Quantity: 30 * c.unit})
			if c.unit != 1 {
				in.QuantityScale, in.Snapshot.QuantityScale, in.Decision.QuantityScale = c.unit, c.unit, c.unit
			}
			in.FractionalIncrement, in.WorkingSells = c.increment, c.working
			plan := planIRA(t, in)
			if len(plan.Sells) != 2 {
				t.Fatalf("setup: sells %+v, want two", plan.Sells)
			}
			for _, o := range plan.Sells {
				counted, cut := orderplan.SellHeldBack(o)
				want, wantCut := c.counted[o.InstrumentID]
				if counted != want || cut != wantCut {
					t.Errorf("%s: counted %d, cut %t; want %d, %t", o.InstrumentID, counted, cut, want, wantCut)
				}
			}
		})
	}
	if _, cut := orderplan.SellHeldBack(buy("AAA", 5, 10)); cut {
		t.Error("a buy read as cut")
	}
	bad := event.OrderPlannedPayload{Side: event.OrderSideSell, Quantity: 1, HeldQuantity: 2, QuantityScale: event.FractionalQuantityScale, FractionalIncrement: "0.3", NetLiquidation: 1, ReferencePrice: 1}
	if counted, cut := orderplan.SellHeldBack(bad); counted != 1 || !cut {
		t.Errorf("an increment that does not divide a share hid a cut: counted %d, cut %t", counted, cut)
	}
}

// TestIRAZeroTargetNotHeldIsNoTrade: a target of 0 on a name not held (a
// momentum name with the whole book in the bond sleeve) is neither ordered
// nor recorded as skipped: there is nothing to trade.
func TestIRAZeroTargetNotHeldIsNoTrade(t *testing.T) {
	d := momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0}, event.TargetWeight{InstrumentID: "BBB", Weight: 0.5})
	plan := planIRA(t, iraInput(d, 1000, map[string]float64{"AAA": 7, "BBB": 7}))
	sameLegs(t, "buys", plan.Buys, leg{"BBB", event.OrderSideBuy, 71})
	if len(plan.Sells) != 0 || len(plan.Skipped) != 0 {
		t.Errorf("sells %v skipped %+v", legs(plan.Sells), plan.Skipped)
	}
}

func TestIRARoundsTowardZero(t *testing.T) {
	// 0.33 x 1000 / 7 = 47.14 -> 47; a held name 0.2 below its target by more
	// than the band: (0.5 x 1000 - 30 x 7) / 7 = 41.43 -> 41.
	d := momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.33}, event.TargetWeight{InstrumentID: "BBB", Weight: 0.5})
	plan := planIRA(t, iraInput(d, 1000, map[string]float64{"AAA": 7, "BBB": 7}, event.AccountPosition{InstrumentID: "BBB", Quantity: 30}))
	sameLegs(t, "buys", plan.Buys, leg{"AAA", event.OrderSideBuy, 47}, leg{"BBB", event.OrderSideBuy, 41})
	// A target worth less than one share orders nothing, and says so:
	// 0.001 x 1000 / 7 = 0.14 of a share.
	tiny := planIRA(t, iraInput(momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.001}), 1000, map[string]float64{"AAA": 7}))
	sameLegs(t, "tiny", tiny.Buys)
	if len(tiny.Skipped) != 1 {
		t.Fatalf("skipped %+v", tiny.Skipped)
	}
	sk := tiny.Skipped[0]
	if sk.InstrumentID != "AAA" || sk.Side != event.OrderSideBuy || sk.Reason != event.OrderSkippedBelowOneShare ||
		sk.Shares != float64(0.001*1000)/7 || sk.Tag != iraTag || sk.ClientOrderID != orderplan.ClientOrderID(iraTag, "AAA", event.OrderSideBuy) {
		t.Errorf("skipped %+v", sk)
	}
	if err := sk.Validate(); err != nil {
		t.Error(err)
	}
	// A held name past the band by less than one share: one share at $120 is
	// 0.12 against a 0.2 target, 0.08 off, past the band's 0.05, and
	// (0.2 x 1000 - 120) / 120 = 0.67 of a share to buy.
	band := planIRA(t, iraInput(momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.2}), 1000, map[string]float64{"AAA": 120},
		event.AccountPosition{InstrumentID: "AAA", Quantity: 1}))
	if len(band.Buys) != 0 || len(band.Skipped) != 1 || band.Skipped[0].HeldQuantity != 1 {
		t.Errorf("band trade under a share: buys %v skipped %+v", legs(band.Buys), band.Skipped)
	}
}

func TestIRAPlannerRefusesMalformedInput(t *testing.T) {
	good := iraInput(momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.5}), 1000, map[string]float64{"AAA": 10})
	for name, c := range map[string]struct {
		mutate func(*orderplan.IRAInput)
		want   string
	}{
		"invalid decision": {func(in *orderplan.IRAInput) { in.Decision.AccountID = "" }, "account"},
		"invalid snapshot": {func(in *orderplan.IRAInput) { in.Snapshot.Currency = "" }, "currency"},
		"untagged":         {func(in *orderplan.IRAInput) { in.Tag = "" }, "tagged"},
		"withheld": {func(in *orderplan.IRAInput) {
			in.Decision.Outcome, in.Decision.Targets = event.TargetsOutcomeWithheld, nil
			in.Decision.WithheldReason, in.Decision.Detail = event.WithheldMissingUniverse, "none"
		}, "not a momentum rebalance"},
		"other account": {func(in *orderplan.IRAInput) { in.Snapshot.AccountID = "joint" }, "cannot value"},
		"price band":    {func(in *orderplan.IRAInput) { in.PriceBand = 0 }, "band"},
		"rebalance":     {func(in *orderplan.IRAInput) { in.RebalanceBand = 1 }, "band"},
		"short": {func(in *orderplan.IRAInput) {
			in.Snapshot.Positions = []event.AccountPosition{{InstrumentID: "AAA", Quantity: -1}}
		}, "short"},
		"no price": {func(in *orderplan.IRAInput) { in.ReferencePrices = nil }, "reference price"},
		"huge": {func(in *orderplan.IRAInput) {
			in.ReferencePrices = map[string]float64{"AAA": 1e-300}
		}, "cannot be ordered"},
	} {
		t.Run(name, func(t *testing.T) {
			in := good
			c.mutate(&in)
			if _, err := orderplan.PlanIRA(in); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v does not mention %q", err, c.want)
			}
		})
	}
}

func TestBuysAreCostedAtTheBandEdgePlusFees(t *testing.T) {
	// $980 at a $98 close is 10 shares; at the 5% band's edge, $102.90, they
	// cost $1,029 before fees, and $1,030 with a $1 fee allowance.
	d := momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.98})
	plan := planIRA(t, iraInput(d, 1000, map[string]float64{"AAA": 98}))
	sameLegs(t, "buy", plan.Buys, leg{"AAA", event.OrderSideBuy, 10})
	if got := orderplan.BuyReservation(plan.Buys[0], 0); got != 1029 {
		t.Errorf("worst-case cost = %v, want 1029", got)
	}
	if got := orderplan.BuyReservation(plan.Buys[0], 1); got != 1030 {
		t.Errorf("worst-case cost with fees = %v, want 1030", got)
	}
	// With $1,000 of cash the $1,029 does not fit: scaled by 1000/1029 to
	// 9.7 -> 9 shares, $926.10.
	kept, _, scale := orderplan.ScaleBuys(plan.Buys, 1000, 0)
	sameLegs(t, "scaled", kept, leg{"AAA", event.OrderSideBuy, 9})
	if scale != 1000.0/1029 {
		t.Errorf("scale = %v", scale)
	}
}

func buy(id string, quantity int64, limit float64) event.OrderPlannedPayload {
	return event.OrderPlannedPayload{InstrumentID: id, Side: event.OrderSideBuy, Quantity: quantity, LimitPrice: limit}
}

func TestScaleBuys(t *testing.T) {
	buys := []event.OrderPlannedPayload{buy("AAA", 10, 10), buy("BBB", 3, 100), buy("CCC", 1, 50)}
	// Total 100 + 300 + 50 = 450.
	fit, none0, scale := orderplan.ScaleBuys(buys, 450, 0)
	sameLegs(t, "exactly fits", fit, leg{"AAA", event.OrderSideBuy, 10}, leg{"BBB", event.OrderSideBuy, 3}, leg{"CCC", event.OrderSideBuy, 1})
	if scale != 1 || len(none0) != 0 {
		t.Errorf("scale = %v, want 1, skipping %v", scale, none0)
	}
	// Half the budget: 5 AAA, 1.5 -> 1 BBB, 0.5 -> 0 CCC, which is recorded
	// as skipped with the half share it was scaled to, never dropped silently.
	half, skipped, _ := orderplan.ScaleBuys(buys, 225, 0)
	sameLegs(t, "half", half, leg{"AAA", event.OrderSideBuy, 5}, leg{"BBB", event.OrderSideBuy, 1})
	if len(skipped) != 1 || skipped[0].InstrumentID != "CCC" || skipped[0].Reason != event.OrderSkippedScaledBelowOneShare || skipped[0].Shares != 0.5 || skipped[0].Scale != 0.5 {
		t.Errorf("skipped %+v", skipped)
	}
	// With $10 fees each the total is 480; at a budget of 240 the ADR's
	// scale 0.5 gives 5 AAA (60) + 1 BBB (110) + 0 CCC = 170, which fits.
	fees, _, s := orderplan.ScaleBuys(buys, 240, 10)
	sameLegs(t, "fees", fees, leg{"AAA", event.OrderSideBuy, 5}, leg{"BBB", event.OrderSideBuy, 1})
	if s != 0.5 {
		t.Errorf("scale = %v, want 0.5", s)
	}
	// One buy of 10 at 10 with $50 fees costs 150; budget 100 gives the
	// ADR's scale 2/3 -> 6 shares, 110, over budget; the fee-aware scale
	// (100 - 50) / 100 = 0.5 -> 5 shares, exactly 100.
	tight, _, s2 := orderplan.ScaleBuys([]event.OrderPlannedPayload{buy("AAA", 10, 10)}, 100, 50)
	sameLegs(t, "fee-aware", tight, leg{"AAA", event.OrderSideBuy, 5})
	if s2 != 0.5 {
		t.Errorf("fee-aware scale = %v, want 0.5", s2)
	}
	// No cash, or a debit: nothing is bought.
	for _, budget := range []float64{0, -100} {
		none, skipped, s := orderplan.ScaleBuys(buys, budget, 1)
		if len(none) != 0 || s != 0 || len(skipped) != len(buys) {
			t.Errorf("budget %v kept %v at scale %v", budget, legs(none), s)
		}
	}
}

func TestBudgetCarriedThroughReleasesAndPartialFills(t *testing.T) {
	b := orderplan.NewBudget(1000)
	b.AddProceeds(200)
	if b.Remaining() != 1200 {
		t.Fatalf("start + proceeds = %v", b.Remaining())
	}
	b.Release("tw-a", 525) // 5 at a 105 limit
	b.Release("tw-b", 300)
	if b.Remaining() != 375 {
		t.Fatalf("after two releases = %v, want 375", b.Remaining())
	}
	// A partial fill of a at 100 (2 shares, 200 + 1 commission) releases
	// nothing while the rest still works.
	if !b.Fill("tw-a", 201) {
		t.Fatal("tw-a was released")
	}
	if b.Remaining() != 375 {
		t.Errorf("a partial fill released cash while the rest works: %v", b.Remaining())
	}
	// Cancelling the rest releases the unspent 324.
	if !b.Close("tw-a") {
		t.Fatal("tw-a was released")
	}
	if b.Remaining() != 699 {
		t.Errorf("after the cancel = %v, want 1200 - 201 - 300 = 699", b.Remaining())
	}
	// A fill above the worst case (it cannot happen at a limit, but fees may
	// exceed the allowance) commits what was spent.
	b.Fill("tw-b", 310)
	if b.Remaining() != 689 {
		t.Errorf("an overspent buy commits its spend: %v", b.Remaining())
	}
	if b.Fill("tw-z", 1) || b.Close("tw-z") {
		t.Error("an unreleased buy cannot fill or close")
	}
}

// TestBudgetLosesCashANewerSnapshotCannotExplain encodes ADR 0026 point 2,
// "Budget" (line 104: buys are funded from cash on hand plus cash realised by
// the sells): cash the account no longer has comes out of what the buys may
// commit, alongside the proceeds and commitments.
func TestBudgetLosesCashANewerSnapshotCannotExplain(t *testing.T) {
	b := orderplan.NewBudget(1000)
	b.AddProceeds(500)
	b.Remove(300)
	if got := b.Remaining(); got != 1200 {
		t.Fatalf("remaining %v, want 1200", got)
	}
	b.Release("tw-a", 200)
	if got := b.Remaining(); got != 1000 {
		t.Fatalf("remaining %v after a release, want 1000", got)
	}
}

// keptOneLotShort marks the decision's AAA a held pick D7-L keeps one lot
// short (ADR 0026, point 2, "D7-L", amended 2026-10-18).
func keptOneLotShort(d event.TargetsDecidedPayload, weight float64) event.TargetsDecidedPayload {
	d.Momentum.UniverseMembers = 1
	d.Momentum.MinimumLot = event.MinimumLotFigures{NetLiquidation: 10000, MomentumScale: 1}
	d.Momentum.Names = []event.MomentumName{{
		InstrumentID: "AAA", UniverseRank: 1, Status: event.MomentumStatusHeldOneLotShort, Weight: weight,
		OneShare: 5000, TargetValue: weight * 10000, HeldQuantity: 3, HeldValue: 15000, HeldShare: 1.5,
	}}
	return d
}

// TestIRAKeepsANameHeldAtExactlyOneShare: a name kept one lot short needs
// the account to hold at least one share of it (docs/manual/
// momentum-minimum-lot.md, "A stock the account already holds is kept, not
// sold"); one share is enough, so the planner keeps it and places no order.
func TestIRAKeepsANameHeldAtExactlyOneShare(t *testing.T) {
	d := keptOneLotShort(momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.1}), 0.1)
	plan := planIRA(t, iraInput(d, 10000, map[string]float64{"AAA": 5000},
		event.AccountPosition{InstrumentID: "AAA", Quantity: 1}))
	sameLegs(t, "sells", plan.Sells)
	sameLegs(t, "buys", plan.Buys)
}

// TestIRAPlacesNoOrderForAHeldNameKeptOneLotShort: AAA is held, 3 shares at
// $5,000 against a target of $1,000. Past the band the planner would sell 2
// shares; kept one lot short it places no order and records no skip, while
// BBB, held with no target, is still sold in full.
func TestIRAPlacesNoOrderForAHeldNameKeptOneLotShort(t *testing.T) {
	d := keptOneLotShort(momentumDecision(event.TargetWeight{InstrumentID: "AAA", Weight: 0.1}), 0.1)
	prices := map[string]float64{"AAA": 5000, "BBB": 10}
	plan := planIRA(t, iraInput(d, 10000, prices,
		event.AccountPosition{InstrumentID: "AAA", Quantity: 3}, event.AccountPosition{InstrumentID: "BBB", Quantity: 50}))
	sameLegs(t, "sells", plan.Sells, leg{"BBB", event.OrderSideSell, 50})
	sameLegs(t, "buys", plan.Buys)
	if len(plan.Skipped) != 0 {
		t.Errorf("skipped %+v", plan.Skipped)
	}
	// The decision says the account holds AAA; a snapshot that holds none
	// disagrees with it, which is a defect in the caller.
	if _, err := orderplan.PlanIRA(iraInput(d, 10000, prices)); err == nil || !strings.Contains(err.Error(), "kept one lot short") {
		t.Errorf("a kept name not held: %v", err)
	}
}

// TestExhaustedBudgetCommitsNothing encodes ADR 0019, points 2 and 3, and
// ADR 0026, point 2, "Budget": a budget whose pending cash increases cannot
// be summed funds no buy. Exhausting it leaves nothing to commit exactly,
// not by subtracting the remainder in floating point, and later proceeds
// do not refill it. All figures are synthetic.
func TestExhaustedBudgetCommitsNothing(t *testing.T) {
	t.Run("float residue", func(t *testing.T) {
		b := orderplan.NewBudget(92233720368547200)
		b.Remove(92233720368547200 - 72057594037927928)
		b.AddProceeds(16)
		b.Exhaust()
		if got := b.Remaining(); got > 0 {
			t.Fatalf("remaining %v after exhausting, want none", got)
		}
		b.AddProceeds(16)
		if got := b.Remaining(); got > 0 {
			t.Fatalf("remaining %v after proceeds following exhaustion, want none", got)
		}
	})
	t.Run("positive cash buffer", func(t *testing.T) {
		b := orderplan.NewBudget(10000)
		b.Exhaust()
		b.WithholdCashBuffer(100)
		b.AddProceeds(5000)
		if got := b.Remaining(); got != 0 {
			t.Fatalf("remaining %v with a buffer, want 0", got)
		}
	})
	t.Run("already negative stays negative", func(t *testing.T) {
		b := orderplan.NewBudget(100)
		b.Release("tw-a", 300)
		b.Exhaust()
		if got := b.Remaining(); got != -200 {
			t.Fatalf("remaining %v, want the -200 already overcommitted", got)
		}
		b.AddProceeds(1000)
		if got := b.Remaining(); got != 0 {
			t.Fatalf("remaining %v after proceeds, want 0: proceeds never refill an exhausted budget", got)
		}
	})
}
