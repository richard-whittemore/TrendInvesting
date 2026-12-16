package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// paperEntries is a synthetic paper Boost run that releases one order to be
// sent, followed by acknowledged's venue report when it is set.
func paperEntries(t *testing.T, acknowledged bool) []journal.Entry {
	t.Helper()
	return boostEntries(t, event.TradingModePaper, acknowledged)
}

// boostEntries is paperEntries for a Boost run in the given mode.
func boostEntries(t *testing.T, mode string, acknowledged bool) []journal.Entry {
	t.Helper()
	cfg := event.TargetWeightConfigurationPayload{StrategyID: event.TargetWeightStrategyBoost, AccountID: "DU1234567", Mode: mode, Adapter: event.AdapterIBKR, Boost: event.BoostConfiguration{InstrumentID: "SPY", InvestedFraction: 0.98, BoostSize: 1.5, RSIPeriod: 2, RSIEntry: 10, TrendDays: 200, ExitSMA: 5, WarmUpStart: "2024-01-02"},
		Limits:    event.MarginLimits{MaxExposure: 1.5, MaxOrdersPerDecision: 1, MaxOrderFraction: 1, PriceBand: 0.05, ExcessLiquidityWarning: 0.4, ExcessLiquidityUrgent: 0.2, ExcessLiquidityStaleMinutes: 30},
		Execution: event.ExecutionConfiguration{MaxSnapshotAge: 30}}
	released := event.OrderReleasedPayload{AccountID: "DU1234567", PlanID: "p", Tag: "targets:0", ClientOrderID: "tw-a", InstrumentID: "SPY",
		Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 101, Mode: mode, Send: mode != event.TradingModeDryRun,
		Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, ExposureBefore: 0, ExposureAfter: 0.23, OrderFraction: 0.23, OrdersInDecision: 1}}
	closed := event.SessionClosedPayload{PeriodEnd: t0, InstrumentIDs: []string{"SPY"}}
	entries := []journal.Entry{
		{Kind: journal.KindInput, Envelope: envelope(t, 1, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "cfg", t0.Add(-time.Hour), cfg)},
		{Kind: journal.KindInput, Envelope: envelope(t, 2, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session", t0, closed)},
		{Kind: journal.KindDecision, Envelope: envelope(t, 3, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "release", t0, released)},
	}
	if acknowledged {
		at := t0.Add(time.Minute)
		ack := event.LimitOrderLifecyclePayload{AccountID: "DU1234567", ClientOrderID: "tw-a", OrderID: "7", InstrumentID: "SPY", Side: event.OrderSideBuy,
			Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at}
		entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 4, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack", at, ack)})
	}
	return entries
}

func writeEntriesLog(t *testing.T, path string, entries []journal.Entry) {
	t.Helper()
	var buf syncBuffer
	log, err := journal.CreateLog(&buf, journal.NewLogHeader("h", "v"))
	if err != nil {
		t.Fatal(err)
	}
	var group []journal.Entry
	for _, e := range entries {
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
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestTheReporterAlertsOnceOnAnUnacknowledgedOrderUntilItIsAcknowledged: an
// order to be sent with no acknowledgement within -ack-within reaches the
// owner once; its acknowledgement then sends one routine notice that it
// cleared (ADR 0019, "Alerting").
func TestTheReporterAlertsOnceOnAnUnacknowledgedOrderUntilItIsAcknowledged(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "paper.log")
	writeEntriesLog(t, logPath, paperEntries(t, false))
	args := []string{"-journal", logPath, "-state", filepath.Join(dir, "state.json"), "-channel", "stdout,ntfy", "-ack-within", "10m"}
	now := func() time.Time { return t0.Add(time.Hour) }

	var first, second, third bytes.Buffer
	if err := run(args, fakeEnv, now, &first, fakeClient); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(first.String(), "order tw-a not acknowledged") || !strings.Contains(first.String(), "[urgent]") {
		t.Fatalf("first run:\n%s", first.String())
	}
	if err := run(args, fakeEnv, now, &second, fakeClient); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(second.String(), "not acknowledged") {
		t.Fatalf("second run repeated the alert:\n%s", second.String())
	}
	writeEntriesLog(t, logPath, paperEntries(t, true))
	if err := run(args, fakeEnv, now, &third, fakeClient); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(third.String(), "order tw-a acknowledged") || strings.Contains(third.String(), "not acknowledged") {
		t.Fatalf("after the acknowledgement:\n%s", third.String())
	}
}

// TestAnUnreadVenueReportDoesNotSilenceTheOtherAlerts: a venue report the
// engine refused for not validating is still committed, and the log is
// append-only, so it is in every later reading. It raises its own urgent
// alert once, acknowledges nothing, and the reporter's other alerts keep
// reaching the owner (ADR 0019, "Alerting").
func TestAnUnreadVenueReportDoesNotSilenceTheOtherAlerts(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "paper.log")
	at := t0.Add(time.Minute)
	entries := append(paperEntries(t, false), journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 4, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack-bad", at,
		event.LimitOrderLifecyclePayload{ClientOrderID: "tw-a", OccurredAt: at})})
	writeEntriesLog(t, logPath, entries)
	args := []string{"-journal", logPath, "-state", filepath.Join(dir, "state.json"), "-channel", "stdout,ntfy", "-ack-within", "10m"}
	now := func() time.Time { return t0.Add(time.Hour) }

	var first, second bytes.Buffer
	if err := run(args, fakeEnv, now, &first, fakeClient); err != nil {
		t.Fatalf("first run: %v\n%s", err, first.String())
	}
	for _, want := range []string{"order tw-a not acknowledged", "venue report ack-bad not read"} {
		if !strings.Contains(first.String(), want) {
			t.Errorf("first run lacks %q:\n%s", want, first.String())
		}
	}
	if strings.Contains(first.String(), "journal") && strings.Contains(first.String(), "refused") {
		t.Errorf("the unread report refused the whole journal:\n%s", first.String())
	}
	if err := run(args, fakeEnv, now, &second, fakeClient); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(second.String(), "not read") || strings.Contains(second.String(), "not acknowledged") {
		t.Errorf("second run repeated an alert:\n%s", second.String())
	}
}

