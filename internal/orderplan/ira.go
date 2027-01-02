package orderplan

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// IRAInput is what an IRA's rebalance plans from: the decision and the ID of
// the envelope that carried it, the account snapshot as of the previous close,
// each held or targeted instrument's raw previous close (ADR 0004), the
// configured price band and rebalance band, and the shares of each
// instrument already being sold that the snapshot still shows as held
// (risklimit.Gate.PendingSells), cancel-pending sells included, since they
// may still execute. WorkingSells and the snapshot's holdings are in
// QuantityScale's units.
type IRAInput struct {
	Tag             string
	Decision        event.TargetsDecidedPayload
	Snapshot        event.AccountPositionsSnapshotPayload
	ReferencePrices map[string]float64
	PriceBand       float64
	RebalanceBand   float64
	WorkingSells    map[string]int64
	// QuantityScale is zero for D7-L or 10000 for D7-F ticks (ADR 0026).
	QuantityScale       int64
	FractionalIncrement string
}

// IRAPlan is a rebalance's two phases, each in ascending instrument ID. Buys
// are sized from the previous close and not yet budgeted: they are planned
// only once every sell is terminal, or at once when there are no sells
// (ADR 0026, point 2, "IRA execution"); ScaleBuys budgets them.
//
// Skipped records each trade the plan sized but cannot order, because
// rounding toward zero to the configured share increment leaves none, or a sell's holding is
// all in working sells: no planned trade disappears silently.
type IRAPlan struct {
	Sells   []event.OrderPlannedPayload
	Buys    []event.OrderPlannedPayload
	Skipped []event.OrderSkippedPayload
}

