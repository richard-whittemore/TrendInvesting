package targetweight

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// boostOrders retains only stated evidence in release order (ADR 0030 §§1–2).
// A staged copy shares immutable entries. Replace the slice before editing it.
type boostOrders struct {
	h        *Handler
	bar      *event.CompletedBarAdjustedPayload
	mark     *event.MarkRecordedPayload
	markAt   uint32
	snapshot *boostBasis
	entries  []boostOrder
	cleared  []string // client IDs in clearance order
	strategy boostStrategy
}

type boostOrder struct {
	target    event.TargetsDecidedPayload
	planID    string
	plan      event.OrderPlannedPayload
	release   event.OrderReleasedPayload
	synthetic *event.LimitOrderLifecyclePayload
	state     event.StateOrder
	accepted  bool // first deciding venue word was an acceptance (ADR 0026 point 2)
}

// write states orders and working sells on a staged copy that the caller
// adopts only when every section succeeds (ADR 0030 §§1–2).
func (l *boostOrders) write(r StateResult, f boostStateFrame, p *event.AccountStatePayload) error {
	p.Report = f.report
	p.Orders = []event.StateOrder{}
	p.WorkingSells = []event.StateWorkingSell{}
	in := r.Input
	if f.opening {
		if err := l.seedStrategy(f); err != nil {
			return err
		}
	}
	before := l.entries
	var staged, needEvidence bool
	if f.report == nil && (in.Type == event.OrderLifecycleEventType || in.Type == event.RebalanceClearedEventType) {
		l.entries = slices.Clone(before)
		staged = true
		var err error
		p.Report, needEvidence, err = l.readReport(r)
		if err != nil {
			return err
		}
	}
	// Only earlier groups can advance. Neither stage is a venue
	// acknowledgement, including for a synthetically ended order (ADR 0030 §2).
	selling := false
	for i, e := range l.entries {
		if in.Type == event.AccountSnapshotEventType && e.release.Send && e.release.Side == event.OrderSideSell {
			// Only an accepted snapshot restates the reservation; a refused
			// one keeps the refusal (ADR 0030 §2).
			if r.Err != nil {
				return errors.New("cannot change a stated Boost sell reservation (ADR 0030 §2)")
			}
			selling = true
		}
		if e.state.Delivery == "committed" {
			if !staged {
				l.entries = slices.Clone(before)
				staged = true
			}
			e.state.Delivery, e.state.ReleasingInputID = "released", new(in.ID)
			l.entries[i] = e
		} else if p.Report == nil || reflect.DeepEqual(e.state, before[i].state) {
			continue
		}
		p.Orders = append(p.Orders, e.state)
	}
	prior := l.snapshot
	o, err := l.readInput(r)
	if err != nil {
		return err
	}
	if selling {
		w, err := l.reservation(prior, l.snapshot)
		if err != nil {
			return err
		}
		p.WorkingSells = []event.StateWorkingSell{w}
	}
	if o != nil {
		err = l.writeRelease(o, p)
	} else if len(l.entries) > 0 {
		err = l.checkSnapshot(time.Time{})
	}
	if err != nil {
		return err
	}
	if err := l.check(); err != nil {
		return err
	}
	if needEvidence && !r.evidence.proves(l.h, in) {
		return errors.New("applied Boost input evidence disagrees with stated history")
	}
	slices.SortFunc(p.Orders, func(a, b event.StateOrder) int { return strings.Compare(a.ClientOrderID, b.ClientOrderID) })
	return nil
}

