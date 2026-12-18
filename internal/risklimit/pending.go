package risklimit

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// The pending rule (ADR 0019, amended 2026-10-15, "Sized from the broker, net
// of every working sell", cancel-pending included; ADR 0026, points 2.5 and
// 4) is one bound, worked out afresh from the facts recorded, in whatever
// order they were recorded. For an instrument and a view V, a snapshot that
// read the holding:
//
//	unshown(V) = max(held(V) - remains, 0)
//	remains    = max(0, the most over references P of held(P) - toGo(P))
//
// unshown(V) is the shares already being sold that V cannot show: those sold
// since V was taken, and those that may still sell. PendingSells is unshown
// at the latest account snapshot; the broker-holding check and the sale back
// to 98% net unshown at the latest broker snapshot. remains is the most the
// facts show is sure to be held once every sell still working has filled. A
// reference is a snapshot that read the holding: an account snapshot, or a
// broker snapshot that read both its positions and its open orders. toGo(P)
// is the most that can still sell after P was taken:
//
//   - each released sell's release, less what it is known to have filled by
//     P, or nothing once a canceled or invalid lifecycle report has ended it
//     in a second before P's, subject to the listing rule below;
//   - each unknown sell's remaining in the latest broker snapshot credited to
//     P that read the open orders, or nothing when that snapshot no longer
//     lists it. A reference that is credited with no listing of an unknown
//     sell that a later snapshot lists cannot bound what it sold, and is none;
//     so is one after whose credited listing the remaining ever rises from
//     one listing to the next (the owner raised its size, keeping its order
//     ID), as what it sold since is then unknown.
//
// A released sell's listing contradicts the earlier seconds' facts if it
// shows more than the release or an earlier listing allows after reported
// fills, or still lists shares after a recorded end. As for a raised hand
// sell, a snapshot without credit for the last contradiction is no reference
// for that instrument. From then on count the latest credited listing less
// only fills reported strictly between its second and P's, without a cap at
// release. An earlier end counts again once a later readable list omits the
// sell; so do fill reports covering the whole release, as a listing can lag
// them. An end in or after the listing's second can still follow the read.
//
// Otherwise the shares known filled by P are the most of the fills reported
// before P's second and, for each listing credited to P, the release less
// the remaining listed plus fills reported in the seconds between the
// listing's and P's. A snapshot is credited with its own listing and with
// the facts stamped before its second. With no reference at all, remains is
// nothing: a long holding is never sold below nothing. The view now, with no
// holding, is credited with every fact: unshown(now) is toGo(now), what may
// still sell.
//
// Its invariants:
//
//   - Never below the truth (fail closed): toGo(P) is never below what can
//     truly still sell after P, so remains is never above what will truly be
//     held, and a sell sized from V's holding net of unshown(V) never sells a
//     share that a working sell has sold since V or may still sell.
//   - Consistent facts never raise unshown at a view. A release, a new or
//     raised unknown sell, or a contradiction (including one revealed by
//     a late report) can show more being sold.
//   - Same-second snapshots share nothing: the order of reads and fills
//     within a second cannot be known, so each snapshot is credited with its
//     own listing and the facts of earlier seconds only, and its holding
//     bounds remains alone, never with another's.
//   - A broker snapshot that cannot read the open orders is neither a
//     reference nor a source of unknown sells: the latest that read them is.
//   - Unknown sells are counted once, by their remaining at each reference,
//     never by putting a fall in the holding down to anyone: every share sold
//     between two references is in their holdings' difference, whoever sold
//     it, so a hand sell's fill is never taken as ours, nor ours as theirs.
//   - An ended sell frees at most what it finally left unfilled: nothing at a
//     reference its end may follow, and at one after its end its fills are
//     all in that reference's holding, so it can never be counted as having
//     filled more of a fall than it did.
//   - Same-second fills post-date the snapshot: a fill stamped in a
//     snapshot's second is never credited as shown by it, nor added to a
//     listing of that second, which may already hold it.
//
// Absence alone never shows a sell of ours ended: it may not have reached
// IBKR yet, and ADR 0019 treats an unexplained cancellation as a
// discrepancy, never an inference. A cancel-pending sell may still fill,
// so it stays pending. Snapshot and fill times are whole seconds (event
// validation, ADR 0015); a lifecycle report is taken at its second.
//
// A reference older than one at which nothing released before it, and no
// unknown sell, can still sell is never the better bound: what was sold
// between them is in the newer holding. So remains stops at the latest such
// reference. Keep that cutoff even when a listing contradicts the release
// or end: counting more against a holding must never bring back a higher
// floor from an older one. This changes nothing for true, complete facts and
// only lowers remains, failing closed, for any that are not, such as a hand
// sell no snapshot has listed.

