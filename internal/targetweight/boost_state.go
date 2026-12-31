package targetweight

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// BoostState builds this handler's linked states after Apply (ADR 0030 §§1–2).
// Bind it to the same fresh Boost handler as WithAccountState on each replay.
func BoostState(h *Handler) func(StateResult) (event.AccountStatePayload, error) {
	var previous string
	var last event.StateStanding
	return func(r StateResult) (event.AccountStatePayload, error) {
		in := r.Input
		if in.Sequence > 2 {
			standing, err := h.boostLaterInput(r)
			if err != nil {
				return event.AccountStatePayload{}, err
			}
			if previous == "" {
				return event.AccountStatePayload{}, errors.New("cannot state a later Boost input without an opening state")
			}
			var report *event.StateReport
			switch {
			case in.Type == event.OrderRetiredEventType || in.Type == event.OrderLifecycleEventType && h.cfg.Mode == event.TradingModePaper:
				report, err = boostPlainReport(r)
				if err != nil {
					return event.AccountStatePayload{}, err
				}
			case in.Type == event.CompletedBarEventType, in.Type == event.SessionClosedEventType, in.Type == event.MarkRecordedEventType,
				in.Type == event.KillSwitchEventType, in.Type == event.CashMovementEventType:
				// A Flex transfer remains evidence for reconciliation. It replaces
				// no comparison book or pending cash entry (ADRs 0019 and 0030 §2).
			default:
				return event.AccountStatePayload{}, fmt.Errorf("unsupported later Boost input %s", in.Type)
			}
			standing.AcceptedApprovalID = last.AcceptedApprovalID
			state := event.AccountStatePayload{
				AccountID: h.cfg.AccountID, StrategyID: h.cfg.StrategyID, InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
				PreviousStateID: new(previous), Report: report, Standing: boostChanged(last, standing), Strategy: event.StateStrategy{Boost: h.boostState()},
				Orders: []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
				Sales: []event.StateSale{}, Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{},
			}
			previous, last = fmt.Sprintf("account-state:%d", in.Sequence), standing
			return state, nil
		}
		if in.Type == event.TargetsDecidedEventType {
			return event.AccountStatePayload{}, errors.New("cannot state the provenance of a recovered decision")
		}
		if h.cfg.StrategyID != event.TargetWeightStrategyBoost || in.Sequence != 2 || len(r.Decisions) != 0 {
			return event.AccountStatePayload{}, errors.New("unsupported Boost opening state")
		}
		if h.verdicts.Rejections() != len(h.verdicts.inARow) {
			return event.AccountStatePayload{}, errors.New("the Boost rejection count disagrees with its order history")
		}
		// The opening has no orders to support these references (ADR 0030 §§2, 4).
		if h.watch != nil || len(h.verdicts.undecided) != 0 || len(h.verdicts.inARow) != 0 {
			return event.AccountStatePayload{}, errors.New("a Boost opening cannot state order history without its orders")
		}
		standing, err := boostOpeningStanding(h.gate.StandingSnapshot(), h.gate.HasMarginReading())
		if err != nil {
			return event.AccountStatePayload{}, err
		}
		approval, err := h.boostOpeningApproval(r, standing)
		if err != nil {
			return event.AccountStatePayload{}, err
		}
		if r.ApprovalDisposition == "dry" || r.ApprovalDisposition == "accepted" {
			previous, last = "account-state:2", standing
		}
		// The writer sets the same reference on the opening after we return (ADR 0030 §2).
		if r.ApprovalDisposition == "accepted" {
			last.AcceptedApprovalID = new(in.ID)
		}
		return event.AccountStatePayload{
			Book:      boostOpeningBooks(in, approval),
			AccountID: h.cfg.AccountID, StrategyID: h.cfg.StrategyID, InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
			Standing: []event.StateStanding{standing}, Strategy: event.StateStrategy{Boost: h.boostState()},
			Orders: []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
			Sales: []event.StateSale{}, PendingCash: []event.StatePendingCash{},
		}, nil
	}
}

