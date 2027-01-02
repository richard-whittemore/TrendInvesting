package targetweight

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

var (
	errUnsupportedOpening       = errors.New("the Momentum opening builder cannot state this input")
	errAcceptedApprovalMismatch = errors.New("the Momentum opening does not match the approval the handler accepted")
)

// MomentumState builds the opening and later Momentum states after Apply
// (ADR 0030 §§1–3). Use one fresh builder per run or replay, bound to the
// same fresh Momentum handler as WithAccountState.
func MomentumState(h *Handler) func(StateResult) (event.AccountStatePayload, error) {
	var later momentumLater
	return func(r StateResult) (event.AccountStatePayload, error) {
		in := r.Input
		if in.Sequence > 2 && (in.Type == event.CompletedBarEventType || in.Type == event.SessionClosedEventType || in.Type == event.MarkRecordedEventType ||
			in.Type == event.OrderLifecycleEventType || in.Type == event.OrderRetiredEventType ||
			in.Type == event.KillSwitchEventType || in.Type == event.CashMovementEventType) {
			p, err := h.momentumLaterState(r, &later)
			if err == nil {
				later.previous = fmt.Sprintf("account-state:%d", in.Sequence)
			}
			return p, err
		}
		approval, err := h.momentumOpeningApproval(r)
		if err != nil {
			return event.AccountStatePayload{}, err
		}
		p := event.AccountStatePayload{
			AccountID: h.cfg.AccountID, StrategyID: h.cfg.StrategyID,
			InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		}
		for _, write := range [...]func(StateResult, *event.AccountStatePayload) error{
			h.momentumStateStanding,
			h.momentumStateOrders,
			h.momentumStateFills,
			h.momentumStateRebalance,
			h.momentumStateCash,
		} {
			if err := write(r, &p); err != nil {
				return event.AccountStatePayload{}, err
			}
		}
		momentumStateBook(in, approval, &p)
		// Remember only a completed dry calendar or verified paper opening.
		// The writer sets the opening's approval link after we return (ADR 0030 §§1–2).
		paper := r.ApprovalDisposition == "accepted" && h.cfg.Mode == event.TradingModePaper
		if r.ApprovalDisposition == "dry" || paper {
			later = momentumLater{
				previous: "account-state:2",
				standing: p.Standing[0],
				bars:     make(map[string]event.CompletedBarAdjustedPayload),
				marks:    make(map[string]momentumBuiltMark),
			}
			if paper {
				later.accepted = h.momentum.accepted
				later.standing.AcceptedApprovalID = new(in.ID)
			}
		}
		return p, nil
	}
}

// momentumOpeningApproval returns the verified approval or a zero value
// for a dry or refused start. Decode first to preserve specific refusals,
// but build no state until the identity matches (ADR 0030 §§1–3).
func (h *Handler) momentumOpeningApproval(r StateResult) (event.OperatorRunApprovedPayload, error) {
	in := r.Input
	var empty event.OperatorRunApprovedPayload
	unsupported := fmt.Errorf("input %s at sequence %d: %w", in.Type, in.Sequence, errUnsupportedOpening)
	if h.momentum == nil || in.Sequence != 2 {
		return empty, unsupported
	}
	// A usable start must belong to this run, down to the build (ADR 0030 §§1, 4).
	matchesRun := in.ConfigurationHash == h.hash && in.StrategyVersion == h.strategyVersion
	switch {
	case r.ApprovalDisposition == "required-approval-not-accepted" && r.Err != nil && !h.approved && len(r.Decisions) == 0 &&
		(in.Type == event.OperatorRunApprovedEventType || (in.Type == event.SessionCalendarEventType && h.awaiting)):
		// The handler restored nothing. Never decode refused facts, but
		// recovery checks their keys at every depth (ADR 0030 §§2, 4).
		return empty, event.RefuseAmbiguousPayload(in.Type, in.Payload)
	case in.Type == event.SessionCalendarEventType && r.ApprovalDisposition == "dry" && h.cfg.Mode == event.TradingModeDryRun && r.Err == nil &&
		len(r.Decisions) == 0:
		if !matchesRun {
			return empty, errors.New("dry calendar does not match this Momentum handler")
		}
		return empty, event.RefuseAmbiguousPayload(in.Type, in.Payload)
	case in.Type == event.OperatorRunApprovedEventType && r.ApprovalDisposition == "accepted" && r.Err == nil:
		if len(r.Decisions) != 1 || r.Decisions[0].Type != event.RunApprovalAcceptedEventType {
			return empty, unsupported
		}
		// Only the engine records approvals (docs/manual/restart.md, "Resuming after a crash").
		if in.Source != "engine" {
			return empty, errors.New("accepted approval must come from the engine")
		}
		if !matchesRun {
			return empty, errors.New("accepted approval does not match this Momentum handler")
		}
		approval, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
		if err != nil {
			return empty, err
		}
		if err := h.momentumAcceptanceMatches(r.Decisions[0], in); err != nil {
			return empty, err
		}
		// The approval must be the one the handler accepted (ADR 0030 §§1–3).
		if approval.AccountID != h.cfg.AccountID || approval.Momentum == nil ||
			!reflect.DeepEqual(approval.Momentum.RebalanceInProgress, h.momentum.carried) {
			return empty, errors.New("accepted approval does not match this Momentum handler")
		}
		// The approval link alone cannot identify the committed group
		// that supplied each fact (ADR 0030 §2).
		if h.momentum.carried != nil {
			return empty, fmt.Errorf("%s cannot state a Momentum opening: %w for carried rebalance", in.Type, errEarlierGroupUndecided)
		}
		// Its ID and order scope are an earlier run's, which a reference
		// across runs must name with the earlier group (ADR 0030 §§2, 4).
		if g := h.gate.StandingSnapshot(); g.IncidentID != "" || approval.IncidentInForce != nil {
			return empty, fmt.Errorf("%s cannot state a Momentum opening: %w for restored incident", in.Type, errEarlierGroupUndecided)
		}
		if approval.StartingBook == nil {
			return empty, fmt.Errorf("%s cannot state a Momentum opening: %w for comparison basis", in.Type, errEarlierGroupUndecided)
		}
		if errs := startingBookRefusals(approval.StartingBook, "Momentum"); len(errs) != 0 {
			return empty, errors.Join(errs...)
		}
		// Two runs can accept identical bytes. The writer must prove
		// this handler alone accepted in this call (ADR 0030 §1).
		accepted, ok := h.momentum.acceptedApproval()
		if !h.approved || (h.cfg.Mode == event.TradingModePaper && !h.awaiting) ||
			!ok || accepted.id != in.ID || accepted.schemaVersion != in.SchemaVersion ||
			accepted.payloadHash != event.HashPayload(in.Payload) || !r.evidence.only(h) {
			return empty, fmt.Errorf("%s: %w", in.Type, errAcceptedApprovalMismatch)
		}
		return approval, nil
	default:
		return empty, unsupported
	}
}

// momentumAcceptanceMatches requires the acceptance to be this handler's
// own decision naming this approval, its account and its carried
// rebalance (ADR 0030 §§1, 3).
func (h *Handler) momentumAcceptanceMatches(d, in event.Envelope) error {
	// Replay compares the ID and both instants the handler stamps (ADR 0030 §4).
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
