package report_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// approvedStream is a Boost or momentum account's log whose fresh run's
// approval at day(0) carries an incident in force in state, or none when
// state is "": each engine restores that state directly from the approval,
// recording no engine-state record of its own (ADR 0019, amended
// 2026-09-24, "The state survives a restart").
func approvedStream(t *testing.T, strategy, state string) *stream {
	t.Helper()
	var s *stream
	approval := event.OperatorRunApprovedPayload{
		PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: day(0),
	}
	switch strategy {
	case event.TargetWeightStrategyBoost:
		s = newStream(t)
		approval.Boost = event.BoostStateInForce{Latched: new(false)}
	case event.TargetWeightStrategyMomentum:
		cfg := momentumConfiguration()
		s = &stream{t: t, account: cfg.AccountID}
		s.add(event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", day(0).Add(-1), cfg)
		approval.Momentum = &event.MomentumStateInForce{}
	default:
		t.Fatalf("strategy %q", strategy)
	}
	approval.AccountID = s.accountID()
	if state != "" {
		in := &event.IncidentInForce{IncidentID: "engine-state:" + s.accountID() + ":0", State: state, SaleAttempted: new(strategy == event.TargetWeightStrategyBoost)}
		if state == event.EngineStateDegraded {
			in.ScopeCashComponents = []string{event.ReconciliationComponentCash}
		}
		approval.IncidentInForce = in
	}
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:x", day(0), approval)
	return s
}

// TestTheSummaryShowsTheStateAnApprovalCarries: a fresh run resumes in the
// state its approval carries in force before any market input (ADR 0019,
// amended 2026-09-24), so the summary and the dashboard built from it show
// that state rather than Normal, until a later engine-state record changes it.
func TestTheSummaryShowsTheStateAnApprovalCarries(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		for _, carried := range []string{event.EngineStateHalted, event.EngineStateDegraded} {
			name := strategy + ", " + carried
			s := approvedStream(t, strategy, carried)
			got, err := report.Summarize(s.out, "2024-01-02", "SPY")
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got.EngineState != carried {
				t.Errorf("%s: just after the approval the summary's engine state = %q, want %q", name, got.EngineState, carried)
			}
		}
		// A later engine-state record wins over the carried state.
		s := approvedStream(t, strategy, event.EngineStateDegraded)
		s.add(event.EngineStateEventType, 3, "state:1", day(1),
			event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
		if got, err := report.Summarize(s.out, "2024-01-03", "SPY"); err != nil || got.EngineState != event.EngineStateHalted {
			t.Errorf("%s, Degraded then a Halted record: engine state %q, %v, want Halted", strategy, got.EngineState, err)
		}
		// The engine applies only the approval straight after the
		// configuration and refuses any other, so a later approval carrying
		// no incident leaves a Halted account Halted, after the carried
		// state and after a Halted record alike.
		for _, halted := range []bool{false, true} {
			s = approvedStream(t, strategy, event.EngineStateHalted)
			if halted {
				// The only approval, carrying Halted, sits after another record: the
				// engine refuses it, so the summary does not take its state.
				carriedHalted := approvedStream(t, strategy, event.EngineStateHalted).out[1]
				misplaced, err := event.DecodeRecordedOperatorRunApproved(carriedHalted.Payload, carriedHalted.SchemaVersion)
				if err != nil {
					t.Fatal(err)
				}
				s = approvedStream(t, strategy, "")
				s.out = s.out[:1]
				s.bar(0, "SPY", 100)
				s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:z", day(0), misplaced)
				if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err != nil || got.EngineState != event.EngineStateNormal {
					t.Errorf("%s, only a misplaced approval carrying Halted: engine state %q, %v, want Normal", strategy, got.EngineState, err)
				}
				s = approvedStream(t, strategy, "")
				s.add(event.EngineStateEventType, 3, "state:1", day(1),
					event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
			}
			first := s.out[1]
			cleared, err := event.DecodeRecordedOperatorRunApproved(first.Payload, first.SchemaVersion)
			if err != nil {
				t.Fatal(err)
			}
			cleared.IncidentInForce, cleared.ApprovedAt = nil, day(1)
			s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:y", day(1), cleared)
			if got, err := report.Summarize(s.out, "2024-01-03", "SPY"); err != nil || got.EngineState != event.EngineStateHalted {
				t.Errorf("%s, Halted (record %v) then a misplaced approval carrying none: engine state %q, %v, want Halted", strategy, halted, got.EngineState, err)
			}
		}
		s = approvedStream(t, strategy, "")
		if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err != nil || got.EngineState != event.EngineStateNormal {
			t.Errorf("%s with no incident in force: engine state %q, %v, want Normal", strategy, got.EngineState, err)
		}
	}
}

// TestTheSummaryRefusesAnApprovalItCannotRead: an approval the engine
// refuses (event.DecodeRecordedOperatorRunApproved) may carry a Halted or
// Degraded state, so the summary never shows the account Normal on it: the
// journal is reported unreadable (docs/manual/alerts-and-dashboard.md).
func TestTheSummaryRefusesAnApprovalItCannotRead(t *testing.T) {
	s := newStream(t)
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:x", day(0), map[string]any{
		"account_id": "joint", "approved_by": "owner",
	})
	if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err == nil {
		t.Errorf("an unreadable approval: engine state %q, want the journal refused", got.EngineState)
	}
}
