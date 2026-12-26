package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

const processingFailedHash = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// processingFailedReason is why the run of failsAfterCounting failed.
const processingFailedReason = "the buys could not be planned"

// failedRecord is the engine's record that it counted the input id of type
// inputType and then failed.
func failedRecord(t *testing.T, id, inputType string) event.Envelope {
	t.Helper()
	payload, err := json.Marshal(event.InputProcessingFailedPayload{InputID: id, InputType: inputType, Outcome: event.OutcomeProcessingFailed, Reason: processingFailedReason})
	if err != nil {
		t.Fatal(err)
	}
	e := stubEnvelope("input-processing-failed:" + id)
	e.Type, e.SchemaVersion, e.CausationID = event.InputRefusedEventType, event.InputProcessingFailedVersion, id
	e.Payload, e.PayloadHash = payload, event.HashPayload(payload)
	return e
}

// failsAfterCounting is a handler that counts the input named by fails and
// then fails, recording it as targetweight's Handler.Apply does, counts the
// inputs it is given in applied, and passes over every other.
func failsAfterCounting(t *testing.T, applied *int, fails func(event.Envelope) bool) replay.Handler {
	t.Helper()
	return replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		*applied++
		if !fails(in) {
			return nil, nil
		}
		return []event.Envelope{failedRecord(t, in.ID, event.FillEventType)},
			&event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New(processingFailedReason)}
	})
}

// TestAProcessingFailureStopsTheRun: the books hold a report and not what
// should follow from it, so the run stops for a person once the adapter has
// its answer, and applies nothing more (ADR 0027, note of 2026-12-17), whether
// or not the decision was abandoned meanwhile. Its log keeps the record.
func TestAProcessingFailureStopsTheRun(t *testing.T) {
	for name, abandoned := range map[string]bool{"answered": false, "abandoned meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			applied := 0
			handler := failsAfterCounting(t, &applied, func(in event.Envelope) bool {
				if in.ID == "adapter:1" && abandoned {
					cancel()
				}
				return in.ID == "adapter:1"
			})
			path := filepath.Join(t.TempDir(), "run-1.log")
			engine, recorder, err := durableWiring(t, path, processingFailedHash, handler, nil)
			if err != nil {
				t.Fatal(err)
			}
			var stopped error
			guard := &wireGuard{stop: func(cause error) { stopped = cause }, stopGrace: time.Hour}
			decide := newDecider(guard, engine, recorder, "test", processingFailedHash, nil)
			var failed *event.ProcessingFailedError
			if _, err := decide(ctx, adapterInput(t, "adapter:1", 1, processingFailedHash)); !errors.As(err, &failed) || !strings.Contains(err.Error(), processingFailedReason) {
				t.Fatalf("answered %v, want the failure", err)
			}
			if stopped != nil {
				t.Errorf("the run was stopped with %v before the answer was written", stopped)
			}
			guard.afterReply(nil)
			if !errors.As(stopped, &failed) || !errors.As(guard.failure(), &failed) {
				t.Errorf("the run was stopped with %v (failure %v), want the processing failure", stopped, guard.failure())
			}
			if _, err := decide(context.Background(), adapterInput(t, "adapter:2", 2, processingFailedHash)); err == nil || applied != 1 {
				t.Errorf("the next input: err = %v, %d inputs applied; want it refused unapplied", err, applied)
			}
			if entries := recoverFile(t, path).Entries; len(entries) != 2 || entries[1].Envelope.SchemaVersion != event.InputProcessingFailedVersion {
				t.Errorf("the log holds %+v, want the input and the record of its failure", entries)
			}
		})
	}
}

// TestAPlainRefusalDoesNotStopTheRun: the books are as they were, so the
// engine goes on, as it did before the two outcomes were told apart.
func TestAPlainRefusalDoesNotStopTheRun(t *testing.T) {
	guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		if in.ID == "adapter:1" {
			return nil, errors.New("refused")
		}
		return nil, nil
	}))
	decide := newDecider(guard, engine, recorder, "test", processingFailedHash, nil)
	if _, err := decide(context.Background(), adapterInput(t, "adapter:1", 1, processingFailedHash)); err == nil {
		t.Fatal("setup: the input was read")
	}
	if _, err := decide(context.Background(), adapterInput(t, "adapter:2", 2, processingFailedHash)); err != nil || guard.failure() != nil {
		t.Errorf("the next input: %v (failure %v), want it read", err, guard.failure())
	}
}

// TestAProcessingFailureOnAnOperatorRecordStopsTheRun: a record of the
// owner's the run counted and then failed on is delivered, never again, and
// the adapter's input behind it is not applied. The refusal states the last
// sequence recorded, the record's.
func TestAProcessingFailureOnAnOperatorRecordStopsTheRun(t *testing.T) {
	applied := 0
	handler := failsAfterCounting(t, &applied, func(in event.Envelope) bool { return in.Source == "operator" })
	path := filepath.Join(t.TempDir(), "run-1.log")
	engine, recorder, err := durableWiring(t, path, processingFailedHash, handler, nil)
	if err != nil {
		t.Fatal(err)
	}
	inbox := directInbox(t, recorder, processingFailedHash)
	guard := &wireGuard{}
	decide := newDecider(guard, engine, recorder, "test", processingFailedHash, inbox)
	if _, err := decide(context.Background(), adapterInput(t, "adapter:1", 1, processingFailedHash)); err != nil {
		t.Fatal(err)
	}
	writeOperatorRecord(t, inbox.dir, time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC))
	_, err = decide(context.Background(), adapterInput(t, "adapter:2", 2, processingFailedHash))
	var failed *event.ProcessingFailedError
	if !errors.As(err, &failed) || !errors.As(guard.failure(), &failed) || applied != 2 {
		t.Fatalf("err = %v, failure %v, %d inputs applied; want the run stopped with adapter:2 unapplied", err, guard.failure(), applied)
	}
	if !strings.Contains(err.Error(), "adapter:2 was not recorded") {
		t.Errorf("the answer %q does not say adapter:2 was not recorded", err)
	}
	if records, err := inbox.pending(); err != nil || len(records) != 0 {
		t.Errorf("still pending %+v, %v; want the record delivered", records, err)
	}
	if entries := recoverFile(t, path).Entries; len(entries) != 3 {
		t.Errorf("the log holds %d records, want the two inputs and the failure", len(entries))
	}
}

