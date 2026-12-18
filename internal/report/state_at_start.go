package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// KindStateAtStart is the account's standing told to a delivery channel that
// begins after the log's earlier events, which it is not sent as history.
const KindStateAtStart Kind = "state-at-start"

// StateAtStartTitle is how the title of a delivery to such a channel begins,
// for its standing and for each open alert raised before the channel began.
const StateAtStartTitle = "state at reporter start: "

// killSwitchVersions are the operator's kill-switch records this build reads.
var killSwitchVersions = []uint32{event.KillSwitchSchemaVersion}

// StateAtStartAlert is the account's standing at the end of its log, for a
// delivery channel that begins after the log's earlier events and so is sent
// none of them as history: an incident still in force must still reach the
// owner (ADR 0019, "Alerting": an alert is a safety requirement). It names
// the engine state in force when it is Degraded or Halted, with its scope
// (from the latest engine-state record, or the incident a fresh run's
// approval carried in force), Boost's buys when two venue rejections in a
// row stop them, with the latch it holds (from the latest Boost decision),
// the kill switch when engaged, a pending cash
// read the latest reconciliation left undecided, the margin-cushion alarm
// when not clear, and every open alert (repeating and not acknowledged),
// which follow it. A kill-switch record that does not read is named as
// possibly engaged: the gate refuses every order while it is (ADR 0026,
// point 3). ok is false when nothing is in force, since a page means an
// incident: the alert then carries only its key and account.
// Its public text carries no figure (owner decision 2026-10-17,
// docs/live-trading/plan.md section 7).
func StateAtStartAlert(envelopes []event.Envelope, alerts []Alert) (Alert, bool, error) {
	account, strategy, err := AccountOf(envelopes)
	if err != nil {
		return Alert{}, false, err
	}
	var state, stopped, unreadable, refused, unreadClearances, killed, pending, alarm []string // each the private line, then the public one
	var kills killSwitchOrder
	headline := "Normal"
	rej := newBoostRejections(account, strategy)
	rej.mode = configuredMode(envelopes)
	var lastBoost event.Envelope
	var lastFigures event.BoostFigures
	refusals := standingRefusals(envelopes)
	for i, e := range envelopes {
		if mark, ok := refusals[i]; ok && !errors.Is(mark.Damaged, journal.ErrProcessingFailed) {
			if mark.Damaged != nil {
				return Alert{}, false, fmt.Errorf("report: %w", mark.Damaged)
			}
			switch e.Type {
			case event.OrderLifecycleEventType, event.FillEventType:
				rej.refusedReport(e)
			case event.RebalanceClearedEventType:
				if isBoost(strategy) {
					rej.refused = append(rej.refused, e.ID)
				}
			}
			continue
		}
		switch e.Type {
		case event.OperatorRunApprovedEventType:
			p, err := readApproval(e)
			if err != nil {
				return Alert{}, false, err
			}
			// A fresh run ends Boost's stop (ADR 0026, point 2, "Boost",
			// amended 2026-10-18).
			state, stopped, unreadable, headline = nil, nil, nil, "Normal"
			rej.freshRun()
			if in := p.IncidentInForce; in != nil {
				headline = stateName(in.State)
				line := fmt.Sprintf("The engine is %s, carried in force by the run's approval (incident %s)%s.",
					stateName(in.State), in.IncidentID, scopeOf(incidentState(*in)))
				state = []string{line, line}
			}
		case event.EngineStateEventType:
			var p event.EngineStatePayload
			if err := read(e, engineStateVersions, &p); err != nil {
				return Alert{}, false, err
			}
			line := fmt.Sprintf("The engine is %s since %s (%s)%s.", stateName(p.State), e.EventTime.UTC().Format(time.RFC3339), p.Reason,
				scopeOf(recordedState(p)))
			state, headline = []string{line + " " + p.Detail + ".", line}, stateName(p.State)
		case event.TargetsDecidedEventType:
			var p event.TargetsDecidedPayload
			if err := read(e, decidedVersions, &p); err != nil {
				// It may be the decision that stopped Boost's buys: fail
				// closed, and still send everything else in force. A stop
				// already known stays named with its orders; a momentum
				// account has no Boost stop.
				line := fmt.Sprintf("The decision record %s cannot be read: treat the buy stop as possibly in force.", e.ID)
				if isMomentum(strategy) {
					line = fmt.Sprintf("The decision record %s cannot be read: check the account's latest decision before relying on it.", e.ID)
				}
				unreadable = []string{line, line}
				continue
			}
			if isBoost(p.StrategyID) {
				if !rej.decided(e.ID, p.Boost, e.SchemaVersion) {
					line := fmt.Sprintf("Decision %s conflicts with earlier broker listings. Treat the buy stop as possibly in force.", e.ID)
					unreadable = []string{line, line}
					continue
				}
				stopped, unreadable = nil, nil
				lastBoost, lastFigures = e, p.Boost
				if rej.verdicts.Stopped() {
					line := boostStopped(e.EventTime, lastFigures, rej.verdicts)
					stopped = []string{line, line}
				}
			}
		case event.OrderReleasedEventType:
			var p event.OrderReleasedPayload
			if read(e, releasedVersions, &p) == nil {
				rej.release(p)
			}
		case event.OrderRetiredEventType:
			rej.retire(e)
		case event.BrokerSnapshotEventType:
			// A listing names the order, so the engine refuses its
			// retirement as it would after any venue report.
			rej.listed(e)
		case event.OrderLifecycleEventType, event.FillEventType, event.RebalanceClearedEventType:
			if rej.venue(e) == targetweight.VerdictRejected && lastBoost.ID != "" && rej.verdicts.Stopped() {
				// The decision that records the stop comes with the next
				// session; the second rejection is in force from its report.
				line := boostStopped(e.EventTime, lastFigures, rej.verdicts)
				stopped = []string{line, line}
			}
		case event.KillSwitchEventType:
			var p event.KillSwitchPayload
			if err := read(e, killSwitchVersions, &p); err != nil {
				line := fmt.Sprintf("The kill switch's latest record (%s) cannot be read, so the kill switch may be engaged.", e.ID)
				killed = []string{line, line}
				continue
			}
			if !kills.applies(account, p) {
				continue
			}
			killed = nil
			if p.Engaged {
				line := fmt.Sprintf("The kill switch is engaged since %s, by %s: every order is refused but the one sale back to 98%%.", p.AsOf.UTC().Format(time.RFC3339), p.Operator)
				killed = []string{line + " " + p.Detail + ".", line}
			}
		case event.ReconciliationResultEventType:
			var p event.ReconciliationResultPayload
			if err := read(e, reconciliationVersions, &p); err != nil {
				return Alert{}, false, err
			}
			pending = nil
			if p.Action == event.ReconciliationActionAlert {
				line := fmt.Sprintf("A pending cash read: reconciliation %s found the cash different from the book on a day the Flex reader has not covered.", p.ReconciliationID)
				pending = []string{line, line}
			}
		case event.MarginAlarmEventType:
			var p event.MarginAlarmPayload
			if err := read(e, marginAlarmVersions, &p); err != nil {
				return Alert{}, false, err
			}
			alarm = nil
			if p.Level != event.MarginAlarmClear {
				line := fmt.Sprintf("The margin-cushion alarm is %s since %s.", p.Level, p.AsOf.UTC().Format(time.RFC3339))
				alarm = []string{line + " " + p.Detail + ".", line}
			}
		}
	}
	var open []string
	for _, a := range alerts {
		if a.Repeat && !a.Acknowledged {
			open = append(open, a.Title)
		}
	}
	var body, public []string
	if headline == "Normal" {
		switch {
		case stopped != nil:
			headline = "Normal, Boost's buys stopped"
		case unreadable != nil && isMomentum(strategy):
			headline = "Normal, a decision record cannot be read"
		case unreadable != nil:
			headline = "Normal, Boost's buys possibly stopped"
		}
	}
	if len(rej.refused) > 0 {
		line := fmt.Sprintf("The clearance record(s) %s cannot be applied (the engine refuses them): check which Boost orders were never sent.", strings.Join(rej.refused, ", "))
		refused = []string{line, line}
	}
	if len(rej.unread) > 0 {
		line := fmt.Sprintf("The clearance record(s) %s cannot be read (the engine refuses a clearance it cannot read): check which Boost orders were never sent.", strings.Join(rej.unread, ", "))
		unreadClearances = []string{line, line}
	}
	for _, l := range [][]string{state, stopped, unreadable, refused, unreadClearances, killed, pending, alarm} {
		if l != nil {
			body, public = append(body, l[0]), append(public, l[1])
		}
	}
	key := "state-at-start:" + account
	if len(body) == 0 && len(open) == 0 {
		return Alert{Key: key, Kind: KindStateAtStart, AccountID: account}, false, nil
	}
	if len(open) > 0 {
		line := fmt.Sprintf("%d open alert(s) follow, each repeating until you acknowledge it: %s.", len(open), strings.Join(open, "; "))
		body, public = append(body, line), append(public, line)
	}
	end := " This is the account's standing when the reporter began delivering to this channel; the log's earlier events are not sent to it again. Check the account on the dashboard or with journal-query."
	return Alert{
		Key: key, Kind: KindStateAtStart, Severity: Urgent, AccountID: account,
		Title:      fmt.Sprintf("%s: state at reporter start: %s", account, headline),
		Body:       strings.Join(body, " ") + end,
		PublicBody: strings.Join(public, " ") + end,
	}, true, nil
}

