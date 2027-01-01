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
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// boostOrders retains only stated evidence in release order (ADR 0030 §§1–2).
// A staged copy shares immutable entries. Replace the slice before editing it.
type boostOrders struct {
	h        *Handler
	bar      *event.CompletedBarAdjustedPayload
	snapshot *boostBasis
	entries  []boostOrder
}

type boostOrder struct {
	target    event.TargetsDecidedPayload
	planID    string
	plan      event.OrderPlannedPayload
	release   event.OrderReleasedPayload
	synthetic *event.LimitOrderLifecyclePayload
	state     event.StateOrder
}

func (l *boostOrders) write(r StateResult, f boostStateFrame, p *event.AccountStatePayload) error {
	p.Report = f.report
	p.Orders = []event.StateOrder{}
	p.WorkingSells = []event.StateWorkingSell{}
	in := r.Input
	// Only earlier groups can advance. Neither stage is a venue
	// acknowledgement, including for a synthetically ended order (ADR 0030 §2).
	for i, e := range l.entries {
		if in.Type == event.AccountSnapshotEventType && e.state.Side == event.OrderSideSell && e.state.End == nil {
			return errors.New("cannot change a stated Boost sell reservation until slice 1b-3c")
		}
		if e.state.Delivery == "committed" {
			if len(p.Orders) == 0 {
				l.entries = slices.Clone(l.entries)
			}
			e.state.Delivery, e.state.ReleasingInputID = "released", new(in.ID)
			l.entries[i] = e
			p.Orders = append(p.Orders, e.state)
		}
	}
	// A deciding close always emits at least a target, even when
	// withheld (ADR 0026 points 1–2). Losing the entire group cannot
	// turn that close into a quiet one.
	deciding := in.Type == event.SessionClosedEventType && r.Err == nil && l.h.counted &&
		!l.h.lastPeriod.Before(l.h.decideFrom) && l.h.lastPeriod.After(l.h.quietUntil)
	if deciding || len(r.Decisions) > 0 && !event.RecordsRefusal(in.Type) {
		if in.Type != event.SessionClosedEventType {
			return fmt.Errorf("cannot state Boost decisions for %s", in.Type)
		}
		o, err := l.readRelease(r)
		if err != nil {
			return fmt.Errorf("cannot state Boost decisions for %s: %w", in.Type, err)
		}
		l.entries = append(slices.Clip(l.entries), o)
		p.Orders = append(p.Orders, o.state)
		if o.release.Side == event.OrderSideSell {
			p.WorkingSells = []event.StateWorkingSell{{InstrumentID: o.release.InstrumentID, Quantity: new(o.release.Quantity),
				QuantityScale: o.release.QuantityScale, ListingIDs: []string{}, ClientOrderIDs: []string{o.release.ClientOrderID},
				SnapshotID: new(l.snapshot.in.ID)}}
		}
	}
	if r.Err == nil {
		switch in.Type {
		case event.CompletedBarEventType:
			bar, err := decodeInput[event.CompletedBarAdjustedPayload](in, event.CompletedBarAdjustedVersion)
			if err != nil {
				return err
			}
			l.bar = &bar
		case event.SessionClosedEventType:
			l.bar = nil
		case event.AccountSnapshotEventType:
			// The book section refuses a foreign or unreadable snapshot in
			// this same build (ADR 0025 point 3). Keep no valuation for it.
			l.snapshot = nil
			if in.Source == l.h.cfg.Adapter {
				if basis, err := readBoostBasis(in); err == nil {
					l.snapshot = &basis
				}
			}
		}
	}
	if len(l.entries) > 0 && !deciding {
		if err := l.checkSnapshot(time.Time{}); err != nil {
			return err
		}
	}
	return l.check()
}

// checkSnapshot ties the valuation to the accepted input and gate book.
// Only a new release needs a particular cutoff (ADR 0030 §2).
func (l *boostOrders) checkSnapshot(at time.Time) error {
	if l.snapshot == nil || !at.IsZero() && !l.snapshot.p.AsOf.Equal(at) || !reflect.DeepEqual(l.h.snapshot, &l.snapshot.p.AccountPositionsSnapshotPayload) {
		return errors.New("accepted snapshot disagrees with the close or handler valuation (holdings and net liquidation)")
	}
	g, ok := l.h.gate.BookSnapshot()
	if !ok || g.AnchorID != l.snapshot.in.ID || g.QuantityScale != l.snapshot.p.QuantityScale {
		return errors.New("snapshot anchor or scale disagrees with gate")
	}
	return nil
}

