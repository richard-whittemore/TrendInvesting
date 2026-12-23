package parity

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// boostExportPrefix tags the Boost export's orders
// (research/edge-search/boost/parity_log.py), its real ones included.
const boostExportPrefix = "BPARITY1 "

// LimitFailure is one backtested order the limits check fails on: refused
// by the gate, for its Reason, or, with no Reason, not evaluated, for the
// input Detail says is missing.
type LimitFailure struct {
	OrderID              int
	Month, Phase, Ticker string
	Reason, Detail       string
}

// LimitReport is the limits check of one run: the orders read, the export
// carriers among them (cancelled unfilled, never the strategy's), the orders
// the gate released, and every other order by name.
type LimitReport struct {
	Run                      string
	Read, Carriers, Released int
	Refused, Unevaluated     []LimitFailure
	// Outside is each order shown to be one the planner never made, its
	// Detail saying how it was identified. It neither passes nor fails.
	Outside []LimitFailure
	// SubmissionBand is each order the gate would have refused by price band
	// had its mark been QuantConnect's price at submission, and
	// NoSubmissionPrice counts those it could not have tested so. Both are
	// information: Pass reads neither.
	SubmissionBand    []SubmissionMove
	NoSubmissionPrice int
}

// SubmissionMove is an order and how far QuantConnect's price at its
// submission had moved from the official close it was planned from, as a
// fraction of that close.
type SubmissionMove struct {
	OrderID              int
	Month, Phase, Ticker string
	Move                 float64
}

// Pass reports whether every order of the run passes (ADR 0026, point 7,
// item 4): at least one was released, and every order read is a carrier,
// one the planner never made (Outside), or released. A run of no orders
// proves nothing, so it fails.
func (r LimitReport) Pass() bool {
	return r.Released > 0 && len(r.Refused) == 0 && len(r.Unevaluated) == 0 && r.Read == r.Carriers+len(r.Outside)+r.Released
}

// Markdown renders the run's row, every order it fails on, the orders
// outside the check, and what the price at submission would have refused.
func (r LimitReport) Markdown() string {
	var b strings.Builder
	result := "PASS"
	if !r.Pass() {
		result = "FAIL"
	}
	fmt.Fprintf(&b, "| run | orders read | export carriers | outside the check | released | refused | not evaluated | result |\n")
	fmt.Fprintf(&b, "| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %d | %s |\n", r.Run, r.Read, r.Carriers, len(r.Outside), r.Released, len(r.Refused), len(r.Unevaluated), result)
	counted := func(title string, failures []LimitFailure, why func(LimitFailure) string) {
		if len(failures) == 0 {
			return
		}
		counts := map[string]int{}
		for _, f := range failures {
			counts[why(f)]++
		}
		fmt.Fprintf(&b, "\n%s:\n\n", title)
		for _, reason := range slices.Sorted(maps.Keys(counts)) {
			fmt.Fprintf(&b, "- %s: %d\n", reason, counts[reason])
		}
	}
	counted("Refusals by reason", r.Refused, func(f LimitFailure) string { return f.Reason })
	counted("Not evaluated by reason", r.Unevaluated, func(f LimitFailure) string { return f.Detail })
	for _, list := range []struct {
		title    string
		failures []LimitFailure
	}{{"Refused", r.Refused}, {"Not evaluated", r.Unevaluated},
		{"Outside the check, never made by the planner (neither passed nor failed)", r.Outside}} {
		if len(list.failures) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n%s:\n\n", list.title)
		for _, f := range list.failures {
			b.WriteString("- " + f.String() + "\n")
		}
	}
	// A run with no order checked has nothing to say about them.
	if r.Released+len(r.Refused) > 0 {
		fmt.Fprintf(&b, "\nThe price band compares each order's official close with itself here, so it refuses nothing and this run is no evidence about it. "+
			"For information only, neither passed nor failed: against QuantConnect's price at submission instead of the plan's official close, "+
			"the gate would have refused %d of the %d orders it checked by price band, not counting those it would refuse as engine-degraded after one; %d could not be tested so (no price at submission, or a plan the gate could not read).\n",
			len(r.SubmissionBand), r.Released+len(r.Refused), r.NoSubmissionPrice)
		if len(r.SubmissionBand) > 0 {
			b.WriteString("\n")
		}
		for _, m := range r.SubmissionBand {
			fmt.Fprintf(&b, "- order %d %s %s %s: %+.2f%% from the close\n", m.OrderID, m.Month, m.Phase, m.Ticker, 100*m.Move)
		}
	}
	return b.String()
}

