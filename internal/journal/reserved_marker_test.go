package journal_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// Other readable reserved refusals leave no group. An unread root can leave
// live evidence under account-state checks, never a durable commit
// (ADR 0030 §§3–4, docs/manual/engine.md, "Apply error inspection").
func TestLiveReservedMarkerOtherRefusalsStayUncommitted(t *testing.T) {
	const marker = "(PANIC=synthetic"
	steps := stateSteps(t, "quiet_first")
	bar := steps[1].in
	fill := markedInput(t, steps[0].in, "fill", "fill", 2)
	ambiguous := fill
	ambiguous.ID += marker
	ambiguous.Payload = []byte(`{"fill_id":"a","fill_id":"b"}`)
	ambiguous.PayloadHash = event.HashPayload(ambiguous.Payload)
	cause := event.RefuseAmbiguousPayload(ambiguous.Type, ambiguous.Payload)
	if cause == nil {
		t.Fatal("expected a repeated fill key")
	}
	reason := errors.New("synthetic refusal " + marker)
	unread := bar
	unread.ID += marker
	for _, tc := range []struct {
		name string
		in   event.Envelope
		err  error
	}{
		{"bar", bar, reason},
		{"ordinary fill", fill, reason},
		{"ambiguous fill", ambiguous, &event.ProcessingFailedError{InputID: ambiguous.ID, InputType: ambiguous.Type, Refused: true, Err: cause}},
		{"unmarked failure", bar, &event.ProcessingFailedError{InputID: bar.ID, InputType: bar.Type, Err: reason}},
		{"unread root", unread, namedWrap{emptyChain(100)}},
	} {
		for _, writer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/writer=%t", tc.name, writer), func(t *testing.T) {
				step := stateStep{in: tc.in, err: tc.err}
				if event.RecordsRefusal(tc.in.Type) {
					step.prefix = []event.Envelope{conclusionMark(t, tc.in, 1, tc.in.Type, tc.err.Error())}
				}
				fault := dropState
				if writer {
					fault = intact
				}
				r := newStateRun(t, []stateStep{steps[0], step}, writer, fault)
				r.commit(t, steps[:1], intact)
				prior := r.Entries()
				out, err := r.through.Apply(t.Context(), tc.in)
				if _, ok := r.Committed(tc.in.ID); ok || err == nil || !r.Failed() || len(out) != 0 {
					t.Fatalf("committed=%t failed=%t released=%d error=%v", ok, r.Failed(), len(out), err)
				}
				r.checkLog(t, prior)
				want := "reserved panic diagnostic"
				if tc.name == "unread root" {
					want = "inspection depth"
					if writer {
						prior = append(prior, expectedGroup(step, prior, r.emitted)...)
					}
				}
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("got %v, want %q", err, want)
				}
				assertEntries(t, r.Entries(), prior)
			})
		}
	}
}

// With no refusal to format, the marker cannot prevent decision release
// or byte-for-byte replay of a crash log (ADR 0027 §§4, 6).
func TestReservedMarkerInAcceptedInputCommitsAndResumes(t *testing.T) {
	const marker = "(PANIC=synthetic"
	for _, location := range []string{"ID", "payload"} {
		t.Run(location, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")
			in := markedInput(t, steps[0].in, "fill", "fill", 2)
			if location == "ID" {
				in.ID += marker
			} else {
				var fill event.TargetWeightFillPayload
				stateCheck(t, event.DecodeStrict(in.Payload, &fill))
				fill.FillID += marker
				in = stateEnvelope(t, in, in.ID, in.Type, in.SchemaVersion, fill)
				in.Source, in.Sequence = "adapter", 2
			}
			steps[1] = stateStep{in: in}
			for _, writer := range []bool{false, true} {
				checkStateResume(t, steps, writer, intact, intact)
			}
		})
	}
}

