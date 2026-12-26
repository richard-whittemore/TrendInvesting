package restart_test

import (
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
	refuses("CheckPendingCash", restart.CheckPendingCash(entries, stated, "run-1.log"))
	checkCashOutcomes(t, entries, stated, want, "operator-run-approved:first", "operator-run-approved:refused")

	entries[1].Envelope.Payload = json.RawMessage(`{}`)
	checkCashOutcomes(t, entries, stated, "operator-run-approved:first", "every key is required")
}

const boostVersion = "boost/" + targetweight.BoostRulesVersion + "+test"

// A refused Boost input is still committed (ADR 0027, amended 2026-10-17).
// Compare recovery with the handler's verdict, using a separate valid Boost
// proposal for the fresh run (ADR 0026, point 5).
func TestRecoveryRefusesAnApprovalTheBoostHandlerRefused(t *testing.T) {
	raw, err := os.ReadFile("../../cmd/engine/testdata/boost-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	other := boostApprovalPayload(true, true)
	other.AccountID = "another"
	ira := boostApprovalPayload(false, false)
	ira.Boost.Latched, ira.Momentum = nil, &event.MomentumStateInForce{}
	otherIRA := ira
	otherIRA.AccountID = "another"
	legacy := edited(t, boostApproval(t, "legacy", true, true), 1, func(keys map[string]any) {
		delete(keys, "starting_book")
		delete(keys["incident_in_force"].(map[string]any), "scope_cash_components")
	})
	if _, err := event.DecodeRecordedOperatorRunApproved(legacy.Envelope.Payload, 1); err != nil {
		t.Fatalf("invalid schema 1 fixture: %v", err)
	}
	for _, c := range []struct {
		name                 string
		candidate            any
		wrongHash, attempted bool
		version              uint32
		handler, recovery    string
	}{
		{"configuration", boostApprovalPayload(true, true), true, true, event.OperatorRunApprovedSchemaVersion, "another configuration", "different configuration hash from its configuration input configuration:x"},
		{"account", other, false, true, event.OperatorRunApprovedSchemaVersion, "another account", "another account"},
		{"IRA", ira, false, false, event.OperatorRunApprovedSchemaVersion, "momentum state", "momentum state"},
		{"IRA other account", otherIRA, false, false, event.OperatorRunApprovedSchemaVersion, "another account", "another account"},
		{"schema 1", legacy.Envelope.Payload, false, true, 1, "schema version 1", "schema version 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := newConfiguredHandlerRun(t, cfg, true)
			hash := run.hash
			if c.wrongHash {
				hash = "sha256:" + strings.Repeat("a", 64)
			}
			const id = "approval:refused"
			proposal := boostApprovalPayload(true, c.attempted)
			run.apply(id, event.OperatorRunApprovedEventType, c.version, hash, proposal.ApprovedAt, c.candidate)
			if err := run.errs[id]; err == nil || !strings.Contains(err.Error(), c.handler) {
				t.Fatalf("handler = %v, want %q", err, c.handler)
			}
			checkApprovalRefusal(t, run.recorder.Entries(), proposal, id, c.recovery)
		})
	}
}

func checkApprovalRefusal(t *testing.T, entries []journal.Entry, proposal event.OperatorRunApprovedPayload, id, want string) {
	t.Helper()
	const log = "run-1.log"
	_, readErr := restart.ReadEndState(entries, proposal.AccountID, log)
	for reader, err := range map[string]error{
		"ReadEndState":         readErr,
		"CheckApprovedLatch":   restart.CheckApprovedLatch(entries, proposal, log),
		"CheckIncidentInForce": restart.CheckIncidentInForce(entries, proposal, log),
		"CheckSaleAttempt":     restart.CheckSaleAttempt(entries, proposal, log),
		"CheckPendingCash":     restart.CheckPendingCash(entries, proposal, log),
	} {
		if err == nil || !strings.Contains(err.Error(), log) || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %v, want a refusal naming %s, %s and %q", reader, err, log, id, want)
		}
	}
	checkCashOutcomes(t, entries, proposal, id, want)
}

// Only the current Boost rules can establish what the approval restored
// (ADR 0016, docs/manual/restart.md, "What the approval says").
func TestRecoveryRequiresCurrentBoostRules(t *testing.T) {
	for name, stamp := range map[string]string{
		"older":          "boost/1.45.0+test",
		"newer":          "boost/999.0.0+test",
		"missing build":  "boost/" + targetweight.BoostRulesVersion + "+",
		"missing stamp":  "",
		"other strategy": "momentum/" + targetweight.BoostRulesVersion + "+test",
	} {
		t.Run(name, func(t *testing.T) {
			approval := boostApproval(t, "approval:stamp", true, true)
			approval.Envelope.StrategyVersion = stamp
			checkApprovalRefusal(t, started(approval), boostApprovalPayload(true, true), approval.Envelope.ID, "Boost rules")
		})
	}
}