// String names the order, then why it fails.
func (f LimitFailure) String() string {
	words := []string{fmt.Sprintf("order %d", f.OrderID)}
	for _, w := range []string{f.Month, f.Phase, f.Ticker} {
		if w != "" {
			words = append(words, w)
		}
	}
	why := f.Detail
	if f.Reason != "" {
		why = f.Reason + ": " + f.Detail
	}
	return strings.Join(words, " ") + ": " + why
}

// limitsFor validates cfg and refuses one of another strategy than the
// run's, or an orders listing that names an order twice.
func limitsFor(cfg event.TargetWeightConfigurationPayload, strategy string, orders []Order) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("parity: limits: %w", err)
	}
	if cfg.StrategyID != strategy {
		return fmt.Errorf("parity: limits: the configuration is %q's, and the orders are %q's", cfg.StrategyID, strategy)
	}
	seen := map[int]bool{}
	for _, o := range orders {
		if seen[o.ID] {
			return fmt.Errorf("parity: limits: order %d is listed twice", o.ID)
		}
		seen[o.ID] = true
	}
	return nil
}

// CheckBoostLimits fails every order of a Boost run as not evaluated,
// naming why. The gate takes every limit on a buy as a share of net
// liquidation (ADR 0026, point 3). An export that lacks it on any decided
// session cannot be checked: it cannot be rebuilt from the orders, since the
// backtest also charges financing to its cash and the export does not say
// how much on any day, and a value is never made up for it. One that records
// it is not evaluated either, since no Boost evaluation is built.
func CheckBoostLimits(cfg event.TargetWeightConfigurationPayload, run string, sessions []BoostSession, orders []Order) (LimitReport, error) {
	if err := limitsFor(cfg, event.TargetWeightStrategyBoost, orders); err != nil {
		return LimitReport{}, err
	}
	decided, lacks := 0, 0
	for _, s := range sessions {
		if s.Warmup {
			continue
		}
		decided++
		if s.NetLiquidation == nil {
			lacks++
		}
	}
	why := "the export records net liquidation, and this check does not evaluate Boost orders yet"
	if decided == 0 || lacks > 0 {
		why = "the Boost export records no net liquidation, of which every limit on a buy is a share"
	}
	r := LimitReport{Run: run, Read: len(orders)}
	for _, o := range orders {
		if boostCarrier(o) {
			r.Carriers++
			continue
		}
		r.Unevaluated = append(r.Unevaluated, LimitFailure{OrderID: o.ID, Ticker: o.Ticker, Detail: why})
	}
	return r, nil
}

// boostCarrier reports whether o is shown to be an order the Boost template
// placed only to carry its export: a limit buy of 1 share at 1% of the price
// (at least a dollar's), to the cent, cancelled with nothing filled
// (research/edge-search/boost/parity_log.py, _parity_flush). The tag alone
// proves nothing, since each real order carries the export too.
func boostCarrier(o Order) bool {
	const halfCent = 0.005 + 1e-9 // the price's rounding to a cent, and the float error of the difference
	return strings.HasPrefix(o.Tag, boostExportPrefix) && o.Status == OrderCanceled && o.neverFilled() &&
		o.Type == OrderLimit && o.Quantity == 1 && o.SubmittedPrice > 0 &&
		math.Abs(o.LimitPrice-float64(max(o.SubmittedPrice, 1)*0.01)) <= halfCent
}

