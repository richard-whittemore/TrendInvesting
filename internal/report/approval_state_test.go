package report_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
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
	s.acceptIfMomentum(day(0))
	return s
}

// acceptIfMomentum records acceptApproval's decision when the stream's
// opening configuration is a momentum run's: the Boost engine records none.
func (s *stream) acceptIfMomentum(at time.Time) {
	s.t.Helper()
	if s.momentum() {
		s.acceptApproval(at)
	}
}

// momentum reports whether the stream's opening configuration is a
// momentum run's.
func (s *stream) momentum() bool {
	var cfg event.TargetWeightConfigurationPayload
	return len(s.out) > 0 && s.out[0].Type == event.TargetWeightConfigurationEventType && json.Unmarshal(s.out[0].Payload, &cfg) == nil && cfg.StrategyID == event.TargetWeightStrategyMomentum
}

// acceptApproval records, at at, the momentum run's decision that it
// accepted the approval that is the log's last record: an approval it
// refuses records none, so this decision is the only evidence it accepted
// one (ADR 0027, note of 2026-10-28).
func (s *stream) acceptApproval(at time.Time) {
	s.t.Helper()
	a := s.out[len(s.out)-1]
	s.add(event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, "approval-accepted:"+a.ID, at, map[string]any{
		"account_id": s.accountID(), "approval_id": a.ID, "approval_sequence": a.Sequence, "rebalance_in_progress": nil,
	})
}

// TestAMomentumApprovalWithNoAcceptanceThatFitsItRefusesTheJournal: a
// momentum run records strategy.run.approval-accepted naming the approval it
// accepted, its sequence and the account, and an approval it refuses records
// nothing, so that decision is the only evidence of acceptance (ADR 0027,
// note of 2026-10-28). An IRA approval straight after the configuration with
// no decision that fits it exactly leaves unknown whether its state is in
// force, and a decision naming the approval with another sequence or account
// is one the engine cannot read back, so every reader refuses the journal
// rather than show the account Normal (fail closed, AGENTS.md).
func TestAMomentumApprovalWithNoAcceptanceThatFitsItRefusesTheJournal(t *testing.T) {
	accepting := func(s *stream, account string, id string, sequence uint64) {
		s.out = s.out[:2]
		s.add(event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, "approval-accepted:other", day(0), map[string]any{
			"account_id": account, "approval_id": id, "approval_sequence": sequence, "rebalance_in_progress": nil,
		})
	}
	refused := map[string]func(*stream){
		"no acceptance": func(s *stream) { s.out = s.out[:2] },
		"another approval accepted": func(s *stream) {
			accepting(s, s.accountID(), "operator-run-approved:other", s.out[1].Sequence)
		},
		"another account's acceptance": func(s *stream) {
			accepting(s, "joint", s.out[1].ID, s.out[1].Sequence)
		},
		"the approval accepted at another sequence": func(s *stream) {
			accepting(s, s.accountID(), s.out[1].ID, s.out[1].Sequence+7)
		},
	}
	for name, refuse := range refused {
		for _, carried := range []string{event.EngineStateHalted, ""} {
			s := approvedStream(t, event.TargetWeightStrategyMomentum, carried)
			refuse(s)
			label := name + ", carrying " + carried
			if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err == nil {
				t.Errorf("%s: summary %q, nil; want the journal refused", label, got.EngineState)
			}
			if a, ok, err := report.StateAtStartAlert(s.out, nil); err == nil {
				t.Errorf("%s: standing %q, %v, nil; want the journal refused", label, a.Title, ok)
			}
			if _, err := report.Alerts(s.out, s.accountID()); err == nil {
				t.Errorf("%s: alerts read; want the journal refused", label)
			}
			if _, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "ira"); err == nil {
				t.Errorf("%s: dashboard alerts read; want the journal refused", label)
			}
			if _, _, err := report.OrderLifecycles(entriesOf(s), event.TargetWeightStrategyMomentum); err == nil {
				t.Errorf("%s: orders read; want the journal refused", label)
			}
		}
	}
	// The control: the same approval, accepted, is taken.
	s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
	if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err != nil || got.EngineState != event.EngineStateHalted {
		t.Errorf("an accepted approval carrying Halted: summary %q, %v; want Halted", got.EngineState, err)
	}
	if a, ok, err := report.StateAtStartAlert(s.out, nil); err != nil || !ok || !strings.Contains(a.Title, "state at reporter start: Halted") {
		t.Errorf("an accepted approval carrying Halted: standing %q, %v, %v; want Halted", a.Title, ok, err)
	}
	if _, _, err := report.OrderLifecycles(entriesOf(s), event.TargetWeightStrategyMomentum); err != nil {
		t.Errorf("an accepted approval: orders %v; want read", err)
	}
}