// refusedObservationLog records a snapshot and its refused reconciliation,
// or a refused broker snapshot, through the normal adapter connection.
func refusedObservationLog(t *testing.T, kind string, payload json.RawMessage) options {
	t.Helper()
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	at := boostSession(0)
	version := event.BrokerSnapshotSchemaVersion
	if kind == event.ReconciliationEventType {
		version = event.ReconciliationSchemaVersion
		feed.send(event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, "a:account.snapshot", at,
			event.AccountPositionsSnapshotPayload{AccountID: feed.account, AsOf: at, NetLiquidation: 1000, Currency: "USD"})
	}
	if err := feed.trySend(kind, version, "a:"+kind, at, payload); err == nil {
		t.Fatal("observation accepted")
	}
	_ = feed.client.Close()
	var failed *event.ProcessingFailedError
	if err := stop(); !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("want the refusal to stop the run, got %v", err)
	}
	return opts
}

// A marked observation stops every later start, even with a checked book
// or a cut-short start in between (docs/manual/restart.md).
func TestMarkedObservationBlocksResumeAndFreshRun(t *testing.T) {
	for _, kind := range []string{event.BrokerSnapshotEventType, event.ReconciliationEventType} {
		first := refusedObservationLog(t, kind, json.RawMessage(`{}`))
		log := recoverFile(t, first.logPath)
		for name, version := range map[string]uint32{
			"refused": event.InputRefusedSchemaVersion,
			"failed":  event.InputProcessingFailedVersion,
			"damaged": 99,
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				path := rewriteLog(t, "first.log", log, log.Header, nil, func(g []journal.Entry) {
					if g[0].Envelope.Type != kind {
						return
					}
					mark := &g[1].Envelope
					mark.SchemaVersion = version
					if version == event.InputProcessingFailedVersion {
						failed := failedRecord(t, g[0].Envelope.ID, kind)
						mark.Payload, mark.PayloadHash = failed.Payload, failed.PayloadHash
					}
				})
				dir := filepath.Dir(path)
				next := boostOptions(t, dir)
				next.resumePath = path
				refuse(t, "resume", next, "Do not quarantine")

				next.resumePath, next.asOf = "", boostSession(4).Format(time.RFC3339)
				next.approvalPath = writeApproval(t, dir, filepath.Base(path), recoverFile(t, path).FinalRecordHash, false)
				refuse(t, "fresh run", next, "Do not quarantine")
				approval, err := readApproval(next.approvalPath)
				if err != nil {
					t.Fatal(err)
				}
				approval.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 1000, Currency: "USD"}
				next.approvalPath = writeJSON(t, "approval.json", approval)
				refuse(t, "stated book", next, "Do not quarantine")

				cut := configurationOnlyLog(t, dir, "cut.log", laterAsOf, time.Now().Add(time.Hour))
				approval.PreviousLog, approval.PreviousLogFinalHash = filepath.Base(cut), recoverFile(t, cut).FinalRecordHash
				next.approvalPath = writeJSON(t, "approval.json", approval)
				refuse(t, "cut-short start", next, "Do not quarantine")
			})
		}
	}
}

// A mark can name an observation outside its group. Neither start may
// pass it over or create a new log (docs/manual/restart.md).
func TestMisplacedObservationMarkBlocksBothStarts(t *testing.T) {
	for _, kind := range []string{event.BrokerSnapshotEventType, event.ReconciliationEventType} {
		first := refusedObservationLog(t, kind, json.RawMessage(`{}`))
		log := recoverFile(t, first.logPath)
		last := len(log.Entries) - 1
		mark := log.Entries[last]
		bar := boostBarEnvelope(t, 0, log.Entries[last-1].Envelope.Sequence+1, log.Header.StrategyVersion, log.Header.ConfigurationHash)
		log.Entries[last] = journal.Entry{Kind: journal.KindInput, Envelope: bar}
		log.Entries = append(log.Entries, mark)
		for _, mode := range []string{"resume", "approval", "damaged type", "damaged ID"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				path := rewriteLog(t, "first.log", log, log.Header, nil, func(g []journal.Entry) {
					if g[0].Envelope.ID != bar.ID {
						return
					}
					m := &g[1].Envelope
					switch mode {
					case "damaged type":
						m.Payload = json.RawMessage(`{"input_id":"a:` + kind + `"}`)
					case "damaged ID":
						m.Payload = json.RawMessage(`{"input_type":"` + kind + `"}`)
					}
					m.PayloadHash = event.HashPayload(m.Payload)
				})
				dir := filepath.Dir(path)
				next := boostOptions(t, dir)
				if mode == "resume" {
					next.resumePath = path
				} else {
					next.asOf = boostSession(4).Format(time.RFC3339)
					next.approvalPath = writeApproval(t, dir, filepath.Base(path), recoverFile(t, path).FinalRecordHash, false)
				}
				refuse(t, mode, next, "the run stopped for a person")
			})
		}
	}
}

