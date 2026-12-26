package targetweight

import (
	"reflect"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// MomentumOrder returns a momentum run's released order as its report rule
// holds it (event.OrderReports), for tests outside the package.
func (h *Handler) MomentumOrder(clientOrderID string) (*event.ReportedOrder, bool) {
	return h.momentum.orders.Order(clientOrderID)
}

// SameBooksBesideNames reports whether a and b hold the same state but for
// what a refused venue report records of the orders it may be about (Boost's
// named orders, a momentum run's report book) and whether the last input was
// counted, for tests outside the package. A caller compares a momentum run's
// report book order by order (MomentumOrder).
func SameBooksBesideNames(a, b *Handler) bool {
	ac, bc := *a, *b
	ac.counted, bc.counted = false, false
	ac.named, bc.named = nil, nil
	if a.momentum != nil && b.momentum != nil {
		am, bm := *a.momentum, *b.momentum
		// h points back at the handler compared here.
		am.orders, bm.orders, am.h, bm.h = nil, nil, nil, nil
		ac.momentum, bc.momentum = &am, &bm
	}
	return reflect.DeepEqual(ac, bc)
}

// MomentumBudgetCash returns the cash a momentum run's buy phase is budgeted
// from for snapshot s under its cash rule (ADR 0026, point 2, "Budget"), for
// tests outside the package.
func (h *Handler) MomentumBudgetCash(s event.AccountCashSnapshotPayload) float64 {
	return h.momentum.cash(s)
}