// boostOpeningApproval selects only an accepted owner's book for the comparison
// bases (ADR 0030 §2, ADR 0027 amended 2026-10-18). The gate has taken no
// snapshot. An earlier basis needs a committed group identity, and an
// incident needs sale evidence even when the owner supplies a new book.
func (h *Handler) boostOpeningApproval(r StateResult, standing event.StateStanding) (event.OperatorRunApprovedPayload, error) {
	in := r.Input
	var approval event.OperatorRunApprovedPayload
	// A usable start must belong to this run, down to the build (ADR 0030 §§1, 4).
	matchesRun := in.ConfigurationHash == h.hash && in.StrategyVersion == h.strategyVersion
	switch {
	case in.Type == event.CompletedBarEventType && r.ApprovalDisposition == "dry" && h.cfg.Mode == event.TradingModeDryRun && r.Err == nil:
		if !matchesRun {
			return approval, errors.New("dry bar does not match this Boost handler")
		}
		// Recovery checks keys at every depth before reading the log (ADR 0030 §4).
		if err := event.RefuseAmbiguousPayload(in.Type, in.Payload); err != nil {
			return approval, err
		}
	case in.Type == event.OperatorRunApprovedEventType && r.ApprovalDisposition == "required-approval-not-accepted" && r.Err != nil && !h.approved:
		// Never decode a refused approval, even to recover a single field,
		// but recovery checks its keys at every depth before reading the
		// log (ADR 0030 §4). The check reads keys only.
		if err := event.RefuseAmbiguousPayload(in.Type, in.Payload); err != nil {
			return approval, err
		}
	case in.Type == event.OperatorRunApprovedEventType && r.ApprovalDisposition == "accepted" && r.Err == nil && h.approved:
		// Only the engine records approvals (docs/manual/restart.md, "Resuming after a crash").
		if in.Source != "engine" {
			return approval, errors.New("accepted approval must come from the engine")
		}
		a, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
		if err != nil {
			return approval, err
		}
		if !matchesRun || a.AccountID != h.cfg.AccountID || a.Boost.Latched == nil || *a.Boost.Latched != h.latched {
			return approval, errors.New("accepted approval does not match this Boost handler")
		}
		approval = a
	default:
		return approval, errors.New("unsupported Boost opening input or disposition")
	}
	var missing []error
	// Only the exact approval this handler accepted can seed the books: its
	// ID, schema version and bytes. Any other accepted opening fails to
	// build, so nothing commits for input 2 (ADR 0030 §§1–2, 4).
	if r.ApprovalDisposition == "accepted" && (h.accepted.payloadHash == "" || h.accepted != (approvalIdentity{id: in.ID, schemaVersion: in.SchemaVersion, payloadHash: event.HashPayload(in.Payload)})) {
		missing = append(missing, errors.New("the accepted approval is not the one this Boost handler accepted"))
	}
	if h.approved && approval.StartingBook == nil {
		missing = append(missing, errors.New("the Boost comparison bases require the earlier group identity"))
	}
	missing = append(missing, startingBookRefusals(approval.StartingBook, "Boost")...)
	if standing.IncidentID != nil || approval.IncidentInForce != nil {
		missing = append(missing, errors.New("cannot state the Boost incident sale without its trigger evidence"))
	}
	return approval, errors.Join(missing...)
}

// startingBookRefusals lists why the owner's book cannot seed either
// comparison basis. The approval's own check already keeps positions
// strictly ascending and nonzero.
func startingBookRefusals(book *event.StartingBook, strategy string) []error {
	if book == nil {
		return nil
	}
	var missing []error
	// Both bases compare like currencies (ADR 0019, docs/manual/ibkr-adapter.md, "The book basis").
	if book.Currency != "USD" {
		missing = append(missing, errors.New("the "+strategy+" comparison books require starting cash in USD"))
	}
	// A finite amount can still be IBKR's unset marker or subnormal.
	// Keep explicit zero (docs/manual/ibkr-adapter.md, "The book basis",
	// adapter/ibkr/values.py, is_unset_figure).
	if cash := math.Abs(book.TotalCash); cash >= 1.7e308 || (cash != 0 && cash < 0x1p-1022) {
		missing = append(missing, errors.New("cannot build "+strategy+" comparison books from unreadable starting cash"))
	}
	return missing
}

