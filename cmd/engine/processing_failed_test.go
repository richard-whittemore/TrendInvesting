package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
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
	e.Type, e.SchemaVersion = event.InputRefusedEventType, event.InputProcessingFailedVersion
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
			guard.afterReply()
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
	refusals := map[int]journal.Refusal{
		2: {Damaged: fmt.Errorf("input b: %w", journal.ErrProcessingFailed)},
		1: {Damaged: fmt.Errorf("input a carries %w", journal.ErrMoreThanOneMark)},
		3: {Reason: "plain"},
	}
	for range 50 {
		err := resumeRefusal(refusals)
		if !errors.Is(err, journal.ErrMoreThanOneMark) || !strings.Contains(err.Error(), "input a") {
			t.Fatalf("refusal %v, want the earliest input's, a", err)
		}
	}
	if err := resumeRefusal(map[int]journal.Refusal{0: {Reason: "plain"}}); err != nil {
		t.Errorf("a plain refusal: %v, want the log resumed", err)
	}
}
