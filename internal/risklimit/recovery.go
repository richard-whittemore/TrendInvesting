package risklimit

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// RestoredOrder is an order an earlier run released that a recovered
// decision restores as released (RestoreReleased): the order, the
// executions its fill reports stated before the restart, when the venue
// had ended it the time of that end (zero otherwise), and its venue order
// ID when the decision recorded one (empty otherwise).
type RestoredOrder struct {
	Order        event.OrderReleasedPayload
	Fills        []event.TargetWeightFillPayload
	Ended        time.Time
	VenueOrderID string
}

// RestoredSaleAttempt is an incident's sale attempt as RestoreSaleAttempt
// restores it: whether an earlier run attempted it, and how many of its
// attempts earlier runs retired as never sent.
type RestoredSaleAttempt struct {
	IncidentID string
	Attempted  bool
	Retired    int
}

// RetiredSaleAttempt is an attempt of a sale back to 98% retired as never
// sent, as RestoreRetiredSale restores it: the attempt numbered Attempt (the
// first is 1) of the sale for Tag and InstrumentID.
type RetiredSaleAttempt struct {
	Tag          string
	InstrumentID string
	Attempt      int
}

// RestoredOwnSale is the run's own sale back to 98% as RestoreRecovery
// restores it (OwnReleasedSale): the order released, with its executions
// and venue order ID, what fired it, the attempt it is, the first being 1
// (0 for a decision recorded at version 7, which states none), and, once a
// venue ended it, the second of that end (the embedded Ended) and how it
// ended, canceled or invalid (EndStatus): both or neither. Its executions
// may come to its released shares, a sale filled in full.
type RestoredOwnSale struct {
	RestoredOrder
	Trigger   string
	Attempt   int
	EndStatus string
}

// Recovery is everything a recovered decision restores into the gate, in
// the order restored: the orders released before the sale (Released), the
// incident's sale attempt, the sale attempts retired as never sent, the
// run's own sale, live or ended, and then the working orders (Working). Release order
// is the order of restoration, so a list restored latest first is given
// latest first.
type Recovery struct {
	// VenueEchoes reserves conflicting claims without establishing ownership (ADR 0026, point 5).
	VenueEchoes []event.BoostVenueEcho
	// NeverSent includes cleared and retired IDs even when also watched
	// (ADR 0026, points 2 and 5).
	NeverSent    map[string]bool
	Rejected     []event.BoostRejectedOrder
	Released     []RestoredOrder
	SaleAttempt  *RestoredSaleAttempt
	RetiredSales []RetiredSaleAttempt
	OwnSale      *RestoredOwnSale
	Working      []RestoredOrder
}

// RestoreRecovery restores r, all of it or none of it: every part is
// checked, against the gate as it stands and every part restored before it,
// before anything is restored, so a refusal of any part leaves the gate as
// it was and a recovered decision is never half applied (ADR 0026, point 5:
// recovered, never recomputed; fail closed, AGENTS.md). Each part is
// checked by the rule its own restore states: RestoreReleased,
// RestoreSaleAttempt, RestoreRetiredSale and RestoreOwnSale.
func (g *Gate) RestoreRecovery(r Recovery) error {
	_, err := g.RestoreWithIdentities(r)
	return err
}

// RestoredIdentity distinguishes a listing that named the order from
// proof of its venue ID. Even a wrong-side echo prevents retirement as
// never sent (ADR 0026, point 5).
type RestoredIdentity struct {
	Listed       bool
	VenueOrderID string
}

