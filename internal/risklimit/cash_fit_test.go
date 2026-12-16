package risklimit_test

import (
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// iraBuyAt is iraOrder's buy with the limit price given, its reference price
// under it by the 5% band, and a net liquidation no other limit binds at.
func iraBuyAt(id string, shares int64, limit float64) event.OrderPlannedPayload {
	p := iraOrder(id, event.OrderSideBuy, shares).Planned
	p.ReferencePrice, p.LimitPrice, p.NetLiquidation = limit/1.05, limit, 1e7
	return p
}

// inFractionalUnits is buys under ADR 0026 D7-F at a one-share increment.
func inFractionalUnits(buys []event.OrderPlannedPayload) []event.OrderPlannedPayload {
	out := make([]event.OrderPlannedPayload, len(buys))
	for i, p := range buys {
		p.Quantity *= event.FractionalQuantityScale
		p.QuantityScale = event.FractionalQuantityScale
		p.FractionalIncrement = "1"
		p.RoundingSlack = event.DefaultRoundingSlack
		out[i] = p
	}
	return out
}

func gatePlan(buys []event.OrderPlannedPayload) []risklimit.Order {
	plan := make([]risklimit.Order, len(buys))
	for i, b := range buys {
		plan[i] = risklimit.Order{PlanID: "order-planned:" + b.ClientOrderID, Planned: b, Mark: b.ReferencePrice, MarkSet: true}
	}
	return plan
}

// TestTheGateReleasesEveryBuyTheBudgetFitKept runs a basket whose worst-case
// cost is its budget to the cent through orderplan.ScaleBuys and then the
// gate (ADR 0026, point 2, "Scaling", and point 3). Both read the same cash,
// so a buy the fit kept is never refused as insufficient-cash, which would
// degrade the account.
func TestTheGateReleasesEveryBuyTheBudgetFitKept(t *testing.T) {
	const fees = 2
	// 23 x 121.43 + 2 = 2,794.89 and 18 x 187.20 + 2 = 3,371.60.
	whole := []event.OrderPlannedPayload{iraBuyAt("AAA", 23, 121.43), iraBuyAt("BBB", 18, 187.20)}
	for name, tc := range map[string]struct {
		gate   *risklimit.Gate
		scale  int64
		buys   []event.OrderPlannedPayload
		budget float64
	}{
		"whole shares (D7-L)":                     {iraGate(t, fees), 0, whole, 6166.49},
		"fractional units, one-share step (D7-F)": {fractionalGate(t, fees), event.FractionalQuantityScale, inFractionalUnits(whole), 6166.69},
	} {
		t.Run(name, func(t *testing.T) {
			kept, _, _ := orderplan.ScaleBuys(tc.buys, tc.budget, fees)
			if len(kept) != len(tc.buys) {
				t.Fatalf("the fit kept %d of %d buys", len(kept), len(tc.buys))
			}
			for _, out := range checkBook(t, tc.gate, risklimit.Book{QuantityScale: tc.scale, CashAvailable: tc.budget}, gatePlan(kept)...) {
				released(t, out)
			}
		})
	}
}

// TestCashAvailableIsRecordedBySubtraction: the released buy at the boundary
// records the cash left after the buys before it as it always has, so its
// cost can read a hair above it; what is decided is the committed sum
// against the starting cash (ADR 0026, point 2, "Scaling").
func TestCashAvailableIsRecordedBySubtraction(t *testing.T) {
	cash := 6166.49
	buys := []event.OrderPlannedPayload{iraBuyAt("AAA", 23, 121.43), iraBuyAt("BBB", 18, 187.20)}
	first, second := orderplan.BuyReservation(buys[0], 2), orderplan.BuyReservation(buys[1], 2)
	out := checkBook(t, iraGate(t, 2), risklimit.Book{CashAvailable: cash}, gatePlan(buys)...)
	released(t, out[1])
	if f := out[1].Released.Figures; f.CashAvailable != cash-first || f.BuyCost != second || !(second > cash-first) {
		t.Errorf("recorded cost %v against %v, want %v against %v", f.BuyCost, f.CashAvailable, second, cash-first)
	}
}

// TestTheGateRefusesABasketWhoseSumPassesTheCash gives the gate 7 at 1.03 and
// 26 at 3.09 with $2 fees against 91.55, a basket the fit no longer keeps:
// 9.21 + 82.34 sums to a hair above 91.55, so the second buy is refused
// although the cash recorded by subtraction would hold it, and the detail
// says what was compared.
func TestTheGateRefusesABasketWhoseSumPassesTheCash(t *testing.T) {
	out := checkBook(t, iraGate(t, 2), risklimit.Book{CashAvailable: 91.55}, gatePlan([]event.OrderPlannedPayload{iraBuyAt("AAA", 7, 1.03), iraBuyAt("BBB", 26, 3.09)})...)
	released(t, out[0])
	refusedFor(t, out[1], event.RefusedInsufficientCash)
	const want = "worst-case cost 82.34 with the 9.21 released before it exceeds the cash of 91.55; an IRA never borrows"
	if out[1].Refused.Detail != want {
		t.Errorf("detail %q, want %q", out[1].Refused.Detail, want)
	}
}

// TestNaNCashReleasesNothing: a buy is released only when its cost is known
// to fit, and no comparison with NaN is true (ADR 0026, point 3; fail
// closed).
func TestNaNCashReleasesNothing(t *testing.T) {
	g := iraGate(t, 2)
	out, err := g.Check(risklimit.Book{CashAvailable: math.NaN(), At: now(g)}, gatePlan([]event.OrderPlannedPayload{iraBuyAt("AAA", 1, 10), iraBuyAt("BBB", 1, 10)}))
	if err != nil {
		t.Fatal(err)
	}
	for i, o := range out {
		if o.Released != nil || o.Refused == nil {
			t.Fatalf("buy %d of NaN cash was released: %+v", i+1, o)
		}
	}
	if out[0].Refused.Reason != event.RefusedInsufficientCash {
		t.Errorf("refused as %s, want %s", out[0].Refused.Reason, event.RefusedInsufficientCash)
	}
}

// TestTheGateNeverRefusesABasketTheFitPassed puts synthetic baskets through
// the fit and then the gate on both paths, with the budget at the basket's
// cost to the cent, at a scaled basket's cost to the cent, and at random
// cents (ADR 0026, point 2, "Scaling"). No buy the fit kept is refused, the
// exact decimal cost of what is released is within the cash but for float
// error far below a cent, and every skip is a valid record.
func TestTheGateNeverRefusesABasketTheFitPassed(t *testing.T) {
	r := rand.New(rand.NewSource(383))
	ids := []string{"AAA", "BBB", "CCC", "DDD"}
	floatError := big.NewRat(1, 1_000_000)
	for range 500 {
		fees := []float64{0, 1, 2, 0.35}[r.Intn(4)]
		whole := make([]event.OrderPlannedPayload, 1+r.Intn(len(ids)))
		for i := range whole {
			whole[i] = iraBuyAt(ids[i], int64(1+r.Intn(30)), float64(100+r.Intn(20000))/100)
		}
		for _, fractional := range []bool{false, true} {
			buys, scale := whole, int64(0)
			if fractional {
				buys, scale = inFractionalUnits(whole), event.FractionalQuantityScale
			}
			total := 0.0
			for _, b := range buys {
				total += orderplan.BuyReservation(b, fees)
			}
			doubled := make([]event.OrderPlannedPayload, len(buys))
			for i, b := range buys {
				doubled[i] = b
				doubled[i].Quantity *= 2
			}
			cents := math.Round(total*100) / 100
			for _, tc := range []struct {
				buys   []event.OrderPlannedPayload
				budget float64
			}{{buys, cents}, {doubled, cents}, {buys, float64(r.Intn(int(total*100)+200)) / 100}} {
				kept, skipped, _ := orderplan.ScaleBuys(tc.buys, tc.budget, fees)
				if len(kept)+len(skipped) != len(tc.buys) {
					t.Fatalf("kept %d and skipped %d of %d buys", len(kept), len(skipped), len(tc.buys))
				}
				for _, s := range skipped {
					if err := s.Validate(); err != nil {
						t.Fatalf("budget %v, fees %v: %v", tc.budget, fees, err)
					}
				}
				gate := iraGate(t, fees)
				if fractional {
					gate = fractionalGate(t, fees)
				}
				committed := new(big.Rat)
				for i, out := range checkBook(t, gate, risklimit.Book{QuantityScale: scale, CashAvailable: tc.budget}, gatePlan(kept)...) {
					if out.Released == nil {
						t.Fatalf("budget %v, fees %v, fractional %v: the fit kept %+v and the gate refused it: %s", tc.budget, fees, fractional, kept[i], out.Refused.Detail)
					}
					cost, err := event.BuyReservation(kept[i].Quantity, kept[i].QuantityScale, kept[i].LimitPrice, fees, kept[i].RoundingSlack)
					if err != nil {
						t.Fatal(err)
					}
					committed.Add(committed, cost)
				}
				if over := committed.Sub(committed, event.DecimalRat(tc.budget)); over.Cmp(floatError) > 0 {
					t.Fatalf("budget %v, fees %v: released %s over the cash", tc.budget, fees, over.FloatString(9))
				}
			}
		}
	}
}