// standingRefusals pairs marks by position, so a redelivery with the same
// ID cannot inherit a refusal. Only venue inputs can carry marks (ADR 0027).
func standingRefusals(envelopes []event.Envelope) map[int]journal.Refusal {
	var entries []journal.Entry
	var positions []int
	for i, e := range envelopes {
		kind := journal.KindInput
		if e.Type == event.InputRefusedEventType {
			kind = journal.KindDecision
		} else if !event.RecordsRefusal(e.Type) {
			continue
		}
		entries = append(entries, journal.Entry{Kind: kind, Envelope: e})
		positions = append(positions, i)
	}
	out := map[int]journal.Refusal{}
	for i, mark := range journal.Refusals(entries) {
		out[positions[i]] = mark
	}
	return out
}

// boostRejections counts the venue's rejections of Boost's orders by the
// engine's own rule (targetweight.BoostVerdicts; ADR 0026, point 2, "Boost",
// amended 2026-10-18): from each Boost decision's recorded count and the
// orders it lists as awaiting the venue's word (point 5: recovered, never
// recomputed), then the venue's words journalled after it, each read only
// when the engine reads it: a report that describes the order as released
// (ADR 0022), a fill the gate's fill rule accepts (risklimit.CheckFill),
// neither on an order no venue can have received (neverSent), and a
// clearance or a retirement the engine applies.
type boostRejections struct {
	account    string
	strategy   string // the account's, from its configuration
	mode       string
	early      []event.BrokerOrder
	verdicts   targetweight.BoostVerdicts
	listings   event.ListingHistory
	instrument string                                // the Boost decision's instrument, for a clearance
	boostTags  map[string]bool                       // IDs of the Boost decisions seen
	released   map[string]event.OrderReleasedPayload // each order's first release
	restored   map[string]bool                       // released entries restored from a decision, replaced by a release record
	fills      *boostFills
	named      map[string]bool // orders a venue named: a report or an execution, read or refused, or a broker listing
	cleared    map[string]bool // orders the owner's clearance the engine applies settled
	retired    map[string]bool // orders whose retirement the engine reads
	refused    []string        // clearances the engine refuses, named on the page
	unread     []string        // clearances the reporter cannot read or validate, named on the page (the reporter also pages each as an unread record)
}

