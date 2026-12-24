package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// MomentumOrder returns a momentum run's released order as its report rule
// holds it (event.OrderReports), for tests outside the package.
func (h *Handler) MomentumOrder(clientOrderID string) (*event.ReportedOrder, bool) {
	return h.momentum.orders.Order(clientOrderID)
}
