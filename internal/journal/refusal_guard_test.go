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
	for _, path := range []string{"inner", "outer", "wrapped"} {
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
					if path == "wrapped" {
						// The wrapper caches the text read before the
						// child changed, so only the join reads differently.
						err = fmt.Errorf("wrapped: %w", err)
					}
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

// countingError counts its Error calls and formats the same text each time.
type countingError struct{ calls int }

func (e *countingError) Error() string {
	e.calls++
	return shiftingText
}

// Once resume has reused a shared refusal's captured text, formatting the
// error it returns must not render the refusal's causes again: a custom
// method could hang on a later call (ADR 0027 §6, docs/manual/engine.md,
// "Apply error inspection").
func TestResumeErrorDoesNotRenderASharedRefusalAgain(t *testing.T) {
	// A join alone commits and returns nothing to format when direct.
	for _, tc := range []struct{ kind, path string }{{"join", "second apply"}, {"processing failure", "direct"}, {"processing failure", "second apply"}} {
		kind, path := tc.kind, tc.path
		t.Run(kind+"/"+path, func(t *testing.T) {
			custom := &countingError{}
			refusal := errors.Join(custom)
			if kind == "processing failure" {
				refusal = &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: custom}
			}
			_, recovery := matchingLog(t, refusal)
			r := durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(in.Sequence, 0)}, refusal
			}), &disk{})
			var through replay.Handler = r
			if path == "second apply" {
				through = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					out, first := r.Apply(ctx, in)
					_, _ = r.Apply(ctx, in)
					return out, first
				})
			}
			err := journal.Resume(t.Context(), through, r, recovery)
			if err == nil {
				t.Fatalf("resume did not stop: %v", err)
			}
			before := custom.calls
			if text := err.Error(); !strings.Contains(text, shiftingText) || custom.calls != before {
				t.Fatalf("formatting the resume error called Error() %d more times: %v", custom.calls-before, text)
			}
		})
	}
}

// reenteringPanicError applies another input and then panics, on every
// Error call.
type reenteringPanicError struct {
	calls int
	enter func()
}

func (e *reenteringPanicError) Error() string {
	e.calls++
	e.enter()
	panic("Error applied an input")
}

// An error that applies an input and then panics while Apply inspects it
// has failed inspection. The outer handler returning it again must not run
// its method again, and both diagnostics reach the person (ADR 0027 §6,
// docs/manual/engine.md, "Apply error inspection").
func TestResumeKeepsInspectionOriginAfterReentry(t *testing.T) {
	var r *journal.Recorder
	cause := &reenteringPanicError{enter: func() { _, _ = r.Apply(context.Background(), testEnvelope(2)) }}
	d := &disk{}
	r = durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, cause
	}), d)
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		_, _ = r.Apply(ctx, in)
		return nil, cause
	})
	before := len(d.calls)
	err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	if err == nil || !r.Failed() || len(d.calls) != before {
		t.Fatalf("resume did not stop before writing: %v", err)
	}
	if cause.calls != 1 || !strings.Contains(err.Error(), "Error() panicked") || !strings.Contains(err.Error(), "Apply was called again") {
		t.Fatalf("want one call and both diagnostics, got calls=%d err=%v", cause.calls, err)
	}
}