// A mark must stand on its own group, even before another input with
// the ID it names arrives (docs/manual/restart.md).
func TestInvalidRefusalStopsResumeAndApproval(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	if err != nil {
		t.Fatal(err)
	}
	input := func(id, kind string) journal.Entry {
		e := comp.configEnvelope
		e.ID, e.Type, e.Payload = id, kind, json.RawMessage(`{}`)
		e.PayloadHash = event.HashPayload(e.Payload)
		return journal.Entry{Kind: journal.KindInput, Envelope: e}
	}
	fill := input("fill", event.FillEventType)
	mark := func(raw, cause string, version uint32) journal.Entry {
		m := input("mark", event.InputRefusedEventType)
		m.Kind = journal.KindDecision
		m.Envelope.SchemaVersion, m.Envelope.CausationID = version, cause
		m.Envelope.Payload = json.RawMessage(raw)
		m.Envelope.PayloadHash = event.HashPayload(m.Envelope.Payload)
		return m
	}
	const good = `{"input_id":"fill","input_type":"execution.fill","reason":"bad"}`
	var checkStopsFor func(t *testing.T, valid, repeat bool, path, want string)
	writeLog := func(t *testing.T, entries ...journal.Entry) string {
		t.Helper()
		log := journal.Recovery{Header: logHeader(comp), Entries: append([]journal.Entry{{Kind: journal.KindInput, Envelope: comp.configEnvelope}}, entries...)}
		for i := range log.Entries {
			log.Entries[i].Envelope.Sequence = uint64(i + 1)
		}
		return rewriteLog(t, "first.log", log, log.Header, nil, nil)
	}
	checkStarts := func(t *testing.T, valid, repeat bool, path string) {
		t.Helper()
		checkStopsFor(t, valid, repeat, path, "inspect invalid mark")
	}
	// repeat is whether the log states a key twice: the shared reader then
	// refuses it before either start reads it, and every start stops for a
	// person naming the key and its line, never quarantining the log
	// (ADR 0027, "How it is read"; docs/runbooks/durable-log.md, "A log that
	// repeats a key").
	checkStopsFor = func(t *testing.T, valid, repeat bool, path, want string) {
		t.Helper()
		var repeated *journal.RepeatedKeyError
		_, err := recoverLogFile(path)
		switch found := errors.As(err, &repeated); {
		case found && !repeat:
			t.Errorf("an unexpected repeat refused: %v", err)
			return
		case !found && repeat:
			t.Errorf("recoverLogFile = %v, want a repeated-key refusal", err)
			return
		case found:
			_, _, err := readLogs(options{logPath: filepath.Join(filepath.Dir(path), "next.log")})
			var stop *journal.RepeatedKeyError
			if !errors.As(err, &stop) || stop.Key != repeated.Key || stop.Line != repeated.Line ||
				!strings.Contains(err.Error(), "stop for a person") || strings.Contains(err.Error(), filepath.Join(filepath.Dir(path), quarantineFolder)) {
				t.Errorf("readLogs = %v, want the stop for a person naming %q at line %d, not quarantined", err, repeated.Key, repeated.Line)
			}
			return
		}
		recovered := recoverFile(t, path)
		dir := filepath.Dir(path)
		opts := boostOptions(t, dir)
		opts.approvalPath = writeApproval(t, dir, filepath.Base(path), recovered.FinalRecordHash, false)
		_, approvalErr := checkApproval(opts, comp, dir, filepath.Base(path))
		for start, err := range map[string]error{"approval": approvalErr, "resume": checkResumable(recovered, logHeader(comp), comp.configEnvelope)} {
			if valid {
				if err != nil {
					t.Errorf("%s: %v", start, err)
				}
				continue
			}
			const advice = "Do not start on this log. Do not quarantine the log. See docs/manual/restart.md"
			if err == nil || !strings.Contains(err.Error(), "stopped for a person") || !strings.Contains(err.Error(), want) ||
				!strings.Contains(err.Error(), advice) || strings.Contains(err.Error(), "durable-log.md") ||
				strings.Contains(err.Error(), "engine.md") {
				t.Errorf("%s: got %v, want a stop for a person without quarantine", start, err)
			}
		}
	}
	check := func(t *testing.T, valid, repeat bool, entries ...journal.Entry) {
		t.Helper()
		checkStarts(t, valid, repeat, writeLog(t, entries...))
	}
	t.Run("ordinary refusal", func(t *testing.T) { check(t, true, false, fill, mark(good, "fill", 1)) })
	for _, test := range []struct{ name, cause, field, extra string }{
		{"matching causation last", "fill", `"causation_id":"fill"`, `"causation_id":"obs"`},
		{"matching causation first", "obs", `"causation_id":"obs"`, `"causation_id":"fill"`},
		{"same ID twice", "fill", `"id":"mark"`, `"id":"mark"`},
	} {
		t.Run("duplicate envelope/"+test.name, func(t *testing.T) {
			// Hash the last value, as the decoder would read it (ADR 0017).
			path := writeLog(t, input("obs", event.BrokerSnapshotEventType), fill, mark(good, test.cause, 1))
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(string(raw), test.field, test.extra+","+test.field, 1)
			if changed == string(raw) {
				t.Fatal("refusal envelope field missing")
			}
			if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
				t.Fatal(err)
			}
			checkStopsFor(t, false, true, path, "") // a repeat is checked by key and line, not by want
		})
	}
	// Every line is one JSON object stating each key once, at every level
	// the scan reads, envelope included (docs/manual/restart.md).
	notAMark := mark(good, "fill", 1)
	notAMark.Envelope.Type = event.OrderRefusedEventType
	replace := func(old, with string) func(string) string {
		return func(line string) string { return strings.Replace(line, old, with, 1) }
	}
	for _, test := range []struct {
		name, line string // line: a text only the line to change holds
		m          journal.Entry
		edit       func(string) string
	}{
		{"type repeated, refusal first", `"id":"mark"`, notAMark, replace(`"type":"risk.order.refused"`, `"type":"strategy.input.refused","type":"risk.order.refused"`)},
		{"type repeated, refusal last", `"id":"mark"`, mark(good, "fill", 1), replace(`"type":"strategy.input.refused"`, `"type":"risk.order.refused","type":"strategy.input.refused"`)},
		{"second envelope after", `"id":"mark"`, mark(good, "fill", 1), func(line string) string {
			line = strings.Replace(line, `"causation_id":"fill"`, `"causation_id":"obs","causation_id":"fill"`, 1)
			return strings.Replace(line, `,"record_hash":`, `,"envelope":{},"record_hash":`, 1)
		}},
		{"second envelope before", `"id":"mark"`, mark(good, "fill", 1), replace(`"envelope":{`, `"envelope":{},"envelope":{`)},
		{"second record after", `"id":"mark"`, mark(good, "fill", 1), func(line string) string {
			line = strings.Replace(line, `"causation_id":"fill"`, `"causation_id":"obs","causation_id":"fill"`, 1)
			return strings.TrimSuffix(line, "}\n") + `,"record":{"envelope":{}}}` + "\n"
		}},
		{"second record before", `"id":"mark"`, mark(good, "fill", 1), replace(`{"record":{`, `{"record":{"envelope":{}},"record":{`)},
		{"repeated field on a fill", `"id":"fill"`, mark(good, "fill", 1), replace(`"id":"fill"`, `"id":"fill","id":"fill"`)},
		{"repeated commit field", `{"commit":{"sequence":3,`, mark(good, "fill", 1), replace(`{"commit":{`, `{"commit":{"sequence":3,`)},
	} {
		t.Run("repeated key/"+test.name, func(t *testing.T) {
			path := writeLog(t, fill, test.m)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.SplitAfter(string(raw), "\n")
			changed := 0
			for i, line := range lines {
				if strings.Contains(line, test.line) {
					lines[i], changed = test.edit(line), changed+1
				}
			}
			if changed != 1 || strings.Join(lines, "") == string(raw) {
				t.Fatalf("%d lines changed", changed)
			}
			if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
				t.Fatal(err)
			}
			checkStopsFor(t, false, true, path, "") // a repeat is checked by key and line, not by want
		})
	}
	t.Run("a second value after the line's object", func(t *testing.T) {
		for _, extra := range []string{`{"record":{}}`, ` x`} {
			path := writeLog(t, fill, mark(good, "fill", 1))
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			at := bytes.Index(raw, []byte(`"id":"mark"`))
			end := at + bytes.IndexByte(raw[at:], '\n')
			changed := string(raw[:end]) + extra + string(raw[end:])
			if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := journal.RecoverLog(file); err == nil || !strings.Contains(err.Error(), "trailing data") {
				t.Errorf("%q: got %v, want the line refused", extra, err)
			}
			_ = file.Close()
		}
	})
	for name, m := range map[string]journal.Entry{
		"missing causation": mark(good, "", 1),
		"missing ID":        mark(`{"input_type":"execution.fill","reason":"bad"}`, "fill", 1),
		"unreadable ID":     mark(`{"input_id":[],"input_type":"execution.fill","reason":"bad"}`, "fill", 1),
		"unreadable type":   mark(`{"input_id":"fill","input_type":{},"reason":"bad"}`, "fill", 1),
		"other ID":          mark(strings.Replace(good, `"fill"`, `"unknown"`, 1), "fill", 1),
		"extra field":       mark(`{"extra":1,`+good[1:], "fill", 1),
		"wrong case":        mark(strings.Replace(good, "input_id", "INPUT_ID", 1), "fill", 1),
		"missing reason":    mark(`{"input_id":"fill","input_type":"execution.fill"}`, "fill", 1),
		"duplicate reason":  mark(`{"reason":"again",`+good[1:], "fill", 1),
		"unknown version":   mark(good, "fill", 99),
		"wrong outcome":     mark(`{"outcome":"wrong",`+good[1:], "fill", 2),
		"duplicate outcome": mark(`{"outcome":"wrong","outcome":"processing_failed",`+good[1:], "fill", 2),
	} {
		// Each case named "duplicate" states a key twice in the mark.
		t.Run(name, func(t *testing.T) { check(t, false, strings.HasPrefix(name, "duplicate"), fill, m) })
	}
	for _, kind := range []string{event.BrokerSnapshotEventType, event.ReconciliationEventType} {
		obs := input("obs", kind)
		idOnly := mark(`{"input_id":"obs"}`, "fill", 1)
		standalone := idOnly
		standalone.Kind = journal.KindInput
		standalone.Envelope.CausationID = ""
		shared := input("obs", event.FillEventType)
		sameID := mark(`{"input_id":"obs"}`, "obs", 1)
		for name, entries := range map[string][]journal.Entry{
			"standalone":                 {obs, standalone},
			"mark first":                 {fill, idOnly, obs},
			"observation first":          {obs, fill, idOnly},
			"shared ID first":            {shared, sameID, obs},
			"shared ID last":             {obs, shared, sameID},
			"wrong causation":            {obs, fill, mark(good, "obs", 1)},
			"wrong causation without ID": {obs, fill, mark(`{"input_type":"execution.fill"}`, "obs", 1)},
			"duplicate ID first":         {obs, fill, mark(`{"input_id":"obs",`+good[1:], "fill", 1)},
			"duplicate ID last":          {obs, fill, mark(good[:len(good)-1]+`,"input_id":"obs"}`, "fill", 1)},
			"duplicate type first":       {obs, fill, mark(`{"input_type":"`+kind+`",`+good[1:], "fill", 1)},
			"duplicate type last":        {obs, fill, mark(good[:len(good)-1]+`,"input_type":"`+kind+`"}`, "fill", 1)},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) { check(t, false, strings.HasPrefix(name, "duplicate"), entries...) })
		}
	}
}

