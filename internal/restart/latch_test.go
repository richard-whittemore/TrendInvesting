package restart_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// decidedEntry is a recorded strategy.targets.decided decision whose latch
// after it is latched.
func decidedEntry(t *testing.T, latched bool) journal.Entry {
	t.Helper()
	closed := time.Date(2026, time.October, 16, 20, 0, 0, 0, time.UTC)
	return recorded(t, journal.KindDecision, "targets-decided:joint:1", event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, event.TargetsDecidedPayload{
		AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: closed, SessionPeriodEnd: closed,
		Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 1}},
		Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100, LatchedAfter: latched},
	})
}

// startedFrom is a recorded approval stating latched, the one a run that
// decided nothing started from.
func startedFrom(t *testing.T, latched bool) journal.Entry {
	t.Helper()
	return approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost: event.BoostStateInForce{Latched: new(latched)},
	})
}

// TestAnApprovedLatchIsTheOneTheApprovedLogEndsWith: the latch is restored,
// never recomputed (ADR 0026, point 5), so an approval states the approved
// log's last strategy.targets.decided latched_after, or, when that run
// decided nothing, the latch its own approval stated; a log with neither
// leaves the approval's latch as the fresh run's start.
func TestAnApprovedLatchIsTheOneTheApprovedLogEndsWith(t *testing.T) {
	brokenDecided := decidedEntry(t, false)
	brokenDecided.Envelope.Payload = json.RawMessage(`not json`)
	brokenApproval := startedFrom(t, false)
	brokenApproval.Envelope.Payload = json.RawMessage(`{}`)
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		stated  bool
		refusal string
	}{
		{"neither, latched", nil, true, ""},
		{"neither, unlatched", nil, false, ""},
		{"decided latched, stated latched", []journal.Entry{decidedEntry(t, false), decidedEntry(t, true)}, true, ""},
		{"decided latched, stated unlatched", []journal.Entry{decidedEntry(t, true)}, false, "latched_after true"},
		{"decided after its approval wins", []journal.Entry{startedFrom(t, true), decidedEntry(t, false)}, false, ""},
		{"decided nothing, the approval's latch kept", []journal.Entry{startedFrom(t, true)}, true, ""},
		{"decided nothing, the approval's latch changed", []journal.Entry{startedFrom(t, true)}, false, "decided nothing"},
		{"undecodable decision", []journal.Entry{brokenDecided}, false, "decode targets-decided:joint:1 in run-1.log"},
		{"undecodable approval", []journal.Entry{brokenApproval}, false, "operator-run-approved:x in run-1.log"},
	} {
		approval := event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(c.stated)}}
		err := restart.CheckApprovedLatch(started(c.entries...), approval, "run-1.log")
		switch {
		case c.refusal == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.refusal != "" && (err == nil || !strings.Contains(err.Error(), c.refusal)):
			t.Errorf("%s: CheckApprovedLatch = %v, want a refusal saying %q", c.name, err, c.refusal)
		}
	}
}

// A refused recovery input stays in the log without an acceptance record
// (ADR 0027). Only this run's own decision can supply a new latch (ADR 0026, point 5).
func TestBoostLatchRequiresTheRunsOwnDecision(t *testing.T) {
	approval := boostApprovalPayload(false, false)
	run := newConfiguredHandlerRun(t, boostConfiguration(t), true)
	run.apply("approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, run.hash, approval.ApprovedAt, approval)
	run.mustRead("approval")
	decision := decidedEntry(t, true)
	other := edited(t, decision, decision.Envelope.SchemaVersion, func(p map[string]any) { p["account_id"] = "DUOTHER" })
	refused := func(id string, env event.Envelope) []journal.Entry {
		t.Helper()
		run.apply(id, env.Type, env.SchemaVersion, run.hash, approval.ApprovedAt, env.Payload)
		if err := run.errs[id]; err == nil || !strings.Contains(err.Error(), "never after an approval") {
			t.Fatalf("handler = %v, want a refused recovery after approval", err)
		}
		return run.recorder.Entries()
	}
	foreignHash := decision
	foreignHash.Envelope.ConfigurationHash = run.hash
	ira := decidedRecord(t, janDecision)
	ira = edited(t, ira, ira.Envelope.SchemaVersion, func(p map[string]any) {
		p["account_id"] = "joint"
		p["boost"] = map[string]bool{"latched_after": false}
	})
	ira.Envelope.ConfigurationHash = ""
	for _, tc := range []struct {
		name    string
		entries []journal.Entry
		reason  string
	}{
		{"refused input", refused("recovery", other.Envelope), "acceptance cannot be established"},
		{"same-account input", refused("same-account", decision.Envelope), "acceptance cannot be established"},
		{"other account", started(other), "does not match the opening Boost configuration"},
		{"other strategy", started(ira), "does not match the opening Boost configuration"},
		{"other hash", started(foreignHash), "does not match the opening Boost configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := tc.entries
			id := entries[len(entries)-1].Envelope.ID
			stated := boostApprovalPayload(true, false)
			_, readErr := restart.ReadEndState(entries, "joint", "run-1.log")
			for reader, err := range map[string]error{
				"ReadEndState":       readErr,
				"CheckApprovedLatch": restart.CheckApprovedLatch(entries, stated, "run-1.log"),
			} {
				if err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "run-1.log") || !strings.Contains(err.Error(), tc.reason) {
					t.Errorf("%s = %v, want a refusal naming %s in run-1.log", reader, err, id)
				}
			}
		})
	}
}