// RestoreWithIdentities applies RestoreRecovery and returns the identities
// staged by client order ID for the next decision (ADR 0026, point 5).
// A refusal returns no identities and leaves the entire gate unchanged.
func (g *Gate) RestoreWithIdentities(r Recovery) (map[string]RestoredIdentity, error) {
	st := &recoveryStage{rejected: map[string]string{}, orders: map[string]RestoredIdentity{}, venues: map[string]string{}, fills: map[string]bool{}, retiredSales: map[string]int{}}
	if err := g.checkRecovery(r, st); err != nil {
		return nil, err
	}
	// Every part was checked above against the gate and the parts before
	// it, so each applies.
	for _, e := range r.VenueEchoes {
		g.ledger.rememberEcho(e.VenueOrderID, e.ClientOrderID)
		g.ledger.recoveredEchoes[e.ClientOrderID] = true
	}
	maps.Copy(g.ledger.rejected, st.rejected)
	for _, o := range r.Released {
		g.applyReleased(o, st)
	}
	if a := r.SaleAttempt; a != nil {
		g.attempts[a.IncidentID] = &saleAttempt{earlier: a.Attempted, retired: a.Retired, instruments: make(map[string]bool)}
		g.restored = a.IncidentID
	}
	for _, s := range r.RetiredSales {
		key := saleKey(s.Tag, s.InstrumentID)
		g.retiredSales[key] = max(g.retiredSales[key], s.Attempt-g.restoredRetired(s.Tag))
	}
	if s := r.OwnSale; s != nil {
		g.applyReleased(s.RestoredOrder, st)
		g.orders[s.Order.ClientOrderID].planned.Sale = event.SaleFigures{Kind: event.SaleKindIncident, Trigger: s.Trigger}
		g.ledger.sells[s.Order.ClientOrderID].endStatus = s.EndStatus
		g.recordAttempt(s.Order.Tag, s.Order.InstrumentID)
	}
	for _, o := range r.Working {
		g.applyReleased(o, st)
	}
	return st.orders, nil
}

// recoveryStage is what a Recovery's parts checked so far would add to the
// gate: the client order IDs, the venue order IDs and the fill IDs
// restored, the incident's sale attempt, and the retired sale attempts, by
// saleKey.
type recoveryStage struct {
	rejected     map[string]string
	orders       map[string]RestoredIdentity
	venues       map[string]string
	fills        map[string]bool
	attempt      *RestoredSaleAttempt
	retiredSales map[string]int
}

// restoredRetired is restoredRetired as the gate would hold it with the
// stage applied.
func (st *recoveryStage) restoredRetired(g *Gate, tag string) int {
	if a := st.attempt; a != nil && a.IncidentID == tag {
		return a.Retired
	}
	return g.restoredRetired(tag)
}

// retired is how many of the sale's attempts for tag and instrumentID the
// gate, with the stage applied, holds as retired in this run's records.
func (st *recoveryStage) retired(g *Gate, tag, instrumentID string) int {
	key := saleKey(tag, instrumentID)
	if n, ok := st.retiredSales[key]; ok {
		return n
	}
	return g.retiredSales[key]
}

