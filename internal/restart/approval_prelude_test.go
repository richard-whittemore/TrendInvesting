package restart_test

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// boostApproval is a recorded Boost approval stating latched and carrying
// incidentID in force, Halted, with its one sale stated attempted or not.
func boostApproval(t *testing.T, id string, latched, attempted bool) journal.Entry {
	t.Helper()
	entry := approvalEntry(t, boostApprovalPayload(latched, attempted))
	entry.Envelope.ID = id
	return entry
}

func boostApprovalPayload(latched, attempted bool) event.OperatorRunApprovedPayload {
	return event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC), Boost: event.BoostStateInForce{Latched: new(latched)},
		IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(attempted), SaleClientOrderID: saleID(attempted)},
	}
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
	entries := started(
		boostApproval(t, "operator-run-approved:first", true, true),
		boostApproval(t, "operator-run-approved:refused", false, false),
	)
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

func boostConfiguration(t *testing.T) event.TargetWeightConfigurationPayload {
	t.Helper()
	raw, err := os.ReadFile("../../cmd/engine/testdata/boost-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// The state in a Boost log belongs only to the account that ran it
// (ADR 0027, the restart model), even when its approval was accepted.
func TestBoostRecoveryRequiresTheRequestedAccount(t *testing.T) {
	run := newConfiguredHandlerRun(t, boostConfiguration(t), true)
	approved := boostApprovalPayload(true, true)
	run.apply("approval:joint", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, run.hash, approved.ApprovedAt, approved)
	if err := run.errs["approval:joint"]; err != nil {
		t.Fatal(err)
	}
	proposed := approved
	proposed.AccountID = "DUOTHER"
	for name, entries := range map[string][]journal.Entry{
		"accepted approval": run.recorder.Entries(),
		"decision only":     started(decidedEntry(t, true)),
	} {
		t.Run(name, func(t *testing.T) {
			_, readErr := restart.ReadEndState(entries, proposed.AccountID, "run-1.log")
			for reader, err := range map[string]error{
				"ReadEndState":       readErr,
				"CheckApprovedLatch": restart.CheckApprovedLatch(entries, proposed, "run-1.log"),
			} {
				if err == nil || !strings.Contains(err.Error(), approved.AccountID) || !strings.Contains(err.Error(), proposed.AccountID) {
					t.Errorf("%s = %v, want a refusal naming both accounts", reader, err)
				}
			}
		})
	}
}

func TestBoostRecoveryRequiresAConfiguration(t *testing.T) {
	entries := []journal.Entry{decidedEntry(t, true)}
	_, err := restart.ReadEndState(entries, "joint", "run-1.log")
	if err == nil || !strings.Contains(err.Error(), "configuration input") {
		t.Errorf("ReadEndState = %v, want refusal for missing configuration", err)
	}
}

func TestBoostRecoveryRequiresAnAccountEvenWithoutAnApproval(t *testing.T) {
	entries := started(decidedEntry(t, true))
	entries[0].Envelope.Payload = json.RawMessage(`{"strategy_id":"boost"}`)
	_, err := restart.ReadEndState(entries, "joint", "run-1.log")
	if err == nil || !strings.Contains(err.Error(), "names no readable account") {
		t.Errorf("ReadEndState = %v, want the missing Boost account refusal", err)
	}
}

// A Boost approval for another configuration cannot supply the latch,
// incident or sale attempt (ADR 0027, amended 2026-10-17; ADR 0019).
func TestRecoveryRefusesABoostApprovalForAnotherConfiguration(t *testing.T) {
	cfg := boostConfiguration(t)
	run := newConfiguredHandlerRun(t, cfg, true)
	const id = "approval:other-configuration"
	stated := boostApprovalPayload(true, true)
	run.apply(id, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "sha256:"+strings.Repeat("a", 64), stated.ApprovedAt, stated)
	if err := run.errs[id]; err == nil || !strings.Contains(err.Error(), "another configuration") {
		t.Fatalf("handler = %v, want a refusal for another configuration", err)
	}
	checkBoostRefusal(t, run.recorder.Entries(), stated, id, run.errs[id].Error())
}

// The recorder commits even an approval the handler refused. A matching
// hash cannot establish the account or strategy of the state it carries
// (ADR 0027, amended 2026-10-17 and note of 2026-10-28).
func TestRecoveryRefusesABoostRunsRejectedApproval(t *testing.T) {
	cfg := boostConfiguration(t)
	other := boostApprovalPayload(true, true)
	other.AccountID = "DUOTHER"
	ira := boostApprovalPayload(true, false)
	ira.Boost = event.BoostStateInForce{}
	ira.Momentum = &event.MomentumStateInForce{}
	for _, tc := range []struct {
		name, reason string
		offered      event.OperatorRunApprovedPayload
	}{
		{"other_account", "another account", other},
		{"momentum", "momentum state", ira},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newConfiguredHandlerRun(t, cfg, true)
			id := "approval:" + tc.name
			run.apply(id, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, run.hash, tc.offered.ApprovedAt, tc.offered)
			if err := run.errs[id]; err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("handler = %v, want a refusal for %q", err, tc.reason)
			}
			entries := run.recorder.Entries()
			if len(entries) != 2 || entries[1].Envelope.ID != id {
				t.Fatal("the recorder did not commit the refused approval as the second input")
			}
			stated := boostApprovalPayload(true, *tc.offered.IncidentInForce.SaleAttempted)
			checkBoostRefusal(t, entries, stated, id, run.errs[id].Error())
		})
	}
}

