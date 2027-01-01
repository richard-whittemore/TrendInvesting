package event

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// ErrNotReleased is OrderReports' refusal of a report naming an order the
// run never released.
var ErrNotReleased = errors.New("which this run never released")

// OrderReports is the rule by which a run that reads fills (the momentum
// run) reads the venue's reports on the orders it released. The engine
// applies it, and the reporter reads the log by it, so a report this rule
// refuses is never taken as read (ADR 0022; ADR 0019, "Alerting"). Restart
// recovery reads recorded facts by this same rule (ADR 0027). A report that
// only the engine's risk gate refuses passes this rule, though the engine
// counted it in no book: the log marks it with strategy.input.refused
// (InputRefusedPayload), and those readers count nothing from a report so
// marked (journal.Refusals). A log of rules before 1.43.0 holds no mark, so
// there they take it as read.
//
// A report is read when it names a released order that is not yet terminal
// and describes it: a lifecycle report its account, instrument, side,
// quantity and limit (LimitOrderLifecyclePayload's Describes); a fill its
// account, instrument and side, taking the order no further than its
// quantity in total, under a fill id no other execution has used, since a
// fill id names one execution across the account (TargetWeightFillPayload).
// A buy's debit, including commission, must fit the finite monetary range
// (BuyCost; ADR 0026, "Worst-case cost") before any fill state changes.
// The same execution delivered again (SameExecution) is a redelivery and
// changes nothing. An order becomes terminal on a lifecycle report that is
// terminal (cancelled or invalid; LimitOrderLifecyclePayload's Terminal), on
// the fill that completes its quantity, on the owner's clearance (Clear), or
// on its retirement as an order no venue received (Retire).
//
// CheckLifecycle, CheckRetire and CheckFill are the rule alone, changing
// nothing: a caller with another book to ask reads a report here only once
// both accept it, and a report the check accepts is always read.
//
// An IBKR broker snapshot's listing names an order too (ADR 0026, point 2,
// note of 2026-12-24): a named order is never retired as never sent, and a
// listing of an order already retired proves that retirement wrong. A caller
// that reads listings asks CheckListings of each snapshot before
// LearnListings, and learns nothing from one CheckListings refuses; which
// snapshots count is the caller's choice (the momentum run: those its risk
// gate accepted; restart read-back: every one of the account that decodes).
// The reporter reads no listings.
type OrderReports struct {
	orders map[string]*ReportedOrder
	fills  map[string]TargetWeightFillPayload
}

// ReportedOrder is one released order and what the venue has reported of it.
type ReportedOrder struct {
	Released OrderReleasedPayload
	Filled   int64
	Terminal bool
	Fills    map[string]TargetWeightFillPayload // its fills read, by fill id
	// Venue is set once a lifecycle report or a fill on it is read, one the
	// run refused names it (Refused), or an IRA broker snapshot the caller
	// counts lists it (LearnListings): the venue received it, or may have,
	// so it can no longer be retired as never sent.
	Venue bool
	// Retired is set once its retirement as never sent is read (Retire).
	Retired bool
}

// NewOrderReports returns the rule with no order released.
func NewOrderReports() *OrderReports {
	return &OrderReports{orders: map[string]*ReportedOrder{}, fills: map[string]TargetWeightFillPayload{}}
}

// StageReleases copies the order book for a new rebalance (ADR 0026, points
// 3 and 5). Even a report on a reused client order ID must leave the live
// book unchanged if the input is refused (ADR 0017).
func (r *OrderReports) StageReleases() *OrderReports {
	orders := make(map[string]*ReportedOrder, len(r.orders))
	for id, order := range r.orders {
		staged := *order
		staged.Fills = maps.Clone(order.Fills)
		orders[id] = &staged
	}
	return &OrderReports{orders: orders, fills: maps.Clone(r.fills)}
}

// Release starts reading reports on o. A client order ID names one order, so
// a later release under it keeps the first.
func (r *OrderReports) Release(o OrderReleasedPayload) {
	if _, seen := r.orders[o.ClientOrderID]; !seen {
		r.orders[o.ClientOrderID] = &ReportedOrder{Released: o, Fills: map[string]TargetWeightFillPayload{}}
	}
}

// Order returns the released order under a client order ID.
func (r *OrderReports) Order(clientOrderID string) (*ReportedOrder, bool) {
	o, ok := r.orders[clientOrderID]
	return o, ok
}

// Working returns the client order IDs of the released orders not yet
// terminal, sorted.
func (r *OrderReports) Working() []string {
	var out []string
	for _, id := range slices.Sorted(maps.Keys(r.orders)) {
		if !r.orders[id].Terminal {
			out = append(out, id)
		}
	}
	return out
}

