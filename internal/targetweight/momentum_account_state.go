package targetweight

import (
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

var (
	errEarlierGroupUndecided = errors.New("earlier group undecided")
	errUnsupportedOpening    = errors.New("the Momentum opening builder cannot state this input")
	// The builder does not yet check the book against the handler's
	// accepted-approval record, so the opening still stops for a person
	// (ADR 0030 §§1–2).
	errStartingBookUnestablished = errors.New("the Momentum opening cannot establish the accepted approval's starting book")
)

// MomentumState builds the complete opening after Apply (ADR 0030 §§1–2).
// Bind it to the same fresh Momentum handler as WithAccountState on every run and replay.
func MomentumState(h *Handler) func(StateResult) (event.AccountStatePayload, error) {
	return func(r StateResult) (event.AccountStatePayload, error) {
		in := r.Input
		if err := h.momentumOpeningApproval(r); err != nil {
			return event.AccountStatePayload{}, err
		}
		standing, err := h.momentumOpeningStanding()
		if err != nil {
			return event.AccountStatePayload{}, err
		}
		// The opening restores no incident, so it has no sale. Every
		// opening has its own empty release set (ADR 0030 §2).
		return event.AccountStatePayload{
			AccountID: h.cfg.AccountID, StrategyID: h.cfg.StrategyID,
			InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
			Standing: []event.StateStanding{standing},
			Strategy: event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}},
			Orders:   []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
			Sales: []event.StateSale{}, PendingCash: []event.StatePendingCash{}, Releases: []event.StateRelease{},
			CashAccount: []event.StateCashAccount{h.momentum.openingCash()}, Book: momentumOpeningBooks(),
		}, nil
	}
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

// A dry or refused start has no book: every basis is unstated and the gate
// has no snapshot (ADR 0030 §2).
func momentumOpeningBooks() []event.StateBook {
	books := []event.StateBook{{Basis: "cumulative"}, {Basis: "daily"}, {Basis: "gate"}}
	for i := range books {
		b := &books[i]
		b.Positions = []event.StatePosition{}
		b.InterveningCashlessSnapshotIDs = []string{}
		b.FillsThroughBasis = []event.StateFillReference{}
		b.WindowFills = []event.StateFillReference{}
	}
	return books
}

// Only a dry calendar or a refused start can open. An accepted approval is
// checked against the handler and then refused, because its book cannot be
// established. The acceptance decision stays in the prefix (ADR 0030 §§1–3).
func (h *Handler) momentumOpeningApproval(r StateResult) error {
	in := r.Input
	unsupported := fmt.Errorf("input %s at sequence %d: %w", in.Type, in.Sequence, errUnsupportedOpening)
	if h.momentum == nil || in.Sequence != 2 {
		return unsupported
	}
	// A usable start must belong to this run, down to the build (ADR 0030 §§1, 4).
	matchesRun := in.ConfigurationHash == h.hash && in.StrategyVersion == h.strategyVersion
	switch {
	case r.ApprovalDisposition == "required-approval-not-accepted" && r.Err != nil && !h.approved && len(r.Decisions) == 0 &&
		(in.Type == event.OperatorRunApprovedEventType || (in.Type == event.SessionCalendarEventType && h.awaiting)):
		// The handler restored nothing. Never decode refused facts, but
		// recovery checks their keys at every depth (ADR 0030 §§2, 4).
		return event.RefuseAmbiguousPayload(in.Type, in.Payload)
	case in.Type == event.SessionCalendarEventType && r.ApprovalDisposition == "dry" && h.cfg.Mode == event.TradingModeDryRun && r.Err == nil &&
		len(r.Decisions) == 0:
		if !matchesRun {
			return errors.New("dry calendar does not match this Momentum handler")
		}
		return event.RefuseAmbiguousPayload(in.Type, in.Payload)
	case in.Type == event.OperatorRunApprovedEventType && r.ApprovalDisposition == "accepted" && r.Err == nil && h.approved:
		if len(r.Decisions) != 1 || r.Decisions[0].Type != event.RunApprovalAcceptedEventType {
			return unsupported
		}
		// Only the engine records approvals (docs/manual/restart.md, "Resuming after a crash").
		if in.Source != "engine" {
			return errors.New("accepted approval must come from the engine")
		}
		if !matchesRun {
			return errors.New("accepted approval does not match this Momentum handler")
		}
		approval, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
		if err != nil {
			return err
		}
		if err := h.momentumAcceptanceMatches(r.Decisions[0], in); err != nil {
			return err
		}
		// The approval must be the one the handler accepted (ADR 0030 §§1–3).
		if approval.AccountID != h.cfg.AccountID || approval.Momentum == nil ||
			!reflect.DeepEqual(approval.Momentum.RebalanceInProgress, h.momentum.carried) {
			return errors.New("accepted approval does not match this Momentum handler")
		}
		// The approval link alone cannot identify the committed group
		// that supplied each fact (ADR 0030 §2).
		if h.momentum.carried != nil {
			return fmt.Errorf("%s cannot state a Momentum opening: %w for carried rebalance", in.Type, errEarlierGroupUndecided)
		}
		// Its ID and order scope are an earlier run's, which a reference
		// across runs must name with the earlier group (ADR 0030 §§2, 4).
		if g := h.gate.StandingSnapshot(); g.IncidentID != "" || approval.IncidentInForce != nil {
			return fmt.Errorf("%s cannot state a Momentum opening: %w for restored incident", in.Type, errEarlierGroupUndecided)
		}
		if approval.StartingBook == nil {
			return fmt.Errorf("%s cannot state a Momentum opening: %w for comparison basis", in.Type, errEarlierGroupUndecided)
		}
		if errs := startingBookRefusals(approval.StartingBook, "Momentum"); len(errs) != 0 {
			return errors.Join(errs...)
		}
		// Even a readable book is not yet checked against the handler's
		// accepted-approval record, so the opening stops for a person
		// (ADR 0030 §§1–2).
		return fmt.Errorf("%s: %w", in.Type, errStartingBookUnestablished)
	default:
		return unsupported
	}
}

// momentumAcceptanceMatches requires the acceptance to be this handler's
// own decision naming this approval, its account and its carried
// rebalance (ADR 0030 §§1, 3).
func (h *Handler) momentumAcceptanceMatches(d, in event.Envelope) error {
	// Replay compares the ID and both instants the handler stamps (ADR 0030 §3).
	if d.ID != "run-approval-accepted:"+in.ID || !d.EventTime.Equal(in.EventTime) || !d.RecordedAt.Equal(in.RecordedAt) ||
		d.Source != source || d.ConfigurationHash != h.hash || d.StrategyVersion != h.strategyVersion {
		return errors.New("the run approval acceptance is not this handler's")
	}
	p, err := event.DecodeRunApprovalAccepted(d.Payload, d.SchemaVersion)
	if err != nil {
		return err
	}
	if p.AccountID != h.cfg.AccountID || p.ApprovalID != in.ID || p.ApprovalSequence != in.Sequence ||
		!reflect.DeepEqual(p.RebalanceInProgress, h.momentum.carried) {
		return errors.New("the run approval acceptance does not name this approval")
	}
	return nil
}