// The handler and every reader must enforce the fresh gate's restore
// checks before taking any state from an approval (ADR 0019, ADR 0027).
func TestBoostRecoverySharesTheGatesRestoreRefusals(t *testing.T) {
	cfg := boostConfiguration(t)
	for _, name := range []string{"incident", "sale"} {
		t.Run(name, func(t *testing.T) {
			gate, err := targetweight.NewGate(cfg)
			if err != nil {
				t.Fatal(err)
			}
			offered := boostApprovalPayload(true, true)
			incident := offered.IncidentInForce
			if name == "incident" {
				incident.ScopeInstrumentIDs = []string{"SPY"} // Halted covers the whole account.
				err = gate.RestoreIncident(*incident)
			} else {
				incident.SaleRetiredAttempts = -1
				err = gate.RestoreSaleAttempt(incident.IncidentID, *incident.SaleAttempted, incident.SaleRetiredAttempts)
			}
			if err == nil {
				t.Fatal("the gate restored invalid state")
			}
			run := newConfiguredHandlerRun(t, cfg, true)
			id := "approval:" + name
			run.apply(id, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, run.hash, offered.ApprovedAt, offered)
			reason := strings.TrimPrefix(err.Error(), "risklimit: ")
			if got := run.errs[id]; got == nil || !strings.Contains(got.Error(), reason) {
				t.Errorf("handler = %v, want the gate's refusal %q", got, reason)
			}
			checkBoostRefusal(t, run.recorder.Entries(), boostApprovalPayload(true, true), id, reason)
		})
	}
}

// Recovery must preserve the handler's schema refusal, even if the
// approval would decode at the current version (ADR 0015, ADR 0027).
func TestBoostRecoveryReportsTheHandlersSchemaRefusal(t *testing.T) {
	run := newConfiguredHandlerRun(t, boostConfiguration(t), true)
	const id = "approval:starting-book"
	stated := boostApprovalPayload(true, true)
	run.apply(id, event.OperatorRunApprovedEventType, event.OperatorRunApprovedCashScopeVersion, run.hash, stated.ApprovedAt, stated)
	if err := run.errs[id]; err == nil || !strings.Contains(err.Error(), "schema version") {
		t.Fatalf("handler = %v, want a schema version refusal", err)
	}
	checkBoostRefusal(t, run.recorder.Entries(), stated, id, run.errs[id].Error())
}

// Rules 1.9.0 stopped reading schema 1 because it cannot state cash
// scope (targetweight.RulesVersion, ADR 0019). The recorder still commits
// the refused input, even when its payload is valid at schema 1 (ADR 0015).
func TestBoostRecoveryRefusesSchemaOneUnderCurrentRules(t *testing.T) {
	run := newConfiguredHandlerRun(t, boostConfiguration(t), true)
	const id = "approval:no-cash-scope"
	stated := boostApprovalPayload(true, true)
	approval := recordedApproval(t, stated, event.OperatorRunApprovedNoCashScopeVersion).Envelope
	if _, err := event.DecodeRecordedOperatorRunApproved(approval.Payload, approval.SchemaVersion); err != nil {
		t.Fatal(err)
	}
	run.apply(id, approval.Type, approval.SchemaVersion, run.hash, stated.ApprovedAt, approval.Payload)
	if err := run.errs[id]; err == nil || !strings.Contains(err.Error(), "schema version 1") {
		t.Fatalf("handler = %v, want a schema version 1 refusal", err)
	}
	entries := run.recorder.Entries()
	if len(entries) != 2 || entries[1].Envelope.ID != id {
		t.Fatal("the recorder did not commit the refused approval as the second input")
	}
	checkBoostRefusal(t, entries, stated, id, targetweight.RulesVersion)
}

