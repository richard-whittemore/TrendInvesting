package risklimit

import (
	"maps"

	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// BookSnapshot returns a detached copy of the gate's current book, however
// it was set (CheckBook or SetBook), with its rounded cents or the fault that stands for them, and whether
// there is one (ADR 0030 §2, the gate basis). Reading it changes nothing.
func (g *Gate) BookSnapshot() (reconcile.Book, bool) {
	if g.book == nil {
		return reconcile.Book{}, false
	}
	b := *g.book
	b.Positions = maps.Clone(b.Positions)
	return b, true
}

// UnlistedPendingSell returns the remaining shares for this released sell
// only while it has no end, broker listing or venue order ID; the state
// record cannot describe a sell the venue has named. The state writer must also
// check PendingSells for the aggregate against the holding (ADR 0030 §2,
// ADR 0026 point 2.5).
func (g *Gate) UnlistedPendingSell(clientOrderID, instrumentID string) (int64, bool) {
	s := g.ledger.sells[clientOrderID]
	if s == nil || s.instrumentID != instrumentID || s.ended || len(s.listings) != 0 || s.venueID != "" {
		return 0, false
	}
	return s.released - s.filledBy(now), true
}
