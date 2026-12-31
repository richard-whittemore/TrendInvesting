package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// boostStateOrders records the input's report without replacing orders
// or working sells (ADR 0030 §2).
func (h *Handler) boostStateOrders(_ StateResult, f boostStateFrame, p *event.AccountStatePayload) error {
	p.Report = f.report
	p.Orders = []event.StateOrder{}
	p.WorkingSells = []event.StateWorkingSell{}
	return nil
}