// endOfTime is later than any fact: what is known now.
var endOfTime = time.Unix(1<<62, 0)

// view is where facts are credited from: a snapshot, taken at at, with its
// identity by (its place among the snapshots recorded, from 1), or now.
type view struct {
	at time.Time
	by int
}

// now is the view of what is known now, later than any fact.
var now = view{at: endOfTime}

// credits reports whether a fact stamped at, shown by the snapshot by (0 for
// a report), is credited to v: one of an earlier second, or v's own.
func (v view) credits(at time.Time, by int) bool {
	return at.Before(v.at) || by != 0 && by == v.by
}

// stamped is a quantity a fact shows at a time: a fill report's execution, or
// a listing's remaining in the snapshot by.
type stamped struct {
	// client is the client order ID echoed on this listing, if any.
	client   string
	at       time.Time
	by       int
	quantity int64
}

// releasedOrder is a released order, the shares fill reports executed, and
// those reports, in the order applied, with the index in the gate's changes
// of each one's change (changeAt[i] is fills[i]'s).
type releasedOrder struct {
	// The sell ledger holds the corresponding identity for sells.
	buyVenueID string
	planned    event.OrderPlannedPayload
	reported   int64
	fills      []event.TargetWeightFillPayload
	changeAt   []int
}

// ledgerSell is a released sell and the facts recorded of it.
type ledgerSell struct {
	instrumentID string
	released     int64
	// since is the number of snapshots recorded before its release.
	since int
	// fills are its fill reports; listings its remaining in each broker
	// snapshot that read the open orders and listed it, in snapshot order.
	fills, listings []stamped
	// ended is set by a canceled or invalid lifecycle report, end the
	// earliest such report's second.
	ended bool
	end   time.Time
	// endStatus is that report's status, canceled or invalid.
	endStatus string
	// venueID is the sell's venue order ID, as a lifecycle report on it, a
	// listing echoing its client order ID, or a restored sell's decision,
	// recorded it: a listing under it with no client order ID is the sell's
	// own (learnVenue).
	venueID string
}

// reference is a snapshot that read the holding, and what it held.
type reference struct {
	view
	held map[string]int64
}

// sellLedger is every recorded fact the pending rule reads.
type sellLedger struct {
	// sells are the released sells by client order ID, and by instrument in
	// release order.
	sells        map[string]*ledgerSell
	byInstrument map[string][]*ledgerSell
	// snapshots counts the snapshots recorded; held is what each that read
	// the holding held, by identity.
	snapshots int
	held      map[int]map[string]int64
	// refs are the references, by time and then identity; openOrders the
	// broker snapshots that read the open orders, in time order.
	refs       []reference
	openOrders []view
	// unknown holds each unknown sell's listings, by instrument and broker
	// order ID, in time order.
	unknown map[string]map[string][]stamped
	// firstEcho keeps the first broker ID listed under each client ID
	// by instrument and side, in snapshot order (ADR 0026, point 5).
	firstEcho map[listingKey]listingEcho
	// Keep distinct client echoes by venue, including those that did not
	// establish an identity, and rejected owners without pending quantities (ADR 0026, point 5).
	echoes          map[string][]string
	recoveredEchoes map[string]bool
	rejected        map[string]string
}

type listingKey struct {
	client, instrument string
}

// A listing on either side names the client ID, but only the released
// side can supply its venue ID (ADR 0026, point 5).
type listingEcho struct {
	buy, sell string
}

func newSellLedger() sellLedger {
	return sellLedger{
		sells: map[string]*ledgerSell{}, byInstrument: map[string][]*ledgerSell{},
		held: map[int]map[string]int64{}, unknown: map[string]map[string][]stamped{},
		firstEcho: map[listingKey]listingEcho{}, echoes: map[string][]string{}, recoveredEchoes: map[string]bool{}, rejected: map[string]string{},
	}
}

// release records a released sell.
func (l *sellLedger) release(client, instrumentID string, quantity int64) {
	s := &ledgerSell{instrumentID: instrumentID, released: quantity, since: l.snapshots}
	l.sells[client] = s
	l.byInstrument[instrumentID] = append(l.byInstrument[instrumentID], s)
}