// CheckIRALimits checks every order an IRA run placed against the limits of
// cfg, through the gate the engine builds from it (targetweight.NewGate):
// "every backtested order passing" (ADR 0026, point 7, item 4).
//
// Each month is one decision time, checked as the engine checks it: the
// sells at the rebalance against the recorded holdings, then the buys
// against those holdings less what the sells filled, with the run's
// recorded budget as the cash available. Each order has its placed shares,
// the planner's recorded limit price and previous close, the month's
// recorded net liquidation, and as its mark the official close the plan was
// priced from, the mark live when IBKR gives no price (ADR 0026, amendment
// of 2026-10-18, "the mark"). That close is the reference price itself, so
// the price band refuses nothing here: this check is no evidence about it.
// Live, the band compares with IBKR's last price, read after that close and
// so near it, never with the next session's price QuantConnect fills at.
// What the band would have refused against QuantConnect's price at
// submission is reported as information (SubmissionBand).
//
// Nothing missing is filled in: an order that lacks an input is listed as
// not evaluated, which fails the run, and so is one the plan did not make
// unless it is shown to be of a kind the planner never makes
// (neverPlanned). The exports hold no broker snapshot, so the gate's
// broker-holding check, the kill switch and the states a run starts in are
// not exercised.
//
// A month is judged only under a configuration it was planned for: one whose
// price band, fee allowance or share sizing is not the configuration's
// (sizedOtherwise) has every order listed as not evaluated.
//
// Each month has a Normal gate of its own, so a refusal, which degrades the
// account, does not refuse the months after it; within its month the gate
// refuses the buys after it as engine-degraded.
func CheckIRALimits(cfg event.TargetWeightConfigurationPayload, run string, months []IRAMonth, orders []Order) (LimitReport, error) {
	if err := limitsFor(cfg, event.TargetWeightStrategyMomentum, orders); err != nil {
		return LimitReport{}, err
	}
	r := LimitReport{Run: run, Read: len(orders)}
	exported := map[string]bool{}
	// owner is the month whose export records each order ID as placed: an
	// ID two exports both claim cannot be judged in either.
	owner := map[int]string{}
	for _, m := range months {
		if exported[m.Month] {
			return LimitReport{}, fmt.Errorf("parity: limits: %s is exported twice", m.Month)
		}
		exported[m.Month] = true
		for _, id := range slices.Sorted(maps.Keys(m.Placed)) {
			if first, ok := owner[id]; ok {
				return LimitReport{}, fmt.Errorf("parity: limits: order %d is placed by both %s and %s", id, first, m.Month)
			}
			owner[id] = m.Month
		}
	}
	// listedAs is the month each listed order is tagged for, or carrierOrder
	// for an export carrier ("" for an order tagged for no month, which
	// fails for its tag): a placed ID stands for the order its month
	// placed only when the listing shows it as that month's order.
	listedAs := map[int]string{}
	placed := map[string]map[string][]Order{}
	names := placedNames(months, orders)
	byID := slices.SortedFunc(slices.Values(orders), func(a, b Order) int { return a.ID - b.ID })
	for _, o := range byID {
		month, phase, why := iraOrderOf(o)
		listedAs[o.ID] = month
		if own, ok := owner[o.ID]; ok && month != "" && own != month {
			// Placed by another month's export: it fails once, there,
			// below, and is not judged again in the month of its tag.
			continue
		}
		switch {
		case why == "" && !exported[month]:
			why = "no export for the month it was placed in"
		case why == carrierOrder:
			// A carrier a month's export records as placed fails there,
			// below, and is not also counted as a carrier.
			listedAs[o.ID] = carrierOrder
			if _, placed := owner[o.ID]; !placed {
				r.Carriers++
			}
			continue
		}
		if why != "" {
			if outside, ok := neverPlanned(o, months, names); ok {
				r.Outside = append(r.Outside, outside)
				continue
			}
			r.unevaluated(month, phase, o, o.Ticker, why)
			continue
		}
		if placed[month] == nil {
			placed[month] = map[string][]Order{}
		}
		placed[month][phase] = append(placed[month][phase], o)
	}
	for i := range months {
		m := &months[i]
		for _, id := range slices.Sorted(maps.Keys(m.Placed)) {
			switch as, listed := listedAs[id]; {
			case !listed:
				r.unevaluated(m.Month, "", Order{ID: id}, m.Placed[id], "placed by the run, and not in the orders listing")
			case as == carrierOrder:
				r.unevaluated(m.Month, "", Order{ID: id}, m.Placed[id], "placed by the run, and listed as an export carrier")
			case as != "" && as != m.Month:
				r.unevaluated(m.Month, "", Order{ID: id}, m.Placed[id], "placed by the run, and listed as an order of "+as)
			}
		}
		if err := r.month(cfg, m, placed[m.Month]); err != nil {
			return LimitReport{}, err
		}
	}
	return r, nil
}

