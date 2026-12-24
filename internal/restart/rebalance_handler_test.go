package restart_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// handlerRun records inputs through the real target-weight handler, as the
// engine's recorder does: an input the handler refuses is committed all
// the same, a venue report with the handler's record of the refusal.
type handlerRun struct {
	t        *testing.T
	recorder *journal.Recorder
	hash     string
	version  string
	sequence uint64
	errs     map[string]error
}

func newHandlerRun(t *testing.T) (*handlerRun, event.TargetWeightConfigurationPayload) {
	t.Helper()
	return newHandlerRunWith(t, event.TradingModePaper, false)
}

// newHandlerRunIn is newHandlerRun for a run in mode.
func newHandlerRunIn(t *testing.T, mode string) (*handlerRun, event.TargetWeightConfigurationPayload) {
	t.Helper()
	return newHandlerRunWith(t, mode, false)
}

// newHandlerRunAwaiting is newHandlerRun for a fresh run the engine told to
// await its approval (cmd/engine's armApproval).
func newHandlerRunAwaiting(t *testing.T) (*handlerRun, event.TargetWeightConfigurationPayload) {
	t.Helper()
	return newHandlerRunWith(t, event.TradingModePaper, true)
}

func newHandlerRunWith(t *testing.T, mode string, awaiting bool) (*handlerRun, event.TargetWeightConfigurationPayload) {
	t.Helper()
	raw, err := os.ReadFile("../../cmd/engine/testdata/momentum-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Mode, cfg.AccountID = mode, iraLogAccount
	return newConfiguredHandlerRun(t, cfg, awaiting), cfg
}

func newConfiguredHandlerRun(t *testing.T, cfg event.TargetWeightConfigurationPayload, awaiting bool) *handlerRun {
	t.Helper()
	asOf := time.Date(2025, time.January, 2, 21, 0, 0, 0, time.UTC)
	version := "momentum/test"
	if cfg.StrategyID == event.TargetWeightStrategyBoost {
		version = boostVersion
	}
	h, err := targetweight.New(version, cfg, targetweight.Options{DecideFrom: asOf})
	if err != nil {
		t.Fatal(err)
	}
	if awaiting {
		h.AwaitApproval()
	}
	r := &handlerRun{t: t, recorder: journal.NewRecorder(h), hash: h.ConfigurationHash(), version: version, errs: map[string]error{}}
	r.apply("configuration:x", event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), r.hash, asOf, cfg)
	if err := r.errs["configuration:x"]; err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *handlerRun) apply(id, eventType string, version uint32, hash string, at time.Time, p any) {
	r.t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		r.t.Fatal(err)
	}
	r.sequence++
	_, r.errs[id] = r.recorder.Apply(context.Background(), event.Envelope{ID: id, Type: eventType, SchemaVersion: version, EnvelopeVersion: event.CurrentEnvelopeVersion,
		EventTime: at, RecordedAt: at, Sequence: r.sequence, Source: testSource(eventType), StrategyVersion: r.version, ConfigurationHash: hash,
		PayloadHash: event.HashPayload(raw), Payload: raw})
}

// TestRecoveryReadsTheApprovalTheRunAccepted: settled through the real
// handler, not by position. An approval the handler refuses (here, one for
// another configuration) is committed to the log but leaves the run
// awaiting an approval, so a corrected one at the next input is accepted;
// recovery must read the rebalance that accepted approval carries, and a
// refused approval after it changes nothing (ADR 0026, point 5).
func TestRecoveryReadsTheApprovalTheRunAccepted(t *testing.T) {
	run, _ := newHandlerRun(t)
	carried := december()
	run.approve("approval:other-configuration", "sha256:other", nil)
	run.approve("approval:accepted", run.hash, carried)
	run.approve("approval:again", run.hash, nil)
	if run.errs["approval:other-configuration"] == nil || run.errs["approval:accepted"] != nil || run.errs["approval:again"] == nil {
		t.Fatalf("setup: the handler's verdicts were %v; want the first refused, the second accepted, the third refused", run.errs)
	}
	got, err := restart.RebalanceAtEnd(run.recorder.Entries(), "run-1.log")
	if err != nil || describeRebalance(got) != describeRebalance(carried) {
		t.Fatalf("recovery read %s, %v; want the accepted approval's %s", describeRebalance(got), err, describeRebalance(carried))
	}
	checkAcceptedApproval(t, run.recorder.Entries(), carried)
	entries := run.recorder.Entries()
	proposal := event.OperatorRunApprovedPayload{AccountID: iraLogAccount, Momentum: &event.MomentumStateInForce{RebalanceInProgress: carried}}
	checkCashOutcomes(t, entries, proposal)
	for i := range entries {
		switch entries[i].Envelope.ID {
		case "approval:other-configuration", "approval:again":
			entries[i].Envelope.Payload = json.RawMessage(`{}`)
		}
	}
	checkCashOutcomes(t, entries, proposal)
}

