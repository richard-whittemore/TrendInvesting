package reconcile

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// OrderReport is one journalled event on an order: the venue's lifecycle
// report or fill, or the owner's clearance of its rebalance, exactly one of
// the three. ID is its envelope ID, the stable identity an explanation names.
type OrderReport struct {
	ID        string
	Lifecycle *event.LimitOrderLifecyclePayload
	Fill      *event.TargetWeightFillPayload
	Cleared   *event.RebalanceClearedPayload
}

// JournalledOrder is one order the gate released and the venue's reports on
// it, in journal order: every one recorded before the observation, and none
// recorded after it (ADR 0019: "recorded before this reconciliation input").
// The release alone expects nothing of the broker (ADR 0019: "not unsubmitted
// proposals"). A released order is always a limit order with no stop price
// (event.OrderTypeLimit; ADR 0026, point 2).
type JournalledOrder struct {
	Released event.OrderReleasedPayload
	// TimeInForce is the one the order was sent with, as IBKR spells it. No
	// journalled payload states it, so the caller must.
	TimeInForce string
	Reports     []OrderReport
}

// JournalledOrders is the journal's side of the comparison for one account.
// AnchorReadAt is when the last verified reconciliation's open orders were
// read, or the approved starting book's, a whole second; a report dated from
// then on explains a change. Orders must hold every order that could still be
// open, each client order ID once, those the journal has seen end included:
// one left out is unknown when IBKR lists it. An order that has ended, or was
// cleared, may be left out once an anchor recorded after its last report is
// verified; the caller judges that by the journal's order, not by dates.
type JournalledOrders struct {
	AccountID    string
	AnchorReadAt time.Time
	Orders       []JournalledOrder
}

// OpenOrder is one open order as IBKR reports it, ours or unknown: the
// broker snapshot's row and the further attributes ADR 0019 compares. A nil
// figure is one the source did not state; a price of 0 is stated as none.
type OpenOrder struct {
	// BrokerOrder's RemainingQuantity is here what is left to execute, not
	// the order's total.
	event.BrokerOrder
	OrderType      string
	TimeInForce    string
	Quantity       int64
	FilledQuantity *int64
	LimitPrice     *float64
	StopPrice      *float64
}

// OpenOrdersObservation is IBKR's side for one account. ReadAt is when the
// open orders were truly read, a whole second, never the close a later
// reading is stamped as of: a DAY order's expiry arrives between the two (ADR
// 0019, amended 2026-10-18, "the true read time"). Orders and
// Holdings are complete lists: empty when there are none, nil when IBKR's
// could not be read, which is never "none" (ADR 0019, "An unavailable balance
// is not zero"). Quantities are in QuantityScale's units.
type OpenOrdersObservation struct {
	AccountID     string
	ReadAt        time.Time
	QuantityScale int64
	Orders        []OpenOrder
	Holdings      map[string]int64
}

// The kinds of finding.
const (
	// OrderUnknown: IBKR lists an order the journal holds no venue report
	// on.
	OrderUnknown = "unknown-order"
	// OrderMissing: the journal has the order working and IBKR does not list
	// it: lost, cancelled, expired or filled with nothing journalled.
	OrderMissing = "missing-order"
	// OrderChanged: an attribute differs from the journal's.
	OrderChanged = "changed-order"
	// OrderClearedReported: a report journalled after the owner's clearance
	// of the order proves it wrong: a fill, or the venue's first word on an
	// order cleared before it had reported any (ADR 0026, amended 2026-10-18:
	// "proves the clearance wrong"). There is one per order, on its own
	// instrument, for as long as the caller lists the order
	// (JournalledOrders).
	OrderClearedReported = "cleared-order-reported"
	// OrderContainment: the instrument's working sells exceed its holding, so
	// they could fill and open a short: CONTAINMENT REQUIRED (ADR 0019,
	// "Working sell quantity never exceeds the holding").
	OrderContainment = "containment-required"
)

// AttributeChange is one order attribute that differs.
type AttributeChange struct {
	Attribute, Expected, Observed string
}