// PlanIRA plans an IRA's momentum rebalance (ADR 0026, point 2, "Momentum
// and bond book"; defensive_v2.py:383-405), valued at net liquidation V,
// holdings q and raw previous closes p:
//  1. the union of held and targeted instruments, in ascending instrument ID;
//  2. held with no target (or a target of 0): sell the whole holding;
//  3. not held, with a target T: buy T x V / p shares, rounded down to the configured increment;
//  4. held with a target: trade only if |q x p / V - T| > band x T, strictly,
//     then (T x V - q x p) / p shares, rounded toward zero to the increment;
//  5. no sell exceeds the holding minus the working and pending sells
//     (WorkingSells; point 2.5). An earlier rebalance's order still working
//     withholds the whole decision before it is planned (point 5), so this
//     nets what that rule does not see, such as a sell placed by hand;
//  6. sells first, then buys.
//
// A trade that rounds to no share, or a sell with nothing left after the
// working sells, is recorded in Skipped with the shares the rule asked for.
//
// D7-F uses the configured fractional increment; D7-L rounds to whole shares.
// Whole shares rounded toward zero are D7-L's rounding; D7-L's substitution of
// a pick whose one share exceeds its target is the momentum rule's, not this.
// A held pick the decision records kept one lot short
// (event.MomentumStatusHeldOneLotShort) gets no order, no buy and no sell,
// and no skip: the decision itself records why (ADR 0026, point 2, "D7-L",
// amended 2026-10-18). A kept name the snapshot does not hold contradicts
// the decision and is an error.
// A decision that is not a decided momentum decision, a snapshot of another
// account, a short holding, a negative working sell or an instrument without
// a positive reference price is a defect in the caller and an error.
func PlanIRA(in IRAInput) (IRAPlan, error) {
	d := in.Decision
	if err := d.Validate(); err != nil {
		return IRAPlan{}, fmt.Errorf("orderplan: %w", err)
	}
	if err := in.Snapshot.Validate(); err != nil {
		return IRAPlan{}, fmt.Errorf("orderplan: %w", err)
	}
	switch {
	case in.Tag == "":
		return IRAPlan{}, errors.New("orderplan: an order must be tagged with the decision it serves")
	case d.StrategyID != event.TargetWeightStrategyMomentum || d.Outcome != event.TargetsOutcomeDecided:
		return IRAPlan{}, fmt.Errorf("orderplan: a %s %s decision is not a momentum rebalance", d.Outcome, d.StrategyID)
	case in.Snapshot.AccountID != d.AccountID:
		return IRAPlan{}, fmt.Errorf("orderplan: snapshot of account %q cannot value a decision for %q", in.Snapshot.AccountID, d.AccountID)
	case !(in.PriceBand > 0 && in.PriceBand < 1) || !(in.RebalanceBand > 0 && in.RebalanceBand < 1):
		return IRAPlan{}, errors.New("orderplan: the price band and the rebalance band must lie strictly between 0 and 1")
	}
	if in.QuantityScale != 0 && in.QuantityScale != event.FractionalQuantityScale {
		return IRAPlan{}, errors.New("orderplan: unsupported quantity scale")
	}
	if d.QuantityScale != in.QuantityScale {
		return IRAPlan{}, errors.New("orderplan: decision and planner quantity scales differ")
	}
	if in.Snapshot.QuantityScale != in.QuantityScale {
		return IRAPlan{}, errors.New("orderplan: snapshot and planner quantity scales differ")
	}
	if in.QuantityScale == 0 && in.FractionalIncrement != "" {
		return IRAPlan{}, errors.New("orderplan: whole shares carry no fractional increment")
	}
	for _, id := range slices.Sorted(maps.Keys(in.WorkingSells)) {
		if in.WorkingSells[id] < 0 {
			return IRAPlan{}, fmt.Errorf("orderplan: working sells of %s must not be negative", id)
		}
	}
	kept := map[string]bool{}
	for _, n := range d.Momentum.Names {
		if n.Status == event.MomentumStatusHeldOneLotShort {
			if in.Snapshot.Quantity(n.InstrumentID) < 1 {
				return IRAPlan{}, fmt.Errorf("orderplan: %s is kept one lot short, but the snapshot holds none of it", n.InstrumentID)
			}
			kept[n.InstrumentID] = true
		}
	}
	targets := make(map[string]float64, len(d.Targets))
	union := make([]string, 0, len(d.Targets)+len(in.Snapshot.Positions))
	for _, t := range d.Targets {
		targets[t.InstrumentID] = t.Weight
		union = append(union, t.InstrumentID)
	}
	for _, p := range in.Snapshot.Positions {
		if p.Quantity < 0 {
			return IRAPlan{}, fmt.Errorf("orderplan: account holds %d %s; the planner never plans against a short", p.Quantity, p.InstrumentID)
		}
		if _, ok := targets[p.InstrumentID]; !ok {
			union = append(union, p.InstrumentID)
		}
	}
	slices.Sort(union)
	if in.QuantityScale != 0 {
		return planFractionalIRA(in, targets, union)
	}

	v := in.Snapshot.NetLiquidation
	var plan IRAPlan
	for _, id := range union {
		if kept[id] {
			continue // D7-L's held-name exception: the holding is kept as it is
		}
		price := in.ReferencePrices[id]
		if !(price > 0) || math.IsInf(price, 0) {
			return IRAPlan{}, fmt.Errorf("orderplan: %s has no finite, positive reference price", id)
		}
		held, target := in.Snapshot.Quantity(id), targets[id]
		if target == 0 && held == 0 {
			continue // a zero target not held: nothing to trade
		}
		if target != 0 && held != 0 {
			value := float64(float64(held) * price)
			if !(math.Abs(value/v-target) > float64(in.RebalanceBand*target)) {
				continue
			}
		}
		shares := wholeShares(held, target, v, price)
		delta := math.Trunc(shares)
		if math.Abs(delta) >= math.MaxInt64 {
			return IRAPlan{}, fmt.Errorf("orderplan: %v shares of %s cannot be ordered", delta, id)
		}
		quantity := int64(delta)
		side := event.OrderSideBuy
		if shares < 0 {
			side = event.OrderSideSell
			quantity = min(-quantity, held-in.WorkingSells[id])
		}
		if quantity <= 0 {
			reason := event.OrderSkippedBelowOneShare
			if side == event.OrderSideSell && delta != 0 {
				reason = event.OrderSkippedHeldByWorkingSells
			}
			plan.Skipped = append(plan.Skipped, event.OrderSkippedPayload{
				AccountID: d.AccountID, Tag: in.Tag, ClientOrderID: ClientOrderID(in.Tag, id, side),
				InstrumentID: id, Side: side, Phase: side, Reason: reason, Shares: math.Abs(shares),
				TargetWeight: target, NetLiquidation: v, HeldQuantity: held, ReferencePrice: price,
			})
			continue
		}
		order := event.OrderPlannedPayload{
			AccountID: d.AccountID, Tag: in.Tag, ClientOrderID: ClientOrderID(in.Tag, id, side),
			InstrumentID: id, Side: side, Phase: side, OrderType: event.OrderTypeLimit, Quantity: quantity,
			LimitPrice: LimitPrice(side, price, in.PriceBand), TargetWeight: target,
			NetLiquidation: v, HeldQuantity: held, ReferencePrice: price, PriceBand: in.PriceBand,
		}
		if side == event.OrderSideSell {
			plan.Sells = append(plan.Sells, order)
		} else {
			plan.Buys = append(plan.Buys, order)
		}
	}
	return plan, nil
}

