package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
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
type OrderReports struct {
	orders map[string]*ReportedOrder
	fills  map[string]TargetWeightFillPayload
}

// ReportedOrder is one released order and what the venue has reported of it.
type ReportedOrder struct {
	Released OrderReleasedPayload
	Filled   int64
	Terminal bool
	Retired  bool                               // ended as never sent, so a subsequent listing contradicts it (ADR 0026, point 5)
	Fills    map[string]TargetWeightFillPayload // its fills read, by fill id
	// Venue is set once a lifecycle report or a fill on it is read, or one
	// the run refused names it (Refused): the venue received it, or may
	// have, so it can no longer be retired as never sent.
	Venue bool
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
// amended 2026-10-22). It must name a released order that is not terminal,
// describe it as released (OrderRetiredPayload's Describes), and name one no
// venue has reported on: a lifecycle report or a fill shows the venue
// received it, so it was sent, and one the run refused that it may have been
// (Refused). Once read the order is terminal with nothing
// filled, so a later venue report on it is refused as on any terminal order.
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

// Listed records accepted broker evidence against retirement. Even a
// wrong-side listing may mean the venue received the order (ADR 0026, point 5).
func (r *OrderReports) Listed(p BrokerSnapshotPayload) {
	for _, l := range p.OpenOrders {
		if o := r.orders[l.ClientOrderID]; o != nil && o.Released.AccountID == p.AccountID && o.Released.InstrumentID == l.InstrumentID {
			o.Venue = true
		}
	}
}

// ListingHistory replays the gate's snapshot checks for readers of a log
// without snapshot refusal marks (ADR 0026, points 2 and 5). A later
// observation cannot erase an earlier claim on a venue order ID.
type ListingHistory struct {
	// scale is the account's quantity scale from the log's configuration
	// input; nil until one is read, when every snapshot is judged as before.
	scale  *int64
	last   time.Time
	owners map[string]string
	venues map[string]string
	echoes map[string][]string
}

// Remember keeps a released order's first venue ID after a lifecycle
// report, a listing or a decision established it (ADR 0026, point 5).
func (h *ListingHistory) Remember(client, venue string) {
	if venue == "" || h.venues[client] != "" {
		return
	}
	if h.owners == nil {
		h.owners = map[string]string{}
		h.venues = map[string]string{}
	}
	h.owners[venue], h.venues[client] = client, venue
}

// Accept checks a validated snapshot as a whole before learning any
// identities. lookup returns the release and whether it was never sent
// (ADR 0026, point 5).
func (h *ListingHistory) Accept(p BrokerSnapshotPayload, lookup func(string) (OrderReleasedPayload, bool)) bool {
	if !p.AsOf.After(h.last) {
		return false
	}
	for _, l := range p.OpenOrders {
		id, v := l.ClientOrderID, l.BrokerOrderID
		o, never := lookup(id)
		if never {
			return false
		}
		if o.ClientOrderID == "" && h.venues[id] == "" {
			continue
		}
		if other := h.owners[v]; other != "" && other != id {
			return false
		}
		if h.venues[id] == "" && o.Side == l.Side && o.InstrumentID == l.InstrumentID {
			for _, other := range h.echoes[v] {
				if other != id {
					return false
				}
			}
		}
	}
	h.last = p.AsOf
	for _, l := range p.OpenOrders {
		id, v := l.ClientOrderID, l.BrokerOrderID
		o, _ := lookup(id)
		if o.ClientOrderID == "" && h.venues[id] == "" {
			continue
		}
		h.rememberEcho(id, v)
		if o.Side == l.Side && o.InstrumentID == l.InstrumentID {
			h.Remember(id, v)
		}
	}
	return true
}

// ReadListings restores Momentum's retirement veto in all books of a
// single account, even when sells and buys are read apart (ADR 0026, point 5).
//
// A configuration input sets the account's quantity policy: a snapshot the
// engine refuses under it is journalled unmarked, so it is skipped here as
// the engine skipped it (ADR 0026, D7-F).
func (h *ListingHistory) ReadListings(e Envelope, account string, books ...*OrderReports) {
	if e.Type == TargetWeightConfigurationEventType {
		var c TargetWeightConfigurationPayload
		if json.Unmarshal(e.Payload, &c) == nil {
			scale := c.Execution.QuantityScale()
			h.scale = &scale
		}
		return
	}
	var p BrokerSnapshotPayload
	if e.ID == "" || json.Unmarshal(e.Payload, &p) != nil || p.ValidateSchema(e.SchemaVersion) != nil || account != "" && p.AccountID != account {
		return
	}
	if h.scale != nil && !p.ConvertsTo(*h.scale) {
		return
	}
	lookup := func(id string) (OrderReleasedPayload, bool) {
		for _, book := range books {
			if o := book.orders[id]; o != nil && o.Released.AccountID == p.AccountID {
				return o.Released, o.Retired
			}
		}
		return OrderReleasedPayload{}, false
	}
	if h.Accept(p, lookup) {
		for _, book := range books {
			book.Listed(p)
		}
	}
}

// AcceptsVenue checks a lifecycle report against established IDs and
// additional broker claims (ADR 0026, point 5).
func (h *ListingHistory) AcceptsVenue(client, venue string) bool {
	if id := h.venues[client]; id != "" && venue != id {
		return false
	}
	if owner := h.owners[venue]; owner != "" && owner != client {
		return false
	}
	return !slices.ContainsFunc(h.echoes[venue], func(other string) bool { return other != client })
}

func (h *ListingHistory) rememberEcho(client, venue string) {
	if h.echoes == nil {
		h.echoes = map[string][]string{}
	}
	if !slices.Contains(h.echoes[venue], client) {
		h.echoes[venue] = append(h.echoes[venue], client)
	}
}

// RestoreBoost stages the decision's owners before applying earlier accepted
// listings in snapshot order. Journal identities take precedence (ADR 0026, point 5).
func (h *ListingHistory) RestoreBoost(b BoostFigures, orders []BoostWatchedOrder, early []BrokerOrder) bool {
	staged := ListingHistory{}
	known := map[string]BoostWatchedOrder{}
	for _, o := range orders {
		if o.ClientOrderID != "" {
			known[o.ClientOrderID] = o
			staged.Remember(o.ClientOrderID, o.VenueOrderID)
		}
	}
	for _, o := range b.RejectedInARow {
		staged.Remember(o.ClientOrderID, o.VenueOrderID)
	}
	claims := slices.Clone(b.VenueEchoes)
	for _, l := range early {
		id := l.ClientOrderID
		if id == "" {
			continue
		}
		if slices.ContainsFunc(b.RetiredOrders, func(o BoostRetiredOrder) bool { return o.ClientOrderID == id }) ||
			slices.ContainsFunc(b.ClearedOrders, func(o BoostUndecidedOrder) bool { return o.ClientOrderID == id }) {
			return false
		}
		o, ok := known[id]
		if !ok && staged.venues[id] == "" {
			continue
		}
		if l.InstrumentID == b.InstrumentID && l.Side == o.Side {
			if owner := staged.owners[l.BrokerOrderID]; owner != "" && owner != id {
				return false
			}
			staged.Remember(id, l.BrokerOrderID)
		}
		claims = append(claims, BoostVenueEcho{ClientOrderID: id, VenueOrderID: l.BrokerOrderID})
	}
	for _, e := range claims {
		if owner := staged.owners[e.VenueOrderID]; owner != "" && owner != e.ClientOrderID {
			return false
		}
		if owner := h.owners[e.VenueOrderID]; owner != "" && owner != e.ClientOrderID {
			return false
		}
	}
	for id, venue := range staged.venues {
		if !h.AcceptsVenue(id, venue) {
			return false
		}
	}
	for id, venue := range staged.venues {
		h.Remember(id, venue)
	}
	for _, e := range claims {
		h.rememberEcho(e.ClientOrderID, e.VenueOrderID)
	}
	return true
}