func newBoostRejections(account, strategy string) *boostRejections {
	return &boostRejections{account: account, strategy: strategy, boostTags: map[string]bool{}, released: map[string]event.OrderReleasedPayload{}, fills: newBoostFills(),
		named: map[string]bool{}, cleared: map[string]bool{}, retired: map[string]bool{}, restored: map[string]bool{}}
}

// freshRun starts the count a fresh run starts with: none (ADR 0026, point
// 2, "Boost", amended 2026-10-18; ADR 0027).
func (r *boostRejections) freshRun() {
	r.verdicts, r.boostTags, r.refused, r.unread = targetweight.BoostVerdicts{}, map[string]bool{}, nil, nil
}

// decided takes a Boost decision's recorded count as the count in force.
func (r *boostRejections) decided(id string, b event.BoostFigures, version uint32) bool {
	orders := []event.BoostWatchedOrder{b.Watched}
	for _, o := range b.UndecidedOrders {
		if o.ClientOrderID != b.Watched.ClientOrderID {
			orders = append(orders, event.BoostWatchedOrder{ClientOrderID: o.ClientOrderID, Side: o.Side, Released: o.Released, LimitPrice: o.LimitPrice, VenueOrderID: o.VenueOrderID})
		}
	}
	orders = append(orders, b.WorkingOrders...)
	sale := b.RestoredSale
	if sale != nil && sale.Order != nil {
		w := sale.Order.Watched()
		w.Side = event.OrderSideSell
		orders = append(orders, w)
	}
	if !r.listings.RestoreBoost(b, orders, r.early) {
		return false
	}
	r.boostTags[id] = true
	r.instrument = b.InstrumentID
	r.verdicts.Recover(b, version)
	// A decision can restore the only release and executions available
	// in this log. Repeated fills count once (ADR 0026, point 5).
	for _, w := range orders {
		client := w.ClientOrderID
		if client == "" {
			continue
		}
		if _, ok := r.released[client]; !ok {
			o := event.OrderReleasedPayload{AccountID: r.account, ClientOrderID: client, InstrumentID: b.InstrumentID, Side: w.Side, Quantity: w.Released, LimitPrice: w.LimitPrice}
			if sale != nil && sale.Order != nil && sale.Order.ClientOrderID == client {
				o.Mode, o.Tag = r.mode, sale.IncidentID
			}
			r.released[client], r.restored[client] = o, true
			r.fills.release(o)
		}
		for _, f := range w.Fills {
			_ = r.fills.accept(w.Fill(r.account, b.InstrumentID, f))
		}
	}
	if sale != nil && sale.Order != nil && sale.Order.Named {
		r.named[sale.Order.ClientOrderID] = true
	}
	for _, l := range r.early {
		if o, ok := r.released[l.ClientOrderID]; ok && l.InstrumentID == o.InstrumentID {
			r.named[l.ClientOrderID] = true
			r.verdicts.Listed(l.ClientOrderID)
			if o.Side == l.Side {
				r.verdicts.LearnVenueID(l.ClientOrderID, l.BrokerOrderID)
			}
		}
	}
	r.early = nil
	for _, o := range b.ClearedOrders {
		r.cleared[o.ClientOrderID] = true
	}
	for _, o := range b.RetiredOrders {
		r.retired[o.ClientOrderID] = true
	}
	for _, id := range b.ProvenVenueNames() {
		r.named[id] = true
	}
	for _, id := range b.NamedOrders {
		r.named[id] = true
	}
	return true
}