// restore puts an earlier run's sell first in release order, before
// every snapshot of this run (ADR 0026, point 5). Recovery must first
// check the recorded or first echoed venue ID for uniqueness. Matching
// and unechoed listings under that ID count once. Other listings stay
// unknown for sizing and incident sales until their identity is shown
// (learnVenue, ADR 0026, point 4).
func (l *sellLedger) restore(client, instrumentID string, quantity int64, venueID string) *ledgerSell {
	s := &ledgerSell{instrumentID: instrumentID, released: quantity, venueID: venueID}
	l.mergeUnknown(s, client)
	l.sells[client] = s
	l.byInstrument[instrumentID] = append([]*ledgerSell{s}, l.byInstrument[instrumentID]...)
	return s
}

// snapshot records a snapshot taken at asOf that read held (nil when it read
// no holding), a reference when it is one, and returns its view.
func (l *sellLedger) snapshot(asOf time.Time, held map[string]int64, isReference bool) view {
	l.snapshots++
	v := view{at: asOf, by: l.snapshots}
	if held != nil {
		l.held[v.by] = held
	}
	if isReference {
		at, _ := slices.BinarySearchFunc(l.refs, v, func(r reference, v view) int {
			if c := r.at.Compare(v.at); c != 0 {
				return c
			}
			return r.by - v.by
		})
		l.refs = slices.Insert(l.refs, at, reference{view: v, held: held})
	}
	return v
}

// acceptsVenue keeps a second venue order under the same client ID
// separate (ADR 0026, points 4 and 5). A missing ID can be learned.
// A synthetic cancellation names no venue and cannot contradict one.
func (s *ledgerSell) acceptsVenue(id string) bool {
	return s.venueID == "" || id == "" || s.venueID == id
}

// matchSell identifies a listing for both pending quantities and incident
// sales (ADR 0026, point 5, amended 2026-10-18). Only a released sell of
// this instrument can match. Only an absent client ID allows byVenue.
func (l *sellLedger) matchSell(o event.BrokerOrder) *ledgerSell {
	if o.Side != event.OrderSideSell {
		return nil
	}
	if s := l.sells[o.ClientOrderID]; s != nil && s.instrumentID == o.InstrumentID {
		if !s.acceptsVenue(o.BrokerOrderID) {
			return nil
		}
		return s
	}
	return l.byVenue(o)
}

func (l *sellLedger) rememberEcho(venue, id string) {
	if !slices.Contains(l.echoes[venue], id) {
		l.echoes[venue] = append(l.echoes[venue], id)
	}
}

// listOpenOrders records client echoes for recovery and matches each sell
// for sizing and incident sales (ADR 0026, points 4 and 5). The first
// matching echo wins in snapshot order. Validation requires ascending
// broker IDs within each snapshot.
func (l *sellLedger) listOpenOrders(v view, orders []event.BrokerOrder) {
	l.openOrders = append(l.openOrders, v)
	for _, o := range orders {
		if o.ClientOrderID != "" {
			key := listingKey{o.ClientOrderID, o.InstrumentID}
			l.rememberEcho(o.BrokerOrderID, o.ClientOrderID)
			echo := l.firstEcho[key]
			if o.Side == event.OrderSideSell && echo.sell == "" {
				echo.sell = o.BrokerOrderID
			}
			if o.Side == event.OrderSideBuy && echo.buy == "" {
				echo.buy = o.BrokerOrderID
			}
			l.firstEcho[key] = echo
		}
		listing := stamped{at: v.at, by: v.by, quantity: o.RemainingQuantity, client: o.ClientOrderID}
		if s := l.matchSell(o); s != nil {
			s.listings = append(s.listings, listing)
			l.learnVenue(s, o.BrokerOrderID)
			continue
		}
		if o.Side != event.OrderSideSell {
			continue
		}
		byID := l.unknown[o.InstrumentID]
		if byID == nil {
			byID = map[string][]stamped{}
			l.unknown[o.InstrumentID] = byID
		}
		byID[o.BrokerOrderID] = append(byID[o.BrokerOrderID], listing)
	}
}

