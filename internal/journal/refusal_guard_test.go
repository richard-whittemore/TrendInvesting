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

// Both kinds of mark need a reason. A panic reading it must identify the
// failing method without retaining the error for another call (ADR 0030 §3,
// docs/manual/engine.md, "Apply error inspection").
func TestRefusalMarkReportsErrorPanic(t *testing.T) {
	for _, kind := range []string{"fill", "snapshot"} {
		for _, path := range []string{"live", "resume"} {
			t.Run(kind+"/"+path, func(t *testing.T) {
				steps := stateSteps(t, "quiet_first")[:1]
				in := markedInput(t, steps[0].in, kind, kind, 2)
				mark := stateEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
					event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: shiftingText})
				steps = append(steps, stateStep{in: in, err: errors.New(shiftingText), prefix: []event.Envelope{mark}})
				source := newStateRun(t, steps, true, intact)
				source.commit(t, steps, intact)
				cause := &shiftingError{calls: 1, panics: true}
				steps[1].err = cause
				r := newStateRun(t, steps, true, intact)
				var err error
				if path == "resume" {
					err = journal.Resume(t.Context(), r.Recorder, r.Recorder, recoverLog(t, source.disk.durable))
				} else {
					r.commit(t, steps[:1], intact)
					var out []event.Envelope
					out, err = r.Apply(t.Context(), in)
					if len(out) != 0 {
						t.Fatal("released decisions after Error panicked")
					}
				}
				if err == nil || !strings.Contains(err.Error(), "Error() panicked") || errors.Is(err, cause) || cause.calls != 2 {
					t.Fatalf("want one guarded call and a diagnostic naming Error(), got calls=%d err=%v", cause.calls-1, err)
				}
				if _, ok := r.Committed(in.ID); ok || !r.Failed() || len(recoverLog(t, r.disk.durable).Entries) != 1 {
					t.Fatal("the recorder did not stop at the opening configuration")
				}
			})
		}
	}
}

// When the handler returns the recorder's own custom refusal unchanged,
// the captured text is the only safe diagnostic. Do not call Error a
// second time to see whether it still works (ADR 0027 §6).
func TestResumeStopsWithSharedRefusalTextOnce(t *testing.T) {
	for _, path := range []string{"direct", "forwarded", "second apply"} {
		t.Run(path, func(t *testing.T) {
			_, recovery := matchingLog(t, errors.New(shiftingText))
			cause := &shiftingError{panics: true}
			d := &disk{}
			r := durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(in.Sequence, 0)}, cause
			}), d)
			before := len(d.calls)
			var through replay.Handler = r
			switch path {
			case "forwarded":
				through = replay.HandlerFunc(r.Apply)
			case "second apply":
				through = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					out, first := r.Apply(ctx, in)
					_, _ = r.Apply(ctx, in)
					return out, first
				})
			}
			err := journal.Resume(t.Context(), through, r, recovery)
			if _, ok := r.Committed(testEnvelope(1).ID); ok || err == nil || !r.Failed() || len(d.calls) != before || r.Len() != 0 {
				t.Fatal("shared custom refusal did not stop resume before commit")
			}
			_, again := r.Apply(t.Context(), testEnvelope(2))
			for _, got := range []error{err, again} {
				if got == nil || !strings.Contains(got.Error(), shiftingText) || errors.Is(got, cause) || cause.calls != 1 {
					t.Fatalf("want only the captured text, got %v after %d calls", got, cause.calls)
				}
			}
		})
	}
}

// A join renders its children again. One child giving two different
// messages in either walk cannot confirm the cached refusal, even if
// its last message happens to agree with the join (ADR 0027 §6).
func TestResumeRefusesInconsistentSharedJoin(t *testing.T) {
	for _, path := range []string{"inner", "outer"} {
		t.Run(path, func(t *testing.T) {
			_, recovery := matchingLog(t, nil)
			changing := &shiftingCause{}
			var cause error = changing
			if path == "inner" {
				cause = &shiftingError{}
			}
			refusal := errors.Join(cause, cause)
			inner := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(in.Sequence, 0)}, refusal
			})
			resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
				return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					out, err := r.Apply(ctx, in)
					changing.shifting = true
					return out, err
				})
			})
			if path == "outer" && changing.calls != 2 {
				t.Fatalf("got %d calls, want one per child and no second rendering of the join", changing.calls)
			}
		})
	}
}
