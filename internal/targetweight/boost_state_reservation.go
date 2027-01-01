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

// reservation derives the Boost working-sell entry from stated sells only.
// It covers only open sends with no venue word, no listing and a holding
// that is the same at both accepted snapshots; each stated sell then
// reserves its release quantity. An owner clearance frees nothing
// (ADR 0030 §2). The entry is one per instrument, with the contributing
// client IDs sorted (ADR 0030 §2, working sells).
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