// OrderFinding is one difference no journalled event explains. InstrumentIDs
// are the instruments it freezes (ADR 0019, "An affected order freezes its
// instrument"), ascending: one, or both when an order's instrument differs.
// On containment, HoldingRead reports whether the broker's holdings were
// read. If false, only an overflow proves containment and Holding is 0 to
// indicate an unread quantity (ADR 0019, "An unavailable balance is not zero").
// WorkingSells stops at the largest int64. Other findings leave HoldingRead
// false and both quantities at zero.
type OrderFinding struct {
	Kind          string
	InstrumentIDs []string
	ClientOrderID string
	BrokerOrderID string
	Changes       []AttributeChange
	Holding       int64
	HoldingRead   bool
	WorkingSells  int64
	Detail        string
}

// OrderExplanation names the journalled events dated from the anchor on that
// account for one order's change. A report dated before the anchor but
// journalled after it still counts in the order's state and is not named here.
type OrderExplanation struct {
	InstrumentID  string
	ClientOrderID string
	EventIDs      []string
}

// OpenOrdersResult is one comparison of an account's open orders. The orders
// agree only when Unverifiable and Findings are both empty. Unverifiable
// names why the evidence could not be compared; Findings then holds only the
// containment the readable rows already prove.
type OpenOrdersResult struct {
	Unverifiable []string
	Findings     []OrderFinding
	Explained    []OrderExplanation
}

// expectedOrder is a journalled order as the venue's reports before the
// cutoff leave it.
type expectedOrder struct {
	order   JournalledOrder
	venueID string // the first reported; empty while only fills are journalled
	// reported is set by the venue's first report: it received the order.
	reported bool
	state    string // a broker order status, or how the order ended
	ended    bool   // the first end stands
	filled   int64
	// cleared is set by the owner's clearance, when it ended the order.
	cleared bool
	events  []string
	// contradictions are the events that prove the clearance wrong.
	contradictions []string
}

// The states of an order its fills completed, and of one the owner cleared.
const (
	orderFilled  = "filled"
	orderCleared = "cleared"
)

// end ends the order in state, unless it has ended already, and says whether
// it did.
func (e *expectedOrder) end(state string) bool {
	if e.ended {
		return false
	}
	e.state, e.ended = state, true
	return true
}