// The configuration hash excludes the strategy version (ADR 0016).
// Both inputs must identify the same Boost rules and build.
func TestRecoveryRequiresMatchingBoostStrategyVersions(t *testing.T) {
	for name, stamp := range map[string]string{
		"older rules":     "boost/1.45.0+test",
		"different build": "boost/" + targetweight.BoostRulesVersion + "+other",
		"missing build":   "boost/" + targetweight.BoostRulesVersion + "+",
	} {
		t.Run(name, func(t *testing.T) {
			approval := boostApproval(t, "approval:current", true, true)
			entries := started(approval)
			entries[0].Envelope.StrategyVersion = stamp
			checkApprovalRefusal(t, entries, boostApprovalPayload(true, true), approval.Envelope.ID, "differs from the opening configuration's")
		})
	}
}

func TestRecoveryRequiresTheBoostConfigurationsAccount(t *testing.T) {
	for _, raw := range []string{`{"strategy_id":"boost"}`, `{"strategy_id":"boost","account_id":1}`} {
		approval := boostApproval(t, "approval:missing", true, true)
		entries := started(approval)
		entries[0].Envelope.Payload = []byte(raw)
		checkApprovalRefusal(t, entries, boostApprovalPayload(true, true), approval.Envelope.ID, "no readable account")
	}
}

// Neither a later decision nor the absence of an incident can hide a
// malformed approval (ADR 0015, ADR 0026, point 5).
func TestRecoveryDecodesTheBoostApprovalBeforeReadingLaterState(t *testing.T) {
	approval := startedFrom(t, true)
	unknown := edited(t, approval, approval.Envelope.SchemaVersion, func(keys map[string]any) { keys["unknown"] = false })
	trailing := approval
	trailing.Envelope.Payload = append(trailing.Envelope.Payload, []byte(" {}")...)
	proposal := boostApprovalPayload(true, false)
	proposal.IncidentInForce = nil
	for _, c := range []struct {
		entry journal.Entry
		want  string
	}{
		{unknown, "unknown field"},
		{trailing, "one JSON value"},
		{atVersion(approval, 99), "schema version 99"},
	} {
		t.Run(c.want, func(t *testing.T) {
			checkApprovalRefusal(t, started(c.entry, decidedEntry(t, true)), proposal, approval.Envelope.ID, c.want)
		})
	}
}

// TestADecisionBeforeTheApprovalMovesItOutOfPlace: the engine applies an
// approval only as the log's second record, straight after its
// configuration, and its resume refuses one at any other index of the
// log's records (ADR 0027, amended 2026-10-17). A decision before the
// approval leaves it the second input but the third record, so every Boost
// reader refuses it, naming its place, rather than counting inputs (fail
// closed, AGENTS.md). The engine never writes such a log.
func TestADecisionBeforeTheApprovalMovesItOutOfPlace(t *testing.T) {
	entries := started(decidedEntry(t, false), boostApproval(t, "operator-run-approved:start", true, true))
	const want = "operator-run-approved:start at input sequence 2 as its record 3, not its second record"
	refuses := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "ADR 0027") {
			t.Errorf("%s = %v, want a refusal saying %q and citing ADR 0027", what, err, want)
		}
	}
	_, err := restart.ReadEndState(entries, "joint", "run-1.log")
	refuses("ReadEndState", err)
	stated := boostApprovalPayload(true, true)
	refuses("CheckApprovedLatch", restart.CheckApprovedLatch(entries, stated, "run-1.log"))
	refuses("CheckIncidentInForce", restart.CheckIncidentInForce(entries, stated, "run-1.log"))
	refuses("CheckSaleAttempt", restart.CheckSaleAttempt(entries, stated, "run-1.log"))
	checkCashOutcomes(t, entries, stated, want, "ADR 0027")

	// In its place, straight after the configuration, it is still read.
	placed := started(boostApproval(t, "operator-run-approved:start", true, true), decidedEntry(t, false))
	if err := restart.CheckApprovedLatch(placed, event.OperatorRunApprovedPayload{Boost: event.BoostStateInForce{Latched: new(false)}}, "run-1.log"); err != nil {
		t.Errorf("an approval in its place: %v", err)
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
	refuses("CheckPendingCash", restart.CheckPendingCash(entries, stated, "run-1.log"))
	checkCashOutcomes(t, entries, stated, want, "ADR 0027")

	// The approval in its place stays readable.
	started := []journal.Entry{configuration, boostApproval(t, "operator-run-approved:start", true, true)}
	if err := restart.CheckApprovedLatch(started, event.OperatorRunApprovedPayload{Boost: event.BoostStateInForce{Latched: new(true)}}, "run-1.log"); err != nil {
		t.Errorf("an approval straight after the configuration: %v", err)
	}
	checkCashOutcomes(t, started, boostApprovalPayload(true, true))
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
// 2026-10-17).
func started(entries ...journal.Entry) []journal.Entry {
	return append([]journal.Entry{configurationEntry()}, entries...)
}

// configurationEntry is the run's first input, its configuration, as the
// engine records it.
func configurationEntry() journal.Entry {
	return journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: "configuration", Type: event.TargetWeightConfigurationEventType, Source: "engine", Sequence: 1, StrategyVersion: boostVersion, Payload: []byte(`{"strategy_id":"boost","account_id":"joint"}`)}}
}