// release records an order's first release, and an order a Boost decision
// released to a venue as awaiting the venue's word.
func (r *boostRejections) release(p event.OrderReleasedPayload) {
	if _, ok := r.released[p.ClientOrderID]; !ok || r.restored[p.ClientOrderID] {
		delete(r.restored, p.ClientOrderID)
		r.released[p.ClientOrderID] = p
		if r.fills.orders[p.ClientOrderID] == nil {
			r.fills.release(p)
		}
	}
	if r.boostTags[p.Tag] && p.Send {
		r.verdicts.Release(p.ClientOrderID)
	}
}

// refusedReport reads a venue report or fill e the engine refuses: it does
// nothing to the count, and names each released order it may be about, whose
// retirement the engine then refuses (event.VenueReportNames).
func (r *boostRejections) refusedReport(e event.Envelope) targetweight.Verdict {
	names, _ := event.VenueReportNames(e, func(id string) bool { _, ok := r.released[id]; return ok })
	for id := range r.released {
		if names(id) {
			r.named[id] = true
		}
	}
	return targetweight.VerdictNone
}

// venue reads a venue report, fill or clearance e as the engine reads it,
// and returns what it did to the count. A report this build cannot read,
// or another account's, or one the engine refuses, does nothing to it
// (refusedReport).
func (r *boostRejections) venue(e event.Envelope) targetweight.Verdict {
	switch e.Type {
	case event.OrderLifecycleEventType:
		var p event.LimitOrderLifecyclePayload
		if e.SchemaVersion != event.OrderLifecycleLimitVersion || read(e, lifecycleVersions, &p) != nil || p.AccountID != r.account {
			return r.refusedReport(e)
		}
		// neverSent moves no count here, since such an order awaits no word,
		// and is checked so that this reading is the engine's.
		if o, ok := r.released[p.ClientOrderID]; !ok || r.neverSent(p.ClientOrderID) != nil || !p.Describes(o) || !r.listings.AcceptsVenue(p.ClientOrderID, p.OrderID) || !r.verdicts.AcceptsLifecycle(p) {
			return r.refusedReport(e)
		}
		r.named[p.ClientOrderID] = true
		r.listings.Remember(p.ClientOrderID, p.OrderID)
		r.verdicts.LearnVenueID(p.ClientOrderID, p.OrderID)
		if rejected, decides := targetweight.BoostLifecycleWord(p.Status); decides {
			return r.verdicts.Observe(p.ClientOrderID, rejected)
		}
	case event.FillEventType:
		var p event.TargetWeightFillPayload
		if read(e, targetWeightFillVersions, &p) != nil || p.AccountID != r.account || r.fills.refusal(p, r.neverSent(p.ClientOrderID)) != nil {
			return r.refusedReport(e)
		}
		r.named[p.ClientOrderID] = true
		// An execution shows the venue accepted the order.
		return r.verdicts.Observe(p.ClientOrderID, false)
	case event.RebalanceClearedEventType:
		// Only a Boost account's clearance runs through the Boost count,
		// whatever the run has decided so far: the momentum engine applies
		// it through its own order reports.
		if !isBoost(r.strategy) {
			return targetweight.VerdictNone
		}
		if u := r.judgeClearance(e, nil); u != nil {
			if u.Refused {
				r.refused = append(r.refused, e.ID)
			} else {
				r.unread = append(r.unread, e.ID)
			}
		}
	}
	return targetweight.VerdictNone
}