// OpenOrders compares an account's open orders with the journal's (ADR 0019,
// "Apply the same two-set rule to open orders"): every order on either side
// is compared, by client order ID, or by the venue order ID a lifecycle
// report names when IBKR echoes no client order ID.
//
//   - An order is expected from its first venue report until one ends it, its
//     fills complete it or the owner clears it. The first end stands, and an
//     execution after a cancel still counts, as the risk gate reads them
//     (risklimit's ObserveLifecycle and CheckFill). A synthetic report is a
//     dry run's own and expects nothing.
//   - A lifecycle report on an order the venue had acknowledged before the
//     owner cleared it changes nothing here: it agrees that the order
//     reached the venue, and the comparison still names the order if IBKR
//     lists it. ADR 0026 has any report on a cleared order stop the run, and
//     the engines do that themselves: the momentum run refuses it as on a
//     terminal order (event.OrderReports), and Boost refuses it by its own
//     check, and refuses to clear an order the venue has named at all.
//   - A fill journalled after a clearance, or a first word on an order
//     cleared without one, is a finding whatever its date: a delayed report
//     can be dated before the anchor and journalled after it, and the inputs
//     do not say which, so it is never taken as the anchor's.
//   - A report dated after the read is no part of what was read, so the two
//     do not describe one cutoff (ADR 0019, "must describe a coherent
//     cutoff"): unverifiable. One of the read's own second counts, since it
//     was recorded before the observation. A residual race follows: one
//     received in that second but after the true read is compared with a list
//     that could not show it, and gives a false difference, never a false
//     agreement about an order IBKR lists.
//   - Incomplete, inconsistent or unavailable evidence on either side is
//     unverifiable, and so is a read before the anchor. How old a read may
//     otherwise be is the caller's to check.
//   - Working sells are summed over every row that states them, ours and
//     unknown ones in every open status, and reported above the holding even
//     when every order agrees.
//
// It decides no engine state. Its output is ordered by instrument and then
// order identity, whatever order its inputs are in.
func OpenOrders(journal JournalledOrders, observed OpenOrdersObservation) OpenOrdersResult {
	// Reasons name the first of two conflicting orders or rows, so both sides
	// are taken in a fixed order.
	journal.Orders, observed.Orders = slices.Clone(journal.Orders), slices.Clone(observed.Orders)
	slices.SortStableFunc(journal.Orders, func(a, b JournalledOrder) int {
		return cmp.Compare(a.Released.ClientOrderID, b.Released.ClientOrderID)
	})
	slices.SortStableFunc(observed.Orders, func(a, b OpenOrder) int { return cmp.Compare(a.BrokerOrderID, b.BrokerOrderID) })
	expected, reasons := expectedOrders(journal, observed)
	reasons = append(reasons, observationFaults(journal, observed)...)
	r := OpenOrdersResult{Findings: containment(observed)}
	byClient, byVenue := map[string]*expectedOrder{}, map[string]*expectedOrder{}
	for _, e := range expected {
		byClient[e.order.Released.ClientOrderID] = e
		if e.venueID == "" {
			continue
		}
		if other := byVenue[e.venueID]; other != nil {
			reasons = append(reasons, fmt.Sprintf("journalled orders %s and %s share venue order %s", other.order.Released.ClientOrderID, e.order.Released.ClientOrderID, e.venueID))
		}
		byVenue[e.venueID] = e
	}

	seen := map[*expectedOrder]OpenOrder{}
	var unknown []OpenOrder
	for _, o := range observed.Orders {
		e := byClient[o.ClientOrderID]
		if o.ClientOrderID == "" {
			e = byVenue[o.BrokerOrderID]
		}
		if e == nil {
			unknown = append(unknown, o)
			continue
		}
		if first, dup := seen[e]; dup {
			reasons = append(reasons, fmt.Sprintf("broker orders %s and %s are both client order %s", first.BrokerOrderID, o.BrokerOrderID, e.order.Released.ClientOrderID))
		}
		seen[e] = o
	}
	if len(reasons) > 0 {
		slices.Sort(reasons)
		r.Unverifiable = slices.Compact(reasons)
		return r
	}

	released := map[string]bool{}
	for _, j := range journal.Orders {
		released[j.Released.ClientOrderID] = true
	}
	for _, o := range unknown {
		detail := fmt.Sprintf("IBKR lists a %s of %s %s the journal does not hold", o.Side, event.FormatQuantity(o.RemainingQuantity, observed.QuantityScale), o.InstrumentID)
		if released[o.ClientOrderID] {
			detail += "; its release is journalled, but no acknowledgement or fill is"
		}
		r.Findings = append(r.Findings, OrderFinding{
			Kind: OrderUnknown, InstrumentIDs: []string{o.InstrumentID}, ClientOrderID: o.ClientOrderID, BrokerOrderID: o.BrokerOrderID, Detail: detail,
		})
	}
	for _, e := range expected {
		q := e.order.Released
		o, open := seen[e]
		f := OrderFinding{InstrumentIDs: []string{q.InstrumentID}, ClientOrderID: q.ClientOrderID, BrokerOrderID: e.venueID}
		switch {
		case open:
			f.Changes = e.changes(o, observed.QuantityScale)
		case !e.ended:
			f.Kind = OrderMissing
			f.Detail = fmt.Sprintf("the journal has the %s of %s %s %s; IBKR does not list it, and no journalled event ends it", q.Side, event.FormatQuantity(q.Quantity, q.QuantityScale), q.InstrumentID, e.state)
		}
		if len(f.Changes) > 0 {
			f.Kind, f.BrokerOrderID = OrderChanged, o.BrokerOrderID
			if o.InstrumentID != q.InstrumentID {
				f.InstrumentIDs = append(f.InstrumentIDs, o.InstrumentID)
				slices.Sort(f.InstrumentIDs)
			}
			parts := make([]string, 0, len(f.Changes))
			for _, c := range f.Changes {
				parts = append(parts, fmt.Sprintf("%s: expected %s, broker %s", c.Attribute, c.Expected, c.Observed))
			}
			f.Detail = strings.Join(parts, "; ")
		}
		if f.Kind != "" {
			r.Findings = append(r.Findings, f)
		}
		switch {
		case len(e.contradictions) > 0:
			quoted := make([]string, 0, len(e.contradictions))
			for _, id := range e.contradictions {
				quoted = append(quoted, strconv.Quote(id))
			}
			r.Findings = append(r.Findings, OrderFinding{
				Kind: OrderClearedReported, InstrumentIDs: []string{q.InstrumentID}, ClientOrderID: q.ClientOrderID, BrokerOrderID: e.venueID,
				Detail: fmt.Sprintf("the owner cleared the %s of %s %s, and journalled event(s) %s after the clearance prove it wrong; %s filled in all", q.Side,
					event.FormatQuantity(q.Quantity, q.QuantityScale), q.InstrumentID, strings.Join(quoted, ", "), event.FormatQuantity(e.filled, q.QuantityScale)),
			})
		case f.Kind == "" && len(e.events) > 0:
			r.Explained = append(r.Explained, OrderExplanation{InstrumentID: q.InstrumentID, ClientOrderID: q.ClientOrderID, EventIDs: e.events})
		}
	}
	slices.SortFunc(r.Findings, func(a, b OrderFinding) int {
		return cmp.Or(slices.Compare(a.InstrumentIDs, b.InstrumentIDs), cmp.Compare(a.ClientOrderID, b.ClientOrderID),
			cmp.Compare(a.BrokerOrderID, b.BrokerOrderID), cmp.Compare(a.Kind, b.Kind))
	})
	slices.SortFunc(r.Explained, func(a, b OrderExplanation) int {
		return cmp.Or(cmp.Compare(a.InstrumentID, b.InstrumentID), cmp.Compare(a.ClientOrderID, b.ClientOrderID))
	})
	return r
}

