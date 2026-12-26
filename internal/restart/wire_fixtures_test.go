package restart_test

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// engineWireFixture is the decision the engine's tests journal into
// internal/targetweight/testdata/wire/name, as the approved log holds it
// (internal/targetweight/wire_fixtures_restart_test.go; ADR 0015).
func engineWireFixture(t *testing.T, name string) journal.Entry {
	t.Helper()
	raw, err := os.ReadFile("../targetweight/testdata/wire/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var env event.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return journal.Entry{Kind: journal.KindDecision, Envelope: env}
}

// TestTheRestartCheckReadsTheEnginesWithheldSaleFixture: the sale withheld
// for a person under the incident's tag is the incident's one attempt, so a
// fresh run is told it was attempted, with no order sent (ADR 0019, amended
// 2026-10-15 and 2026-10-17).
func TestTheRestartCheckReadsTheEnginesWithheldSaleFixture(t *testing.T) {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "synthetic"})
	halted.Envelope.ID = "engine-state:joint:recorded" // the tag the fixture's sale carries
	other := halted
	other.Envelope.ID = "engine-state:joint:other"
	for _, c := range []struct {
		name      string
		entries   []journal.Entry
		attempted bool
	}{
		{"nothing withheld", []journal.Entry{halted}, false},
		{"the fixture", []journal.Entry{halted, engineWireFixture(t, "sale-withheld-incident.json")}, true},
		{"the fixture of another sale", []journal.Entry{halted, engineWireFixture(t, "sale-withheld.json")}, false},
		{"the fixture's sale under another incident", []journal.Entry{other, engineWireFixture(t, "sale-withheld-incident.json")}, false},
	} {
		end, err := restart.ReadEndState(c.entries, "joint", "run-1.log")
		incident := c.entries[0].Envelope.ID
		if err != nil || end.IncidentID != incident || end.SaleAttempted != c.attempted || end.SaleClientOrderID != "" {
			t.Errorf("%s: read %+v, %v; want incident %s with its sale attempted %t and none sent", c.name, end, err, incident, c.attempted)
		}
	}
}

// TestTheRestartCheckReadsTheEnginesPendingCashFixture: the pending cash
// result is an undecided difference a fresh run must not forget, and a
// result that is not pending leaves none (ADR 0019, amended 2026-10-21).
func TestTheRestartCheckReadsTheEnginesPendingCashFixture(t *testing.T) {
	// Each fixture stands in the group of the reconciliation that caused it.
	in1, in2 := familyInput(t, "reconciliation:1", settlementTime(9), "morning:1"), reconciliationInput(t, "reconciliation:2", settlementTime(10))
	for name, want := range map[string][]restart.PendingCashRead{
		"reconciliation-result-pending.json": {{InputID: "reconciliation:1", ReconciliationID: "morning:1", Residual: -1234, Currency: "USD"}},
		"reconciliation-result.json":         nil,
	} {
		fixture := engineWireFixture(t, name)
		in := in1
		if fixture.Envelope.CausationID != in1.Envelope.ID {
			in = snapshotInput(t, fixture.Envelope.CausationID, settlementTime(21))
		}
		end, err := restart.ReadEndState([]journal.Entry{in, fixture}, "joint", "run-1.log")
		if err != nil || !slices.Equal(end.PendingCash, want) {
			t.Errorf("%s: read %+v, %v; want %+v", name, end.PendingCash, err, want)
		}
	}
	// A later reading's settlement of the same input decides the difference;
	// the engine never writes a second result of the pending input's own.
	decided := []journal.Entry{in1, engineWireFixture(t, "reconciliation-result-pending.json"), in2,
		caused(settlementEntry(t, "reconciliation-result:joint:reconciliation:2", "reconciliation:1", event.ReconciliationExplained), in2),
		caused(resultEntry(t, "reconciliation-result:joint:reconciliation:2", "reconciliation:2", event.ReconciliationExplained), in2)}
	// Two results of its own for the one input refuse (ADR 0019, note of 2026-12-25).
	twice := []journal.Entry{in1, engineWireFixture(t, "reconciliation-result-pending.json"), engineWireFixture(t, "reconciliation-result-matched.json")}
	if _, err := restart.ReadEndState(twice, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), "more than one result of its own") {
		t.Errorf("two results of its own: %v; want a refusal", err)
	}
	if end, err := restart.ReadEndState(decided, "joint", "run-1.log"); err != nil || len(end.PendingCash) != 0 {
		t.Errorf("decided: read %+v, %v; want none pending", end.PendingCash, err)
	}
}

// TestTheRestartCheckReadsTheRebalanceOfTheEnginesDecisionFixture: a log
// ending with the engine's decision and an order released for it, with no
// report on that order, ends with that rebalance in progress, its time read
// from the decision (ADR 0026, point 5).
func TestTheRestartCheckReadsTheRebalanceOfTheEnginesDecisionFixture(t *testing.T) {
	entries := recordedLog(t, engineWireFixture(t, "targets-decided.json"), engineWireFixture(t, "order-released.json"))
	want := &event.RebalanceInProgress{
		DecisionID: "targets-decided:DUIRA:2025-02-28T21:00:00Z", DecisionTime: time.Date(2025, time.February, 28, 21, 0, 0, 0, time.UTC),
		Phase: event.RebalancePhaseSellsWorking, ClientOrderIDs: []string{"tw-f1ad18a7d3a715ad2b4c51f7"},
	}
	got, err := restart.RebalanceAtEnd(entries, "run-1.log")
	if err != nil || describeRebalance(got) != describeRebalance(want) {
		t.Errorf("the check read %s, %v; want %s", describeRebalance(got), err, describeRebalance(want))
	}
}
