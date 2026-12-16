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
		PreviousLogFinalHash: "sha256:12b994854900a224371853978dc0912a7d4d73c9ac7817b1d0194ae194659465",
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