// wholeShares is the unrounded trade that takes held shares to target of net
// liquidation v at price, negative for a sell (PlanIRA's rules 2 to 4). A
// target of 0 sells the holding itself, never a value divided back into
// shares.
func wholeShares(held int64, target, v, price float64) float64 {
	switch {
	case target == 0:
		return -float64(held)
	case held == 0:
		return float64(target*v) / price
	}
	return (float64(target*v) - float64(float64(held)*price)) / price
}

// SellHeldBack reads from a planned IRA sell's own figures whether PlanIRA
// cut it for shares already being sold (rule 5; ADR 0026, point 2.5), by
// sizing it again as PlanIRA did without that limit. counted is then the
// shares counted as being sold, the holding less what was ordered, in o's
// QuantityScale units: exact, or rounded up to a FractionalIncrement coarser
// than one unit. A buy is never cut. o must be a plan of PlanIRA; a sale back
// to 98% is sized by PlanSale. An increment no validated plan holds is read
// as one tick, the finest, so a cut is never missed.
func SellHeldBack(o event.OrderPlannedPayload) (counted int64, cut bool) {
	if o.Side != event.OrderSideSell {
		return 0, false
	}
	var full int64
	if o.QuantityScale == 0 {
		full = int64(-math.Trunc(wholeShares(o.HeldQuantity, o.TargetWeight, o.NetLiquidation, o.ReferencePrice)))
	} else {
		increment, err := event.FractionalIncrementTicks(o.FractionalIncrement)
		if err != nil {
			increment = 1
		}
		// The sale is never of more than the holding, so its ticks fit.
		value := fractionalValue(o.HeldQuantity, o.QuantityScale, o.TargetWeight, o.NetLiquidation, o.ReferencePrice)
		full, _ = fractionalTicks(value.Neg(value), o.ReferencePrice, o.QuantityScale, increment)
	}
	if o.Quantity >= full {
		return 0, false
	}
	return o.HeldQuantity - o.Quantity, true
}

// BuyReservation is event.BuyReservation for o, as the float the budget is
// kept in: a buy's worst-case cost, quantity at the band's limit price,
// rounded up to cents for fractional orders, plus maximum fees and the order's
// explicit rounding slack (ADR 0026, "Per-execution rounding reserve").
// Whole-share orders retain their original float arithmetic. Invalid costs
// return +Inf so budget comparisons fail closed.
// Buys worth $980 at the previous close cost
// $1,029 at a 5% band before fees.
func BuyReservation(o event.OrderPlannedPayload, maxFees float64) float64 {
	cost, err := event.BuyReservation(o.Quantity, o.QuantityScale, o.LimitPrice, maxFees, o.RoundingSlack)
	if err != nil {
		return math.Inf(1)
	}
	value, _ := cost.Float64()
	return value
}

// CashBuffer is the IRA reserve withheld from the buy budget before ScaleBuys
// (ADR 0026, owner decision 2026-10-31): fraction × net liquidation. Inputs
// are a positive net liquidation and a finite fraction in [0, 0.05]; the
// budget's own floor at zero is applied where the reserve is withheld.
// Sells never consume it. The explicit conversion rounds the product before
// any caller subtracts it, so no platform may fuse the two into one
// operation (The Go Programming Language Specification, "Floating-point
// operators"; determinism, docs/development.md).
func CashBuffer(netLiquidation, fraction float64) float64 {
	return float64(fraction * netLiquidation)
}