// TestABoostApprovalThatDoesNotFitItsConfigurationRefusesTheJournal: the
// Boost engine refuses an approval for another account or one carrying
// momentum state (strategies share no state, AGENTS.md rule 4), so a
// second-record approval like that is not one it began from, and every
// reader refuses the journal rather than take its state.
func TestABoostApprovalThatDoesNotFitItsConfigurationRefusesTheJournal(t *testing.T) {
	misfits := map[string]func(*event.OperatorRunApprovedPayload){
		"another account's approval": func(p *event.OperatorRunApprovedPayload) { p.AccountID = "ira" },
		"a momentum-shaped approval": func(p *event.OperatorRunApprovedPayload) {
			p.Boost, p.Momentum = event.BoostStateInForce{}, &event.MomentumStateInForce{}
			p.IncidentInForce.SaleAttempted = new(false)
		},
	}
	for name, misfit := range misfits {
		s := approvedStream(t, event.TargetWeightStrategyBoost, event.EngineStateHalted)
		p := approvalCarrying(t, event.TargetWeightStrategyBoost, event.EngineStateHalted)
		misfit(&p)
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		s.out[1].Payload = raw
		if _, err := event.DecodeRecordedOperatorRunApproved(s.out[1].Payload, s.out[1].SchemaVersion); err != nil {
			t.Fatalf("%s: the approval must read, so the fit is what refuses it: %v", name, err)
		}
		if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err == nil {
			t.Errorf("%s: summary %q, nil; want the journal refused", name, got.EngineState)
		}
		if a, ok, err := report.StateAtStartAlert(s.out, nil); err == nil {
			t.Errorf("%s: standing %q, %v, nil; want the journal refused", name, a.Title, ok)
		}
		if _, err := report.Alerts(s.out, "boost"); err == nil {
			t.Errorf("%s: alerts read; want the journal refused", name)
		}
		if _, _, err := report.OrderLifecycles(entriesOf(s), event.TargetWeightStrategyBoost); err == nil {
			t.Errorf("%s: orders read; want the journal refused", name)
		}
	}
}

// TestAnApprovalAfterAConfigurationThatDoesNotReadIsNotTaken: a log whose
// configuration does not read is not one the engine began, so its
// second-record approval is not the one it applied (ADR 0027, amended
// 2026-10-17): the summary and the standing refuse the journal for the
// configuration, and the order reader, which judges no configuration, reads
// the orders without taking the approval as a fresh start.
func TestAnApprovalAfterAConfigurationThatDoesNotReadIsNotTaken(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		s := approvedStream(t, strategy, event.EngineStateHalted)
		s.out[0].SchemaVersion = 99
		if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err == nil {
			t.Errorf("%s: summary %q, nil; want the journal refused", strategy, got.EngineState)
		}
		if a, ok, err := report.StateAtStartAlert(s.out, nil); err == nil {
			t.Errorf("%s: standing %q, %v, nil; want the journal refused", strategy, a.Title, ok)
		}
		if _, _, err := report.OrderLifecycles(entriesOf(s), strategy); err != nil {
			t.Errorf("%s: orders %v; want read", strategy, err)
		}
	}
}

