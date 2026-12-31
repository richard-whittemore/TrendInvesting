package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// boostStateFills states that this input changes no fills (ADR 0030 §2).
func (h *Handler) boostStateFills(_ StateResult, _ boostStateFrame, p *event.AccountStatePayload) error {
	p.Fills = []event.StateFill{}
	return nil
}