// writeRelease stages a release only if no earlier sell was sent (ADR 0030 §2).
// Every stated sell is open or owner-cleared because the writer does not yet
// state sell fills or venue ends. Any earlier sent sell still reserves shares,
// so a new release stops for a person.
func (l *boostOrders) writeRelease(o *boostOrder, p *event.AccountStatePayload) error {
	for _, prior := range l.entries {
		if prior.release.Send && prior.release.Side == event.OrderSideSell {
			return errReservationOutside
		}
	}
	l.entries = append(slices.Clip(l.entries), *o)
	p.Orders = append(p.Orders, o.state)
	if o.release.Side == event.OrderSideSell {
		p.WorkingSells = []event.StateWorkingSell{{InstrumentID: o.release.InstrumentID, Quantity: new(o.release.Quantity),
			QuantityScale: o.release.QuantityScale, ListingIDs: []string{}, ClientOrderIDs: []string{o.release.ClientOrderID},
			SnapshotID: new(l.snapshot.in.ID)}}
	}
	return nil
}

// readInput retains accepted evidence and returns the new release, if any.
// Replay bypasses the socket source check (ADR 0025 point 3). Even a
// refusal can advance delivery, so check market sources before handling
// refusals (ADR 0030 §§1–3, docs/manual/engine.md, "Account state in tests").
func (l *boostOrders) readInput(r StateResult) (*boostOrder, error) {
	in := r.Input
	switch {
	case in.Type == event.CompletedBarEventType && in.Source != "marketdata":
		return nil, errors.New("the Boost bar source must be marketdata")
	case in.Type == event.MarkRecordedEventType && in.Source != l.h.cfg.Adapter:
		return nil, errors.New("the Boost mark source must be the configured adapter")
	case in.Type == event.SessionClosedEventType && in.Source != "marketdata":
		return nil, errors.New("the Boost session source must be marketdata")
	}
	if len(r.Decisions) > 0 && !event.RecordsRefusal(in.Type) && (in.Type != event.SessionClosedEventType || r.Err != nil) {
		return nil, fmt.Errorf("cannot state Boost decisions for %s", in.Type)
	}
	if in.Type == event.MarkRecordedEventType {
		return nil, l.readMark(r)
	}
	kind := in.Type
	if r.Err != nil {
		// A failed input retains no evidence and releases nothing
		// (ADR 0030 §2).
		kind = ""
	}
	switch kind {
	case event.CompletedBarEventType:
		bar, err := decodeInput[event.CompletedBarAdjustedPayload](in, event.CompletedBarAdjustedVersion)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(l.h.bar, &bar) {
			return nil, errors.New("recorded Boost bar disagrees with the handler's accepted bar")
		}
		l.bar = &bar
	case event.SessionClosedEventType:
		o, err := l.readSession(r)
		if err != nil {
			return nil, err
		}
		l.bar = nil
		return o, nil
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
	return nil, nil
}

// readMark re-derives a mark's outcome from the input and the
// stated mark with the handler's own validator, before the stated mark is
// replaced. An outcome, error type or text the stated evidence does not
// explain is a build error that stops for a person (ADR 0030 §§1–2).
// readMark checks the refusal's type before reading its text.
func (l *boostOrders) readMark(r StateResult) error {
	if err := boostInputNumbers(r.Input, "mark", "price", "broker_last"); err != nil {
		return err
	}
	mark, refusal := markRefusal(r.Input, l.h.cfg.Boost.InstrumentID, l.mark)
	switch {
	case r.Err == nil && refusal != nil:
		return errors.New("handler accepted a Boost mark that its input and the stated mark refuse: " + refusal.Error())
	case r.Err == nil:
		if r.Input.SchemaVersion != l.h.markAt || !reflect.DeepEqual(l.h.mark, &mark) {
			return errors.New("recorded Boost mark disagrees with the handler's accepted mark or schema version")
		}
		l.mark, l.markAt = &mark, r.Input.SchemaVersion
		return nil
	case refusal == nil:
		return errors.New("handler refused a Boost mark that its input and the stated mark accept")
	case reflect.TypeOf(r.Err) != reflect.TypeOf(refusal):
		return errors.New("handler's Boost mark refusal type disagrees with the stated mark")
	}
	text, ok := refusalText(r.Err)
	if !ok || text != refusal.Error() {
		return errors.New("handler's Boost mark refusal text disagrees with the stated mark")
	}
	return nil
}

// observe ties the gate's book and account observation, the snapshot
// PendingSells nets for, to the stated snapshot on every input: neither
// before one, since the stated gate book is null until the gate takes a
// snapshot, and the stated cutoff and holdings after, with the gate book's
// own diagnostics first (ADR 0030 §2, the gate basis; ADR 0026 D7-F). A
// book or observation the stated snapshot does not explain, such as a
// refused snapshot the gate observed, is a build error.
func (l *boostOrders) observe(StateResult, boostStateFrame, *event.AccountStatePayload) error {
	asOf, held, observed := l.h.gate.AccountObservation()
	if l.snapshot == nil {
		if _, book := l.h.gate.BookSnapshot(); book {
			return errors.New("gate book has no accepted Boost snapshot")
		}
		if observed {
			return errors.New("gate account observation has no accepted Boost snapshot")
		}
		return nil
	}
	if _, err := boostGateBook(l.h, l.snapshot); err != nil {
		return err
	}
	p := l.snapshot.p
	positions := make(map[string]int64, len(p.Positions))
	for _, q := range p.Positions {
		positions[q.InstrumentID] = q.Quantity
	}
	if !observed || !asOf.Equal(p.AsOf) || !maps.Equal(held, positions) {
		return fmt.Errorf("gate account observation disagrees with the accepted snapshot %s", l.snapshot.in.ID)
	}
	return nil
}

// checkSnapshot ties the valuation to the accepted input and gate book.
// A zero at checks only the handler valuation and gate book; a release
// passes its close, so the snapshot's cutoff must equal it.
// Handler.applySession withholds a target for a snapshot before or after
// the deciding close (WithheldStaleAccountSnapshot, ADR 0030 §§1–2).
func (l *boostOrders) checkSnapshot(at time.Time) error {
	if l.snapshot == nil || !at.IsZero() && !l.snapshot.p.AsOf.Equal(at) || !reflect.DeepEqual(l.h.snapshot, &l.snapshot.p.AccountPositionsSnapshotPayload) {
		return errors.New("accepted snapshot disagrees with the close or handler valuation (holdings and net liquidation)")
	}
	if _, err := boostGateBook(l.h, l.snapshot); err != nil {
		return fmt.Errorf("snapshot anchor or book mismatch: %w", err)
	}
	return nil
}

// readSession requires a counted close before distinguishing a quiet
// session from one that must emit a target (Handler.applySession,
// ADR 0026 points 1–2, ADR 0030 §1).
func (l *boostOrders) readSession(r StateResult) (*boostOrder, error) {
	closeInput, err := decodeInput[event.SessionClosedPayload](r.Input, event.SessionClosedSchemaVersion)
	if err != nil {
		return nil, err
	}
	at, h := closeInput.PeriodEnd, l.h
	if !h.counted || !at.Equal(h.lastPeriod) {
		return nil, errors.New("session does not match the handler's counted close")
	}
	if err := checkSessionCutoff(r.Input.Payload); err != nil {
		return nil, err
	}
	id := h.cfg.Boost.InstrumentID
	if at.Before(h.decideFrom) || !at.After(h.quietUntil) {
		if len(r.Decisions) != 0 {
			return nil, errors.New("unexpected Boost decisions for a quiet session")
		}
		// A stated SPY bar for this period means the close counted SPY.
		// Only a gap with neither SPY nor that bar is quiet without naming
		// it (ADR 0026 point 5, ADR 0030 §1).
		if l.bar != nil && l.bar.InstrumentID == id && l.bar.PeriodEnd.Equal(at) && !slices.Contains(closeInput.InstrumentIDs, id) {
			return nil, errors.New("quiet session does not name the stated Boost bar")
		}
		// Any close with a bar clears a pending gap; a close without one
		// leaves it pending (ADR 0026 point 5: a quiet session with a bar
		// between a gap and the first decision after it skips the gap).
		l.strategy.gap = l.bar == nil || l.bar.InstrumentID != id || !l.bar.PeriodEnd.Equal(at)
		return nil, nil
	}
	if !slices.Contains(closeInput.InstrumentIDs, id) || l.bar == nil || l.bar.InstrumentID != id || !l.bar.PeriodEnd.Equal(at) {
		return nil, errors.New("session does not match the stated Boost bar")
	}
	if err := l.checkCleanHistory(); err != nil {
		return nil, err
	}
	// A stale close emits one withheld target. Other sequences keep the
	// release reader, so stated identities are still checked first (ADR 0030 §4).
	if (l.snapshot == nil || !l.snapshot.p.AsOf.Equal(at)) && (len(r.Decisions) == 1 || len(l.entries) == 0) {
		if err := l.readStale(r, at); err != nil {
			return nil, fmt.Errorf("cannot state Boost decisions for %s: %w", r.Input.Type, err)
		}
		return nil, nil
	}
	o, err := l.readRelease(r, at)
	if err != nil {
		return nil, fmt.Errorf("cannot state Boost decisions for %s: %w", r.Input.Type, err)
	}
	return &o, nil
}

// boostOpenOrderStop refuses a release while an earlier Boost order has no
// stated end; docs/manual/engine.md, "Account state in tests", quotes it
// (ADR 0030 §2).
const boostOpenOrderStop = "cannot state a second release with a Boost order open"

// readRelease binds the only ordinary Boost decision sequence to the close,
// stated valuation and handler's target (ADR 0026 points 1–4, ADR 0030 §2).
func (l *boostOrders) readRelease(r StateResult, at time.Time) (boostOrder, error) {
	h, in, d := l.h, r.Input, r.Decisions
	id := h.cfg.Boost.InstrumentID
	var entry boostOrder
	want := 3
	noVenue := ""
	if h.cfg.Mode == event.TradingModeDryRun {
		want = 4
		noVenue = event.TradingModeDryRun
	}
	if len(d) == 3 && noVenue != "" {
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
			return entry, errors.New(boostOpenOrderStop)
		}
	}
	t, err := orderDecision[event.TargetsDecidedPayload](in, d[0], event.TargetsDecidedEventType, at)
	if err != nil {
		return entry, err
	}
	if t.Boost.Close != l.bar.Adjusted.Close {
		return entry, errors.New("target disagrees with the adjusted close")
	}
	if err := l.checkPrior(t.Boost); err != nil {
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
	// The adapter values the account in dollars (docs/manual/ibkr-adapter.md,
	// "How the balances are read"). An unpaired book alone is no valuation.
	if snap.Currency != "USD" {
		return entry, errors.New("the Boost release requires a USD account snapshot")
	}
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
	if !l.matchesBandMark(o.Figures, at) {
		return entry, errors.New("release figures disagree with the reference price or band mark")
	}
	if o.Mode == event.TradingModeLive {
		return entry, errors.New("cannot state a live Boost release (ADR 0030 §2)")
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
	// Only now is the decided target proved (ADR 0026, latch and target
	// recorded before and after).
	l.strategy.latched, l.strategy.inForce, l.strategy.inForceSet = h.latched, t.Targets[0].Weight, true
	return entry, nil
}

// matchesBandMark checks the gate's reference price and deviation against
// the mark available at this close (Handler.applySession, risklimit.Gate.figures,
// ADR 0026 point 3). An exempt sell can have no current mark.
func (l *boostOrders) matchesBandMark(f event.RiskFigures, at time.Time) bool {
	if f.ReferencePrice != l.bar.Raw.Close {
		return false
	}
	if l.mark == nil || l.mark.AsOf.Before(at) {
		return !f.MarkSet && f.MarkSource == "" && f.Mark == 0 && f.MarkDeviation == 0
	}
	price, source := bandMark(*l.mark, l.markAt)
	return f.MarkSet && f.Mark == price && f.MarkSource == source && f.MarkDeviation == math.Abs(f.ReferencePrice-price)/price
}

// checkBoostTargetHistory refuses recovery evidence that the stated
// releases alone cannot explain (ADR 0026 point 5, ADR 0030 §2).
func checkBoostTargetHistory(b event.BoostFigures) error {
	switch {
	case len(b.NamedOrders) != 0:
		return errors.New("the Boost target lists named orders without venue evidence")
	case len(b.ClearedOrders) != 0:
		return errors.New("the Boost target lists cleared orders without clearance evidence")
	case len(b.RetiredOrders) != 0:
		return errors.New("the Boost target lists retired orders without retirement evidence")
	case len(b.WorkingOrders) != 0:
		return errors.New("the Boost target lists working orders without acceptance evidence")
	case b.VenueRejections != 0 || len(b.RejectedInARow) != 0 || b.UndecidedBeforeRejection != 0 ||
		b.RejectionsWhileStopped != 0 || len(b.RejectedWhileStopped) != 0:
		return errors.New("the Boost target counts rejected orders without rejection evidence")
	case b.ReplanWithheld != (event.BoostReplan{}):
		return errors.New("the Boost target records a withheld replan without rejection evidence")
	case b.ReplanPending || b.Replan != (event.BoostReplan{}):
		return errors.New("the Boost target records a replan without a prior refusal or venue end")
	case b.RestoredSale != nil:
		return errors.New("the Boost target records a restored sale without incident evidence")
	}
	return nil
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

// check compares the staged order history with the post-Apply handler
// and gate. An owner clearance leaves the watch and reservation intact
// (ADR 0026 point 2, ADR 0030 §2).
func (l *boostOrders) check() error {
	h := l.h
	// The handler retains exactly the stated mark (ADR 0030 §1).
	if !reflect.DeepEqual(h.mark, l.mark) || h.markAt != l.markAt {
		return errors.New("handler's Boost mark disagrees with the stated mark")
	}
	if err := l.checkStrategy(); err != nil {
		return err
	}
	if len(h.released) != len(l.entries) {
		return errors.New("released Boost orders disagree with stated history")
	}
	named := make(map[string]bool)
	var working []undecidedOrder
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
			remaining, ok := h.gate.UnlistedPendingSell(o.ClientOrderID, o.InstrumentID)
			if !ok || remaining != o.Quantity {
				return fmt.Errorf("pending Boost sell disagrees with stated release %s", o.ClientOrderID)
			}
			pending += o.Quantity
		}
		watch = &watched{order: o}
		v := undecidedOrder{id: o.ClientOrderID}
		if e.state.VenueID != nil {
			v.venueID = *e.state.VenueID
			watch.venueID = v.venueID
		}
		if e.state.FirstAcknowledgement != nil || len(e.state.PossibleNamingInputIDs) > 0 {
			named[v.id] = true
		}
		if e.state.OwnerClearanceID != nil {
			// No venue word follows from an owner's settlement.
			continue
		}
		switch {
		case e.state.End != nil:
			watch.status, watch.endedAt = e.state.End.Status, e.state.End.EndedAt
		case e.accepted:
			// Only one release can be working before a later decision needs
			// recovery evidence. A second watch would require unwatch ordering.
			working = append(working, v)
		default:
			undecided = append(undecided, v)
		}
	}
	// Check the aggregate too, so an extra reservation cannot go unstated
	// (ADR 0030 §2, working sells).
	if h.gate.PendingSells(h.cfg.Boost.InstrumentID) != pending {
		return errors.New("pending Boost sells disagree with stated releases")
	}
	if !maps.Equal(named, h.named) {
		return errors.New("named Boost orders disagree with stated history")
	}
	if !slices.Equal(l.cleared, h.cleared) {
		return errors.New("cleared Boost orders disagree with stated history")
	}
	if !slices.Equal(working, h.working) {
		return errors.New("working Boost orders disagree with stated history")
	}
	if !reflect.DeepEqual(watch, h.watch) {
		return errors.New("watched Boost order disagrees with stated history")
	}
	if !slices.Equal(undecided, h.verdicts.undecided) {
		return errors.New("undecided Boost orders disagree with stated history")
	}
	return nil
}