// TestAMomentumAcceptanceThatDoesNotReadRefusesTheJournal: a momentum
// run's strategy.run.approval-accepted decision is the only evidence it
// accepted its approval, so one that does not decode, here at a schema
// version no build reads, leaves the approval's state unknown: it may carry
// Halted. Every reader refuses the journal as unreadable, as it does for an
// approval that does not read, never showing the account Normal (ADR 0027,
// note of 2026-10-28, "cannot be read back").
func TestAMomentumAcceptanceThatDoesNotReadRefusesTheJournal(t *testing.T) {
	s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
	s.out[2].SchemaVersion = 99
	refused := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), event.RunApprovalAcceptedEventType)
	}
	if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); !refused(err) {
		t.Errorf("summary %q, %v; want the journal refused for the acceptance", got.EngineState, err)
	}
	if a, ok, err := report.StateAtStartAlert(s.out, nil); !refused(err) {
		t.Errorf("standing %q, %v, %v; want the journal refused for the acceptance", a.Title, ok, err)
	}
	if _, err := report.Alerts(s.out, s.accountID()); !refused(err) {
		t.Errorf("alerts: %v; want the journal refused for the acceptance", err)
	}
	// The dashboard reads the journal's own verdicts, and the order reader
	// may be asked for Boost's count on a log its caller misnames.
	if _, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "ira"); !refused(err) {
		t.Errorf("dashboard alerts: %v; want the journal refused for the acceptance", err)
	}
	if _, _, err := report.OrderLifecycles(entriesOf(s), event.TargetWeightStrategyBoost); !refused(err) {
		t.Errorf("orders read as Boost's: %v; want the journal refused for the acceptance", err)
	}
	if _, _, err := report.OrderLifecycles(entriesOf(s), event.TargetWeightStrategyMomentum); !refused(err) {
		t.Errorf("orders: %v; want the journal refused for the acceptance", err)
	}
}

