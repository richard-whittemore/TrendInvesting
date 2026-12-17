package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// writeIRALog writes the synthetic IRA run of iraEntries, then extra, as a
// durable log and returns its path.
func writeIRALog(t *testing.T, extra ...journal.Entry) string {
	t.Helper()
	var buf memoryFile
	log, err := journal.CreateLog(&buf, journal.NewLogHeader("h", "v"))
	if err != nil {
		t.Fatal(err)
	}
	var group []journal.Entry
	for _, e := range append(iraEntries(t, "trad-ira"), extra...) {
		if e.Kind == journal.KindInput && len(group) > 0 {
			if err := log.Append(group); err != nil {
				t.Fatal(err)
			}
			group = nil
		}
		group = append(group, e)
	}
	if err := log.Append(group); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// venueReport is IBKR's report that the IRA run's sell is working; one that
// names no instrument does not validate, so the engine did not read it.
func venueReport(t *testing.T, id string, readable bool) journal.Entry {
	t.Helper()
	when := sessions.Add(25 * time.Hour)
	p := event.LimitOrderLifecyclePayload{ClientOrderID: "tw-sell", OccurredAt: when}
	if readable {
		p = event.LimitOrderLifecyclePayload{AccountID: "trad-ira", ClientOrderID: "tw-sell", OrderID: "7", InstrumentID: "AAA", Side: event.OrderSideSell,
			Status: event.OrderLifecycleStatusSubmitted, Quantity: 10, LimitPrice: 101, OccurredAt: when}
	}
	return journal.Entry{Kind: journal.KindInput, Envelope: iraEnvelope(t, 6, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, id, when, p)}
}

// TestTheDashboardShowsUnreadVenueReportsAndUnacknowledgedOrders: the page
// and the JSON list both from the journal alone, for an account whose
// instance is unknown too, and an order leaves the list once IBKR's report on
// it is read (docs/manual/alerts-and-dashboard.md, "Reading the page").
func TestTheDashboardShowsUnreadVenueReportsAndUnacknowledgedOrders(t *testing.T) {
	const unread, waiting = "trad-ira: venue report ack-bad not read", "trad-ira: order tw-sell not acknowledged"
	for name, tc := range map[string]struct {
		report       journal.Entry
		unread, wait bool
	}{
		"the report does not read": {venueReport(t, "ack-bad", false), true, true},
		"the report reads":         {venueReport(t, "ack", true), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHandlerFor([]string{writeIRALog(t, tc.report)}, nil)
			for _, url := range []string{"/", "/api/summary.json"} {
				rec := get(h, http.MethodGet, url)
				body := rec.Body.String()
				if rec.Code != http.StatusOK || !strings.Contains(body, "sell of AAA incomplete") {
					t.Fatalf("%s: status %d, or the sell's own alert is absent:\n%s", url, rec.Code, body)
				}
				if got := strings.Contains(body, unread); got != tc.unread {
					t.Errorf("%s: lists the unread report %v, want %v", url, got, tc.unread)
				}
				if got := strings.Contains(body, waiting); got != tc.wait {
					t.Errorf("%s: lists the unacknowledged order %v, want %v", url, got, tc.wait)
				}
			}
		})
	}
}

// TestOrderRecordsThatDoNotReadAreSaidAndHideNothing: a decision the order
// alerts cannot be derived past is said as an urgent alert of its own, never
// shown as no alert, and the account's card and its other alerts still show.
func TestOrderRecordsThatDoNotReadAreSaidAndHideNothing(t *testing.T) {
	when := sessions.Add(25 * time.Hour)
	path := writeIRALog(t,
		journal.Entry{Kind: journal.KindInput, Envelope: iraEnvelope(t, 6, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "s2", when, event.SessionClosedPayload{PeriodEnd: when, InstrumentIDs: []string{"SPY"}})},
		journal.Entry{Kind: journal.KindDecision, Envelope: iraEnvelope(t, 7, event.OrderLifecycleEventType, event.OrderLifecycleSyntheticVersion, "synthetic-bad", when, event.LimitOrderLifecyclePayload{ClientOrderID: "tw-sell", OccurredAt: when})})
	a := summaryOf(t, newHandlerFor([]string{path}, nil))
	var said, others int
	for _, al := range a.Alerts {
		switch al.Kind {
		case report.KindJournalRefused:
			said++
			if al.Severity != report.Urgent || !strings.Contains(al.Body, "synthetic-bad") {
				t.Errorf("the notice %+v, want it urgent and naming the record", al)
			}
		case report.KindSellIncomplete, report.KindRebalanceWithheld:
			others++
		}
	}
	if said != 1 || others != 2 {
		t.Errorf("%d notices and %d other alerts, want 1 and 2: %+v", said, others, a.Alerts)
	}
}