// Clear reads the owner's clearance of the rebalance in progress, or says
// why it is not read: an order must be working, and the clearance must be
// for the account of the orders working, name the rebalance they serve
// (their Tag) and every one of them, exactly, each dealt with at the broker
// (RebalanceClearedPayload). Once read, each order named is terminal, so a
// later venue report on it is refused as on a terminal order (ADR 0026,
// point 5).
func (r *OrderReports) Clear(p RebalanceClearedPayload) error {
	working := r.Working()
	if len(working) == 0 {
		return errors.New("no rebalance is in progress, every order released is terminal")
	}
	for _, id := range working {
		o := r.orders[id].Released
		switch {
		case o.AccountID != p.AccountID:
			return fmt.Errorf("is for account %q, but order %s is %q's", p.AccountID, id, o.AccountID)
		case o.Tag != p.DecisionID:
			return fmt.Errorf("names %s, but the rebalance in progress is %s", p.DecisionID, o.Tag)
		}
	}
	if !slices.Equal(p.ClientOrderIDs, working) {
		return fmt.Errorf("names orders %v, but the orders not terminal are %v: name exactly those, each dealt with at the broker", p.ClientOrderIDs, working)
	}
	for _, id := range working {
		r.orders[id].Terminal = true
	}
	return nil
}

// CheckLifecycle returns the released order a lifecycle report names, or
// says why the report is not read. It changes nothing.
func (r *OrderReports) CheckLifecycle(p LimitOrderLifecyclePayload) (*ReportedOrder, error) {
	o, err := r.open(p.ClientOrderID)
	if err != nil {
		return nil, err
	}
	if !p.Describes(o.Released) {
		q := o.Released
		return nil, fmt.Errorf("reports %s %s %s %s at %v, which describes no order %s as released (%s %s %s %s at %v)",
			p.AccountID, p.Side, FormatQuantity(p.Quantity, p.QuantityScale), p.InstrumentID, p.LimitPrice, q.ClientOrderID, q.AccountID, q.Side, FormatQuantity(q.Quantity, q.QuantityScale), q.InstrumentID, q.LimitPrice)
	}
	return o, nil
}

// Lifecycle reads a lifecycle report, or says why it is not read
// (CheckLifecycle). The returned order's Terminal says whether the report
// made it terminal.
func (r *OrderReports) Lifecycle(p LimitOrderLifecyclePayload) (*ReportedOrder, error) {
	o, err := r.CheckLifecycle(p)
	if err != nil {
		return nil, err
	}
	o.Venue = true
	if p.Terminal() {
		o.Terminal = true
	}
	return o, nil
}

// LearnListings reads, from a broker snapshot, which released orders IBKR
// lists: a row of the snapshot's account with an order's exact client order
// ID and instrument names it, so it reached IBKR and is never retired as
// never sent (ADR 0026, point 2, note of 2026-12-24). A row that differs in
// any of the three names nothing. A listing neither fills nor ends an order,
// and a later snapshot that leaves it out undoes nothing. It checks nothing
// itself: the caller asks CheckListings of the same snapshot first and calls
// this only when that passes, and decides which snapshots count (the
// momentum run: those its gate accepted; read-back: every one that decodes).
func (r *OrderReports) LearnListings(p BrokerSnapshotPayload) {
	for _, o := range r.listed(p) {
		o.Venue = true
	}
}

// CheckListings says why a broker snapshot is refused: it lists, by the same
// exact rows as LearnListings, an order already retired as never sent, so
// the retirement was wrong and the run stops for a person (ADR 0026, point
// 2, note of 2026-12-24; fail closed, AGENTS.md). It compares the snapshot's
// account itself, since it is asked before the risk gate reads the snapshot.
// It changes nothing.
func (r *OrderReports) CheckListings(p BrokerSnapshotPayload) error {
	for _, o := range r.listed(p) {
		if o.Retired {
			return fmt.Errorf("lists order %s, which was retired as never sent: IBKR holds it, so the retirement was wrong. Keep the run stopped, check the order at IBKR and cancel it there (docs/manual/momentum.md, \"IBKR lists an order, and its retirement\")", o.Released.ClientOrderID)
		}
	}
	return nil
}

// listed returns the released orders a broker snapshot's rows name exactly:
// the snapshot's account, the order's client order ID and its instrument.
func (r *OrderReports) listed(p BrokerSnapshotPayload) []*ReportedOrder {
	var out []*ReportedOrder
	for _, l := range p.OpenOrders {
		o, ok := r.orders[l.ClientOrderID]
		if ok && l.ClientOrderID != "" && o.Released.AccountID == p.AccountID && o.Released.InstrumentID == l.InstrumentID {
			out = append(out, o)
		}
	}
	return out
}

// Refused reads, from a venue's report in that the run refused, only which
// released orders it may be about (VenueReportNames): the venue may have
// received each, so none is retired as never sent (Retire). Nothing else
// changes: each stays as working and as filled as it was. Any other input
// changes nothing. others are the books that hold the rest of the run's
// orders, when it keeps more than one: a report on an order in one of them
// matches an order of the run.
func (r *OrderReports) Refused(in Envelope, others ...*OrderReports) {
	names, ok := VenueReportNames(in, func(id string) bool {
		return slices.ContainsFunc(append(others, r), func(book *OrderReports) bool { _, held := book.orders[id]; return held })
	})
	if !ok {
		return
	}
	for id, o := range r.orders {
		if names(id) {
			o.Venue = true
		}
	}
}

