package risklimit

import (
	"slices"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// StandingSnapshot holds the gate's effective restrictions and the evidence
// it retains (ADR 0030 §2). LastKill may be set on a disengaged switch.
// AlarmID identifies the last urgent alarm, even after a change of level.
type StandingSnapshot struct {
	AccountID, State, IncidentID                           string
	ScopeInstrumentIDs, ScopeCashComponents, ScopeOrderIDs []string
	ScopeOrderInstruments                                  []event.OrderInstrument
	OrdersUnknown                                          bool
	KillEngaged                                            bool
	KillID, LastKill                                       string
	LastKillAt                                             time.Time
	LastKillSet                                            bool
	Broker                                                 *event.BrokerSnapshotPayload
	BrokerID, AlarmLevel, AlarmID                          string
}

// HasMarginReading reports whether the gate has taken a reading, even
// when the alarm stayed clear and there is no broker snapshot (ADR 0030 §2).
func (g *Gate) HasMarginReading() bool { return g.lastReadingSet }

// StandingSnapshot returns a detached view in scope order (ADR 0030 §2).
// Orders without a known instrument appear only in ScopeOrderIDs.
func (g *Gate) StandingSnapshot() StandingSnapshot {
	s := StandingSnapshot{
		AccountID: g.accountID, State: g.state, IncidentID: g.incident,
		ScopeInstrumentIDs: append([]string{}, g.scope...), ScopeCashComponents: append([]string{}, g.cashScope...),
		ScopeOrderIDs: append([]string{}, g.orderScope...), ScopeOrderInstruments: []event.OrderInstrument{}, OrdersUnknown: g.ordersUnknown,
		KillEngaged: g.killEngaged, KillID: g.killID, LastKill: g.lastKill, LastKillAt: g.lastKillAt, LastKillSet: g.lastKillSet,
		BrokerID: g.brokerID, AlarmLevel: g.alarmLevel, AlarmID: g.alarmID,
	}
	for _, id := range g.orderScope {
		if instrument := g.orderInstrument(id); instrument != "" {
			s.ScopeOrderInstruments = append(s.ScopeOrderInstruments, event.OrderInstrument{OrderID: id, InstrumentID: instrument})
		}
	}
	if g.broker != nil {
		b := *g.broker
		b.Positions = slices.Clone(b.Positions)
		b.OpenOrders = slices.Clone(b.OpenOrders)
		b.Unreadable = slices.Clone(b.Unreadable)
		s.Broker = &b
	}
	return s
}