// ScaleBuys fits buys to budget (ADR 0026, point 2, "Scaling"): when their
// worst-case total exceeds it, every buy's quantity is scaled by
// budget / total and rounded down to its increment again; a buy with no increment is
// recorded as skipped. It returns the buys kept, in their order, and the scale applied (1
// when they fit).
//
// The fees do not scale with the quantity, so with a nonzero fee allowance
// the ADR's budget / total can still leave the rounded total above the
// budget. Then the scale is (budget - n x fees) / (sum of quantity x limit)
// over the n buys, which fits but for float error. With no budget, or an
// unknown (NaN) one, no buy is kept.
//
// What fits is decided by Committed, the float sum the risk gate checks each
// release with. The scaled result must fit the budget with worst-case fees
// included (ADR 0026, amendment of 2026-10-17, "Buy scaling always fits the
// budget"). Float error can leave it a hair over after both scales; this code
// meets the rule by taking one share at a time from the last buy until the sum
// fits, so the gate never refuses a buy kept here for cash. A share trimmed
// does not change the scale returned.
//
// This scaling is not in the backtest; the parity rerun measures it.
//
// A buy scaled to no share is returned in skipped, with the shares it was
// scaled to (0 when the trim took its last one), so it is recorded rather
// than dropped silently.
// Fractional buys carry the configured RoundingSlack before this call; the
// entire original basket's slack is withheld before sizing its quantities.
func ScaleBuys(buys []event.OrderPlannedPayload, budget, maxFees float64) (kept []event.OrderPlannedPayload, skipped []event.OrderSkippedPayload, scale float64) {
	for _, b := range buys {
		if b.QuantityScale != 0 {
			return scaleFractionalBuys(buys, budget, maxFees)
		}
	}
	if math.IsNaN(budget) {
		budget = 0
	}
	total := commit(buys, budget, maxFees)
	if total.Fits(0) {
		return slices.Clone(buys), nil, 1
	}
	scale = max(budget/total.Total(), 0)
	kept = scaled(buys, scale)
	if !commit(kept, budget, maxFees).Fits(0) {
		atLimit := 0.0
		for _, b := range buys {
			atLimit += event.QuantityValue(b.Quantity, b.QuantityScale, b.LimitPrice)
		}
		scale = max((budget-float64(float64(len(buys))*maxFees))/atLimit, 0)
		kept = scaled(buys, scale)
	}
	for len(kept) > 0 && !commit(kept, budget, maxFees).Fits(0) {
		last := &kept[len(kept)-1]
		last.Quantity--
		if last.Quantity == 0 {
			kept = kept[:len(kept)-1]
		}
	}
	matched := 0 // of kept, which holds the buys scaled to a share or more, in order
	for _, b := range buys {
		shares := float64(b.Quantity) * scale
		if math.Floor(shares) >= 1 {
			if matched < len(kept) {
				matched++
				continue
			}
			shares = 0 // the trim takes whole buys from the end only
		}
		skipped = append(skipped, event.OrderSkippedPayload{
			AccountID: b.AccountID, Tag: b.Tag, ClientOrderID: b.ClientOrderID, InstrumentID: b.InstrumentID,
			Side: b.Side, Phase: b.Phase, Reason: event.OrderSkippedScaledBelowOneShare, Shares: shares, Scale: scale,
			TargetWeight: b.TargetWeight, NetLiquidation: b.NetLiquidation, HeldQuantity: b.HeldQuantity, ReferencePrice: b.ReferencePrice,
		})
	}
	return kept, skipped, scale
}

// scaled returns buys with each quantity scaled by scale and rounded down,
// dropping those left with no share.
func scaled(buys []event.OrderPlannedPayload, scale float64) (kept []event.OrderPlannedPayload) {
	for _, b := range buys {
		b.Quantity = int64(math.Floor(float64(b.Quantity) * scale))
		if b.Quantity > 0 {
			kept = append(kept, b)
		}
	}
	return kept
}

// commit adds buys' worst-case costs, in order, against budget. The basket
// fits when nothing more (a cost of 0) still does: no cost is negative, so
// the sum never falls and every buy before the last fitted too.
func commit(buys []event.OrderPlannedPayload, budget, maxFees float64) Committed {
	committed := NewCommitted(budget)
	for _, b := range buys {
		committed.Add(BuyReservation(b, maxFees))
	}
	return committed
}

// Committed is how the code holds an IRA's buys to its cash, the limit ADR
// 0026 sets in point 3 ("buy cost <= cash available under D5"): their
// worst-case costs, added in release order and compared with the cash the buy
// phase started from. ScaleBuys fits
// a basket with it and the risk gate releases each buy with it, so the two
// make the same additions in the same order and cannot disagree. Counting the
// cash down instead rounds differently in the last bits. The sum is a float,
// so a basket costing its cash to the cent fits unless the sum lands a hair
// above the cash; ScaleBuys then scales it like any other, which can take a
// share from every whole-share buy. Costs are never negative; leaving one out
// of a basket that fits leaves one that fits.
type Committed struct {
	cash, total float64
}

