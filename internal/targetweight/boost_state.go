package targetweight

import (
	"errors"
	"math"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// BoostState builds this handler's opening state after Apply (ADR 0030 §§1–2).
// Bind it to the same fresh Boost handler as WithAccountState on each replay.
func BoostState(h *Handler) func(StateResult) (event.AccountStatePayload, error) {
	return func(r StateResult) (event.AccountStatePayload, error) {
		in := r.Input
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
