package targetweight

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight/momentum"
)

// Only successful builds advance the link. The handler keeps mark times
// but not the input IDs needed to distinguish a new request (ADR 0030 §§1–2).
type momentumLater struct {
	previous string
	markIDs  map[string]string
}

// These inputs change no keyed account facts. Refuse any history that
// would make empty replacements misleading (ADR 0030 §§1–4).
func (h *Handler) momentumLaterState(r StateResult, later *momentumLater) (event.AccountStatePayload, error) {
	in, m := r.Input, h.momentum
	var empty event.AccountStatePayload
	if m == nil || h.cfg.StrategyID != event.TargetWeightStrategyMomentum || in.ConfigurationHash != h.hash || in.StrategyVersion != h.strategyVersion {
		return empty, fmt.Errorf("%s does not match this Momentum handler", in.Type)
	}
	if err := event.RefuseAmbiguousPayload(in.Type, in.Payload); err != nil {
		return empty, err
	}
	if later.previous == "" || h.cfg.Mode != event.TradingModeDryRun || h.approved || h.awaiting || m.accepted != (acceptedApproval{}) ||
		r.ApprovalDisposition != "" || r.evidence != nil && len(r.evidence.by) != 0 {
		return empty, errors.New("later Momentum state requires a dry calendar opening without approval")
	}
	// Working omits ended orders. Even a synthetic end leaves a release (ADR 0030 §2).
	if !reflect.DeepEqual(m.orders, event.NewOrderReports()) || m.rebalance != nil || m.carried != nil || m.pending != nil || m.snapshot != nil ||
		m.universe != nil || len(m.histories) != 0 || len(m.retracted) != 0 || len(m.unavailable) != 0 || len(m.sellFills) != 0 {
		return empty, errors.New("cannot state Momentum order, rebalance or observation history")
	}
	// No allowed input touches the gate. PendingSells reads only one instrument,
	// so require the entire Normal gate, including its independent sell ledger,
	// book, readings and switch evidence, to match a fresh one (ADR 0030 §2).
	clean, err := NewGate(h.cfg)
	if err != nil || !reflect.DeepEqual(h.gate, clean) {
		return empty, errors.New("cannot state Momentum gate history")
	}
	var report *event.StateReport
	switch {
	case in.Type == event.OrderLifecycleEventType || in.Type == event.OrderRetiredEventType:
		if report, err = momentumPlainReport(r); err != nil {
			return empty, err
		}
	case len(r.Decisions) != 0:
		return empty, errors.New("cannot state Momentum decisions")
	case !m.quietResult(r, later):
		return empty, fmt.Errorf("input %s at sequence %d: %w", in.Type, in.Sequence, errUnsupportedOpening)
	}
	return event.AccountStatePayload{
		Report:    report,
		AccountID: h.cfg.AccountID, StrategyID: h.cfg.StrategyID, InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		PreviousStateID: new(later.previous),
		Orders:          []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
		Standing: []event.StateStanding{}, Sales: []event.StateSale{}, Releases: []event.StateRelease{},
		CashAccount: []event.StateCashAccount{}, Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{},
		Strategy: event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}},
	}, nil
}

// quietResult checks the handler's retained prices and close after Apply.
// Only a second bar in the same session and a stale mark can keep their
// unmarked errors here (ADR 0030 §§1–3, momentumRun.applyBar and applyMark).
func (m *momentumRun) quietResult(r StateResult, later *momentumLater) bool {
	in := r.Input
	switch in.Type {
	case event.CompletedBarEventType:
		p, err := decodeInput[event.CompletedBarAdjustedPayload](in, event.CompletedBarAdjustedVersion)
		bar, ok := m.bars[p.InstrumentID]
		if r.Err == nil {
			return err == nil && ok && reflect.DeepEqual(p, bar)
		}
		return err == nil && ok && bar.PeriodEnd.Equal(p.PeriodEnd) && m.bases[p.InstrumentID] == p.AdjustedBase &&
			r.Err.Error() == fmt.Sprintf("targetweight: a second bar for %s before its session closed", p.InstrumentID)
	case event.MarkRecordedEventType:
		p, err := decodeVersions[event.MarkRecordedPayload](in, event.MarkRecordedVersions())
		last, ok := m.marks[p.InstrumentID]
		if r.Err != nil {
			id := later.markIDs[p.InstrumentID]
			return err == nil && ok && id != "" && id != in.ID && !p.AsOf.After(last.AsOf) &&
				r.Err.Error() == fmt.Sprintf("targetweight: mark for %s as of %s does not follow the last, %s", p.InstrumentID, p.AsOf, last.AsOf)
		}
		if err != nil || !ok || m.markAt[p.InstrumentID] != in.SchemaVersion || !reflect.DeepEqual(last, p) {
			return false
		}
		later.markIDs[p.InstrumentID] = in.ID
		return true
	default:
		// A decision before DecideFrom emits nothing. A missed or pending
		// decision emits on the next close (ADR 0026 point 1, momentumRun.applySession).
		p, err := decodeInput[event.SessionClosedPayload](in, event.SessionClosedSchemaVersion)
		at, found := slices.BinarySearch(m.calendar, m.last)
		if r.Err != nil || err != nil || !p.PeriodEnd.Equal(m.lastEnd) || !found || at+1 >= len(m.calendar) {
			return false
		}
		decision, err := momentum.IsDecisionSession(m.last, m.calendar[at+1])
		return err == nil && !decision
	}
}

// momentumPlainReport credits only the handler's own refusal mark
// (ADR 0030 §§2–3). The caller's history checks leave no release, so a
// lifecycle report necessarily names all earlier releases and a
// retirement names none (ADR 0030 §2, report: possible venue naming).
func momentumPlainReport(r StateResult) (*event.StateReport, error) {
	in := r.Input
	if r.Err == nil || len(r.Decisions) != 1 {
		return nil, fmt.Errorf("%s requires one refusal mark", in.Type)
	}
	text, ok := refusalText(r.Err)
	if !ok {
		return nil, fmt.Errorf("%s refusal mark cannot be checked: the handler error gives no readable reason", in.Type)
	}
	mark := r.Decisions[0]
	// The recorder stamps causation after construction. Check the payload
	// against that same input on a copy, leaving the decision untouched.
	mark.CausationID = in.ID
	reason, err := event.RefusalMarkReason(in, mark)
	if mark.Type != event.InputRefusedEventType || mark.SchemaVersion != event.InputRefusedSchemaVersion || mark.ID != "input-refused:"+in.ID ||
		mark.Source != source || !mark.EventTime.Equal(in.EventTime) || !mark.RecordedAt.Equal(in.RecordedAt) ||
		mark.ConfigurationHash != in.ConfigurationHash || mark.StrategyVersion != in.StrategyVersion || err != nil || reason != text {
		return nil, fmt.Errorf("%s refusal mark does not match the handler result", in.Type)
	}
	_, venue := event.VenueReportNames(in, func(string) bool { return false })
	return &event.StateReport{Outcome: "refused", RefusalDecisionID: &mark.ID, ClientOrderIDs: []string{}, PossibleVenueOrderIDs: []string{}, AllEarlierReleases: venue}, nil
}

// refusalText reads an error's own text as the recorder's guarded
// inspection does, before anything else reads it. A typed nil or an
// Error that panics gives no reason, and neither does empty text, so
// nothing is credited (ADR 0030 §3; docs/manual/engine.md, "Apply error
// inspection"). The panic value is never formatted.
func refusalText(err error) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			text, ok = "", false
		}
	}()
	text = err.Error()
	return text, text != ""
}