// neverSent is the rule of that name for order id, as this count holds it.
func (r *boostRejections) neverSent(id string) error {
	return neverSent(id, r.released[id].Mode, r.cleared[id], r.retired[id])
}

// judgeClearance reads the owner's clearance e as the Boost engine does and
// applies it to the count, returning it as unread when the engine refuses it:
// Refused false when it cannot decode or validate it, true when its rule
// (targetweight.BoostVerdicts.ClearNeverSent) refuses it as a whole. A
// clearance naming another account is refused as the engine refuses it, and
// one the log marks as refused (marked, nil when it does not) for the reason
// recorded.
func (r *boostRejections) judgeClearance(e event.Envelope, marked error) *UnreadReport {
	var p event.RebalanceClearedPayload
	if err := read(e, clearedVersions, &p); err != nil {
		// Whatever the payload names, for the alert.
		var named event.RebalanceClearedPayload
		_ = json.Unmarshal(e.Payload, &named)
		return &UnreadReport{InputID: e.ID, Type: e.Type, Reason: err.Error(), At: e.RecordedAt, OrderIDs: named.ClientOrderIDs}
	}
	if p.AccountID != r.account {
		return &UnreadReport{InputID: e.ID, Type: e.Type, Reason: fmt.Sprintf("clearance %s is for account %q; this run decides %q", e.ID, p.AccountID, r.account), At: e.RecordedAt, OrderIDs: p.ClientOrderIDs, Refused: true}
	}
	if marked != nil {
		return &UnreadReport{InputID: e.ID, Type: e.Type, Reason: marked.Error(), At: e.RecordedAt, OrderIDs: p.ClientOrderIDs, Refused: true}
	}
	sideOf := func(id string) string { return r.released[id].Side }
	if err := r.verdicts.ClearNeverSent(e.ID, p, r.instrument, sideOf); err != nil {
		return &UnreadReport{InputID: e.ID, Type: e.Type, Reason: err.Error(), At: e.RecordedAt, OrderIDs: p.ClientOrderIDs, Refused: true}
	}
	for _, id := range p.ClientOrderIDs {
		r.cleared[id] = true
	}
	return nil
}

