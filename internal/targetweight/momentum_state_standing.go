package targetweight

import (
	"errors"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// momentumStateStanding writes the opening gate state. The opening
// restores no incident, so it has no sale (ADR 0030 §§2, 4).
func (h *Handler) momentumStateStanding(_ StateResult, p *event.AccountStatePayload) error {
	standing, err := h.momentumOpeningStanding()
	if err != nil {
		return err
	}
	p.Standing = []event.StateStanding{standing}
	p.Sales = []event.StateSale{}
	return nil
}

// momentumOpeningStanding projects the gate before any switch, reading,
// adopted account snapshot or incident. Even a cleared setting would need
// its evidence, and an opening names no earlier group (ADR 0030 §§2, 4).
func (h *Handler) momentumOpeningStanding() (event.StateStanding, error) {
	g := h.gate.StandingSnapshot()
	if g.KillEngaged || g.KillID != "" || g.LastKillSet || g.LastKill != "" || !g.LastKillAt.IsZero() ||
		h.gate.HasMarginReading() || g.Broker != nil || g.BrokerID != "" || g.AlarmLevel != event.MarginAlarmClear || g.AlarmID != "" ||
		h.momentum.snapshot != nil {
		return event.StateStanding{}, errors.New("a Momentum opening cannot state switch or reading evidence")
	}
	if g.IncidentID != "" || g.State != event.EngineStateNormal || g.OrdersUnknown || len(g.ScopeInstrumentIDs) != 0 ||
		len(g.ScopeCashComponents) != 0 || len(g.ScopeOrderIDs) != 0 || len(g.ScopeOrderInstruments) != 0 || h.momentum.carried != nil {
		return event.StateStanding{}, fmt.Errorf("a Momentum opening cannot state an incident or carried rebalance: %w", errEarlierGroupUndecided)
	}
	return event.StateStanding{AccountID: g.AccountID, State: g.State, MarginLevel: g.AlarmLevel,
		ScopeInstrumentIDs: g.ScopeInstrumentIDs, ScopeCashComponents: g.ScopeCashComponents,
		ScopeOrderIDs: g.ScopeOrderIDs, ScopeOrderInstruments: g.ScopeOrderInstruments, OrdersUnknown: g.OrdersUnknown}, nil
}
