package main

import (
	"reflect"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestTheEngineReadsTheOperatorToolsFreshRunApprovalFixture: the engine reads
// the previous log, its final hash and the incident in force from the
// approval file the operator tool writes for a fresh run (cmd/operator,
// TestTheOperatorToolWritesTheFreshRunApprovalFixture; ADR 0015, ADR 0027).
func TestTheEngineReadsTheOperatorToolsFreshRunApprovalFixture(t *testing.T) {
	approval, err := readApproval("../operator/testdata/run-approved-fresh.json")
	if err != nil {
		t.Fatal(err)
	}
	want := event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-1.log",
		PreviousLogFinalHash: "sha256:ac962d447f7a4cf534c91ca3c0ca3d3633e493efcea623c5b30ba2448bd794a4",
		ApprovedBy:           "owner", ApprovedAt: time.Date(2026, 10, 17, 14, 30, 5, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(true)},
		IncidentInForce: &event.IncidentInForce{
			IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded,
			ScopeInstrumentIDs: []string{"SPY"}, ScopeCashComponents: []string{event.ReconciliationComponentCash}, ScopeOrderIDs: []string{"order-fixture-1"},
			ScopeOrderInstruments: []event.OrderInstrument{{OrderID: "order-fixture-1", InstrumentID: "SPY"}},
			SaleAttempted:         new(true), SaleClientOrderID: "sale-fixture-1",
		},
	}
	if !reflect.DeepEqual(approval, want) {
		t.Errorf("the engine read %+v, incident %+v, want %+v, incident %+v", approval, approval.IncidentInForce, want, want.IncidentInForce)
	}
}