// checkRecovery checks every part of r in the order RestoreRecovery
// restores them, each against the gate with the parts before it staged.
func (g *Gate) checkRecovery(r Recovery, st *recoveryStage) error {
	for _, o := range r.Released {
		if err := g.checkReleased(o, st); err != nil {
			return err
		}
	}
	if a := r.SaleAttempt; a != nil {
		if err := g.checkSaleAttempt(*a); err != nil {
			return err
		}
		st.attempt = a
	}
	for _, s := range r.RetiredSales {
		if s.Tag == "" || s.InstrumentID == "" || s.Attempt < 1 {
			return fmt.Errorf("risklimit: a restored retired sale names its tag, its instrument and its attempt, the first being 1; got %q, %q, %d", s.Tag, s.InstrumentID, s.Attempt)
		}
		st.retiredSales[saleKey(s.Tag, s.InstrumentID)] = max(st.retired(g, s.Tag, s.InstrumentID), s.Attempt-st.restoredRetired(g, s.Tag))
	}
	if s := r.OwnSale; s != nil {
		if err := g.checkOwnSale(*s, st); err != nil {
			return err
		}
	}
	for _, o := range r.Working {
		if err := g.checkReleased(o, st); err != nil {
			return err
		}
	}
	// A rejection may outlive the watch. Reserve its venue without
	// restoring a working quantity (ADR 0026, points 2 and 5).
	for _, o := range r.Rejected {
		id, venue := o.ClientOrderID, o.VenueOrderID
		if venue == "" {
			continue
		}
		if other := st.venues[venue]; other != "" && other != id || g.venueHolder(venue, id) != "" {
			return fmt.Errorf("risklimit: rejected order %s names venue order %s, which another order carries", id, venue)
		}
		st.venues[venue] = id
		st.rejected[id] = venue
	}
	for _, e := range r.VenueEchoes {
		id, venue := e.ClientOrderID, e.VenueOrderID
		if other := st.venues[venue]; id == "" || venue == "" || r.NeverSent[id] || other != "" && other != id || g.venueHolder(venue, id) != "" {
			return fmt.Errorf("risklimit: conflicting recovered venue echo %q for order %q", venue, id)
		}
	}
	if len(st.orders) == 0 && len(st.venues) == 0 && len(r.NeverSent) == 0 {
		return nil
	}
	// Check even echoes that lost to the journal or an earlier listing.
	// Only now are all venue owners known (ADR 0026, point 5).
	for _, venue := range slices.Sorted(maps.Keys(g.ledger.echoes)) {
		owner := st.venues[venue]
		if owner == "" {
			owner = g.venueHolder(venue, "")
		}
		if err := g.checkEchoes(venue, owner, st, r.NeverSent); err != nil {
			return err
		}
	}
	return nil
}

// VenueEchoes records the distinct claims checkEchoes still guards beyond
// the established venue IDs, in replay order (ADR 0026, point 5).
func (g *Gate) VenueEchoes() []event.BoostVenueEcho {
	var out []event.BoostVenueEcho
	for _, venue := range slices.Sorted(maps.Keys(g.ledger.echoes)) {
		for _, id := range slices.Sorted(slices.Values(g.ledger.echoes[venue])) {
			if g.orders[id] == nil && g.ledger.rejected[id] == "" && !g.ledger.recoveredEchoes[id] {
				continue
			}
			if g.venueHolder(venue, "") == "" {
				out = append(out, event.BoostVenueEcho{ClientOrderID: id, VenueOrderID: venue})
			}
		}
	}
	return out
}

// checkEchoes checks a proposed owner against every release previously
// listed under this venue, including releases staged for recovery (ADR 0026, point 5).
func (g *Gate) checkEchoes(venue, owner string, st *recoveryStage, neverSent map[string]bool) error {
	for _, client := range g.ledger.echoes[venue] {
		if neverSent[client] {
			return fmt.Errorf("risklimit: broker listed order %s under venue order %s, but the decision records it as never sent; reconcile the account with IBKR", client, venue)
		}
		known := g.orders[client] != nil || g.ledger.rejected[client] != "" || g.ledger.recoveredEchoes[client]
		if st != nil {
			_, staged := st.orders[client]
			known = known || staged || st.rejected[client] != ""
		}
		if owner != "" && owner != client && known {
			return fmt.Errorf("risklimit: broker listed order %s under venue order %s, which order %s carries", client, venue, owner)
		}
	}
	return nil
}

// checkSaleAttempt is RestoreSaleAttempt's check.
func (g *Gate) checkSaleAttempt(a RestoredSaleAttempt) error {
	switch {
	case a.IncidentID == "":
		return errors.New("risklimit: a restored sale attempt must name its incident")
	case a.Retired < 0:
		return fmt.Errorf("risklimit: incident %q's restored retired sale attempts %d are fewer than none", a.IncidentID, a.Retired)
	}
	if _, ok := g.attempts[a.IncidentID]; ok {
		return fmt.Errorf("risklimit: incident %q's sale attempt is restored once, before its sale is attempted", a.IncidentID)
	}
	return nil
}

