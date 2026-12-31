package targetweight

import (
	"errors"
	"reflect"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// boostStateStanding writes the Boost strategy and the full opening
// standing or its later replacement (ADR 0030 §2).
func (h *Handler) boostStateStanding(_ StateResult, f boostStateFrame, p *event.AccountStatePayload) error {
	if f.opening {
		p.Standing = []event.StateStanding{f.standing}
	} else {
		p.Standing = boostChanged(f.last, f.standing)
	}
	p.Strategy = event.StateStrategy{Boost: h.boostState()}
	return nil
}

// boostOpeningStanding projects the gate before any switch or reading
// (ADR 0030 §2). Even a cleared setting would need its evidence.
func boostOpeningStanding(g risklimit.StandingSnapshot, hasMarginReading bool) (event.StateStanding, error) {
	if g.KillEngaged || g.KillID != "" || g.LastKillSet || g.LastKill != "" || !g.LastKillAt.IsZero() ||
		hasMarginReading || g.Broker != nil || g.BrokerID != "" || g.AlarmLevel != event.MarginAlarmClear || g.AlarmID != "" {
		return event.StateStanding{}, errors.New("a Boost opening cannot state switch or reading evidence")
	}
	var incident *string
	if g.IncidentID != "" {
		incident = &g.IncidentID
	}
	return event.StateStanding{IncidentID: incident, AccountID: g.AccountID, State: g.State, MarginLevel: g.AlarmLevel,
		ScopeInstrumentIDs: g.ScopeInstrumentIDs, ScopeCashComponents: g.ScopeCashComponents,
		ScopeOrderIDs: g.ScopeOrderIDs, ScopeOrderInstruments: g.ScopeOrderInstruments, OrdersUnknown: g.OrdersUnknown}, nil
}

// boostState keeps undecided orders in release order and rejections in
// verdict order (ADR 0030 §2, ADR 0026 point 2).
func (h *Handler) boostState() *event.StateBoost {
	v := &h.verdicts
	b := &event.StateBoost{Latched: h.latched, RejectionCount: uint64(len(v.inARow)), BuyStop: v.Stopped(),
		UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
	if h.watch != nil {
		b.WatchedOrderID = new(h.watch.order.ClientOrderID)
	}
	for _, o := range v.undecided {
		b.UndecidedOrderIDs = append(b.UndecidedOrderIDs, o.id)
	}
	for _, o := range v.inARow {
		b.RejectedOrderIDs = append(b.RejectedOrderIDs, o.ClientOrderID)
	}
	return b
}

// boostLaterStanding permits evidence of a disengaged switch on an
// otherwise fresh gate (ADR 0030 §2). An engagement would need sale evidence.
func boostLaterStanding(g risklimit.StandingSnapshot, hasMarginReading bool) (event.StateStanding, error) {
	if g.State != risklimit.StateNormal || g.IncidentID != "" {
		return event.StateStanding{}, errors.New("cannot state a Boost incident")
	}
	if g.KillEngaged || g.KillID != "" {
		return event.StateStanding{}, errors.New("cannot state an engaged Boost switch")
	}
	var switchID *string
	if g.LastKillSet && g.LastKill != "" && !g.LastKillAt.IsZero() {
		switchID = new(g.LastKill)
		g.LastKillSet, g.LastKill, g.LastKillAt = false, "", time.Time{}
	}
	standing, err := boostOpeningStanding(g, hasMarginReading)
	if err != nil {
		return event.StateStanding{}, errors.New("cannot state Boost switch or reading evidence on a later input")
	}
	standing.KillSwitchInputID = switchID
	return standing, nil
}

// boostChanged replaces this account's entire standing only when its
// restrictions or evidence changed (ADR 0030 §2).
func boostChanged(last, now event.StateStanding) []event.StateStanding {
	if reflect.DeepEqual(last, now) {
		return []event.StateStanding{}
	}
	return []event.StateStanding{now}
}