// TestAMomentumAcceptanceOfAnApprovalItDoesNotFitRefusesTheJournal: the
// engine refuses an acceptance naming an approval for another account, or
// one with no momentum state, as a log it cannot read back (ADR 0027, note
// of 2026-10-28), so every reader refuses the journal rather than take that
// approval's state.
func TestAMomentumAcceptanceOfAnApprovalItDoesNotFitRefusesTheJournal(t *testing.T) {
	misfits := map[string]func(*event.OperatorRunApprovedPayload){
		"another account's approval": func(p *event.OperatorRunApprovedPayload) { p.AccountID = "joint" },
		"a Boost-shaped approval": func(p *event.OperatorRunApprovedPayload) {
			p.Momentum, p.Boost = nil, event.BoostStateInForce{Latched: new(false)}
		},
	}
	for name, misfit := range misfits {
		s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
		p := approvalCarrying(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
		misfit(&p)
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		s.out[1].Payload = raw
		if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err == nil {
			t.Errorf("%s: summary %q, nil; want the journal refused", name, got.EngineState)
		}
		if a, ok, err := report.StateAtStartAlert(s.out, nil); err == nil {
			t.Errorf("%s: standing %q, %v, nil; want the journal refused", name, a.Title, ok)
		}
		if _, _, err := report.OrderLifecycles(entriesOf(s), event.TargetWeightStrategyMomentum); err == nil {
			t.Errorf("%s: orders read; want the journal refused", name)
		}
	}
	// An accepted approval that does not read is refused by the alerts'
	// own reading of Boost's count, before the approval's own case reads it.
	s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
	s.out[1].SchemaVersion = 99
	if _, err := report.Alerts(s.out, s.accountID()); err == nil || !strings.Contains(err.Error(), event.OperatorRunApprovedEventType) {
		t.Errorf("alerts with an accepted approval that does not read: %v; want the journal refused", err)
	}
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

// TestAMisplacedApprovalKeepsBoostsCountInTheStanding: the engine refuses an
// approval that is not the log's second record (ADR 0027, amended
// 2026-10-17), so one between the first venue rejection and the second
// leaves the count as it is: the second rejection still stops Boost's buys
// and the page names both orders (ADR 0026, point 2, "Boost", amended
// 2026-10-18).
func TestAMisplacedApprovalKeepsBoostsCountInTheStanding(t *testing.T) {
	l := newBoostLog(t)
	l.decide(0, "tw-6", "tw-7")
	l.report(1, "tw-6", event.OrderLifecycleStatusInvalid)
	addMisplacedClearing(t, l.stream, event.TargetWeightStrategyBoost)
	l.report(2, "tw-7", event.OrderLifecycleStatusInvalid)
	a, ok := stateAtStart(t, l.stream)
	if !ok || !strings.Contains(a.Body, "buys are stopped") || !strings.Contains(a.Body, "tw-6") || !strings.Contains(a.Body, "tw-7") {
		t.Errorf("a misplaced approval between two rejections: %+v, %v; want the stop naming tw-6 and tw-7", a, ok)
	}
}

// approvalBeforeConfigurationStream is a Boost log ordered Halted state,
// then an approval carrying no incident, then the configuration: the
// engine records an approval only straight after the configuration that
// opens its log (ADR 0027, amended 2026-10-17), so this approval is not one
// it applied and clears nothing (fail closed, AGENTS.md).
func approvalBeforeConfigurationStream(t *testing.T) *stream {
	t.Helper()
	cfg := newStream(t).out[0]
	s := &stream{t: t, account: "joint"}
	s.engineState(0, event.EngineStateHalted, event.EngineStateReasonRiskLimitBreached)
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:y", day(0), approvalCarrying(t, event.TargetWeightStrategyBoost, ""))
	s.add(cfg.Type, cfg.SchemaVersion, cfg.ID, day(0), approvedConfiguration(t, cfg))
	return s
}

// approvedConfiguration is the configuration payload cfg carries.
func approvedConfiguration(t *testing.T, cfg event.Envelope) event.TargetWeightConfigurationPayload {
	t.Helper()
	var p event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(cfg.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestAnApprovalBeforeTheConfigurationClearsNothing: the second record is
// the applied approval only when the first is the run's configuration (ADR
// 0027, amended 2026-10-17), so a journal ordered Halted, approval,
// configuration stays Halted in the summary, the standing and a page's
// advice (fail closed, AGENTS.md).
func TestAnApprovalBeforeTheConfigurationClearsNothing(t *testing.T) {
	if got, err := report.Summarize(approvalBeforeConfigurationStream(t).out, "2024-01-02", "SPY"); err != nil || got.EngineState != event.EngineStateHalted {
		t.Errorf("summary: engine state %q, %v; want Halted", got.EngineState, err)
	}
	if a, ok, err := report.StateAtStartAlert(approvalBeforeConfigurationStream(t).out, nil); err != nil || !ok || !strings.Contains(a.Title, "state at reporter start: Halted") {
		t.Errorf("standing %q, %v, %v; want Halted", a.Title, ok, err)
	}
	s := approvalBeforeConfigurationStream(t)
	s.mismatchAlone(2, "reconciliation:1")
	got, err := report.Alerts(s.out, "boost")
	if err != nil || len(got) == 0 || !strings.Contains(got[len(got)-1].Body, "The account is Halted") {
		t.Errorf("alerts %+v, %v; want the page to say Halted", got, err)
	}
}

// TestAnUnreadableMisplacedApprovalStillRefusesTheJournal: an approval that
// does not read may carry Halted, so the journal is refused wherever the
// approval sits, by every reader the order reader included; the position
// rule decides only which readable approval applies
// (docs/manual/alerts-and-dashboard.md).
func TestAnUnreadableMisplacedApprovalStillRefusesTheJournal(t *testing.T) {
	unreadable := map[string]any{"account_id": "joint", "approved_by": "owner"}
	for name, build := range map[string]func() *stream{
		"after a bar": func() *stream {
			s := newStream(t)
			s.bar(0, "SPY", 100)
			s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:bad", day(1), unreadable)
			return s
		},
		"after a valid approval": func() *stream {
			s := approvedStream(t, event.TargetWeightStrategyBoost, "")
			s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "operator-run-approved:bad", day(1), unreadable)
			return s
		},
	} {
		if _, err := report.Summarize(build().out, "2024-01-03", "SPY"); err == nil {
			t.Errorf("%s: Summarize read the journal", name)
		}
		if _, _, err := report.StateAtStartAlert(build().out, nil); err == nil {
			t.Errorf("%s: StateAtStartAlert read the journal", name)
		}
		if _, err := report.Alerts(build().out, "boost"); err == nil {
			t.Errorf("%s: Alerts read the journal", name)
		}
		if _, err := report.AlertsForDashboard(build().out, "boost"); err == nil {
			t.Errorf("%s: AlertsForDashboard read the journal", name)
		}
		for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
			if _, _, err := report.OrderLifecycles(entriesOf(build()), strategy); err == nil {
				t.Errorf("%s: OrderLifecycles read the journal as %s", name, strategy)
			}
		}
	}
}

// acceptanceRefused is whether err refuses the journal for an approval
// acceptance, naming its type.
func acceptanceRefused(err error) bool {
	return err != nil && strings.Contains(err.Error(), event.RunApprovalAcceptedEventType)
}

// TestAMomentumAcceptanceOutsideItsApprovalsGroupRefusesTheJournal: the
// engine counts strategy.run.approval-accepted only as a decision in its
// approval's own input group, and refuses a log holding one anywhere else
// as one it cannot read back (ADR 0027, note of 2026-10-28). So the reporter
// and the dashboard, which read the journal's kinds (JournalAlerts), refuse
// it too, rather than read a refused approval carrying Halted as applied
// (fail closed, AGENTS.md).
func TestAMomentumAcceptanceOutsideItsApprovalsGroupRefusesTheJournal(t *testing.T) {
	misplaced := map[string]func(t *testing.T) (*stream, []journal.Entry){
		"an input of that type": func(t *testing.T) (*stream, []journal.Entry) {
			s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
			entries := entriesOf(s)
			entries[2].Kind = journal.KindInput
			return s, entries
		},
		"a decision in a later group": func(t *testing.T) (*stream, []journal.Entry) {
			s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
			s.out = s.out[:2]
			s.bar(0, "SPY", 100)
			s.add(event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, "approval-accepted:late", day(0), map[string]any{
				"account_id": s.accountID(), "approval_id": s.out[1].ID, "approval_sequence": s.out[1].Sequence, "rebalance_in_progress": nil,
			})
			entries := entriesOf(s)
			entries[2].Kind = journal.KindInput // the bar opens a later group
			return s, entries
		},
	}
	for name, build := range misplaced {
		s, entries := build(t)
		if _, _, err := report.JournalAlerts(s.out, entries, "ira"); !acceptanceRefused(err) {
			t.Errorf("%s: reporter alerts: %v; want the journal refused for the acceptance", name, err)
		}
		if _, err := report.JournalAlertsForDashboard(s.out, entries, "ira"); !acceptanceRefused(err) {
			t.Errorf("%s: dashboard alerts: %v; want the journal refused for the acceptance", name, err)
		}
	}
	// The control: the acceptance as the engine records it, a decision in
	// its approval's group, is read.
	s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
	if _, _, err := report.JournalAlerts(s.out, entriesOf(s), "ira"); err != nil {
		t.Errorf("an acceptance in its approval's group: reporter alerts %v; want read", err)
	}
	if _, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "ira"); err != nil {
		t.Errorf("an acceptance in its approval's group: dashboard alerts %v; want read", err)
	}
}

// TestASecondMomentumAcceptanceRefusesTheJournal: the engine refuses a log
// holding a second approval acceptance as one it cannot read back (ADR 0027,
// note of 2026-10-28), even when both fit the approval, so every reader
// refuses the journal too.
func TestASecondMomentumAcceptanceRefusesTheJournal(t *testing.T) {
	s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
	s.add(event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, "approval-accepted:again", day(0), map[string]any{
		"account_id": s.accountID(), "approval_id": s.out[1].ID, "approval_sequence": s.out[1].Sequence, "rebalance_in_progress": nil,
	})
	assertAcceptanceRefused(t, "a second acceptance", s)
}

// TestAMomentumAcceptanceDisagreeingOnTheRebalanceRefusesTheJournal: the
// engine refuses an acceptance whose rebalance in progress differs from the
// one its approval states (ADR 0027, note of 2026-10-28; sameRebalance in
// the restart reader), so every reader refuses the journal too; an
// acceptance stating the approval's rebalance is read.
func TestAMomentumAcceptanceDisagreeingOnTheRebalanceRefusesTheJournal(t *testing.T) {
	rebalance := &event.RebalanceInProgress{DecisionID: "targets:1", DecisionTime: day(0).Add(-time.Hour),
		Phase: event.RebalancePhaseSellsWorking, ClientOrderIDs: []string{"tw-1", "tw-2"}}
	other := *rebalance
	other.Phase = event.RebalancePhaseBuysWorking
	fewer := *rebalance
	fewer.ClientOrderIDs = []string{"tw-1"}
	build := func(approved, accepted *event.RebalanceInProgress) *stream {
		s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
		p := approvalCarrying(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
		p.Momentum.RebalanceInProgress = approved
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		s.out[1].Payload, s.out[1].PayloadHash = raw, event.HashPayload(raw)
		s.out = s.out[:2]
		s.add(event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, "approval-accepted:x", day(0), map[string]any{
			"account_id": s.accountID(), "approval_id": s.out[1].ID, "approval_sequence": s.out[1].Sequence, "rebalance_in_progress": accepted,
		})
		return s
	}
	for name, c := range map[string][2]*event.RebalanceInProgress{
		"the approval states none, the acceptance one": {nil, rebalance},
		"the approval states one, the acceptance none": {rebalance, nil},
		"another phase": {rebalance, &other},
		"other orders":  {rebalance, &fewer},
	} {
		assertAcceptanceRefused(t, name, build(c[0], c[1]))
	}
	// The control: the same rebalance on both is read.
	if got, err := report.Summarize(build(rebalance, rebalance).out, "2024-01-02", "SPY"); err != nil || got.EngineState != event.EngineStateHalted {
		t.Errorf("the same rebalance on both: summary %q, %v; want Halted", got.EngineState, err)
	}
}

// assertAcceptanceRefused checks that every reader of s refuses the journal
// for its approval acceptance.
func assertAcceptanceRefused(t *testing.T, name string, s *stream) {
	t.Helper()
	if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); !acceptanceRefused(err) {
		t.Errorf("%s: summary %q, %v; want the journal refused for the acceptance", name, got.EngineState, err)
	}
	if a, ok, err := report.StateAtStartAlert(s.out, nil); !acceptanceRefused(err) {
		t.Errorf("%s: standing %q, %v, %v; want the journal refused for the acceptance", name, a.Title, ok, err)
	}
	if _, err := report.Alerts(s.out, s.accountID()); !acceptanceRefused(err) {
		t.Errorf("%s: alerts: %v; want the journal refused for the acceptance", name, err)
	}
	if _, _, err := report.JournalAlerts(s.out, entriesOf(s), "ira"); !acceptanceRefused(err) {
		t.Errorf("%s: reporter alerts: %v; want the journal refused for the acceptance", name, err)
	}
	if _, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "ira"); !acceptanceRefused(err) {
		t.Errorf("%s: dashboard alerts: %v; want the journal refused for the acceptance", name, err)
	}
	if _, _, err := report.OrderLifecycles(entriesOf(s), event.TargetWeightStrategyMomentum); !acceptanceRefused(err) {
		t.Errorf("%s: orders: %v; want the journal refused for the acceptance", name, err)
	}
}