// expectedOrders applies each journalled order's reports, and returns the
// orders a venue has reported on, with why any report could not be applied.
func expectedOrders(journal JournalledOrders, observed OpenOrdersObservation) (expected []*expectedOrder, reasons []string) {
	released, fills := map[string]bool{}, map[string]event.TargetWeightFillPayload{}
	for _, j := range journal.Orders {
		q := j.Released
		if released[q.ClientOrderID] {
			reasons = append(reasons, fmt.Sprintf("order %s is released twice", q.ClientOrderID))
			continue
		}
		released[q.ClientOrderID] = true
		if q.ClientOrderID == "" || q.InstrumentID == "" || q.Quantity <= 0 {
			reasons = append(reasons, fmt.Sprintf("order %q does not state a client order id, an instrument and a positive quantity", q.ClientOrderID))
		}
		if q.AccountID != journal.AccountID {
			reasons = append(reasons, fmt.Sprintf("order %s is of another account", q.ClientOrderID))
		}
		if q.QuantityScale != observed.QuantityScale {
			reasons = append(reasons, fmt.Sprintf("order %s has quantity scale %d; the observation's is %d", q.ClientOrderID, q.QuantityScale, observed.QuantityScale))
		}
		if j.TimeInForce == "" {
			reasons = append(reasons, fmt.Sprintf("order %s: the time in force it was sent with is not stated", q.ClientOrderID))
		}
		e := &expectedOrder{order: j, state: event.BrokerOrderWorking}
		for _, p := range j.Reports {
			wasCleared, wasReported := e.cleared, e.reported
			at, changed, err := e.apply(p, fills)
			switch {
			case err != nil:
				reasons = append(reasons, fmt.Sprintf("order %s: report %q: %v", q.ClientOrderID, p.ID, err))
			case at.After(observed.ReadAt):
				reasons = append(reasons, fmt.Sprintf("order %s: report %q is dated %s, after the open orders were read", q.ClientOrderID, p.ID, stamp(at)))
			case wasCleared && (changed || e.reported != wasReported):
				// Judged by its place in the journal, whatever its date.
				e.contradictions = append(e.contradictions, p.ID)
			case at.Before(journal.AnchorReadAt):
				// Dated before the anchor, it is no change since it.
			case changed:
				e.events = append(e.events, p.ID)
			}
		}
		if e.reported {
			expected = append(expected, e)
		}
	}
	return expected, reasons
}