// checkOwnSale is RestoreOwnSale's check, against the gate with st applied.
func (g *Gate) checkOwnSale(s RestoredOwnSale, st *recoveryStage) error {
	o := s.Order
	restored, earlier, attempted := g.restored, false, false
	if a := g.attempts[o.Tag]; a != nil {
		earlier, attempted = a.earlier, a.instruments[o.InstrumentID]
	}
	known := g.attempts[o.Tag] != nil
	if a := st.attempt; a != nil {
		restored = a.IncidentID
		if a.IncidentID == o.Tag {
			known, earlier, attempted = true, a.Attempted, false
		}
	}
	switch {
	case o.Tag == "" || o.Tag != restored || !known || earlier:
		return fmt.Errorf("risklimit: restored sale %s is under %q, not the incident whose attempt was restored as not spent by an earlier run", o.ClientOrderID, o.Tag)
	case attempted:
		return fmt.Errorf("risklimit: incident %q's sale of %s is attempted already; its order %s is restored once", o.Tag, o.InstrumentID, o.ClientOrderID)
	case o.Side != event.OrderSideSell:
		return fmt.Errorf("risklimit: restored sale %s is a %s; a sale back to 98%% is a sell", o.ClientOrderID, o.Side)
	case s.Trigger != event.SaleTriggerExit && s.Trigger != event.SaleTriggerMarginUrgent:
		return fmt.Errorf("risklimit: restored sale %s was fired by %q, not exit or margin-urgent", o.ClientOrderID, s.Trigger)
	case s.Ended.IsZero() != (s.EndStatus == ""),
		s.EndStatus != "" && s.EndStatus != event.OrderLifecycleStatusCanceled && s.EndStatus != event.OrderLifecycleStatusInvalid:
		return fmt.Errorf("risklimit: restored sale %s is ended at %v as %q; a sale a venue ended states when and how, canceled or invalid, and one it did not end states neither", o.ClientOrderID, s.Ended, s.EndStatus)
	}
	next := st.restoredRetired(g, o.Tag) + st.retired(g, o.Tag, o.InstrumentID)
	if want := orderplan.SaleAttemptClientOrderID(o.Tag, o.InstrumentID, next); o.ClientOrderID != want {
		return fmt.Errorf("risklimit: restored sale %s is not the next attempt of incident %q's sale, whose client order ID is %s", o.ClientOrderID, o.Tag, want)
	}
	if s.Attempt != 0 && s.Attempt != next+1 {
		return fmt.Errorf("risklimit: restored sale %s is recorded as attempt %d of incident %q's sale; the next attempt is %d", o.ClientOrderID, s.Attempt, o.Tag, next+1)
	}
	return g.checkRestored(s.RestoredOrder, st, true)
}

// checkReleased is RestoreReleased's check of r, against the gate with st
// applied; it stages r on success.
func (g *Gate) checkReleased(r RestoredOrder, st *recoveryStage) error {
	return g.checkRestored(r, st, false)
}

