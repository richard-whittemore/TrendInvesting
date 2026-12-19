package restart_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// boostApproval is a recorded Boost approval stating latched and carrying
// incidentID in force, Halted, with its one sale stated attempted or not.
func boostApproval(t *testing.T, id string, latched, attempted bool) journal.Entry {
	t.Helper()
	entry := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC), Boost: event.BoostStateInForce{Latched: new(latched)},
		IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(attempted), SaleClientOrderID: saleID(attempted)},
	})
	entry.Envelope.ID = id
	return entry
}

func saleID(attempted bool) string {
	if attempted {
		return "joint-sale-0"
	}
	return ""
}

// TestARefusedApprovalNeverChangesTheRecoveredState: an approval comes once,
// straight after the configuration (ADR 0027, amended 2026-10-17), and a
// Boost run records nothing when it refuses a second one, so the log cannot
// show which of two approvals took effect. A later approval stating another
// latch or an unattempted sale must not replace the state the first one
// restored (ADR 0026, point 5; ADR 0019, amended 2026-10-15): every reading
// of a log holding more than one approval refuses it, as the chain of runs
// does (fail closed, AGENTS.md).
func TestARefusedApprovalNeverChangesTheRecoveredState(t *testing.T) {
	entries := []journal.Entry{
		boostApproval(t, "operator-run-approved:first", true, true),
		boostApproval(t, "operator-run-approved:refused", false, false),
	}
	const want = "more than one run approval"
	refuses := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want a refusal saying %q", what, err, want)
		}
	}
	end, err := restart.ReadEndState(entries, "joint", "run-1.log")
	refuses("ReadEndState", err)
	if err == nil && (!end.Latched || !end.SaleAttempted) {
		t.Errorf("ReadEndState read the refused approval: %+v", end)
	}
	stated := event.OperatorRunApprovedPayload{
		AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(false)},
		IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false)},
	}
	refuses("CheckApprovedLatch", restart.CheckApprovedLatch(entries, stated, "run-1.log"))
	refuses("CheckIncidentInForce", restart.CheckIncidentInForce(entries, stated, "run-1.log"))
	refuses("CheckSaleAttempt", restart.CheckSaleAttempt(entries, stated, "run-1.log"))
}
