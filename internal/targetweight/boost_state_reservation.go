package targetweight

import (
	"errors"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// errReservationOutside names every history the bounded reservation rule
// does not derive. The writer stops for a person rather than guess the
// gate's figure (ADR 0030 §2, working sells; docs/manual/engine.md,
// "Account state in tests").
var errReservationOutside = errors.New("the Boost sell reservation history is outside the stated rule and stops for a person (ADR 0030 §2)")

// reservation sums sent sells for the Boost instrument and sorts their client
// IDs (ADR 0030 §2, working sells). Both snapshots must show the same
// holding. A sent sell of another instrument is refused.
// Sells must match the new scale, have no venue ID, acknowledgement
// or possible naming, and be open or owner-cleared. Clearance frees nothing.
// boostOrders.check verifies the absence of listings with Gate.UnlistedPendingSell.
func (l *boostOrders) reservation(prior, next *boostBasis) (event.StateWorkingSell, error) {
	instrument := l.h.cfg.Boost.InstrumentID
	if prior == nil || next == nil || prior.p.Quantity(instrument) != next.p.Quantity(instrument) {
		return event.StateWorkingSell{}, errReservationOutside
	}
	w := event.StateWorkingSell{InstrumentID: instrument, Quantity: new(int64(0)), QuantityScale: next.p.QuantityScale,
		ListingIDs: []string{}, ClientOrderIDs: []string{}, SnapshotID: new(next.in.ID)}
	for _, e := range l.entries {
		o, s := e.release, e.state
		if !o.Send || o.Side != event.OrderSideSell {
			continue
		}
		if o.InstrumentID != instrument || o.QuantityScale != w.QuantityScale || s.VenueID != nil || s.FirstAcknowledgement != nil ||
			len(s.PossibleNamingInputIDs) > 0 || s.End != nil && s.OwnerClearanceID == nil {
			return event.StateWorkingSell{}, errReservationOutside
		}
		*w.Quantity += o.Quantity
		w.ClientOrderIDs = append(w.ClientOrderIDs, o.ClientOrderID)
	}
	slices.Sort(w.ClientOrderIDs)
	return w, nil
}
