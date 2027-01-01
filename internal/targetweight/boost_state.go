package targetweight

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// boostStateFrame carries what the assembly has already checked to each
// section writer (ADR 0030 §2).
type boostStateFrame struct {
	opening  bool
	standing event.StateStanding              // the standing this input states
	last     event.StateStanding              // the previous state's standing (later inputs only)
	approval event.OperatorRunApprovedPayload // opening only
	report   *event.StateReport               // later inputs only
}

// BoostState builds this handler's linked states after Apply (ADR 0030 §§1–2).
// Bind it to the same fresh Boost handler as WithAccountState on each replay.
func BoostState(h *Handler) func(StateResult) (event.AccountStatePayload, error) {
	return boostStateWith(h, newBoostBook(h))
}

// boostStateWith is BoostState with its run-local book memory b, which a
// test can read back (ADR 0030 §2).
func boostStateWith(h *Handler, b *boostBook) func(StateResult) (event.AccountStatePayload, error) {
	var previous string
	var last event.StateStanding
	orders := boostOrders{h: h}
	writeSections := func(r StateResult, f boostStateFrame) (event.AccountStatePayload, error) {
		staged := orders
		writers := [...]func(StateResult, boostStateFrame, *event.AccountStatePayload) error{
			h.boostStateStanding,
			staged.write,
			h.boostStateFills,
			h.boostStateSale,
			b.write,
			// After the book, so its diagnostics come first (ADR 0030 §2).
			staged.observe,
		}
		in := r.Input
		p := event.AccountStatePayload{
			AccountID: h.cfg.AccountID, StrategyID: h.cfg.StrategyID, InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		}
		if !f.opening {
			p.PreviousStateID = new(previous)
		}
		var err error
		for i := 0; i < len(writers) && err == nil; i++ {
			err = writers[i](r, f, &p)
		}
		// Only a complete state can link to the next input (ADR 0030 §§1–2).
		var state event.AccountStatePayload
		if err == nil {
			state = p
			orders = staged
		}
		return state, err
	}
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
			case in.Type == event.RebalanceClearedEventType,
				in.Type == event.OrderLifecycleEventType && h.cfg.Mode == event.TradingModePaper && len(orders.entries) != 0:
				// The order writer checks these reports against stated releases (ADR 0030 §2).
			case in.Type == event.OrderLifecycleEventType && h.cfg.Mode == event.TradingModePaper && r.Err == nil && len(r.Decisions) == 0:
				return event.AccountStatePayload{}, errors.New("cannot state an applied Boost order status (ADR 0030 §2)")
			case in.Type == event.OrderRetiredEventType || in.Type == event.OrderLifecycleEventType && h.cfg.Mode == event.TradingModePaper:
				report, err = h.boostPlainReport(r)
				if err != nil {
					return event.AccountStatePayload{}, err
				}
			case in.Type == event.CompletedBarEventType, in.Type == event.SessionClosedEventType, in.Type == event.MarkRecordedEventType,
				in.Type == event.KillSwitchEventType, in.Type == event.CashMovementEventType, in.Type == event.AccountSnapshotEventType,
				in.Type == event.ReconciliationEventType:
				// A Flex transfer remains evidence for reconciliation. It replaces
				// no comparison book or pending cash entry (ADRs 0019 and 0030 §2).
				// The book writer states or refuses a snapshot (boostBook.write).
			default:
				return event.AccountStatePayload{}, fmt.Errorf("unsupported later Boost input %s", in.Type)
			}
			standing.AcceptedApprovalID = last.AcceptedApprovalID
			p, err := writeSections(r, boostStateFrame{standing: standing, last: last, report: report})
			if err == nil {
				previous, last = fmt.Sprintf("account-state:%d", in.Sequence), standing
			}
			return p, err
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
		p, err := writeSections(r, boostStateFrame{opening: true, standing: standing, approval: approval})
		if err == nil && (r.ApprovalDisposition == "dry" || r.ApprovalDisposition == "accepted") {
			previous, last = "account-state:2", standing
			// stateWriter.Apply sets the same reference on the opening standing after we return (ADR 0030 §2).
			if r.ApprovalDisposition == "accepted" {
				last.AcceptedApprovalID = new(in.ID)
			}
		}
		return p, err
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
	// The first record states the whole starting position after its input
	// (ADR 0030 §2), so only an approval this builder's own handler accepted
	// in the writer's call for this input can seed it. A nil error, another
	// handler's acceptance or an earlier call's is no evidence (ADR 0030 §1).
	if r.ApprovalDisposition == "accepted" && !r.evidence.only(h) {
		missing = append(missing, errors.New("this Boost handler did not accept this approval in this Apply"))
	}
	// Only the exact approval this handler accepted can seed the books: its
	// ID, schema version, bytes, source, strategy version, configuration,
	// sequence and times.
	// Any other accepted opening fails to build, so nothing commits for
	// input 2 (ADR 0030 §§1–2, 4).
	if r.ApprovalDisposition == "accepted" && h.accepted != acceptedIdentity(in) {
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
	// Fail closed before either comparison copies a rewritten instrument ID
	// (ADR 0030 §1, ADR 0015). JSON decoding replaces invalid UTF-8 and
	// unpaired surrogates with U+FFFD, indistinguishable from a literal one.
	for _, position := range book.Positions {
		if id := position.InstrumentID; !utf8.ValidString(id) || strings.ContainsRune(id, utf8.RuneError) {
			missing = append(missing, errors.New("cannot build "+strategy+" comparison books from an unreadable starting instrument"))
			break
		}
	}
	return missing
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
	case len(h.retired) != 0:
		return event.StateStanding{}, errors.New("cannot state retired Boost orders")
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
	return standing, nil
}

// boostPlainReport credits only the refusal (ADR 0030 §§2–3). A venue
// report here precedes every release, so it names all earlier releases
// (ADR 0026 point 2, Boost, clarified 2026-12-16). A retirement names none.
func (h *Handler) boostPlainReport(r StateResult) (*event.StateReport, error) {
	report, err := h.boostRefusal(r)
	if err != nil {
		return nil, err
	}
	_, report.AllEarlierReleases = event.VenueReportNames(r.Input, func(string) bool { return false })
	return report, nil
}

// boostRefusal checks the sole mark and binds a refused lifecycle or
// clearance to this handler's call before attributing any possible venue
// naming, even before the first release (ADR 0030 §§1–3).
func (h *Handler) boostRefusal(r StateResult) (*event.StateReport, error) {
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
	if (in.Type == event.OrderLifecycleEventType || in.Type == event.RebalanceClearedEventType) && !r.evidence.provesReport(h, in, true) {
		return nil, errors.New("refused Boost input evidence disagrees with stated history")
	}
	return &event.StateReport{Outcome: "refused", RefusalDecisionID: &mark.ID, ClientOrderIDs: []string{}, PossibleVenueOrderIDs: []string{}}, nil
}