// TestAnApprovalInALogOfNoKnownStrategyRefuses: the startup-position rule is
// Boost's and the acceptance reading Momentum's (ADR 0027, amended
// 2026-10-17, and note of 2026-10-28). A log holding an approval whose
// configuration names neither, names none, or does not decode cannot say
// which rule applies, so every reading refuses it (fail closed, AGENTS.md).
func TestAnApprovalInALogOfNoKnownStrategyRefuses(t *testing.T) {
	approval := boostApproval(t, "operator-run-approved:unplaced", false, false)
	approval.Envelope.Source, approval.Envelope.Sequence = "engine", 2
	for _, c := range []struct {
		name, payload, reason, detail string
	}{
		{"unknown strategy", `{"strategy_id":"other"}`, "no approval rule applies", `strategy "other"`},
		{"no strategy", `{}`, "strategy cannot be read", "names no strategy"},
		{"unreadable strategy", `{"strategy_id":1}`, "strategy cannot be read", "decode its configuration input configuration"},
		{"undecodable", `{`, "strategy cannot be read", "unexpected end of JSON input"},
	} {
		t.Run(c.name, func(t *testing.T) {
			config := configurationEntry()
			config.Envelope.Payload = []byte(c.payload)
			entries := []journal.Entry{config, approval}
			if _, err := restart.ReadEndState(entries, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), "operator-run-approved:unplaced") {
				t.Fatalf("ReadEndState = %v for a log whose configuration is %s, want a refusal naming the approval", err, c.payload)
			}
			checkCashOutcomes(t, entries, boostApprovalPayload(false, false), approval.Envelope.ID, "ADR 0027", c.reason, c.detail)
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
	approval := boostApproval(t, "operator-run-approved:misplaced", false, false)
	late, decision, adapter := approval, approval, approval
	late.Envelope.Sequence = 3
	decision.Kind = journal.KindDecision
	adapter.Envelope.Source = "adapter"
	snapshot := journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: "snapshot", Type: event.AccountSnapshotEventType, Source: "adapter"}}
	wrongConfig := configurationEntry()
	wrongConfig.Envelope.Sequence = 2
	adapterConfig := configurationEntry()
	adapterConfig.Envelope.Source = "adapter"
	const misplaced = "at input sequence 2"
	const missing = "strategy cannot be read"
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		reason  string
	}{
		{"adapter configuration", []journal.Entry{adapterConfig, approval}, misplaced},
		{"configuration not first", []journal.Entry{decidedEntry(t, false), configurationEntry(), approval}, misplaced},
		{"wrong configuration sequence", []journal.Entry{wrongConfig, approval}, misplaced},
		{"wrong approval sequence", started(late), "at input sequence 3"},
		{"intervening input", started(snapshot, approval), misplaced},
		{"first in the log", []journal.Entry{approval}, missing},
		{"after another input", []journal.Entry{snapshot, approval}, missing},
		{"recorded as a decision", started(decision), misplaced},
		{"delivered by the adapter", started(adapter), misplaced},
	} {
		t.Run(c.name, func(t *testing.T) {
			entries := c.entries
			stated := event.OperatorRunApprovedPayload{
				AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(false)},
				IncidentInForce: &event.IncidentInForce{IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false)},
			}
			for what, err := range map[string]error{
				"CheckApprovedLatch":   restart.CheckApprovedLatch(entries, stated, "run-1.log"),
				"CheckIncidentInForce": restart.CheckIncidentInForce(entries, stated, "run-1.log"),
				"CheckSaleAttempt":     restart.CheckSaleAttempt(entries, stated, "run-1.log"),
				"CheckPendingCash":     restart.CheckPendingCash(entries, stated, "run-1.log"),
			} {
				if err == nil || !strings.Contains(err.Error(), "operator-run-approved:misplaced") || !strings.Contains(err.Error(), "ADR 0027") {
					t.Errorf("%s = %v, want a refusal naming the approval and citing ADR 0027", what, err)
				}
			}
			if _, err := restart.ReadEndState(entries, "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), "operator-run-approved:misplaced") {
				t.Errorf("ReadEndState = %v, want a refusal naming the approval", err)
			}
			want := []string{approval.Envelope.ID, "ADR 0027", c.reason}
			if c.reason == missing {
				want = append(want, "no target-weight configuration input")
			}
			checkCashOutcomes(t, entries, stated, want...)
		})
	}
}

// startedNeverSent is neverSent for a log begun by started: that log holds
// no approval, so its run is named by its configuration and the
// configuration's recorded time (adapter/ibkr/relay.py run_identity).
func startedNeverSent(client string) event.NeverSentSettlement {
	s := neverSent(client)
	s.Run = "configuration@0001-01-01T00:00:00Z"
	return s
}
