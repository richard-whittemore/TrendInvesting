package report

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// JournalAlerts returns every alert an account's journal raises by itself,
// and the journal's orders: the one list the reporter and the dashboard are
// both built from (ADR 0019, "Alerting"; docs/manual/
// alerts-and-dashboard.md, "Reading the page"). It refuses a momentum account
// without an instance, as Alerts does, and a journal whose orders do not
// read (OrderLifecycles). It and JournalAlertsForDashboard both refuse a
// reconciliation result recorded as an input, since only an engine decision
// can settle a pending cash read or raise a reconciliation alert (ADR 0019),
// and an approval acceptance the engine cannot read back by its place in the
// log (acceptancePlaced). The reporter adds the orders' notices itself
// (UnacknowledgedAlerts): they need its clock, its -ack-within and what it
// has delivered, none of which the journal holds. envelopes are the
// envelopes of entries, the log's committed records in recording order.
func JournalAlerts(envelopes []event.Envelope, entries []journal.Entry, instance string) ([]Alert, []Order, error) {
	out, orders, _, err := JournalAlertsWithLifecycle(envelopes, entries, instance)
	return out, orders, err
}

// JournalAlertsWithLifecycle also reports an open failed close reading with
// no close-reading alert of its own. Count it alongside OpenIncidents, never
// as another page (docs/manual/alerts-and-dashboard.md, "When an incident ends").
func JournalAlertsWithLifecycle(envelopes []event.Envelope, entries []journal.Entry, instance string) (alerts []Alert, orders []Order, unpagedFailure bool, err error) {
	var readings closeReadings
	alerts, orders, err = journalAlerts(envelopes, entries, instance, true, &readings)
	return alerts, orders, readings.failed != nil || readings.unpaged, err
}

// JournalAlertsForDashboard returns JournalAlerts' list for the read-only
// page, and the orders the journal shows as sent with no word from the venue
// (awaitingAlerts). It differs from JournalAlerts on purpose in two ways. An
// unknown instance is accepted, as AlertsForDashboard accepts
// it, so a copied journal's incidents still show, without unit commands. If
// the orders cannot be read, the
// page keeps verified sale alerts and warns urgently about each unresolved
// sale and the missing order notices (ADR 0019, "Alerting").
func JournalAlertsForDashboard(envelopes []event.Envelope, entries []journal.Entry, instance string) ([]Alert, error) {
	out, orders, err := journalAlerts(envelopes, entries, instance, false, &closeReadings{})
	if err != nil {
		return nil, err
	}
	return append(out, awaitingAlerts(orders)...), nil
}

// journalReports holds the order reader's verdicts for sale alerts.
// An unreadable log has no order list or unread reports. Only entries
// explicitly accepted before the reader stopped can count (ADR 0015).
//
// refusals, misplaced and unreadableID are the log's refusal marks as the
// operator tool reads them (journal.Refusals, restart.MisplacedRefusalMarks),
// so a retirement counts on a page exactly where the tool counts it, even
// past a damaged mark the order reader stops at.
type journalReports struct {
	accepted     map[int]bool
	unread       []UnreadReport
	unreadable   error
	refusals     map[int]journal.Refusal
	misplaced    map[string]error
	unreadableID error
}

// RefuseInputReconciliation rejects a journal whose records hold a
// reconciliation result as an input: reconciliation evidence is an input and
// its consequence is the engine's decision, so only a decision can settle a
// pending cash read or raise a reconciliation alert (ADR 0019,
// "Reconciliation evidence is an input; its consequence is a decision").
func RefuseInputReconciliation(records []journal.Record) error {
	for i := range records {
		if err := refuseInputReconciliation(records[i].Kind, &records[i].Envelope); err != nil {
			return err
		}
	}
	return nil
}

// RefuseEntryReconciliation is RefuseInputReconciliation over a log's
// entries, as JournalAlerts refuses the current log and EarlierRunsOfRecovery
// and the dashboard refuse an earlier run's log before its history is read (ADR 0019,
// "Reconciliation evidence is an input; its consequence is a decision").
func RefuseEntryReconciliation(entries []journal.Entry) error {
	for i := range entries {
		if err := refuseInputReconciliation(entries[i].Kind, &entries[i].Envelope); err != nil {
			return err
		}
	}
	return nil
}

// refuseInputReconciliation is RefuseInputReconciliation's rule for one
// record or entry, by its journal kind and envelope.
func refuseInputReconciliation(kind string, envelope *event.Envelope) error {
	if kind == journal.KindInput && envelope.Type == event.ReconciliationResultEventType {
		return reconciliationInputError{fmt.Sprintf("report: %s %q is recorded as an input", envelope.Type, envelope.ID)}
	}
	return nil
}

// reconciliationInputError is refuseInputReconciliation's refusal. It wraps
// restart.ErrReconciliationAsInput, so the chain of runs tells an earlier log
// refused for it from one that cannot be read and never advises restoring
// over it (AGENTS.md rule 6; docs/manual/alerts-and-dashboard.md, "The
// history across restarts").
type reconciliationInputError struct{ message string }

