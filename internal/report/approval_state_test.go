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
			if !halted {
				s = approvedStream(t, strategy, event.EngineStateHalted)
			} else {
				// The only approval, carrying Halted, sits after another record: the
				// engine refuses it, so the summary does not take its state.
				s = misplacedApprovalStream(t, strategy, event.EngineStateHalted)
				if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err != nil || got.EngineState != event.EngineStateNormal {
					t.Errorf("%s, only a misplaced approval carrying Halted: engine state %q, %v, want Normal", strategy, got.EngineState, err)
				}
				s = approvedStream(t, strategy, "")
				s.add(event.EngineStateEventType, 3, "state:1", day(1),
					event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
			}
			addMisplacedClearing(t, s, strategy)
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

// approvalCarrying is the approval approvedStream records for strategy,
// carrying state in force, or none when state is "".
func approvalCarrying(t *testing.T, strategy, state string) event.OperatorRunApprovedPayload {
	t.Helper()
	a := approvedStream(t, strategy, state).out[1]
	p, err := event.DecodeRecordedOperatorRunApproved(a.Payload, a.SchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// misplacedApprovalStream is strategy's log whose only approval, carrying
// state in force, is recorded after a bar rather than straight after the
// configuration, where the engine never records one (ADR 0027, amended
// 2026-10-17).
func misplacedApprovalStream(t *testing.T, strategy, state string) *stream {
	t.Helper()
	misplaced := approvalCarrying(t, strategy, state)
	s := approvedStream(t, strategy, "")
	s.out = s.out[:1]
	s.bar(0, "SPY", 100)
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:z", day(0), misplaced)
	return s
}

// addMisplacedClearing records, at day(1), a second approval carrying no
// incident in force: the engine records an approval only as the log's
// second record, so it never applies this one (ADR 0027, amended
// 2026-10-17).
func addMisplacedClearing(t *testing.T, s *stream, strategy string) {
	t.Helper()
	cleared := approvalCarrying(t, strategy, "")
	cleared.ApprovedAt = day(1)
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:y", day(1), cleared)
}

// TestTheStandingAndThePagesTakeAnApprovalOnlyAsTheLogsSecondRecord: the
// engine applies only the approval recorded straight after the
// configuration (ADR 0027, amended 2026-10-17), as the summary does, so a
// later approval carrying no incident clears neither the state a newly
// started channel is told nor Boost's buy stop, nor the state a page's
// advice names; and a misplaced approval's incident is not taken either.
func TestTheStandingAndThePagesTakeAnApprovalOnlyAsTheLogsSecondRecord(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		carried := approvedStream(t, strategy, event.EngineStateHalted)
		addMisplacedClearing(t, carried, strategy)
		recorded := approvedStream(t, strategy, "")
		recorded.engineState(1, event.EngineStateHalted, event.EngineStateReasonRiskLimitBreached)
		addMisplacedClearing(t, recorded, strategy)
		for name, s := range map[string]*stream{"carried by the approval": carried, "recorded": recorded} {
			a, ok, err := report.StateAtStartAlert(s.out, nil)
			if err != nil || !ok || !strings.Contains(a.Title, "state at reporter start: Halted") {
				t.Errorf("%s, Halted (%s) then a misplaced approval carrying none: standing %q, %v, %v; want Halted", strategy, name, a.Title, ok, err)
			}
		}
		if a, ok, err := report.StateAtStartAlert(misplacedApprovalStream(t, strategy, event.EngineStateHalted).out, nil); err != nil || ok {
			t.Errorf("%s, only a misplaced approval carrying Halted: standing %q, %v, %v; want nothing in force", strategy, a.Title, ok, err)
		}
	}

	stopped := approvedStream(t, event.TargetWeightStrategyBoost, "")
	stopped.add(event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:1", day(1), event.TargetsDecidedPayload{
		AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: day(1), SessionPeriodEnd: day(1),
		Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}},
		Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100, VenueRejections: 2,
			RejectedInARow: []event.BoostRejectedOrder{{ClientOrderID: "tw-6", VenueOrderID: "ib-6"}, {ClientOrderID: "tw-7"}}}})
	addMisplacedClearing(t, stopped, event.TargetWeightStrategyBoost)
	if a, ok, err := report.StateAtStartAlert(stopped.out, nil); err != nil || !ok || !strings.Contains(a.Body, "buys are stopped") {
		t.Errorf("Boost's buys stopped then a misplaced approval: standing %+v, %v, %v; want the stop named", a, ok, err)
	}

	page := func(s *stream) string {
		t.Helper()
		s.mismatchAlone(2, "reconciliation:1")
		got, err := report.Alerts(s.out, "boost")
		if err != nil || len(got) == 0 {
			t.Fatalf("alerts = %+v, %v", got, err)
		}
		return got[len(got)-1].Body
	}
	halted := approvedStream(t, event.TargetWeightStrategyBoost, event.EngineStateHalted)
	addMisplacedClearing(t, halted, event.TargetWeightStrategyBoost)
	if body := page(halted); !strings.Contains(body, "The account is Halted") {
		t.Errorf("Halted then a misplaced approval carrying none: the page must still say Halted:\n%s", body)
	}
	if body := page(misplacedApprovalStream(t, event.TargetWeightStrategyBoost, event.EngineStateHalted)); strings.Contains(body, "The account is Halted") {
		t.Errorf("only a misplaced approval carrying Halted: the page must not take its state:\n%s", body)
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
