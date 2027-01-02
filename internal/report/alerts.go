package report

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// Severity is how loudly an alert is delivered.
type Severity string

// The two severities of docs/live-trading/plan.md section 3: an urgent alert
// needs a person now, a routine one can wait for the daily read.
const (
	Urgent  Severity = "urgent"
	Routine Severity = "routine"
)

// Kind is what an alert reports.
type Kind string

// The incident types of ADR 0019's alerting: every refusal, Degraded and
// Halted, withheld decisions, missing data and heartbeat loss.
const (
	KindRefusal  Kind = "refusal"
	KindDegraded Kind = "degraded"
	KindHalted   Kind = "halted"
	KindWithheld Kind = "withheld"
	// KindRebalanceWithheld is a momentum account's month-end decision
	// withheld for any reason: it skips a whole month, not a day, so it is
	// always urgent and repeats until acknowledged
	// (docs/live-trading/lessons-2026-10.md, L11; ADR 0019, "Alerting").
	KindRebalanceWithheld Kind = "rebalance-withheld"
	// KindPickWithheld is one momentum pick withheld for the month because
	// its mark is missing; it pages until acknowledged (ADR 0026, amendment
	// of 2026-10-29).
	KindPickWithheld Kind = "pick-withheld"
	// KindSellHeldBack is a momentum account's exit or reduction skipped or
	// cut at the month-end because its shares are counted as already being
	// sold by a sell the rebalance-in-progress rule does not see; it pages
	// until acknowledged (ADR 0026, point 2.5, clarified 2026-12-15).
	KindSellHeldBack Kind = "sell-held-back"
	KindMissingData  Kind = "missing-data"
	KindHeartbeat    Kind = "heartbeat-lost"
	// KindJournalRefused is the reporter's own failure to read the journal:
	// every alert the journal holds is withheld until it reads.
	KindJournalRefused Kind = "journal-refused"
	// KindRunEnvMissing is a run.env that is missing or empty although the
	// account has run: the settings file that names the journal was lost.
	KindRunEnvMissing Kind = "run-env-missing"
	// KindHeartbeatUnchecked is the reporter's own failure to check the
	// heartbeat, such as a span the calendar does not cover.
	KindHeartbeatUnchecked Kind = "heartbeat-unchecked"
	// KindReconciliation is a reconciliation that did not match: the
	// account's book and the broker disagree, or the broker's evidence could
	// not be compared (ADR 0019).
	KindReconciliation Kind = "reconciliation"
	// KindUnacknowledged is an order to be sent that the venue has not
	// acknowledged within the configured time, and KindAcknowledged the
	// notice that one already alerted has since been acknowledged.
	KindUnacknowledged Kind = "order-unacknowledged"
	KindAcknowledged   Kind = "order-acknowledged"
	// KindRetired is the routine notice that an order the adapter never sent
	// was retired (execution.order.retired): its session was over, or the
	// owner retired it. No venue will acknowledge it, so it is never paged
	// as unacknowledged (the owner's decision of 2026-10-22).
	KindRetired Kind = "order-retired"
	// KindVenueReportUnread is a venue's report the log holds that the
	// engine did not read: it does not validate, or does not describe the
	// order it names as released. It acknowledges nothing.
	KindVenueReportUnread Kind = "venue-report-unread"
	// KindMarginAlarm is a change of the joint account's margin-cushion
	// alarm level (plan.md section 5, "A margin-cushion alarm").
	KindMarginAlarm Kind = "margin-alarm"
	// KindSaleSent, KindSaleFilled and KindSaleFailed are the steps of a sale
	// back to 98% the owner is told of (plan.md, decision D6): released to be
	// sent, each execution, and the venue ending it unfilled.
	KindSaleSent   Kind = "sale-sent"
	KindSaleFilled Kind = "sale-filled"
	KindSaleFailed Kind = "sale-failed"
	// KindSaleByHand is a sale back to 98% the owner must make by hand:
	// withheld for a reason that spends the attempt, withheld for values
	// that are not positive, or refused at the gate as broker-holding (ADR
	// 0019, amended 2026-10-15, "No order when it cannot be checked";
	// docs/manual/states-and-kill-switch.md, "Selling by hand safely").
	KindSaleByHand Kind = "sale-by-hand"
	// KindChannelRefused is a fault in the reporter's own channel
	// configuration. For an empty or malformed secret, or an unknown name,
	// that channel is set aside and the others still deliver; for a name
	// given twice in -channel, only its first entry is used and nothing is
	// set aside (alerts and dashboard, "Where alerts go").
	KindChannelRefused Kind = "channel-refused"
	// KindHistoryUnavailable is a chain of runs that cannot be followed back
	// to the first run: only the equity comparison's history is lost.
	KindHistoryUnavailable Kind = "history-unavailable"
	// KindAccountChanged is a chain of runs that ends at an intact earlier log
	// of another account: a routine note, never a page (alerts-and-dashboard.md,
	// "The history across restarts").
	KindAccountChanged Kind = "account-changed"
	// KindRestoredLogNewer is a log of the chain of runs, restored without
	// its modification time, that the engine would take for the latest
	// run at its next start.
	KindRestoredLogNewer Kind = "restored-log-newer"
)

// Alert is one incident to tell the owner about. Key names the incident:
// two alerts with the same Key are the same incident and are delivered once,
// unless Repeat is set: then the alert is sent again at the owner's interval
// until a recorded operator.alert.acknowledged names its key, which sets
// Acknowledged (ADR 0019, amended 2026-09-24, "Alerting"). PublicBody, when
// set, is the text for a public relay: it names what is in doubt and carries
// no balance.
type Alert struct {
	Key        string
	Kind       Kind
	Severity   Severity
	AccountID  string
	At         time.Time
	Title      string
	Body       string
	PublicBody string
	// NoAction marks a reconciliation alert whose own condition left the
	// account Normal with nothing withheld or stopped: it is for information
	// (Attention). Unset, the alert needs action.
	NoAction bool
	// Standing alerts survive a new channel baseline but retain once-per-key
	// delivery (ADR 0019, "Alerting"; docs/live-trading/lessons-2026-10.md, L11).
	Standing     bool
	Repeat       bool
	Acknowledged bool
	// History marks an alert no longer current: the dashboard lists it no
	// more, but a channel that has not taken it is still sent it once, so a
	// page superseded before any delivery is not lost, unless it is Ended.
	// The channel baseline alone holds it back from a channel whose state is
	// new (ADR 0019, "Alerting").
	History bool
	// Ended marks a History alert whose condition is over with nothing left
	// for the owner to do: no channel is sent it, even if none took it while
	// it lasted, or none could (docs/manual/market-data.md, "When a failed
	// reading pages you"). It is never set while the condition may still hold.
	Ended bool
	// blockedRefs are, on a history-blocked page only, the sales it names as
	// orderRefs to check, joined as its body names them, as its builder
	// took them from the log, so the state
	// at reporter start can repeat them (KindHistoryBlocked). It is never
	// stored: every firing rebuilds the alerts from the log.
	blockedRefs string
	// Lifecycle, IncidentEnded and OpenedAt are the incident's lifecycle for
	// the heartbeat (docs/manual/alerts-and-dashboard.md, "When an incident
	// ends"); they do not change delivery or the dashboard. The zero class is
	// unlisted, which IncidentOpen reports open (fail closed). IncidentEnded is
	// set only where the family's own ending record is read. OpenedAt is the
	// position in the log of the record that opened the incident: an
	// acknowledgement counts for the lifecycle only after it.
	Lifecycle     LifecycleClass
	IncidentEnded bool
	OpenedAt      int
}

// Due reports whether a is to be sent to a channel now: never delivered to
// it, or delivered last at last and, repeating and unacknowledged, at least
// every since then.
func Due(a Alert, delivered bool, last, now time.Time, every time.Duration) bool {
	return !delivered || a.Repeat && !a.Acknowledged && now.Sub(last) >= every
}

// Alerts returns the envelopes' alerts in recording order, each incident once.
// Use JournalAlerts for the engine's report verdicts. Envelopes alone
// cannot establish whether it accepted a cancellation (ADR 0027).
//
//   - Every risk.order.refused is its own incident, except that a kill-switch
//     engagement, a stale episode and a pending cash decrease alert once:
//     the gate flags the first kill-switch, stale-broker-snapshot or
//     pending-cash-decrease refusal of its engagement, episode or pending
//     difference (ADR 0026, point 3, kill switch: "alert once"; ADR 0019,
//     amendment of 2026-10-17, reading 10, and amended 2026-10-21), and an
//     unflagged one sends nothing once an earlier record of the same reason
//     in the journal carried the flag. Without that proof the journal may
//     predate the flag, so an unflagged refusal alerts as any other (ADR
//     0019, "Alerting": an alert is a safety requirement).
//
//   - A risk.sale.withheld the gate flagged opens the account's stale
//     episode and is that episode's one urgent alert, as missing data
//     (ADR 0019, amendment of 2026-10-17, reading 10, "Stale episode"); it
//     proves the gate flags stale episodes, as a flagged stale refusal does.
//
//   - A sale back to 98% the owner must make by hand pages with the hand-sale
//     steps (docs/manual/states-and-kill-switch.md, "Selling by hand
//     safely"): withheld for a reason that spends the attempt, once per
//     record; withheld for values that are not positive, once per sale; and
//     refused at the gate as broker-holding, beside its refusal alert.
//
//   - A strategy.engine.state record is an incident when its state, reason and
//     scope differ from the previous one: a repeat of the same state is the
//     same incident, and Degraded to Halted is a new one (ADR 0019). The
//     incident is keyed by its start, so a state that returns after another
//     is a new incident too.
//
//   - A Boost decision recording a re-plan withheld after the venue rejected
//     the re-planned order again is one urgent refusal incident, keyed by
//     the order (ADR 0026, point 2, "Boost", amended 2026-10-18).
//
//   - A run of consecutive withheld decisions with one reason is one
//     incident; a decided outcome ends it. A stale-account-snapshot withhold
//     whose latest account.broker.snapshot before it is a version-2 reading
//     stamped at its read time names that snapshot and the reason it states:
//     why the IBKR adapter's reading after the close could not stand for the
//     close (the owner's decision of 2026-10-18; ADR 0019, amended). A broker
//     snapshot that does not read names no reason here. Reasons that name
//     absent inputs (missing bars, stale snapshot, missing universe, missing close
//     histories) and a refusal for a missing mark are missing data; every
//     other withheld reason is a withheld decision, routine except
//     all-unaffordable, which may rest on a bad valuation, and
//     labels-missing, which may rest on a broken sector-label source; both
//     are urgent.
//
//   - A risk.reconciliation.result that degrades, halts or alerts is one
//     incident, however many components it names; the engine-state record
//     the same reconciliation caused is that incident too, not another
//     alert. A result that continues sends nothing, nor does one that
//     repeats a pending cash difference an earlier reading found, or
//     decides such a repeat: that difference paged with its first reading
//     and pages with its first decision (ADR 0019, amended 2026-10-21: one
//     difference, one reconciliation alert). The alert states the account's
//     state after the reconciliation, as the gate holds it: the record the
//     reconciliation caused, or, when it caused none (the state did not
//     move), the state already in force, from the latest engine-state record
//     or the incident a fresh run's approval carried in force. A pending
//     cash read moves no state, so its alert says the account stays in the
//     state in force, Normal when none is, and states the difference, its
//     day and when it becomes Degraded instead.
//
//   - A broker snapshot that lists open orders, net liquidation or, for the
//     margin account, Excess Liquidity as unreadable is one urgent incident
//     for the components it is the first to miss, however many (ADR 0019,
//     "An unavailable balance is not zero"). It ends, and is then History,
//     once later snapshots have read every one of them.
//
//   - A run of broker snapshot records that do not read is one urgent
//     incident, from its first record: a snapshot passed over may hold what
//     the incident above would say. It is History once a later snapshot for
//     the account reads (ADR 0015; ADR 0019, "Alerting").
//
//   - A run of a momentum account's readings after the close that could not
//     stand for the close is one urgent incident, from its first failure, and
//     is History and Ended once a reading stands; a rebalance the first
//     failure withheld is its page instead (closeReadings).
//
//   - A momentum exit or reduction skipped or cut because its shares are
//     counted as already being sold is one urgent incident, keyed by the
//     month's order (ADR 0026, point 2.5, clarified 2026-12-15).
//
// Engine-state, reconciliation, withheld monthly rebalance or pick, and
// held-back sell alerts repeat until acknowledged, except a pending cash read
// for information (Attention), which is sent once and is History and Ended
// once the difference is decided; an
// operator.alert.acknowledged anywhere in the journal acknowledges the alert
// whose key it names, provided it is for this account: the journal records an
// acknowledgement for another account with no effect. The engine journals only
// acknowledgements it could read, so one this build cannot read is a build
// mismatch and a read error.
//
// instance is the caller's deployment name, never the journal's broker
// account ID (ADR 0019, "Alerting"; docs/live-trading/lessons-2026-10.md L8).
// Momentum callers must supply it; Boost retains its fixed unit names.
// Invalid nonempty momentum names are unknown and omit unit commands.
func Alerts(envelopes []event.Envelope, instance string) ([]Alert, error) {
	return alerts(envelopes, instance, true, &closeReadings{}, journalReports{})
}

// AlertsForDashboard preserves incidents when the deployment instance is
// unknown, omitting unit commands (ADR 0019, "Alerting"). A nonempty instance
// must come from a provisioned engine folder (docs/manual/server.md); invalid
// names are treated as unknown.
func AlertsForDashboard(envelopes []event.Envelope, instance string) ([]Alert, error) {
	return alerts(envelopes, instance, false, &closeReadings{}, journalReports{})
}