// Counted reports keep the decisions and final processing failure mark,
// but release nothing and write no state (ADR 0030 §3, ADR 0027 §4).
func TestLiveReservedMarkerKeepsCountedFailureGroup(t *testing.T) {
	const marker = "(PANIC=synthetic"
	for _, kind := range []string{"fill", "retirement", "lifecycle", "clearance"} {
		for _, writer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/writer=%t", kind, writer), func(t *testing.T) {
				in := markedInput(t, testEnvelope(1), kind, kind, 1)
				reason := "synthetic processing failure"
				if kind == "retirement" || kind == "clearance" {
					in.ID += marker
				} else {
					reason += marker
				}
				// Inspection formats the cause alone and inside the failure.
				// A later format or a repeated processing match must never run.
				text := &laterError{first: reason, onLater: func() { panic("third format") }}
				cause := &secondAsPanics{error: text}
				failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause}
				var refusal error = failed
				outer := (&event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New(reason)}).Error()
				if kind == "retirement" {
					refusal = namedWrap{failed}
					outer = "named refusal"
				}
				mark := conclusionMark(t, in, 2, in.Type, reason)
				decisions := []event.Envelope{decisionFor(1, 0), decisionFor(1, 1), mark}
				d := &disk{}
				r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					return decisions, refusal
				}), d, writer)
				out, err := r.Apply(t.Context(), in)
				c, ok := r.Committed(in.ID)
				if !ok || c.Refusal != outer || err == nil || !r.Failed() || out != nil {
					t.Fatalf("committed=%t refusal=%q failed=%t released=%d error=%v", ok, c.Refusal, r.Failed(), len(out), err)
				}
				want := expectedGroup(stateStep{in: in}, nil, decisions)
				entries := recoverLog(t, d.durable).Entries
				assertEntries(t, entries, want)
				assertEntries(t, r.Entries(), want)
				if !errors.Is(journal.Refusals(entries)[0].Damaged, journal.ErrProcessingFailed) {
					t.Fatal("the mark did not establish the count")
				}
				var stop *journal.ReservedMarkerStop
				if !errors.As(err, &stop) || stop.Input != in.ID || stop.Type != in.Type || stop.Sequence != in.Sequence || stop.Text != outer {
					t.Fatalf("want the committed input and inspected text, got %v", err)
				}
				var got *event.ProcessingFailedError
				if !errors.As(err, &got) || got == nil || got != stop.Failure || got == failed || got.Refused || got.InputID != in.ID || got.InputType != in.Type ||
					got.Err == nil || errors.Is(got.Err, cause) || got.Err.Error() != reason || !errors.Is(errors.Unwrap(err), got) || errors.Is(err, failed) {
					t.Fatalf("want a recorder-owned counted failure, got %v", err)
				}
				got.Err = errors.New("changed copy")
				msg := fmt.Sprintf("journal: recorded event %s at sequence %d, whose refusal carries the reserved panic diagnostic in its ID or reason, so the run stops and the log cannot be resumed: %s", in.ID, in.Sequence, outer)
				if err.Error() != msg {
					t.Errorf("got %q, want %q", err.Error(), msg)
				}
				if out, retry := r.Apply(t.Context(), testEnvelope(2)); out != nil || !errors.Is(retry, err) || !errors.As(retry, &got) || text.calls != 2 || cause.calls != 1 {
					t.Fatalf("retry=%v formatting calls=%d As calls=%d", retry, text.calls, cause.calls)
				}
			})
		}
	}
}