// TestABoostFillPastARetiredOrdersQuantityIsPagedOnce: a Boost fill naming
// an order retired as never sent shows IBKR traded it, so it reaches the owner
// as an urgent page even when its quantity is not the order's, once however
// often the reporter runs and whether or not the log has grown since (the
// owner's decision of 2026-10-22; ADR 0019, "Alerting").
func TestABoostFillPastARetiredOrdersQuantityIsPagedOnce(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "paper.log")
	retiredAt, filledAt := t0.Add(time.Minute), t0.Add(2*time.Minute)
	entries := append(paperEntries(t, false),
		journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 4, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired", retiredAt,
			event.OrderRetiredPayload{AccountID: "DU1234567", ClientOrderID: "tw-a", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 101,
				Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: retiredAt})},
		journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 5, event.FillEventType, event.FillTargetWeightVersion, "fill-big", filledAt,
			event.TargetWeightFillPayload{AccountID: "DU1234567", ClientOrderID: "tw-a", FillID: "f1", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 10, Price: 100, FilledAt: filledAt})})
	args := []string{"-journal", logPath, "-state", filepath.Join(dir, "state.json"), "-channel", "stdout,ntfy", "-ack-within", "10m"}
	now := func() time.Time { return t0.Add(time.Hour) }
	report := func() string {
		t.Helper()
		writeEntriesLog(t, logPath, entries)
		var out bytes.Buffer
		if err := run(args, fakeEnv, now, &out, fakeClient); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		return out.String()
	}
	const page = "venue report fill-big not read"
	if first := report(); !strings.Contains(first, page) || strings.Contains(first, "not acknowledged") {
		t.Errorf("first run, want %q and no unacknowledged-order page:\n%s", page, first)
	}
	if second := report(); strings.Contains(second, page) {
		t.Errorf("second run repeated the page:\n%s", second)
	}
	entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session-2", t0.Add(3*time.Minute),
		event.SessionClosedPayload{PeriodEnd: t0.Add(3 * time.Minute), InstrumentIDs: []string{"SPY"}})})
	if third := report(); strings.Contains(third, page) {
		t.Errorf("a run on the grown log repeated the page:\n%s", third)
	}
}