// Retire reads the retirement of a released order the adapter never sent,
// or says why it is not read: the session it was released for ended before
// it could be sent, or the owner retired an order the adapter can never
// send (the owner's decision of 2026-10-22; ADR 0026, point 2, "Boost",
// amended 2026-10-22, clarified 2026-12-16). It must describe a nonterminal
// order as released (OrderRetiredPayload's Describes). An accepted lifecycle
// report, fill or IBKR listing (LearnListings) naming the order shows it
// was sent. A refused fill or lifecycle report naming it (Refused) means
// it may have been sent. Both cases block retirement (Venue). Once retired,
// the order is terminal with nothing filled, so a later venue report on it
// is refused as on any terminal order.
func (r *OrderReports) Retire(p OrderRetiredPayload) (*ReportedOrder, error) {
	o, err := r.CheckRetire(p)
	if err != nil {
		return nil, err
	}
	o.Terminal, o.Retired = true, true
	return o, nil
}

// CheckRetire returns the released order a retirement names, or says why
// Retire would not read it. It changes nothing.
func (r *OrderReports) CheckRetire(p OrderRetiredPayload) (*ReportedOrder, error) {
	o, err := r.open(p.ClientOrderID)
	if err != nil {
		return nil, err
	}
	q := o.Released
	switch {
	case !p.Describes(q):
		return nil, fmt.Errorf("retires %s %s %d %s at %v, which describes no order %s as released (%s %s %d %s at %v)",
			p.AccountID, p.Side, p.Quantity, p.InstrumentID, p.LimitPrice, q.ClientOrderID, q.AccountID, q.Side, q.Quantity, q.InstrumentID, q.LimitPrice)
	case o.Venue:
		return nil, fmt.Errorf("retires order %s, which a venue record names, so it was sent or may have been: only an order no venue received is retired", q.ClientOrderID)
	}
	return o, nil
}

// CheckFill returns the released order a fill names, or says why the fill is
// not read. redelivery is true for the same execution read before. It
// changes nothing.
func (r *OrderReports) CheckFill(p TargetWeightFillPayload) (o *ReportedOrder, redelivery bool, err error) {
	if seen, dup := r.fills[p.FillID]; dup {
		if seen.SameExecution(p) {
			return r.orders[seen.ClientOrderID], true, nil
		}
		return nil, false, fmt.Errorf("reuses fill id %s for a different execution", p.FillID)
	}
	if o, err = r.open(p.ClientOrderID); err != nil {
		return nil, false, err
	}
	q := o.Released
	if p.QuantityScale != q.QuantityScale {
		return nil, false, fmt.Errorf("quantity scale %d differs from released order %s scale %d", p.QuantityScale, q.ClientOrderID, q.QuantityScale)
	}
	if p.Quantity <= 0 {
		return nil, false, errors.New("fill quantity must be positive")
	}
	if p.AccountID != q.AccountID || p.InstrumentID != q.InstrumentID || p.Side != q.Side {
		return nil, false, fmt.Errorf("describes %s %s %s, but order %s is %s %s %s", p.AccountID, p.Side, p.InstrumentID, q.ClientOrderID, q.AccountID, q.Side, q.InstrumentID)
	}
	// Against what remains, not the sum: the sum can wrap past int64.
	if p.Quantity > q.Quantity-o.Filled {
		return nil, false, fmt.Errorf("takes order %s past its %s shares", q.ClientOrderID, FormatQuantity(q.Quantity, q.QuantityScale))
	}
	if p.Side == OrderSideBuy {
		if _, err := BuyCost(p.Quantity, p.QuantityScale, p.Price, p.Commission); err != nil {
			return nil, false, err
		}
	}
	return o, false, nil
}

// Fill reads a fill, or says why it is not read (CheckFill). A redelivery
// changes nothing; otherwise the returned order's Terminal says whether the
// fill completed it.
func (r *OrderReports) Fill(p TargetWeightFillPayload) (o *ReportedOrder, redelivery bool, err error) {
	if o, redelivery, err = r.CheckFill(p); err != nil || redelivery {
		return o, redelivery, err
	}
	r.fills[p.FillID] = p
	o.Venue = true
	o.Fills[p.FillID] = p
	o.Filled += p.Quantity
	o.Terminal = o.Filled == o.Released.Quantity
	return o, false, nil
}

// open returns the released order a report names, refusing one never
// released or already terminal.
func (r *OrderReports) open(clientOrderID string) (*ReportedOrder, error) {
	o, ok := r.orders[clientOrderID]
	switch {
	case !ok:
		return nil, fmt.Errorf("names order %s, %w", clientOrderID, ErrNotReleased)
	case o.Terminal:
		return nil, fmt.Errorf("reports on order %s, which is already terminal", clientOrderID)
	}
	return o, nil
}