// readRelease binds the only ordinary Boost decision sequence to the close,
// stated valuation and handler's target (ADR 0026 points 1–4, ADR 0030 §2).
func (l *boostOrders) readRelease(r StateResult) (boostOrder, error) {
	h, in, d := l.h, r.Input, r.Decisions
	var entry boostOrder
	closeInput, err := decodeInput[event.SessionClosedPayload](in, event.SessionClosedSchemaVersion)
	if err != nil {
		return entry, err
	}
	at, id := closeInput.PeriodEnd, h.cfg.Boost.InstrumentID
	if in.Source != "marketdata" || r.Err != nil || !h.counted || !at.Equal(h.lastPeriod) || !slices.Contains(closeInput.InstrumentIDs, id) ||
		l.bar == nil || l.bar.InstrumentID != id || !l.bar.PeriodEnd.Equal(at) {
		return entry, errors.New("session does not match the counted close and stated bar")
	}
	want := 3
	noVenue := ""
	if h.cfg.Mode == event.TradingModeDryRun {
		want = 4
		noVenue = event.TradingModeDryRun
	}
	if len(d) != want && noVenue != "" {
		return entry, errors.New("expected a synthetic end after the dry release")
	}
	if len(d) != want {
		return entry, errors.New("expected one target, plan and release")
	}
	o, err := orderDecision[event.OrderReleasedPayload](in, d[2], event.OrderReleasedEventType, at)
	if err != nil {
		return entry, err
	}
	// The handler indexes releases by client ID and can overwrite an
	// earlier entry. Check identities against stated history first (ADR 0030 §4).
	for _, prior := range l.entries {
		switch {
		case prior.release.ClientOrderID == o.ClientOrderID:
			return entry, errors.New("reused client id")
		case prior.state.ReleaseDecisionID == d[2].ID:
			return entry, errors.New("reused release id")
		case prior.state.SyntheticEndID != nil && len(d) == 4 && *prior.state.SyntheticEndID == d[3].ID:
			return entry, errors.New("reused synthetic id")
		case prior.state.End == nil:
			return entry, errors.New("cannot state a second release with a Boost order open")
		}
	}
	t, err := orderDecision[event.TargetsDecidedPayload](in, d[0], event.TargetsDecidedEventType, at)
	if err != nil {
		return entry, err
	}
	tag := decisionID(h.cfg.AccountID, at)
	if d[0].ID != tag || t.AccountID != h.cfg.AccountID || t.StrategyID != h.cfg.StrategyID || t.Outcome != event.TargetsOutcomeDecided ||
		!t.DecisionTime.Equal(at) || !t.SessionPeriodEnd.Equal(at) || t.Boost.InstrumentID != id || t.Boost.LatchedAfter != h.latched ||
		len(t.Targets) != 1 || t.Targets[0].InstrumentID != id || t.Targets[0].Weight != h.params.Target(h.latched) || !h.inForceSet || t.Targets[0].Weight != h.inForce {
		return entry, errors.New("target disagrees with the close, latch or weight in force")
	}
	plan, err := orderDecision[event.OrderPlannedPayload](in, d[1], event.OrderPlannedEventType, at)
	if err != nil {
		return entry, err
	}
	if err := l.checkSnapshot(at); err != nil {
		return entry, err
	}
	snap := l.snapshot.p
	cid := orderplan.ClientOrderID(tag, id, plan.Side)
	if d[1].ID != "order-planned:"+cid || d[1].SchemaVersion != event.OrderPlannedSchemaVersion || plan.Sale != (event.SaleFigures{}) ||
		plan.AccountID != t.AccountID || plan.Tag != tag || plan.InstrumentID != id || plan.ClientOrderID != cid || plan.Phase != plan.Side ||
		plan.TargetWeight != t.Targets[0].Weight || plan.NetLiquidation != snap.NetLiquidation ||
		plan.HeldQuantity != snap.Quantity(id) || plan.QuantityScale != snap.QuantityScale ||
		plan.ReferencePrice != l.bar.Raw.Close || plan.PriceBand != h.cfg.Limits.PriceBand ||
		plan.LimitPrice != orderplan.LimitPrice(plan.Side, plan.ReferencePrice, plan.PriceBand) {
		return entry, errors.New("ordinary plan disagrees with target, snapshot, bar or band")
	}
	if d[2].ID != "risk-order-released:"+cid || o.PlanID != d[1].ID ||
		o.Tag != tag || o.ClientOrderID != cid || o.AccountID != plan.AccountID || o.InstrumentID != id ||
		o.Side != plan.Side || o.Quantity != plan.Quantity || o.QuantityScale != plan.QuantityScale ||
		o.LimitPrice != plan.LimitPrice || o.Figures.NetLiquidation != snap.NetLiquidation ||
		o.Mode != h.cfg.Mode || o.Send != (o.Mode != event.TradingModeDryRun) || !reflect.DeepEqual(o, h.released[cid]) {
		return entry, errors.New("release disagrees with plan, mode or released order")
	}
	if o.Mode == event.TradingModeLive {
		return entry, errors.New("cannot state a live Boost release in this slice")
	}
	if !o.Send && o.Side == event.OrderSideSell {
		return entry, errors.New("cannot state a dry Boost sell reservation")
	}
	if !t.Boost.Watched.Equal(h.watchedFigures()) || !slices.Equal(t.Boost.UndecidedOrders, h.undecidedFigures()) || t.Boost.NoVenue != noVenue {
		return entry, errors.New("target disagrees with watched or undecided orders")
	}
	state := event.StateOrder{ClientOrderID: cid, ReleaseDecisionID: d[2].ID, CausingInputID: in.ID, Tag: o.Tag,
		AccountID: o.AccountID, InstrumentID: id, Side: o.Side,
		Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, Mode: o.Mode, Send: o.Send, RemainingQuantity: o.Quantity, Delivery: "committed", PossibleNamingInputIDs: []string{}}
	entry = boostOrder{target: t, planID: d[1].ID, plan: plan, release: o, state: state}
	if !o.Send {
		end, err := orderDecision[event.LimitOrderLifecyclePayload](in, d[3], event.OrderLifecycleEventType, at)
		if err != nil {
			return entry, fmt.Errorf("synthetic end: %w", err)
		}
		if d[3].ID != "synthetic-lifecycle:"+cid || d[3].SchemaVersion != event.OrderLifecycleSyntheticVersion || !end.Synthetic || !end.Describes(o) ||
			end.Status != event.OrderLifecycleStatusCanceled || end.OrderID != "" || end.Message == "" || !end.OccurredAt.Equal(at) {
			return entry, errors.New("synthetic end disagrees with dry release")
		}
		entry.synthetic = &end
		entry.state.SyntheticEndID = new(d[3].ID)
		entry.state.End = &event.StateOrderEnd{CauseID: d[3].ID, Status: end.Status, EndedAt: end.OccurredAt}
	}
	return entry, nil
}