// carrierOrder marks an order that only carried the export, and is no order
// of the strategy's.
const carrierOrder = "an export carrier"

// iraOrderOf reads the month and phase an order of an IRA run was placed
// in, or why it is not one to check: carrierOrder, or an order with no
// planned limit price and reference price to check it by.
func iraOrderOf(o Order) (month, phase, why string) {
	for _, p := range exportPrefixes {
		if strings.HasPrefix(o.Tag, p) {
			if o.ended() && o.neverFilled() {
				return "", "", carrierOrder
			}
			return "", "", "an export carrier not shown never to have filled"
		}
	}
	rest, ok := strings.CutPrefix(o.Tag, IRAOrderPrefix)
	if !ok {
		return "", "", fmt.Sprintf("tagged %q, not an order of the IRA plan, so it has no planned limit price or reference price", o.Tag)
	}
	month, phase, _ = strings.Cut(rest, " ")
	switch phase {
	case PhaseSell, PhaseBuy:
		return month, phase, ""
	case PhaseUnpriced:
		return month, phase, "the sale of a holding with no reference price, outside the planner"
	}
	return month, phase, fmt.Sprintf("tagged %q: no phase sell or buy", o.Tag)
}

// neverPlanned identifies o as one of the two kinds of filled order the IRA
// planner never makes: LEAN's own sale, at its delisting, of a stock held
// since the last rebalance, and the template's untagged buy of a target that
// had no reference price at that rebalance, matched by security ID
// (pendingBuy). ok is false for any other order, and for one a month's
// export records as placed by its plan: what is not positively identified
// stays in the check.
func neverPlanned(o Order, months []IRAMonth, names map[string][]string) (f LimitFailure, ok bool) {
	at, err := time.Parse(time.RFC3339, o.Time)
	if err != nil || o.Status != OrderFilled {
		return f, false
	}
	last := lastRebalance(months, at.In(nysecalendar.NewYork).Format(time.DateOnly))
	if last == nil || slices.ContainsFunc(months, func(m IRAMonth) bool { _, planned := m.Placed[o.ID]; return planned }) {
		return f, false
	}
	f = LimitFailure{OrderID: o.ID, Month: last.Month, Ticker: o.Ticker}
	switch {
	case o.Tag == LEANDelistingTag && o.Quantity < 0:
		f.Detail = "LEAN's own sale of the holding at the stock's delisting"
		return f, goHeld(append([]string{o.Ticker, o.SecurityID}, names[o.SecurityID]...), last)
	case o.Tag == "" && o.Quantity > 0:
		name, why := pendingBuy(o, last)
		f.Ticker, f.Detail = name, "the template's own buy of a target that had no reference price at the rebalance"
		return f, why == ""
	}
	return f, false
}

