package targetweight

import (
	"errors"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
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
// adopted account snapshot or incident (ADR 0030 §§2, 4).
func (h *Handler) momentumOpeningStanding() (event.StateStanding, error) {
	return projectMomentumOpeningStanding(h.gate.StandingSnapshot(), h.gate.HasMarginReading(),
		h.momentum.snapshot != nil, h.momentum.carried)
}

// projectMomentumOpeningStanding turns the opening gate into its stated
// standing. Any switch or reading evidence is refused, even a cleared
// setting, because an opening states none. An incident, a non-normal
// state or a carried rebalance is refused as an undecided earlier group,
// since an opening names none (ADR 0030 §§2, 4).
func projectMomentumOpeningStanding(g risklimit.StandingSnapshot, hasMarginReading, snapshotAdopted bool,
	carried *event.RebalanceInProgress) (event.StateStanding, error) {
	if g.KillEngaged || g.KillID != "" || g.LastKillSet || g.LastKill != "" || !g.LastKillAt.IsZero() ||
		hasMarginReading || g.Broker != nil || g.BrokerID != "" || g.AlarmLevel != event.MarginAlarmClear || g.AlarmID != "" ||
		snapshotAdopted {
		return event.StateStanding{}, errors.New("a Momentum opening cannot state switch or reading evidence")
	}
	if g.IncidentID != "" || g.State != event.EngineStateNormal || g.OrdersUnknown || len(g.ScopeInstrumentIDs) != 0 ||
		len(g.ScopeCashComponents) != 0 || len(g.ScopeOrderIDs) != 0 || len(g.ScopeOrderInstruments) != 0 || carried != nil {
		return event.StateStanding{}, fmt.Errorf("a Momentum opening cannot state an incident or carried rebalance: %w", errEarlierGroupUndecided)
	}
	return event.StateStanding{AccountID: g.AccountID, State: g.State, MarginLevel: g.AlarmLevel,
		ScopeInstrumentIDs: g.ScopeInstrumentIDs, ScopeCashComponents: g.ScopeCashComponents,
		ScopeOrderIDs: g.ScopeOrderIDs, ScopeOrderInstruments: g.ScopeOrderInstruments, OrdersUnknown: g.OrdersUnknown}, nil
}
