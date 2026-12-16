package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

var updateWireFixtures = flag.Bool("update-wire-fixtures", false, "rewrite testdata/run-approved-fresh.json from the tool's output")

// TestTheOperatorToolWritesTheFreshRunApprovalFixture: the approval the tool
// writes after a run that ended latched and Degraded, with its incident's
// sale planned, is the synthetic fixture the engine, journal-query, the data job
// and the IBKR adapter's tests read. It names the previous log, its final
// hash and the incident in force with its whole scope (ADR 0015, ADR 0027;
// ADR 0019, amended 2026-09-24, "The state survives a restart").
func TestTheOperatorToolWritesTheFreshRunApprovalFixture(t *testing.T) {
	const account, incident = "joint", "engine-state:joint:1"
	dir := t.TempDir()
	logPath, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	previousLog(t, logPath,
		event.Envelope{ID: "targets-decided:joint:1", Type: event.TargetsDecidedEventType, SchemaVersion: event.TargetsDecidedSchemaVersion, Payload: encoded(t, boostDecision(true))},
		event.Envelope{ID: "order-released:order-fixture-1", Type: event.OrderReleasedEventType, SchemaVersion: event.OrderReleasedSchemaVersion,
			Payload: encoded(t, event.OrderReleasedPayload{AccountID: account, PlanID: "p", Tag: "d", ClientOrderID: "order-fixture-1", InstrumentID: "SPY", Side: event.OrderSideBuy,
				Quantity: 1, LimitPrice: 1, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 100, ReferencePrice: 1, OrdersInDecision: 1}})},
		event.Envelope{ID: incident, Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
			Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "synthetic fixture",
				ScopeInstrumentIDs: []string{"SPY"}, ScopeOrderIDs: []string{"order-fixture-1"}, ScopeCashComponents: []string{event.ReconciliationComponentCash}})},
		event.Envelope{ID: "order-planned:sale-fixture-1", Type: event.OrderPlannedEventType, SchemaVersion: event.OrderPlannedSafetyVersion,
			Payload: encoded(t, event.OrderPlannedPayload{AccountID: account, Tag: incident, ClientOrderID: "sale-fixture-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90,
				Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, NetLiquidation: 4000, HeldQuantity: 5, ReferencePrice: 90, PriceBand: 0.05,
				Sale: event.SaleFigures{Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, SnapshotID: "broker:1", ToTarget: 5, WithinHolding: 5, NeverBelow: 5}})},
	)
	if _, err := invoke(t, "approve", "-log", logPath, "-account", account, "-by", "owner", "-at", wireAt, "-out", out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	const fixture = "testdata/run-approved-fresh.json"
	if *updateWireFixtures {
		if err := os.WriteFile(fixture, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the tool wrote\n%s\nthe fixture holds\n%s", got, want)
	}
}