// A single input is normally a configuration. A refusal in its place
// must stop the start before it can be mistaken for a cut-short run.
func TestStandaloneRefusalCannotBeSkippedAsACutShortStart(t *testing.T) {
	comp, err := compose(boostConfigPath, "test-build", boostSession(0))
	if err != nil {
		t.Fatal(err)
	}
	m := comp.configEnvelope
	m.ID, m.Type, m.SchemaVersion = "mark", event.InputRefusedEventType, event.InputRefusedSchemaVersion
	m.Payload = json.RawMessage(`{"input_id":"obs"}`)
	m.PayloadHash = event.HashPayload(m.Payload)
	log := journal.Recovery{Header: logHeader(comp), Entries: []journal.Entry{{Kind: journal.KindInput, Envelope: m}}}
	path := rewriteLog(t, "latest.log", log, log.Header, nil, nil)
	recovered := recoverFile(t, path)
	dir := filepath.Dir(path)
	previous := filepath.Join(dir, "previous.log")
	craftedLog(t, previous, comp)
	before := time.Now().Add(-time.Hour)
	if err := os.Chtimes(previous, before, before); err != nil {
		t.Fatal(err)
	}
	opts := boostOptions(t, dir)
	opts.approvalPath = writeApproval(t, dir, filepath.Base(path), recovered.FinalRecordHash, false)
	_, approvalErr := checkApproval(opts, comp, dir, filepath.Base(path))
	opts.resumePath, opts.approvalPath = path, ""
	refuse(t, "resume before checking for a pending approval", opts, "Do not quarantine the log. See docs/manual/restart.md")
	for start, err := range map[string]error{"approval": approvalErr, "resume": checkResumable(recovered, log.Header, comp.configEnvelope)} {
		if err == nil || !strings.Contains(err.Error(), "Do not quarantine the log. See docs/manual/restart.md") {
			t.Errorf("%s: got %v, want the mark to stop the start", start, err)
		}
	}
}