// TestAVersion1ApprovalInTheApprovedLogStaysReadable: the approved log is
// evidence recorded earlier, so its approval is read at the schema version it
// was recorded at (ADR 0015). A version 1 approval, which could not state an
// incident's cash scope, still gives the latch a run that decided nothing
// started from.
func TestAVersion1ApprovalInTheApprovedLogStaysReadable(t *testing.T) {
	recorded := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost:           event.BoostStateInForce{Latched: new(true)},
		IncidentInForce: &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"}, SaleAttempted: new(false)},
	})
	var keys map[string]any
	if err := json.Unmarshal(recorded.Envelope.Payload, &keys); err != nil {
		t.Fatal(err)
	}
	delete(keys["incident_in_force"].(map[string]any), "scope_cash_components")
	delete(keys, "starting_book") // version 3's
	raw, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	recorded.Envelope.Payload, recorded.Envelope.SchemaVersion = raw, 1
	entries := []journal.Entry{recorded}
	if err := restart.CheckApprovedLatch(started(entries...), event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(true)}}, "run-1.log"); err != nil {
		t.Fatalf("a version 1 approval in the approved log is read at its version: %v", err)
	}
	if err := restart.CheckApprovedLatch(started(entries...), event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(false)}}, "run-1.log"); err == nil || !strings.Contains(err.Error(), "decided nothing") {
		t.Fatalf("its latch is the one in force: %v", err)
	}
}

// TestTheRestartCheckReadsTheLatchOfTheEnginesWireFixture: the check reads
// the latch from the decision the engine's tests journal
// (internal/targetweight, TestTheHandlerJournalsTheLatchedDecisionTheRestartCheckReads),
// so an approval must state it latched (ADR 0026, point 5; ADR 0015).
func TestTheRestartCheckReadsTheLatchOfTheEnginesWireFixture(t *testing.T) {
	raw, err := os.ReadFile("../targetweight/testdata/wire/targets-decided-latched.json")
	if err != nil {
		t.Fatal(err)
	}
	var decided event.Envelope
	if err := json.Unmarshal(raw, &decided); err != nil {
		t.Fatal(err)
	}
	entries := []journal.Entry{{Kind: journal.KindDecision, Envelope: decided}}
	if err := restart.CheckApprovedLatch(started(entries...), event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(true)}}, "run-1.log"); err != nil {
		t.Errorf("an approval stating the latch the fixture holds: %v", err)
	}
	if err := restart.CheckApprovedLatch(started(entries...), event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(false)}}, "run-1.log"); err == nil || !strings.Contains(err.Error(), "latched_after true") {
		t.Errorf("an approval stating no latch = %v, want a refusal saying latched_after true", err)
	}
}

// edited is entry at schema version version with its payload's keys changed
// by change, nil to leave them.
func edited(t *testing.T, entry journal.Entry, version uint32, change func(keys map[string]any)) journal.Entry {
	t.Helper()
	var keys map[string]any
	if err := json.Unmarshal(entry.Envelope.Payload, &keys); err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(keys)
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	entry.Envelope.SchemaVersion, entry.Envelope.Payload = version, raw
	return entry
}