// orderDecision checks the exact encoding emitted by Handler.stamp before
// the recorder supplies sequence and causation (ADR 0015, ADR 0030 §§1, 4).
func orderDecision[T interface {
	Validate() error
	SchemaVersion() uint32
}](in, d event.Envelope, typ string, at time.Time) (T, error) {
	var zero T
	if d.Type != typ || d.EnvelopeVersion != event.CurrentEnvelopeVersion ||
		d.Source != source || d.StrategyVersion != in.StrategyVersion || d.ConfigurationHash != in.ConfigurationHash ||
		!d.EventTime.Equal(at) || !d.RecordedAt.Equal(in.RecordedAt) || d.PayloadHash != event.HashPayload(d.Payload) {
		return zero, fmt.Errorf("%s envelope disagrees with the session", typ)
	}
	if err := event.RefuseAmbiguousPayload(typ, d.Payload); err != nil {
		return zero, err
	}
	p, err := decodeAt[T](d)
	if err != nil {
		return zero, err
	}
	raw, err := json.Marshal(p)
	if err != nil || !bytes.Equal(raw, d.Payload) || p.SchemaVersion() != d.SchemaVersion {
		return zero, fmt.Errorf("%s payload or schema differs from the writer's encoding", typ)
	}
	return p, nil
}

func (l *boostOrders) check() error {
	h := l.h
	if len(h.released) != len(l.entries) {
		return errors.New("released Boost orders disagree with stated history")
	}
	if len(h.cleared) != 0 {
		return errors.New("cannot state cleared Boost orders")
	}
	if len(h.named) != 0 {
		return errors.New("cannot state named Boost orders")
	}
	var pending int64
	var watch *watched
	var undecided []undecidedOrder
	for _, e := range l.entries {
		o := e.release
		if !reflect.DeepEqual(h.released[o.ClientOrderID], o) {
			return errors.New("released Boost orders disagree with stated history")
		}
		if h.gate.Filled(o.ClientOrderID) != 0 {
			return errors.New("filled quantity disagrees with unfilled Boost release")
		}
		if !o.Send {
			continue
		}
		if o.Side == event.OrderSideSell {
			pending += o.Quantity
		}
		watch = &watched{order: o}
		undecided = append(undecided, undecidedOrder{id: o.ClientOrderID})
	}
	// PendingSells corroborates only the aggregate. Contributor identity
	// comes from the stated releases (ADR 0030 §2, working sells).
	if h.gate.PendingSells(h.cfg.Boost.InstrumentID) != pending {
		return errors.New("pending Boost sells disagree with stated releases")
	}
	if !reflect.DeepEqual(watch, h.watch) {
		return errors.New("watched Boost order disagrees with stated history")
	}
	if !slices.Equal(undecided, h.verdicts.undecided) {
		return errors.New("undecided Boost orders disagree with stated history")
	}
	return nil
}