// apply applies one report to the order, and returns the second it is dated
// and whether it changed the order; a report delivered again, or a status
// after the order ended, changes nothing. fills holds the account's fills
// applied so far, by fill ID.
func (e *expectedOrder) apply(p OrderReport, fills map[string]event.TargetWeightFillPayload) (at time.Time, changed bool, err error) {
	stated := 0
	for _, ok := range []bool{p.Lifecycle != nil, p.Fill != nil, p.Cleared != nil} {
		if ok {
			stated++
		}
	}
	switch {
	case p.ID == "":
		return at, false, errors.New("it has no event id")
	case stated != 1:
		return at, false, errors.New("it is not exactly one lifecycle report, fill or clearance")
	case p.Lifecycle != nil:
		at = p.Lifecycle.OccurredAt
		changed, err = e.applyLifecycle(*p.Lifecycle)
	case p.Fill != nil:
		at = p.Fill.FilledAt
		changed, err = e.applyFill(*p.Fill, fills)
	default:
		at = p.Cleared.AsOf
		changed, err = e.applyClearance(*p.Cleared)
	}
	return at.Truncate(time.Second), changed, err
}

// applyLifecycle applies the venue's word on the order. The first venue order
// ID named stands, as the risk gate keeps it (risklimit's learnVenue): a row
// under a later one is then a changed or an unknown order.
func (e *expectedOrder) applyLifecycle(p event.LimitOrderLifecyclePayload) (bool, error) {
	q := e.order.Released
	if err := p.Validate(); err != nil {
		return false, err
	}
	if !p.Describes(q) {
		return false, fmt.Errorf("it reports order %s and describes no order %s as released", p.ClientOrderID, q.ClientOrderID)
	}
	if p.Synthetic {
		return false, nil
	}
	first := !e.reported
	e.reported = true
	if e.venueID == "" {
		e.venueID = p.OrderID
	}
	if p.Terminal() {
		return e.end(p.Status), nil
	}
	state := p.Status
	if state == event.OrderLifecycleStatusSubmitted {
		state = event.BrokerOrderWorking
	}
	if e.ended || (state == e.state && !first) {
		return false, nil
	}
	e.state = state
	return true, nil
}

func (e *expectedOrder) applyFill(p event.TargetWeightFillPayload, fills map[string]event.TargetWeightFillPayload) (bool, error) {
	q := e.order.Released
	if err := p.Validate(); err != nil {
		return false, err
	}
	if p.ClientOrderID != q.ClientOrderID || p.AccountID != q.AccountID || p.InstrumentID != q.InstrumentID || p.Side != q.Side || p.QuantityScale != q.QuantityScale {
		return false, fmt.Errorf("it fills order %s and describes no order %s as released", p.ClientOrderID, q.ClientOrderID)
	}
	if seen, dup := fills[p.FillID]; dup {
		if seen.SameExecution(p) {
			return false, nil
		}
		return false, fmt.Errorf("it reuses fill id %s for a different execution", p.FillID)
	}
	if p.Quantity > q.Quantity-e.filled {
		return false, fmt.Errorf("it takes the order past its %s shares", event.FormatQuantity(q.Quantity, q.QuantityScale))
	}
	fills[p.FillID] = p
	e.filled += p.Quantity
	e.reported = true
	if e.filled == q.Quantity {
		e.end(orderFilled)
	}
	return true, nil
}

