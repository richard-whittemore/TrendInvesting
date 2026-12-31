package targetweight

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

var (
	errUnsupportedOpening = errors.New("the Momentum opening builder cannot state this input")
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
			h.momentumStateBook,
		} {
			if err := write(r, &p); err != nil {
				return event.AccountStatePayload{}, err
			}
		}
		return p, nil
	}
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
