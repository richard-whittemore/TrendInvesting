package journal_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// An input applied from inside the handler or its error cannot take a
// place in the journal before the input that caused it (ADR 0027 §4).
func TestLiveApplyRefusesNestedInput(t *testing.T) {
	for _, path := range []string{"handler", "inspection"} {
		t.Run(path, func(t *testing.T) {
			var r *journal.Recorder
			var nestedErr error
			var nestedOut []event.Envelope
			calls := 0
			enter := func() { nestedOut, nestedErr = r.Apply(t.Context(), testEnvelope(2)) }
			d := &disk{}
			r = durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				calls++
				out := []event.Envelope{decisionFor(in.Sequence, 0)}
				if calls == 1 {
					if path == "inspection" {
						return out, &laterError{calls: 2, later: "synthetic refusal", onLater: enter}
					}
					enter()
				}
				return out, nil
			}), d)
			before := len(d.calls)
			out, err := r.Apply(t.Context(), testEnvelope(1))
			if nestedErr == nil || err == nil || len(nestedOut)+len(out) != 0 || !r.Failed() {
				t.Fatalf("nested error=%v outer error=%v failed=%t", nestedErr, err, r.Failed())
			}
			if _, err := r.Apply(t.Context(), testEnvelope(3)); err == nil || calls != 1 || len(d.calls) != before || r.Len() != 0 {
				t.Fatalf("handler calls=%d disk calls=%d records=%d retry=%v", calls, len(d.calls)-before, r.Len(), err)
			}
			for _, in := range testInputs(3) {
				if _, ok := r.Committed(in.ID); ok {
					t.Errorf("committed %s after nested Apply", in.ID)
				}
			}
		})
	}
}

// During a flush only the original group can already be on disk. Even
// a successful flush must release no decisions after reentry (ADR 0027 §4).
func TestLiveApplyRefusesNestedInputDuringFlush(t *testing.T) {
	d := &reenteringDisk{disk: &disk{}}
	log, err := journal.CreateLog(d, testLogHeader())
	if err != nil {
		t.Fatal(err)
	}
	r := journal.NewDurableRecorder(replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, nil
	}), log, journal.DefaultMaxRecords)
	var nestedErr error
	d.onSync = func() { _, nestedErr = r.Apply(t.Context(), testEnvelope(2)) }
	out, err := r.Apply(t.Context(), testEnvelope(1))
	if nestedErr == nil || err == nil || len(out) != 0 || !r.Failed() {
		t.Fatalf("nested error=%v outer error=%v released=%d failed=%t", nestedErr, err, len(out), r.Failed())
	}
	if _, ok := r.Committed(testEnvelope(2).ID); ok || len(recoverLog(t, d.durable).Entries) != 2 {
		t.Fatal("nested input reached the log or index")
	}
	if c, ok := r.Committed(testEnvelope(1).ID); !ok || len(c.Decisions) != 1 {
		t.Fatalf("the flushed group is not indexed as committed once: ok=%t decisions=%d", ok, len(c.Decisions))
	}
}

type emptyRefusal struct{ cause error }

func (emptyRefusal) Error() string   { return "" }
func (e emptyRefusal) Unwrap() error { return e.cause }

type emptySliceError []int

func (emptySliceError) Error() string { return "" }

type emptyStopMatch struct{ nilStopMatch }

func (emptyStopMatch) Error() string { return "" }

// Empty text cannot identify a refusal, even when a bad stamp would
// otherwise commit the valid prefix as evidence (ADR 0027 §§4, 6).
func TestLiveEmptyRefusalPreventsStampPrefixCommit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		writer     bool
		refusal    error
		diagnostic string
	}{
		{"plain", false, errors.New(""), ""},
		{"account state", true, errors.New(""), ""},
		{"plain invalid journal match", false, emptyStopMatch{}, "matches a journal error but supplies none"},
		{"account state invalid journal match", true, emptyStopMatch{}, "matches a journal error but supplies none"},
		{"plain invalid processing match", false, processingFailureAs{errors.New(""), nil}, "nil processing failure"},
		{"account state invalid processing match", true, processingFailureAs{errors.New(""), nil}, "nil processing failure"},
		{"unknown identity", false, emptySliceError{0}, "identity is unknown"},
		{"causeless log read", false, emptyRefusal{&journal.LogReadError{}}, "LogReadError with nil cause"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &disk{}
			r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return invalidGroup(1), tc.refusal
			}), d, tc.writer)
			before := len(d.calls)
			out, err := r.Apply(t.Context(), testEnvelope(1))
			_, ok := r.Committed(testEnvelope(1).ID)
			if err == nil || !strings.Contains(err.Error(), "without a reason") || !strings.Contains(err.Error(), "emission 1") ||
				!strings.Contains(err.Error(), tc.diagnostic) || !r.Failed() || ok || r.Len() != 0 || len(out) != 0 || len(d.calls) != before {
				t.Fatalf("error=%v committed=%t records=%d released=%d log calls=%d", err, ok, r.Len(), len(out), len(d.calls)-before)
			}
		})
	}
}

type emptyOnceError struct{ calls int }

func (e *emptyOnceError) Error() string {
	e.calls++
	if e.calls > 1 {
		panic("empty refusal formatted again")
	}
	return ""
}

// Reading either failure must not call the handler's Error again, even
// when the emission limit stops Apply before stamping (ADR 0027 §§4, 6).
func TestLiveEmptyRefusalDiagnosticUsesOnlyInspectedText(t *testing.T) {
	for _, tc := range []struct {
		name       string
		decisions  []event.Envelope
		diagnostic string
	}{
		{"refusal", nil, ""},
		{"stamp", invalidGroup(1), "emission 1"},
		{"ceiling", make([]event.Envelope, journal.MaxEmissionsPerInput+1), "more than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := &emptyOnceError{}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return tc.decisions, cause
			}), &disk{})
			for _, in := range testInputs(2) {
				out, err := r.Apply(t.Context(), in)
				if err == nil || !r.Failed() || len(out) != 0 {
					t.Fatalf("event %s did not stop recording", in.ID)
				}
				msg := err.Error()
				if !strings.Contains(msg, "without a reason") || !strings.Contains(msg, tc.diagnostic) || errors.Is(err, cause) || cause.calls != 1 {
					t.Fatalf("event %s: got %q after %d calls to Error", in.ID, msg, cause.calls)
				}
			}
		})
	}
}
