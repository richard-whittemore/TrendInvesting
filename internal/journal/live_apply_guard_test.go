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

// Empty text cannot identify a refusal, even when a bad stamp would
// otherwise commit the valid prefix as evidence (ADR 0027 §§4, 6).
// An error with no identity keeps that diagnostic too (ADR 0027 §6).
func TestLiveEmptyRefusalPreventsStampPrefixCommit(t *testing.T) {
	for _, refusal := range []error{errors.New(""), emptySliceError{0}} {
		d := &disk{}
		r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return invalidGroup(1), refusal
		}), d)
		before := len(d.calls)
		out, err := r.Apply(t.Context(), testEnvelope(1))
		_, ok := r.Committed(testEnvelope(1).ID)
		if err == nil || !strings.Contains(err.Error(), "without a reason") || !strings.Contains(err.Error(), "emission 1") ||
			!r.Failed() || ok || len(out) != 0 || len(d.calls) != before {
			t.Fatalf("%T: error=%v committed=%t log calls=%d", refusal, err, ok, len(d.calls)-before)
		}
		if unknown := errors.As(refusal, new(emptySliceError)); unknown && !strings.Contains(err.Error(), "identity is unknown") {
			t.Fatalf("lost the identity diagnostic: %v", err)
		}
	}
}

// emptySliceError has no text and, as a slice, no identity.
type emptySliceError []int

func (emptySliceError) Error() string { return "" }

// A join whose text does not read as its inspected children would be
// committed live and then refused by the same build on restart. Refuse it
// before anything is written (ADR 0027 §6).
func TestLiveRefusesInconsistentJoinedRefusal(t *testing.T) {
	d := &disk{}
	r := durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, errors.Join(&shiftingError{})
	}), d)
	before := len(d.calls)
	out, err := r.Apply(t.Context(), testEnvelope(1))
	_, ok := r.Committed(testEnvelope(1).ID)
	if err == nil || !strings.Contains(err.Error(), "does not agree with its inspected causes") || !r.Failed() || ok || len(out) != 0 || len(d.calls) != before {
		t.Fatalf("error=%v committed=%t released=%d log calls=%d", err, ok, len(out), len(d.calls)-before)
	}
}