// TestARefusedBoostFillIsPagedAtOnceAndOnlyOnce: a Boost fill the engine
// refused before its order was acknowledged reaches the owner at the next
// firing, before the acknowledgement is due, naming the order and the reason.
// A firing the channel fails keeps the page for the next one, and neither a
// later firing nor the order's acknowledgement sends it again
// (docs/manual/order-lifecycle.md; ADR 0019, "Alerting").
func TestARefusedBoostFillIsPagedAtOnceAndOnlyOnce(t *testing.T) {
	filledAt, at := t0.Add(time.Minute), t0.Add(90*time.Second)
	entries := append(paperEntries(t, false), journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 4, event.FillEventType, event.FillTargetWeightVersion, "fill-big", filledAt,
		event.TargetWeightFillPayload{AccountID: "DU1234567", ClientOrderID: "tw-a", FillID: "f1", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 10, Price: 100, FilledAt: filledAt})})
	pagedAtOnceAndOnlyOnce(t, entries, "fill-big", "past its 9 shares", journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 5, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack", at,
		event.LimitOrderLifecyclePayload{AccountID: "DU1234567", ClientOrderID: "tw-a", OrderID: "7", InstrumentID: "SPY", Side: event.OrderSideBuy,
			Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at})})
}

// TestAStatusReportOnADryRunsOrderIsPagedAtOnceAndOnlyOnce: the same holds
// for IBKR's status report on an order a Boost dry-run released and never
// sent, which the engine refuses (ADR 0026, point 3, "Mode"; ADR 0019,
// "Alerting").
func TestAStatusReportOnADryRunsOrderIsPagedAtOnceAndOnlyOnce(t *testing.T) {
	at := t0.Add(time.Minute)
	entries := append(boostEntries(t, event.TradingModeDryRun, false), journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 4, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "status-dry", at,
		event.LimitOrderLifecyclePayload{AccountID: "DU1234567", ClientOrderID: "tw-a", OrderID: "7", InstrumentID: "SPY", Side: event.OrderSideBuy,
			Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at})})
	closed := t0.Add(90 * time.Second)
	pagedAtOnceAndOnlyOnce(t, entries, "status-dry", "this dry-run released and never sent", journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 5, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session-2", closed,
		event.SessionClosedPayload{PeriodEnd: closed, InstrumentIDs: []string{"SPY"}})})
}

// pagedAtOnceAndOnlyOnce fires the reporter on a log whose input is a venue
// report the engine refused for reason: the first firing pages it, one the
// channel failed is sent at the next, and no firing after that, the log grown
// by later included, sends it again.
func pagedAtOnceAndOnlyOnce(t *testing.T, entries []journal.Entry, input, reason string, later journal.Entry) {
	t.Helper()
	down, posts := true, 0 // how many times ntfy took the page
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if strings.Contains(string(body)+r.Header.Get("Title"), input) {
			posts++
		}
	}))
	t.Cleanup(server.Close)
	fakeEnv := env(map[string]string{"TI_NTFY_TOPIC": "topic", "TI_NTFY_SERVER": server.URL})
	dir := t.TempDir()
	logPath := filepath.Join(dir, "paper.log")
	args := []string{"-journal", logPath, "-state", filepath.Join(dir, "state.json"), "-channel", "stdout,ntfy", "-ack-within", "10m"}
	now := func() time.Time { return t0.Add(2 * time.Minute) }
	fire := func() string {
		t.Helper()
		writeEntriesLog(t, logPath, entries)
		var out bytes.Buffer
		if err := run(args, fakeEnv, now, &out, server.Client()); (err != nil) != down {
			t.Fatalf("%v\n%s", err, out.String())
		}
		return out.String()
	}
	page := "venue report " + input + " not read"
	first := fire()
	for _, want := range []string{page, "[urgent]", `"tw-a"`, reason} {
		if !strings.Contains(first, want) {
			t.Errorf("first firing lacks %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, "not acknowledged") {
		t.Errorf("the order is not overdue yet:\n%s", first)
	}
	down = false
	for range 2 {
		fire()
		if posts != 1 {
			t.Errorf("ntfy took the page %d times, want once, after it failed at first", posts)
		}
	}
	entries = append(entries, later)
	if last := fire(); strings.Contains(last, page) || posts != 1 {
		t.Errorf("a firing on the grown log repeated the page (ntfy took it %d times):\n%s", posts, last)
	}
}

func TestTheAcknowledgementBoundMustBePositive(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-ack-within", "0s"}
	if err := run(args, fakeEnv, time.Now, &bytes.Buffer{}, fakeClient); err == nil || !strings.Contains(err.Error(), "-ack-within must be positive") {
		t.Fatalf("-ack-within 0s: err = %v", err)
	}
}