// refuseSharedVenue checks each echoed release against all venue owners
// before recording any listing (ADR 0026, point 5). Snapshot validation
// already requires strictly ascending, non-empty broker IDs.
func (g *Gate) refuseSharedVenue(id string, orders []event.BrokerOrder) error {
	for _, o := range orders {
		if g.orders[o.ClientOrderID] != nil || g.ledger.rejected[o.ClientOrderID] != "" {
			if other := g.venueHolder(o.BrokerOrderID, o.ClientOrderID); other != "" {
				return fmt.Errorf("risklimit: broker snapshot %s lists order %s under venue order %s, which order %s already carries; a venue order ID names one order", id, o.ClientOrderID, o.BrokerOrderID, other)
			}
			if release := g.orders[o.ClientOrderID]; release != nil && g.venueID(o.ClientOrderID) == "" && release.planned.Side == o.Side && release.planned.InstrumentID == o.InstrumentID {
				if err := g.checkEchoes(o.BrokerOrderID, o.ClientOrderID, nil, nil); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// learnVenue records the first venue ID and takes in earlier unechoed
// listings under it (ADR 0026, point 5). Callers must check ownership
// and agreement before applying the listing or report.
func (l *sellLedger) learnVenue(s *ledgerSell, venueID string) {
	if venueID == "" || s.venueID != "" {
		return
	}
	s.venueID = venueID
	l.mergeUnknown(s, "")
}

// mergeUnknown moves unechoed listings and, on restore, those echoing
// client onto the sell in snapshot order (ADR 0026, point 5). A different
// nonempty client ID stays unknown even if a later listing omits it.
func (l *sellLedger) mergeUnknown(s *ledgerSell, client string) {
	byID := l.unknown[s.instrumentID]
	listings := byID[s.venueID]
	if len(listings) == 0 {
		return
	}
	keep := listings[:0]
	for _, x := range listings {
		if x.client != "" && x.client != client {
			keep = append(keep, x)
		} else {
			s.listings = append(s.listings, x)
		}
	}
	if len(keep) == 0 {
		delete(byID, s.venueID)
	} else {
		byID[s.venueID] = keep
	}
	slices.SortStableFunc(s.listings, func(a, b stamped) int { return a.by - b.by })
}

// byVenue returns the released sell whose venue order ID is o's, when IBKR
// lists o with no client order ID (learnVenue, restore), and none when two
// sells carry that venue order ID: the listing is then counted beside them,
// an over-count, which sells less (fail closed, AGENTS.md).
func (l *sellLedger) byVenue(o event.BrokerOrder) *ledgerSell {
	if o.ClientOrderID != "" || o.BrokerOrderID == "" {
		return nil
	}
	var match *ledgerSell
	for _, s := range l.byInstrument[o.InstrumentID] {
		if s.venueID != o.BrokerOrderID {
			continue
		}
		if match != nil {
			// Two sells under one venue order ID cannot say whose the
			// listing is: it is counted beside them, an over-count, which
			// sells less (fail closed, AGENTS.md).
			return nil
		}
		match = s
	}
	return match
}

// venueID returns the first venue identity established for a release
// by a listing, lifecycle report or recovery (ADR 0026, point 5).
func (g *Gate) venueID(client string) string {
	if s := g.ledger.sells[client]; s != nil {
		return s.venueID
	}
	return g.orders[client].buyVenueID
}

// venueHolder returns the client order ID of an order of ours other than
// except that carries venueID as its venue order ID, or none; a synthetic
// report names no venue order ID, and nothing carries none. With more than
// one holder it names the least client order ID, so the answer does not
// depend on map order.
func (g *Gate) venueHolder(venueID, except string) string {
	if venueID == "" {
		return ""
	}
	var holder string
	for client, id := range g.ledger.rejected {
		if id == venueID && client != except {
			holder = client
		}
	}
	for client := range g.orders {
		if g.venueID(client) == venueID && client != except && (holder == "" || client < holder) {
			holder = client
		}
	}
	return holder
}

// unshown is the pending rule: the shares of instrumentID already being sold
// that the view v, now or a snapshot that read the holding, cannot show. A
// view of no snapshot is now.
func (l *sellLedger) unshown(instrumentID string, v view) int64 {
	if v.by == 0 {
		toGo, _, _ := l.toGo(instrumentID, now)
		return toGo
	}
	return max(subtractPending(l.held[v.by][instrumentID], l.remains(instrumentID)), 0)
}

// remains is the most of instrumentID the facts show is sure to be held once
// every sell still working has filled, never below nothing.
func (l *sellLedger) remains(instrumentID string) int64 {
	var best int64
	var stop time.Time
	for _, p := range slices.Backward(l.refs) {
		if p.at.Before(stop) {
			break
		}
		toGo, quiet, ok := l.toGo(instrumentID, p.view)
		if !ok {
			continue
		}
		best = max(best, subtractPending(p.held[instrumentID], toGo))
		if quiet && stop.IsZero() {
			stop = p.at
		}
	}
	return best
}

// toGo returns the most of instrumentID that can still sell after v was
// taken, and ok false when v cannot bound a sell. quiet is the cutoff for
// older references, before allowing for contradictions (remains).
func (l *sellLedger) toGo(instrumentID string, v view) (toGo int64, quiet, ok bool) {
	var latest view
	for _, b := range slices.Backward(l.openOrders) {
		if v.credits(b.at, b.by) {
			latest = b
			break
		}
	}
	quiet = true
	for _, s := range l.byInstrument[instrumentID] {
		listing, bounded := s.afterContradiction(v)
		if !bounded {
			return 0, false, false
		}
		var n int64
		if s.endedBefore(v) {
			// Only a sell still listed after its end can override it.
			if listing.by == 0 || listing.by != latest.by || !listing.at.After(s.end) {
				continue
			}
		} else {
			n = s.released - s.filledBy(v)
		}
		// Keep the cutoff on the original facts before replacing n.
		quiet = quiet && (n == 0 || s.since >= v.by)
		if listing.by != 0 {
			n = max(0, subtractPending(listing.quantity, s.reported(listing.at, v.at)))
			// The listing only lagged if reports cover the whole release and
			// a later readable list omits the sell.
			if listing.by != latest.by && s.reported(time.Time{}, v.at) >= s.released {
				n = 0
			}
		}
		toGo = addPending(toGo, n)
	}
	for _, listings := range l.unknown[instrumentID] {
		// Broker snapshots follow one another, so the listings credited to v
		// come first.
		credited := len(listings)
		if i := slices.IndexFunc(listings, func(x stamped) bool { return !v.credits(x.at, x.by) }); i >= 0 {
			credited = i
		}
		switch {
		case credited > 0 && listings[credited-1].by == latest.by:
			if raised(listings[credited-1:]) {
				return 0, false, false
			}
			toGo = addPending(toGo, listings[credited-1].quantity)
			quiet = false
		case credited < len(listings):
			// Listed after v but not in the latest listing credited to v.
			return 0, false, false
		}
	}
	return toGo, quiet, true
}

// addPending adds nonnegative outstanding quantities, saturating the bound
// when it cannot be represented (ADR 0026 D7-F). Over-counting sells fails
// closed; a wrapped negative count could release shares already committed.
func addPending(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// subtractPending subtracts a nonnegative commitment from a signed holding,
// saturating below the integer range (ADR 0026 D7-F). A short holding can
// never wrap into a positive holding that permits another sell.
func subtractPending(held, pending int64) int64 {
	if held < math.MinInt64+pending {
		return math.MinInt64
	}
	return held - pending
}

// raised reports whether an unknown sell's remaining rises from one of its
// listings to the next: its size was raised, keeping its order ID.
func raised(listings []stamped) bool {
	for i := 1; i < len(listings); i++ {
		if listings[i].quantity > listings[i-1].quantity {
			return true
		}
	}
	return false
}

// endedBefore reports whether a lifecycle report has ended the sell in a
// second before v's. A fill report stamped after the end's second shows the
// end no earlier than that fill's.
func (s *ledgerSell) endedBefore(v view) bool {
	if !s.ended {
		return false
	}
	for _, f := range s.fills {
		if !f.at.Before(v.at) {
			return false
		}
	}
	return s.end.Before(v.at)
}

// afterContradiction returns the latest credited listing if any listing
// contradicts earlier facts, and false if v misses any such contradiction.
// Recompute on each read: a late fill or end can expose a raise.
func (s *ledgerSell) afterContradiction(v view) (stamped, bool) {
	var latest stamped
	// A listing of q permits at most q minus fills strictly between it
	// and the next read. Equivalently, q plus fills through its second
	// bounds the next remaining plus fills before that read's second.
	limit := s.released
	for _, x := range s.listings {
		before := s.reported(time.Time{}, x.at)
		contradicts := x.quantity > limit-before || s.ended && s.end.Before(x.at)
		credited := v.credits(x.at, x.by)
		if contradicts && !credited {
			return stamped{}, false
		}
		if credited && (contradicts || latest.by != 0) {
			latest = x
		}
		through := s.reported(time.Time{}, x.at.Add(time.Second))
		limit = min(limit, addPending(x.quantity, through))
	}
	return latest, true
}

// reported counts fills strictly between two seconds (ADR 0015).
func (s *ledgerSell) reported(after, before time.Time) int64 {
	var n int64
	for _, f := range s.fills {
		if f.at.After(after) && f.at.Before(before) {
			n = addPending(n, f.quantity)
		}
	}
	return n
}

// filledBy is the most the sell's facts credited to v show it filled, never
// past its release: its fills reported before v's second, or a listing
// credited to v with the fills reported in the seconds after it.
func (s *ledgerSell) filledBy(v view) int64 {
	best := s.reported(time.Time{}, v.at)
	for _, x := range s.listings {
		if v.credits(x.at, x.by) {
			best = max(best, addPending(s.released-min(x.quantity, s.released), s.reported(x.at, v.at)))
		}
	}
	return min(best, s.released)
}

// PendingSells returns the shares of instrumentID already being sold that
// the latest account snapshot cannot show, for a planner sizing a new sell
// from that snapshot (unshown): its released sells' and the unknown sells'
// shares sold since it was taken or still to sell.
func (g *Gate) PendingSells(instrumentID string) int64 {
	return g.ledger.unshown(instrumentID, g.account)
}

// brokerHolding returns the latest broker snapshot's holding of instrumentID
// and the shares already being sold that it cannot show, by the same rule as
// PendingSells, when the snapshot read both positions and open orders. It is
// what the broker-holding check and the sale back to 98% net.
func (g *Gate) brokerHolding(instrumentID string) (holding, working int64, ok bool) {
	s := g.broker
	if s == nil || !s.Readable(event.BrokerComponentPositions) || !s.Readable(event.BrokerComponentOpenOrders) {
		return 0, 0, false
	}
	position, _ := s.Position(instrumentID)
	return position.Quantity, g.ledger.unshown(instrumentID, g.brokerView), true
}

// ObserveAccount records account snapshot p, the one PendingSells nets for,
// and a reference. Its quantity units must match the account (ADR 0026 D7-F).
func (g *Gate) ObserveAccount(p event.AccountPositionsSnapshotPayload) error {
	if err := g.checkQuantityScale(p.QuantityScale); err != nil {
		return err
	}
	held := map[string]int64{}
	for _, position := range p.Positions {
		held[position.InstrumentID] = position.Quantity
	}
	g.account = g.ledger.snapshot(p.AsOf, held, true)
	return nil
}

// recordBroker records broker snapshot next, recorded after the latest one: its
// holding when it read the positions, its listings when it read the open
// orders, and a reference when it read both.
func (g *Gate) recordBroker(next event.BrokerSnapshotPayload) {
	var held map[string]int64
	if next.Readable(event.BrokerComponentPositions) {
		held = map[string]int64{}
		for _, p := range next.Positions {
			held[p.InstrumentID] = p.Quantity
		}
	}
	orders := next.Readable(event.BrokerComponentOpenOrders)
	g.brokerView = g.ledger.snapshot(next.AsOf, held, held != nil && orders)
	if orders {
		g.ledger.listOpenOrders(g.brokerView, next.OpenOrders)
		for _, l := range next.OpenOrders {
			if o := g.orders[l.ClientOrderID]; o != nil && o.planned.Side == event.OrderSideBuy && l.Side == o.planned.Side && l.InstrumentID == o.planned.InstrumentID && o.buyVenueID == "" {
				o.buyVenueID = l.BrokerOrderID
			}
		}
	}
}

// reportedOrder returns the released order a venue report names, checking
// that the report describes it (checkReport).
func (g *Gate) reportedOrder(account, client, instrument, side string) (*releasedOrder, error) {
	o := g.orders[client]
	if err := checkReport(account, client, instrument, side, g.accountID, o.fillOrder()); err != nil {
		return nil, err
	}
	return o, nil
}

// checkReport checks that a venue report for account names a released order
// of the gate's account, order (nil when none was released), and describes
// its instrument and side.
func checkReport(account, client, instrument, side, gateAccount string, order *FillOrder) error {
	switch {
	case account != gateAccount:
		return fmt.Errorf("risklimit: report for account %q; this gate is %q", account, gateAccount)
	case order == nil:
		return fmt.Errorf("risklimit: report names order %s, which the gate never released", client)
	case order.InstrumentID != instrument || order.Side != side:
		return fmt.Errorf("risklimit: report describes %s %s, but order %s is %s %s", side, instrument, client, order.Side, order.InstrumentID)
	}
	return nil
}

// FillOrder is a released order as the fill rule reads it: its account,
// client order ID, instrument and side, the shares released, and the shares
// the fills applied to it so far executed.
type FillOrder struct {
	AccountID, ClientOrderID, InstrumentID, Side string
	Quantity, Reported                           int64
	QuantityScale                                int64
}

// fillOrder is the order as the fill rule reads it; nil for none.
func (o *releasedOrder) fillOrder() *FillOrder {
	if o == nil {
		return nil
	}
	return &FillOrder{AccountID: o.planned.AccountID, ClientOrderID: o.planned.ClientOrderID, InstrumentID: o.planned.InstrumentID,
		Side: o.planned.Side, Quantity: o.planned.Quantity, Reported: o.reported, QuantityScale: o.planned.QuantityScale}
}

// CheckFill is the rule a recorded execution of a released order is applied
// by: the one ObserveFill applies, and the one the reporter reads a Boost
// run's fills by, so the two cannot disagree about which fill counts. It
// needs no limits: a fill is checked against the order it names, nothing
// else. p must validate; a fill whose ID was already applied (applied, by
// fill ID) is a redelivery, which changes nothing, when it is the same
// execution, and refused when it is another (ADR 0019, "Explained means": a
// fill already applied can never be added again to erase a difference);
// otherwise it must be for the gate's account (account), name a released
// order (order, nil when none was), describe its instrument and side, and
// not take it past the shares released. A whole or part fill counts
// whatever the lifecycle reports before it said, a late fill after a
// cancellation included (ADR 0022).
func CheckFill(p event.TargetWeightFillPayload, account string, order *FillOrder, applied map[string]event.TargetWeightFillPayload) (redelivery bool, err error) {
	if err := p.Validate(); err != nil {
		return false, fmt.Errorf("risklimit: %w", err)
	}
	if seen, ok := applied[p.FillID]; ok {
		if seen.SameExecution(p) {
			return true, nil
		}
		return false, fmt.Errorf("risklimit: fill id %s is reused for a different execution", p.FillID)
	}
	if err := checkReport(p.AccountID, p.ClientOrderID, p.InstrumentID, p.Side, account, order); err != nil {
		return false, err
	}
	if p.QuantityScale != order.QuantityScale {
		return false, fmt.Errorf("risklimit: fill quantity scale %d differs from order scale %d", p.QuantityScale, order.QuantityScale)
	}
	if p.Quantity > order.Quantity-order.Reported {
		return false, fmt.Errorf("risklimit: fill %s takes order %s past its %s shares", p.FillID, p.ClientOrderID, event.FormatQuantity(order.Quantity, order.QuantityScale))
	}
	return false, nil
}

// ObserveFill applies a recorded execution of a released order, which is
// also a change a reconciliation's book is bridged by, when the fill rule
// (CheckFill) accepts it. A redelivery of an execution already applied
// changes nothing: a fill already applied can never be added again to erase
// a difference (ADR 0019, "Explained means").
func (g *Gate) ObserveFill(p event.TargetWeightFillPayload) error {
	if err := g.checkQuantityScale(p.QuantityScale); err != nil {
		return err
	}
	o := g.orders[p.ClientOrderID]
	switch redelivery, err := CheckFill(p, g.accountID, o.fillOrder(), g.fills); {
	case err != nil:
		return err
	case redelivery:
		return nil
	}
	o.reported += p.Quantity
	// The order's commission is booked rounded once over its fills, in the
	// order they were made, so the order's fills are booked again with this
	// one among them: a fill made before one already applied moves that
	// one's cents, and each change keeps its place in the journal's order
	// (ADR 0019, amended 2026-12-02; reconcile.OrderFillChanges).
	o.fills = append(o.fills, p)
	o.changeAt = append(o.changeAt, len(g.changes))
	g.changes = append(g.changes, reconcile.Change{})
	for i, c := range reconcile.OrderFillChanges(o.fills) {
		g.changes[o.changeAt[i]] = c
	}
	g.fills[p.FillID] = p
	// A reconciliation classified before this fill did not see it, so its
	// verdict no longer stands for the next snapshot (ADR 0019, amended
	// 2026-10-21, point 6; CheckBook).
	g.classified = nil
	if s := g.ledger.sells[p.ClientOrderID]; s != nil {
		s.fills = append(s.fills, stamped{at: p.FilledAt, quantity: p.Quantity})
	}
	return nil
}

// Filled returns the shares the venue's fill reports executed of the
// released order clientOrderID, each execution counted once, and 0 for an
// order the gate never released.
func (g *Gate) Filled(clientOrderID string) int64 {
	if o, ok := g.orders[clientOrderID]; ok {
		return o.reported
	}
	return 0
}

// Fills returns the fill reports applied to the released order
// clientOrderID, each execution once, in the order applied, and none for an
// order the gate never released.
func (g *Gate) Fills(clientOrderID string) []event.TargetWeightFillPayload {
	if o, ok := g.orders[clientOrderID]; ok {
		return slices.Clone(o.fills)
	}
	return nil
}

// RestoreReleased restores an order an earlier run released and a run
// restarted from its recorded decision still watches (ADR 0026, point 5),
// with the executions its fill reports stated before the restart, when the
// venue had ended it the time of that end, and its venue order ID when the
// decision recorded one (empty otherwise), by which IBKR's listing of a
// restored sell with no client order ID echoed is matched (restore). The venue's later reports on
// it are read against it: an execution restored, sent again, is a
// redelivery that changes nothing (ObserveFill; ADR 0019, "Explained
// means"). A restored sell is still being sold, so it is netted as any
// released sell (ADR 0019, amended 2026-10-15, "net of every working
// sell"): released before every snapshot of this run, filled by its
// executions as stamped, and subject to the same listing rule after an end.
// The order must belong to this gate's account and be unknown to the gate.
// Its executions must be its own, with
// distinct fill ids and fewer shares than released; on a refusal nothing is
// restored.
func (g *Gate) RestoreReleased(o event.OrderReleasedPayload, fills []event.TargetWeightFillPayload, ended time.Time, venueOrderID string) error {
	return g.RestoreRecovery(Recovery{Released: []RestoredOrder{{Order: o, Fills: fills, Ended: ended, VenueOrderID: venueOrderID}}})
}

// ObserveLifecycle applies a recorded lifecycle report on a released order:
// canceled or invalid records an end at the earliest such report's second,
// subject to later listings (toGo). Submitted and cancel-pending leave it
// pending. A conflicting venue ID is refused before applying even a
// terminal report (ADR 0026, points 4 and 5). The first venue ID identifies
// later listings that omit the client order ID (learnVenue). The
// report's limit is the order's when within event.LimitPriceTolerance of it
// (event.SameLimitPrice), the rule the engine and the reporter read a report
// by.
func (g *Gate) ObserveLifecycle(p event.LimitOrderLifecyclePayload) error {
	if err := g.checkQuantityScale(p.QuantityScale); err != nil {
		return err
	}
	if err := p.Validate(); err != nil {
		return fmt.Errorf("risklimit: %w", err)
	}
	o, err := g.reportedOrder(p.AccountID, p.ClientOrderID, p.InstrumentID, p.Side)
	if err != nil {
		return err
	}
	if p.Quantity != o.planned.Quantity || !event.SameLimitPrice(p.LimitPrice, o.planned.LimitPrice) {
		return fmt.Errorf("risklimit: a lifecycle report on order %s reports %d at %v; the order is %d at %v", p.ClientOrderID, p.Quantity, p.LimitPrice, o.planned.Quantity, o.planned.LimitPrice)
	}
	s := g.ledger.sells[p.ClientOrderID]
	if other := g.venueHolder(p.OrderID, p.ClientOrderID); other != "" {
		return fmt.Errorf("risklimit: lifecycle report on order %s names venue order %s, which order %s already carries; a venue order ID names one order", p.ClientOrderID, p.OrderID, other)
	}
	if known := g.venueID(p.ClientOrderID); !p.AgreesWithVenue(known) {
		return fmt.Errorf("risklimit: lifecycle report on order %s names venue order %s, but the %s carries %s", p.ClientOrderID, p.OrderID, p.Side, known)
	}
	if err := g.checkEchoes(p.OrderID, p.ClientOrderID, nil, nil); err != nil {
		return err
	}
	if s != nil {
		g.ledger.learnVenue(s, p.OrderID)
	} else if p.OrderID != "" {
		o.buyVenueID = p.OrderID
	}
	if s != nil && p.Terminal() {
		if end := p.OccurredAt.Truncate(time.Second); !s.ended || end.Before(s.end) {
			s.ended, s.end, s.endStatus = true, end, p.Status
		}
	}
	return nil
}
