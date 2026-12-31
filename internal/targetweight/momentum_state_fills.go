package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// momentumStateFills records that the opening has no counted executions
// (ADR 0030 §2).
func (h *Handler) momentumStateFills(_ StateResult, p *event.AccountStatePayload) error {
	p.Fills = []event.StateFill{}
	return nil
}