// TestALatchThatCannotBeReadRefusesTheStart: the log's last decision is read
// only at a schema version this build reads, and only when it states its
// latch, so a latch another version moved or a record left out is never read
// as unlatched (ADR 0015; ADR 0026, point 5). The engine's check and the
// operator's reading both refuse, naming the record.
func TestALatchThatCannotBeReadRefusesTheStart(t *testing.T) {
	const id = "targets-decided:joint:1 in run-1.log"
	decided := event.TargetsDecidedSchemaVersion
	boost := func(change func(boost map[string]any)) func(map[string]any) {
		return func(keys map[string]any) { change(keys["boost"].(map[string]any)) }
	}
	for _, c := range []struct {
		name    string
		version uint32
		change  func(map[string]any)
		refusal string
	}{
		{"a later version that moved the latch", 99, boost(func(b map[string]any) { b["latch"] = b["latched_after"]; delete(b, "latched_after") }), "schema version 99"},
		{"no version", 0, nil, "schema version 0"},
		{"a version before those read", event.TargetsDecidedRetiredVersion - 1, nil, "schema version 6"},
		{"no latched_after", decided, boost(func(b map[string]any) { delete(b, "latched_after") }), "latched_after"},
		{"a null latched_after", decided, boost(func(b map[string]any) { b["latched_after"] = nil }), "latched_after"},
		{"no Boost figures", decided, func(keys map[string]any) { delete(keys, "boost") }, "boost instrument id is required"},
	} {
		entries := []journal.Entry{edited(t, decidedEntry(t, true), c.version, c.change)}
		approval := event.OperatorRunApprovedPayload{AccountID: "joint", Boost: event.BoostStateInForce{Latched: new(false)}}
		if err := restart.CheckApprovedLatch(started(entries...), approval, "run-1.log"); err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), c.refusal) {
			t.Errorf("%s: CheckApprovedLatch = %v, want a refusal naming %s and saying %q", c.name, err, id, c.refusal)
		}
		if _, err := restart.ReadEndState(started(entries...), "joint", "run-1.log"); err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), c.refusal) {
			t.Errorf("%s: ReadEndState = %v, want a refusal naming %s and saying %q", c.name, err, id, c.refusal)
		}
	}
}

// TestTheLatchIsReadAtEveryVersionARetainedBoostLogHolds: an earlier
// build's decision stays readable as it was written (ADR 0015). Version 11
// is left out: it is the fractional one, which only momentum writes.
func TestTheLatchIsReadAtEveryVersionARetainedBoostLogHolds(t *testing.T) {
	for _, version := range event.TargetsDecidedVersions() {
		if version == event.TargetsDecidedFractionalVersion {
			continue
		}
		entries := []journal.Entry{edited(t, decidedEntry(t, true), version, nil)}
		if end, err := restart.ReadEndState(started(entries...), "joint", "run-1.log"); err != nil || !end.Latched {
			t.Errorf("version %d: latched %t, %v; want latched", version, end.Latched, err)
		}
	}
}

// TestEveryCommittedReplayLogStillReads: each retained log of both live
// strategies, recorded by the rules versions since 1.34.0, reads back, a
// Boost log's latch as its last decision states it (ADR 0015;
// docs/manual/shadow-replay.md).
func TestEveryCommittedReplayLogStillReads(t *testing.T) {
	logs, err := filepath.Glob("../../cmd/engine/testdata/shadow-replay/*.log")
	if err != nil || len(logs) == 0 {
		t.Fatalf("committed replay logs: %v, %v", logs, err)
	}
	for _, path := range logs {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		recovery, err := journal.RecoverLog(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		var cfg struct {
			AccountID string `json:"account_id"`
		}
		var last event.TargetsDecidedPayload
		for _, entry := range recovery.Entries {
			var into any
			switch entry.Envelope.Type {
			case event.TargetWeightConfigurationEventType:
				into = &cfg
			case event.TargetsDecidedEventType:
				last = event.TargetsDecidedPayload{}
				into = &last
			default:
				continue
			}
			if err := json.Unmarshal(entry.Envelope.Payload, into); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
		}
		end, err := restart.ReadEndState(recovery.Entries, cfg.AccountID, filepath.Base(path))
		if err != nil || end.Latched != last.Boost.LatchedAfter {
			t.Errorf("%s: latched %t, %v; want %t", path, end.Latched, err, last.Boost.LatchedAfter)
		}
	}
}