// NewCommitted returns a sum with nothing committed yet against cash.
func NewCommitted(cash float64) Committed { return Committed{cash: cash} }

// Fits reports whether cost, added to what is committed, is within the cash.
// NaN cash or a NaN or infinite cost never fits finite cash (fail closed).
func (c Committed) Fits(cost float64) bool { return c.total+cost <= c.cash }

// Add commits cost.
func (c *Committed) Add(cost float64) { c.total += cost }

// Total is what is committed.
func (c Committed) Total() float64 { return c.total }

// Cash is the cash the sum is held to.
func (c Committed) Cash() float64 { return c.cash }

// Budget is the cash an IRA's buy phase may still commit (ADR 0026, point 2,
// "Budget" and "Carried forward"): the starting cash under the D5 rule, plus
// the sell proceeds that rule counts, minus cash a newer snapshot shows gone,
// minus the configured cash buffer and what each released buy commits.
// A positive buffer floors the available buy budget at zero, while retaining
// the full reserve shortfall against any later proceeds. An exhausted budget
// overrides that arithmetic: it is never positive (ADR 0019, points 2 and 3;
// ADR 0026, point 2, "Budget").
// A working buy commits its worst-case cost, or what its fills have spent if
// that is more; once it is terminal it commits only what it spent, so a
// partial fill releases its unspent part only when the rest is cancelled.
type Budget struct {
	start      float64
	proceeds   float64
	removed    float64
	cashBuffer float64
	exhausted  bool
	buys       []*committedBuy // in release order, so the sum is deterministic
}

type committedBuy struct {
	clientOrderID string
	worstCost     float64
	spent         float64
	terminal      bool
}

// NewBudget returns a budget starting from cash.
func NewBudget(cash float64) *Budget { return &Budget{start: cash} }

// Remaining is the cash still uncommitted. Once exhausted it is never
// positive (ADR 0019, points 2 and 3; ADR 0026, point 2, "Budget").
func (b *Budget) Remaining() float64 {
	remaining := b.start + b.proceeds - b.removed
	if b.cashBuffer > 0 {
		remaining -= b.cashBuffer
	}
	for _, c := range b.buys {
		committed := c.spent
		if !c.terminal {
			committed = max(c.worstCost, c.spent)
		}
		remaining -= committed
	}
	if b.exhausted {
		remaining = min(remaining, 0)
	}
	if b.cashBuffer > 0 {
		return max(0, remaining)
	}
	return remaining
}

// WithholdCashBuffer holds the validated reserve aside from available cash
// without accumulating a second charge on reevaluation (ADR 0026, owner
// decision 2026-10-31). It never changes sale proceeds or buy commitments.
func (b *Budget) WithholdCashBuffer(amount float64) { b.cashBuffer = amount }

// AddProceeds counts a sell's realised proceeds, net of its commission.
func (b *Budget) AddProceeds(amount float64) { b.proceeds += amount }

// Remove takes out cash the account no longer has: what a newer account
// snapshot shows missing beyond what the recorded fills explain (a fee or a
// transfer). The buys are never funded from cash that is gone.
func (b *Budget) Remove(amount float64) { b.removed += amount }

// Exhaust leaves the budget nothing to commit (ADR 0019, points 2 and 3;
// ADR 0026, point 2, "Budget"): once pending cash increases cannot be summed,
// no cash is known to be free. Remaining is then never positive, whatever
// proceeds come later; an overcommitment already recorded stays visible.
// It is exact, where removing the remainder would leave float rounding.
func (b *Budget) Exhaust() { b.exhausted = true }

// Release commits a released buy's worst-case cost.
func (b *Budget) Release(clientOrderID string, worstCost float64) {
	b.buys = append(b.buys, &committedBuy{clientOrderID: clientOrderID, worstCost: worstCost})
}

// Fill records what one execution of a released buy spent, commission
// included. It reports false for a buy this budget never released.
func (b *Budget) Fill(clientOrderID string, spent float64) bool {
	c := b.find(clientOrderID)
	if c != nil {
		c.spent += spent
	}
	return c != nil
}

// Close marks a released buy terminal, so it commits only what it spent. It
// reports false for a buy this budget never released.
func (b *Budget) Close(clientOrderID string) bool {
	c := b.find(clientOrderID)
	if c != nil {
		c.terminal = true
	}
	return c != nil
}

