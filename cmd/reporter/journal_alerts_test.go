package main

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// everyOrderAlertEntries is the synthetic IRA run of iraEntries, which holds
// a withheld rebalance and an incomplete sell IBKR never reported on, with
// one sell cancelled, one retired and one venue report the engine did not
// read.
func everyOrderAlertEntries(t *testing.T) []journal.Entry {
	t.Helper()
	base := iraEntries(t, "trad-ira")
	at := t0.Add(time.Hour)
	sell := func(id, instrument string) event.OrderReleasedPayload {
		return event.OrderReleasedPayload{AccountID: "trad-ira", PlanID: "plan:" + id, Tag: "targets", ClientOrderID: id, InstrumentID: instrument,
			Side: event.OrderSideSell, Quantity: 10, LimitPrice: 101, Mode: event.TradingModePaper, Send: true,
			Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, ExposureBefore: 0.5, ExposureAfter: 0.98, OrderFraction: 0.48, OrdersInDecision: 1}}
	}
	entries := append([]journal.Entry{}, base[:4]...)
	add := func(kind, typ string, version uint32, id string, when time.Time, p any) {
		entries = append(entries, journal.Entry{Kind: kind, Envelope: envelope(t, uint64(len(entries)+1), typ, version, id, when, p)})
	}
	add(journal.KindDecision, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "release-ret", t0, sell("tw-ret", "BBB"))
	add(journal.KindDecision, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "release-end", t0, sell("tw-end", "CCC"))
	add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "end", at, event.LimitOrderLifecyclePayload{AccountID: "trad-ira",
		ClientOrderID: "tw-end", OrderID: "7", InstrumentID: "CCC", Side: event.OrderSideSell, Status: event.OrderLifecycleStatusCanceled, Quantity: 10, LimitPrice: 101, OccurredAt: at})
	add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired", at, event.OrderRetiredPayload{AccountID: "trad-ira",
		ClientOrderID: "tw-ret", InstrumentID: "BBB", Side: event.OrderSideSell, Quantity: 10, LimitPrice: 101,
		Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at})
	add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack-bad", at, event.LimitOrderLifecyclePayload{ClientOrderID: "tw-sell", OccurredAt: at})
	next := t0.Add(24 * time.Hour)
	add(journal.KindInput, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "s1", next, event.SessionClosedPayload{PeriodEnd: next, InstrumentIDs: []string{"SPY"}})
	return entries
}