func TestDamagedObservationMarkBlocksResumeBeforeCreatingALog(t *testing.T) {
	for _, kind := range []string{event.BrokerSnapshotEventType, event.ReconciliationEventType} {
		opts := refusedObservationLog(t, kind, json.RawMessage(`{}`))
		log := recoverFile(t, opts.logPath)
		for name, damage := range map[string]func(*event.Envelope){
			"version": func(m *event.Envelope) { m.SchemaVersion = 99 },
			"payload": func(m *event.Envelope) { m.Payload = json.RawMessage(`[]`) },
			"id": func(m *event.Envelope) {
				m.Payload = json.RawMessage(strings.Replace(string(m.Payload), "a:"+kind, "other", 1))
			},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				resume := opts
				resume.resumePath = rewriteLog(t, "run.log", log, log.Header, nil, func(g []journal.Entry) {
					if g[0].Envelope.Type == kind {
						m := &g[1].Envelope
						damage(m)
						m.PayloadHash = event.HashPayload(m.Payload)
					}
				})
				resume.logPath = filepath.Join(filepath.Dir(resume.resumePath), "second.log")
				resume.outPath = filepath.Join(t.TempDir(), "second.jsonl")
				refuse(t, "damaged observation mark", resume, "-resume refuses this log")
			})
		}
	}
}

// TestALogHoldingAProcessingFailureIsNotResumed: resuming would serve again
// from books the failure left unfinished, so the start is refused before a new
// log is made, and the way on is a fresh run (ADR 0027, note of 2026-12-17).
func TestALogHoldingAProcessingFailureIsNotResumed(t *testing.T) {
	opts, _ := refusedFillLog(t)
	recovery := recoverFile(t, opts.logPath)
	failed := rewriteLog(t, "failed.log", recovery, recovery.Header, nil, func(g []journal.Entry) {
		for i, e := range g {
			if e.Envelope.Type != event.InputRefusedEventType {
				continue
			}
			made := failedRecord(t, g[0].Envelope.ID, g[0].Envelope.Type)
			g[i].Envelope.ID, g[i].Envelope.SchemaVersion = made.ID, made.SchemaVersion
			g[i].Envelope.Payload, g[i].Envelope.PayloadHash = made.Payload, made.PayloadHash
		}
	})
	if err := os.WriteFile(opts.logPath, readFile(t, failed), 0o600); err != nil {
		t.Fatal(err)
	}
	second := opts
	second.resumePath, second.logPath = opts.logPath, filepath.Join(filepath.Dir(opts.logPath), "second.log")
	second.outPath = filepath.Join(t.TempDir(), "second.jsonl")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := run(ctx, second, &strings.Builder{})
	if !errors.Is(err, journal.ErrProcessingFailed) || !strings.Contains(err.Error(), "-resume") || !strings.Contains(err.Error(), processingFailedReason) {
		t.Errorf("resumed: %v, want it refused for the processing failure", err)
	}
	if _, err := os.Stat(second.logPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused start's log: %v, want none", err)
	}
}

// TestAPlainRefusalReplaysUnchangedFromTheRulesBefore: a log of 1.43.0
// holding a refused report replays here with no difference, so its refusal
// is the same record; the declarations for this rules version cover nothing
// in it (docs/manual/shadow-replay.md, "Declaring an expected difference").
func TestAPlainRefusalReplaysUnchangedFromTheRulesBefore(t *testing.T) {
	opts, _ := refusedFillLog(t)
	recovery := recoverFile(t, opts.logPath)
	before := rewriteLog(t, "before.log", recovery, underRules(t, recovery.Header, "1.43.0"), nil, nil)
	report, err := shadowReplayOf(t, "-repo", filepath.Join("..", ".."), before)
	if err != nil || strings.Contains(report, "undeclared difference") || !strings.Contains(report, "PASS") {
		t.Errorf("undeclared: %v\n%s", err, report)
	}
	report, err = shadowReplayOf(t, "-repo", filepath.Join("..", ".."), "-expected", filepath.Join("testdata", "shadow-replay-declared", "1.44.0.json"), before)
	if err != nil || !strings.Contains(report, "declared but not seen") {
		t.Errorf("with the declarations: %v\n%s", err, report)
	}
}

// TestALogWithAReportMarkedTwiceIsNotResumed: a run records at most one mark
// per input, so a report that carries both a refusal and a processing failure
// leaves unknown whether the engine counted it; the start is refused as for a
// failure alone (fail closed, AGENTS.md; ADR 0027, note of 2026-12-17).
func TestALogWithAReportMarkedTwiceIsNotResumed(t *testing.T) {
	opts, _ := refusedFillLog(t)
	recovery := recoverFile(t, opts.logPath)
	path := filepath.Join(t.TempDir(), "twice.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := journal.CreateLog(file, recovery.Header)
	if err != nil {
		t.Fatal(err)
	}
	var groups [][]journal.Entry
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], e)
	}
	marked := false
	for _, g := range groups {
		for _, e := range g {
			if e.Envelope.Type == event.InputRefusedEventType && !marked {
				marked = true
				g = append(g, journal.Entry{Kind: journal.KindDecision, Envelope: failedRecord(t, g[0].Envelope.ID, g[0].Envelope.Type)})
				break
			}
		}
		if err := writer.Append(g); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if !marked {
		t.Fatal("the log holds no refused report to mark twice")
	}
	if err := os.WriteFile(opts.logPath, readFile(t, path), 0o600); err != nil {
		t.Fatal(err)
	}
	second := opts
	second.resumePath, second.logPath = opts.logPath, filepath.Join(filepath.Dir(opts.logPath), "second.log")
	second.outPath = filepath.Join(t.TempDir(), "second.jsonl")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = run(ctx, second, &strings.Builder{})
	if !errors.Is(err, journal.ErrMoreThanOneMark) || !strings.Contains(err.Error(), "-resume") {
		t.Errorf("resumed: %v, want it refused for the report marked twice", err)
	}
	if _, err := os.Stat(second.logPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused start's log: %v, want none", err)
	}
}

// TestTheResumeRefusalIsTheSameForEveryRead: a log holding both a processing
// failure and a report marked twice is always refused for the earliest such
// input, whatever order the marks are read in.
func TestTheResumeRefusalIsTheSameForEveryRead(t *testing.T) {
	input := func(id string) journal.Entry {
		return journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: id, Type: event.FillEventType}}
	}
	a := journal.Entry{Kind: journal.KindDecision, Envelope: failedRecord(t, "a", event.FillEventType)}
	b := journal.Entry{Kind: journal.KindDecision, Envelope: failedRecord(t, "b", event.FillEventType)}
	plain := journal.Entry{Kind: journal.KindDecision, Envelope: event.Envelope{Type: event.InputRefusedEventType, CausationID: "c", SchemaVersion: event.InputRefusedSchemaVersion,
		Payload: json.RawMessage(`{"input_id":"c","input_type":"execution.fill","reason":"plain"}`)}}
	entries := []journal.Entry{input("a"), a, a, input("b"), b, input("c"), plain}
	for range 50 {
		err := resumeRefusal(entries)
		if !errors.Is(err, journal.ErrMoreThanOneMark) || !strings.Contains(err.Error(), "execution.fill a") {
			t.Fatalf("refusal %v, want the earliest input's, a", err)
		}
	}
	if err := resumeRefusal(entries[5:]); err != nil {
		t.Errorf("a plain refusal: %v, want the log resumed", err)
	}
}