// TestABoostAcceptanceRefusesTheJournal: only a Momentum run records
// strategy.run.approval-accepted, and the engine refuses any log holding one
// whose configuration is not Momentum's as one it cannot read back (ADR 0027,
// note of 2026-10-28), even where an IRA's would be read. So every reader
// refuses a Boost log holding one, rather than take its approval as applied;
// a Boost log with none is read (fail closed, AGENTS.md).
func TestABoostAcceptanceRefusesTheJournal(t *testing.T) {
	s := approvedStream(t, event.TargetWeightStrategyBoost, event.EngineStateHalted)
	s.add(event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion, "approval-accepted:boost", day(0), map[string]any{
		"account_id": s.accountID(), "approval_id": s.out[1].ID, "approval_sequence": s.out[1].Sequence, "rebalance_in_progress": nil,
	})
	if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); !acceptanceRefused(err) {
		t.Errorf("summary %q, %v; want the journal refused for the acceptance", got.EngineState, err)
	}
	if a, ok, err := report.StateAtStartAlert(s.out, nil); !acceptanceRefused(err) {
		t.Errorf("standing %q, %v, %v; want the journal refused for the acceptance", a.Title, ok, err)
	}
	if _, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost"); !acceptanceRefused(err) {
		t.Errorf("reporter alerts: %v; want the journal refused for the acceptance", err)
	}
	if _, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "boost"); !acceptanceRefused(err) {
		t.Errorf("dashboard alerts: %v; want the journal refused for the acceptance", err)
	}
	// The control: a Boost log with no acceptance is read.
	c := approvedStream(t, event.TargetWeightStrategyBoost, event.EngineStateHalted)
	if got, err := report.Summarize(c.out, "2024-01-02", "SPY"); err != nil || got.EngineState != event.EngineStateHalted {
		t.Errorf("no acceptance: summary %q, %v; want Halted", got.EngineState, err)
	}
	if _, _, err := report.JournalAlerts(c.out, entriesOf(c), "boost"); err != nil {
		t.Errorf("no acceptance: reporter alerts %v; want read", err)
	}
	if _, err := report.JournalAlertsForDashboard(c.out, entriesOf(c), "boost"); err != nil {
		t.Errorf("no acceptance: dashboard alerts %v; want read", err)
	}
}