func alerts(envelopes []event.Envelope, instance string, requireInstance bool, readings *closeReadings, reports journalReports) ([]Alert, error) {
	account, strategy, err := AccountOf(envelopes)
	if err != nil {
		return nil, err
	}
	if requireInstance && isMomentum(strategy) && instance == "" {
		return nil, fmt.Errorf("report: momentum alerts require an engine instance")
	}
	if requireInstance && !isMomentum(strategy) {
		instance = "boost"
	}
	if instance != "" && !deploymentInstancePattern.MatchString(instance) {
		instance = ""
	} else if requireInstance || instance != "" {
		instance = instanceOf(strategy, instance)
	}
	var out []Alert
	var lastState, runReason string
	var runStart time.Time
	reconciled := map[string]bool{}
	var details stateDetails
	acknowledged := map[string]bool{}
	caused, err := causedStates(envelopes)
	if err != nil {
		return nil, err
	}
	waiting, err := waitingSales(envelopes)
	if err != nil {
		return nil, err
	}
	// marginReadings holds the margin readings' IDs, so an alarm names the
	// record it was evaluated from for what it is.
	marginReadings := map[string]bool{}
	var inForce *gateState
	incident := incidentSale{retirements: restart.NewSaleRetirements(account)}
	// ordersUnknown holds for the rest of a run whose approval, recorded
	// before event.OperatorRunApprovedOrderScopeVersion, carried a Degraded
	// incident in force: that approval states no order scope
	// (event.IncidentInForce) and the gate restores none
	// (risklimit.Gate.RestoreIncidentState), so every state record the run
	// writes carries the incident forward without its orders, never proving
	// them none. From that version the approval states the orders and the
	// gate restores them, or states them unknown
	// (event.IncidentInForce.OrdersUnknown), which the gate freezes every
	// instrument on (gateState.ordersUnstated). It is set from the run's one
	// approval (docs/manual/restart.md, "An incident whose orders are
	// unknown").
	ordersUnknown := false
	// flagged holds each refusal reason the gate is proven to flag: a record
	// of that reason earlier in the journal carried the flag.
	flagged := map[string]bool{}
	pending := sales{}
	// A fill or terminal report naming no order this log released may
	// hide a sale under a damaged ID, even if an approval names that ID
	// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
	releasedIDs := map[string]bool{}
	// A fill ID belongs to the account. Remember the order for accepted
	// and undecided fills (risklimit.CheckFill, sales.reused).
	fillOrders := map[string]string{}
	// Only envelope-only callers lack the journal's verdict for each report
	// (orderLifecycles) and must judge fills here by the gate's rule. A fill
	// the log marks refused is undecided there, so that path never counts
	// it (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
	var engine *boostRejections
	var marks refusalMarks
	if reports.accepted == nil {
		engine = newBoostRejections(account, strategy)
		marks = refusalMarksOf(envelopes)
	}
	// paged holds the by-hand, withheld-pick and held-back pages already
	// raised: a sale withheld again for values that are not positive is the
	// same incident, as is a decision's record repeated in the journal.
	paged := map[string]bool{}
	// A missing-mark refusal and its recorded withheld pick are one page
	// (ADR 0026, amendment of 2026-10-29). Earlier journals without the pick
	// evidence retain their refusal alerts.
	withheldPicks := map[[2]string]bool{}
	// A held-back page needs the final engine state and a failed sale
	// needs late fills (docs/manual/order-lifecycle.md, "What it does").
	// After the last record, text[i] writes out[i] without moving the
	// original alert.
	text := map[int]func() Alert{}
	ownAlarms := map[int]bool{}
	heldBack := func(e event.Envelope, sell heldBackSell) {
		if key := sell.key(account); !paged[key] {
			paged[key] = true
			text[len(out)] = func() Alert { return sellHeldBackAlert(account, instance, e, sell, inForce) }
			out = append(out, Alert{Lifecycle: LifecycleRepeat})
		}
	}
	// A buy phase can append missing-mark evidence after the original
	// decision. Join it through the recorded decision session while orders
	// retain their original tags (ADR 0026, amendment of 2026-10-29).
	decisionSessions := map[string]string{}
	// notAtClose is the latest broker snapshot stamped at its read time, if
	// the latest one is: its ID and why it was not as of the close.
	var notAtClose [2]string
	// pendingInfo holds the index in out of each alert for information whose
	// cash difference still pends, by the input that found it, and
	// decreases each undecided pending decrease, while any of which the gate
	// withholds every buy (risklimit.Gate.withheldOnCash). A log starts with
	// none of either: a fresh run begins a new log. killed is the kill
	// switch as its latest record leaves it: engaged, off, or unread when
	// that record does not read.
	pendingInfo := map[string]int{}
	decreases := map[string]bool{}
	killed := killOff
	var kills killSwitchOrder
	unread := unreadableSnapshots{account: account, boost: isBoost(strategy), open: map[string]int{}}
	// readAt holds each reconciliation input's observation time, by its ID:
	// the day a pending cash read names.
	readAt := map[string]time.Time{}
	readings.account, readings.momentum = account, isMomentum(strategy)
	// boostRunSessions holds each Boost withheld run's key and the session
	// that opened it, for the decision that ends it.
	boostRunSessions := map[string]time.Time{}
	stampFrom := 0
	for i, e := range envelopes {
		// A classed alert built while reading record i-1 was opened by it;
		// one left unstamped keeps position 0, which no acknowledgement
		// ends (docs/manual/alerts-and-dashboard.md, "When an incident ends").
		stampOpened(out[min(stampFrom, len(out)):], i-1)
		stampFrom = len(out)
		out = readings.settle(out, &e)
		was := len(incident.blocked)
		incident.listed(incident.retirements.Observe(e))
		if len(incident.blocked) > was {
			out = append(out, incident.blockedAlert(e, account))
		}
		engineReads, decided := reports.accepted[i]
		if engine != nil {
			decided = !marks.names(e.ID)
			if e.Type == event.FillEventType && !decided {
				// A marked fill names its order but adds nothing to the
				// simulated gate. sales.fill still remembers its fill ID
				// because the engine may have counted it (refusalMarks).
				engine.refusedReport(e)
				engineReads = false
			} else {
				applied, err := appliedApproval(envelopes, i)
				if err != nil {
					return nil, err
				}
				engineReads = engine.readsFill(e, applied) || e.Type == event.OrderLifecycleEventType
			}
		}
		switch e.Type {
		case event.AccountSnapshotEventType:
			p, _, err := readSnapshot(e, strategy)
			readings.accountSnapshot(p.AsOf, err)
		case event.MarkRecordedEventType, event.MarkUnavailableEventType:
			readings.mark()
		case event.SessionClosedEventType:
			readings.closed(e)
		case event.ReconciliationEventType:
			// An input that does not read is passed over; its result names the day by its own time.
			var p event.ReconciliationPayload
			if read(e, reconciliationInputVersions, &p) == nil {
				readAt[e.ID] = p.AsOf
			}
		case event.MarginReadingEventType:
			marginReadings[e.ID] = true
		case event.BrokerSnapshotEventType:
			var p event.BrokerSnapshotPayload
			if err := read(e, brokerSnapshotVersions, &p); err != nil {
				out = unread.unread(out, e, err)
				continue
			}
			notAtClose = [2]string{}
			if (e.SchemaVersion == event.BrokerSnapshotReadAtVersion || e.SchemaVersion == event.BrokerSnapshotFractionalVersion) && !p.AsOfClose {
				notAtClose = [2]string{e.ID, p.NotAsOfClose}
			}
			// A snapshot the log marks (refused, failed in processing or
			// damaged), or one whose mark cannot be ruled out because a mark
			// in the log does not read, ends no page (fail toward paging;
			// ADR 0027; docs/manual/alerts-and-dashboard.md, "What triggers
			// an alert"). The marks are read as for a retirement below. On the
			// journal path one mark anywhere in the log whose input ID does
			// not read (unreadableID) counts every broker snapshot as marked,
			// on purpose: no snapshot's refusal can then be ruled out, so no
			// snapshot or close-reading page ends on that log and it repeats
			// rather than withholds. A log written before target-weight
			// rules 1.46.0 marks none.
			refused := marks.names(e.ID)
			if reports.accepted != nil {
				_, refused = reports.refusals[i]
				refused = refused || reports.misplaced[e.ID] != nil || reports.unreadableID != nil
			}
			out = unread.observe(out, e, p, refused)
			out = readings.observe(out, i, e, p, refused)
		case event.OperatorRunApprovedEventType:
			p, err := readApproval(e)
			if err != nil {
				return nil, err
			}
			// Only the approval the engine applies (appliedApproval) sets
			// the state a page's advice names; any other leaves it as it is.
			if applied, err := appliedApproval(envelopes, i); err != nil {
				return nil, err
			} else if !applied {
				continue
			}
			// An approval with no incident in force starts the run clear.
			inForce, ordersUnknown = nil, false
			incident.approved(p.IncidentInForce)
			if in := p.IncidentInForce; in != nil {
				ordersUnknown = in.State == event.EngineStateDegraded && e.SchemaVersion < event.OperatorRunApprovedOrderScopeVersion
				g := incidentState(*in)
				g.ordersUnknown = ordersUnknown
				inForce = &g
			}
		case event.ReconciliationResultEventType:
			var p event.ReconciliationResultPayload
			if err := read(e, reconciliationVersions, &p); err != nil {
				return nil, err
			}
			details.add(p)
			// A later result for a pending difference's own input decides it,
			// so its alert for information is over: explained, it needs
			// nothing, and unexplained, the Degraded alert below replaces it.
			if i, ok := pendingInfo[p.InputID]; ok && p.Action != event.ReconciliationActionAlert {
				out[i].History, out[i].Ended, out[i].IncidentEnded = true, true, true
				delete(pendingInfo, p.InputID)
			}
			if p.Action != event.ReconciliationActionAlert {
				delete(decreases, p.InputID)
			}
			if p.Action != event.ReconciliationActionContinue {
				reconciled[e.CausationID] = true
				after, ok := caused[e.CausationID]
				after.ordersUnknown = ordersUnknown && after.state == event.EngineStateDegraded
				switch {
				case p.RepeatOf != "":
				case p.Action == event.ReconciliationActionAlert:
					// A pending cash read moves no state: the account stays
					// in the state already in force (ADR 0019, amended
					// 2026-10-21).
					stays := !ok
					if stays && inForce != nil {
						after = *inForce
					}
					at, found := readAt[p.InputID]
					if !found {
						at = e.EventTime
					}
					a := pendingCashAlert(account, isBoost(strategy), e, p, at, after, stays, killed, len(decreases) > 0)
					if cashResidual(p) < 0 {
						decreases[p.InputID] = true
					}
					if a.Attention() == ForInformation {
						// For information, it ends on its own input's decision
						// or on this account's acknowledgement
						// (docs/manual/alerts-and-dashboard.md, "When an
						// incident ends"). Other pending reads repeat.
						a.Lifecycle, a.OpenedAt = LifecycleOwnOrAcknowledge, i
						pendingInfo[p.InputID] = len(out)
					}
					out = append(out, a)
				default:
					if !ok {
						after = inForce.with(p)
					}
					out = append(out, reconciliationAlert(account, isBoost(strategy), e, p, after))
				}
			}
		case event.KillSwitchEventType:
			var p event.KillSwitchPayload
			if err := read(e, killSwitchVersions, &p); err != nil {
				killed = killUnread
			} else if kills.applies(account, p) {
				killed = killOff
				if p.Engaged {
					killed = killEngaged
				}
			}
		case event.AlertAcknowledgedEventType:
			// Only an acknowledgement for this account stops the repeats
			// (ADR 0019); an unreadable one is an error, never skipped.
			var p event.AlertAcknowledgedPayload
			if err := read(e, acknowledgedVersions, &p); err != nil {
				return nil, err
			}
			if p.AccountID == account {
				acknowledged[p.AlertKey] = true
			}
		case event.OrderRefusedEventType:
			var p event.OrderRefusedPayload
			if err := read(e, refusedVersions, &p); err != nil {
				return nil, err
			}
			decision := p.Tag
			if session, ok := decisionSessions[p.Tag]; ok {
				decision = session
			}
			if p.Reason != event.RefusedMissingMark || !withheldPicks[[2]string{decision, p.InstrumentID}] {
				out = append(out, refusalAlerts(account, e, p, flagged[p.Reason])...)
			}
			if a, ok := pending.refused(account, instance, e, p, incident.adviceFor(p.Tag)); ok {
				out = append(out, a)
			}
			if p.Alert {
				flagged[p.Reason] = true
			}
		case event.SaleWithheldEventType:
			var p event.SaleWithheldPayload
			if err := read(e, saleWithheldVersions, &p); err != nil {
				return nil, err
			}
			incident.withheld(p)
			attempt := incident.adviceFor(p.Tag)
			if p.Alert {
				flagged[event.RefusedStaleBrokerSnapshot] = true
				out = append(out, staleSaleAlert(account, instance, e, p, attempt))
			}
			if a, ok := byHandAlert(account, instance, e, p, attempt); ok && !paged[a.Key] {
				paged[a.Key] = true
				out = append(out, a)
			}
		case event.MarginAlarmEventType:
			var p event.MarginAlarmPayload
			if err := read(e, marginAlarmVersions, &p); err != nil {
				return nil, err
			}
			tag, waits := waiting[e.CausationID]
			a := marginAlarmAlert(account, instance, e, p, marginReadings[p.SnapshotID], waits, incident.adviceFor(tag))
			// The account's next alarm record ends the one before; a clear
			// is a notice; another account's record ends nothing and stays
			// open (docs/manual/alerts-and-dashboard.md, "When an incident
			// ends").
			a.Lifecycle, a.OpenedAt = LifecycleOwn, i
			if p.AccountID == account {
				for j := range out {
					if ownAlarms[j] {
						out[j].IncidentEnded = true
					}
				}
				if p.Level == event.MarginAlarmClear {
					a.Lifecycle = LifecycleNotice
				}
				// Every alert is stamped with the reader's account, so the
				// record's own account marks which alarms this one may end.
				ownAlarms[len(out)] = true
			}
			out = append(out, a)
		case event.OrderPlannedEventType:
			// A plan is a decision, and the one that names a sale back to
			// 98%: one that does not read would silence that sale's sent,
			// filled and failed alerts, so it is an error, never skipped,
			// and the reporter pages that it cannot read the journal (ADR
			// 0019, "Alerting").
			var p event.OrderPlannedPayload
			if err := read(e, plannedVersions, &p); err != nil {
				return nil, err
			}
			pending.plan(p)
			incident.planned(p)
			if sell, ok := plannedHeldBack(p); ok && isMomentum(strategy) {
				heldBack(e, sell)
			}
		case event.OrderSkippedEventType:
			var p event.OrderSkippedPayload
			if err := read(e, skippedVersions, &p); err != nil {
				return nil, err
			}
			if sell, ok := skippedHeldBack(p); ok && isMomentum(strategy) {
				heldBack(e, sell)
			}
		case event.OrderRetiredEventType:
			// A retirement the log marks refused retired nothing, and no
			// later retirement of its order takes the attempt back, as the
			// operator tool reads it (restart.ReadEndState; ADR 0027, note
			// of 2026-12-17, "a refused venue report is marked in the log").
			// The journal path reads the marks as the tool does: a mark
			// beside it, damaged or not, refuses it, and so does one that
			// names it from outside its group or names no input readably,
			// where the tool refuses the log. The envelope-only reader takes
			// any mark naming it as one (fail closed, AGENTS.md).
			refused := marks.names(e.ID)
			if reports.accepted != nil {
				_, refused = reports.refusals[i]
				refused = refused || reports.misplaced[e.ID] != nil || reports.unreadableID != nil
			}
			if refused {
				incident.refusedRetirement(e)
				continue
			}
			// An input the engine refused when it does not read, so it
			// retired nothing (ADR 0015).
			var p event.OrderRetiredPayload
			if read(e, retiredVersions, &p) == nil {
				incident.retired(e.ID, p)
			}
		case event.OrderReleasedEventType:
			var p event.OrderReleasedPayload
			if err := read(e, releasedVersions, &p); err != nil {
				return nil, err
			}
			releasedIDs[p.ClientOrderID] = true
			if a, ok := pending.release(account, e, p); ok {
				pending[p.ClientOrderID].releasePage = len(out)
				out = append(out, a)
			}
		case event.FillEventType:
			// An unread fill raises no sale alert. UnreadReportAlerts
			// pages it (ADR 0019, "Alerting").
			if write, ok := pending.fill(account, e, engineReads, decided, releasedIDs, fillOrders); ok {
				text[len(out)] = write
				out = append(out, Alert{OpenedAt: i})
			}
		case event.OrderLifecycleEventType:
			var p event.LimitOrderLifecyclePayload
			// An unreadable report may have ended any released sale. A
			// terminal report the journal says the engine refused ends
			// nothing here but leaves the sale it names in doubt. The
			// envelope-only reader still pages a marked cancellation
			// without a firm remainder
			// (docs/manual/alerts-and-dashboard.md, "What triggers an alert").
			if read(e, lifecycleVersions, &p) != nil {
				for _, sl := range pending {
					if sl.released != nil {
						sl.unreconciled = true
					}
				}
				continue
			}
			// A terminal report naming no released order of the log, a plan
			// never released included, may be a released sale's under a
			// damaged ID (event.VenueReportNames; ADR 0026, point 2, "Boost",
			// clarified 2026-12-16), so every released sale is in doubt,
			// whatever its verdict.
			if p.Terminal() && !releasedIDs[p.ClientOrderID] {
				for _, sl := range pending {
					if sl.released != nil {
						sl.unreconciled = true
					}
				}
			}
			if !engineReads {
				if sl := pending[p.ClientOrderID]; sl != nil && sl.released != nil && p.Terminal() {
					sl.unreconciled = true
				}
				continue
			}
			// The envelope-only reader trusts no mark on a report: whatever
			// a mark says, the engine may have refused or counted the report
			// and the sale may have ended, so the failure still pages, with no
			// firm figure and no promise that the sale is over (fail closed,
			// AGENTS.md).
			if engine != nil && marks.names(e.ID) {
				if sl := pending[p.ClientOrderID]; sl != nil && sl.released != nil && p.Terminal() {
					sl.unreconciled, sl.markedEnd = true, true
				}
			}
			if sl := pending.lifecycle(p); sl != nil {
				attempt := incident.adviceFor(sl.planned.Tag)
				text[len(out)] = func() Alert { return sl.failureAlert(account, instance, e, p, attempt) }
				// The placeholder carries the failure's position, so the
				// written alert keeps the record that opened it
				// (docs/manual/alerts-and-dashboard.md, "When an incident ends").
				out = append(out, Alert{OpenedAt: i})
			}
		case event.EngineStateEventType:
			var p event.EngineStatePayload
			if err := read(e, engineStateVersions, &p); err != nil {
				return nil, err
			}
			g := recordedState(p)
			g.ordersUnknown = ordersUnknown && p.State == event.EngineStateDegraded
			inForce = &g
			incident.opened(e.ID)
			key := engineStateKey(p)
			if key == lastState {
				continue
			}
			lastState = key
			if e.CausationID != "" && reconciled[e.CausationID] {
				continue
			}
			shown := p
			shown.Detail = details.of(p.Detail)
			out = append(out, engineStateAlert(account, isBoost(strategy), e, shown))
		case event.TargetsDecidedEventType:
			var p event.TargetsDecidedPayload
			if err := read(e, decidedVersions, &p); err != nil {
				return nil, err
			}
			decision := e.ID
			if isMomentum(p.StrategyID) {
				decision = p.SessionPeriodEnd.Format(time.RFC3339Nano)
				decisionSessions[e.ID] = decision
			}
			for _, pick := range p.WithheldPicks {
				withheldPicks[[2]string{decision, pick.InstrumentID}] = true
				a := pickWithheldAlert(account, e, p, pick)
				if !paged[a.Key] {
					paged[a.Key] = true
					out = append(out, a)
				}
			}
			if w := p.Boost.ReplanWithheld; w.Cause != "" {
				out = append(out, rejectionAlert(account, instance, e, w, p.Boost.RejectedInARow, incident.adviceOn(p.Boost.InstrumentID, inForce)))
			}
			for i, r := range p.Boost.RejectedWhileStopped {
				nth := p.Boost.RejectionsWhileStopped - len(p.Boost.RejectedWhileStopped) + i + 1
				out = append(out, stoppedRejectionAlert(account, instance, e, r, nth, p.Boost.RejectedInARow, incident.adviceOn(p.Boost.InstrumentID, inForce)))
			}
			if p.Outcome != event.TargetsOutcomeWithheld {
				if p.Outcome == event.TargetsOutcomeDecided && p.StrategyID == event.TargetWeightStrategyBoost && p.AccountID == account {
					// A Boost decision for a later session ends every earlier
					// withheld run of the account (docs/manual/alerts-and-dashboard.md,
					// "When an incident ends"); paging is unchanged.
					for j := range out {
						if session, ok := boostRunSessions[out[j].Key]; ok && p.SessionPeriodEnd.After(session) {
							out[j].IncidentEnded = true
						}
					}
				}
				runReason = ""
				continue
			}
			// A momentum decision is monthly: each withheld month is its own
			// skipped month, keyed by its decision session even when found later.
			thisRun := p.WithheldReason
			if p.StrategyID == event.TargetWeightStrategyMomentum {
				thisRun += "@" + momentumDecisionSession(p)
			}
			if thisRun == runReason {
				continue
			}
			runReason, runStart = thisRun, e.EventTime
			a := withheldAlert(account, e, p, runStart)
			if p.StrategyID == event.TargetWeightStrategyBoost {
				a.Lifecycle, a.OpenedAt = boostRunLifecycle(p.WithheldReason), i
				boostRunSessions[a.Key] = p.SessionPeriodEnd
			}
			if p.WithheldReason == event.WithheldStaleAccountSnapshot && notAtClose[0] != "" {
				// The reason can state cash and order IDs, so the public text
				// leaves it out (owner decision 2026-10-17,
				// docs/live-trading/plan.md section 7).
				a.PublicBody = a.Body + fmt.Sprintf(" The adapter's reading after the close could not stand for the close (broker snapshot %s); the reason is in the private channel and the dashboard. It was stamped at its read time, so the session was withheld and nothing was ordered: docs/runbooks/first-paper-order.md, \"A session withheld after the close\".", notAtClose[0])
				a.Body += fmt.Sprintf(" The adapter's reading after the close could not stand for the close (broker snapshot %s): %s. It was stamped at its read time, so the session was withheld and nothing was ordered: docs/runbooks/first-paper-order.md, \"A session withheld after the close\".", notAtClose[0], notAtClose[1])
			}
			out = append(out, readings.withheld(a, p.WithheldReason))
		}
	}
	stampOpened(out[min(stampFrom, len(out)):], len(envelopes)-1)
	out = readings.settle(out, nil)
	// Settle releases against the whole log: a late fill can complete a
	// sale and a conflicting resend can dispute it. Retirement alone is
	// no end (docs/manual/alerts-and-dashboard.md, "When an incident ends").
	for _, sl := range pending {
		if sl.released != nil && sl.released.Send && sl.released.AccountID == account {
			out[sl.releasePage].IncidentEnded = sl.complete() || sl.successor
		}
	}
	for i := range out {
		if write, ok := text[i]; ok {
			opened := out[i].OpenedAt
			out[i] = write()
			out[i].OpenedAt = opened
		}
		out[i].Acknowledged = acknowledged[out[i].Key]
	}
	if reports.accepted != nil {
		out = append(out, reports.warnings(account, instance, envelopes[len(envelopes)-1].RecordedAt, pending, &incident)...)
	}
	return out, nil
}