func (e *expectedOrder) applyClearance(p event.RebalanceClearedPayload) (bool, error) {
	q := e.order.Released
	if err := p.Validate(); err != nil {
		return false, err
	}
	if p.AccountID != q.AccountID || p.DecisionID != q.Tag || !slices.Contains(p.ClientOrderIDs, q.ClientOrderID) {
		return false, fmt.Errorf("it does not clear order %s as released", q.ClientOrderID)
	}
	changed := e.end(orderCleared)
	e.cleared = e.cleared || changed
	return changed, nil
}

// changes names each attribute of o, its open order at IBKR, that differs
// from e.
func (e *expectedOrder) changes(o OpenOrder, scale int64) []AttributeChange {
	var changes []AttributeChange
	add := func(attribute, want, got string, same bool) {
		if !same {
			changes = append(changes, AttributeChange{Attribute: attribute, Expected: want, Observed: got})
		}
	}
	text := func(attribute, want, got string) { add(attribute, want, got, want == got) }
	units := func(attribute string, want, got int64) {
		add(attribute, event.FormatQuantity(want, scale), event.FormatQuantity(got, scale), want == got)
	}
	price := func(x float64) string { return strconv.FormatFloat(x, 'f', -1, 64) }
	q := e.order.Released
	if e.venueID != "" {
		text("broker order id", e.venueID, o.BrokerOrderID)
	}
	text("instrument", q.InstrumentID, o.InstrumentID)
	text("side", q.Side, o.Side)
	text("order type", event.OrderTypeLimit, o.OrderType)
	units("quantity", q.Quantity, o.Quantity)
	units("filled quantity", e.filled, *o.FilledQuantity)
	units("remaining quantity", q.Quantity-e.filled, o.RemainingQuantity)
	add("limit price", price(q.LimitPrice), price(*o.LimitPrice), event.SameLimitPrice(q.LimitPrice, *o.LimitPrice))
	// No released order has a stop price, and a stated one is never negative.
	add("stop price", "0", price(*o.StopPrice), *o.StopPrice <= 0)
	text("time in force", e.order.TimeInForce, o.TimeInForce)
	text("lifecycle state", e.state, o.Status)
	return changes
}

// observationFaults is why observed cannot be compared with journal: it is
// unread, incomplete, inconsistent, from before the anchor or of another
// account.
func observationFaults(journal JournalledOrders, observed OpenOrdersObservation) []string {
	var reasons []string
	if observed.AccountID == "" || observed.AccountID != journal.AccountID {
		reasons = append(reasons, "the journal and the observation do not name one account")
	}
	if observed.ReadAt.IsZero() {
		reasons = append(reasons, "when the open orders were read is not stated")
	}
	if observed.ReadAt.Nanosecond() != 0 || journal.AnchorReadAt.Nanosecond() != 0 {
		reasons = append(reasons, "the read and the anchor are not each on a whole second")
	}
	switch {
	case journal.AnchorReadAt.IsZero():
		reasons = append(reasons, "there is no verified anchor to compare the open orders from")
	case observed.ReadAt.Before(journal.AnchorReadAt):
		reasons = append(reasons, fmt.Sprintf("the open orders read at %s precede the anchor read at %s", stamp(observed.ReadAt), stamp(journal.AnchorReadAt)))
	}
	if observed.QuantityScale != 0 && observed.QuantityScale != event.FractionalQuantityScale {
		reasons = append(reasons, fmt.Sprintf("the observation's quantity scale %d is not recognised", observed.QuantityScale))
	}
	if observed.Holdings == nil {
		reasons = append(reasons, "the broker's holdings could not be read, so working sells cannot be checked against them")
	}
	if observed.Orders == nil {
		reasons = append(reasons, "the broker's open orders could not be read")
	}
	clients, brokers := map[string]bool{}, map[string]bool{}
	for _, o := range observed.Orders {
		for _, fault := range o.faults() {
			reasons = append(reasons, fmt.Sprintf("broker order %q: %s", o.BrokerOrderID, fault))
		}
		if brokers[o.BrokerOrderID] {
			reasons = append(reasons, fmt.Sprintf("broker order %q is listed twice", o.BrokerOrderID))
		}
		if o.ClientOrderID != "" && clients[o.ClientOrderID] {
			reasons = append(reasons, fmt.Sprintf("client order %q is listed twice", o.ClientOrderID))
		}
		brokers[o.BrokerOrderID], clients[o.ClientOrderID] = true, true
	}
	return reasons
}