// retire reads a retirement e (execution.order.retired) of an order never
// sent as the Boost engine does, and reports whether the engine applies it:
// it must read, and then pass the engine's own rule
// (targetweight.RetirementVerdict) against what the reporter holds of the
// order: its release, the clearances and retirements the engine applied, the
// venue's names, in a report the engine refused too, and the Boost count. An order the count
// holds as awaiting the venue's word leaves it, so a later report on it,
// which the engine refuses, counts for nothing (ADR 0026, point 2, "Boost",
// amended 2026-10-22). Any other retirement changes nothing.
func (r *boostRejections) retire(e event.Envelope) bool {
	var p event.OrderRetiredPayload
	if read(e, retiredVersions, &p) != nil {
		return false
	}
	id := p.ClientOrderID
	held, err := targetweight.RetirementVerdict(targetweight.RetirementState{
		AccountID: r.account,
		Released:  func(id string) (event.OrderReleasedPayload, bool) { o, ok := r.released[id]; return o, ok },
		Cleared:   func(id string) bool { return r.cleared[id] },
		Retired:   func(id string) bool { return r.retired[id] },
		Named:     func(id string) bool { return r.named[id] },
		Verdicts:  &r.verdicts,
	}, e.ID, p)
	if err != nil || held && r.verdicts.Retire(e.ID, id) != nil {
		return false
	}
	r.retired[id] = true
	return true
}

// listed marks the orders IBKR named against retirement or clearance.
// Only a listing on the released side supplies the venue ID for a
// rejection (ADR 0026, points 2 and 5).
func (r *boostRejections) listed(e event.Envelope) {
	var p event.BrokerSnapshotPayload
	if e.ID == "" || read(e, brokerSnapshotVersions, &p) != nil || p.AccountID != r.account || p.QuantityScale != 0 {
		return
	}
	if !r.listings.Accept(p, func(id string) (event.OrderReleasedPayload, bool) {
		return r.released[id], r.retired[id] || r.cleared[id]
	}) {
		return
	}
	if len(r.boostTags) == 0 {
		r.early = append(r.early, p.OpenOrders...)
	}
	for _, l := range p.OpenOrders {
		if o, ok := r.released[l.ClientOrderID]; ok && l.ClientOrderID != "" && o.InstrumentID == l.InstrumentID {
			if o.Side == l.Side {
				r.verdicts.LearnVenueID(l.ClientOrderID, l.BrokerOrderID)
			}
			r.verdicts.Listed(l.ClientOrderID)
			r.named[l.ClientOrderID] = true
		}
	}
}