// A refused reading ends the run even if the adapter asks again before the
// socket closes. The same build must stop at the same group (ADR 0027 §6).
func TestARefusedBrokerSnapshotStopsRedeliveryAndResume(t *testing.T) {
	cfg := boostConfiguration(t, boostConfigPath)
	newRun := func() *targetweight.Handler {
		h, err := targetweight.New("test", cfg, targetweight.Options{DecideFrom: boostSession(0)})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	h := newRun()
	hash := h.ConfigurationHash()
	path := filepath.Join(t.TempDir(), "run.log")
	engine, recorder, err := durableWiring(t, path, hash, h, nil)
	if err != nil {
		t.Fatal(err)
	}
	config := adapterInput(t, "configuration", 1, hash)
	config.Type, config.SchemaVersion = event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion
	config.Payload, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	config.PayloadHash = event.HashPayload(config.Payload)
	if _, err := engine.Apply(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	in := adapterInput(t, "broker", 2, hash)
	in.Type, in.SchemaVersion = event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion
	in.Payload = json.RawMessage(`{"account_id":"joint","as_of":"2024-01-02T15:00:00Z","market_open":true,"positions":[],"open_orders":[],"net_liquidation":1000,"excess_liquidity":500,"excess_liquidity":500}`)
	in.PayloadHash = event.HashPayload(in.Payload)
	guard := &wireGuard{}
	decide := newDecider(guard, engine, recorder, "test", hash, nil)
	var failed *event.ProcessingFailedError
	for _, attempt := range []event.Envelope{in, in, boostBarEnvelope(t, 0, 3, "test", hash)} {
		if _, err := decide(t.Context(), attempt); !errors.As(err, &failed) || failed.InputID != in.ID || !strings.Contains(err.Error(), "excess_liquidity") {
			t.Errorf("%s answered %v, want the snapshot's stop", attempt.ID, err)
		}
	}
	if !errors.As(guard.failure(), &failed) {
		t.Errorf("run stop = %v, want processing failure", guard.failure())
	}
	// The writer is unchanged, so the snapshot and its refusal are committed
	// as evidence; the raw lines show it, since the reader now refuses the
	// log whole for the snapshot's repeated key (ADR 0027, "How it is read").
	log, commit := committedFromRawLines(t, path)
	if len(log.Entries) != 3 || log.Entries[1].Envelope.ID != in.ID || log.Entries[2].Envelope.CausationID != in.ID || !strings.Contains(journal.Refusals(log.Entries)[1].Reason, "excess_liquidity") {
		t.Errorf("got %d entries, want only configuration, snapshot and its refusal", len(log.Entries))
	}
	if commit.Sequence != 3 || commit.RecordHash != commit.closes {
		t.Errorf("the last commit names record %d (%s), want record 3 (%s)", commit.Sequence, commit.RecordHash, commit.closes)
	}
	var repeated *journal.RepeatedKeyError
	if _, err := recoverLogFile(path); !errors.As(err, &repeated) || repeated.Key != "excess_liquidity" {
		t.Errorf("recoverLogFile = %v, want the log refused naming excess_liquidity", err)
	}
	// Both starts read every log through readLogs before anything else.
	if _, _, err := readLogs(options{logPath: filepath.Join(filepath.Dir(path), "next.log")}); !errors.As(err, &repeated) || repeated.Key != "excess_liquidity" || strings.Contains(err.Error(), quarantineFolder+" and start again") {
		t.Errorf("readLogs = %v, want the stop for a person naming excess_liquidity", err)
	}
	// Were the log read, resuming from it would still stop on the refusal.
	if err := checkResumable(log, log.Header, config); err == nil || !strings.Contains(err.Error(), "excess_liquidity") {
		t.Errorf("resume preflight = %v, want the refusal before creating a log", err)
	}
	_, _, err = durableWiring(t, filepath.Join(t.TempDir(), "resume.log"), hash, newRun(), &log)
	if !errors.As(err, &failed) || failed.InputID != in.ID {
		t.Errorf("resumed with %v, want the reproduced stop", err)
	}
}

// rawCommit is a durable log's commit line, with the hash of the record
// before it, the one it must close.
type rawCommit struct {
	Sequence   uint64 `json:"sequence"`
	RecordHash string `json:"record_hash"`
	closes     string
}

// committedFromRawLines decodes path's lines without the reader's checks:
// its header and its committed entries, and its last commit.
func committedFromRawLines(t *testing.T, path string) (journal.Recovery, rawCommit) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	var recovery journal.Recovery
	if err := json.Unmarshal([]byte(lines[0]), &recovery.Header); err != nil {
		t.Fatal(err)
	}
	var pending []journal.Entry
	var commit rawCommit
	last := ""
	for _, line := range lines[1:] {
		var parsed struct {
			Record *journal.Record `json:"record"`
			Commit *rawCommit      `json:"commit"`
		}
		if err := json.Unmarshal([]byte(line), &parsed); err != nil {
			t.Fatal(err)
		}
		switch {
		case parsed.Record != nil:
			pending = append(pending, journal.Entry{Kind: parsed.Record.Kind, Envelope: parsed.Record.Envelope})
			last = parsed.Record.RecordHash
		case parsed.Commit != nil:
			recovery.Entries = append(recovery.Entries, pending...)
			pending = nil
			commit = *parsed.Commit
			commit.closes = last
		}
	}
	return recovery, commit
}

// overlongFragments are the final fragments longer than any line the writer
// writes that a log may end in after its committed groups: plain bytes, and
// the exact mark of a clean stop followed by a zero-filled region. The
// writer never leaves that second shape, since the mark is its last write;
// it stands for a hostile or foreign writer's bytes (ADR 0027 §5).
var overlongFragments = map[string]func(recovery journal.Recovery) []byte{
	"plain bytes": func(journal.Recovery) []byte { return bytes.Repeat([]byte("x"), 8<<20+1) },
	"after the stop mark": func(recovery journal.Recovery) []byte {
		mark := fmt.Sprintf(`{"stopped":{"sequence":%d,"record_hash":%q}}`, len(recovery.Entries), recovery.FinalRecordHash)
		return append([]byte(mark), make([]byte, 9<<20)...)
	},
}

// appendFragment appends fragment to the log at path.
func appendFragment(t *testing.T, path string, fragment []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(fragment); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// refuseOnTheRefusal runs opts and wants the committed refusal's stop for a
// person, and none of the advice for a log that is unrecoverable or cannot
// be read: no set-aside step, no fault to fix, no give-up steps.
func refuseOnTheRefusal(t *testing.T, name string, opts options) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := run(ctx, opts, io.Discard)
	cancel()
	if err == nil {
		t.Fatalf("%s: run() went on past a committed refusal", name)
	}
	assertRefusalStop(t, name, err)
	if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
		t.Errorf("%s: the refused run left a durable log behind", name)
	}
}

