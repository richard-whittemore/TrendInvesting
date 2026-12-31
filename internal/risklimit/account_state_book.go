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
