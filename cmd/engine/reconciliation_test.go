package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A match ends the earlier difference's standing without lifting the Halt.
// If the same residual returns at the close it is a new difference (ADR 0019,
// amendment of 2026-10-21, point 6).
func TestUnverifiableAlertThenMatchAndRecurringCloseDifference(t *testing.T) {
	page := unverifiableAlertThenMatchAndClose(t, event.ReconciliationPayload{
		Unreadable: []string{event.ReconciliationComponentCash},
		Positions:  []event.AccountPosition{{InstrumentID: "SPY", Quantity: 9}},
	})
	const want = "unverifiable: the broker's total cash could not be read; SPY: book 10, expected 10, broker 9 (residual -1)"
	if !strings.Contains(page.Body, want) {
		t.Errorf("missing private position difference: %q", page.Body)
	}
	checkUnverifiablePublicBody(t, page.PublicBody, "SPY", "book 10", "expected 10", "broker 9", "residual -1")
}

func TestUnverifiableCashResidualIsPrivate(t *testing.T) {
	page := unverifiableAlertThenMatchAndClose(t, event.ReconciliationPayload{
		Unreadable: []string{event.ReconciliationComponentPositions}, TotalCash: 999.99, Currency: "USD",
	})
	for _, want := range []string{
		"unverifiable: the broker's positions could not be read; total cash: book 1000.00",
		"expected 1000.00 USD, broker 999.99 (residual -0.01)",
		"cash is compared as one net total",
	} {
		if !strings.Contains(page.Body, want) {
			t.Errorf("private alert missing %q: %q", want, page.Body)
		}
	}
	checkUnverifiablePublicBody(t, page.PublicBody, "total cash:", "1000.00", "0.00", "999.99", "-0.01")
}

func checkUnverifiablePublicBody(t *testing.T, body string, private ...string) {
	t.Helper()
	if body == "" || !strings.Contains(body, "the reconciliation could not be verified") ||
		!strings.Contains(body, "see the private channel") {
		t.Errorf("want a public notice directing the owner to the private channel, got %q", body)
	}
	for _, fragment := range private {
		if strings.Contains(body, fragment) {
			t.Errorf("public alert exposes %q: %q", fragment, body)
		}
	}
}

func unverifiableAlertThenMatchAndClose(t *testing.T, obs event.ReconciliationPayload) report.Alert {
	t.Helper()
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), opts.build, 2)
	positions := func(q int64) []event.AccountPosition {
		return []event.AccountPosition{{InstrumentID: "SPY", Quantity: q}}
	}
	book := event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
			AccountID: feed.account, AsOf: boostSession(0), Currency: "USD", NetLiquidation: 5000, Positions: positions(10),
		},
		SettledCash: new(float64(1000)), TotalCash: 1000,
	}
	feed.send(event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, "book", book.AsOf, book)
	obs.AccountID, obs.ReconciliationID = feed.account, "first"
	obs.Trigger, obs.AsOf = event.ReconciliationTriggerMorning, boostSession(1).Add(-time.Hour)
	feed.send(event.ReconciliationEventType, event.ReconciliationSchemaVersion, "first", obs.AsOf, obs)
	obs.ReconciliationID, obs.AsOf = "match", obs.AsOf.Add(time.Minute)
	obs.Unreadable, obs.Positions, obs.TotalCash, obs.Currency = []string{}, positions(10), 1000, "USD"
	feed.send(event.ReconciliationEventType, event.ReconciliationSchemaVersion, "match", obs.AsOf, obs)
	book.AsOf, book.Positions = boostSession(1), positions(9)
	feed.send(event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, "close", book.AsOf, book)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	entries := recoverFile(t, opts.logPath).Entries
	var envelopes []event.Envelope
	var results []event.ReconciliationResultPayload
	for _, entry := range entries {
		e := entry.Envelope
		envelopes = append(envelopes, e)
		if e.Type == event.ReconciliationResultEventType {
			var r event.ReconciliationResultPayload
			if err := json.Unmarshal(e.Payload, &r); err != nil {
				t.Fatal(err)
			}
			results = append(results, r)
		}
	}
	if len(results) != 3 || results[0].Classification != event.ReconciliationUnverifiable ||
		results[1].InputID != "match" || results[1].Classification != event.ReconciliationMatched ||
		results[2].InputID != "close" || results[2].Classification != event.ReconciliationUnexplained {
		t.Fatalf("want a halt, a match and a new close difference, got %+v", results)
	}
	alerts, _, err := report.JournalAlerts(envelopes, entries, "boost")
	if err != nil {
		t.Fatal(err)
	}
	pages := report.Fresh(alerts, nil)
	if len(pages) != 2 || pages[0].Kind != report.KindReconciliation || pages[1].Kind != report.KindReconciliation ||
		!strings.Contains(pages[1].Body, "close-snapshot:close") || !strings.Contains(pages[1].Body, "account is Halted") {
		t.Fatalf("want only the initial and recurring difference alerts, got %+v", pages)
	}
	return pages[0]
}
