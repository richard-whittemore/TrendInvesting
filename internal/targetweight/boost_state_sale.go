package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// boostStateSale states that this input changes no sales (ADR 0030 §2).
func (h *Handler) boostStateSale(_ StateResult, _ boostStateFrame, p *event.AccountStatePayload) error {
	p.Sales = []event.StateSale{}
	return nil
}
