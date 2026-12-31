package targetweight

import (
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// momentumStateCash writes the configured cash rule and settlement
// window, when applicable, before the first snapshot (ADR 0030 §2).
func (h *Handler) momentumStateCash(_ StateResult, p *event.AccountStatePayload) error {
	p.CashAccount = []event.StateCashAccount{h.momentum.openingCash()}
	return nil
}

// Before the first snapshot U and its as-of are unknown (ADR 0030 §2).
func (r *momentumRun) openingCash() event.StateCashAccount {
	c := event.StateCashAccount{AccountID: r.h.cfg.AccountID, CashRule: r.exec.CashRule}
	if r.exec.AccountType != "" {
		c.AccountType = new(r.exec.AccountType)
	}
	if c.CashRule == event.CashRuleCashAccount {
		c.Settlement = &event.StateSettlement{WindowDays: int64(event.CashAccountSettlementWindow / (24 * time.Hour)), FillIDs: []string{}}
	}
	return c
}
