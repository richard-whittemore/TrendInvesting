package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// The tests in this file pin that the engine refuses a Boost log holding a
// refusal mark (strategy.input.refused) recorded as an input, naming the
// mark itself (`inspect invalid mark <id>`), and starts nothing, on an
// approved fresh run (the latest log, or an older log behind a cut-short
// latest) and on -resume of a crashed log (docs/manual/restart.md, "A refusal
// mark recorded as an input"; ADR 0019, amended 2026-10-15; ADR 0027, note of
// 2026-12-17; fail closed, AGENTS.md). The helper-level grid of a lone or
// standalone mark is pinned in processing_failed_test.go; these add the Boost
// log whose incident sale was released, never sent, and retired, through the
// full run as well as the start checks.

// bRetLog writes at path a Boost log whose incident sale was planned and
// released, never sent, then a retirement of it recorded as an input, then each of after (an entry
// whose kind is its own), and returns the log as recovered.
func bRetLog(t *testing.T, path string, comp composition, after func(retired event.Envelope) []journal.Entry) journal.Recovery {
	t.Helper()
	halted, sale := incidentSale(t, "joint")
	releasePayload, err := json.Marshal(event.OrderReleasedPayload{AccountID: "joint", PlanID: sale.ID, Tag: halted.ID, ClientOrderID: "joint-sale-1", InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: 1, LimitPrice: 99, Mode: event.TradingModePaper, Send: true,
		Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, OrdersInDecision: 1}})
	if err != nil {
		t.Fatal(err)
	}
	released := event.Envelope{ID: "order-released:joint-sale-1", Type: event.OrderReleasedEventType, SchemaVersion: event.OrderReleasedSchemaVersion, Payload: releasePayload}
	scratch := filepath.Join(t.TempDir(), "scratch.log")
	log := craftedLog(t, scratch, comp, halted, sale, released)
	at := boostSession(1)
	stamp := func(e event.Envelope, sequence uint64) event.Envelope {
		e.EnvelopeVersion, e.EventTime, e.RecordedAt, e.Sequence, e.Source = event.CurrentEnvelopeVersion, at, at, sequence, "test"
		e.StrategyVersion, e.ConfigurationHash, e.PayloadHash = comp.strategyVersion, comp.configurationHash, event.HashPayload(e.Payload)
		return e
	}
	payload, err := json.Marshal(event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "joint-sale-1", InstrumentID: "SPY", Side: event.OrderSideSell,
		Quantity: 1, LimitPrice: 99, Reason: event.OrderRetiredByOwnerReason, Detail: "the run ended before the adapter sent it",
		RetiredBy: "owner", RetiredAt: time.Date(2026, time.October, 16, 21, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	retired := stamp(event.Envelope{ID: "retired:joint-sale-1", Type: event.OrderRetiredEventType, SchemaVersion: event.OrderRetiredSchemaVersion, Payload: payload}, 3)
	log.Entries = append(log.Entries, journal.Entry{Kind: journal.KindInput, Envelope: retired})
	for i, e := range after(retired) {
		seq := uint64(4 + i)
		if e.Kind == journal.KindDecision {
			seq = 1
		}
		e.Envelope = stamp(e.Envelope, seq)
		log.Entries = append(log.Entries, e)
	}
	written := rewriteLog(t, filepath.Base(path), log, log.Header, nil, nil)
	raw, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return recoverFile(t, path)
}

// retirementMark is a refusal mark of retired at version, its input ID under idKey.
func retirementMark(t *testing.T, retired event.Envelope, version uint32, idKey string) event.Envelope {
	t.Helper()
	p := map[string]string{idKey: retired.ID, "input_type": retired.Type, "reason": "synthetic refusal"}
	prefix := "input-refused:"
	if version == event.InputProcessingFailedVersion {
		p["outcome"], prefix = event.OutcomeProcessingFailed, "input-processing-failed:"
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return event.Envelope{ID: prefix + retired.ID, Type: event.InputRefusedEventType, SchemaVersion: version, CausationID: retired.ID, Payload: raw}
}

// markAsInputShapes are the B-ret shapes whose mark is recorded as an input.
func markAsInputShapes(t *testing.T) map[string]func(event.Envelope) []journal.Entry {
	asInput := func(version uint32, idKey string) func(event.Envelope) []journal.Entry {
		return func(retired event.Envelope) []journal.Entry {
			return []journal.Entry{{Kind: journal.KindInput, Envelope: retirementMark(t, retired, version, idKey)}}
		}
	}
	return map[string]func(event.Envelope) []journal.Entry{
		"mark names the retirement": asInput(event.InputRefusedSchemaVersion, "input_id"),
		"Input_ID cased":            asInput(event.InputRefusedSchemaVersion, "Input_ID"),
		"processing-failure mark":   asInput(event.InputProcessingFailedVersion, "input_id"),
	}
}

// startsNothing wants the start refused naming the mark, no -log file and
// no -out journal created, and the previous log's bytes unchanged.
func startsNothing(t *testing.T, opts options, path string, held []byte, want ...string) {
	t.Helper()
	refuse(t, "start", opts, "inspect invalid mark input-refused:retired:joint-sale-1")
	// An accepted start serves until cancelled, so bound the second run too.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err := run(ctx, opts, io.Discard)
	if ctx.Err() != nil {
		t.Fatalf("run() = %v: the start was not refused within 30s", err)
	}
	for _, w := range want {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Errorf("run() = %v, want it to say %q", err, w)
		}
	}
	if _, statErr := os.Stat(opts.outPath); !os.IsNotExist(statErr) {
		t.Errorf("the refused start created its -out journal (%v)", statErr)
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, held) {
		t.Error("the refused start changed the previous log's bytes")
	}
}

// TestApprovalStartRefusesAMarkRecordedAsAnInput: a fresh run approved from
// a B-ret log holding a mark recorded as an input is refused, through the
// full run for one shape and through checkApproval for each, naming the mark
// as invalid, never quarantining the log (docs/manual/restart.md, "A refusal
// mark recorded as an input"). The approval is hand-written with the log's
// true final hash, so only the mark can refuse it.
func TestApprovalStartRefusesAMarkRecordedAsAnInput(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	if err != nil {
		t.Fatal(err)
	}
	for name, after := range markAsInputShapes(t) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "run-1.log")
			recovered := bRetLog(t, path, comp, after)
			opts := boostOptions(t, dir)
			opts.approvalPath = writeApproval(t, dir, "run-1.log", recovered.FinalRecordHash, false)
			mark := "inspect invalid mark " + recovered.Entries[len(recovered.Entries)-1].Envelope.ID
			if _, err := checkApproval(opts, comp, dir, "run-1.log"); err == nil || !strings.Contains(err.Error(), mark) || !strings.Contains(err.Error(), "Do not quarantine the log") {
				t.Errorf("checkApproval = %v, want %q", err, mark)
			}
			if name == "mark names the retirement" {
				held, _ := os.ReadFile(path)
				startsNothing(t, opts, path, held, "-approval refuses run-1.log", "Do not quarantine the log")
			}
		})
	}
}