func (r *LimitReport) unevaluated(month, phase string, o Order, ticker, why string) {
	r.Unevaluated = append(r.Unevaluated, LimitFailure{OrderID: o.ID, Month: month, Phase: phase, Ticker: ticker, Detail: why})
}

// month checks one rebalance's orders, its sells then its buys.
func (r *LimitReport) month(cfg event.TargetWeightConfigurationPayload, m *IRAMonth, placed map[string][]Order) error {
	gate, err := targetweight.NewGate(cfg)
	if err != nil {
		return fmt.Errorf("parity: limits: %w", err)
	}
	if why := sizedOtherwise(cfg, m); why != "" {
		for _, phase := range []string{PhaseSell, PhaseBuy} {
			for _, o := range placed[phase] {
				ticker := o.Ticker
				if n := m.Placed[o.ID]; n != "" {
					ticker = n
				}
				r.unevaluated(m.Month, phase, o, ticker, why)
			}
		}
		return nil
	}
	submission, err := targetweight.NewGate(cfg)
	if err != nil {
		return fmt.Errorf("parity: limits: %w", err)
	}
	tag := "parity:" + m.Month
	gate.RecordDecision(tag)
	submission.RecordDecision(tag)
	c := monthLimits{r: r, cfg: cfg, m: m, gate: gate, submission: submission, tag: tag}
	c.phase(PhaseSell, m.Decision, m.Held, 0, placed[PhaseSell])
	// Only shares a sell filled have left the account when the buys go.
	held := maps.Clone(m.Held)
	for _, o := range placed[PhaseSell] {
		filled := 0.0
		switch {
		case o.Status == OrderFilled:
			filled = math.Abs(o.Quantity)
		case o.FillsKnown:
			filled = o.FilledQuantity
		}
		if name, ok := m.Placed[o.ID]; ok && filled <= float64(held[name]) {
			held[name] -= int64(filled)
		}
	}
	c.phase(PhaseBuy, m.BuySession, held, len(placed[PhaseSell]), placed[PhaseBuy])
	return nil
}

// sizedOtherwise says how the month was planned otherwise than cfg's account
// trades, or "" when it was not: the price band its limits were set by, the
// fee allowance per buy, and the share sizing (ADR 0026, D7, "Per-execution
// rounding reserve" and the cash buffer of 2026-10-31). Its orders and budget
// follow from these, so under others the gate would judge orders the account
// would never plan. A whole-share export records no sizing, which is said,
// not assumed to agree.
func sizedOtherwise(cfg event.TargetWeightConfigurationPayload, m *IRAMonth) string {
	var why []string
	differs := func(what string, export, configured any) {
		if export != configured {
			why = append(why, fmt.Sprintf("%s %#v, the configuration %#v", what, export, configured))
		}
	}
	e := cfg.Execution
	differs("price band", m.PriceBand, cfg.Limits.PriceBand)
	differs("fee allowance", m.MaxFees, e.MaxFeesPerOrder)
	switch fractional := e.ShareQuantity == event.ShareQuantityFractional; {
	case m.ShareQuantity == "" && fractional:
		why = append(why, fmt.Sprintf("records no share quantity, increment, cash buffer or rounding slack (a whole-share run), the configuration is %q", e.ShareQuantity))
	case m.ShareQuantity == "" && e.CashBuffer() != 0:
		why = append(why, fmt.Sprintf("records no cash buffer fraction, the configuration %v", e.CashBuffer()))
	case m.ShareQuantity == "":
	case !fractional:
		differs("share quantity", m.ShareQuantity, e.ShareQuantity)
	default:
		differs("share quantity", m.ShareQuantity, e.ShareQuantity)
		differs("fractional increment", m.FractionalIncrement, e.FractionalIncrement)
		differs("cash buffer fraction", m.CashBufferFraction, e.CashBuffer())
		differs("rounding slack", m.RoundingSlack, e.RoundingSlack())
	}
	if len(why) == 0 {
		return ""
	}
	return "the month was not planned as the configuration trades: the export: " + strings.Join(why, "; ")
}

