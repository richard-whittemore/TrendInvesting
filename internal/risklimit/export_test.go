package risklimit

import (
	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// ClassifiedStandsFor exposes classifiedStandsFor so a test can pin the
// standing window itself, not only the journalling it usually leads to.
func (g *Gate) ClassifiedStandsFor(b reconcile.Book) bool { return g.classifiedStandsFor(b) }

// Consequence exposes consequence, so a test can read the engine-state
// record a reconciliation's result writes without building its evidence.
func (g *Gate) Consequence(id string, r event.ReconciliationResultPayload) Reconciliation {
	return g.consequence(id, r)
}