func (e reconciliationInputError) Error() string { return e.message }

func (e reconciliationInputError) Unwrap() error { return restart.ErrReconciliationAsInput }

// journalAlerts builds the shared list in delivery order (ADR 0019,
// "Alerting"). The reporter refuses unreadable orders. The dashboard
// warns about missing notices and sale outcomes it cannot verify.
func journalAlerts(envelopes []event.Envelope, entries []journal.Entry, instance string, reporter bool, readings *closeReadings) ([]Alert, []Order, error) {
	_, strategy, err := AccountOf(envelopes)
	if err != nil {
		return nil, nil, err
	}
	if err := RefuseEntryReconciliation(entries); err != nil {
		return nil, nil, err
	}
	// Both refuse an approval acceptance the engine cannot read back by its
	// place in the log, which only entries show (acceptancePlaced).
	if err := acceptancePlaced(entries); err != nil {
		return nil, nil, err
	}
	accepted := make(map[int]bool)
	orders, unread, unreadable := orderLifecycles(entries, strategy, accepted)
	if reporter && unreadable != nil {
		return nil, nil, unreadable
	}
	misplaced, unreadableID := restart.MisplacedRefusalMarks(entries)
	out, err := alerts(envelopes, instance, reporter, readings, journalReports{accepted: accepted, unread: unread, unreadable: unreadable,
		refusals: journal.Refusals(entries), misplaced: misplaced, unreadableID: unreadableID})
	if err != nil {
		return nil, nil, err
	}
	out = append(out, IncompleteSellAlerts(instance, entries, strategy)...)
	out = append(out, SellEndedAlerts(instance, entries, strategy)...)
	return out, orders, nil
}

// warnings gives the owner the sale context of a refused report, or
// names each unresolved release when the order reader stopped (ADR 0019,
// amended 2026-10-15). Dry runs send no order (ADR 0026, point 3). A sale
// the log shows filled in full is not unresolved: a refused report on it can
// only mean more shares sold than planned.
func (r journalReports) warnings(account, instance string, at time.Time, pending sales, incident *incidentSale) []Alert {
	if r.unreadable != nil {
		a := ordersUnreadableAlert(account, at, r.unreadable)
		for _, id := range slices.Sorted(maps.Keys(pending)) {
			sl := pending[id]
			if sl.released != nil && sl.released.Send && !sl.failed && !sl.complete() {
				a.Body += sl.unknownOutcome(account, instance, incident)
			}
		}
		return []Alert{a}
	}
	pages := UnreadReportAlerts(account, r.unread)
	for i, u := range r.unread {
		sl := pending[u.ClientOrderID]
		switch {
		case sl == nil || sl.released == nil || !sl.released.Send:
		case sl.complete():
			pages[i].Body += sl.completeOutcome()
		default:
			pages[i].Body += sl.unknownOutcome(account, instance, incident)
		}
	}
	return pages
}

// awaitingAlerts returns an urgent alert for each order to be sent that the
// journal shows neither acknowledged nor retired, nor cleared by the owner in
// a clearance the engine applies (ADR 0026, points 2 and 5). The journal does not hold
// how long is too long (the reporter's -ack-within, by its own clock), so an
// order is listed from its commit and the text says so; only the reporter
// pages, once the order is overdue (UnacknowledgedAlerts).
func awaitingAlerts(orders []Order) []Alert {
	var out []Alert
	for _, o := range orders {
		if !o.awaitsVenue() || o.cleared {
			continue
		}
		out = append(out, Alert{
			Key: o.unacknowledgedKey(), Kind: KindUnacknowledged, Lifecycle: LifecycleOwn, Severity: Urgent, AccountID: o.AccountID, At: o.CommittedAt,
			Title: unacknowledgedTitle(o),
			Body: fmt.Sprintf("Order %s was committed at %s and the log holds no acknowledgement from the venue. A new order is listed here until the venue reports on it; the reporter pages you only if that takes longer than it allows. %s %s",
				o.describe(), o.CommittedAt.UTC().Format(time.RFC3339), stateAdvice(o.State), o.handAdvice()),
		})
	}
	return out
}

// ordersUnreadableAlert says that the journal's orders do not read, so
// neither an unread venue report nor an unacknowledged order can be listed.
func ordersUnreadableAlert(account string, at time.Time, reason error) Alert {
	return Alert{
		Key: "orders-unreadable@" + account, Kind: KindJournalRefused, Severity: Urgent, AccountID: account, At: at,
		Title: fmt.Sprintf("%s: the orders in the journal cannot be read", account),
		Body:  fmt.Sprintf("The order history cannot be verified (%v). Unread venue reports and unacknowledged orders are missing from this list. Sale fills and cancellations may also be missing. Check IBKR for open orders and executions.", reason),
	}
}