// TestTheReportersJournalAlertsKeepTheirOrderKeysAndText: what the reporter
// takes from the journal is each rule's alerts, whole and in this order:
// the engine's own incidents, unread venue reports, incomplete sells, ended
// sells, then the orders' notices, which need its clock, its -ack-within and
// what it has delivered (ADR 0019, "Alerting"; docs/manual/
// alerts-and-dashboard.md).
func TestTheReportersJournalAlertsKeepTheirOrderKeysAndText(t *testing.T) {
	entries := everyOrderAlertEntries(t)
	path := filepath.Join(t.TempDir(), "run.log")
	writeEntriesLog(t, path, entries)
	envelopes := make([]event.Envelope, len(entries))
	for i, e := range entries {
		envelopes[i] = e.Envelope
	}
	now, within := t0.Add(25*time.Hour), 10*time.Minute
	const momentum = event.TargetWeightStrategyMomentum
	const overdueTitle = "trad-ira: order tw-sell not acknowledged"
	const overdueBody = "Order sell 10 AAA, limit 101.00, client order ID tw-sell was committed at 2024-01-02T21:00:00Z and the venue has not acknowledged it within 10m0s. The adapter has received it, so it was sent, lost, or is still waiting at the adapter. Do not place it by hand: check IBKR for an order whose orderRef is tw-sell first, since a second order with the same tag is unknown to reconciliation (ADR 0019)."
	for name, tc := range map[string]struct {
		now  time.Time
		seen map[string]bool
		keys []string
	}{
		"overdue, one page delivered before its acknowledgement": {now, map[string]bool{"stdout|order-unacknowledged:tw-end@trad-ira": true}, []string{
			"order-unacknowledged:tw-sell@trad-ira", "order-retired:tw-ret@trad-ira", "order-acknowledged:tw-end@trad-ira"}},
		"overdue, nothing delivered": {now, map[string]bool{}, []string{
			"order-unacknowledged:tw-sell@trad-ira", "order-retired:tw-ret@trad-ira"}},
		"inside the allowed time": {t0.Add(within - time.Second), map[string]bool{}, []string{"order-retired:tw-ret@trad-ira"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, account, got, err := readJournal(path, "trad-ira", tc.now, within, tc.seen)
			if err != nil || account != "trad-ira" {
				t.Fatalf("account %q, err %v", account, err)
			}
			want, err := report.Alerts(envelopes, "trad-ira")
			if err != nil {
				t.Fatal(err)
			}
			orders, unread, err := report.OrderLifecycles(entries, momentum)
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range [][]report.Alert{
				want, report.UnreadReportAlerts("trad-ira", unread), report.IncompleteSellAlerts("trad-ira", entries, momentum), report.SellEndedAlerts("trad-ira", entries, momentum),
			} {
				if len(part) == 0 {
					t.Fatal("the run raises no alert of one of the kinds")
				}
			}
			want = append(want, report.UnreadReportAlerts("trad-ira", unread)...)
			want = append(want, report.IncompleteSellAlerts("trad-ira", entries, momentum)...)
			want = append(want, report.SellEndedAlerts("trad-ira", entries, momentum)...)
			want = append(want, report.UnacknowledgedAlertsFor(momentum, orders, tc.now, within, func(key string) bool { return tc.seen["stdout|"+key] })...)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("alerts\n%+v\nwant\n%+v", got, want)
			}
			if len(got) < len(tc.keys) {
				t.Fatalf("%d alerts, want at least %d", len(got), len(tc.keys))
			}
			for _, a := range got {
				if a.Kind == report.KindUnacknowledged && (a.Title != overdueTitle || a.Body != overdueBody || !a.At.Equal(tc.now) || a.Severity != report.Urgent) {
					t.Errorf("the overdue order's page changed: %+v", a)
				}
			}
			for i, a := range got[len(got)-len(tc.keys):] {
				if a.Key != tc.keys[i] {
					t.Errorf("order notice %d is %q, want %q", i, a.Key, tc.keys[i])
				}
			}
		})
	}
}

// TestTheReporterGivesABoostRetiredOrderTheCautiousNotice: the reporter
// passes the run's own strategy to the orders' notices, so a Boost run's
// retired order gets the notice that asks for the IBKR check of open orders
// and executions by orderRef, never Momentum's "never sent" wording: a
// broker listing the notice does not read may have named the order (fail
// closed, AGENTS.md; docs/manual/order-lifecycle.md).
func TestTheReporterGivesABoostRetiredOrderTheCautiousNotice(t *testing.T) {
	entries := boostEntries(t, event.TradingModePaper, false)
	at := t0.Add(24 * time.Hour)
	retired := event.OrderRetiredPayload{AccountID: "DU1234567", ClientOrderID: "tw-a", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 101,
		Reason: event.OrderRetiredSessionOver, Detail: "order tw-a was released for an earlier session; its session is over, so it is never sent",
		RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
	entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, uint64(len(entries)+1), event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired", at, retired)})
	path := filepath.Join(t.TempDir(), "run.log")
	writeEntriesLog(t, path, entries)
	_, _, _, alerts, err := readJournal(path, "boost", at.Add(time.Hour), 10*time.Minute, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	var notices []report.Alert
	for _, a := range alerts {
		if a.Kind == report.KindRetired {
			notices = append(notices, a)
		}
	}
	if len(notices) != 1 || notices[0].Key != "order-retired:tw-a@DU1234567" {
		t.Fatalf("retirement notices %+v, want one under the ordinary key", notices)
	}
	body := notices[0].Body
	for _, unsafe := range []string{"never sent", "No venue received it", "none will acknowledge it"} {
		if strings.Contains(body, unsafe) {
			t.Errorf("body %q, want no assurance of non-delivery (%q)", body, unsafe)
		}
	}
	for _, want := range []string{"may have reached IBKR", "check IBKR open orders and executions by orderRef tw-a", "reason: " + event.OrderRetiredSessionOver} {
		if !strings.Contains(body, want) {
			t.Errorf("body %q, want %q", body, want)
		}
	}
}