// acknowledgeLine is the line a repeating alert ends with: the key the owner's
// acknowledgement names, and that it repeats until then.
func acknowledgeLine(key string) string {
	return " This alert repeats until you acknowledge it; acknowledge with alert key: " + key
}

// WithPhoneAcknowledgement directs the owner to the server when ntfy hides
// the key (ADR 0028, alerts-and-dashboard.md, "Account numbers on the phone").
// Callers must mask the body first.
func WithPhoneAcknowledgement(body string) string {
	return strings.ReplaceAll(body, acknowledgeLine(Redacted),
		` This alert repeats until you acknowledge it. Find the full key on the server (alerts and dashboard, "Account numbers on the phone"). Alert key: `+Redacted)
}

// informationLine is the line an open alert for information ends with: how it
// is sent, and its key.
func informationLine(key string) string {
	return " This alert is for information: it is sent once and listed in the daily summary until it clears, and a change for the worse is a new alert. Alert key: " + key
}

// gateState is the account's engine state as the gate holds it: Degraded or
// Halted, and a Degraded state's whole scope. orders are the orders the
// scope names and placed the instrument of each that the record states: each
// freezes its instrument, or every one when its own is not stated
// (event.EveryInstrumentFrozen; ADR 0019, amended 2026-09-24, "An affected
// order freezes its instrument"; fail closed, AGENTS.md), so a state naming
// one is never cash-only. ordersUnstated marks a state whose own record says
// its orders are unknown (event.IncidentInForce.OrdersUnknown): the gate was
// told so and freezes every instrument. ordersUnknown marks
// a Degraded state of a run whose approval, recorded before
// event.OperatorRunApprovedOrderScopeVersion, carried the incident in force
// with no order scope (event.IncidentInForce): its orders may be any, so it
// is never cash-only either, and the gate was given none, so the text says
// to treat their instruments as frozen rather than that the gate freezes
// them.
type gateState struct {
	state          string
	instruments    []string
	orders         []string
	placed         []event.OrderInstrument
	cash           []string
	ordersUnstated bool
	ordersUnknown  bool
}

// incidentState is the state an approval's incident in force restores, and
// recordedState the one a strategy.engine.state record states.
func incidentState(in event.IncidentInForce) gateState {
	return gateState{state: in.State, instruments: in.ScopeInstrumentIDs, orders: in.ScopeOrderIDs, placed: in.ScopeOrderInstruments,
		cash: in.ScopeCashComponents, ordersUnstated: in.OrdersUnknown}
}

func recordedState(p event.EngineStatePayload) gateState {
	return gateState{state: p.State, instruments: p.ScopeInstrumentIDs, orders: p.ScopeOrderIDs, placed: p.ScopeOrderInstruments,
		cash: p.ScopeCashComponents, ordersUnstated: p.OrdersUnknown}
}

// everyInstrumentFrozen reports whether the state's orders freeze every
// instrument (event.EveryInstrumentFrozen).
func (g gateState) everyInstrumentFrozen() bool {
	return event.EveryInstrumentFrozen(g.orders, g.placed, g.ordersUnstated)
}

// freezes reports whether the state refuses a sell of instrument, as the gate
// does (risklimit.Gate): Halted refuses every order; Degraded refuses the
// orders of its named instruments and of its named orders' instruments, or of
// every one (everyInstrumentFrozen). It fails closed to true when the
// incident's orders are unknown (unknownOrders) or its scope names nothing.
func (g gateState) freezes(instrument string) bool {
	return g.state == event.EngineStateHalted || g.ordersUnknown || g.everyInstrumentFrozen() ||
		len(g.instruments)+len(g.orders)+len(g.cash) == 0 || slices.Contains(g.instruments, instrument) ||
		slices.ContainsFunc(g.placed, func(o event.OrderInstrument) bool { return o.InstrumentID == instrument })
}

// with is the gate's state after result p when p moved nothing (ADR 0019,
// amended 2026-09-24: leaving a state is never automatic, a Degraded scope
// widens to the union and Halted overrides): g as it was, widened by p's
// scope; p's own view when no state was in force.
func (g *gateState) with(p event.ReconciliationResultPayload) gateState {
	switch {
	case p.Action == event.ReconciliationActionHalt || g != nil && g.state == event.EngineStateHalted:
		return gateState{state: event.EngineStateHalted}
	case g == nil:
		return gateState{state: event.EngineStateDegraded, instruments: p.ScopeInstrumentIDs, cash: p.ScopeCashComponents}
	}
	after := *g
	after.instruments, after.cash = sortedUnion(g.instruments, p.ScopeInstrumentIDs), sortedUnion(g.cash, p.ScopeCashComponents)
	return after
}

