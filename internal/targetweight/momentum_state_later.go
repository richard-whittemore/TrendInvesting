package targetweight

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight/momentum"
)

// momentumLater remembers one run's verified paper approval, last state
// and standing, open session's bars, latest accepted mark per instrument
// and, in order, each switch and Flex transfer it stated. Only
// successful builds can support a later refusal (ADR 0030 §§1–2, 4).
// A resumed builder rebuilds all of it from the log (ADR 0030 §4).
type momentumLater struct {
	previous string
	standing event.StateStanding
	accepted acceptedApproval
	bars     map[string]event.CompletedBarAdjustedPayload
	marks    map[string]momentumBuiltMark
	gateIn   []momentumGateInput
}

// momentumGateInput is a switch or Flex transfer the builder verified.
// Exactly one payload is set (ADR 0030 §2).
type momentumGateInput struct {
	id   string
	kill *event.KillSwitchPayload
	cash *event.CashMovementPayload
}

// replay applies the stated inputs to a fresh gate through the handler's
// own mutators, then this candidate if it is set (ADR 0030 §2).
func (l *momentumLater) replay(cfg event.TargetWeightConfigurationPayload, next *momentumGateInput) (*risklimit.Gate, error) {
	g, err := NewGate(cfg)
	inputs := l.gateIn
	if next != nil {
		inputs = append(slices.Clip(inputs), *next)
	}
	// Stop at the first error, which only a candidate can give.
	for i := 0; err == nil && i < len(inputs); i++ {
		if in := inputs[i]; in.kill != nil {
			err = g.SetKillSwitch(in.id, *in.kill)
		} else {
			err = g.ObserveCashMovement(in.id, *in.cash)
		}
	}
	return g, err
}

// momentumBuiltMark keeps the input ID the handler discards alongside
// the mark and its schema version (ADR 0030 §§1–2).
type momentumBuiltMark struct {
	id      string
	version uint32
	mark    event.MarkRecordedPayload
}

