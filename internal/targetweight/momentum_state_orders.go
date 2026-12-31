package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// momentumStateOrders writes the opening's empty orders and working
// sells. Every run starts with its own empty release set (ADR 0030 §2).
func (h *Handler) momentumStateOrders(_ StateResult, p *event.AccountStatePayload) error {
	p.Orders = []event.StateOrder{}
	p.WorkingSells = []event.StateWorkingSell{}
	p.Releases = []event.StateRelease{}
	return nil
}