// A reserved diagnostic cannot excuse a missing or inconsistent proof of
// the count, even with account-state checks off (ADR 0030 §3).
func TestLiveReservedMarkerRejectsUnprovenCount(t *testing.T) {
	for _, variant := range []string{"version 1", "outer text", "wrong input", "conflict", "extra mark", "state", "stamp", "second format panic", "nil cause", "empty refusal", "snapshot", "reconciliation"} {
		for _, writer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/writer=%t", variant, writer), func(t *testing.T) {
				kind := "fill"
				if variant == "snapshot" || variant == "reconciliation" {
					kind = variant
				}
				in := markedInput(t, testEnvelope(1), kind, "input:(PANIC=synthetic", 1)
				failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New(shiftingText)}
				var refusal error = failed
				mark := conclusionMark(t, in, 2, in.Type, shiftingText)
				decisions := []event.Envelope{decisionFor(1, 0), mark}
				switch variant {
				case "version 1":
					decisions[1] = conclusionMark(t, in, 1, in.Type, shiftingText)
				case "outer text":
					decisions[1] = conclusionMark(t, in, 2, in.Type, failed.Error())
				case "wrong input":
					failed.InputID = "other"
				case "conflict":
					refusal = errors.Join(failed, &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: failed.Err, Refused: true})
				case "extra mark":
					decisions[0] = mark
				case "state":
					decisions[0].Type = event.AccountStateEventType
				case "stamp":
					decisions = append(decisions, event.Envelope{})
				case "second format panic":
					failed.Err = &shiftingError{panics: true}
				case "nil cause":
					failed.Err = nil
				case "empty refusal":
					refusal = emptyRefusal{failed}
				case "snapshot", "reconciliation":
					failed.Refused = true
					decisions = []event.Envelope{conclusionMark(t, in, 1, in.Type, failed.Error())}
				}
				d := &disk{}
				r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					return decisions, refusal
				}), d, writer)
				before := len(d.calls)
				out, err := r.Apply(t.Context(), in)
				if _, ok := r.Committed(in.ID); ok || err == nil || !r.Failed() || out != nil || r.Len() != 0 || len(d.calls) != before {
					t.Fatalf("committed=%t records=%d released=%d error=%v", ok, r.Len(), len(out), err)
				}
			})
		}
	}
}

// The stop describes only a successful commit. A writer cannot change
// the inspected failure, or hide a flush or reentry error (ADR 0027 §4).
func TestLiveReservedMarkerCountedFailureDuringFlush(t *testing.T) {
	for _, variant := range []string{"flush error", "reentry", "mutation"} {
		t.Run(variant, func(t *testing.T) {
			d := &reenteringDisk{disk: &disk{}}
			log, err := journal.CreateLog(d, testLogHeader())
			stateCheck(t, err)
			in := markedInput(t, testEnvelope(1), "fill", "fill:(PANIC=synthetic", 1)
			failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New(shiftingText)}
			mark := conclusionMark(t, in, 2, in.Type, shiftingText)
			r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{mark}, failed
			}), log, journal.DefaultMaxRecords)
			var nested error
			d.onSync = func() {
				switch variant {
				case "flush error":
					d.failSync = true
				case "reentry":
					_, nested = r.Apply(t.Context(), testEnvelope(2))
				case "mutation":
					*failed = event.ProcessingFailedError{Refused: true, Err: errors.New("changed")}
				}
			}
			out, err := r.Apply(t.Context(), in)
			_, ok := r.Committed(in.ID)
			if err == nil || !r.Failed() || out != nil || ok != (variant != "flush error") {
				t.Fatalf("committed=%t released=%d error=%v", ok, len(out), err)
			}
			var got *event.ProcessingFailedError
			switch variant {
			case "flush error":
				if !errors.Is(err, errSync) || !strings.Contains(err.Error(), "cannot record event") || strings.Contains(err.Error(), "recorded event") || errors.As(err, &got) {
					t.Fatalf("want append failure without a commit claim, got %v", err)
				}
			case "reentry":
				if !errors.Is(err, nested) {
					t.Fatalf("got %v, want reentry error %v", err, nested)
				}
			case "mutation":
				if !errors.As(err, &got) || got.Refused || got.InputID != in.ID || got.InputType != in.Type || got.Err.Error() != shiftingText {
					t.Fatalf("lost the inspected failure: %v", err)
				}
			}
		})
	}
}

// A missing failure must not manufacture a typed-nil processing match,
// even through a wrapper (docs/manual/engine.md, "Apply error inspection").
func TestReservedMarkerStopWithoutFailure(t *testing.T) {
	for _, stop := range []*journal.ReservedMarkerStop{nil, {}} {
		var failed *event.ProcessingFailedError
		if stop.Error() == "" || errors.Unwrap(stop) != nil || errors.As(fmt.Errorf("wrapped: %w", stop), &failed) {
			t.Fatalf("invalid stop without a failure: %v", stop)
		}
	}
}