// momentumLaterState builds a later state for a dry or approved paper run. Every
// replacement is empty except the standing after an applied disengaging
// switch, and the handler's gate must equal a fresh gate with the stated
// switches and Flex transfers replayed. Refuse any history that would make
// those replacements misleading (ADR 0030 §§1–4).
func (h *Handler) momentumLaterState(r StateResult, later *momentumLater) (event.AccountStatePayload, error) {
	in, m := r.Input, h.momentum
	var empty event.AccountStatePayload
	if m == nil || h.cfg.StrategyID != event.TargetWeightStrategyMomentum || in.ConfigurationHash != h.hash || in.StrategyVersion != h.strategyVersion {
		return empty, fmt.Errorf("%s does not match this Momentum handler", in.Type)
	}
	if err := event.RefuseAmbiguousPayload(in.Type, in.Payload); err != nil {
		return empty, err
	}
	// Only the opening can supply the approval link. The handler must
	// still hold the same approval on every later input (ADR 0030 §2).
	id := later.standing.AcceptedApprovalID
	dry := id == nil && h.cfg.Mode == event.TradingModeDryRun && !h.approved && !h.awaiting && m.accepted == (acceptedApproval{})
	accepted, ok := m.acceptedApproval()
	paper := id != nil && h.cfg.Mode == event.TradingModePaper && h.approved && h.awaiting &&
		ok && accepted.id == *id && accepted == later.accepted
	if later.previous == "" || (!dry && !paper) ||
		r.ApprovalDisposition != "" || r.evidence != nil && len(r.evidence.by) != 0 {
		return empty, errors.New("later Momentum state requires a matching dry calendar or approved paper opening")
	}
	// Bars and session closes require the dry opening's calendar (ADR 0030 §2).
	if paper && (in.Type == event.CompletedBarEventType || in.Type == event.SessionClosedEventType) {
		return empty, fmt.Errorf("input %s at sequence %d: %w", in.Type, in.Sequence, errUnsupportedOpening)
	}
	// Replay of a paper opening cannot reproduce even a partial session
	// applied outside the writer (ADR 0030 §§2, 4).
	if paper && (h.started || len(m.calendar) != 0 || len(m.bars) != 0 || len(m.bases) != 0 ||
		m.last != "" || !m.lastEnd.IsZero() || len(m.adjusted) != 0 || len(m.raw) != 0 || len(m.barred) != 0) {
		return empty, errors.New("cannot state Momentum paper session history")
	}
	// Working omits ended orders. Even a synthetic end leaves a release (ADR 0030 §2).
	if !reflect.DeepEqual(m.orders, event.NewOrderReports()) || m.rebalance != nil || m.carried != nil || m.pending != nil || m.snapshot != nil ||
		m.universe != nil || len(m.histories) != 0 || len(m.retracted) != 0 || len(m.unavailable) != 0 || len(m.sellFills) != 0 {
		return empty, errors.New("cannot state Momentum order, rebalance or observation history")
	}
	// Only a stated switch or Flex transfer may touch the gate. PendingSells
	// reads only one instrument, so require the entire gate, including its
	// independent sell ledger, book, readings and switch evidence, to match
	// a fresh one with just those inputs replayed in order (ADR 0030 §2).
	next, err := h.momentumGateCandidate(r, later)
	if err != nil {
		return empty, err
	}
	replayed, err := later.replay(h.cfg, next)
	var standing event.StateStanding
	if err == nil {
		standing, err = momentumLaterStanding(replayed.StandingSnapshot(), replayed.HasMarginReading())
	}
	if err != nil || !reflect.DeepEqual(h.gate, replayed) {
		return empty, errors.New("cannot state Momentum gate history")
	}
	var report *event.StateReport
	switch {
	case in.Type == event.KillSwitchEventType || in.Type == event.CashMovementEventType:
		// Checked by momentumGateCandidate and the replay above.
	case in.Type == event.OrderLifecycleEventType || in.Type == event.OrderRetiredEventType:
		// The mark alone cannot prove which handler refused which bytes.
		// Retirements leave no such evidence, so they stop a paper run (ADR 0030 §§1–3).
		if paper && !r.evidence.provesReport(h, in, true) {
			return empty, fmt.Errorf("%s: cannot prove the Momentum paper refusal for this handler and input", in.Type)
		}
		if report, err = momentumPlainReport(r); err != nil {
			return empty, err
		}
	case len(r.Decisions) != 0:
		return empty, errors.New("cannot state Momentum decisions")
	case !m.quietResult(r, later):
		return empty, fmt.Errorf("input %s at sequence %d: %w", in.Type, in.Sequence, errUnsupportedOpening)
	}
	standing.AcceptedApprovalID = id
	replacement := boostChanged(later.standing, standing)
	// Every check passed: keep the applied input and this standing (ADR 0030 §2).
	if next != nil {
		later.gateIn = append(later.gateIn, *next)
	}
	later.standing = standing
	return event.AccountStatePayload{
		Report:    report,
		AccountID: h.cfg.AccountID, StrategyID: h.cfg.StrategyID, InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		PreviousStateID: new(later.previous),
		Orders:          []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
		Standing: replacement, Sales: []event.StateSale{}, Releases: []event.StateRelease{},
		CashAccount: []event.StateCashAccount{}, Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{},
		Strategy: event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}},
	}, nil
}

// The handler wraps switch errors and formats stale marks without a
// cause. Both types store the text the recorder reads again (ADR 0030 §3).
var (
	storedErrorType = reflect.TypeOf(fmt.Errorf("%w", errors.New("")))
	markErrorType   = reflect.TypeOf(errors.New(""))
)