// TestRecoveryReadsRecordsNotTheRunningBuildsRules: recovery reads what the
// log records, so a log written under other rules (here, a configuration
// input this build's handler would refuse, at a schema version it does not
// read, and another rules version) still reads back the rebalance its run
// recorded (ADR 0027: a run is never recomputed under another build).
func TestRecoveryReadsRecordsNotTheRunningBuildsRules(t *testing.T) {
	run, _ := newHandlerRun(t)
	run.approve("approval", run.hash, december())
	entries := run.recorder.Entries()
	entries[0].Envelope.SchemaVersion = 99
	entries[0].Envelope.StrategyVersion = "momentum/0.9.0+old"
	entries[0].Envelope.Payload = json.RawMessage(`{"strategy_id":"momentum","account_id":"` + iraLogAccount + `","a_field_this_build_does_not_know":1}`)
	got, err := restart.RebalanceAtEnd(entries, "run-1.log")
	if err != nil || describeRebalance(got) != describeRebalance(december()) {
		t.Fatalf("a log of other rules: %s, %v, want %s as recorded", describeRebalance(got), err, describeRebalance(december()))
	}
}

// TestAnAcceptedApprovalAfterARefusedInputIsRead: a fresh run awaiting its
// approval refuses an input before it, which the log commits, and then
// accepts the approval; recovery reads the acceptance the run recorded.
func TestAnAcceptedApprovalAfterARefusedInputIsRead(t *testing.T) {
	run, _ := newHandlerRunAwaiting(t)
	run.apply("calendar:early", event.SessionCalendarEventType, event.SessionCalendarSchemaVersion, run.hash, time.Date(2025, time.January, 2, 8, 0, 0, 0, time.UTC),
		event.SessionCalendarPayload{Source: "fixture", Sessions: []string{"2025-01-02", "2025-01-03"}})
	run.approve("approval", run.hash, december())
	if run.errs["calendar:early"] == nil || run.errs["approval"] != nil {
		t.Fatalf("setup: the handler's verdicts were %v", run.errs)
	}
	got, err := restart.RebalanceAtEnd(run.recorder.Entries(), "run-1.log")
	if err != nil || describeRebalance(got) != describeRebalance(december()) {
		t.Fatalf("recovery read %s, %v; want %s", describeRebalance(got), err, describeRebalance(december()))
	}
	checkAcceptedApproval(t, run.recorder.Entries(), december())
}

func checkAcceptedApproval(t *testing.T, entries []journal.Entry, want *event.RebalanceInProgress) {
	t.Helper()
	end, err := restart.ReadEndState(entries, iraLogAccount, "run-1.log")
	if err != nil || !end.Momentum || describeRebalance(end.Rebalance) != describeRebalance(want) || end.IncidentID != "" {
		t.Errorf("ReadEndState = %+v, %v, want the accepted approval's %s and no incident", end, err, describeRebalance(want))
	}
	if err := restart.CheckIncidentInForce(entries, event.OperatorRunApprovedPayload{AccountID: iraLogAccount}, "run-1.log"); err != nil {
		t.Errorf("CheckIncidentInForce = %v, want no incident", err)
	}
}

// Only the approval named by the IRA's acceptance carries an incident
// into the run (ADR 0027, note of 2026-10-28; ADR 0019).
func TestReadEndStateUsesTheLaterAcceptedIRAApproval(t *testing.T) {
	run, _ := newHandlerRun(t)
	at := time.Date(2025, time.January, 2, 9, 0, 0, 0, time.UTC)
	approve := func(id, hash, incident string, attempted bool) {
		run.apply(id, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, hash, at, event.OperatorRunApprovedPayload{
			AccountID: iraLogAccount, PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("b", 64),
			ApprovedBy: "owner", ApprovedAt: at, Momentum: &event.MomentumStateInForce{},
			IncidentInForce: &event.IncidentInForce{IncidentID: incident, State: event.EngineStateHalted, SaleAttempted: new(attempted)},
		})
	}
	approve("approval:wrong", "sha256:other", "other-incident", false)
	approve("approval:accepted", run.hash, incidentID, false)
	approve("approval:again", run.hash, incidentID, true)
	if run.errs["approval:wrong"] == nil || run.errs["approval:accepted"] != nil || run.errs["approval:again"] == nil {
		t.Fatalf("unexpected handler verdicts: %v", run.errs)
	}
	entries := run.recorder.Entries()
	end, err := restart.ReadEndState(entries, iraLogAccount, "run-1.log")
	if err != nil || !end.Momentum || end.IncidentID != incidentID || end.State != event.EngineStateHalted || end.SaleAttempted {
		t.Errorf("ReadEndState = %+v, %v, want the accepted incident without a sale", end, err)
	}
	if err := restart.CheckIncidentInForce(entries, event.OperatorRunApprovedPayload{AccountID: iraLogAccount, IncidentID: incidentID}, "run-1.log"); err != nil {
		t.Errorf("clearing the accepted incident: %v", err)
	}
}

