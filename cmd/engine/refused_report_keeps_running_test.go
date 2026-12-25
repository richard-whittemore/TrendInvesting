package main

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A venue report on an order the run retired as never sent is refused and
// its refusal recorded, but the engine goes on: the next input is applied
// and the run stops cleanly. It is the adapter that stops, for a person to
// reconcile (ADR 0026, point 2, "Boost", amended 2026-10-22;
// docs/manual/operator.md, "A report on a cleared order"). Only a refused
// broker snapshot or reconciliation stops the run (event.RefusalStopsRun).
func TestAVenueReportOnARetiredOrderIsRefusedAndTheEngineKeepsRunning(t *testing.T) {
	opts, cfg := paperBoostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
	session := feedUntilReleased(t, feed)
	order := feed.released[0]
	at := boostSession(session).Add(time.Minute)
	retirement := event.OrderRetiredPayload{
		AccountID: order.AccountID, ClientOrderID: order.ClientOrderID, InstrumentID: order.InstrumentID, Side: order.Side,
		QuantityScale: order.QuantityScale, Quantity: order.Quantity, LimitPrice: order.LimitPrice, Reason: event.OrderRetiredSessionOver,
		Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at,
	}
	if err := feed.trySend(event.OrderRetiredEventType, retirement.SchemaVersion(), "retired:"+order.ClientOrderID, at, retirement); err != nil {
		t.Fatalf("setup: the retirement was refused: %v", err)
	}
	at = at.Add(time.Minute)
	report := lifecycle(order, event.OrderLifecycleStatusSubmitted, at)
	err := feed.trySend(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "report:retired", at, report)
	if err == nil || !strings.Contains(err.Error(), "retired as never sent") {
		t.Fatalf("a report on the retired order = %v, want it refused as contradicting the retirement", err)
	}
	// The refusal is recorded and spent its sequence; the engine goes on.
	feed.sequence++
	later := at.Add(time.Minute)
	if err := feed.trySend(event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "report:later", later, lifecycle(order, event.OrderLifecycleStatusSubmitted, later)); err == nil || !strings.Contains(err.Error(), "retired as never sent") {
		t.Errorf("the report after the refused one = %v, want it read and refused in its turn, not %q", err, "the run stopped")
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("run = %v, want a clean stop: the refusal alone ends nothing", err)
	}
	if got := refusalsIn(t, opts.logPath); len(got) != 2 || got[0].Envelope.CausationID != "report:retired" {
		t.Errorf("the log holds %+v, want one record refusing each report", got)
	}
}