func (b *Budget) find(clientOrderID string) *committedBuy {
	for _, c := range b.buys {
		if c.clientOrderID == clientOrderID {
			return c
		}
	}
	return nil
}

// planFractionalIRA applies ADR 0026 D7-F to exact decimal monetary inputs.
// Quantities stay integer ticks; only monetary band comparisons are floats.
func planFractionalIRA(in IRAInput, targets map[string]float64, union []string) (IRAPlan, error) {
	if in.FractionalIncrement == "" {
		in.FractionalIncrement = event.DefaultFractionalIncrement
	}
	increment, err := event.FractionalIncrementTicks(in.FractionalIncrement)
	if err != nil {
		return IRAPlan{}, fmt.Errorf("orderplan: %w", err)
	}
	var plan IRAPlan
	for _, id := range union {
		price := in.ReferencePrices[id]
		if !(price > 0) || math.IsInf(price, 0) {
			return IRAPlan{}, fmt.Errorf("orderplan: %s has no finite, positive reference price", id)
		}
		held, target := in.Snapshot.Quantity(id), targets[id]
		if target == 0 && held == 0 {
			continue
		}
		if target > 0 && held > 0 {
			value := event.QuantityValue(held, in.QuantityScale, price)
			if !(math.Abs(value/in.Snapshot.NetLiquidation-target) > float64(in.RebalanceBand*target)) {
				continue
			}
		}
		value := fractionalValue(held, in.QuantityScale, target, in.Snapshot.NetLiquidation, price)
		side := event.OrderSideBuy
		if value.Sign() < 0 {
			side = event.OrderSideSell
			value.Neg(value)
		}
		quantity, ok := fractionalTicks(value, price, in.QuantityScale, increment)
		if !ok {
			return IRAPlan{}, fmt.Errorf("orderplan: quantity of %s cannot be ordered", id)
		}
		reason := event.OrderSkippedBelowIncrement
		if side == event.OrderSideSell {
			available := max(held-in.WorkingSells[id], 0)
			if quantity > 0 && available < increment && in.WorkingSells[id] > 0 {
				reason = event.OrderSkippedHeldByWorkingSells
			}
			quantity = min(quantity, available/increment*increment)
		}
		order := event.OrderPlannedPayload{
			AccountID: in.Decision.AccountID, Tag: in.Tag, ClientOrderID: ClientOrderID(in.Tag, id, side), InstrumentID: id,
			Side: side, Phase: side, OrderType: event.OrderTypeLimit, Quantity: quantity, QuantityScale: in.QuantityScale,
			FractionalIncrement: in.FractionalIncrement, LimitPrice: LimitPrice(side, price, in.PriceBand), TargetWeight: target,
			NetLiquidation: in.Snapshot.NetLiquidation, HeldQuantity: held, ReferencePrice: price, PriceBand: in.PriceBand,
		}
		if quantity == 0 {
			plan.Skipped = append(plan.Skipped, fractionalSkip(order, reason, value, 0))
			continue
		}
		if side == event.OrderSideSell {
			plan.Sells = append(plan.Sells, order)
		} else {
			plan.Buys = append(plan.Buys, order)
		}
	}
	return plan, nil
}

// fractionalValue is the exact money value of the trade that takes held ticks to
// target of net liquidation v at price, negative for a sell (ADR 0026, D7-F).
func fractionalValue(held, scale int64, target, v, price float64) *big.Rat {
	value := new(big.Rat).Mul(event.DecimalRat(target), event.DecimalRat(v))
	return value.Sub(value, new(big.Rat).Mul(new(big.Rat).SetFrac64(held, scale), event.DecimalRat(price)))
}

// fractionalTicks is the ticks of a positive value at price, rounded down to
// the increment; ok is false when they overflow (floorIncrement).
func fractionalTicks(value *big.Rat, price float64, scale, increment int64) (ticks int64, ok bool) {
	exact := new(big.Rat).Quo(value, event.DecimalRat(price))
	return floorIncrement(exact.Mul(exact, new(big.Rat).SetInt64(scale)), increment)
}

// floorIncrement rounds positive ticks down to the D7-F increment, refusing
// an int64 overflow before a capital quantity can wrap (ADR 0026).
func floorIncrement(ticks *big.Rat, increment int64) (int64, bool) {
	units := new(big.Rat).Quo(ticks, new(big.Rat).SetInt64(increment))
	n := new(big.Int).Quo(units.Num(), units.Denom())
	n.Mul(n, big.NewInt(increment))
	return n.Int64(), n.IsInt64()
}