// faults is each attribute of o that is not stated or not possible.
func (o OpenOrder) faults() []string {
	var faults []string
	require := func(ok bool, fault string) {
		if !ok {
			faults = append(faults, fault)
		}
	}
	stated := func(x *float64) bool { return x != nil && *x >= 0 && !math.IsInf(*x, 1) }
	require(o.BrokerOrderID != "", "broker order id is not stated")
	require(o.InstrumentID != "", "instrument is not stated")
	require(o.Side == event.OrderSideBuy || o.Side == event.OrderSideSell, "side is not buy or sell")
	require(slices.Contains([]string{event.BrokerOrderWorking, event.BrokerOrderPending, event.BrokerOrderCancelPending}, o.Status), "status is not one of an open order")
	require(o.OrderType != "", "order type is not stated")
	require(o.TimeInForce != "", "time in force is not stated")
	require(stated(o.LimitPrice), "limit price is not stated as a finite figure, 0 for none")
	require(!stated(o.LimitPrice) || *o.LimitPrice > 0 || o.OrderType != event.OrderTypeLimit, "limit price is none on a limit order")
	require(stated(o.StopPrice), "stop price is not stated as a finite figure, 0 for none")
	require(o.FilledQuantity != nil, "filled quantity is not stated")
	require(o.Quantity > 0 && o.RemainingQuantity > 0 && (o.FilledQuantity == nil ||
		*o.FilledQuantity >= 0 && o.Quantity-*o.FilledQuantity == o.RemainingQuantity), "quantities are not a positive total less what is filled")
	return faults
}

// containment reports working sells above the holding in instrument order
// (ADR 0019, "Working sell quantity never exceeds the holding"). It counts
// duplicate rows separately to fail closed. Deduplicating by broker ID risks
// understating how much could execute. Unread holdings leave the result
// unverifiable, but an overflow exceeds every representable holding.
func containment(observed OpenOrdersObservation) []OrderFinding {
	sells := map[string]int64{}
	overflow := map[string]bool{}
	for _, o := range observed.Orders {
		if o.Side != event.OrderSideSell || o.InstrumentID == "" || o.RemainingQuantity <= 0 {
			continue
		}
		id := o.InstrumentID
		if o.RemainingQuantity > math.MaxInt64-sells[id] {
			overflow[id] = true
			sells[id] = math.MaxInt64
		} else {
			sells[id] += o.RemainingQuantity
		}
	}
	var findings []OrderFinding
	holdingRead := observed.Holdings != nil
	for _, id := range slices.Sorted(maps.Keys(sells)) {
		holding := observed.Holdings[id]
		if !overflow[id] && (!holdingRead || sells[id] <= holding) {
			continue
		}
		var detail string
		if overflow[id] {
			detail = fmt.Sprintf("CONTAINMENT REQUIRED: working sells of %s exceed the largest representable quantity, so they could open a short", id)
			if !holdingRead {
				detail += ". The holding was not read."
			} else {
				detail += " even with " + event.FormatQuantity(holding, observed.QuantityScale) + " held"
			}
		} else {
			detail = fmt.Sprintf("CONTAINMENT REQUIRED: working sells of %s %s exceed the %s held, so they could open a short",
				event.FormatQuantity(sells[id], observed.QuantityScale), id, event.FormatQuantity(holding, observed.QuantityScale))
		}
		findings = append(findings, OrderFinding{
			Kind: OrderContainment, InstrumentIDs: []string{id},
			Holding: holding, HoldingRead: holdingRead, WorkingSells: sells[id],
			Detail: detail,
		})
	}
	return findings
}