// observe keeps the count as the log's records move it, in recording order
// (kind is the record's journal kind): a fresh run's approval ends it, a Boost
// decision recovers it, a release adds to it elsewhere, and a venue's report
// or fill moves it. A clearance is judged by judgeClearance.
func (r *boostRejections) observe(e event.Envelope, kind string) {
	switch {
	case e.Type == event.OperatorRunApprovedEventType:
		r.freshRun()
	case e.Type == event.TargetsDecidedEventType:
		var p event.TargetsDecidedPayload
		if read(e, decidedVersions, &p) == nil && isBoost(p.StrategyID) {
			r.decided(e.ID, p.Boost, e.SchemaVersion)
		}
	case kind == journal.KindInput && (e.Type == event.OrderLifecycleEventType || e.Type == event.FillEventType):
		r.venue(e)
	case kind == journal.KindInput && e.Type == event.BrokerSnapshotEventType:
		r.listed(e)
	}
}

// readsFill keeps what judging a fill needs as the log's records move it, in
// recording order, and reports whether e is a fill the engine reads: one the
// gate's fill rule applied, a redelivery included, on an order a venue can
// have received (boostFills). Call it once for every record of the log.
func (r *boostRejections) readsFill(e event.Envelope) bool {
	switch e.Type {
	case event.OrderReleasedEventType:
		var p event.OrderReleasedPayload
		if read(e, releasedVersions, &p) == nil {
			r.release(p)
		}
	case event.OrderRetiredEventType:
		r.retire(e)
	case event.RebalanceClearedEventType:
		r.venue(e)
	case event.FillEventType:
		r.venue(e)
		var p event.TargetWeightFillPayload
		return read(e, targetWeightFillVersions, &p) == nil && r.fills.holds(p)
	default:
		r.observe(e, journal.KindInput)
	}
	return false
}

// boostStopped names Boost's stop: the count the engine holds, the orders
// it names, and whether the boost is on, which a fresh run's approval
// states (ADR 0026, points 2, "Boost", amended 2026-10-18, and 5).
func boostStopped(at time.Time, b event.BoostFigures, v targetweight.BoostVerdicts) string {
	state := "off"
	if b.LatchedAfter {
		state = "on"
	}
	var ids []string
	for _, o := range v.InARow() {
		ids = append(ids, orderName(o))
	}
	return fmt.Sprintf("Boost's buys are stopped as of %s: the venue rejected %d orders in a row (%s), so no session buys until you start a fresh run; its sells still go. The boost is %s (a fresh run's approval states it).",
		at.UTC().Format(time.RFC3339), v.Rejections(), strings.Join(ids, ", "), state)
}

// stateName is an engine state as the owner's manual names it. A record
// that reads states Halted or Degraded and no other (event.EngineStatePayload
// and event.IncidentInForce validate it).
func stateName(state string) string {
	if state == event.EngineStateHalted {
		return "Halted"
	}
	return "Degraded"
}

// scopeOf names a Degraded state's scope, its non-empty parts only; empty
// for a Halted state, which covers the whole account.
func scopeOf(g gateState) string {
	var parts []string
	for _, p := range []struct {
		name string
		ids  []string
	}{{"instruments", g.instruments}, {"orders", event.OrderNames(g.orders, g.placed)}, {"cash", g.cash}} {
		if len(p.ids) > 0 {
			parts = append(parts, p.name+" ["+strings.Join(p.ids, ",")+"]")
		}
	}
	if g.ordersUnstated {
		parts = append(parts, event.UnstatedOrders)
	}
	if len(parts) == 0 {
		return ""
	}
	return " on " + strings.Join(parts, " and ")
}
