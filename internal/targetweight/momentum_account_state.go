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
)

// MomentumState builds the complete opening after Apply (ADR 0030 §§1–2).
// Bind it to the same fresh Momentum handler as WithAccountState on every run and replay.
func MomentumState(h *Handler) func(StateResult) (event.AccountStatePayload, error) {
	return func(r StateResult) (event.AccountStatePayload, error) {
		in := r.Input
		approval, err := h.momentumOpeningApproval(r)
		if err != nil {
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
			CashAccount: []event.StateCashAccount{h.momentum.openingCash()}, Book: momentumOpeningBooks(in, approval),
		}, nil
	}
}

// momentumOpeningStanding projects the gate before any switch, reading or
// incident. Even a cleared setting would need its evidence, and an opening
// names no earlier group (ADR 0030 §§2, 4).
func (h *Handler) momentumOpeningStanding() (event.StateStanding, error) {
	g := h.gate.StandingSnapshot()
	if g.KillEngaged || g.KillID != "" || g.LastKillSet || g.LastKill != "" || !g.LastKillAt.IsZero() ||
		h.gate.HasMarginReading() || g.Broker != nil || g.BrokerID != "" || g.AlarmLevel != event.MarginAlarmClear || g.AlarmID != "" {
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

// The owner's book supports both comparisons at its stated cutoff. Keep
// whole shares even on D7-F. The gate has no snapshot (ADR 0030 §2).
func momentumOpeningBooks(in event.Envelope, approval event.OperatorRunApprovedPayload) []event.StateBook {
	books := []event.StateBook{{Basis: "cumulative"}, {Basis: "daily"}, {Basis: "gate"}}
	for i := range books {
		b := &books[i]
		b.Positions = []event.StatePosition{}
		b.InterveningCashlessSnapshotIDs = []string{}
		b.FillsThroughBasis = []event.StateFillReference{}
		b.WindowFills = []event.StateFillReference{}
		if book := approval.StartingBook; book != nil && b.Basis != "gate" {
			b.SourceID, b.SourceSequence, b.Cutoff = new(in.ID), new(in.Sequence), new(approval.ApprovedAt)
			b.Currency, b.TotalCashRead, b.TotalCash = new(book.Currency), true, new(book.TotalCash)
			for _, p := range book.Positions {
				b.Positions = append(b.Positions, event.StatePosition{InstrumentID: p.InstrumentID, Quantity: p.Quantity})
			}
		}
	}
	return books
}

// Only an accepted approval can supply a book. The independent acceptance
// decision stays in the prefix before the state (ADR 0030 §§2–3).
func (h *Handler) momentumOpeningApproval(r StateResult) (event.OperatorRunApprovedPayload, error) {
	in := r.Input
	var a event.OperatorRunApprovedPayload
	unsupported := fmt.Errorf("input %s at sequence %d: %w", in.Type, in.Sequence, errUnsupportedOpening)
	if h.momentum == nil || in.Sequence != 2 {
		return a, unsupported
	}
	// A usable start must belong to this run, down to the build (ADR 0030 §§1, 4).
	matchesRun := in.ConfigurationHash == h.hash && in.StrategyVersion == h.strategyVersion
	switch {
	case r.ApprovalDisposition == "required-approval-not-accepted" && r.Err != nil && !h.approved && len(r.Decisions) == 0 &&
		(in.Type == event.OperatorRunApprovedEventType || (in.Type == event.SessionCalendarEventType && h.awaiting)):
		// The handler restored nothing. Never decode refused facts, but
		// recovery checks their keys at every depth (ADR 0030 §§2, 4).
		return a, event.RefuseAmbiguousPayload(in.Type, in.Payload)
	case in.Type == event.SessionCalendarEventType && r.ApprovalDisposition == "dry" && h.cfg.Mode == event.TradingModeDryRun && r.Err == nil &&
		len(r.Decisions) == 0:
		if !matchesRun {
			return a, errors.New("dry calendar does not match this Momentum handler")
		}
		return a, event.RefuseAmbiguousPayload(in.Type, in.Payload)
	case in.Type == event.OperatorRunApprovedEventType && r.ApprovalDisposition == "accepted" && r.Err == nil && h.approved:
		if len(r.Decisions) != 1 || r.Decisions[0].Type != event.RunApprovalAcceptedEventType {
			return a, unsupported
		}
		// Only the engine records approvals (docs/manual/restart.md, "Resuming after a crash").
		if in.Source != "engine" {
			return a, errors.New("accepted approval must come from the engine")
		}
		if !matchesRun {
			return a, errors.New("accepted approval does not match this Momentum handler")
		}
		approval, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
		if err != nil {
			return a, err
		}
		if err := h.momentumAcceptanceMatches(r.Decisions[0], in); err != nil {
			return a, err
		}
		// The book must be the approval the handler accepted (ADR 0030 §§1–3).
		if approval.AccountID != h.cfg.AccountID || approval.Momentum == nil ||
			!reflect.DeepEqual(approval.Momentum.RebalanceInProgress, h.momentum.carried) {
			return a, errors.New("accepted approval does not match this Momentum handler")
		}
		// The approval link alone cannot identify the committed group
		// that supplied each fact (ADR 0030 §2).
		if h.momentum.carried != nil {
			return a, fmt.Errorf("%s cannot state a Momentum opening: %w for carried rebalance", in.Type, errEarlierGroupUndecided)
		}
		// Its ID and order scope are an earlier run's, which a reference
		// across runs must name with the earlier group (ADR 0030 §§2, 4).
		if g := h.gate.StandingSnapshot(); g.IncidentID != "" || approval.IncidentInForce != nil {
			return a, fmt.Errorf("%s cannot state a Momentum opening: %w for restored incident", in.Type, errEarlierGroupUndecided)
		}
		if approval.StartingBook == nil {
			return a, fmt.Errorf("%s cannot state a Momentum opening: %w for comparison basis", in.Type, errEarlierGroupUndecided)
		}
		return approval, errors.Join(startingBookRefusals(approval.StartingBook, "Momentum")...)
	default:
		return a, unsupported
	}
}

// momentumAcceptanceMatches requires the acceptance to be this handler's
// own decision naming this approval, its account and its carried
// rebalance (ADR 0030 §§1, 3).
func (h *Handler) momentumAcceptanceMatches(d, in event.Envelope) error {
	if d.Source != source || d.ConfigurationHash != h.hash || d.StrategyVersion != h.strategyVersion {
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