// A run accepts at most one approval (ADR 0027, amended 2026-10-17).
// A second acceptance cannot erase a halt or a carried rebalance, even
// when both decisions name the same input.
func TestRecoveryRefusesASecondIRAAcceptance(t *testing.T) {
	for _, group := range []string{"same group", "later group"} {
		t.Run(group, func(t *testing.T) {
			run, _ := newHandlerRun(t)
			at := time.Date(2025, time.January, 2, 9, 0, 0, 0, time.UTC)
			run.apply("first", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, run.hash, at, event.OperatorRunApprovedPayload{
				AccountID: iraLogAccount, PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("b", 64),
				ApprovedBy: "owner", ApprovedAt: at, Momentum: &event.MomentumStateInForce{RebalanceInProgress: december()},
				IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false)},
			})
			if err := run.errs["first"]; err != nil {
				t.Fatal(err)
			}
			id := "first"
			if group == "later group" {
				id = "second"
				run.approve(id, run.hash, nil)
			}
			second := recorded(t, journal.KindDecision, "second-acceptance", event.RunApprovalAcceptedEventType, event.RunApprovalAcceptedSchemaVersion,
				event.RunApprovalAcceptedPayload{AccountID: iraLogAccount, ApprovalID: id, ApprovalSequence: run.sequence})
			entries := append(run.recorder.Entries(), second)
			stated := event.OperatorRunApprovedPayload{AccountID: iraLogAccount, Momentum: &event.MomentumStateInForce{}}
			_, readErr := restart.ReadEndState(entries, iraLogAccount, "run-1.log")
			_, rebalanceErr := restart.RebalanceAtEnd(entries, "run-1.log")
			for reader, err := range map[string]error{
				"ReadEndState":             readErr,
				"RebalanceAtEnd":           rebalanceErr,
				"CheckRebalanceInProgress": restart.CheckRebalanceInProgress(entries, stated, "run-1.log"),
				"CheckIncidentInForce":     restart.CheckIncidentInForce(entries, stated, "run-1.log"),
				"CheckSaleAttempt":         restart.CheckSaleAttempt(entries, stated, "run-1.log"),
				"CheckPendingCash":         restart.CheckPendingCash(entries, stated, "run-1.log"),
			} {
				if err == nil || !strings.Contains(err.Error(), "cannot be read back") || !strings.Contains(err.Error(), second.Envelope.ID) {
					t.Errorf("%s = %v, want a refusal naming the second acceptance", reader, err)
				}
			}
			checkCashOutcomes(t, entries, stated, "cannot be read back", second.Envelope.ID, "second approval acceptance")
		})
	}
}

// The acceptance must identify the input that supplied the incident by
// both ID and sequence (ADR 0027, note of 2026-10-28).
func TestAnIRAAcceptanceMustNameItsApprovalInput(t *testing.T) {
	run, _ := newHandlerRun(t)
	run.approve("approval", run.hash, nil)
	entries := run.recorder.Entries()
	approval, acceptance := entries[1], entries[2]
	wrongID, wrongSequence := approval, approval
	wrongID.Envelope.ID = "another"
	wrongSequence.Envelope.Sequence++
	intervening := sessionInput(t, "session")
	intervening.Envelope.Sequence = 3
	for name, history := range map[string][]journal.Entry{
		"ID":                {entries[0], wrongID, acceptance},
		"sequence":          {entries[0], wrongSequence, acceptance},
		"intervening input": {entries[0], approval, intervening, acceptance},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := restart.ReadEndState(history, iraLogAccount, "run-1.log"); err == nil {
				t.Errorf("read an approval whose %s disagrees with its acceptance", name)
			}
			checkCashOutcomes(t, history, event.OperatorRunApprovedPayload{AccountID: iraLogAccount},
				"cannot be read back", acceptance.Envelope.ID, "accepts approval at input sequence 2 outside that approval's group")
		})
	}
}

