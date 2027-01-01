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

// A live durable recorder must refuse an error that cannot be identified
// on restart, even inside a comparable wrapper (ADR 0027 §6).
func TestLiveDurableRefusesUnknownErrorIdentity(t *testing.T) {
	for _, err := range []error{selfUnwrapSlice{0}, fmt.Errorf("wrapped: %w", zeroArr{})} {
		d := &disk{}
		r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return []event.Envelope{decisionFor(1, 0)}, err
		}), d)
		before := len(d.calls)
		out, got := r.Apply(t.Context(), testEnvelope(1))
		_, committed := r.Committed(testEnvelope(1).ID)
		if got == nil || !strings.Contains(got.Error(), "identity is unknown") || !r.Failed() || len(out) != 0 || committed || len(d.calls) != before {
			t.Errorf("%T: error=%v failed=%t released=%d committed=%t", err, got, r.Failed(), len(out), committed)
		}
	}
}

// A node past the depth limit has not been inspected. Its own failure
// must still be diagnosed if reached on a shorter path (ADR 0027 §6,
// docs/manual/engine.md, "Apply error inspection").
func TestResumeInspectsOriginFirstSeenPastDepthLimit(t *testing.T) {
	hidden := panicIs{errors.New("shallow")}
	var deep error = hidden
	for range 63 {
		deep = fmt.Errorf("wrapped: %w", deep)
	}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, errors.Join(deep, panicIs{errors.New("independent")})
	}), &disk{})
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		_, _ = r.Apply(ctx, in)
		return nil, hidden
	})
	err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	if err == nil || !r.Failed() || strings.Count(err.Error(), "inspection depth 64") != 1 ||
		strings.Count(err.Error(), "panicIs in the Apply error cannot be inspected") != 2 {
		t.Fatalf("want one depth limit and both matcher diagnostics, got %v", err)
	}
}

// A wrapper shifts which node is beyond the limit. Both resume walks
// still hit the same depth bound on one input (ADR 0027 §6).
func TestResumeReportsDepthLimitOnceAcrossWalks(t *testing.T) {
	failed := &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: errors.New("synthetic")}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return invalidGroup(1), failed
	}), &disk{})
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		_, err := r.Apply(ctx, in)
		failed.Err = wrapChain(73)
		return nil, fmt.Errorf("wrapped: %w", err)
	})
	err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	if err == nil || !r.Failed() || strings.Count(err.Error(), "inspection depth 72") != 1 || !strings.Contains(err.Error(), "emission 1") {
		t.Fatalf("want one depth limit and the stamp diagnostic, got %v", err)
	}
}
