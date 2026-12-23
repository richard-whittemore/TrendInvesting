package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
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
	Fills    map[string]TargetWeightFillPayload // its fills read, by fill id
	// Venue is set once a lifecycle report or a fill on it is read, one
	// the run refused names it (Refused), or IBKR lists it among open orders
	// (ADR 0026, point 2, note of 2026-12-18). It can no longer be retired
	// as never sent.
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

// LearnListings marks IRA releases named in a broker snapshot by account,
// client order ID and instrument (ADR 0026, point 2, note of 2026-12-18).
// Even a refused snapshot can identify an order. A later omission cannot
// undo the evidence, and a listing alone neither fills nor ends an order.
// Each row is read on its own. A row that cannot be read, or whose client
// order ID or instrument is missing, blank, padded or repeated, may list any
// order of the account, so it marks them all; a snapshot whose listing is
// not whole (listingRows) may list any order at all, so it marks every
// order (fail closed, AGENTS.md). It returns the orders a readable row
// lists: only those are shown sent.
func (r *OrderReports) LearnListings(in Envelope) (listed []*ReportedOrder) {
	accounts, rows, whole := listingRows(in)
	if !whole {
		for _, o := range r.orders {
			o.Venue = true
		}
	}
	for _, l := range rows {
		for _, o := range r.orders {
			if !slices.Contains(accounts, o.Released.AccountID) {
				continue
			}
			named := l.readable && o.Released.ClientOrderID == l.ClientOrderID && o.Released.InstrumentID == l.InstrumentID
			if !l.readable || named {
				o.Venue = true
			}
			if named {
				listed = append(listed, o)
			}
		}
	}
	return listed
}

// CheckListings says why a broker snapshot is refused when a readable row
// lists an order retired as never sent: the listing shows it reached IBKR,
// so the retirement was wrong and the run stops for a person to reconcile
// (ADR 0026, point 2, note of 2026-12-18; fail closed, AGENTS.md). Every
// readable row counts, in a listing that is not whole too. A row that cannot
// be read, a repeated field of any kind included, may be any order of its
// account (LearnListings), so it is refused when that account holds an order
// retired as never sent, not skipped. It changes nothing.
func (r *OrderReports) CheckListings(in Envelope) error {
	accounts, rows, _ := listingRows(in)
	for _, l := range rows {
		if o, ok := r.orders[l.ClientOrderID]; ok && l.readable && o.Retired &&
			slices.Contains(accounts, o.Released.AccountID) && o.Released.InstrumentID == l.InstrumentID {
			return fmt.Errorf("lists order %s, which was retired as never sent; the listing shows it reached IBKR, so the retirement was wrong: reconcile the account with IBKR and start a fresh run", l.ClientOrderID)
		}
		if l.readable {
			continue
		}
		for id, o := range r.orders {
			if o.Retired && slices.Contains(accounts, o.Released.AccountID) {
				return fmt.Errorf("has an open-order row that cannot be read and may list order %s, which was retired as never sent; if it does, the retirement was wrong: reconcile the account with IBKR and start a fresh run", id)
			}
		}
	}
	return nil
}

// listedRow is one open-order row of a broker snapshot; readable is false
// when the row cannot be read, repeats a key, or names no exact client
// order ID or instrument (exactID; ADR 0026, point 2, note of 2026-12-18).
type listedRow struct {
	ClientOrderID, InstrumentID string
	readable                    bool
}

// listingRows reads a broker snapshot's account IDs and open-order rows,
// each row on its own, from every copy of a key the snapshot repeats, with
// keys matched as encoding/json matches them (refuseDuplicateKeys). whole is
// false when the payload is no object, repeats a key, states no single exact
// account (exactID), has no single list or a null one, or has a marker of
// unreadable parts that is repeated, malformed, names the open orders or
// holds any entry that is not exactly a known component in order: such
// a listing may hide any order and blocks retirement across every account,
// while its readable rows still count as evidence (ADR 0026, point 2, note of
// 2026-12-18; fail closed, AGENTS.md).
func listingRows(in Envelope) (accounts []string, rows []listedRow, whole bool) {
	fields, err := objectFields(in.Payload)
	if err != nil {
		return nil, nil, false
	}
	whole = true
	var lists, markers int
	for i, f := range fields {
		if slices.ContainsFunc(fields[:i], func(earlier objectField) bool { return strings.EqualFold(earlier.key, f.key) }) {
			whole = false
		}
		switch {
		case strings.EqualFold(f.key, "account_id"):
			var account string
			if json.Unmarshal(f.value, &account) == nil && exactID(account) {
				accounts = append(accounts, account)
			} else {
				whole = false
			}
		case strings.EqualFold(f.key, "open_orders"):
			lists++
			var list []json.RawMessage
			if json.Unmarshal(f.value, &list) != nil || list == nil {
				whole = false
				continue
			}
			for _, raw := range list {
				var l struct {
					ClientOrderID string `json:"client_order_id"`
					InstrumentID  string `json:"instrument_id"`
				}
				err := json.Unmarshal(raw, &l)
				readable := err == nil && refuseDuplicateKeys(raw, "open order") == nil && exactID(l.ClientOrderID) && exactID(l.InstrumentID)
				rows = append(rows, listedRow{l.ClientOrderID, l.InstrumentID, readable})
			}
		case strings.EqualFold(f.key, "unreadable"):
			markers++
			var unreadable []string
			if json.Unmarshal(f.value, &unreadable) != nil || slices.Contains(unreadable, BrokerComponentOpenOrders) {
				whole = false
			}
			for i, c := range unreadable {
				// An entry that is not exactly a known component in strictly
				// ascending order, as BrokerSnapshotPayload's Validate
				// requires, says nothing sure of the open orders.
				known := c == BrokerComponentExcessLiquidity || c == BrokerComponentNetLiquidation || c == BrokerComponentPositions
				if !known || (i > 0 && c <= unreadable[i-1]) {
					whole = false
				}
			}
		}
	}
	if len(accounts) != 1 || lists != 1 || markers > 1 {
		whole = false
	}
	return accounts, rows, whole
}

// objectField is one key of a JSON object and its value, as stated.
type objectField struct {
	key   string
	value json.RawMessage
}

// objectFields returns every key of a JSON object in order, repeats
// included, so a repeated key's earlier copy is not lost to encoding/json's
// last-wins rule: evidence of a listing in either copy is kept (ADR 0015;
// ADR 0026, point 2, note of 2026-12-18; fail closed, AGENTS.md).
func objectFields(raw []byte) ([]objectField, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	open, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if open != json.Delim('{') {
		return nil, fmt.Errorf("not an object")
	}
	var fields []objectField
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		fields = append(fields, objectField{key, value})
	}
	return fields, nil
}

// exactID says whether an identifier in a listing row can be matched
// exactly: present, not blank and with no surrounding space. A padded one
// would match no order, so it is no evidence that a particular order was
// sent (ADR 0026, point 2, note of 2026-12-18; fail closed, AGENTS.md).
func exactID(id string) bool {
	return id != "" && strings.TrimSpace(id) == id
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
// venue has named (Venue). A listing, lifecycle report or fill shows the
// venue received it, and a refused report means it may have (Refused).
// Once read the order is terminal with nothing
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
