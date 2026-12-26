package report_test

import (
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestAMomentumAcceptanceOfAnotherCauseRefusesTheJournal: the engine's
// recorder stamps an IRA's strategy.run.approval-accepted decision with the
// ID of the approval it decided on, and the restart readers refuse a log
// whose acceptance was caused by any other input as one they cannot read
// back (docs/manual/restart.md, "The IRA records which approval it
// accepted"; ADR 0027, note of 2026-10-28). So every reader refuses the
// journal too, rather than show the approval's state in force on a log no
// fresh run can start from (fail closed, AGENTS.md).
func TestAMomentumAcceptanceOfAnotherCauseRefusesTheJournal(t *testing.T) {
	for name, cause := range map[string]string{
		"another input": "bar:0",
		"no cause":      "",
	} {
		s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
		s.out[2].CausationID = cause
		assertAcceptanceRefused(t, name, s)
	}
}

// TestAMomentumAcceptanceOfAnApprovalOfAnotherConfigurationHashRefusesTheJournal:
// the engine refuses an approval whose envelope configuration hash is not
// the configuration input's before accepting it, and the restart readers
// refuse a log accepting one, comparing the two hashes as recorded, never
// recomputed (docs/manual/restart.md, "The IRA records which approval it
// accepted"; ADR 0027, note of 2026-10-28). So every reader refuses the
// journal too (fail closed, AGENTS.md).
func TestAMomentumAcceptanceOfAnApprovalOfAnotherConfigurationHashRefusesTheJournal(t *testing.T) {
	approval := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
	approval.out[1].ConfigurationHash = "h-other"
	assertAcceptanceRefused(t, "the approval's hash differs", approval)

	configuration := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
	configuration.out[0].ConfigurationHash = "h-other"
	assertAcceptanceRefused(t, "the configuration's hash differs", configuration)
}

// TestAnEngineShapedMomentumAcceptanceIsRead is the control: an acceptance
// caused by the approval it names, of an approval carrying the
// configuration's hash, is read, and its approval's state is in force.
func TestAnEngineShapedMomentumAcceptanceIsRead(t *testing.T) {
	s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
	if s.out[2].CausationID != s.out[1].ID || s.out[1].ConfigurationHash != s.out[0].ConfigurationHash {
		t.Fatalf("fixture: acceptance caused by %q, hashes %q and %q; want the engine's shape",
			s.out[2].CausationID, s.out[1].ConfigurationHash, s.out[0].ConfigurationHash)
	}
	if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err != nil || got.EngineState != event.EngineStateHalted {
		t.Errorf("summary %q, %v; want Halted", got.EngineState, err)
	}
	if _, _, err := report.JournalAlerts(s.out, entriesOf(s), "ira"); err != nil {
		t.Errorf("reporter alerts: %v; want read", err)
	}
	if _, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "ira"); err != nil {
		t.Errorf("dashboard alerts: %v; want read", err)
	}
}