// Schema 2 added the cash scope and schema 3 the starting book (ADR 0019,
// ADR 0027, amended 2026-10-18). Earlier approvals omit those keys.
func recordedApproval(t *testing.T, stated event.OperatorRunApprovedPayload, schema uint32) journal.Entry {
	t.Helper()
	return edited(t, approvalEntry(t, stated), schema, func(keys map[string]any) {
		if schema < 3 {
			delete(keys, "starting_book")
		}
		if schema == event.OperatorRunApprovedNoCashScopeVersion {
			delete(keys["incident_in_force"].(map[string]any), "scope_cash_components")
		}
	})
}

// The handler's schema changes bound which approvals can supply state
// (targetweight.RulesVersion, ADR 0015, ADR 0016). Rules 1.23.0 alone
// cannot distinguish builds before and after settlements were added.
func TestBoostApprovalSchemaMustMatchTheRecordedRules(t *testing.T) {
	stated := boostApprovalPayload(true, true)
	for _, tc := range []struct {
		rules       string
		first, last uint32
	}{
		{"1.1.0", 0, 0}, {"1.2.0", 1, 1}, {"1.7.0", 0, 0}, {"1.8.0", 1, 1},
		{"1.9.0", 2, 2}, {"1.18.0", 2, 2}, {"1.19.0", 2, 3}, {"1.23.0", 2, 4},
		{"1.24.0", 2, 5}, {"1.27.0", 2, 6}, {"1.35.0", 2, 7}, {"1.38.0", 2, 8},
		{targetweight.RulesVersion, 2, event.OperatorRunApprovedSchemaVersion}, {"unknown", 0, 0},
	} {
		t.Run(tc.rules, func(t *testing.T) {
			for schema := uint32(1); schema <= event.OperatorRunApprovedSchemaVersion; schema++ {
				approval := recordedApproval(t, stated, schema)
				entries := started(approval)
				version := event.ComposeStrategyVersion("boost", tc.rules, "test")
				entries[0].Envelope.StrategyVersion, entries[1].Envelope.StrategyVersion = version, version
				if schema < tc.first || schema > tc.last {
					checkBoostRefusal(t, entries, stated, approval.Envelope.ID, version)
					continue
				}
				end, err := restart.ReadEndState(entries, stated.AccountID, "run-1.log")
				if err != nil || !end.Latched || end.IncidentID != incidentID || !end.SaleAttempted {
					t.Errorf("schema %d: got %+v, %v, want the latch, incident and sale attempt", schema, end, err)
				}
			}
		})
	}
	approval := recordedApproval(t, stated, 1)
	for _, tc := range []struct{ config, approval string }{
		{"", ""},
		{"momentum/1.8.0+test", "momentum/1.8.0+test"},
		{"boost/1.8.0+test", "boost/1.9.0+test"},
		{"boost/1.9.0+test", "boost/1.8.0+test"},
	} {
		entries := started(approval)
		entries[0].Envelope.StrategyVersion, entries[1].Envelope.StrategyVersion = tc.config, tc.approval
		checkBoostRefusal(t, entries, stated, approval.Envelope.ID, "schema version 1")
	}
}

func checkBoostRefusal(t *testing.T, entries []journal.Entry, stated event.OperatorRunApprovedPayload, id, reason string) {
	t.Helper()
	_, readErr := restart.ReadEndState(entries, stated.AccountID, "run-1.log")
	for reader, err := range map[string]error{
		"ReadEndState":         readErr,
		"CheckApprovedLatch":   restart.CheckApprovedLatch(entries, stated, "run-1.log"),
		"CheckIncidentInForce": restart.CheckIncidentInForce(entries, stated, "run-1.log"),
		"CheckSaleAttempt":     restart.CheckSaleAttempt(entries, stated, "run-1.log"),
	} {
		if err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), reason) || !strings.Contains(err.Error(), "ADR 0027") {
			t.Errorf("%s = %v, want a refusal naming %s and %q and citing ADR 0027", reader, err, id, reason)
		}
	}
}

// The opening configuration must identify the account whose approval
// supplies the inherited state (ADR 0027, amended 2026-10-17).
func TestRecoveryRefusesABoostApprovalWithoutAConfiguredAccount(t *testing.T) {
	approval := startedFrom(t, true)
	entries := started(approval)
	entries[0].Envelope.Payload = json.RawMessage(`{"strategy_id":"boost"}`)
	stated := event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(true)}}
	checkBoostRefusal(t, entries, stated, approval.Envelope.ID, "names no readable account")
	_, err := restart.ReadEndState(entries, stated.AccountID, "run-1.log")
	if err == nil || !strings.Contains(err.Error(), "configuration input configuration names no account") {
		t.Errorf("ReadEndState = %v, want the missing account cause", err)
	}
}