// monthLimits checks one month's phases through its one gate. submission is
// a second gate of the same configuration, given the same orders with
// QuantConnect's price at submission as their mark, for information only: it
// never decides an order.
type monthLimits struct {
	r                *LimitReport
	cfg              event.TargetWeightConfigurationPayload
	m                *IRAMonth
	gate, submission *risklimit.Gate
	tag              string
}

// phase checks the orders of one phase, placed on session after prior
// orders of the month, against the account holding held.
func (c *monthLimits) phase(phase, session string, held map[string]int64, prior int, orders []Order) {
	if len(orders) == 0 {
		return
	}
	book, err := c.book(phase, session, held, prior)
	var plan []risklimit.Order
	var checked []Order
	for _, o := range orders {
		planned, orderErr := c.order(phase, o)
		if orderErr = errors.Join(err, orderErr); orderErr != nil {
			c.r.unevaluated(c.m.Month, phase, o, c.name(o), orderErr.Error())
			continue
		}
		plan, checked = append(plan, planned), append(checked, o)
	}
	if len(plan) == 0 {
		return
	}
	c.atSubmission(book, plan, checked)
	outcomes, err := c.gate.Check(book, plan)
	for i, o := range checked {
		switch {
		case err != nil:
			c.r.unevaluated(c.m.Month, phase, o, c.name(o), err.Error())
		case outcomes[i].Released != nil:
			c.r.Released++
		default:
			refused := outcomes[i].Refused
			c.r.Refused = append(c.r.Refused, LimitFailure{OrderID: o.ID, Month: c.m.Month, Phase: phase, Ticker: c.name(o),
				Reason: refused.Reason, Detail: refused.Detail})
		}
	}
}

// atSubmission records which orders of plan the gate would refuse by price
// band against QuantConnect's price at their submission, and how many it
// could not test: an order with no such price, or a plan it cannot check.
func (c *monthLimits) atSubmission(book risklimit.Book, plan []risklimit.Order, orders []Order) {
	marked := slices.Clone(plan)
	for i, o := range orders {
		marked[i].Mark, marked[i].MarkSet, marked[i].MarkSource = o.SubmittedPrice, o.SubmittedPrice > 0, ""
	}
	outcomes, err := c.submission.Check(book, marked)
	if err != nil {
		c.r.NoSubmissionPrice += len(marked)
		return
	}
	for i, o := range orders {
		refused := outcomes[i].Refused
		switch {
		case !marked[i].MarkSet: // whatever the gate refused it for first
			c.r.NoSubmissionPrice++
		case refused == nil:
		case refused.Reason == event.RefusedPriceBand:
			p := plan[i].Planned
			c.r.SubmissionBand = append(c.r.SubmissionBand, SubmissionMove{OrderID: o.ID, Month: c.m.Month, Phase: p.Phase, Ticker: p.InstrumentID,
				Move: (o.SubmittedPrice - p.ReferencePrice) / p.ReferencePrice})
		}
	}
}

// book is the account one phase is checked against, or why the export does
// not give it.
func (c *monthLimits) book(phase, session string, held map[string]int64, prior int) (risklimit.Book, error) {
	at, err := time.Parse(time.DateOnly, session)
	if err != nil {
		return risklimit.Book{}, fmt.Errorf("the %s phase's session %q is not a date", phase, session)
	}
	if !(c.m.NLV > 0) || math.IsInf(c.m.NLV, 0) {
		return risklimit.Book{}, fmt.Errorf("net liquidation %v", c.m.NLV)
	}
	if phase == PhaseBuy {
		for _, n := range c.m.Unpriced {
			if !slices.Contains(c.m.Pending, n) {
				return risklimit.Book{}, fmt.Errorf("%s had no reference price and is not recorded as a pending target, so the account's exposure may leave a holding out", n)
			}
		}
	}
	book := risklimit.Book{QuantityScale: c.cfg.Execution.QuantityScale(), Holdings: map[string]int64{}, WorkingSells: map[string]int64{},
		Prices: c.m.Prices, PriorOrders: prior, CashAvailable: c.m.Budget, At: at}
	for _, q := range []struct{ from, to map[string]int64 }{{held, book.Holdings}, {c.m.Working, book.WorkingSells}} {
		for _, n := range slices.Sorted(maps.Keys(q.from)) {
			if q.to[n], err = c.units(q.from[n]); err != nil {
				return risklimit.Book{}, fmt.Errorf("%s: %w", n, err)
			}
		}
	}
	return book, nil
}