// assertRefusalStop wants err to be the committed refusal's stop for a
// person and nothing else.
func assertRefusalStop(t *testing.T, name string, err error) {
	t.Helper()
	var refused *refusedDamagedLogError
	if !errors.As(err, &refused) {
		t.Errorf("%s: %v is not a refused damaged log", name, err)
	}
	for _, want := range []string{"the run stopped for a person at", "Do not start on this log. Do not quarantine the log."} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %q does not say %q", name, err, want)
		}
	}
	for _, advice := range []string{"and start again", "could not be read", "fix the fault", "give-up", quarantineFolder + "/", "An unrecoverable log"} {
		if strings.Contains(err.Error(), advice) {
			t.Errorf("%s: %q gives advice for another case, %q", name, err, advice)
		}
	}
}

// A final fragment longer than any line the writer writes is damage, but it
// never turns a committed refusal's stop for a person into advice to set
// the log aside, whether or not it begins with the mark of a clean stop:
// both starts still stop on the refusal (ADR 0027, note of 2026-12-25,
// second; docs/manual/restart.md).
func TestAnOverlongFragmentKeepsTheRefusalStop(t *testing.T) {
	for name, fragment := range overlongFragments {
		t.Run(name, func(t *testing.T) {
			first := refusedObservationLog(t, event.BrokerSnapshotEventType, json.RawMessage(`{}`))
			log := recoverFile(t, first.logPath)
			path := rewriteLog(t, "first.log", log, log.Header, nil, nil)
			recovered := recoverFile(t, path)
			appendFragment(t, path, fragment(recovered))
			if _, err := journal.RecoverLog(bytes.NewReader(readFile(t, path))); err == nil {
				t.Fatal("the log with an overlong fragment recovered without damage")
			}
			dir := filepath.Dir(path)
			next := boostOptions(t, dir)
			next.resumePath = path
			refuseOnTheRefusal(t, "resume", next)

			next.resumePath, next.asOf = "", boostSession(4).Format(time.RFC3339)
			next.approvalPath = writeApproval(t, dir, filepath.Base(path), recovered.FinalRecordHash, false)
			refuseOnTheRefusal(t, "fresh run", next)
		})
	}
}