// momentumGateCandidate checks a switch or Flex transfer and returns it
// when the handler applied it. A switch must be the operator tool's own
// record, as the engine delivers it from the inbox (internal/operator,
// Record.Envelope): the same payload bytes and no provenance links. A stale or foreign switch keeps its unmarked handler
// error, which must be the one the replayed gate gives for the same input,
// and changes nothing; that error must store its text, so the text checked
// is the one the recorder keeps. An engaging switch is refused, even one
// the handler refused as stale or foreign: a later state cannot state an
// engaged switch (ADR 0030 §2). A Flex transfer must carry the identity
// the engine's Flex ledger gives it, which names one transaction by one
// envelope ID, and be written exactly (ADR 0030 §§2–3, ADR 0019).
func (h *Handler) momentumGateCandidate(r StateResult, later *momentumLater) (*momentumGateInput, error) {
	in := r.Input
	switch in.Type {
	case event.KillSwitchEventType:
		p, err := decodeInput[event.KillSwitchPayload](in, event.KillSwitchSchemaVersion)
		if err != nil {
			return nil, err
		}
		// A switch records no decisions, so any would be unexplained.
		if p.Engaged || len(r.Decisions) != 0 {
			return nil, errors.New("cannot state an engaged Momentum switch or its decisions")
		}
		rec, err := operator.KillSwitch(p)
		// The tool writes exactly its payload and no provenance links, and its
		// inbox refuses any other bytes (internal/operator, Decode).
		if err != nil || in.Source != operator.Source || in.ID != rec.ID || !in.EventTime.Equal(rec.At) || !in.RecordedAt.Equal(rec.At) ||
			!bytes.Equal(in.Payload, rec.Payload) || in.CausationID != "" || in.CorrelationID != "" {
			return nil, fmt.Errorf("cannot state Momentum switch %s: it is not the operator tool's record of its payload", in.ID)
		}
		// The replay's exact gate match also proves the account (risklimit.Gate.SetKillSwitch).
		next := &momentumGateInput{id: in.ID, kill: &p}
		if r.Err == nil {
			return next, nil
		}
		// The same input on the replayed gate must fail with the same reason.
		_, replayErr := later.replay(h.cfg, next)
		text, readable := refusalText(r.Err)
		if replayErr == nil || !readable || reflect.TypeOf(r.Err) != storedErrorType ||
			text != fmt.Sprintf("targetweight: %s %s: %v", in.Type, in.ID, replayErr) {
			return nil, errors.New("the Momentum switch refusal does not match the replayed gate")
		}
		return nil, nil
	case event.CashMovementEventType:
		p, err := decodeInput[event.CashMovementPayload](in, event.CashMovementTransferVersion)
		if err != nil {
			return nil, err
		}
		if r.Err != nil || len(r.Decisions) != 0 {
			return nil, errors.New("cannot state a refused Momentum cash movement")
		}
		// The gate knows a transfer by its envelope ID alone, so one Flex
		// transaction under two IDs would be counted twice. The Flex
		// ledger's identity ties each ID to one transaction (ADR 0019).
		if err := event.CheckFlexTransfer(in, p); err != nil {
			return nil, fmt.Errorf("cannot state Momentum cash movement %s: %w", in.ID, err)
		}
		// Replay skips the Flex decoder, which checks each figure as written.
		// momentumLaterState refused duplicate keys before this check.
		var stated map[string]json.RawMessage
		if err := json.Unmarshal(in.Payload, &stated); err != nil {
			return nil, err
		}
		for _, field := range []struct {
			name  string
			value float64
		}{{"amount", p.Amount}, {"equity_before", p.EquityBefore}} {
			if err := event.CheckStatedDecimal(stated[field.name], field.value); err != nil {
				return nil, fmt.Errorf("cannot state a Momentum cash movement: its %s %w", field.name, err)
			}
		}
		return &momentumGateInput{id: in.ID, cash: &p}, nil
	}
	return nil, nil
}

// momentumLaterStanding permits evidence of a disengaged switch on an
// otherwise fresh gate and names it by its input ID. The opening
// projection still refuses an engaged switch (ADR 0030 §2).
func momentumLaterStanding(g risklimit.StandingSnapshot, hasMarginReading bool) (event.StateStanding, error) {
	var switchID *string
	if g.LastKillSet && g.LastKill != "" && !g.LastKillAt.IsZero() {
		switchID = new(g.LastKill)
		g.LastKillSet, g.LastKill, g.LastKillAt = false, "", time.Time{}
	}
	standing, err := projectMomentumOpeningStanding(g, hasMarginReading, false, nil)
	standing.KillSwitchInputID = switchID
	return standing, err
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
			if reflect.TypeOf(r.Err) != markErrorType {
				return false
			}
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