// TestApprovalStartRefusesAnOlderLogWithAMarkRecordedAsAnInput: the approval
// names a cut-short latest log (its configuration only), whose state is read
// from the older B-ret log behind it, and that log's mark recorded as an
// input refuses the start (docs/manual/restart.md, "A refusal mark recorded
// as an input"). The logs are ordered by modification time, as the engine
// lists them.
func TestApprovalStartRefusesAnOlderLogWithAMarkRecordedAsAnInput(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	older := filepath.Join(dir, "run-1.log")
	recovered := bRetLog(t, older, comp, markAsInputShapes(t)["mark names the retirement"])
	before := time.Now().Add(-time.Hour)
	if err := os.Chtimes(older, before, before); err != nil {
		t.Fatal(err)
	}
	latest := filepath.Join(dir, "run-2.log")
	file, err := os.OpenFile(latest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cut, err := journal.CreateLog(file, logHeader(comp))
	if err != nil {
		t.Fatal(err)
	}
	// A later start's configuration, so the cut-short log is no copy of run-1.log.
	later, err := compose(boostConfigPath, "test-build", boostSession(2))
	if err != nil {
		t.Fatal(err)
	}
	if err := cut.Append([]journal.Entry{{Kind: journal.KindInput, Envelope: later.configEnvelope}}); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	cutShort := recoverFile(t, latest)
	opts := boostOptions(t, dir)
	opts.approvalPath = writeApproval(t, dir, "run-2.log", cutShort.FinalRecordHash, false)
	if _, err := checkApproval(opts, comp, dir, "run-2.log"); err == nil || !strings.Contains(err.Error(), "-approval refuses run-1.log") ||
		!strings.Contains(err.Error(), "inspect invalid mark "+recovered.Entries[len(recovered.Entries)-1].Envelope.ID) {
		t.Errorf("checkApproval = %v, want the older run-1.log refused for its mark", err)
	}
	held, _ := os.ReadFile(older)
	startsNothing(t, opts, older, held, "-approval refuses run-1.log")
}

// TestResumeRefusesAMarkRecordedAsAnInput: resuming a crashed B-ret log
// (no stop mark) holding a mark recorded as an input is refused, through the
// full run for one shape and through checkResumable for each, naming the
// mark as invalid; the log's bytes are unchanged and no -out journal is
// created (docs/manual/restart.md, "A refusal mark recorded as an input").
// The instance lock is expected.
func TestResumeRefusesAMarkRecordedAsAnInput(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	if err != nil {
		t.Fatal(err)
	}
	for name, after := range markAsInputShapes(t) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "run-1.log")
			recovered := bRetLog(t, path, comp, after)
			mark := "inspect invalid mark " + recovered.Entries[len(recovered.Entries)-1].Envelope.ID
			if err := checkResumable(recovered, logHeader(comp), comp.configEnvelope); err == nil || !strings.Contains(err.Error(), mark) {
				t.Errorf("checkResumable = %v, want %q", err, mark)
			}
			if name == "mark names the retirement" {
				opts := boostOptions(t, dir)
				opts.resumePath, opts.logPath = path, filepath.Join(dir, "fresh.log")
				held, _ := os.ReadFile(path)
				startsNothing(t, opts, path, held, "Do not quarantine the log")
			}
		})
	}
}