func sortedUnion(a, b []string) []string {
	out := slicesConcat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

// causedStates are the journal's engine-state records that an input caused,
// by that input's ID: the state a reconciliation moved the account to.
func causedStates(envelopes []event.Envelope) (map[string]gateState, error) {
	out := map[string]gateState{}
	for _, e := range envelopes {
		if e.Type != event.EngineStateEventType || e.CausationID == "" {
			continue
		}
		var p event.EngineStatePayload
		if err := read(e, engineStateVersions, &p); err != nil {
			return nil, err
		}
		out[e.CausationID] = recordedState(p)
	}
	return out, nil
}

// waitingSales is the tags, by input envelope ID, of the urgent margin alarm's
// sales back to 98% withheld because the latest broker snapshot was too
// old to size them: the attempt is unspent and the sale waits for the next
// fresh one (ADR 0019, amendment of 2026-10-17, reading 1). The engine
// stamps the alarm and the withheld sale with the one input that caused both.
func waitingSales(envelopes []event.Envelope) (map[string]string, error) {
	out := map[string]string{}
	for _, e := range envelopes {
		if e.Type != event.SaleWithheldEventType || e.CausationID == "" {
			continue
		}
		var p event.SaleWithheldPayload
		if err := read(e, saleWithheldVersions, &p); err != nil {
			return nil, err
		}
		if p.Reason == event.SaleWithheldStaleBrokerSnapshot && p.Trigger == event.SaleTriggerMarginUrgent {
			out[e.CausationID] = p.Tag
		}
	}
	return out, nil
}

// reconciliationAlert states one reconciliation's differences, the state the
// account is in after it, as the gate holds it, and what that state still
// does (ADR 0019's "Every alert states" list). Its public text names the
// instruments and cash components in doubt and no figure; evidence that could
// not be compared is described there only as that, since its reasons can
// carry cents, dollars and share counts, which go to the private body alone
// (owner decision 2026-10-17, docs/live-trading/plan.md section 7).
//
// boost reports that the account runs Boost, the margin account: only its
// text names the one sale back toward 98% (ADR 0019, amended 2026-10-15 and
// 2026-10-16: neither applies to the IRAs).
func reconciliationAlert(account string, boost bool, e event.Envelope, p event.ReconciliationResultPayload, after gateState) Alert {
	key := "reconciliation:" + e.ID + "@" + account
	when := e.EventTime.UTC().Format(time.RFC3339)
	effect := "The account is " + after.name() + ": it opens no new risk and refuses every buy; every sell continues, sized from IBKR's latest holding."
	// Cash-only wording only when the scope is known to name cash and no
	// instrument or order (ADR 0019, amended 2026-09-24); otherwise it fails
	// closed to frozen.
	if !after.cashOnly() {
		effect = "The account is " + after.name() + ": it opens no new risk and refuses buys; " + after.frozen() + degradedSale(boost, "; ") + after.otherSells() + after.unknownOrdersNote(boost)
	}
	doubt := fmt.Sprintf("an unexplained difference in [%s]", strings.Join(slicesConcat(p.ScopeInstrumentIDs, p.ScopeCashComponents), ","))
	publicDoubt := doubt
	if after.state == event.EngineStateHalted {
		effect = "The account is Halted: no order is released."
		if boost {
			effect = "The account is Halted: no order is released, except the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-15)."
		}
	}
	if p.Action == event.ReconciliationActionHalt {
		doubt = "evidence that could not be compared: " + strings.Join(p.Unverifiable, "; ")
		publicDoubt = "that the reconciliation could not be verified; see the private channel for what could not be compared"
	}
	recovery := " Leaving the state is never automatic. Recovery is a person's: docs/runbooks/reconciliation.md." + acknowledgeLine(key)
	book := "with no book recorded"
	if p.AnchorID != "" {
		book = "against the book " + p.AnchorID
	}
	return Alert{
		Key: key, Kind: KindReconciliation, Lifecycle: LifecycleRepeat, Severity: Urgent, AccountID: account, At: e.EventTime, Repeat: true,
		Title: fmt.Sprintf("%s: reconciliation %s (%s)", account, p.Classification, p.ReconciliationID),
		Body: fmt.Sprintf("Reconciliation %s at %s %s found %s. %s. %s Check the named positions and cash at the broker.%s",
			p.ReconciliationID, when, book, doubt, detailInShares(p), effect, recovery),
		PublicBody: fmt.Sprintf("Reconciliation %s at %s found %s. %s Figures are in the journal (journal-query) and the dashboard.%s",
			p.ReconciliationID, when, publicDoubt, effect, recovery),
	}
}

// detailInShares is p's detail as the owner reads it. An unexplained result
// at four-place fixed point journals each position difference in integer
// ticks, kept byte for byte so shadow replay under one rules version
// reproduces it (ADR 0016); the alert states each in shares instead, the form
// the unverifiable detail uses (ADR 0026, D7-F; docs/manual/reconciliation.md,
// "What you see"). Cash stays in cents, as journalled. Each
// unexplained position component's journalled text must be exactly one of the
// detail's "; "-separated parts; otherwise, and for every other result, the
// detail is returned unchanged, so no figure is ever invented.
func detailInShares(p event.ReconciliationResultPayload) string {
	const leadIn = "unexplained: "
	body, ok := strings.CutPrefix(p.Detail, leadIn)
	if !ok || p.Classification != event.ReconciliationUnexplained || p.QuantityScale != event.FractionalQuantityScale {
		return p.Detail
	}
	parts := strings.Split(body, "; ")
	for _, c := range p.Components {
		if c.Explained || c.Component == event.ReconciliationComponentCash {
			continue
		}
		recorded := fmt.Sprintf("%s: book %d, expected %d, broker %d (residual %+d)", c.InstrumentID, c.Book, c.Expected, c.Observed, c.Residual)
		at := -1
		for i, part := range parts {
			if part != recorded {
				continue
			}
			if at >= 0 {
				return p.Detail
			}
			at = i
		}
		if at < 0 {
			return p.Detail
		}
		residual := event.FormatQuantity(c.Residual, p.QuantityScale)
		if c.Residual > 0 {
			residual = "+" + residual
		}
		parts[at] = fmt.Sprintf("%s: book %s, expected %s, broker %s (residual %s)", c.InstrumentID,
			event.FormatQuantity(c.Book, p.QuantityScale), event.FormatQuantity(c.Expected, p.QuantityScale),
			event.FormatQuantity(c.Observed, p.QuantityScale), residual)
	}
	return leadIn + strings.Join(parts, "; ")
}

// stateDetails converts the detail of a Degraded state a reconciliation
// caused to shares. The risk gate writes that detail as "reconciliation", the
// reconciliation ID and the result's journalled detail (ADR 0019); the
// reporter states it with the result's figures in shares, as the
// reconciliation alert does (detailInShares), so one difference reads the
// same in every alert (docs/manual/reconciliation.md, "What you see").
type stateDetails struct {
	// shares maps a recorded detail to its form in shares. detailInShares
	// converts only when every position's figures match the recorded text
	// exactly at the one fractional scale, so one recorded detail always has
	// one form in shares, whichever result it came from.
	shares map[string]string
}

// add records p, a result the journal read holds.
func (d *stateDetails) add(p event.ReconciliationResultPayload) {
	shares := detailInShares(p)
	if shares == p.Detail {
		return
	}
	if d.shares == nil {
		d.shares = map[string]string{}
	}
	d.shares["reconciliation "+p.ReconciliationID+" "+p.Detail] = "reconciliation " + p.ReconciliationID + " " + shares
}

// of is detail in shares when it is exactly the risk gate's form of one
// result added, and detail unchanged otherwise: no figure is ever invented.
func (d *stateDetails) of(detail string) string {
	if converted, ok := d.shares[detail]; ok {
		return converted
	}
	return detail
}

// pendingCashAlert states a pending cash read (ADR 0019, amended
// 2026-10-21, "a cash difference the reader has not yet read"): how far the
// cash differs from the book and which way, on the New York day it was read,
// that the Flex reader has not covered that day, the state the account is in
// (it moves none: stays tells it stayed), what buys do, and when it becomes
// Degraded. A decrease withholds every buy, since it may be a withdrawal; an
// increase withholds none, sized without it. Its public text carries no
// figure (owner decision 2026-10-17, docs/live-trading/plan.md section 7).
//
// withheld reports an earlier decrease still undecided, which goes on
// withholding every buy whatever this reading found. Outside Normal, or with
// the kill switch engaged or unread, what buys do is what the gate refuses
// (refusedOutsideNormal), whichever way the cash moved. An increase on a
// Normal account with none, and the kill switch off (killOff), withholds and
// stops nothing, so it is for information: sent once, Standing
// so that a new channel is told while it pends. Every other pending read
// needs action and repeats (alerts-and-dashboard.md, "Action needed or for
// information").
func pendingCashAlert(account string, boost bool, e event.Envelope, p event.ReconciliationResultPayload, at time.Time, after gateState, stays bool, killed killSwitch, withheld bool) Alert {
	key := "reconciliation:" + e.ID + "@" + account
	residual := cashResidual(p)
	// withholds is what the cash read refuses for certain whatever the kill
	// switch is: every buy while a decrease is undecided.
	direction, buys, withholds := "an increase, like a deposit", "buys continue, sized without the increase until the reader explains it", ""
	if withheld {
		withholds = "buys are withheld while an earlier cash decrease is undecided"
	}
	if residual < 0 {
		direction, withholds = "a decrease, like a withdrawal", "buys are withheld until the reader explains it"
	}
	if withholds != "" {
		buys = withholds + ", and sells and exits continue"
	}
	detail := p.Detail
	if refused := refusedOutsideNormal(boost, after, killed, withholds); refused != "" {
		// The gate's detail states the cash read's effect on buys as if
		// nothing else refused them, so only its figures are kept.
		buys, detail = refused, withoutBuyEffect(detail)
	}
	if after.state == event.EngineStateHalted {
		// Halted overrides Degraded (ADR 0019), so the gate's closing words
		// on turning Degraded on cash do not hold: the detail keeps its
		// figures and the reader's coverage only.
		detail, _, _ = strings.Cut(detail, ", or it is Degraded on cash once ")
	}
	day := at.In(nysecalendar.NewYork).Format(time.DateOnly)
	verb := "is"
	if stays {
		verb = "stays"
	}
	// An unexplained difference is Degraded on cash: it widens a Degraded
	// scope to cash, leaves one already on cash as it is, and Halted
	// overrides it (ADR 0019; risklimit.Gate.tighten).
	becomes := "it becomes Degraded"
	switch {
	case after.state == event.EngineStateHalted:
		becomes = "it stays Halted"
	case after.state == event.EngineStateDegraded && slices.Contains(after.cash, event.ReconciliationComponentCash):
		becomes = "it remains Degraded on cash"
	case after.state == event.EngineStateDegraded:
		becomes = "its Degraded scope takes in cash"
	}
	rest := fmt.Sprintf("(%s) on %s; the Flex reader has not covered that day yet; the account %s %s; %s; %s if unexplained after the Flex reader covers %s or more than %d sessions close since, whichever comes first.",
		direction, day, verb, after.name(), buys, becomes, day, event.PendingCashReadSessions)
	if after.state == event.EngineStateDegraded && killed != killEngaged {
		// The gate was told no unknown order, so the advice to treat their
		// instruments as frozen comes with what stops them (unknownOrdersNote),
		// unless the kill switch already does.
		rest += after.unknownOrdersNote(boost)
	}
	noAction := residual > 0 && !withheld && killed == killOff && (after.state == "" || after.state == event.EngineStateNormal)
	how := acknowledgeLine(key)
	if noAction {
		how = informationLine(key)
	}
	end := " Check IBKR's activity for the transfer if you made none that day: docs/manual/reconciliation.md, \"A deposit or withdrawal you make\"." + how
	return Alert{
		Key: key, Kind: KindReconciliation, Lifecycle: LifecycleRepeat, Severity: Urgent, AccountID: account, At: e.EventTime, NoAction: noAction, Standing: noAction, Repeat: !noAction,
		Title:      fmt.Sprintf("%s: reconciliation %s (%s)", account, p.Classification, p.ReconciliationID),
		Body:       fmt.Sprintf("%s: cash differs from the book by %s %s %s Reconciliation %s: %s.%s", account, formatSize(residual), p.Currency, rest, p.ReconciliationID, detail, end),
		PublicBody: fmt.Sprintf("%s: cash differs from the book %s Figures are in the journal (journal-query) and the dashboard.%s", account, rest, end),
	}
}

// killSwitch is the kill switch as the account's latest record of it leaves
// it: off, engaged, or unread when that record does not read, so it may be
// engaged.
type killSwitch int

const (
	killOff killSwitch = iota
	killEngaged
	killUnread
)

// refusedOutsideNormal states what the gate refuses in after's state with the
// kill switch as killed, in the gate's order of checks (risklimit.Gate.Check;
// ADR 0026, points 3 and 4): Halted refuses every order, then the kill switch
// every order, both passing only the margin account's one sale back to 98%
// (boost; ADR 0019, amended 2026-10-15 and 2026-10-16); then Degraded refuses
// every buy and the orders of the instruments its scope freezes (ADR 0019,
// amended 2026-09-24), every sell sized from IBKR's latest holding. When the
// kill-switch record does not read, the switch may be engaged: the text gives
// first what is refused for certain (Degraded's refusals, or on a Normal
// account withholds, the cash read's refusal of buys, "" when it refuses
// none), then what an engaged switch would refuse. An engaged switch on an
// account not Degraded likewise follows withholds when it is not "", as
// Degraded already refuses every buy. It is "" on a
// Normal account with the kill switch off, where the cash read alone decides.
func refusedOutsideNormal(boost bool, after gateState, killed killSwitch, withholds string) string {
	all := "every order is refused: buys, sells and exits"
	if boost {
		all = "every order is refused but the one sale back to 98%: buys and every other sell"
	}
	certain := withholds
	switch {
	case after.state == event.EngineStateHalted:
		return "while it is Halted " + all
	case killed == killEngaged:
		engaged := "the kill switch is engaged, so " + all
		if withholds == "" || after.state == event.EngineStateDegraded {
			return engaged
		}
		return withholds + "; " + engaged
	case after.state == event.EngineStateDegraded && after.cashOnly():
		certain = "while it is Degraded every buy is refused, and every sell continues, sized from IBKR's latest holding"
	case after.state == event.EngineStateDegraded:
		certain = "while it is Degraded every buy is refused; " + after.frozen() + degradedSale(boost, "; ") + strings.TrimSuffix(after.otherSells(), ".")
	}
	if killed != killUnread {
		if after.state == event.EngineStateDegraded {
			return certain
		}
		return ""
	}
	unread := "the kill switch's latest record cannot be read, so it may be engaged, and if it is, " + all
	if certain == "" {
		return unread
	}
	return certain + "; " + unread
}

// withoutBuyEffect is the risk gate's pending-cash-read detail without the
// effect on buys it gives after the direction, which holds only on a Normal
// account with the kill switch off (risklimit.PendingCashDirection). It cuts
// the gate's own effect texts; a detail carrying neither is cut to its first
// clause, the figures of the difference, when it has the gate's
// "pending-cash-read: " lead-in and a "; " after them, and is otherwise
// replaced by a fixed text pointing to the journal, so an effect worded
// otherwise is never kept (AGENTS.md, fail closed on unknown).
func withoutBuyEffect(detail string) string {
	for _, effect := range []string{risklimit.PendingCashIncreaseEffect, risklimit.PendingCashDecreaseEffect} {
		if strings.Contains(detail, ": "+effect) {
			return strings.Replace(detail, ": "+effect, "", 1)
		}
	}
	if first, _, found := strings.Cut(detail, "; "); found && strings.HasPrefix(first, "pending-cash-read: ") {
		return first
	}
	return "pending-cash-read (detail in the journal)"
}

// cashResidual is the cash p found unexplained, in cents.
func cashResidual(p event.ReconciliationResultPayload) int64 {
	var residual int64
	for _, c := range p.Components {
		if c.Component == event.ReconciliationComponentCash {
			residual = c.Residual
		}
	}
	return residual
}

// killSwitchOrder is the time the last kill-switch record the gate applied
// states.
type killSwitchOrder struct{ last time.Time }

// applies reports whether the gate applies p, a record that validates, and
// remembers it if so: one for another account, or stating a time before the
// last applied, is journalled but refused and changes nothing
// (risklimit.Gate.SetKillSwitch). Callers give it every such record, in order.
func (k *killSwitchOrder) applies(account string, p event.KillSwitchPayload) bool {
	if p.AccountID != account || p.AsOf.Before(k.last) {
		return false
	}
	k.last = p.AsOf
	return true
}

// name is the state as the alert names it: Normal, Halted, or Degraded on
// the scope's non-empty parts (a Degraded record and an incident in force
// always name a scope: ADR 0019, amended 2026-09-24).
func (g gateState) name() string {
	switch g.state {
	case event.EngineStateHalted:
		return "Halted"
	case event.EngineStateDegraded:
		var parts []string
		if len(g.instruments) > 0 {
			parts = append(parts, "instruments ["+strings.Join(g.instruments, ",")+"]")
		}
		if len(g.orders) > 0 {
			parts = append(parts, "orders ["+strings.Join(event.OrderNames(g.orders, g.placed), ",")+"]")
		}
		if len(g.cash) > 0 {
			parts = append(parts, "cash ["+strings.Join(g.cash, ",")+"]")
		}
		if g.ordersUnstated {
			parts = append(parts, event.UnstatedOrders)
		}
		if g.ordersUnknown {
			parts = append(parts, unknownOrders)
		}
		if len(parts) == 0 {
			return "Degraded on a scope the journal does not name"
		}
		return "Degraded on " + strings.Join(parts, " and ")
	}
	return "Normal"
}

// unknownOrders names the orders of an incident in force that an approval
// recorded before event.OperatorRunApprovedOrderScopeVersion carried: it
// states none (event.IncidentInForce), so they are any it named.
const unknownOrders = "any orders the incident in force named"

// cashOnly reports that the state is known to name cash and no instrument
// or order, the only scope under which every sell continues (ADR 0019,
// amended 2026-09-24, "A cash-only discrepancy names no instrument").
func (g gateState) cashOnly() bool {
	return len(g.instruments)+len(g.orders) == 0 && !g.ordersUnknown && !g.ordersUnstated && len(g.cash) > 0
}

// frozen states what a Degraded state that is not cash-only freezes: every
// instrument while its orders are unstated or one is on no stated instrument
// (everyInstrumentFrozen), otherwise its named instruments and its named
// orders' (ADR 0019, amended 2026-09-24, "An affected order freezes its
// instrument"); and, when its orders are
// unknown, that the instruments of any it named are to be treated as frozen,
// never that the gate freezes them, since the gate was given none
// (unknownOrdersNote).
func (g gateState) frozen() string {
	var parts []string
	switch {
	case g.ordersUnstated:
		parts = append(parts, "every instrument is frozen until the incident is cleared, since its orders are unknown")
	case g.everyInstrumentFrozen():
		parts = append(parts, "every instrument is frozen while an order is named")
	case len(g.orders) > 0 && len(g.instruments) > 0:
		parts = append(parts, "the named instruments and the instruments of the named orders are frozen")
	case len(g.orders) > 0:
		parts = append(parts, "the instruments of the named orders are frozen")
	case len(g.instruments) > 0:
		parts = append(parts, "the named instruments are frozen")
	}
	if g.ordersUnknown {
		treat := "treat the instruments of " + unknownOrders + " as frozen"
		if len(parts) > 0 {
			treat += " too"
		}
		parts = append(parts, treat)
	}
	if len(parts) == 0 {
		// A scope that names nothing freezes every instrument, as freezes
		// fails closed.
		return "every instrument is to be treated as frozen, since its scope names none"
	}
	return strings.Join(parts, "; ")
}

// otherSells states what the sells outside the frozen instruments do: they
// continue, unless its orders freeze every instrument
// (everyInstrumentFrozen) or its scope names nothing (freezes), so no other
// sell goes.
func (g gateState) otherSells() string {
	if g.everyInstrumentFrozen() || g.scopeless() {
		return "no other sell goes."
	}
	return "sells of other instruments continue."
}

// scopeless reports that the state names no instrument, order or cash
// component and its orders are neither unstated nor unknown, a Degraded
// record that should not occur (name), which freezes treats as freezing
// every instrument.
func (g gateState) scopeless() bool {
	return len(g.instruments)+len(g.orders)+len(g.cash) == 0 && !g.ordersUnstated && !g.ordersUnknown
}

// unknownOrdersNote is the sentence that follows the effect when the
// state's orders are unknown: the approval, recorded before
// event.OperatorRunApprovedOrderScopeVersion, states none
// (event.IncidentInForce) and the gate restores none
// (risklimit.Gate.RestoreIncidentState), so the engine's own sells of their
// instruments may continue. It says what the kill switch would stop: every
// order of the account, every sell included, except, in the margin account
// alone (boost), the one sale back toward 98% (ADR 0026, point 3, the kill
// switch's row; ADR 0019, amended 2026-10-16), and nothing already at IBKR
// (docs/runbooks/reconciliation.md, "First, in every case", step 4). The
// effect already says to treat those instruments as frozen (frozen), so this
// does not say it again. It names where the orders are recorded: every
// strategy.engine.state record of the incident from the one whose ID is the
// incident's (risklimit.Gate.move) onward, in the run log where it opened
// and in every later run's log up to this one, since each carried run keeps
// the incident's ID (risklimit.Gate.RestoreIncidentState) and may write
// records of its own, and a later record widens a Degraded scope (ADR 0019,
// amended 2026-09-24); journal-query operator shows the incident's ID on the
// approved run's log (docs/manual/operator.md, "Seeing what was recorded").
// It invents no order ID.
func (g gateState) unknownOrdersNote(boost bool) string {
	if !g.ordersUnknown {
		return ""
	}
	sale := ""
	if boost {
		sale = ", except the one sale back toward 98%"
	}
	return " The approval that carried the incident in force records none of its orders, so this run's gate was not told them: " +
		"the engine's own sells of their instruments may continue. " +
		"To stop them, engage the kill switch (docs/runbooks/reconciliation.md, \"First, in every case\", step 4): it refuses every order of the account, every sell included" + sale +
		", and cancels nothing already at IBKR, which you cancel in IBKR's own app. " +
		"The orders are the scope_order_ids of the incident's strategy.engine.state records from the one whose ID is the incident's onward, " +
		"in the run log where the incident opened and in every later run's log up to this one, since a later record widens the scope; " +
		"journal-query operator on this run's log shows the incident's ID."
}

// formatSize prints cents as their size in dollars, without a sign. It drops
// event.FormatCents' minus sign rather than negating first, so math.MinInt64,
// whose negation overflows back to itself, prints its true size rather than a
// negative "decrease" (docs/manual/reconciliation.md, "A deposit or
// withdrawal you make"). Every other value prints exactly as event.FormatCents
// of its absolute value.
func formatSize(cents int64) string { return strings.TrimPrefix(event.FormatCents(cents), "-") }

func slicesConcat(a, b []string) []string { return append(append([]string{}, a...), b...) }

// refusalAlerts states one refusal. flags reports that the journal has
// proven the gate flags refusals of this reason; only then is an unflagged
// kill-switch, stale-broker-snapshot or pending-cash-decrease refusal a
// repeat that sends nothing.
func refusalAlerts(account string, e event.Envelope, p event.OrderRefusedPayload, flags bool) []Alert {
	once := p.Reason == event.RefusedKillSwitch || p.Reason == event.RefusedStaleBrokerSnapshot || p.Reason == event.RefusedPendingCashDecrease
	if once && !p.Alert && flags {
		return nil
	}
	out := []Alert{{
		Key: "refusal:" + e.ID, Kind: KindRefusal, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: order refused (%s)", account, p.Reason),
		Body: fmt.Sprintf("Risk gate refused %s %s %s, limit %.2f, order %s: %s. %s",
			p.Side, event.FormatQuantity(p.Quantity, p.QuantityScale), p.InstrumentID, p.LimitPrice, p.ClientOrderID, p.Reason, p.Detail),
	}}
	if p.Reason == event.RefusedMissingMark {
		out = append(out, Alert{
			Key: "missing-data:mark:" + e.ID, Kind: KindMissingData, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
			Title: fmt.Sprintf("%s: no recorded mark for %s", account, p.InstrumentID),
			Body:  fmt.Sprintf("The gate had no market.mark.recorded for %s, so order %s was refused.", p.InstrumentID, p.ClientOrderID),
		})
	}
	return out
}

// staleSaleAlert states the withheld sale that opened the account's stale
// episode: the sale was not placed, so the owner may need to act by hand. Its
// attempt is unspent, so the program can still sell from the next good
// snapshot, and the page gives the stops before any hand sale
// (docs/manual/states-and-kill-switch.md, "Selling by hand safely", step 1).
// On a blocked history it gives the sale-pending tail in place of the stops,
// since a stop would strand the sale still to be decided.
func staleSaleAlert(account, instance string, e event.Envelope, p event.SaleWithheldPayload, attempt attemptAdvice) Alert {
	steps := handSaleSteps(account, instance, attempt)
	if attempt.blocked() {
		steps = salePendingTail(attempt.checkRefs)
	}
	return Alert{
		Key: "missing-data:sale-withheld:" + e.ID, Kind: KindMissingData, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: sale of %s withheld (%s)", account, p.InstrumentID, p.Reason),
		Body: fmt.Sprintf("The %s sale back to 98%% of %s (%s, order %s) was not placed: %s. %s. Later stale refusals of this episode send nothing more; check the Gateway and the adapter. It is not an attempt: the program can still sell, from the next good IBKR snapshot, while what fired the sale is in force. %s",
			p.Kind, p.InstrumentID, p.Trigger, p.ClientOrderID, p.Reason, p.Detail, steps),
	}
}

func engineStateKey(p event.EngineStatePayload) string {
	scope := strings.Join(p.ScopeInstrumentIDs, ",") + "|" + strings.Join(p.ScopeOrderIDs, ",") + "|" + strings.Join(p.ScopeCashComponents, ",")
	// What the orders freeze is part of the state; a record that states
	// neither keeps the key it always had.
	for _, o := range p.ScopeOrderInstruments {
		scope += "|" + o.OrderID + "@" + o.InstrumentID
	}
	if p.OrdersUnknown {
		scope += "|orders-unknown"
	}
	return "engine-state:" + p.State + ":" + p.Reason + ":" + scope
}

// engineStateAlert states what the system is still and no longer doing, per
// ADR 0019's "Every alert states" list, as far as the record itself knows.
// boost reports that the account runs Boost, the margin account: only its
// text names the one sale back toward 98% (ADR 0019, amended 2026-10-15 and
// 2026-10-16: neither applies to the IRAs).
//
// A reconciliation's own state record is announced by its reconciliation
// alert, so this text is mostly a risk gate's: its scope is what the gate
// froze (ADR 0026, point 3), and only a reconciliation's scope is "what
// differed". Each reason points at the runbook that recovers it.
//
// Its key is the state, reason and scope with the incident's start, so a
// state that returns after another is a new incident, never one already
// delivered.
func engineStateAlert(account string, boost bool, e event.Envelope, p event.EngineStatePayload) Alert {
	kind := KindHalted
	exception := ""
	if boost {
		exception = "; the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent is the only exception (ADR 0019 amendment, 2026-10-15)"
	}
	body := fmt.Sprintf("Engine halted since %s: %s. %s. Whole engine. It places no new orders%s. Recovery is a person's: %s.",
		e.EventTime.UTC().Format(time.RFC3339), p.Reason, p.Detail, exception, stateRunbook(p.Reason))
	if p.State == event.EngineStateDegraded {
		kind = KindDegraded
		label := "Scope:"
		switch p.Reason {
		case event.EngineStateReasonReconciliationUnexplained:
			label = "What differed:"
		case event.EngineStateReasonRiskLimitBreached:
			label = "The risk gate refused an order that broke a hard limit; the order-refused alert names it. Scope:"
		}
		orders := strings.Join(event.OrderNames(p.ScopeOrderIDs, p.ScopeOrderInstruments), ",")
		if p.OrdersUnknown {
			orders = strings.Join(slicesConcat(event.OrderNames(p.ScopeOrderIDs, p.ScopeOrderInstruments), []string{event.UnstatedOrders}), ",")
		}
		body = fmt.Sprintf("Engine degraded since %s: %s. %s. %s instruments [%s], orders [%s], cash [%s]. Account: %s. %s Recovery is a person's: %s.",
			e.EventTime.UTC().Format(time.RFC3339), p.Reason, p.Detail, label,
			strings.Join(p.ScopeInstrumentIDs, ","), orders, strings.Join(p.ScopeCashComponents, ","),
			account, degradedEffect(p, boost), stateRunbook(p.Reason))
	}
	key := engineStateKey(p) + ":" + e.EventTime.UTC().Format(time.RFC3339Nano) + "@" + account
	return Alert{Key: key, Kind: kind, Lifecycle: LifecycleStanding, Severity: Urgent, AccountID: account, At: e.EventTime, Repeat: true,
		Title: fmt.Sprintf("%s: engine %s (%s)", account, p.State, p.Reason), Body: body + acknowledgeLine(key)}
}

// stateRunbook is the runbook section that recovers a state of reason: the
// reconciliation runbook for a reconciliation's, the halted-account runbook
// for the risk gate's (docs/manual/states-and-kill-switch.md, "The account's
// state").
func stateRunbook(reason string) string {
	if reason == event.EngineStateReasonReconciliationUnexplained || reason == event.EngineStateReasonReconciliationUnverifiable {
		return "docs/runbooks/reconciliation.md, \"First, in every case\""
	}
	return "docs/runbooks/halted-account.md, \"First, in every case\""
}

// degradedEffect states what a Degraded account withholds and what still
// goes, as the risk gate applies it (ADR 0026, point 4, "Degraded"): every
// buy is refused; an instrument the scope names, or an order's instrument
// (ADR 0019, amended 2026-09-24, "An affected order freezes its
// instrument"), is frozen, except for the one sale back toward 98% the
// margin account keeps on the instrument Boost holds (ADR 0019, amended
// 2026-10-16, which does not apply to the IRAs); sells of every other
// instrument continue, sized from IBKR's latest holding, unless the scope's
// orders freeze every instrument (event.EveryInstrumentFrozen). A cash-only scope
// names no instrument, so every sell continues (ADR 0019, amended
// 2026-09-24, "A cash-only discrepancy names no instrument").
func degradedEffect(p event.EngineStatePayload, boost bool) string {
	g := recordedState(p)
	if g.cashOnly() {
		return "Withheld: every buy. Still going: every sell, sized from IBKR's latest holding."
	}
	frozen := "the named instruments"
	switch {
	case g.ordersUnstated:
		return "Withheld: every buy, and every order on every instrument until the incident is cleared, since its orders are unknown" + degradedSale(boost, ". ") + "Still going: no other sell."
	case g.everyInstrumentFrozen():
		return "Withheld: every buy, and every order on every instrument while an order is named" + degradedSale(boost, ". ") + "Still going: no other sell."
	case len(g.orders) > 0 && len(g.instruments) > 0:
		frozen = "the named instruments and the instruments of the named orders"
	case len(g.orders) > 0:
		frozen = "the instruments of the named orders"
	}
	return "Withheld: every buy, and every order on " + frozen + degradedSale(boost, ". ") + "Still going: sells of other instruments, sized from IBKR's latest holding."
}

// degradedSale is the exception a Degraded account's frozen instruments
// carry, followed by end: for Boost's margin account, the one sale back
// toward 98% on the instrument Boost holds (ADR 0026, point 4, "Degraded";
// ADR 0019, amended 2026-10-16); for an IRA, none.
func degradedSale(boost bool, end string) string {
	if !boost {
		return end
	}
	return ", except, on the instrument Boost holds, the one sale back toward 98% when Boost's exit fires or the margin alarm is urgent (ADR 0019 amendment, 2026-10-16)" + end
}

// deploymentInstancePattern restricts caller-supplied deployment names before
// naming units (ADR 0019, "Alerting"). Invalid names remain unknown and never
// enter commands, whether supplied by the reporter flag or dashboard folder.
var deploymentInstancePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// instanceOf selects the deployment instance for alert commands (ADR 0019,
// "Alerting"; docs/live-trading/lessons-2026-10.md L8). Momentum callers supply
// the reporter flag or a provisioned dashboard directory, never a journal
// account ID; Boost retains its fixed deployment name.
func instanceOf(strategyID, instance string) string {
	if strategyID == event.TargetWeightStrategyMomentum {
		return instance
	}
	return "boost"
}

// unknownInstance directs readers to the account's reporter for deployment
// identity before acting (ADR 0019, "Alerting"; docs/manual/server.md).
const unknownInstance = "instance unknown: run the reporter for the account to get the exact units"

// adapterUnitOf is the adapter unit of an engine instance: Boost keeps its own
// unit, an IRA runs an instance of the adapter template.
func adapterUnitOf(instance string) string {
	if instance == "boost" {
		return "ti-adapter-boost"
	}
	return "ti-adapter@" + instance
}

// handSaleSteps is the hand-sale procedure for the account while a program sale may be
// working (docs/manual/states-and-kill-switch.md, "Selling by hand safely"):
// the program plans Boost's exit again at each decided session while it is
// due, a hand sale placed after the last IBKR snapshot is not counted until a
// snapshot lists it, and the kill switch does not stop the sale back to 98%,
// so the owner stops the adapter, then the engine, before selling by hand
// (one command per unit, so a failed adapter stop ends the procedure before
// the engine is stopped; the adapter unit declares After= the engine, the
// engine unit declares nothing about the adapter, so one command would order
// the stops but not end on a failure). The fresh run's approval states the
// book after the sale: no fill of a hand sale is committed, so the previous
// close adjusted by the fills is not the book, and a first reading that is
// not the book halts the account as unverifiable (ADR 0019, amended
// 2026-10-18).
//
// The units are named by the engine instance, not by the account it
// decides, which the journal records: the steps come only from Boost's
// rejections and the sale back to 98%, which only the margin account makes
// (ADR 0019, amended 2026-10-15), and Boost runs as ti-engine@boost with
// ti-adapter-boost, the only adapter unit, wired to that engine's socket and
// log, whatever account its configuration decides (the shipped one decides
// "joint"; deploy/systemd, docs/manual/server.md). The approval names the
// account, and attempt says whether it takes -sale-attempted. It runs as
// ti-trader, the only user that reads the engine's folder (docs/manual/
// operator.md).
//
// On a blocked history (attemptAdvice.blocked) the steps are the refusal
// alone (refusalSteps): no cancel, sale, approval or restart step.
func handSaleSteps(account, instance string, attempt attemptAdvice) string {
	if attempt.blocked() {
		return refusalSteps(instance, attempt.checkRefs)
	}
	if instance == "" {
		return unknownInstance + ". Before selling by hand, follow the reporter's instructions to stop the account's adapter, then its engine, and confirm the stops succeeded (docs/manual/states-and-kill-switch.md, 'Selling by hand safely')."
	}
	adapter, engine := adapterUnitOf(instance), "ti-engine@"+instance
	return fmt.Sprintf("Before you sell anything by hand, stop the adapter, then the engine: sudo systemctl stop %[2]s, then sudo systemctl stop %[3]s (two commands, so a failed adapter stop ends the procedure before the engine is stopped); if the first fails, stop there and read journalctl -u %[2]s before going on. The kill switch is not enough, because it does not stop the sale back to 98%%. Then cancel every open order on the instrument, the program's and any of your own, in IBKR's app, and confirm there that none is open, cancel-pending included; only then sell. Start the fresh run you approve only once your sale has filled or been cancelled; its approval states the book as it is after your sale (sudo -u ti-trader operator approve -log <previous run's log> -account %[1]s -by <you> -positions SYM=shares,... -cash <IBKR's TotalCashValue> -currency USD -out <approval>), typed right after reading the book in IBKR, or the fresh run's first reading is not the book it is compared with and the account halts as unverifiable. %[4]s Then start the adapter only after the fresh run's engine is running; never resume the stopped run: a resumed engine hands the adapter an order it had released but never sent, and the adapter sends it beside your sale.", account, adapter, engine, attempt.text)
}

// refusalSteps is what a page says to do on a blocked history where the
// program will not make the sale: a listing after an earlier sale of the
// incident could name it, so that sale may have reached IBKR and the
// operator tool refuses approval from the log (ADR 0019, amended 2026-10-17,
// reading 4). The owner stops the adapter, then the engine, as in "Selling
// by hand safely", step 1, keeps both stopped, checks IBKR by orderRef for
// the earlier sales refs before touching any order, since a cancel could hit
// that sale or the evidence of it, and raises it (docs/manual/restart.md, "A
// listing that could name the sale"). With no instance the stops come from
// the reporter, and the refusal and check need no unit names.
func refusalSteps(instance string, refs []string) string {
	tail := "An earlier sale may have reached IBKR, so treat the attempt as spent: approval from this history is blocked. Keep the adapter and engine stopped, check IBKR open orders and executions by orderRef for " + strings.Join(refs, ", ") + ", and raise it (docs/manual/restart.md, \"A listing that could name the sale\"). Do not resume the stopped run: a resumed engine hands the adapter any order it had released but never sent, and the adapter sends it."
	if instance == "" {
		return unknownInstance + ". Follow the reporter's instructions to stop the account's adapter, then its engine, and confirm the stops succeeded. " + tail
	}
	adapter, engine := adapterUnitOf(instance), "ti-engine@"+instance
	return fmt.Sprintf("Stop the adapter, then the engine: sudo systemctl stop %[1]s, then sudo systemctl stop %[2]s (two commands, so a failed adapter stop ends the procedure before the engine is stopped); if the first fails, stop there and read journalctl -u %[1]s before going on. The kill switch is not enough, because it does not stop the sale back to 98%%. %[3]s", adapter, engine, tail)
}

// rejectionAlert states the rejection that brought the account's Boost
// orders rejected in a row to two, whatever their targets, after the other
// rejection the decision names (ADR 0026, point 2, "Boost", amended
// 2026-10-18): the program sends no more buys for
// the account until the owner finds the reason and approves a fresh run,
// while its sells, Boost's exit and the margin alarm's sale back to 98%,
// still go (ADR 0026, point 4), so a sale by hand follows the hand-sale
// procedure. On a blocked history no fresh run can start from the log and
// those sells may still go out, so the page gives no stop and no approval,
// only the sale-pending tail (ADR 0019, amended 2026-10-17, reading 4).
func rejectionAlert(account, instance string, e event.Envelope, w event.BoostReplan, inARow []event.BoostRejectedOrder, attempt attemptAdvice) Alert {
	after := ""
	for _, o := range inARow {
		if o.ClientOrderID != w.ClientOrderID {
			after = " after order " + orderName(o)
		}
	}
	a := Alert{
		Key: "replan-withheld:" + w.ClientOrderID + "@" + account, Kind: KindRefusal, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: order %s rejected, two orders in a row; Boost buys stopped", account, w.ClientOrderID),
		Body: fmt.Sprintf("IBKR rejected order %s (%d of %d shares filled)%s, and has now rejected two orders in a row for this account. The program sends no more buys for this account, whatever the target does, until you start a fresh run. Its sells still go: Boost's exit, tried again at each session while it is due, and the margin alarm's sale back to 98%%. %s Find why IBKR rejects the orders in IBKR's order log (journal-query orders lists the rejections), fix it, then approve a fresh run (sudo -u ti-trader operator approve, adding -clear-incident if the run also ended in an incident).",
			w.ClientOrderID, w.Filled, w.Released, after, handSaleSteps(account, instance, attempt)),
	}
	if attempt.blocked() {
		a.Body = fmt.Sprintf("IBKR rejected order %s (%d of %d shares filled)%s, and has now rejected two orders in a row for this account. The program sends no more buys for this account, whatever the target does, until you start a fresh run. Its sells still go: Boost's exit, tried again at each session while it is due, and the margin alarm's sale back to 98%%. %s",
			w.ClientOrderID, w.Filled, w.Released, after, noFreshRun(attempt.checkRefs))
	}
	return a
}

// noFreshRun closes a rejection page on a blocked history: the rejections
// are still found and fixed, but no fresh run can start from the log, and
// the program's sells still go, so the page ends with the sale-pending tail.
func noFreshRun(refs []string) string {
	return "Find why IBKR rejects the orders in IBKR's order log (journal-query orders lists the rejections) and fix it. No fresh run can start from this log. " + salePendingTail(refs)
}

// stoppedRejectionAlert states an order the venue rejected after the stop,
// the nth since it: a sell sent while buys are stopped, which is planned
// again at each decided session while it is due, or an order released
// before the stop; it names the two rejections that stopped buys (ADR 0026,
// points 2, "Boost", amended 2026-10-18, and 4). On a blocked history it
// closes as rejectionAlert does.
func stoppedRejectionAlert(account, instance string, e event.Envelope, r event.BoostReplan, nth int, inARow []event.BoostRejectedOrder, attempt attemptAdvice) Alert {
	stoppedBy := ""
	if len(inARow) > 0 {
		names := make([]string, len(inARow))
		for i, o := range inARow {
			names[i] = orderName(o)
		}
		stoppedBy = " Buys were stopped by the rejections of orders " + strings.Join(names, " and ") + "."
	}
	a := Alert{
		Key: "rejected-while-stopped:" + r.ClientOrderID + "@" + account, Kind: KindRefusal, Lifecycle: LifecycleAcknowledge, Severity: Urgent, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: order %s rejected: another rejection while Boost's buys are stopped (%s since the stop)", account, r.ClientOrderID, ordinal(nth)),
		Body: fmt.Sprintf("IBKR rejected order %s (%d of %d shares filled): another rejection while Boost's buys are stopped, the %s since the stop.%s A rejected sell, such as Boost's exit, is planned again at the next decided session while it is due; the program still sends no buy for this account until you start a fresh run. %s Find why IBKR rejects the orders in IBKR's order log (journal-query orders lists the rejections), fix it, then approve a fresh run (sudo -u ti-trader operator approve, adding -clear-incident if the run also ended in an incident).",
			r.ClientOrderID, r.Filled, r.Released, ordinal(nth), stoppedBy, handSaleSteps(account, instance, attempt)),
	}
	if attempt.blocked() {
		a.Body = fmt.Sprintf("IBKR rejected order %s (%d of %d shares filled): another rejection while Boost's buys are stopped, the %s since the stop.%s A rejected sell, such as Boost's exit, is planned again at the next decided session while it is due; the program still sends no buy for this account until you start a fresh run. %s",
			r.ClientOrderID, r.Filled, r.Released, ordinal(nth), stoppedBy, noFreshRun(attempt.checkRefs))
	}
	return a
}

// orderName writes a Boost order rejected in a row by its client order ID
// and, when known, IBKR's own ID for it, by which IBKR's order log lists it.
func orderName(o event.BoostRejectedOrder) string {
	if o.VenueOrderID == "" {
		return o.ClientOrderID
	}
	return fmt.Sprintf("%s (IBKR order %s)", o.ClientOrderID, o.VenueOrderID)
}

// ordinal writes n as 1st, 2nd, 3rd, 4th, ..., 11th, 12th, 13th, 21st.
func ordinal(n int) string {
	suffix := "th"
	switch n % 10 {
	case 1:
		suffix = "st"
	case 2:
		suffix = "nd"
	case 3:
		suffix = "rd"
	}
	if n%100 >= 11 && n%100 <= 13 {
		suffix = "th"
	}
	return fmt.Sprintf("%d%s", n, suffix)
}

// boostRunLifecycle is a Boost withheld or missing-data run's lifecycle
// class: it ends on a later decided session or on this account's
// acknowledgement, except that a run withheld for want of trend history,
// routine while the history fills, is a notice. Only that reason is
// excluded, so any reason added later is open (docs/manual/alerts-and-dashboard.md,
// "When an incident ends").
func boostRunLifecycle(reason string) LifecycleClass {
	if reason == event.WithheldInsufficientTrendHistory {
		return LifecycleNotice
	}
	return LifecycleOwnOrAcknowledge
}

func withheldAlert(account string, e event.Envelope, p event.TargetsDecidedPayload, start time.Time) Alert {
	if p.StrategyID == event.TargetWeightStrategyMomentum {
		return rebalanceWithheldAlert(account, e, p)
	}
	kind, severity := KindWithheld, Routine
	switch p.WithheldReason {
	case event.WithheldMissingBars, event.WithheldStaleAccountSnapshot, event.WithheldMissingUniverse, event.WithheldHistoriesMissing:
		kind, severity = KindMissingData, Urgent
	case event.WithheldAllUnaffordable:
		// The valuation itself may be wrong (a bad net liquidation or bad
		// raw closes), which a person checks now (ADR 0026, point 2, "D7-L").
		severity = Urgent
	case event.WithheldLabelsMissing:
		// A sector-label source or its mapping may have failed, which a
		// person fixes before the next decision (ADR 0026, points 5 and 8).
		severity = Urgent
	}
	body := fmt.Sprintf("No targets were decided for the session ending %s: %s. %s. Held positions and orders are unchanged.", p.SessionPeriodEnd.UTC().Format(time.DateOnly), p.WithheldReason, p.Detail)
	if p.StrategyID == event.TargetWeightStrategyBoost && p.WithheldReason == event.WithheldMissingBars {
		// A Boost gap is skipped, not a stop: the run decides again at the
		// next bar (ADR 0026, point 5, amended 2026-10-18), so the one page
		// for the gap says so.
		body = fmt.Sprintf("%s had no bar for the session ending %s, the first of this gap. Boost skipped that session as a data failure and traded nothing; it decides again at the next session with a bar, computing RSI(2) and both means over the closes it has (the missing close is not filled in). Held positions and orders are unchanged. Check the daily data job.",
			p.Boost.InstrumentID, p.SessionPeriodEnd.UTC().Format(time.DateOnly))
	}
	return Alert{
		Key:  fmt.Sprintf("%s:%s:%s", kind, p.WithheldReason, start.UTC().Format(time.RFC3339)) + "@" + account,
		Kind: kind, Severity: severity, AccountID: account, At: e.EventTime,
		Title: fmt.Sprintf("%s: decision withheld (%s)", account, p.WithheldReason),
		Body:  body,
	}
}

// HeartbeatAlert reports whether the account's engine has been silent for
// sessions NYSE sessions: that many sessions have closed since lastActivity,
// when the journal last changed, up to now, the caller's clock. Silence is
// counted in sessions, not hours, because the engine writes once per session
// input (ADR 0027, section 3) and nothing over a weekend or a holiday; the
// count is the owner's operational setting (ADR 0019, "Alerting"). The key
// names the silence by its start, so one outage is one incident however long
// it lasts, and a later outage is another. A span the calendar does not cover
// is an error, never a guess.
func HeartbeatAlert(account string, lastActivity, now time.Time, sessions int) (Alert, bool, error) {
	closed, latest, err := nysecalendar.Closes(lastActivity, now)
	if err != nil {
		return Alert{}, false, fmt.Errorf("report: heartbeat for %s: %w", account, err)
	}
	if closed < sessions {
		return Alert{}, false, nil
	}
	return Alert{
		Key: "heartbeat-lost:" + account + ":" + lastActivity.UTC().Format(time.RFC3339), Kind: KindHeartbeat, Severity: Urgent,
		AccountID: account, At: now,
		Title: fmt.Sprintf("%s: no engine heartbeat", account),
		Body: fmt.Sprintf("The journal last changed at %s, and %d NYSE sessions have closed since, the latest at %s. The engine may have crashed or wedged; stops and orders at the broker are unaffected.",
			lastActivity.UTC().Format(time.RFC3339), closed, latest.UTC().Format(time.RFC3339)),
	}, true, nil
}

// JournalRefusedAlert reports that the journal could not be read, so no
// alert it holds can be sent: a damaged or mismatched log is refused rather
// than guessed at, and goes to a person (ADR 0027, section 5). heartbeatUnchecked
// is the outcome of the heartbeat check: empty when it ran, otherwise the reason
// it did not, and the body then says plainly that liveness is unmonitored. The
// key is the account and the error, so one failure is one incident and a
// different failure is another.
func JournalRefusedAlert(account string, err error, heartbeatUnchecked string, at time.Time) Alert {
	heartbeat := " The heartbeat is still checked."
	if heartbeatUnchecked != "" {
		heartbeat = " The heartbeat is NOT checked: " + heartbeatUnchecked + "."
	}
	return Alert{
		Key: "journal-refused:" + account + ":" + err.Error(), Kind: KindJournalRefused, Severity: Urgent, AccountID: account, At: at,
		Title: fmt.Sprintf("%s: the reporter cannot read the journal", account),
		Body:  fmt.Sprintf("The reporter refused the journal: %s. No alert recorded in it (refusals, Degraded or Halted, withheld decisions) can be sent until it reads, and the daily summary is not sent.%s Stops and orders at the broker are unaffected. Check the file with journal-query; recovery is a person's.", err, heartbeat),
	}
}

// RunEnvMissingAlert reports that the engine's run.env is missing or empty
// although the account has run, so the reporter cannot tell which journal to
// read: the quiet wait is only for an account that has never run (ADR 0019,
// "Alerting"; docs/manual/server.md, "The reporter before the first run").
// heartbeatUnchecked is as in JournalRefusedAlert. The key is the account and
// the sign of a run, so one loss is one incident.
func RunEnvMissingAlert(account string, err error, heartbeatUnchecked string, at time.Time) Alert {
	heartbeat := " The heartbeat is still checked."
	if heartbeatUnchecked != "" {
		heartbeat = " The heartbeat is NOT checked: " + heartbeatUnchecked + "."
	}
	return Alert{
		Key: "run-env-missing:" + account + ":" + err.Error(), Kind: KindRunEnvMissing, Severity: Urgent, AccountID: account, At: at,
		Title: fmt.Sprintf("%s: the run's settings file is missing", account),
		Body:  fmt.Sprintf("%s. Without it the reporter does not know which log to read, so no alert recorded in the log can be sent and the daily summary is not sent.%s Stops and orders at the broker are unaffected. Restore run.env as the runbook says (docs/runbooks/durable-log.md, \"Restarting an engine\"); never edit the log.", err, heartbeat),
	}
}

// HeartbeatUncheckedAlert reports that the heartbeat could not be checked, so
// the reporter cannot tell a live engine from a dead one: a check that fails
// quietly on a timer run is the silence the heartbeat exists to catch (ADR
// 0019, "Alerting"; the heartbeat is counted in sessions, ADR 0027, section 3).
// The key is the account and the reason, so one failure is one incident.
func HeartbeatUncheckedAlert(account string, err error, at time.Time) Alert {
	return Alert{
		Key: "heartbeat-unchecked:" + account + ":" + err.Error(), Kind: KindHeartbeatUnchecked, Severity: Urgent, AccountID: account, At: at,
		Title: fmt.Sprintf("%s: the reporter cannot check the heartbeat", account),
		Body:  fmt.Sprintf("The reporter cannot check the heartbeat: %s. Until it can, a silent engine goes unreported. Stops and orders at the broker are unaffected. Check the NYSE calendar's years and the journal's modification time.", err),
	}
}

// ChannelRefusedAlert reports that the reporter set a delivery channel aside,
// for an empty or malformed secret or setting (refused records in the state
// file are ChannelRecordsRefusedAlert's), and sends this run's alerts on
// the other channels: one channel's configuration must never silence the
// rest (ADR 0019, "Alerting": an alert is a safety requirement). err never
// carries a secret's value. The key is the account, the channel and the
// problem, so one problem is one incident and a different one is another.
func ChannelRefusedAlert(account, channel string, err error, at time.Time) Alert {
	return Alert{
		Key: "channel-refused:" + account + ":" + channel + ":" + err.Error(), Kind: KindChannelRefused, Severity: Urgent, AccountID: account, At: at,
		Title: fmt.Sprintf("%s: the reporter cannot deliver to %s", account, channel),
		Body:  fmt.Sprintf("The reporter set the %s channel aside: %s. Every alert still goes to the other channels, but none reaches %s until it is fixed. Check the secrets file (`sudo ti-secrets edit secrets.env`; on disk it is encrypted, /etc/trend-investing/secrets.env.gpg) and journalctl -u ti-reporter@<instance>.", channel, err, channel),
	}
}

// ChannelRecordsRefusedAlert reports that the reporter set a delivery channel
// aside because its records in the state file are refused. Its title is the
// set-aside alert's, so the same manual row is found, but the secrets are not
// at fault: the owner keeps the state file and has the record corrected
// (ADR 0019, "Alerting": fail closed, a page is never withheld; alerts and
// dashboard, "What can go wrong"). The key is the set-aside alert's.
func ChannelRecordsRefusedAlert(account, channel string, err error, at time.Time) Alert {
	a := ChannelRefusedAlert(account, channel, err, at)
	a.Body = fmt.Sprintf("The reporter set the %s channel aside: %s. Every alert still goes to the other channels. "+recordsNotAtFault+" (do not move or edit it yourself) and see the manual's alerts and dashboard chapter, \"What can go wrong\", for the refused repeat counts, and journalctl -u ti-reporter@<instance>.", channel, err)
	return a
}

// recordsNotAtFault opens what to do about ChannelRecordsRefusedAlert in its
// body, and WhatToDoAbout finds the alert by it (alerts-and-dashboard.md,
// "Pushover details").
const recordsNotAtFault = "The secrets are not at fault: keep the state file as it is"

// recordsRefusedDo is the phone's line for ChannelRecordsRefusedAlert. The
// phone shows no body, and the key keeps the legacy out-of-range wording for
// a stable incident identity across both refusal causes, so the line rules
// out a secrets fix and sends the owner to the journal for the current cause
// (alerts-and-dashboard.md, "Pushover details" and "The delivery rules").
const recordsRefusedDo = recordsNotAtFault + ", without moving or editing it, and have its refused repeat count corrected; journalctl -u ti-reporter@<instance> gives the cause, which the alert's key may not."

// ChannelRepeatedAlert reports that -channel names a channel again. Only the
// first entry is used, so nothing about delivery changes; the extra entry is
// the owner's to take out (alerts and dashboard, "Where alerts go"). The key
// is the account and the name, so it is one incident at every firing.
func ChannelRepeatedAlert(account, channel string, err error, at time.Time) Alert {
	return Alert{
		Key: "channel-repeated:" + account + ":" + channel, Kind: KindChannelRefused, Severity: Urgent, AccountID: account, At: at,
		Title: fmt.Sprintf("%s: the reporter's -channel names %s more than once", account, channel),
		Body:  fmt.Sprintf("%s. Remove the extra %s entry from -channel in the reporter's unit; the first entry is the one used.", err, channel),
	}
}

// Fresh returns, in order, the alerts whose keys are not in seen and not
// earlier in the list. The caller adds a key to seen only after delivering it,
// so a failed delivery is retried on the next run.
func Fresh(alerts []Alert, seen map[string]bool) []Alert {
	var out []Alert
	local := map[string]bool{}
	for _, a := range alerts {
		if seen[a.Key] || local[a.Key] {
			continue
		}
		local[a.Key] = true
		out = append(out, a)
	}
	return out
}

// HistoryUnavailableAlert tells the owner, once, that the chain of runs is
// broken, so the equity comparison runs over the intact runs alone. The key
// is the account, the break's link and its cause, so one break is one
// incident and the same link broken for another reason (a restored log that
// is not the one approved) is another. An earlier log that repeats a key
// shares its cause with one that cannot be read but takes the opposite
// remedy, so its key also carries historyRepeatsKeyMarker: a break whose
// reason becomes a repeated key is a new alert, carrying only the leave-it
// advice (AGENTS.md rule 6; restart.RepeatsKey). So does an earlier log
// refused for a reconciliation result recorded as an input, whose key
// carries historyReconciliationInputMarker
// (restart.RecordsReconciliationAsInput). It withdraws an earlier
// alert of another kind for the same link (HistoryEarlierKindWithdrawn):
// the reporter forgets that alert's keys (HistorySupersededKeys) and closes
// its issue after this alert is sent (ADR 0019, "Alerting";
// alerts-and-dashboard.md, "The history across restarts"). The reporter
// forgets the account's
// keys when a later firing finds the chain whole, so a break after a repair
// alerts again. It is routine: no figure the engine trades by depends on
// the history.
//
// The remedy's wording is fixed per kind of break. An earlier log that
// repeats a key (restart.RepeatsKey) gets only the advice to leave it
// exactly as it is, a stop for a person, and no restore advice at all
// (AGENTS.md rule 6; docs/runbooks/durable-log.md, "A log that repeats a
// key"). So does an earlier log that records a reconciliation result as an
// input (restart.RecordsReconciliationAsInput), which the engine wrote that
// way, so no backup mends it. Any other break at an earlier log gets the remedy that first says
// to read the reason for a repeated key, then the restore advice for any
// other earlier log. A break at a log itself
// (Previous empty) names no earlier log, so it gets no restore advice: keep
// that log unchanged and stop for a person (docs/manual/restart.md), except
// an IRA log whose run refused its approval and accepted none, which takes
// restart.md's row for that refusal (alerts-and-dashboard.md, "The history
// across restarts").
func HistoryUnavailableAlert(account string, h History, at time.Time) Alert {
	broken := h.Broken
	remedy := fmt.Sprintf("The break is at %s itself, so no earlier log is named: keep %s unchanged and stop for a person (docs/manual/restart.md), unless the reason says its run refused its approval and accepted none: then follow restart.md's row for that refusal; no backup mends a break at a log itself, and a log is never edited, deleted or put back from quarantine.", broken.Run, broken.Run)
	switch {
	case restart.RepeatsKey(broken):
		remedy = "The earlier log repeats a key, so leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (docs/runbooks/durable-log.md, \"A log that repeats a key\")."
	case restart.RecordsReconciliationAsInput(broken):
		remedy = "The engine wrote the earlier log that way, so no backup mends it: leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (AGENTS.md rule 6; docs/manual/alerts-and-dashboard.md, \"The history across restarts\")."
	case broken.Previous != "":
		remedy = "If the reason says the earlier log repeats a key, leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (docs/runbooks/durable-log.md, \"A log that repeats a key\"); otherwise restore the named earlier log from a backup of it as the engine wrote it, keeping its modification time and owned by ti-trader (sudo rsync -a --chown=ti-trader:ti-trader, or sudo cp -p then sudo chown ti-trader:ti-trader), before any restart, and check with ls -l --time-style=full-iso that it is older than the current log and owned by ti-trader; if it cannot be recovered, the history starts at the first intact run from now on. Never put back a log moved into quarantine."
	}
	withdrawn := HistoryEarlierKindWithdrawn
	if historyMarker(broken) != "" {
		withdrawn = historyRestoreWithdrawn + " " + withdrawn
	}
	key := historyKey(account, broken.Run, broken.Previous, broken.Cause, historyMarker(broken))
	return Alert{
		Key: key, Kind: KindHistoryUnavailable, Lifecycle: LifecycleOperational, Severity: Routine, AccountID: account, At: at,
		Title: fmt.Sprintf("%s: the history of earlier runs is unavailable", account),
		Body: fmt.Sprintf("%s (%v). The equity comparison, on the dashboard and in the daily summary, runs from %s, the first intact run it includes, until the chain is whole; the incident alerts, the engine state and the day's figures are the current run's and are unaffected. %s %s",
			HistoryUnavailable(broken), broken, historyStartsAt(h), remedy, withdrawn),
	}
}

// historyRepeatsKeyMarker ends the key of a history-unavailable alert whose
// break is an earlier log that repeats a key (restart.RepeatsKey).
const historyRepeatsKeyMarker = ":repeats-key"

// historyReconciliationInputMarker ends the key of a history-unavailable
// alert whose break is an earlier log refused for a reconciliation result
// recorded as an input (restart.RecordsReconciliationAsInput). It is as long
// as historyRepeatsKeyMarker, so the page's key budget holds for both
// (alerts-and-dashboard.md, "Pushover details").
const historyReconciliationInputMarker = ":recon-input"

// historyReconciliationInputDo is the phone's line for a break at an
// earlier log refused for a reconciliation result recorded as an input
// (WhatToDoAbout): the full text's remedy, after the every-alert opener.
var historyReconciliationInputDo = everyAlertFirst("The engine wrote the earlier log that way, so no backup mends it: leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (alerts and dashboard, \"The history across restarts\").")

// historyMarkers is every marker a history-unavailable key may end with,
// none included.
var historyMarkers = []string{"", historyRepeatsKeyMarker, historyReconciliationInputMarker}

// historyMarker is the marker that ends the key of broken's alert: one for
// each break at an earlier log that is left exactly as it is, never
// restored over (AGENTS.md rule 6), and none for any other break.
func historyMarker(broken *restart.ChainError) string {
	switch {
	case restart.RepeatsKey(broken):
		return historyRepeatsKeyMarker
	case restart.RecordsReconciliationAsInput(broken):
		return historyReconciliationInputMarker
	}
	return ""
}

// HistoryUnavailableKeyPrefix begins the key of every history-unavailable
// alert of account, so the reporter can forget them once the chain is whole.
func HistoryUnavailableKeyPrefix(account string) string {
	return "history-unavailable:" + account + ":"
}

// RestoredLogNewer is the warning for restored, a log the chain of runs
// names as a previous log that is newer by modification time than current,
// the chain's head: the engine finds the latest run by modification time, so
// at its next start it would take the restored log for the latest run.
func RestoredLogNewer(restored, current string) string {
	return fmt.Sprintf("%s looks newer than the current run %s; fix its modification time before the next restart", restored, current)
}

// RestoredLogNewerAlert tells the owner, once per account and pair of logs,
// what RestoredLogNewer says; the reporter forgets the account's keys when a
// later firing finds no log newer than the current run, so the same log
// restored wrongly again alerts again (ADR 0019, "Alerting": once per
// incident). It is routine: the running engine is unaffected, and only its
// next start would read the wrong run.
func RestoredLogNewerAlert(account, restored, current string, at time.Time) Alert {
	return Alert{
		Key: RestoredLogNewerKeyPrefix(account) + restored + ":" + current, Kind: KindRestoredLogNewer, Lifecycle: LifecycleOperational, Severity: Routine, AccountID: account, At: at,
		Title: fmt.Sprintf("%s: a restored log looks newer than the current run", account),
		Body:  RestoredLogNewer(restored, current) + ". The engine finds the latest run by modification time, so at its next start it would take the restored log for the latest run. Restore the log again from its backup keeping its modification time and owned by ti-trader (sudo rsync -a --chown=ti-trader:ti-trader, or sudo cp -p then sudo chown ti-trader:ti-trader), and check with ls -l --time-style=full-iso that it is older than the current log, before any restart. If the engine already refused a start saying the latest earlier run is the restored log, do not approve that log: fix its time and start again with the approval naming the current log.",
	}
}

// RestoredLogNewerKeyPrefix begins the key of every restored-log-newer alert
// of account, so the reporter can forget them once no log is newer than the
// current run.
func RestoredLogNewerKeyPrefix(account string) string {
	return "restored-log-newer:" + account + ":"
}

// rebalanceWithheldAlert pages that a momentum account's month-end decision
// was withheld: nothing is bought or sold until the next month's decision,
// whatever the reason, so it is urgent and repeats until acknowledged
// (docs/live-trading/lessons-2026-10.md L11; ADR 0019, "Alerting").
func rebalanceWithheldAlert(account string, e event.Envelope, p event.TargetsDecidedPayload) Alert {
	session := momentumDecisionSession(p)
	key := fmt.Sprintf("%s:%s:%s@%s", KindRebalanceWithheld, p.WithheldReason, session, account)
	body := fmt.Sprintf("The month-end rebalance for the session ending %s was withheld (%s): %s. Nothing was ordered, held positions and orders are unchanged, and the account decides again only at the next month-end, so this skips the whole month unless you act.",
		session, p.WithheldReason, p.Detail)
	return Alert{Key: key, Kind: KindRebalanceWithheld, Lifecycle: LifecycleRepeat, Severity: Urgent, AccountID: account, At: e.EventTime, Repeat: true,
		Title: fmt.Sprintf("%s: rebalance withheld (%s)", account, p.WithheldReason), Body: body + acknowledgeLine(key)}
}

// momentumDecisionSession names the decision's own close, including a missed
// close discovered later (ADR 0026, point 1).
func momentumDecisionSession(p event.TargetsDecidedPayload) string {
	if p.Momentum.CloseSession != "" {
		return p.Momentum.CloseSession
	}
	return p.SessionPeriodEnd.UTC().Format(time.DateOnly)
}

// pickWithheldAlert pages once per account, decision month and instrument:
// the missing mark withholds only this pick, leaving its allocation in cash,
// and never degrades the account (ADR 0026, amendment of 2026-10-29).
// Failure is the recorded classification, never guessed from broker prose.
func pickWithheldAlert(account string, e event.Envelope, p event.TargetsDecidedPayload, pick event.WithheldPick) Alert {
	session := momentumDecisionSession(p)
	month := session[:len("2006-01")]
	key := fmt.Sprintf("%s:%s:%s@%s", KindPickWithheld, month, pick.InstrumentID, account)
	body := fmt.Sprintf("The rebalance for the session ending %s withheld %s for this month because its mark was missing (%s): %s. Its unbought allocation stays in cash for the month and is not redistributed. This missing mark does not degrade the account; other picks proceed subject to the gate's other limits. Check the adapter's recorded contract lookup and the instrument at IBKR. Acknowledging this page stops repeats; it does not buy the pick or change the decision.", session, pick.InstrumentID, pick.Failure, pick.Detail)
	return Alert{Key: key, Kind: KindPickWithheld, Lifecycle: LifecycleRepeat, Severity: Urgent, AccountID: account, At: e.EventTime, Repeat: true,
		Title: fmt.Sprintf("%s: %s withheld this month (missing mark: %s — %s)", account, pick.InstrumentID, pick.Failure, pick.Detail),
		Body:  body + acknowledgeLine(key)}
}

// heldBackSell is a momentum exit or reduction the planner skipped or cut
// for shares already being sold, as the journal records it.
type heldBackSell struct {
	clientOrderID, instrumentID string
	// counted is the shares counted as being sold, held the holding and
	// ordered what was still planned (0 for a skip), in scale's units.
	counted, held, ordered, scale int64
	increment                     string
}

// key is the page's: one incident per month's order, whatever the engine's
// state.
func (s heldBackSell) key(account string) string {
	return fmt.Sprintf("%s:%s@%s", KindSellHeldBack, s.clientOrderID, account)
}

// skippedHeldBack is the held-back sell of a skipped trade; ok is false for
// any other skip.
func skippedHeldBack(p event.OrderSkippedPayload) (s heldBackSell, ok bool) {
	return heldBackSell{
		clientOrderID: p.ClientOrderID, instrumentID: p.InstrumentID, scale: p.QuantityScale, increment: p.FractionalIncrement,
		counted: p.HeldQuantity, held: p.HeldQuantity,
	}, p.Reason == event.OrderSkippedHeldByWorkingSells
}

// plannedHeldBack is the held-back sell of a planned order, read from the
// figures it was sized from (orderplan.SellHeldBack); ok is false for one
// planned in full.
func plannedHeldBack(p event.OrderPlannedPayload) (s heldBackSell, ok bool) {
	counted, cut := orderplan.SellHeldBack(p)
	return heldBackSell{
		clientOrderID: p.ClientOrderID, instrumentID: p.InstrumentID, scale: p.QuantityScale, increment: p.FractionalIncrement,
		counted: counted, held: p.HeldQuantity, ordered: p.Quantity,
	}, cut
}

// sellHeldBackAlert pages that a momentum month-end could not sell all it
// decided to, because shares are counted as already being sold (ADR 0026,
// point 2.5, clarified 2026-12-15). One incident per month's order, urgent and
// repeated until acknowledged, as a withheld rebalance is: the next attempt
// is a month away (docs/live-trading/lessons-2026-10.md L11; ADR 0019,
// "Alerting").
//
// It says what releases the count: a fresh run, which counts only what
// IBKR's own snapshots list (docs/manual/momentum.md). inForce is the engine
// state at the journal's end, nil when Normal. While it freezes the holding
// the gate refuses the sell whatever the count, and a fresh run carries the
// incident in force unless its approval clears it (ADR 0019, amended
// 2026-09-24, "The state survives a restart"), so the text puts clearing it
// first. A Degraded state that freezes other instruments, or cash alone,
// refuses only the buys and those instruments' orders (ADR 0026, point 3),
// so the fresh run still releases this sell, which the gate then lets go
// only when a readable broker snapshot sizes it (ADR 0019, amended
// 2026-10-17, reading 10, "Any other sell").
//
// Invariant: no order of the run is working when a rebalance is planned,
// since one withholds it (ADR 0026, point 5), so every held-back sell in the
// journal is one no still-working page explains.
func sellHeldBackAlert(account, instance string, e event.Envelope, s heldBackSell, inForce *gateState) Alert {
	label, stop := stopUnits(instance)
	key := s.key(account)
	counted, held := event.FormatQuantity(s.counted, s.scale), event.FormatQuantity(s.held, s.scale)
	done := "Nothing more was sold for it."
	if s.ordered > 0 {
		done = fmt.Sprintf("Only %s shares were planned to be sold.", event.FormatQuantity(s.ordered, s.scale))
	}
	rounded := ""
	if s.scale != 0 {
		rounded = fmt.Sprintf(" (rounded up to the order increment, %s)", s.increment)
	}
	const runbook = "docs/runbooks/halted-account.md"
	effect := ": the month's other sells and its buys go ahead within the cash available (a Degraded or Halted engine refuses its buys), and this holding stays until the next month-end decides afresh."
	approve := fmt.Sprintf("start a fresh run approved with the book as it then is (docs/runbooks/missed-rebalance.md, 'A sell held back'). If the engine is Halted, or Degraded on %s, by then, clear that incident in the same approval (%s), or the sell stays refused", s.instrumentID, runbook)
	if inForce != nil {
		switch {
		case inForce.freezes(s.instrumentID):
			refuses := "while it stands the gate refuses every order, this sell and the month's other sells and its buys included."
			if inForce.state != event.EngineStateHalted {
				refuses = "while it stands the gate refuses every buy; " + inForce.frozen() + ", so count on no sell of " + s.instrumentID + "."
			}
			effect = fmt.Sprintf(", but the engine is %s: %s Clear that incident first, as %s says: a fresh run whose approval does not clear it carries it in force, so it releases the count and the sell still does not go.", inForce.name(), refuses, runbook)
			approve = fmt.Sprintf("once the incident's cause is found and the account reconciled, start a fresh run approved with the book as it then is and with the incident cleared (sudo -u ti-trader operator approve -clear-incident <incident id>; %s, \"Recover\", and docs/runbooks/missed-rebalance.md, 'A sell held back'): that one fresh run clears the incident and releases the count", runbook)
		default:
			effect = fmt.Sprintf(", but the engine is %s: while it stands the gate refuses every buy and every order of an instrument it freezes. It does not freeze %s, so the steps below still release this sell, but until the incident is cleared the gate lets it go only when IBKR's latest snapshot, its holdings and open orders both readable, sizes it; this holding stays until the next month-end decides afresh. The buys wait for that incident to be cleared (%s).", inForce.name(), s.instrumentID, runbook)
		}
	}
	return Alert{
		Key: key, Kind: KindSellHeldBack, Lifecycle: LifecycleRepeat, Severity: Urgent, AccountID: account, At: e.EventTime, Repeat: true,
		Title: fmt.Sprintf("%s: sell of %s held back, %s of its %s shares counted as already being sold", label, s.instrumentID, counted, held),
		Body: fmt.Sprintf("The month-end rebalance for the session ending %s decided to sell %s, but %s of the %s shares held are counted as already being sold%s, though no order of this run is known to be working. %s The count is either a sell placed by hand that IBKR lists as open, or a sell you cleared with operator rebalance-cleared that IBKR never reported ended. This alone does not degrade the account%s Check IBKR: is a sell of %s open from any client, cancel-pending included, and how many shares are held? If a sell placed by hand is open, let it fill or cancel it; it stops being counted once IBKR's snapshot no longer lists it. If none is open, the count is a cleared sell; if the sell ended, start a fresh run to release it, approved as step (4) says: until then the count stays and holds back every later month's sell too. To release it, or to sell the shares now: (1) %s; (2) in IBKR confirm no open order exists for the account from any client, cancel-pending included. Then check executions and the actual position. (3) If you want to sell now, use the IRA rule in docs/manual/states-and-kill-switch.md, 'Selling by hand safely', step 5, for how many, never more than IBKR shows held now. This page counts shares already being sold and shares held: neither is a number to sell. Wait until your order has filled or been cancelled. (4) %s; resuming the stopped run keeps the count.%s",
			e.EventTime.UTC().Format(time.DateOnly), s.instrumentID, counted, held, rounded, done, effect, s.instrumentID, stop, approve, acknowledgeLine(key)),
	}
}

// refusalMarks are the inputs the log's input-refused and
// input-processing-failed records name, for the envelope-only path, which
// cannot read the journal's verdicts: a mark that does not read names every
// input (fail closed, AGENTS.md). A mark only puts its input in doubt: the
// reader never takes one as proof the engine counted nothing.
type refusalMarks struct {
	ids map[string]bool
	all bool
}

func refusalMarksOf(envelopes []event.Envelope) refusalMarks {
	m := refusalMarks{ids: map[string]bool{}}
	types := map[string]string{}
	at := map[string]int{}
	for i, e := range envelopes {
		types[e.ID] = e.Type
		at[e.ID] = i
	}
	for i, e := range envelopes {
		if e.Type != event.InputRefusedEventType {
			continue
		}
		// Only a mark at a version this build reads, valid, naming an input
		// of the log of the type it states, and the input it was caused by
		// when it says, is trusted (ADR 0015; journal.Refusals reads it so).
		var id, inputType string
		var err error
		switch e.SchemaVersion {
		case event.InputRefusedSchemaVersion:
			var p event.InputRefusedPayload
			if err = json.Unmarshal(e.Payload, &p); err == nil {
				err = p.Validate()
			}
			id, inputType = p.InputID, p.InputType
		case event.InputProcessingFailedVersion:
			var p event.InputProcessingFailedPayload
			if err = event.DecodeStrict(e.Payload, &p); err == nil {
				err = p.Validate()
			}
			id, inputType = p.InputID, p.InputType
		default:
			err = fmt.Errorf("schema version %d", e.SchemaVersion)
		}
		if err != nil || types[id] != inputType || (e.CausationID != "" && e.CausationID != id) || markOutsideGroup(envelopes, at[id], i) {
			m.all = true
			continue
		}
		m.ids[id] = true
	}
	return m
}

// markOutsideGroup rejects a mark unless its input comes first and only
// known decisions intervene. Every input starts a group, even when the
// engine never marks its refusal (ADR 0027, note of 2026-12-17).
func markOutsideGroup(envelopes []event.Envelope, from, to int) bool {
	if from >= to {
		return true
	}
	for _, e := range envelopes[from+1 : to] {
		switch e.Type {
		case event.OrderPlannedEventType, event.OrderReleasedEventType, event.OrderRefusedEventType,
			event.OrderSkippedEventType, event.InputRefusedEventType:
			continue
		default:
			return true
		}
	}
	return false
}

// names reports whether a mark names input id.
func (m refusalMarks) names(id string) bool {
	return m.all || m.ids[id]
}

// HistoryEarlierKindWithdrawn is in every history-unavailable body: an
// earlier alert of another kind for the same link is withdrawn, and its
// issue is closed after this alert is sent, so the body never claims the
// close is done (ADR 0019, "Alerting": a slow tracker never holds back a
// page; alerts-and-dashboard.md, "The history across restarts").
const HistoryEarlierKindWithdrawn = "An earlier alert of another kind for this link is withdrawn and its advice no longer applies; its issue is closed after this alert is sent (a close that fails is retried)."

// historyRestoreWithdrawn is in the body of a break whose earlier log
// repeats a key, or records a reconciliation result as an input, whose
// remedy is the opposite of an unreadable log's restore advice (AGENTS.md
// rule 6; docs/runbooks/durable-log.md, "A log that repeats a key";
// alerts-and-dashboard.md, "The history across restarts").
const historyRestoreWithdrawn = "If an earlier alert for this link gave restore advice, that advice no longer applies: do not restore over this log."

// HistoryCauses is every cause a broken chain of runs can carry (the Cause
// constants of internal/restart), so the keys at one link can be listed
// whole.
var HistoryCauses = []string{
	restart.CauseUnreadable, restart.CauseHashMismatch, restart.CauseIdentity,
	restart.CauseUnapproved, restart.CauseApproval, restart.CauseLoop,
}

// historyKey is the key of the history-unavailable alert of account for a
// break at the link run, previous of cause, ended by marker (historyMarker).
func historyKey(account, run, previous, cause, marker string) string {
	return HistoryUnavailableKeyPrefix(account) + run + ":" + previous + ":" + cause + marker
}

// HistorySupersededKeys is the key of every other kind of
// history-unavailable alert of account at exactly broken's link: every
// cause, with each of historyMarkers, but broken's own. They are exact
// keys, never a prefix, since an unreadable earlier log's key begins the
// key of one that repeats a key, or records a reconciliation result as an
// input, at the same link
// (alerts-and-dashboard.md, "The history across restarts").
func HistorySupersededKeys(account string, broken *restart.ChainError) []string {
	current := historyKey(account, broken.Run, broken.Previous, broken.Cause, historyMarker(broken))
	var keys []string
	for _, cause := range HistoryCauses {
		for _, marker := range historyMarkers {
			if key := historyKey(account, broken.Run, broken.Previous, cause, marker); key != current {
				keys = append(keys, key)
			}
		}
	}
	return keys
}