// order is a placed order as the planner's payload the gate reads, or which
// of its inputs the export lacks.
func (c *monthLimits) order(phase string, o Order) (risklimit.Order, error) {
	name := c.m.Placed[o.ID]
	if name == "" {
		return risklimit.Order{}, errors.New("the month's export names no stock for the order's ID")
	}
	side, rows := event.OrderSideBuy, c.m.Buys
	if phase == PhaseSell {
		side, rows = event.OrderSideSell, c.m.Sells
	}
	if phase == PhaseBuy && !(o.Quantity > 0) || phase == PhaseSell && !(o.Quantity < 0) {
		return risklimit.Order{}, fmt.Errorf("quantity %v is against the %s's direction", o.Quantity, phase)
	}
	if o.Quantity != math.Trunc(o.Quantity) || math.Abs(o.Quantity) > maxShares {
		return risklimit.Order{}, fmt.Errorf("quantity %v is not a whole number of shares", o.Quantity)
	}
	quantity, err := c.units(int64(math.Abs(o.Quantity)))
	if err != nil {
		return risklimit.Order{}, err
	}
	heldUnits, err := c.units(c.m.Held[name])
	if err != nil {
		return risklimit.Order{}, err
	}
	i := slices.IndexFunc(rows, func(p IRAOrder) bool { return p.Ticker == name })
	if i < 0 {
		return risklimit.Order{}, errors.New("the month's plan records no limit price for it")
	}
	price, ok := c.m.Prices[name]
	if !ok {
		return risklimit.Order{}, errors.New("the month's export records no reference price for it")
	}
	exec := c.cfg.Execution
	p := event.OrderPlannedPayload{
		AccountID: c.cfg.AccountID, Tag: c.tag, ClientOrderID: fmt.Sprintf("%s:%d", c.tag, o.ID), InstrumentID: name,
		Side: side, Phase: side, OrderType: event.OrderTypeLimit,
		Quantity: quantity, QuantityScale: exec.QuantityScale(), FractionalIncrement: exec.FractionalIncrement,
		LimitPrice: rows[i].Limit, ReferencePrice: price, PriceBand: c.m.PriceBand,
		TargetWeight: c.m.Targets[name], NetLiquidation: c.m.NLV, HeldQuantity: heldUnits,
	}
	if phase == PhaseBuy && exec.ShareQuantity == event.ShareQuantityFractional {
		p.RoundingSlack = exec.RoundingSlack()
	}
	return risklimit.Order{PlanID: "order-planned:" + p.ClientOrderID, Planned: p,
		Mark: price, MarkSet: true, MarkSource: event.MarkSourceOfficialClose}, nil
}

// units is a whole number of shares in the configuration's quantity units
// (ADR 0026, D7-F).
func (c *monthLimits) units(shares int64) (int64, error) {
	scale := max(1, c.cfg.Execution.QuantityScale())
	if shares > math.MaxInt64/scale || shares < -math.MaxInt64/scale {
		return 0, fmt.Errorf("%d shares overflow the account's quantity units", shares)
	}
	return shares * scale, nil
}

// name is the name the month's export gives an order, else the listing's.
func (c *monthLimits) name(o Order) string {
	if n := c.m.Placed[o.ID]; n != "" {
		return n
	}
	return o.Ticker
}
