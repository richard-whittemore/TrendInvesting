package targetweight

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight/momentum"
)

// momentumLater remembers the last state built, the open session's bars
// and the latest accepted mark per instrument for one dry run. Only
// successful builds can support a later refusal (ADR 0030 §§1–2, 4).
type momentumLater struct {
	previous string
	bars     map[string]event.CompletedBarAdjustedPayload
	marks    map[string]momentumBuiltMark
}

// momentumBuiltMark keeps the input ID the handler discards alongside
// the mark and its schema version (ADR 0030 §§1–2).
type momentumBuiltMark struct {
	id      string
	version uint32
	mark    event.MarkRecordedPayload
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

// quietResult checks the handler's retained prices and close after Apply
// against the observations available on replay (ADR 0030 §§1, 4).
// Only a second bar in the same session and a stale mark can keep their
// unmarked errors here (ADR 0030 §§1–3, momentumRun.applyBar and applyMark).
// Keep this check last. Success updates the builder's bars or writes the
// mark and its input ID for the next refusal.
func (m *momentumRun) quietResult(r StateResult, later *momentumLater) bool {
	in := r.Input
	switch in.Type {
	case event.CompletedBarEventType:
		p, err := decodeInput[event.CompletedBarAdjustedPayload](in, event.CompletedBarAdjustedVersion)
		bar, ok := m.bars[p.InstrumentID]
		if err != nil || !ok {
			return false
		}
		if r.Err != nil {
			text, readable := refusalText(r.Err)
			return readable && reflect.DeepEqual(later.bars[p.InstrumentID], bar) &&
				bar.PeriodEnd.Equal(p.PeriodEnd) && bar.AdjustedBase == p.AdjustedBase && m.bases[p.InstrumentID] == p.AdjustedBase &&
				text == fmt.Sprintf("targetweight: a second bar for %s before its session closed", p.InstrumentID)
		}
		if _, built := later.bars[p.InstrumentID]; built || !reflect.DeepEqual(p, bar) {
			return false
		}
		later.bars[p.InstrumentID] = p
		return true
	case event.MarkRecordedEventType:
		p, err := decodeVersions[event.MarkRecordedPayload](in, event.MarkRecordedVersions())
		last, ok := m.marks[p.InstrumentID]
		if err != nil || !ok {
			return false
		}
		if r.Err != nil {
			built := later.marks[p.InstrumentID]
			text, readable := refusalText(r.Err)
			return readable && built.id != "" && built.id != in.ID && built.version == m.markAt[p.InstrumentID] &&
				reflect.DeepEqual(built.mark, last) && !p.AsOf.After(last.AsOf) &&
				text == fmt.Sprintf("targetweight: mark for %s as of %s does not follow the last, %s", p.InstrumentID, p.AsOf, last.AsOf)
		}
		if m.markAt[p.InstrumentID] != in.SchemaVersion || !reflect.DeepEqual(last, p) {
			return false
		}
		if built, ok := later.marks[p.InstrumentID]; ok && !p.AsOf.After(built.mark.AsOf) {
			return false
		}
		later.marks[p.InstrumentID] = momentumBuiltMark{id: in.ID, version: in.SchemaVersion, mark: p}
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
		if err != nil || decision {
			return false
		}
		// applySession consumed the handler's bars. Replay must have the
		// same set at this close (ADR 0030 §4). The IDs are validated unique.
		if len(p.InstrumentIDs) != len(later.bars) {
			return false
		}
		for _, id := range p.InstrumentIDs {
			if bar, ok := later.bars[id]; !ok || !bar.PeriodEnd.Equal(p.PeriodEnd) {
				return false
			}
		}
		clear(later.bars)
		return true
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

// refusalText reads the handler error's own reason (ADR 0030 §3,
// docs/manual/engine.md, "Apply error inspection"). A typed nil can
// supply text if its Error method handles a nil receiver. Empty text
// or a panic gives no reason. Never format the panic value.
func refusalText(err error) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			text, ok = "", false
		}
	}()
	text = err.Error()
	return text, text != ""
}