func TestBoostApprovalPreservesTheAccountDecodeError(t *testing.T) {
	entries := started(startedFrom(t, true))
	entries[0].Envelope.Payload = json.RawMessage(`{"strategy_id":"boost","account_id":42}`)
	_, err := restart.ReadEndState(entries, "joint", "run-1.log")
	var cause *json.UnmarshalTypeError
	if !errors.As(err, &cause) || cause.Field != "account_id" {
		t.Errorf("ReadEndState = %v, want a wrapped account_id type error", err)
	}
}

// A later latch decision cannot make an approval readable at a schema
// version that did not allow starting_book (ADR 0015; ADR 0027).
func TestRecoveryChecksTheBoostApprovalVersionBeforeALaterDecision(t *testing.T) {
	approval := startedFrom(t, true)
	approval.Envelope.SchemaVersion = event.OperatorRunApprovedNoCashScopeVersion
	entries := started(approval, decidedEntry(t, false))
	stated := event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(false)}}
	checkBoostRefusal(t, entries, stated, approval.Envelope.ID, "starting_book")
}

// A configuration's decisions do not consume input sequence numbers
// (ADR 0027, amended 2026-10-17).
func TestConfigurationDecisionsDoNotMoveTheApproval(t *testing.T) {
	entries := started(decidedEntry(t, false), boostApproval(t, "operator-run-approved:start", true, true))
	end, err := restart.ReadEndState(entries, "joint", "run-1.log")
	if err != nil || !end.Latched || !end.SaleAttempted {
		t.Errorf("ReadEndState = %+v, %v, want the second input's latch and sale attempt", end, err)
	}
}

// An approval after another input cannot establish Boost's inherited state
// (ADR 0027, amended 2026-10-17; ADR 0026, point 5; ADR 0019, amended
// 2026-10-15). Every reader names the recorded input sequence.
func TestAnApprovalAfterTheRunBeganRefusesEveryReading(t *testing.T) {
	configuration := configurationEntry()
	session := sessionInput(t, "session:1")
	session.Envelope.Sequence = 2
	late := boostApproval(t, "operator-run-approved:late", false, false)
	late.Envelope.Sequence = 3
	entries := []journal.Entry{configuration, session, decidedEntry(t, true), incidentSale(t, incidentID), late}
	const want = "operator-run-approved:late at input sequence 3"
	refuses := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "ADR 0027") || strings.Contains(err.Error(), "refused") {
			t.Errorf("%s: %v, want a refusal naming %q and citing ADR 0027", what, err, want)
		}
	}
	_, err := restart.ReadEndState(entries, "joint", "run-1.log")
	refuses("ReadEndState", err)
	stated := event.OperatorRunApprovedPayload{
		AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(false)},
		IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false)},
	}
	refuses("CheckApprovedLatch", restart.CheckApprovedLatch(entries, stated, "run-1.log"))
	refuses("CheckIncidentInForce", restart.CheckIncidentInForce(entries, stated, "run-1.log"))
	refuses("CheckSaleAttempt", restart.CheckSaleAttempt(entries, stated, "run-1.log"))

	// The approval in its place stays readable.
	valid := started(boostApproval(t, "operator-run-approved:start", true, true))
	if err := restart.CheckApprovedLatch(valid, event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(true)}}, "run-1.log"); err != nil {
		t.Errorf("an approval straight after the configuration: %v", err)
	}
}

// TestTwoApprovalsRefuseTheSaleCheckWithNoIncident: the sale check refuses a
// log holding two approvals even when the proposed approval states no
// incident in force and clears none, as every other reading does (ADR 0027,
// amended 2026-10-17; fail closed, AGENTS.md).
func TestTwoApprovalsRefuseTheSaleCheckWithNoIncident(t *testing.T) {
	entries := started(
		boostApproval(t, "operator-run-approved:first", true, true),
		boostApproval(t, "operator-run-approved:refused", false, false),
	)
	stated := event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(true)}}
	if err := restart.CheckSaleAttempt(entries, stated, "run-1.log"); err == nil || !strings.Contains(err.Error(), "more than one run approval") {
		t.Errorf("CheckSaleAttempt = %v, want a refusal saying more than one run approval", err)
	}
}