// boostOpeningBooks preserves raw whole shares and the owner's exact cutoff.
// Neither comparison is a gate snapshot (ADR 0030 §2).
func boostOpeningBooks(in event.Envelope, approval event.OperatorRunApprovedPayload) []event.StateBook {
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

// boostLaterInput checks the run and the completed Apply before projecting
// state. Empty replacements cannot stand for missing history (ADR 0030 §§1–4).
func (h *Handler) boostLaterInput(r StateResult) (event.StateStanding, error) {
	in := r.Input
	if h.cfg.StrategyID != event.TargetWeightStrategyBoost || in.ConfigurationHash != h.hash || in.StrategyVersion != h.strategyVersion {
		return event.StateStanding{}, fmt.Errorf("%s does not match this Boost handler", in.Type)
	}
	if err := event.RefuseAmbiguousPayload(in.Type, in.Payload); err != nil {
		return event.StateStanding{}, err
	}
	switch {
	case in.Type == event.TargetsDecidedEventType:
		return event.StateStanding{}, errors.New("cannot state the provenance of a recovered decision")
	case h.verdicts.Rejections() != len(h.verdicts.inARow):
		return event.StateStanding{}, errors.New("the Boost rejection count disagrees with its order history")
	case len(h.released) != 0:
		return event.StateStanding{}, errors.New("cannot state released Boost orders")
	case len(h.working) != 0:
		return event.StateStanding{}, errors.New("cannot state working Boost orders")
	case len(h.retired) != 0:
		return event.StateStanding{}, errors.New("cannot state retired Boost orders")
	case len(h.cleared) != 0:
		return event.StateStanding{}, errors.New("cannot state cleared Boost orders")
	case len(h.named) != 0:
		return event.StateStanding{}, errors.New("cannot state named Boost orders")
	case h.watch != nil:
		return event.StateStanding{}, errors.New("cannot state a watched Boost order")
	case len(h.verdicts.undecided) != 0:
		return event.StateStanding{}, errors.New("cannot state undecided Boost orders")
	case len(h.verdicts.inARow) != 0:
		return event.StateStanding{}, errors.New("cannot state rejected Boost orders")
	}
	standing, err := boostLaterStanding(h.gate.StandingSnapshot(), h.gate.HasMarginReading())
	if err != nil {
		return event.StateStanding{}, err
	}
	// Failed target construction can discard every emission after the
	// close has consumed its bar. It cannot certify a quiet session (ADR 0030 §1).
	if in.Type == event.SessionClosedEventType && r.Err != nil && h.counted {
		return event.StateStanding{}, errors.New("cannot state a Boost session that failed after advancing")
	}
	if len(r.Decisions) != 0 && !event.RecordsRefusal(in.Type) {
		return event.StateStanding{}, fmt.Errorf("cannot state Boost decisions for %s", in.Type)
	}
	return standing, nil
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

// boostPlainReport credits only the refusal (ADR 0030 §§2–3). There are
// no releases, so any venue report necessarily names all earlier releases
// (ADR 0026 point 2, Boost, clarified 2026-12-16). A retirement names none.
func boostPlainReport(r StateResult) (*event.StateReport, error) {
	in := r.Input
	if r.Err == nil || len(r.Decisions) != 1 {
		return nil, fmt.Errorf("%s requires one refusal mark", in.Type)
	}
	mark := r.Decisions[0]
	// The recorder stamps causation after construction. Check the payload
	// against that same input now, leaving the original decision untouched.
	mark.CausationID = in.ID
	reason, err := event.RefusalMarkReason(in, mark)
	if mark.Type != event.InputRefusedEventType || mark.SchemaVersion != event.InputRefusedSchemaVersion || mark.ID != "input-refused:"+in.ID ||
		mark.Source != source || !mark.EventTime.Equal(in.EventTime) || !mark.RecordedAt.Equal(in.RecordedAt) ||
		mark.ConfigurationHash != in.ConfigurationHash || mark.StrategyVersion != in.StrategyVersion || err != nil || reason != r.Err.Error() {
		return nil, fmt.Errorf("%s refusal mark does not match the handler result", in.Type)
	}
	_, venue := event.VenueReportNames(in, func(string) bool { return false })
	return &event.StateReport{Outcome: "refused", RefusalDecisionID: &mark.ID, ClientOrderIDs: []string{}, PossibleVenueOrderIDs: []string{}, AllEarlierReleases: venue}, nil
}