// checkRestored is checkReleased, with r's executions allowed to come to its
// released shares when filledInFull: the run's own sale back to 98% is
// restored filled in full, where a watched or working order filled in full
// is recorded no more.
func (g *Gate) checkRestored(r RestoredOrder, st *recoveryStage, filledInFull bool) error {
	if err := g.checkQuantityScale(r.Order.QuantityScale); err != nil {
		return err
	}
	o := r.Order
	// The journal takes precedence. Otherwise the first echo wins in
	// snapshot order, with broker IDs ascending only within a snapshot
	// (ADR 0026, point 5). Stage that same ID for validation and application.
	echo, listed := g.ledger.firstEcho[listingKey{o.ClientOrderID, o.InstrumentID}]
	if r.VenueOrderID == "" {
		switch o.Side {
		case event.OrderSideSell:
			r.VenueOrderID = echo.sell
		case event.OrderSideBuy:
			r.VenueOrderID = echo.buy
		}
	}
	_, staged := st.orders[o.ClientOrderID]
	switch {
	case o.AccountID != g.accountID:
		return fmt.Errorf("risklimit: restored order %s is for account %q; this gate is %q", o.ClientOrderID, o.AccountID, g.accountID)
	case g.orders[o.ClientOrderID] != nil || staged || o.ClientOrderID == "":
		return fmt.Errorf("risklimit: order %q is already known, or unnamed, and cannot be restored", o.ClientOrderID)
	case o.Quantity <= 0:
		return fmt.Errorf("risklimit: restored order %s releases %d shares", o.ClientOrderID, o.Quantity)
	case r.VenueOrderID != "" && (g.venueHolder(r.VenueOrderID, "") != "" || st.venues[r.VenueOrderID] != ""):
		return fmt.Errorf("risklimit: restored order %s names venue order %s, which another order carries; a venue order ID names one order", o.ClientOrderID, r.VenueOrderID)
	}
	var filled int64
	seen := map[string]bool{}
	for _, f := range r.Fills {
		if err := g.checkQuantityScale(f.QuantityScale); err != nil {
			return err
		}
		switch err := f.Validate(); {
		case err != nil:
			return fmt.Errorf("risklimit: restored order %s: %w", o.ClientOrderID, err)
		case f.AccountID != o.AccountID || f.ClientOrderID != o.ClientOrderID || f.InstrumentID != o.InstrumentID || f.Side != o.Side:
			return fmt.Errorf("risklimit: restored order %s is %s %s; fill %s describes %s %s of order %s", o.ClientOrderID, o.Side, o.InstrumentID, f.FillID, f.Side, f.InstrumentID, f.ClientOrderID)
		case seen[f.FillID]:
			return fmt.Errorf("risklimit: restored order %s states fill id %s twice", o.ClientOrderID, f.FillID)
		}
		if _, applied := g.fills[f.FillID]; applied || st.fills[f.FillID] {
			return fmt.Errorf("risklimit: restored fill id %s is already applied to another order", f.FillID)
		}
		// Checked against the shares released before it is added, so the
		// sum stays below them and can never wrap (fail closed, AGENTS.md).
		if f.Quantity > o.Quantity-filled || f.Quantity == o.Quantity-filled && !filledInFull {
			return fmt.Errorf("risklimit: restored order %s has %d shares filled before fill %s of %d; a watched order has fewer filled than its %d released", o.ClientOrderID, filled, f.FillID, f.Quantity, o.Quantity)
		}
		seen[f.FillID] = true
		filled += f.Quantity
	}
	st.orders[o.ClientOrderID] = RestoredIdentity{Listed: listed, VenueOrderID: r.VenueOrderID}
	if r.VenueOrderID != "" {
		st.venues[r.VenueOrderID] = o.ClientOrderID
	}
	for id := range seen {
		st.fills[id] = true
	}
	return nil
}

// applyReleased restores r, which checkReleased accepted, as released.
func (g *Gate) applyReleased(r RestoredOrder, st *recoveryStage) {
	o := r.Order
	g.orders[o.ClientOrderID] = &releasedOrder{
		planned: event.OrderPlannedPayload{
			AccountID: o.AccountID, Tag: o.Tag, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
			Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice,
		},
	}
	if o.Side == event.OrderSideSell {
		s := g.ledger.restore(o.ClientOrderID, o.InstrumentID, o.Quantity, st.orders[o.ClientOrderID].VenueOrderID)
		if !r.Ended.IsZero() {
			s.ended, s.end = true, r.Ended.Truncate(time.Second)
		}
	} else {
		g.orders[o.ClientOrderID].buyVenueID = st.orders[o.ClientOrderID].VenueOrderID
	}
	for _, f := range r.Fills {
		// Checked against the order and its shares, so it applies.
		_ = g.ObserveFill(f)
	}
}