// Matching the input ID and sequence is insufficient if the approval
// contradicts the account or state the IRA accepted (ADR 0027, ADR 0015).
func TestTheIRAApprovalMustMatchItsAcceptance(t *testing.T) {
	run, _ := newHandlerRun(t)
	run.approve("approval:ira", run.hash, december())
	proposal := boostApprovalPayload(false, false)
	proposal.AccountID, proposal.IncidentInForce = iraLogAccount, nil
	ira := event.OperatorRunApprovedPayload{AccountID: iraLogAccount, Momentum: &event.MomentumStateInForce{RebalanceInProgress: december()}}
	for _, c := range []struct {
		name, want string
		mutate     func(*event.OperatorRunApprovedPayload)
	}{
		{"wrong account", "DUOTHER", func(p *event.OperatorRunApprovedPayload) { p.AccountID = "DUOTHER" }},
		{"Boost-shaped", "Boost-shaped", func(p *event.OperatorRunApprovedPayload) {
			p.Momentum, p.Boost.Latched = nil, new(false)
		}},
		{"no rebalance", "disagree on the rebalance", func(p *event.OperatorRunApprovedPayload) { p.Momentum.RebalanceInProgress = nil }},
		{"different orders", "disagree on the rebalance", func(p *event.OperatorRunApprovedPayload) {
			p.Momentum.RebalanceInProgress.ClientOrderIDs = []string{"DUIRA-other"}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			entries := run.recorder.Entries()
			input := &entries[1].Envelope
			p, err := event.DecodeRecordedOperatorRunApproved(input.Payload, input.SchemaVersion)
			if err != nil {
				t.Fatal(err)
			}
			c.mutate(&p)
			input.Payload = approvalEntry(t, p).Envelope.Payload
			input.PayloadHash = event.HashPayload(input.Payload)
			if _, err := event.DecodeRecordedOperatorRunApproved(input.Payload, input.SchemaVersion); err != nil {
				t.Fatalf("the replacement approval must be valid on its own: %v", err)
			}
			checkApprovalRefusal(t, entries, proposal, input.ID, c.want)
			_, err = restart.RebalanceAtEnd(entries, "run-1.log")
			for reader, err := range map[string]error{
				"RebalanceAtEnd":           err,
				"CheckRebalanceInProgress": restart.CheckRebalanceInProgress(entries, ira, "run-1.log"),
			} {
				if err == nil || !strings.Contains(err.Error(), input.ID) || !strings.Contains(err.Error(), c.want) {
					t.Errorf("%s = %v, want a refusal naming %s and %q", reader, err, input.ID, c.want)
				}
			}
		})
	}
}

// TestAnAcceptanceThatCannotBeReadBackIsRefused: a recorded acceptance that
// does not decode, is at a version this build does not read, or names
// another account than the log's refuses, never reads as no rebalance.
func TestAnAcceptanceThatCannotBeReadBackIsRefused(t *testing.T) {
	for _, c := range []struct {
		name, want string
		mutate     func(*event.Envelope)
	}{
		{"undecodable", "states no rebalance_in_progress", func(e *event.Envelope) { e.Payload = json.RawMessage(`{"account_id":"DUIRA"}`) }},
		{"unknown version", "schema version 2", func(e *event.Envelope) { e.SchemaVersion = 2 }},
		{"another account", `account "DUOTHER", but the log is "DUIRA"'s`, func(e *event.Envelope) {
			e.Payload = json.RawMessage(`{"account_id":"DUOTHER","approval_id":"approval","approval_sequence":2,"rebalance_in_progress":null}`)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			run, _ := newHandlerRun(t)
			run.approve("approval", run.hash, december())
			entries := run.recorder.Entries()
			acceptance := &entries[2].Envelope
			c.mutate(acceptance)
			if _, err := restart.RebalanceAtEnd(entries, "run-1.log"); err == nil || !strings.Contains(err.Error(), "cannot be read back") {
				t.Errorf("%v, want a refusal saying it cannot be read back", err)
			}
			if err := restart.CheckIncidentInForce(entries, event.OperatorRunApprovedPayload{AccountID: iraLogAccount}, "run-1.log"); err == nil || !strings.Contains(err.Error(), "cannot be read back") {
				t.Errorf("CheckIncidentInForce = %v, want a refusal saying it cannot be read back", err)
			}
			checkCashOutcomes(t, entries, event.OperatorRunApprovedPayload{AccountID: iraLogAccount}, "cannot be read back", acceptance.ID, c.want)
		})
	}
}