// An older log whose committed refusal sits behind an overlong fragment
// still stops both starts when a newer run follows it: every log in the
// directory is read to find the latest run, and that read stops for a
// person on the refusal, never passing the damaged log over and never
// advising it be set aside (ADR 0027, note of 2026-12-25, second;
// docs/manual/restart.md; fail closed, AGENTS.md).
func TestAnOlderOverlongFragmentKeepsTheRefusalStop(t *testing.T) {
	for name, fragment := range overlongFragments {
		t.Run(name, func(t *testing.T) {
			first := refusedObservationLog(t, event.BrokerSnapshotEventType, json.RawMessage(`{}`))
			log := recoverFile(t, first.logPath)
			older := rewriteLog(t, "first.log", log, log.Header, nil, nil)
			appendFragment(t, older, fragment(recoverFile(t, older)))
			dir := filepath.Dir(older)
			// The newer run, another run and not a resume of the older one,
			// holds the configuration and an account snapshot, more than its
			// configuration, and no refusal.
			second := refusedObservationLog(t, event.ReconciliationEventType, json.RawMessage(`{}`))
			other := recoverFile(t, second.logPath)
			control := rewriteLog(t, "second.log", other, other.Header, func(i int) bool { return i < 2 }, nil)
			newer := filepath.Join(dir, "second.log")
			if err := os.WriteFile(newer, readFile(t, control), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := refusalStop(recoverFile(t, newer).Entries); err != nil {
				t.Fatalf("the newer run holds a refusal: %v", err)
			}
			then := time.Now()
			if err := os.Chtimes(older, then.Add(-time.Hour), then.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(newer, then, then); err != nil {
				t.Fatal(err)
			}
			_, _, err := readLogs(options{logPath: filepath.Join(dir, "next.log")})
			if err == nil {
				t.Fatal("readLogs went on past an older committed refusal")
			}
			assertRefusalStop(t, "readLogs", err)
			next := boostOptions(t, dir)
			next.resumePath = newer
			refuseOnTheRefusal(t, "resume", next)

			next.resumePath, next.asOf = "", boostSession(4).Format(time.RFC3339)
			next.approvalPath = writeApproval(t, dir, filepath.Base(newer), recoverFile(t, newer).FinalRecordHash, false)
			refuseOnTheRefusal(t, "fresh run", next)
		})
	}
}

// Without a committed refusal, a log ending in an overlong fragment is
// unrecoverable, the damage the set-aside steps name (ADR 0027, note of
// 2026-12-25, second).
func TestAnOverlongFragmentWithNoRefusalIsUnrecoverable(t *testing.T) {
	first := refusedObservationLog(t, event.BrokerSnapshotEventType, json.RawMessage(`{}`))
	log := recoverFile(t, first.logPath)
	path := rewriteLog(t, "first.log", log, log.Header, func(i int) bool { return i == 0 }, nil)
	if err := refusalStop(recoverFile(t, path).Entries); err != nil {
		t.Fatalf("the control log holds a refusal: %v", err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(bytes.Repeat([]byte("x"), 8<<20+1)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	var unrecoverable *unrecoverableLogError
	if _, err := recoverLogFile(path); !errors.As(err, &unrecoverable) {
		t.Fatalf("recoverLogFile() error = %v, want an unrecoverable log", err)
	}
}

// A final fragment within the line bound that begins with the mark of a
// clean stop and has bytes after it is damage with no recovery beside it,
// even when the committed records hold a refusal: the log is unrecoverable,
// the damage the set-aside steps name, and the refusal's stop answers only
// for a fragment past the line bound (ADR 0027, note of 2026-12-25, second;
// docs/manual/restart.md).
func TestAShortTailAfterTheMarkOfARefusedLogIsUnrecoverable(t *testing.T) {
	first := refusedObservationLog(t, event.BrokerSnapshotEventType, json.RawMessage(`{}`))
	log := recoverFile(t, first.logPath)
	path := rewriteLog(t, "first.log", log, log.Header, nil, nil)
	recovered := recoverFile(t, path)
	if err := refusalStop(recovered.Entries); err == nil {
		t.Fatal("the log holds no committed refusal")
	}
	mark := fmt.Sprintf(`{"stopped":{"sequence":%d,"record_hash":%q}}`, len(recovered.Entries), recovered.FinalRecordHash)
	appendFragment(t, path, []byte(mark+"x"))
	recovery, err := journal.RecoverLog(bytes.NewReader(readFile(t, path)))
	var damage *journal.LogDamageError
	if !errors.As(err, &damage) || len(recovery.Entries) != 0 {
		t.Fatalf("RecoverLog() = %d entries, %v, want damage and no recovery", len(recovery.Entries), err)
	}
	var unrecoverable *unrecoverableLogError
	if _, err := recoverLogFile(path); !errors.As(err, &unrecoverable) {
		t.Fatalf("recoverLogFile() error = %v, want an unrecoverable log", err)
	}
}

// An older log that cannot be read, modified before a log whose committed
// refusal sits behind an overlong fragment, is never called superseded by
// it: that log's file time dates its damage, not its records, so it proves
// no order. The read stops for a person on the refusal, with no advice to
// set either log aside, and hands back no log to replay (ADR 0027, note of
// 2026-12-25, second; docs/runbooks/durable-log.md, "A log that cannot be
// read"; fail closed, AGENTS.md).
func TestAnOlderReadFaultBeforeARefusedDamagedLogStopsForAPerson(t *testing.T) {
	first := refusedObservationLog(t, event.BrokerSnapshotEventType, json.RawMessage(`{}`))
	log := recoverFile(t, first.logPath)
	newer := rewriteLog(t, "second.log", log, log.Header, nil, nil)
	appendFragment(t, newer, overlongFragments["plain bytes"](recoverFile(t, newer)))
	dir := filepath.Dir(newer)
	older := filepath.Join(dir, "first.log")
	if err := os.WriteFile(older, []byte("synthetic older log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	then := time.Now()
	if err := os.Chtimes(older, then.Add(-time.Hour), then.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, then, then); err != nil {
		t.Fatal(err)
	}
	faultLogRead(t, older, -1, errDiskFault)
	names, recovered, err := readLogs(options{logPath: filepath.Join(dir, "next.log")})
	if err == nil {
		t.Fatal("readLogs went on past a read fault and a committed refusal")
	}
	if names != nil || recovered != nil {
		t.Errorf("readLogs handed back logs %v (%d recovered) beside its error", names, len(recovered))
	}
	assertRefusalStop(t, "read", err)
	for _, advice := range []string{"was modified after it", "move first.log", "move second.log", "set aside"} {
		if strings.Contains(err.Error(), advice) {
			t.Errorf("readLogs = %v, gives set-aside advice %q", err, advice)
		}
	}
}

// A later log read cleanly whose committed records hold a refusal that
// stops both starts still counts as a later log holding a record: an older
// log that cannot be read is named superseded by it, never "is or may be
// the latest run". Only a log the engine could not read or recover is left
// out (docs/runbooks/durable-log.md, "A log that cannot be read", steps 2
// and 3; ADR 0027, note of 2026-12-25, second).
func TestAnOlderReadFaultBeforeACleanRefusedLogIsSuperseded(t *testing.T) {
	first := refusedObservationLog(t, event.BrokerSnapshotEventType, json.RawMessage(`{}`))
	log := recoverFile(t, first.logPath)
	newer := rewriteLog(t, "second.log", log, log.Header, nil, nil)
	if err := refusalStop(recoverFile(t, newer).Entries); err == nil {
		t.Fatal("the newer log holds no committed refusal")
	}
	dir := filepath.Dir(newer)
	older := filepath.Join(dir, "first.log")
	if err := os.WriteFile(older, []byte("synthetic older log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	then := time.Now()
	if err := os.Chtimes(older, then.Add(-time.Hour), then.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, then, then); err != nil {
		t.Fatal(err)
	}
	faultLogRead(t, older, -1, errDiskFault)
	_, _, err := readLogs(options{logPath: filepath.Join(dir, "next.log")})
	if err == nil {
		t.Fatal("readLogs went on past a read fault")
	}
	for _, want := range []string{"first.log could not be read", "second.log, a log holding a record, was modified after it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("readLogs = %v, does not say %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "may be the latest run") {
		t.Errorf("readLogs = %v, calls the superseded log the latest run", err)
	}
}

// A log whose committed refusal sits behind an overlong fragment comes back
// with no records beside its error, so no caller can take it for a run with
// records, replay it or date the latest run by it (ADR 0027, note of
// 2026-12-25, second; fail closed, AGENTS.md).
func TestARefusedDamagedLogReturnsNoRecords(t *testing.T) {
	first := refusedObservationLog(t, event.BrokerSnapshotEventType, json.RawMessage(`{}`))
	log := recoverFile(t, first.logPath)
	path := rewriteLog(t, "first.log", log, log.Header, nil, nil)
	appendFragment(t, path, overlongFragments["plain bytes"](recoverFile(t, path)))
	recovery, err := recoverLogFile(path)
	var refused *refusedDamagedLogError
	if !errors.As(err, &refused) {
		t.Fatalf("recoverLogFile() error = %v, want a refused damaged log", err)
	}
	if len(recovery.Entries) != 0 || recovery.FinalRecordHash != "" {
		t.Errorf("recoverLogFile() returned %d records beside its error", len(recovery.Entries))
	}
	names, recovered, err := readLogs(options{logPath: filepath.Join(filepath.Dir(path), "next.log")})
	if !errors.As(err, &refused) || names != nil || recovered != nil {
		t.Errorf("readLogs() = %v, %d recovered, %v; want no logs beside the refusal", names, len(recovered), err)
	}
}