// fractionalSkip records the monetary request that rounded below an
// increment, with the fixed-point holding that constrained it (ADR 0026).
func fractionalSkip(order event.OrderPlannedPayload, reason string, requested *big.Rat, scale float64) event.OrderSkippedPayload {
	return event.OrderSkippedPayload{
		AccountID: order.AccountID, Tag: order.Tag, ClientOrderID: order.ClientOrderID, InstrumentID: order.InstrumentID,
		Side: order.Side, Phase: order.Phase, Reason: reason, QuantityScale: order.QuantityScale, FractionalIncrement: order.FractionalIncrement,
		RequestedValue: FiniteDecimal(requested), Scale: scale, TargetWeight: order.TargetWeight, NetLiquidation: order.NetLiquidation,
		HeldQuantity: order.HeldQuantity, ReferencePrice: order.ReferencePrice,
	}
}

// FiniteDecimal writes exact requested monetary evidence for a skipped D7-F
// order; every input denominator is a power of ten (ADR 0026, ADR 0015).
func FiniteDecimal(value *big.Rat) string {
	denominator := new(big.Int).Set(value.Denom())
	counts := [2]int{}
	for i, factor := range []int64{2, 5} {
		divisor := big.NewInt(factor)
		for new(big.Int).Mod(denominator, divisor).Sign() == 0 {
			denominator.Quo(denominator, divisor)
			counts[i]++
		}
	}
	text := value.FloatString(max(counts[0], counts[1]))
	if strings.Contains(text, ".") {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text
}

// scaleFractionalBuys applies ADR 0026's budget/total rule and fee correction
// as exact decimal ratios before rounding quantities down to their increments.
// Inputs must be validated fractional orders; mixed units fail closed.
func scaleFractionalBuys(buys []event.OrderPlannedPayload, budget, maxFees float64) ([]event.OrderPlannedPayload, []event.OrderSkippedPayload, float64) {
	if math.IsNaN(budget) || math.IsInf(budget, 0) || math.IsNaN(maxFees) || math.IsInf(maxFees, 0) || maxFees < 0 {
		return nil, nil, 0
	}
	atLimit, slack := new(big.Rat), new(big.Rat)
	increments := make([]int64, len(buys))
	for i, b := range buys {
		increment, err := event.FractionalIncrementTicks(b.FractionalIncrement)
		if b.QuantityScale != event.FractionalQuantityScale || b.Quantity <= 0 || !(b.LimitPrice > 0) || math.IsInf(b.LimitPrice, 0) || err != nil || b.Quantity%increment != 0 {
			return nil, nil, 0
		}
		increments[i] = increment
		if b.RoundingSlack != 0 && !event.ValidRoundingSlack(b.RoundingSlack) {
			return nil, nil, 0
		}
		slack.Add(slack, event.DecimalRat(b.RoundingSlack))
		cost, err := event.BuyReservation(b.Quantity, b.QuantityScale, b.LimitPrice, maxFees, b.RoundingSlack)
		if err != nil {
			return nil, nil, 0
		}
		cost.Sub(cost, event.DecimalRat(maxFees))
		cost.Sub(cost, event.DecimalRat(b.RoundingSlack))
		atLimit.Add(atLimit, cost)
	}
	fees := new(big.Rat).Mul(new(big.Rat).SetInt64(int64(len(buys))), event.DecimalRat(maxFees))
	total := new(big.Rat).Add(atLimit, fees)
	ceiling := max(budget, 0)
	cash := event.DecimalRat(ceiling)
	sizingCash := new(big.Rat).Sub(cash, slack)
	if sizingCash.Sign() < 0 {
		sizingCash.SetInt64(0)
	}
	ratio := new(big.Rat).Quo(sizingCash, total)
	if ratio.Cmp(new(big.Rat).SetInt64(1)) > 0 {
		ratio.SetInt64(1)
	}
	kept, cost, err := fractionalOrdersAtScale(buys, increments, ratio, maxFees)
	if err != nil {
		return nil, nil, 0
	}
	if cost.Cmp(cash) > 0 {
		ratio = fractionalFeeScale(sizingCash, fees, atLimit)
		kept, cost, err = fractionalOrdersAtScale(buys, increments, ratio, maxFees)
		if err != nil {
			return nil, nil, 0
		}
	}

	// ADR 0026, "Scaling": the exact cent ceilings and the running floats
	// (fractionalRunningCashFits) must both fit. A bounded exact search crosses
	// cent plateaus without walking adjacent floats or individual quantity
	// ticks. With int64 quantities, 128 bisections resolve even two distinct
	// quantity breakpoints (their denominators are at most MaxInt64).
	if cost.Cmp(cash) > 0 || !fractionalRunningCashFits(kept, budget, maxFees) {
		low, high := new(big.Rat), new(big.Rat).Set(ratio)
		kept = nil
		for range 128 {
			mid := new(big.Rat).Quo(new(big.Rat).Add(low, high), big.NewRat(2, 1))
			candidate, exact, err := fractionalOrdersAtScale(buys, increments, mid, maxFees)
			if err != nil {
				return nil, nil, 0
			}
			if exact.Cmp(cash) <= 0 && fractionalRunningCashFits(candidate, budget, maxFees) {
				low.Set(mid)
				kept = candidate
			} else {
				high.Set(mid)
			}
		}
		ratio = low
	}

	scale, _ := ratio.Float64()
	if ratio.Cmp(new(big.Rat).SetInt64(1)) < 0 && scale == 1 {
		scale = math.Nextafter(1, 0)
	}
	var skipped []event.OrderSkippedPayload
	for i, b := range buys {
		ticks := new(big.Rat).Mul(new(big.Rat).SetInt64(b.Quantity), ratio)
		if quantity, _ := floorIncrement(ticks, increments[i]); quantity == 0 {
			// RequestedValue is the monetary order before scaling; Scale states
			// the applied ratio. Neither stores fractional shares in a float.
			skipped = append(skipped, fractionalSkip(b, event.OrderSkippedScaledBelowIncrement, fractionalOrderValue(b), scale))
		}
	}
	return kept, skipped, scale
}

// fractionalOrderValue is quantity times limit price as an exact decimal
// monetary value under ADR 0026 D7-F.
func fractionalOrderValue(order event.OrderPlannedPayload) *big.Rat {
	return new(big.Rat).Mul(new(big.Rat).SetFrac64(order.Quantity, order.QuantityScale), event.DecimalRat(order.LimitPrice))
}

// fractionalFeeScale reserves every original order's fee before sharing
// the remaining budget, as ADR 0026 point 2 "Scaling" requires.
func fractionalFeeScale(cash, fees, atLimit *big.Rat) *big.Rat {
	remaining := new(big.Rat).Sub(cash, fees)
	if remaining.Sign() < 0 {
		remaining.SetInt64(0)
	}
	remaining.Quo(remaining, atLimit)
	if remaining.Cmp(new(big.Rat).SetInt64(1)) > 0 {
		remaining.SetInt64(1)
	}
	return remaining
}

// fractionalOrdersAtScale rounds each exact scaled quantity down and
// values the kept basket exactly, by the conservative cent debit
// (ADR 0026, "Worst-case cost").
func fractionalOrdersAtScale(buys []event.OrderPlannedPayload, increments []int64, ratio *big.Rat, maxFees float64) ([]event.OrderPlannedPayload, *big.Rat, error) {
	var kept []event.OrderPlannedPayload
	exactCost := new(big.Rat)
	for i, b := range buys {
		ticks := new(big.Rat).Mul(new(big.Rat).SetInt64(b.Quantity), ratio)
		b.Quantity, _ = floorIncrement(ticks, increments[i])
		if b.Quantity > 0 {
			kept = append(kept, b)
			cost, err := event.BuyReservation(b.Quantity, b.QuantityScale, b.LimitPrice, maxFees, b.RoundingSlack)
			if err != nil {
				return nil, nil, err
			}
			exactCost.Add(exactCost, cost)
		}
	}
	return kept, exactCost, nil
}

// fractionalRunningCashFits reports whether buys fit cash in release order
// both by the sum the risk gate releases with (Committed) and with the cash
// counted down, as it is recorded (ADR 0026, point 2, "Scaling"). Holding the
// basket to the second as well keeps every recorded cost within its recorded
// cash.
func fractionalRunningCashFits(buys []event.OrderPlannedPayload, cash, fees float64) bool {
	if !commit(buys, cash, fees).Fits(0) {
		return false
	}
	for _, buy := range buys {
		cost := BuyReservation(buy, fees)
		if cost > cash {
			return false
		}
		cash -= cost
	}
	return true
}