// TestAMomentumAcceptanceStatingAKeyTwiceOrInAnotherCaseRefusesTheJournal:
// the reporter reads the acceptance through the restart readers' decoder, so
// an acceptance stating a key twice or in another case, at any depth, is
// refused here as it is at restart, never shown as accepting the approval
// (fail closed, AGENTS.md; docs/manual/alerts-and-dashboard.md).
func TestAMomentumAcceptanceStatingAKeyTwiceOrInAnotherCaseRefusesTheJournal(t *testing.T) {
	for name, payload := range map[string]string{
		"a repeated key": `{"account_id":%q,"approval_id":%q,"approval_sequence":%d,"rebalance_in_progress":null,"rebalance_in_progress":null}`,
		"a lone alias":   `{"Account_ID":%q,"approval_id":%q,"approval_sequence":%d,"rebalance_in_progress":null}`,
	} {
		s := approvedStream(t, event.TargetWeightStrategyMomentum, event.EngineStateHalted)
		acceptance := &s.out[2]
		if acceptance.Type != event.RunApprovalAcceptedEventType {
			t.Fatalf("setup: record 3 is %s, want the acceptance", acceptance.Type)
		}
		acceptance.Payload = json.RawMessage(fmt.Sprintf(payload, s.accountID(), s.out[1].ID, s.out[1].Sequence))
		acceptance.PayloadHash = event.HashPayload(acceptance.Payload)
		if got, err := report.Summarize(s.out, "2024-01-02", "SPY"); err == nil || !strings.Contains(err.Error(), "the approval acceptance states") {
			t.Errorf("%s: summary %q, %v; want the journal refused naming the key", name, got.EngineState, err)
		}
		if _, err := report.Alerts(s.out, s.accountID()); err == nil {
			t.Errorf("%s: alerts read; want the journal refused", name)
		}
	}
}
