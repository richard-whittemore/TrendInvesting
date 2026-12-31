package targetweight

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// momentumStateRebalance writes the Momentum strategy with no rebalance
// in progress and no outcomes at opening (ADR 0030 §2).
func (h *Handler) momentumStateRebalance(_ StateResult, p *event.AccountStatePayload) error {
	p.Strategy = event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}}
	return nil
}
