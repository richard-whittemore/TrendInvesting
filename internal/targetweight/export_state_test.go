package targetweight

import (
	"reflect"
	"slices"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// SameState reports whether a and b hold the same state, every field
// compared, the orders a refused venue report names and a momentum run's
// report book included, for tests outside the package (the state oracles of
// the repeated-key refusal: a refused report is compared with its clean
// unknown-ID refusal twin, ADR 0027, "How it is read").
func SameState(a, b *Handler) bool {
	ac, bc := *a, *b
	if a.momentum != nil && b.momentum != nil {
		am, bm := *a.momentum, *b.momentum
		// h points back at the handler compared here.
		am.h, bm.h = nil, nil
		ac.momentum, bc.momentum = &am, &bm
	}
	return reflect.DeepEqual(ac, bc)
}

// MomentumBudget returns a copy of the rebalance in progress's budget (its
// debits and open reservations, ADR 0026, point 2, "Budget"), or nil with no
// rebalance, for tests outside the package.
func (h *Handler) MomentumBudget() any {
	if h.momentum == nil || h.momentum.rebalance == nil || h.momentum.rebalance.budget == nil {
		return nil
	}
	return *h.momentum.rebalance.budget
}

// MomentumSellRetired reports whether a sell of the rebalance in progress was
// retired as never sent (ADR 0026, point 5), for tests outside the package.
func (h *Handler) MomentumSellRetired() bool {
	return h.momentum != nil && h.momentum.rebalance != nil && h.momentum.rebalance.sellRetired
}

// BoostNamed reports whether a Boost run holds order id as named by a venue,
// so its retirement as never sent is refused, for tests outside the package.
func (h *Handler) BoostNamed(id string) bool {
	return h.named[id]
}

// BoostRetired returns a Boost run's record of retired order id, for tests
// outside the package.
func (h *Handler) BoostRetired(id string) (event.BoostRetiredOrder, bool) {
	i := slices.IndexFunc(h.retired, func(r event.BoostRetiredOrder) bool { return r.ClientOrderID == id })
	if i < 0 {
		return event.BoostRetiredOrder{}, false
	}
	return h.retired[i], true
}

// BoostUndecided reports whether order id awaits the venue's word
// (BoostVerdicts), for tests outside the package.
func (h *Handler) BoostUndecided(id string) bool {
	return slices.ContainsFunc(h.verdicts.undecided, func(u undecidedOrder) bool { return u.id == id })
}

// BoostWatch returns the watched order's ID, status and end time, or ok
// false with none watched, for tests outside the package.
func (h *Handler) BoostWatch() (id, status string, endedAt time.Time, ok bool) {
	if h.watch == nil {
		return "", "", time.Time{}, false
	}
	return h.watch.order.ClientOrderID, h.watch.status, h.watch.endedAt, true
}
