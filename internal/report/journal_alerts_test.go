package report_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

func envelopesOf(entries []journal.Entry) []event.Envelope {
	out := make([]event.Envelope, len(entries))
	for i, e := range entries {
		out[i] = e.Envelope
	}
	return out
}

// TestTheReporterAndTheDashboardShareOneJournalList: the dashboard's list is
// the reporter's, followed by the orders the venue has not acknowledged,
// which the reporter adds by its own clock (ADR 0019, "Alerting").
func TestTheReporterAndTheDashboardShareOneJournalList(t *testing.T) {
	entries := momentumOrders(t)
	shared, orders, err := report.JournalAlerts(envelopesOf(entries), entries, iraInstance)
	if err != nil || len(shared) == 0 || len(orders) == 0 {
		t.Fatalf("alerts %+v, orders %+v, err %v", shared, orders, err)
	}
	page, err := report.JournalAlertsForDashboard(envelopesOf(entries), entries, iraInstance)
	if err != nil || len(page) != len(shared)+1 || !reflect.DeepEqual(page[:len(shared)], shared) {
		t.Fatalf("the dashboard lists %+v (err %v), want the reporter's %+v and one order more", page, err, shared)
	}
	overdue := report.UnacknowledgedAlerts(orders, day(3), 1, func(string) bool { return false })
	last := page[len(shared)]
	if len(overdue) != 1 || last.Key != overdue[0].Key || last.Title != overdue[0].Title || last.Kind != overdue[0].Kind || last.Severity != overdue[0].Severity {
		t.Errorf("the dashboard's order alert %+v is not the reporter's incident %+v", last, overdue)
	}
	if !last.At.Equal(orders[0].CommittedAt) {
		t.Errorf("dated %s, want the order's commit %s: the page has no clock of its own", last.At, orders[0].CommittedAt)
	}
}

// TestOnlyTheDashboardAcceptsAnUnknownInstance: the one difference kept in
// the shared list: the reporter refuses a momentum account without its
// instance, and the page shows its incidents without unit commands (ADR 0019,
// "Alerting").
func TestOnlyTheDashboardAcceptsAnUnknownInstance(t *testing.T) {
	entries := momentumOrders(t)
	if _, _, err := report.JournalAlerts(envelopesOf(entries), entries, ""); err == nil || !strings.Contains(err.Error(), "engine instance") {
		t.Errorf("the reporter's list without an instance: err %v, want a refusal", err)
	}
	page, err := report.JournalAlertsForDashboard(envelopesOf(entries), entries, "")
	if err != nil || len(ofKind(page, report.KindSellIncomplete)) != 1 || len(ofKind(page, report.KindVenueReportUnread)) != 1 || len(ofKind(page, report.KindUnacknowledged)) != 1 {
		t.Fatalf("the dashboard's list without an instance: %+v, err %v", page, err)
	}
	for _, a := range page {
		if strings.Contains(a.Body, "ti-adapter@") || strings.Contains(a.Body, "ti-engine@") {
			t.Errorf("an unknown instance's alert names a unit: %s", a.Body)
		}
	}
}

// TestOrdersThatDoNotReadRefuseTheReporterAndAreSaidOnTheDashboard: the
// reporter refuses the journal (and says so itself); the page keeps the other
// alerts and says which are missing.
func TestOrdersThatDoNotReadRefuseTheReporterAndAreSaidOnTheDashboard(t *testing.T) {
	entries := momentumOrders(t)
	run := &logRun{t: t, seq: uint64(len(entries)), out: entries}
	run.add(journal.KindDecision, event.OrderLifecycleEventType, event.OrderLifecycleSyntheticVersion, "synthetic-bad", day(2), event.LimitOrderLifecyclePayload{ClientOrderID: "tw-sell-a", OccurredAt: day(2)})
	if got, _, err := report.JournalAlerts(envelopesOf(run.out), run.out, iraInstance); err == nil || got != nil {
		t.Errorf("the reporter's list = %+v, err %v, want a refusal", got, err)
	}
	page, err := report.JournalAlertsForDashboard(envelopesOf(run.out), run.out, iraInstance)
	if err != nil || len(ofKind(page, report.KindSellIncomplete)) != 1 {
		t.Fatalf("the dashboard's list = %+v, err %v, want the incomplete sell kept", page, err)
	}
	if said := ofKind(page, report.KindJournalRefused); len(said) != 1 || said[0].Severity != report.Urgent || !strings.Contains(said[0].Body, "synthetic-bad") {
		t.Errorf("what is missing is not said: %+v", page)
	}
}

// TestNoOrderWaitsOnceAcknowledgedRetiredOrNeverToBeSent: only an order to
// be sent that the venue has not reported on is listed.
func TestNoOrderWaitsOnceAcknowledgedRetiredOrNeverToBeSent(t *testing.T) {
	for name, settle := range map[string]func(*logRun, event.OrderReleasedPayload) event.OrderReleasedPayload{
		"acknowledged": func(r *logRun, o event.OrderReleasedPayload) event.OrderReleasedPayload {
			r.release(0, o)
			r.acknowledge(o, day(1))
			return o
		},
		"retired": func(r *logRun, o event.OrderReleasedPayload) event.OrderReleasedPayload {
			r.release(0, o)
			r.sellRetire(day(1), o)
			return o
		},
		"dry run": func(r *logRun, o event.OrderReleasedPayload) event.OrderReleasedPayload {
			o.Mode, o.Send = event.TradingModeDryRun, false
			r.release(0, o)
			return o
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t, out: newIRAStreamEntries(t)}
			run.seq = uint64(len(run.out))
			settle(run, iraSell("tw-sell-a"))
			page, err := report.JournalAlertsForDashboard(envelopesOf(run.out), run.out, iraInstance)
			if err != nil || len(ofKind(page, report.KindUnacknowledged)) != 0 {
				t.Errorf("listed %+v, err %v, want no order waiting", page, err)
			}
		})
	}
}

// newIRAStreamEntries is the synthetic IRA's configuration as a log's record.
func newIRAStreamEntries(t *testing.T) []journal.Entry {
	t.Helper()
	var out []journal.Entry
	for _, e := range newIRAStream(t).out {
		out = append(out, journal.Entry{Kind: journal.KindInput, Envelope: e})
	}
	return out
}

// momentumOrders is a synthetic IRA run with one sell IBKR has not
// acknowledged, still incomplete at the next close, and one venue report the
// engine did not read.
func momentumOrders(t *testing.T) []journal.Entry {
	t.Helper()
	run := &logRun{t: t, out: newIRAStreamEntries(t)}
	run.seq = uint64(len(run.out))
	run.session(0)
	run.release(0, iraSell("tw-sell-a"))
	run.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack-bad", day(1), event.LimitOrderLifecyclePayload{ClientOrderID: "tw-sell-a", OccurredAt: day(1)})
	run.session(1)
	return run.out
}