// started is a log that opens as a run does: its configuration, then
// entries, the first of them its approval when it has one (ADR 0027, amended
// 2026-10-17). Schema 1 fixtures use the last rules that read them.
func started(entries ...journal.Entry) []journal.Entry {
	rules := targetweight.RulesVersion
	if len(entries) > 0 && entries[0].Envelope.Type == event.OperatorRunApprovedEventType && entries[0].Envelope.SchemaVersion == event.OperatorRunApprovedNoCashScopeVersion {
		rules = "1.8.0"
	}
	log := append([]journal.Entry{configurationEntry()}, entries...)
	for i := range log {
		if log[i].Envelope.StrategyVersion == "" {
			log[i].Envelope.StrategyVersion = event.ComposeStrategyVersion("boost", rules, "test")
		}
	}
	return log
}

// configurationEntry is the run's first input, its configuration, as the
// engine records it.
func configurationEntry() journal.Entry {
	return journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: "configuration", Type: event.TargetWeightConfigurationEventType, Source: "engine", Sequence: 1, Payload: []byte(`{"strategy_id":"boost","account_id":"joint"}`)}}
}

// TestAnApprovalInALogOfNoKnownStrategyRefuses: the startup-position rule is
// Boost's and the acceptance reading Momentum's (ADR 0027, amended
// 2026-10-17, and note of 2026-10-28). A log holding an approval whose
// configuration names neither, names none, or does not decode cannot say
// which rule applies, so every reading refuses it (fail closed, AGENTS.md).
func TestAnApprovalInALogOfNoKnownStrategyRefuses(t *testing.T) {
	approval := boostApproval(t, "operator-run-approved:unplaced", false, false)
	approval.Envelope.Source, approval.Envelope.Sequence = "engine", 2
	for name, payload := range map[string]string{
		"unknown strategy": `{"strategy_id":"other"}`,
		"no strategy":      `{}`,
		"undecodable":      `{`,
	} {
		t.Run(name, func(t *testing.T) {
			config := configurationEntry()
			config.Envelope.Payload = []byte(payload)
			if _, err := restart.ReadEndState([]journal.Entry{config, approval}, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), "operator-run-approved:unplaced") {
				t.Fatalf("ReadEndState = %v for a log whose configuration is %s, want a refusal naming the approval", err, payload)
			}
		})
	}
}

// TestAnApprovalOutOfItsStartupPlaceRefusesEveryReading: the one approval a
// log may hold is the input the engine records second, straight after the
// configuration (ADR 0027, amended 2026-10-17). One first in the log, one
// after another input, one recorded as a decision, or one the adapter
// delivered as its first input to a run started without one (its source is
// the adapter's, never the engine's: ADR 0025, point 3) is not the run's
// own, so every reading refuses it (fail closed, AGENTS.md).
func TestAnApprovalOutOfItsStartupPlaceRefusesEveryReading(t *testing.T) {
	approval := func(change func(*journal.Entry)) journal.Entry {
		entry := boostApproval(t, "operator-run-approved:misplaced", false, false)
		change(&entry)
		return entry
	}
	snapshot := journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: "snapshot", Type: event.AccountSnapshotEventType, Source: "adapter"}}
	wrongConfig := configurationEntry()
	wrongConfig.Envelope.Sequence = 2
	lateConfig := configurationEntry()
	lateConfig.Envelope.Payload = []byte(`{"strategy_id":"boost"}`)
	for name, entries := range map[string][]journal.Entry{
		"wrong configuration sequence": {wrongConfig, approval(func(*journal.Entry) {})},
		"wrong approval sequence":      {configurationEntry(), approval(func(e *journal.Entry) { e.Envelope.Sequence = 3 })},
		"intervening input":            {configurationEntry(), snapshot, approval(func(*journal.Entry) {})},
		"first in the log":             {approval(func(*journal.Entry) {})},
		"after another input":          {snapshot, approval(func(*journal.Entry) {})},
		"late configuration":           {snapshot, approval(func(*journal.Entry) {}), lateConfig},
		"recorded as a decision":       {configurationEntry(), approval(func(e *journal.Entry) { e.Kind = journal.KindDecision })},
		"delivered by the adapter":     {configurationEntry(), approval(func(e *journal.Entry) { e.Envelope.Source = "adapter" })},
	} {
		t.Run(name, func(t *testing.T) {
			stated := event.OperatorRunApprovedPayload{
				AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(false)},
				IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false)},
			}
			checkBoostRefusal(t, entries, stated, "operator-run-approved:misplaced", "at input sequence")
		})
	}
}
