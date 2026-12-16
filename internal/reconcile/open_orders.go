package reconcile

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// OrderReport is one journalled venue report on an order: a lifecycle report
// or a fill, exactly one of the two. ID is its envelope ID, the stable
// identity an explanation names.
type OrderReport struct {
	ID        string
	Lifecycle *event.LimitOrderLifecyclePayload
	Fill      *event.TargetWeightFillPayload
}

// JournalledOrder is one order the gate released and the venue's reports on
// it, in journal order. The release alone expects nothing of the broker (ADR
// 0019: "not unsubmitted proposals"). A released order is always a limit
// order with no stop price (event.OrderTypeLimit; ADR 0026, point 2).
type JournalledOrder struct {
	Released event.OrderReleasedPayload
	// TimeInForce is the one the order was sent with, as IBKR spells it. No
	// journalled payload states it, so the caller must.
	TimeInForce string
	Reports     []OrderReport
}

// JournalledOrders is the journal's side of the comparison for one account.
// AnchorAsOf is when the last verified reconciliation, or the approved
// starting book, was taken; a report dated from then on explains a change.
// Orders must hold every order that could still be open, each client order ID
// once, those the journal has seen end included: one left out is unknown when
// IBKR lists it.
type JournalledOrders struct {
	AccountID  string
	AnchorAsOf time.Time
	Orders     []JournalledOrder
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

// OpenOrdersObservation is IBKR's side for one account at AsOf. Orders and
// Holdings are complete lists: empty when there are none, nil when IBKR's
// could not be read, which is never "none" (ADR 0019, "An unavailable balance
// is not zero"). Quantities are in QuantityScale's units.
type OpenOrdersObservation struct {
	AccountID     string
	AsOf          time.Time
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
// Holding and WorkingSells are set on containment only, and WorkingSells
// stops at the largest int64.
type OrderFinding struct {
	Kind          string
	InstrumentIDs []string
	ClientOrderID string
	BrokerOrderID string
	Changes       []AttributeChange
	Holding       int64
	WorkingSells  int64
	Detail        string
}

// OrderExplanation names the journalled events since the anchor that account
// for one order's change exactly.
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
	venueID string // empty while only fills are journalled
	state   string // a broker order status, or how the order ended
	ended   bool
	filled  int64
	events  []string
}

// orderFilled is the state of an order its fills completed.
const orderFilled = "filled"

// OpenOrders compares an account's open orders with the journal's (ADR 0019,
// "Apply the same two-set rule to open orders"): every order on either side
// is compared, by client order ID, or by the venue order ID a lifecycle
// report names when IBKR echoes no client order ID.
//
//   - An order is expected from its first venue report, by the rule
//     event.OrderReports reads reports by, until one ends it. A synthetic
//     report is a dry run's own and expects nothing.
//   - Reports dated before the observation count, to the second, as Classify
//     counts changes; a later one explains nothing yet.
//   - Incomplete, inconsistent, stale or unavailable evidence on either side
//     is unverifiable.
//   - Working sells are summed over every row that states them, ours and
//     unknown ones in every open status, and reported above the holding even
//     when every order agrees.
//
// It decides no engine state. Its output is ordered by instrument and then
// order identity, whatever order its inputs are in.
func OpenOrders(journal JournalledOrders, observed OpenOrdersObservation) OpenOrdersResult {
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
			detail += "; its release is journalled, but no acknowledgement or fill is before the reading"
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
		switch {
		case f.Kind != "":
			r.Findings = append(r.Findings, f)
		case len(e.events) > 0:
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

// expectedOrders applies each journalled order's reports dated before the
// observation, and returns the orders a venue has reported on, with why any
// report could not be applied.
func expectedOrders(journal JournalledOrders, observed OpenOrdersObservation) (expected []*expectedOrder, reasons []string) {
	reports := event.NewOrderReports()
	for _, j := range journal.Orders {
		q := j.Released
		if _, dup := reports.Order(q.ClientOrderID); dup {
			reasons = append(reasons, fmt.Sprintf("order %s is released twice", q.ClientOrderID))
			continue
		}
		reports.Release(q)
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
		e, faults := applyReports(reports, j, journal.AnchorAsOf, observed.AsOf)
		reasons = append(reasons, faults...)
		if o, _ := reports.Order(q.ClientOrderID); o.Venue {
			e.filled = o.Filled
			if e.filled == q.Quantity {
				e.state, e.ended = orderFilled, true
			}
			expected = append(expected, e)
		}
	}
	return expected, reasons
}

// applyReports reads j's reports dated before cutoff through reports, and
// returns the order as they leave it, its fills aside, with the events dated
// from anchor on.
func applyReports(reports *event.OrderReports, j JournalledOrder, anchor, cutoff time.Time) (e *expectedOrder, faults []string) {
	e = &expectedOrder{order: j, state: event.BrokerOrderWorking}
	for _, p := range j.Reports {
		if p.ID == "" || (p.Lifecycle == nil) == (p.Fill == nil) {
			faults = append(faults, fmt.Sprintf("order %s: report %q has no event id, or is not one lifecycle report or one fill", j.Released.ClientOrderID, p.ID))
			continue
		}
		var at time.Time
		var client string
		if p.Lifecycle != nil {
			at, client = p.Lifecycle.OccurredAt, p.Lifecycle.ClientOrderID
		} else {
			at, client = p.Fill.FilledAt, p.Fill.ClientOrderID
		}
		at = at.Truncate(time.Second)
		if client != j.Released.ClientOrderID {
			faults = append(faults, fmt.Sprintf("order %s: report %s is on order %s", j.Released.ClientOrderID, p.ID, client))
			continue
		}
		if !at.Before(cutoff) || (p.Lifecycle != nil && p.Lifecycle.Synthetic) {
			continue
		}
		var err error
		redelivered := false
		if p.Lifecycle != nil {
			_, err = reports.Lifecycle(*p.Lifecycle)
		} else {
			_, redelivered, err = reports.Fill(*p.Fill)
		}
		if err != nil {
			faults = append(faults, fmt.Sprintf("report %s %v", p.ID, err))
			continue
		}
		if p.Lifecycle != nil {
			if e.venueID != "" && p.Lifecycle.OrderID != e.venueID {
				faults = append(faults, fmt.Sprintf("order %s is reported as venue order %s and as venue order %s", client, e.venueID, p.Lifecycle.OrderID))
			}
			e.venueID = p.Lifecycle.OrderID
			e.ended = p.Lifecycle.Terminal()
			if e.state = p.Lifecycle.Status; e.state == event.OrderLifecycleStatusSubmitted {
				e.state = event.BrokerOrderWorking
			}
		}
		if !redelivered && !at.Before(anchor) {
			e.events = append(e.events, p.ID)
		}
	}
	return e, faults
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
// unread, incomplete, inconsistent, stale or of another account.
func observationFaults(journal JournalledOrders, observed OpenOrdersObservation) []string {
	var reasons []string
	if observed.AccountID == "" || observed.AccountID != journal.AccountID {
		reasons = append(reasons, "the journal and the observation do not name one account")
	}
	switch {
	case journal.AnchorAsOf.IsZero():
		reasons = append(reasons, "there is no verified anchor to compare the open orders from")
	case observed.AsOf.Before(journal.AnchorAsOf):
		reasons = append(reasons, fmt.Sprintf("the observation as of %s precedes the anchor as of %s", stamp(observed.AsOf), stamp(journal.AnchorAsOf)))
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

// containment is a finding for each instrument whose working sells exceed its
// holding (ADR 0019, "Working sell quantity never exceeds the holding"), by
// instrument. Holdings that were not read prove nothing here; the result is
// then unverifiable.
func containment(observed OpenOrdersObservation) []OrderFinding {
	if observed.Holdings == nil {
		return nil
	}
	sells := map[string]int64{}
	for _, o := range observed.Orders {
		if o.Side != event.OrderSideSell || o.InstrumentID == "" || o.RemainingQuantity <= 0 {
			continue
		}
		// The sum stops at the largest int64 rather than wrapping.
		sells[o.InstrumentID] += min(o.RemainingQuantity, math.MaxInt64-sells[o.InstrumentID])
	}
	var findings []OrderFinding
	for _, id := range slices.Sorted(maps.Keys(sells)) {
		holding := observed.Holdings[id]
		if sells[id] <= holding {
			continue
		}
		findings = append(findings, OrderFinding{
			Kind: OrderContainment, InstrumentIDs: []string{id}, Holding: holding, WorkingSells: sells[id],
			Detail: fmt.Sprintf("CONTAINMENT REQUIRED: working sells of %s %s exceed the %s held, so they could open a short",
				event.FormatQuantity(sells[id], observed.QuantityScale), id, event.FormatQuantity(holding, observed.QuantityScale)),
		})
	}
	return findings
}