// TestTheRestartCheckReadsTheEnginesApprovalAcceptedFixture: the check reads
// the rebalance carried in from the acceptance the engine's tests journal
// (internal/targetweight,
// TestTheHandlerJournalsTheApprovalAcceptedTheRestartCheckReads), so a new
// approval must state it in progress (ADR 0026, point 5; ADR 0015).
func TestTheRestartCheckReadsTheEnginesApprovalAcceptedFixture(t *testing.T) {
	raw, err := os.ReadFile("../targetweight/testdata/wire/run-approval-accepted.json")
	if err != nil {
		t.Fatal(err)
	}
	var accepted event.Envelope
	if err := json.Unmarshal(raw, &accepted); err != nil {
		t.Fatal(err)
	}
	run, _ := newHandlerRun(t)
	carried := december()
	carried.ClientOrderIDs = []string{"DUIRA-dec-1", "DUIRA-dec-2"}
	run.approve("operator-run-approved", run.hash, carried)
	entries := run.recorder.Entries()
	entries[2].Envelope = accepted
	want := "targets-decided:DUIRA:2024-12-31T21:00:00Z 2024-12-31T21:00:00Z " + event.RebalancePhaseSellsWorking + " DUIRA-dec-1,DUIRA-dec-2"
	if got, err := restart.RebalanceAtEnd(entries, "run-1.log"); err != nil || describeRebalance(got) != want {
		t.Errorf("the check read %s, %v; want %s", describeRebalance(got), err, want)
	}
}

// testSource is the source an envelope of eventType carries: the engine's
// for the configuration and the approval, the inputs the engine records
// itself (ADR 0027, amended 2026-10-17), and the adapter's otherwise.
func testSource(eventType string) string {
	if eventType == event.TargetWeightConfigurationEventType || eventType == event.OperatorRunApprovedEventType {
		return "engine"
	}
	return "test"
}

// TestADecisionAfterTheIRAAcceptanceIsPassedOver: the acceptance search reads
// only acceptances, so a later decision of another kind in the run's log
// neither refuses it nor moves the accepted input (ADR 0027, note of
// 2026-10-28).
func TestADecisionAfterTheIRAAcceptanceIsPassedOver(t *testing.T) {
	run, _ := newHandlerRun(t)
	run.approve("approval", run.hash, december())
	entries := append(run.recorder.Entries(), recorded(t, journal.KindDecision, "unrelated", "fixture.unrelated.decision", 1, map[string]string{}))
	got, err := restart.RebalanceAtEnd(entries, "run-1.log")
	if err != nil || describeRebalance(got) != describeRebalance(december()) {
		t.Fatalf("recovery read %s, %v; want the accepted approval's %s", describeRebalance(got), err, describeRebalance(december()))
	}
	if err := restart.CheckIncidentInForce(entries, event.OperatorRunApprovedPayload{AccountID: iraLogAccount}, "run-1.log"); err != nil {
		t.Errorf("CheckIncidentInForce = %v, want no incident", err)
	}
	checkCashOutcomes(t, entries, event.OperatorRunApprovedPayload{AccountID: iraLogAccount})
}

// TestAnIRAApprovalInALogNamingNoAccountIsRefused: the acceptance is checked
// against the account the log's configuration names, so a Momentum log whose
// configuration names none refuses, never reads as no approval (fail closed,
// AGENTS.md; ADR 0027, note of 2026-10-28).
func TestAnIRAApprovalInALogNamingNoAccountIsRefused(t *testing.T) {
	cfg := recorded(t, journal.KindInput, "configuration:x", event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion,
		map[string]string{"strategy_id": event.TargetWeightStrategyMomentum})
	approval := recorded(t, journal.KindInput, "approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, map[string]string{})
	err := restart.CheckIncidentInForce([]journal.Entry{cfg, approval}, event.OperatorRunApprovedPayload{AccountID: iraLogAccount}, "run-1.log")
	if err == nil || !strings.Contains(err.Error(), "names no account") {
		t.Fatalf("CheckIncidentInForce = %v, want a refusal saying the configuration names no account", err)
	}
	for _, c := range []struct{ name, payload, want string }{
		{"missing", `{"strategy_id":"momentum"}`, "names no account"},
		{"empty", `{"strategy_id":"momentum","account_id":""}`, "names no account"},
		{"unreadable", `{"strategy_id":"momentum","account_id":1}`, "decode its configuration input"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg.Envelope.Payload = json.RawMessage(c.payload)
			checkCashOutcomes(t, []journal.Entry{cfg, approval}, event.OperatorRunApprovedPayload{AccountID: iraLogAccount},
				"cannot be read back", cfg.Envelope.ID, c.want)
		})
	}
}
