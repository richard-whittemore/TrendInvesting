package risklimit

import (
	"maps"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// BookSnapshot reports whether the gate has a book and returns a detached
// copy of the one CheckBook or SetBook installed (ADR 0030 §2, gate basis).
// CashSet distinguishes absent cash from zero. When set, the copy keeps
// the rounded cents or the fault that prevented conversion (ADR 0019).
// Reading it changes nothing.
func (g *Gate) BookSnapshot() (reconcile.Book, bool) {
	if g.book == nil {
		return reconcile.Book{}, false
	}
	b := *g.book
	b.Positions = maps.Clone(b.Positions)
	return b, true
}

// AccountObservation returns the cutoff and a detached copy of the holdings
// of the latest account snapshot ObserveAccount recorded, the one
// PendingSells nets for, and whether there is one (ADR 0030 §2, the gate
// basis; ADR 0026 D7-F). Reading it changes nothing.
func (g *Gate) AccountObservation() (time.Time, map[string]int64, bool) {
	if g.account.by == 0 {
		return time.Time{}, nil, false
	}
	return g.account.at, maps.Clone(g.ledger.held[g.account.by]), true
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
