package report

import (
	"errors"
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// KindSellIncomplete pages an unfinished momentum sell once per session.
// Sells finish first, then buys fit the configured cash rule; a cancellation
// can leave unsold holdings (docs/manual/momentum.md, "What can go wrong";
// ADR 0026).
const KindSellIncomplete Kind = "sell-incomplete"

// IncompleteSellAlerts returns one urgent page for each released sell of a
// momentum run that is not terminal when a session closes after the session
// of its release: once per session while it stays incomplete, keyed by the
// order and the session. Orders are followed by the rule the engine applies
// to the venue's reports (event.OrderReports), so a report it refused
// completes nothing, nor one the log marks as refused (readSells). A dry-run
// release ends by its synthetic report, and a run of any other strategy has
// no such sells, so neither pages. With a refusal mark the placement check
// refuses (placementProblem), it instead returns a withheld card with no
// quantity for every sell released in paper or live mode, finished or not, from its
// release on, naming the latest session read; the reporter refuses such
// a log, so the card is the dashboard's only (docs/manual/
// alerts-and-dashboard.md, "What triggers an alert", the paragraph on a mark the
// reader cannot place; ADR 0027, note of 2026-12-17). entries are
// the log's committed records in recording order. The caller supplies the
// deployment instance, never the journal's broker account ID; empty or invalid means
// unknown and omits unit commands (ADR 0019, "Alerting";
// docs/live-trading/lessons-2026-10.md L8).
func IncompleteSellAlerts(instance string, entries []journal.Entry, strategyID string) []Alert {
	if !isMomentum(strategyID) {
		return nil
	}
	if !deploymentInstancePattern.MatchString(instance) {
		instance = ""
	}
	log := readSells(entries)
	var out []Alert
	// A mark the reader cannot place makes the orders unreadable, with no
	// verdict kept (docs/manual/alerts-and-dashboard.md, the paragraph on a
	// mark the reader cannot place; ADR 0027, note of 2026-12-17): every sell
	// sent to the venue is carded withheld, finished or not, with no quantity,
	// from its release on, so none is left without a card naming it (fail
	// closed, AGENTS.md). Its title names the latest session read, which is
	// the last close before the release until a later one closes, so it
	// never says the sell was incomplete after that session. With no session
	// close it can read, it is still given, saying so and timed by the log's
	// latest record, never dated by the zero time. A release recorded in
	// dry-run mode never pages (ADR 0026, point 3); one recorded in paper or
	// live mode is carded even if its send flag reads false, since a false
	// flag on such a release is no proof the order was not sent, and an order
	// the venue may hold is never left without a card (fail closed, AGENTS.md).
	if log.unplaced != nil {
		at := log.sessionEvent
		if log.lastSession.IsZero() && len(entries) > 0 {
			at = entries[len(entries)-1].Envelope
		}
		for _, id := range log.order {
			o, _ := log.reports.Order(id)
			if o != nil && (o.Released.Send || o.Released.Mode != event.TradingModeDryRun) {
				out = append(out, withheldSellAlert(instance, at, o, log.lastSession, log.unplaced))
			}
		}
		return out
	}
	// Only the latest session's standing pages are actionable, with the final
	// accepted quantities (CONTEXT.md, "Order lifecycle report").
	for _, id := range log.order {
		o, _ := log.reports.Order(id)
		if o != nil && !o.Terminal && log.lastSession.After(log.released[id]) {
			out = append(out, incompleteSellAlert(instance, log.sessionEvent, o, log.lastSession))
		}
	}
	return out
}

// sellLog is a momentum log's released sells read by the rule the engine
// applies to the venue's reports (event.OrderReports), and what became of
// each rebalance's buys. The buys are followed apart from the sells, in an
// order book of their own, so no buy is ever paged, counted or ended as a
// sell.
type sellLog struct {
	reports      *event.OrderReports
	released     map[string]time.Time // sell client order ID -> the session closed when it was released
	order        []string             // sells in release order
	lastSession  time.Time
	sessionEvent event.Envelope
	// unplaced is the placement check's refusal of a mark (placementProblem),
	// or nil when every mark is placed.
	unplaced error
	// ended holds each sell a venue's terminal report or a retirement ended
	// with shares unsold, by client order ID. A fill completing a sell, the
	// owner's clearance and a dry-run's synthetic cancel are not recorded.
	ended map[string]sellEnd
	// history holds each ended sell superseded by a decided momentum record
	// recorded after the sell ended, of the sell's own account and of a
	// decision session later than its own rebalance's, both as read once
	// every record is read, by client order ID: the page
	// says "the next month-end decides afresh from IBKR's holdings"
	// (docs/manual/alerts-and-dashboard.md, the sell-ended row; ADR 0026,
	// point 5, amended 2026-10-22, "once the rebalance's orders are all
	// terminal the next decision decides afresh"), so from then on it is no
	// longer current. A withheld decision, the owner's clearance, the sell's
	// own decision recorded again and a record that cannot be read supersede
	// none, and so does any record when either session is unread or was
	// recorded twice with different sessions: the shares may still be held.
	history map[string]bool
	// untold holds each ended sell, by client order ID, with such a decided
	// record after its end whose session, or its own rebalance's, cannot be
	// told: unless history, it stays current (fail closed), but that record
	// may be a later rebalance that already sold the shares, so its page no
	// longer states them as held now (ADR 0026, point 5, amended 2026-10-22;
	// docs/manual/alerts-and-dashboard.md, the sell-ended row). A history
	// page's wording takes precedence (sellEndedAlert).
	untold map[string]bool
	// retiredTags are the rebalances (released orders' Tag) with a sell
	// retired as never sent: their buy phase is never started (ADR 0026,
	// point 5, amended 2026-10-22).
	retiredTags map[string]bool
	// clearedTags are the rebalances the owner's clearance ended: the engine
	// plans nothing more for them, so a buy phase still pending is never
	// planned (ADR 0026, point 5).
	clearedTags map[string]bool
	// failed is set when the engine counted a report and then failed: it has
	// stopped, so it plans no more buys for any rebalance (ADR 0027, note of
	// 2026-12-17).
	failed bool
	// markedTwice is set when a report carries more than one mark, so
	// whether the engine counted it is unknown: it is read as counted, never
	// as uncounted, and failed is set too (ADR 0027, note of 2026-12-17).
	markedTwice bool
	// buys follows the released buys by the same rule; buyReleased holds
	// their client order IDs, so a re-recorded release is read once.
	buys        *event.OrderReports
	buyReleased map[string]bool
	// buysSent are the rebalances with a buy a venue reported on, so it was
	// sent; buysRetired counts, by rebalance, its buys retired as never sent
	// and buysRetiredLate those of them retired as session over: orders go
	// out only within their session's regular hours, and the sender retires
	// one reaching it within 5 minutes of the close with the same reason, so
	// the reason alone does not show the release came after the close (ADR
	// 0026, amendments of 2026-10-22, "an order the adapter can never send is
	// retired", 2026-12-05, "orders go out only within their session's
	// regular hours", and 2026-12-10, the 5-minute pre-close send margin).
	buysSent        map[string]bool
	buysRetired     map[string]int
	buysRetiredLate map[string]int
	// decisionSessions holds, by envelope ID, the decision session of each
	// readable Momentum decision, so an ended sell is superseded only by a
	// decision of a later session than its own rebalance's; "" marks an ID
	// recorded with two sessions, which tells no session (fail closed).
	decisionSessions map[string]string
}

// sellEnd is how a sell ended with shares unsold and the record that ended it.
type sellEnd struct {
	status     string // a lifecycle status, or "" for a retirement
	at         event.Envelope
	superseded bool // the lifecycle's stricter test of the two decisions
}

// readSells reads the log's sells, and records the placement check's refusal
// of a mark (placementProblem) in unplaced; that includes a mark beside an
// input of a type whose outcome no run records (event.RecordsRefusal), such
// as a session close, which is still read here but leaves the sells withheld
// (ADR 0027, note of 2026-12-17). A report, retirement or clearance the log
// marks as refused (journal.Refusals) ends, fills and clears nothing. Nor does
// one whose mark is damaged, which OrderLifecycles refuses the log for. A
// report the engine counted before it failed is read as counted, so no page
// asks for shares already sold to be sold again, and the log is marked failed;
// so is a report carrying more than one mark, whose count is unknown.
// OrderLifecycles refuses that log too (ADR 0027, note of 2026-12-17).
func readSells(entries []journal.Entry) sellLog {
	log := sellLog{reports: event.NewOrderReports(), released: map[string]time.Time{}, ended: map[string]sellEnd{}, history: map[string]bool{}, untold: map[string]bool{}, retiredTags: map[string]bool{}, clearedTags: map[string]bool{},
		buys: event.NewOrderReports(), buyReleased: map[string]bool{}, buysSent: map[string]bool{}, buysRetired: map[string]int{}, buysRetiredLate: map[string]int{}, decisionSessions: map[string]string{}}
	log.unplaced = placementProblem(entries)
	refusals := journal.Refusals(entries)
	var supersessions []supersession
	// An input can affect the dashboard history but cannot establish either
	// decision for the lifecycle (docs/manual/alerts-and-dashboard.md,
	// "When an incident ends"). Keep the original session ambiguity check.
	decisions := map[[2]string]bool{}
	for i, entry := range entries {
		e := entry.Envelope
		if mark, marked := refusals[i]; marked && errors.Is(mark.Damaged, journal.ErrProcessingFailed) {
			log.failed = true
		} else if marked && errors.Is(mark.Damaged, journal.ErrMoreThanOneMark) {
			log.failed, log.markedTwice = true, true
		} else if marked && event.RecordsRefusal(e.Type) {
			log.refused(e)
			continue
		}
		switch e.Type {
		case event.SessionClosedEventType:
			var p event.SessionClosedPayload
			if read(e, sessionVersions, &p) != nil {
				continue
			}
			if p.PeriodEnd.After(log.lastSession) {
				log.lastSession, log.sessionEvent = p.PeriodEnd, e
			}
		case event.OrderReleasedEventType:
			var p event.OrderReleasedPayload
			ok := read(e, releasedVersions, &p) == nil
			_, sellSeen := log.released[p.ClientOrderID]
			switch {
			case ok && p.Side == event.OrderSideBuy && !log.buyReleased[p.ClientOrderID]:
				log.buys.Release(p)
				log.buyReleased[p.ClientOrderID] = true
			case ok && p.Side == event.OrderSideSell && !sellSeen:
				log.reports.Release(p)
				log.released[p.ClientOrderID] = log.lastSession
				log.order = append(log.order, p.ClientOrderID)
			}
		case event.OrderLifecycleEventType:
			var p event.LimitOrderLifecyclePayload
			venue := entry.Kind == journal.KindInput && read(e, lifecycleVersions, &p) == nil
			if entry.Kind == journal.KindInput && !venue {
				log.refused(e)
			}
			if venue || entry.Kind == journal.KindDecision && read(e, syntheticVersions, &p) == nil {
				if log.buyReleased[p.ClientOrderID] {
					if o, err := log.buys.Lifecycle(p); err != nil {
						log.refused(e)
					} else if venue {
						log.buysSent[o.Released.Tag] = true
					}
				} else if o, err := log.reports.Lifecycle(p); err != nil {
					log.refused(e)
				} else if o.Terminal && venue {
					log.ended[p.ClientOrderID] = sellEnd{status: p.Status, at: e}
				}
			}
		case event.FillEventType:
			var p event.TargetWeightFillPayload
			if read(e, targetWeightFillVersions, &p) != nil {
				log.refused(e)
			} else if log.buyReleased[p.ClientOrderID] {
				if o, _, err := log.buys.Fill(p); err == nil {
					log.buysSent[o.Released.Tag] = true
				} else {
					log.refused(e)
				}
			} else if _, _, err := log.reports.Fill(p); err != nil {
				log.refused(e)
			}
		case event.OrderRetiredEventType:
			var p event.OrderRetiredPayload
			if read(e, retiredVersions, &p) == nil {
				if log.buyReleased[p.ClientOrderID] {
					if o, err := log.buys.Retire(p); err == nil {
						log.buysRetired[o.Released.Tag]++
						if p.Reason == event.OrderRetiredSessionOver {
							log.buysRetiredLate[o.Released.Tag]++
						}
					}
				} else if o, err := log.reports.Retire(p); err == nil {
					log.ended[p.ClientOrderID] = sellEnd{at: e}
					log.retiredTags[o.Released.Tag] = true
				}
			}
		case event.TargetsDecidedEventType:
			var p event.TargetsDecidedPayload
			if read(e, decidedVersions, &p) != nil || !isMomentum(p.StrategyID) {
				continue
			}
			session := momentumDecisionSession(p)
			if seen, ok := log.decisionSessions[e.ID]; ok && seen != session {
				session = ""
			}
			log.decisionSessions[e.ID] = session
			if p.Outcome != event.TargetsOutcomeDecided {
				continue
			}
			if entry.Kind == journal.KindDecision {
				decisions[[2]string{p.AccountID, e.ID}] = true
			}
			for id := range log.ended {
				if o, _ := log.reports.Order(id); o != nil && o.Released.AccountID == p.AccountID && o.Released.Tag != e.ID {
					supersessions = append(supersessions, supersession{sell: id, own: o.Released.Tag, next: e.ID, account: p.AccountID, decision: entry.Kind == journal.KindDecision})
				}
			}
		case event.RebalanceClearedEventType:
			if tag := applyClearance(e, log.reports); tag != "" {
				log.clearedTags[tag] = true
			}
		}
	}
	// The sessions are compared only once every record is read, so a
	// decision ID recorded with two sessions tells none whatever the order
	// of its records (docs/manual/alerts-and-dashboard.md, the sell-ended
	// row).
	for _, s := range supersessions {
		switch later, told := laterSession(log.decisionSessions[s.next], log.decisionSessions[s.own]); {
		case later:
			log.history[s.sell] = true
			if s.decision && decisions[[2]string{s.account, s.own}] {
				end := log.ended[s.sell]
				end.superseded = true
				log.ended[s.sell] = end
			}
		case !told:
			log.untold[s.sell] = true
		}
	}
	return log
}

// supersession is a decided Momentum record, by envelope ID (next), of an
// ended sell's account recorded after the sell ended under a rebalance ID
// other than the sell's own (own): it makes the sell history if its decision
// session, as finally read, is later than its own rebalance's.
type supersession struct {
	sell, own, next, account string
	decision                 bool
}

// laterSession reports whether decision session next is after own, and
// whether both sessions could be told at all. The buy phase of a rebalance
// records a copy of its own decision when a buy has no mark, so only a later
// session's decision ends a sell-ended card (docs/manual/alerts-and-dashboard.md,
// the sell-ended row); a session that is missing or unreadable on either side
// is never later (fail closed), and told is then false.
func laterSession(next, own string) (later, told bool) {
	n, errNext := time.Parse(time.DateOnly, next)
	o, errOwn := time.Parse(time.DateOnly, own)
	told = errNext == nil && errOwn == nil
	return told && n.After(o), told
}

// refused reads a venue report e the engine refused in both order books: it
// ends and fills nothing, but the order it names is never retired
// (event.OrderReports' Refused). A refused retirement or clearance changes
// nothing.
func (l *sellLog) refused(e event.Envelope) {
	l.reports.Refused(e, l.buys)
	l.buys.Refused(e, l.reports)
}

// iraHandSale applies the IRA part of "Selling by hand safely", step 5,
// after the owner has checked executions and holdings at IBKR.
const iraHandSale = "Use the IRA checks in docs/manual/states-and-kill-switch.md, 'Selling by hand safely', step 5. Sell by hand only what the rebalance still needs: for a trim, the order's original size minus every share IBKR's executions show sold since, never more than IBKR shows held now. Use the page's count only as a cross-check."

func incompleteSellAlert(instance string, at event.Envelope, o *event.ReportedOrder, session time.Time) Alert {
	r := o.Released
	left := r.Quantity - o.Filled
	day := session.UTC().Format(time.DateOnly)
	label, stop := stopUnits(instance)
	return Alert{
		Key: fmt.Sprintf("sell-incomplete:%s:%s@%s", r.ClientOrderID, day, r.AccountID), Kind: KindSellIncomplete, Lifecycle: LifecycleStanding, Severity: Urgent,
		AccountID: r.AccountID, At: at.EventTime, Standing: true,
		Title: incompleteSellTitle(label, r.InstrumentID, day, event.FormatQuantity(left, r.QuantityScale)),
		Body: fmt.Sprintf("Order %s, the rebalance's sell of %s, has not completed: the current journal shows %s of its %s shares outstanding. Sells must finish by fill or another accepted terminal event before buys are budgeted under the configured cash rule; unsold holdings may remain (docs/manual/momentum.md). To act safely: (1) %s; (2) in IBKR cancel the program's working order for this instrument and confirm no open order exists for the account from any client, including cancel-pending orders, then check this order's executions and the actual position. (3) "+iraHandSale+" (4) record the hand sale as docs/runbooks/missed-rebalance.md says: only after the manual order has filled or been canceled, start a fresh run approved with the post-sale book, then use operator rebalance-cleared to clear the carried unfinished rebalance. A fresh run carries the unfinished rebalance and withholds every month until the owner clears it (docs/manual/momentum.md; docs/runbooks/missed-rebalance.md, 'A restart mid-rebalance'); it does not plan this rebalance again. This page comes once per session while the sell is incomplete; if it then ends with shares unsold, these pages stop and one sell-ended page follows.",
			r.ClientOrderID, r.InstrumentID, event.FormatQuantity(left, r.QuantityScale), event.FormatQuantity(r.Quantity, r.QuantityScale), stop),
	}
}

// incompleteSellTitle is the one title format of an incomplete sell's page;
// count is the shares outstanding.
func incompleteSellTitle(label, instrument, day, count string) string {
	return fmt.Sprintf("%s: sell of %s incomplete after the session ending %s (%s shares outstanding)", label, instrument, day, count)
}

// withheldSellAlert is the incomplete-sell card of a log with a mark the
// reader cannot place: same key, but a title of its own naming the latest
// session read rather than a session the sell was incomplete after (its
// release may come after that close), and no quantity, no
// clearance step and no sell-ended page to follow, since the log cannot say
// whether the sell filled, ended or is still working. The reporter refuses
// such a log, so only the dashboard shows it (docs/manual/
// alerts-and-dashboard.md, "What triggers an alert", the paragraph on a mark the
// reader cannot place). A zero session means no session close was read: the
// key and title then name none, never the zero time's day.
func withheldSellAlert(instance string, at event.Envelope, o *event.ReportedOrder, session time.Time, unplaced error) Alert {
	r := o.Released
	day, keyDay := session.UTC().Format(time.DateOnly), session.UTC().Format(time.DateOnly)
	if session.IsZero() {
		day, keyDay = "(none read)", "none-read"
	}
	label, stop := stopUnits(instance)
	return Alert{
		Key: fmt.Sprintf("sell-incomplete:%s:%s@%s", r.ClientOrderID, keyDay, r.AccountID), Kind: KindSellIncomplete, Lifecycle: LifecycleStanding, Severity: Urgent,
		AccountID: r.AccountID, At: at.EventTime, Standing: true,
		Title: fmt.Sprintf("%s: sell of %s released for sending, state unverified (latest session read ending %s)", label, r.InstrumentID, day),
		Body: fmt.Sprintf("Order %s, the rebalance's sell of %s, may have filled in full, ended or still be working: the journal holds a refusal mark the reader cannot place (%v), so its orders cannot be read and no quantity is given. To act safely: (1) %s; (2) check IBKR's open orders for the account from any client, including cancel-pending orders, this order's executions and the actual position; (3) before any hand sale follow docs/manual/states-and-kill-switch.md, 'Selling by hand safely', from the start. Never edit the log. This card stays on the dashboard, dated by the latest session, while this log is the one read: a fill, a cancellation or a clearance does not end it (docs/manual/alerts-and-dashboard.md, 'the orders in the journal cannot be read').",
			r.ClientOrderID, r.InstrumentID, unplaced, stop),
	}
}

// stopUnits returns the page's label for the deployment instance and the
// step that stops its adapter, then its engine; an unknown instance names no
// unit (ADR 0019, "Alerting"; docs/live-trading/lessons-2026-10.md L8).
func stopUnits(instance string) (label, stop string) {
	if instance == "" {
		return "instance unknown", unknownInstance + "; follow that reporter's instructions to stop the account's adapter, then its engine, and confirm the stops succeeded"
	}
	return instance, fmt.Sprintf("stop the account's adapter (sudo systemctl stop %s), then its engine (sudo systemctl stop ti-engine@%s)", adapterUnitOf(instance), instance)
}