// TestAPlacedRetirementMarkStopsNeitherStart is the guard: a valid mark of
// the retirement placed among its own input's decisions is no mark recorded
// as an input and stops neither start on these grounds; it refuses the
// retirement, so the sale stays attempted, and an approval stating it not
// attempted is still refused (ADR 0019, amended 2026-10-15).
func TestAPlacedRetirementMarkStopsNeitherStart(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "run-1.log")
	recovered := bRetLog(t, path, comp, func(retired event.Envelope) []journal.Entry {
		return []journal.Entry{{Kind: journal.KindDecision, Envelope: retirementMark(t, retired, event.InputRefusedSchemaVersion, "input_id")}}
	})
	if err := refusalStop(recovered.Entries); err != nil {
		t.Errorf("refusalStop = %v, want a placed mark to pass", err)
	}
	if err := checkResumable(recovered, logHeader(comp), comp.configEnvelope); err != nil {
		t.Errorf("checkResumable = %v, want a placed mark to leave the log resumable", err)
	}
	approval := func(dir, hash string, attempted bool, retired int) string {
		raw, err := json.Marshal(event.OperatorRunApprovedPayload{
			AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: hash,
			ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
			Boost:           event.BoostStateInForce{Latched: new(false)},
			IncidentInForce: &event.IncidentInForce{IncidentID: "engine-state:joint:1", State: event.EngineStateHalted, SaleAttempted: new(attempted), SaleRetiredAttempts: retired},
		})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "approval.json")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	opts := boostOptions(t, dir)
	// The same retired count as the control below, so only the placed mark
	// keeps the sale attempted.
	opts.approvalPath = approval(dir, recovered.FinalRecordHash, false, 1)
	if _, err := checkApproval(opts, comp, dir, "run-1.log"); err == nil || !strings.Contains(err.Error(), "records an attempt of incident") {
		t.Errorf("checkApproval of the sale stated not attempted = %v, want it refused for the recorded attempt", err)
	}
	// The control: with no mark, the retirement of the released, never-sent
	// sale counts and frees it, so the approval stating it not attempted passes.
	plain := t.TempDir()
	unmarked := bRetLog(t, filepath.Join(plain, "run-1.log"), comp, func(event.Envelope) []journal.Entry { return nil })
	control := boostOptions(t, plain)
	control.approvalPath = approval(plain, unmarked.FinalRecordHash, false, 1)
	if _, err := checkApproval(control, comp, plain, "run-1.log"); err != nil {
		t.Errorf("checkApproval of the unmarked log's sale stated not attempted = %v, want the retirement to free it", err)
	}
	opts.approvalPath = approval(dir, recovered.FinalRecordHash, true, 0)
	if _, err := checkApproval(opts, comp, dir, "run-1.log"); err != nil {
		t.Errorf("checkApproval of the sale stated attempted = %v, want it to pass", err)
	}
}
