package report

import (
	"fmt"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// JournalAlerts returns every alert an account's journal raises by itself,
// and the journal's orders: the one list the reporter and the dashboard are
// both built from (ADR 0019, "Alerting"; docs/manual/
// alerts-and-dashboard.md, "Reading the page"). It refuses a momentum account
// without an instance, as Alerts does, and a journal whose orders do not
// read (OrderLifecycles). The reporter adds the orders' notices itself
// (UnacknowledgedAlerts): they need its clock, its -ack-within and what it
// has delivered, none of which the journal holds. envelopes are the
// envelopes of entries, the log's committed records in recording order.
func JournalAlerts(envelopes []event.Envelope, entries []journal.Entry, instance string) ([]Alert, []Order, error) {
	_, out, orders, unreadable, err := journalAlerts(envelopes, entries, instance, true)
	if err == nil {
		err = unreadable
	}
	if err != nil {
		return nil, nil, err
	}
	return out, orders, nil
}

// JournalAlertsForDashboard returns JournalAlerts' list for the read-only
// page, and the orders the journal shows as sent with no word from the venue
// (awaitingAlerts). It differs on purpose in two ways. An unknown instance is
// accepted, as AlertsForDashboard accepts it, so a copied journal's incidents
// still show, without unit commands. And a journal whose orders do not read
// keeps its other alerts, with an urgent one saying what is missing: the page
// stays up and never shows an error as no alert.
func JournalAlertsForDashboard(envelopes []event.Envelope, entries []journal.Entry, instance string) ([]Alert, error) {
	account, out, orders, unreadable, err := journalAlerts(envelopes, entries, instance, false)
	if err != nil {
		return nil, err
	}
	if unreadable != nil {
		return append(out, ordersUnreadableAlert(account, envelopes[len(envelopes)-1].RecordedAt, unreadable)), nil
	}
	return append(out, awaitingAlerts(orders)...), nil
}

// journalAlerts is the journal's account and the one list, in the order the
// reporter delivers it.
// unreadable is why the orders, and so the venue reports the engine did not
// read, cannot be told; the list then holds every other alert.
func journalAlerts(envelopes []event.Envelope, entries []journal.Entry, instance string, requireInstance bool) (account string, out []Alert, orders []Order, unreadable, err error) {
	account, strategy, err := AccountOf(envelopes)
	if err != nil {
		return "", nil, nil, nil, err
	}
	accepted := make(map[int]bool)
	orders, unread, unreadable := orderLifecycles(entries, strategy, accepted)
	if out, err = alerts(envelopes, instance, requireInstance, accepted); err != nil {
		return "", nil, nil, nil, err
	}
	out = append(out, UnreadReportAlerts(account, unread)...)
	out = append(out, IncompleteSellAlerts(instance, entries, strategy)...)
	out = append(out, SellEndedAlerts(instance, entries, strategy)...)
	return account, out, orders, unreadable, nil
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
			Key: o.unacknowledgedKey(), Kind: KindUnacknowledged, Severity: Urgent, AccountID: o.AccountID, At: o.CommittedAt,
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
		Body:  fmt.Sprintf("The log holds an order record this build cannot read: %v. Venue reports the engine did not read and orders the venue has not acknowledged are therefore not listed here, and there may be some. Check IBKR for open orders; the account's other alerts are listed as usual.", reason),
	}
}
