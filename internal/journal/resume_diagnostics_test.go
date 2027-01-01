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

// A handler can wrap the recorder's failure and join another error.
// Each inspection problem must reach the person who reviews the stop
// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeKeepsIndependentJoinedDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		inner, outer          error
		recorded, independent string
	}{
		{"panics", panicIs{errors.New("inner")}, panicAs{errors.New("outer"), new(*journal.DurabilityError)},
			"journal_test.panicIs in the Apply error", "journal_test.panicAs in the Apply error"},
		{"limit", leaves(1023), (*journal.DurabilityError)(nil),
			"inspection limit of 1032 errors", "nil *journal.DurabilityError in Apply error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return invalidGroup(1), tc.inner
			}), &disk{}, true)
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, err := r.Apply(ctx, in)
				return nil, errors.Join(tc.outer, fmt.Errorf("handler: %w", err))
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if !r.Failed() || err == nil {
				t.Fatal("resume did not stop")
			}
			for _, want := range []string{tc.recorded, tc.independent, "event evt-1 did not reproduce"} {
				if n := strings.Count(err.Error(), want); n != 1 {
					t.Errorf("got %d copies of %q, want 1", n, want)
				}
			}
		})
	}
}

// The same matcher can occur inside and outside the recorder's error.
// Two independent matchers of the same type still need two diagnostics
// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeCountsInspectionFailuresByOrigin(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		at, calls, panics, nils int
	}{
		{"joined typed nil", 2, 2, 1, 1},
		{"joined shared", 2, 2, 1, 0},
		{"separate typed nil", 2, 2, 1, 1},
		{"wrapped typed nil", 2, 2, 1, 1},
		{"separate shared", 1, 1, 1, 0},
		{"separate distinct", 1, 1, 2, 0},
		{"separate repeated", 2, 2, 1, 0},
		{"nil", 2, 2, 1, 0},
		{"empty join", 2, 2, 1, 0},
		{"wrapped", 2, 2, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &laterPanic{error: errors.New("inner"), at: tc.at, panicked: new(bool)}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return invalidGroup(1), m
			}), &disk{})
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, err := r.Apply(ctx, in)
				switch tc.name {
				case "joined typed nil":
					return nil, errors.Join(err, (*event.ProcessingFailedError)(nil))
				case "joined shared":
					return nil, errors.Join(err, m)
				case "separate typed nil":
					return nil, (*event.ProcessingFailedError)(nil)
				case "wrapped typed nil":
					return nil, fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", (*event.ProcessingFailedError)(nil)))
				case "separate shared":
					return nil, m
				case "separate distinct":
					return nil, &laterPanic{error: errors.New("inner"), at: 1, panicked: new(bool)}
				case "separate repeated":
					return nil, errors.Join(m, m)
				case "nil":
					return nil, nil
				case "empty join":
					return nil, errors.Join(nil, nil)
				default:
					return nil, fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", err))
				}
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if !r.Failed() || err == nil {
				t.Fatal("resume did not stop")
			}
			inspectSafely(t, err)
			if got := strings.Count(err.Error(), "*journal_test.laterPanic in the Apply error cannot be inspected"); got != tc.panics {
				t.Errorf("got %d matcher diagnostics, want %d", got, tc.panics)
			}
			if got := strings.Count(err.Error(), "event evt-1 at input 1 has a nil processing failure"); got != tc.nils {
				t.Errorf("got %d nil processing failure diagnostics, want %d", got, tc.nils)
			}
			_, again := r.Apply(t.Context(), testEnvelope(2))
			inspectSafely(t, again)
			if m.calls != tc.calls {
				t.Errorf("got %d matcher calls, want %d", m.calls, tc.calls)
			}
		})
	}
}

// A matcher can pass Apply and panic during either guarded resume walk.
// The recorder's own evidence must survive once, without the matcher or
// its siblings (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeKeepsRecorderDiagnosticsAfterSecondCallPanic(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
	}{
		{"ceiling", (&journal.EmissionLimitError{Input: "evt-1", Emitted: journal.MaxEmissionsPerInput + 1, Limit: journal.MaxEmissionsPerInput}).Error()},
		{"flush", errSync.Error()},
		{"limit", "inspection limit of 1024 errors"},
		{"stamp", "emission 1 of event evt-1 cannot be journalled"},
	} {
		for _, path := range []string{"wrapped", "separate"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				m := &secondAsPanics{error: errors.New("matcher")}
				sibling := errors.New("safe sibling")
				d := &disk{}
				r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					switch tc.name {
					case "ceiling":
						return make([]event.Envelope, journal.MaxEmissionsPerInput+1), errors.Join(m, sibling)
					case "limit":
						return nil, errors.Join(m, sibling, leaves(1023))
					case "stamp":
						return invalidGroup(1), errors.Join(m, sibling)
					default:
						return nil, errors.Join(m, sibling)
					}
				}), d)
				d.failSync = tc.name == "flush"
				through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					_, err := r.Apply(ctx, in)
					if path == "separate" {
						// The outer error states the refusal without
						// carrying the matcher.
						return nil, errors.New("separate: " + err.Error())
					}
					wrapped := fmt.Errorf("apply: %w", err)
					if tc.name == "ceiling" {
						return nil, errors.Join(wrapped, m)
					}
					return nil, wrapped
				})
				err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
				if !r.Failed() || err == nil {
					t.Fatal("resume did not stop")
				}
				// The group is flushed only after the outer error passes
				// inspection, so a wrapped matcher stops resume before the
				// flush, and a flush failure is reported without the
				// matcher being inspected again (ADR 0027 §6).
				wants, calls := []string{tc.diagnostic, "*journal_test.secondAsPanics in the Apply error cannot be inspected"}, 2
				if tc.name == "flush" && path == "wrapped" {
					wants = wants[1:]
				} else if tc.name == "flush" {
					wants, calls = wants[:1], 1
				}
				for _, want := range wants {
					if n := strings.Count(err.Error(), want); n != 1 {
						t.Errorf("got %d copies of %q, want 1", n, want)
					}
				}
				var durability *journal.DurabilityError
				if tc.name == "flush" && path == "separate" && (!errors.As(err, &durability) || durability.Input != "evt-1") {
					t.Errorf("lost flush failure: %v", err)
				}
				_, again := r.Apply(t.Context(), testEnvelope(2))
				for _, got := range []error{err, again} {
					inspectSafely(t, got)
					if errors.Is(got, m) || errors.Is(got, sibling) || m.calls != calls {
						t.Fatalf("unsafe failure retained, matcher calls=%d", m.calls)
					}
				}
			})
		}
	}
}

// A handler that cannot be inspected must not hide why the recorder
// refused the whole group (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeKeepsRecordLimitAfterHandlerPanic(t *testing.T) {
	r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		t.Fatal("input reached the handler past the record limit")
		return nil, nil
	}), createLog(t, &disk{}), 0)
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		_, err := r.Apply(ctx, in)
		return nil, errors.Join(err, panicIs{errors.New("handler")})
	})
	err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	var limit *journal.RecordLimitError
	if !r.Failed() || !errors.As(err, &limit) || strings.Count(err.Error(), limit.Error()) != 1 ||
		strings.Count(err.Error(), "not recorded again") != 1 || strings.Count(err.Error(), "cannot be inspected") != 1 {
		t.Fatalf("want record limit, missing input and inspection diagnostic once each, got %v", err)
	}
}

type failingSync struct {
	disk
	cause error
}

func (d *failingSync) Sync() error {
	if d.cause != nil {
		return d.cause
	}
	return d.disk.Sync()
}

type panicUnwrapWriter struct{ error }

func (panicUnwrapWriter) Unwrap() error { panic("Unwrap") }

// The writer's cause can fail either inspection. Only safe recording
// evidence may reach a later caller (ADR 0027 §6).
func TestResumeDropsUnsafeWriterCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"Is", panicIs{errors.New("writer")}},
		{"Unwrap", panicUnwrapWriter{errors.New("writer")}},
	} {
		for _, path := range []string{"wrapped", "separate"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				d := &failingSync{}
				log, err := journal.CreateLog(d, testLogHeader())
				if err != nil {
					t.Fatal(err)
				}
				d.cause = tc.cause
				// The wrapped path wraps a refusal: an outer refusal of an
				// input the inner Apply accepted stops before any flush.
				r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					if path == "wrapped" {
						return nil, errors.New("synthetic refusal")
					}
					return nil, nil
				}), log, journal.DefaultMaxRecords)
				through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					_, err := r.Apply(ctx, in)
					if path == "separate" {
						return nil, nil
					}
					return nil, fmt.Errorf("apply: %w", err)
				})
				err = journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
				var durability *journal.DurabilityError
				if _, committed := r.Committed("evt-1"); committed || !r.Failed() || !errors.As(err, &durability) || durability.Input != "evt-1" {
					t.Fatalf("want failed flush without a commit, got %v", err)
				}
				_, again := r.Apply(t.Context(), testEnvelope(2))
				// The flush runs after the outer error passed inspection.
				// Only the log's own text for the cause is kept; no method
				// of the cause is called (ADR 0027 §6).
				for _, got := range []error{err, again} {
					inspectSafely(t, got)
					if errors.Is(got, tc.cause) || strings.Count(got.Error(), "flush: writer") != 1 {
						t.Fatalf("want only safe evidence and one diagnostic, got %v", got)
					}
				}
			})
		}
	}
}

// A second wrapper around the same failure must not duplicate the
// recorder's report or hide an independent cause (ADR 0027 §6).
func TestResumeCollapsesRepeatedRecorderFailure(t *testing.T) {
	// A flush failure is not covered: the group is flushed only after the
	// outer error passed inspection, so no handler wraps it
	// (docs/manual/engine.md, "Apply error inspection").
	for _, mode := range []string{"limit", "divergence"} {
		t.Run(mode, func(t *testing.T) {
			d := &disk{}
			limit := journal.DefaultMaxRecords
			if mode == "limit" {
				limit = 0
			}
			r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				if mode == "divergence" {
					return []event.Envelope{decisionFor(1, 0)}, nil
				}
				return nil, nil
			}), createLog(t, d), limit)
			d.failSync = mode == "flush"
			other := errors.New("handler context")
			var failure error
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, failure = r.Apply(ctx, in)
				return nil, errors.Join(failure, fmt.Errorf("wrapped: %w", failure), other)
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if !r.Failed() || failure == nil || !errors.Is(err, failure) || !errors.Is(err, other) ||
				strings.Count(err.Error(), failure.Error()) != 1 {
				t.Fatalf("want one recorder failure and handler context, got %v", err)
			}
		})
	}
}

// The original Apply limit belongs to the recorder even when its
// diagnostic tail exceeds the resume allowance (ADR 0027 §6).
func TestResumeKeepsBoundedApplyDiagnostics(t *testing.T) {
	var children []error
	for range 8 {
		children = append(children, &journal.LogReadError{})
	}
	for range 1016 {
		children = append(children, errors.New("leaf"))
	}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, errors.Join(children...)
	}), &disk{})
	err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	if _, committed := r.Committed("evt-1"); committed || !r.Failed() || err == nil {
		t.Fatal("resume did not stop before commit")
	}
	for want, count := range map[string]int{
		"LogReadError with nil cause":     8,
		"inspection limit of 1024 errors": 1,
		"inspection limit of 1032 errors": 1,
	} {
		if n := strings.Count(err.Error(), want); n != count {
			t.Errorf("got %d copies of %q, want %d", n, want, count)
		}
	}
}

type sliceMatcher []int

func (sliceMatcher) Error() string { return "slice matcher" }
func (m sliceMatcher) Is(error) bool {
	m[0]++
	panic("Is")
}

// A slice has no identity, so resume refuses it before calling Is,
// once per message (ADR 0027 §6, docs/manual/engine.md, "Apply error
// inspection").
func TestResumeRefusesSliceMatchersBeforeIs(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			inner, outer := sliceMatcher{0}, sliceMatcher{0}
			if shared {
				outer = inner
			}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return nil, inner
			}), &disk{})
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, _ = r.Apply(ctx, in)
				return nil, outer
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if _, committed := r.Committed("evt-1"); committed || !r.Failed() || err == nil ||
				strings.Count(err.Error(), "sliceMatcher in the Apply error cannot be inspected because its identity is unknown") != 1 ||
				inner[0] != 0 || outer[0] != 0 {
				t.Fatalf("calls=%d/%d, want one diagnostic, got %v", inner[0], outer[0], err)
			}
		})
	}
}

type unknownWrapper struct {
	zeroArr
	calls *int
}

func (w unknownWrapper) Unwrap() error {
	*w.calls++
	panic("unidentifiable wrapper")
}

func TestResumeRefusesUnknownErrorIdentity(t *testing.T) {
	var calls int
	for _, bad := range []error{zeroArr{}, unknownWrapper{calls: &calls}, sliceMatcher{}} {
		r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return nil, bad
		}), &disk{})
		err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
		if _, committed := r.Committed("evt-1"); committed || !r.Failed() || err == nil || strings.Count(err.Error(), "identity") != 1 || calls != 0 {
			t.Fatalf("%T: committed=%t failed=%t calls=%d err=%v", bad, committed, r.Failed(), calls, err)
		}
	}
}

type selfUnwrapSlice []int

func (selfUnwrapSlice) Error() string { return "self-unwrapping slice" }
func (s selfUnwrapSlice) Unwrap() error {
	s[0]++
	if s[0] == 1 {
		return s
	}
	return nil
}

// A slice has no identity a cycle check can use, so resume refuses it
// before calling any of its methods (ADR 0027 §6, docs/manual/engine.md,
// "Apply error inspection").
func TestResumeRefusesSelfUnwrappingSlice(t *testing.T) {
	bad := selfUnwrapSlice{0}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, bad
	}), &disk{})
	err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	if _, committed := r.Committed("evt-1"); committed || !r.Failed() || err == nil ||
		strings.Count(err.Error(), "identity is unknown") != 1 || bad[0] != 0 {
		t.Fatalf("unwraps=%d committed=%t err=%v", bad[0], committed, err)
	}
}

// Every resume walk refuses an error of unknown identity before
// unwrapping it: the outer handler's error and a writer's cause too
// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeRefusesUnknownIdentityBeforeUnwrap(t *testing.T) {
	for _, path := range []string{"outer", "writer"} {
		t.Run(path, func(t *testing.T) {
			var calls int
			d := &failingSync{}
			log, err := journal.CreateLog(d, testLogHeader())
			if err != nil {
				t.Fatal(err)
			}
			if path == "writer" {
				d.cause = unknownWrapper{calls: &calls}
			}
			// The writer path wraps a refusal, so the outer error passes
			// inspection and the flush runs.
			r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				if path == "writer" {
					return nil, errors.New("synthetic refusal")
				}
				return nil, nil
			}), log, journal.DefaultMaxRecords)
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, err := r.Apply(ctx, in)
				if path == "outer" {
					return nil, unknownWrapper{calls: &calls}
				}
				return nil, fmt.Errorf("apply: %w", err)
			})
			err = journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			// The writer's cause is flushed only after the outer error passed
			// inspection, and is never inspected (ADR 0027 §6).
			want := "identity is unknown"
			if path == "writer" {
				want = "not durable"
			}
			if err == nil || calls != 0 || !strings.Contains(err.Error(), want) {
				t.Fatalf("unwraps=%d err=%v", calls, err)
			}
		})
	}
}

// matchingLog records one input whose handler decided one decision, and
// returns the recovered log with the handler that reproduces it.
func matchingLog(t *testing.T, refusal error) (replay.Handler, journal.Recovery) {
	t.Helper()
	handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, refusal
	})
	d := &disk{}
	r := durableRecorder(t, handler, d)
	_, _ = r.Apply(t.Context(), testEnvelope(1))
	return handler, recoverLog(t, d.durable)
}

// resumeStopsWritingNothing resumes into a fresh log through the handler
// through builds and requires resume to stop for a person before any of
// the reproduced group is written, flushed or committed (ADR 0027 §6,
// docs/manual/engine.md, "Apply error inspection").
func resumeStopsWritingNothing(t *testing.T, inner replay.Handler, recovery journal.Recovery, through func(*journal.Recorder) replay.Handler) {
	t.Helper()
	d := &disk{}
	r := durableRecorder(t, inner, d)
	written, calls := d.written.Len(), len(d.calls)
	var err error
	func() {
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("resume panicked: %v", p)
			}
		}()
		err = journal.Resume(t.Context(), through(r), r, recovery)
	}()
	if err == nil || !r.Failed() {
		t.Fatalf("resume did not stop: %v", err)
	}
	if d.written.Len() != written || len(d.calls) != calls {
		t.Errorf("resume wrote %d bytes and made %d calls before stopping, want none", d.written.Len()-written, len(d.calls)-calls)
	}
	// Nothing of the rejected group is held or indexed in memory either.
	if r.Len() != 0 || len(r.Entries()) != 0 {
		t.Errorf("resume holds %d records after stopping, want none", r.Len())
	}
	for _, entry := range recovery.Entries {
		if _, ok := r.Committed(entry.Envelope.ID); ok && entry.Kind == journal.KindInput {
			t.Errorf("input %s is indexed as committed after resume stopped", entry.Envelope.ID)
		}
	}
}

// A matching group is committed only after the outer error passes
// inspection. An outer error that cannot be inspected leaves nothing.
func TestResumeCommitsAMatchingGroupOnlyAfterTheOuterErrorPasses(t *testing.T) {
	inner, recovery := matchingLog(t, nil)
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := r.Apply(ctx, in)
			return out, errors.Join(err, (*event.ProcessingFailedError)(nil))
		})
	})
}

// applyingError calls Apply while it is inspected, so inspecting it would
// supply the recorded input the handler never applied.
type applyingError struct {
	r  *journal.Recorder
	in event.Envelope
}

func (e *applyingError) Error() string {
	_, _ = e.r.Apply(context.Background(), e.in)
	return "applies while inspected"
}

func TestResumeRefusesAnApplyMadeWhileTheOuterErrorIsInspected(t *testing.T) {
	inner, recovery := matchingLog(t, nil)
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
			return nil, &applyingError{r, in}
		})
	})
}

func TestResumeRefusesASecondApplyOfAResumedInput(t *testing.T) {
	inner, recovery := matchingLog(t, nil)
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			_, _ = r.Apply(ctx, in)
			return r.Apply(ctx, in)
		})
	})
}

func TestResumeRefusesAReentrantApplyOfAResumedInput(t *testing.T) {
	_, recovery := matchingLog(t, nil)
	var r *journal.Recorder
	entered := false
	inner := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		if !entered {
			entered = true
			_, _ = r.Apply(ctx, in)
		}
		return []event.Envelope{decisionFor(in.Sequence, 0)}, nil
	})
	resumeStopsWritingNothing(t, inner, recovery, func(rec *journal.Recorder) replay.Handler {
		r = rec
		return rec
	})
}

// onceError formats once and panics on any later call.
type onceError struct{ calls *int }

func (e onceError) Error() string {
	*e.calls++
	if *e.calls > 1 {
		panic("Error called again")
	}
	return "refused once"
}

func TestResumeRefusesARefusalWhoseErrorMethodIsCalledAgain(t *testing.T) {
	_, recovery := matchingLog(t, errors.New("refused once"))
	inner := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, onceError{new(int)}
	})
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler { return r })
}

// An empty refusal text would index the reproduced group as a success.
// The log holds no refusal text, so a group recorded as a success is the
// source here.
func TestResumeRefusesARefusalWithNoText(t *testing.T) {
	_, recovery := matchingLog(t, nil)
	inner := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, errors.New("")
	})
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler { return r })
}

// A live refusal with no text would be indexed, and answered, as a
// success, so the recorder releases nothing and writes nothing.
func TestApplyRefusesALiveRefusalWithNoText(t *testing.T) {
	d := &disk{}
	r := durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, errors.New("")
	}), d)
	written := d.written.Len()
	out, err := r.Apply(t.Context(), testEnvelope(1))
	if err == nil || len(out) != 0 || !r.Failed() {
		t.Fatalf("out=%v err=%v failed=%v", out, err, r.Failed())
	}
	if d.written.Len() != written || r.Len() != 0 {
		t.Errorf("wrote %d bytes and holds %d records, want none", d.written.Len()-written, r.Len())
	}
	if _, ok := r.Committed(testEnvelope(1).ID); ok {
		t.Error("the refused input is indexed as committed")
	}
}

// applyingOnce calls Apply the first time it is formatted only, so the
// inner inspection applies the input once from inside the handler's error.
type applyingOnce struct {
	r     **journal.Recorder
	in    event.Envelope
	ended *bool
}

func (e *applyingOnce) Error() string {
	if !*e.ended {
		*e.ended = true
		_, _ = (*e.r).Apply(context.Background(), e.in)
	}
	return "applies while inspected"
}

func TestResumeRefusesAnApplyMadeWhileTheInnerErrorIsInspected(t *testing.T) {
	_, recovery := matchingLog(t, errors.New("applies while inspected"))
	var r *journal.Recorder
	ended := false
	inner := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, &applyingOnce{&r, in, &ended}
	})
	resumeStopsWritingNothing(t, inner, recovery, func(rec *journal.Recorder) replay.Handler {
		r = rec
		return rec
	})
}

// A stopping error the inner handler reports must stop resume even when
// the outer handler hides it.
func TestResumeRefusesAnInnerStopTheOuterHandlerHides(t *testing.T) {
	for name, stop := range map[string]error{
		"divergence": &journal.ResumeDivergenceError{Input: "other", Reason: "synthetic"},
		"durability": &journal.DurabilityError{Input: "other", Err: errors.New("synthetic")},
		"failure":    &event.ProcessingFailedError{InputID: "evt-1", InputType: testEnvelope(1).Type, Err: errors.New("synthetic")},
	} {
		t.Run(name, func(t *testing.T) {
			_, recovery := matchingLog(t, nil)
			inner := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(in.Sequence, 0)}, stop
			})
			resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
				return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					_, _ = r.Apply(ctx, in)
					return nil, nil
				})
			})
		})
	}
}

// A resumed group is not durable in the new log until the outer error has
// passed inspection, so Apply returns none of its decisions (ADR 0027 §4).
func TestResumeReturnsNoDecisionBeforeTheGroupIsWritten(t *testing.T) {
	inner, recovery := matchingLog(t, nil)
	d := &disk{}
	r := durableRecorder(t, inner, d)
	var seen []event.Envelope
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		out, err := r.Apply(ctx, in)
		seen = append(seen, out...)
		return out, err
	})
	if err := journal.Resume(t.Context(), through, r, recovery); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 0 {
		t.Errorf("Apply returned %d decisions before their group was written", len(seen))
	}
}

// A handler that applied the input and then returns an error that applies
// it again while inspected leaves nothing written.
func TestResumeRefusesAnApplyMadeWhileTheOuterErrorOfAStagedGroupIsInspected(t *testing.T) {
	inner, recovery := matchingLog(t, nil)
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			_, _ = r.Apply(ctx, in)
			return nil, &applyingError{r, in}
		})
	})
}

// A rejected group leaves the committed prefix as it was.
func TestResumeKeepsTheCommittedPrefixWhenALaterGroupIsRejected(t *testing.T) {
	handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, nil
	})
	source := &disk{}
	live := durableRecorder(t, handler, source)
	for n := uint64(1); n <= 2; n++ {
		if _, err := live.Apply(t.Context(), testEnvelope(n)); err != nil {
			t.Fatal(err)
		}
	}
	recovery := recoverLog(t, source.durable)
	d := &disk{}
	r := durableRecorder(t, handler, d)
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		out, err := r.Apply(ctx, in)
		if in.Sequence == 2 {
			return out, errors.Join(err, (*event.ProcessingFailedError)(nil))
		}
		return out, err
	})
	if err := journal.Resume(t.Context(), through, r, recovery); err == nil {
		t.Fatal("resume did not stop")
	}
	first, ok := r.Committed(testEnvelope(1).ID)
	if !ok || first.Refusal != "" || r.Len() != 2 {
		t.Errorf("first group committed=%v %+v, records=%d, want it alone", ok, first, r.Len())
	}
	if _, ok := r.Committed(testEnvelope(2).ID); ok {
		t.Error("the rejected input is indexed as committed")
	}
}

// An outer refusal with no text, after the inner Apply staged a matching
// group, would index the input as a success.
func TestResumeRefusesAnEmptyOuterRefusalAfterStaging(t *testing.T) {
	inner, recovery := matchingLog(t, nil)
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := r.Apply(ctx, in)
			if err != nil {
				return out, err
			}
			return out, errors.New("")
		})
	})
}

// nilStopMatch claims to be a durability failure or divergence but leaves
// the target nil.
type nilStopMatch struct{}

func (nilStopMatch) Error() string { return "claims a journal error" }
func (nilStopMatch) As(target any) bool {
	switch target.(type) {
	case **journal.DurabilityError, **journal.ResumeDivergenceError:
		return true
	}
	return false
}

func TestResumeRefusesANilJournalErrorMatchFromTheInnerHandler(t *testing.T) {
	_, recovery := matchingLog(t, errors.New("claims a journal error"))
	inner := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, nilStopMatch{}
	})
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler { return r })
}

func TestResumeRefusesANilJournalErrorMatchFromTheOuterHandler(t *testing.T) {
	inner, recovery := matchingLog(t, nil)
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := r.Apply(ctx, in)
			if err != nil {
				return out, err
			}
			return out, nilStopMatch{}
		})
	})
}

// reenteringDisk calls onSync once, from inside the first Sync after it is
// set, as a writer that applies an input while the log flushes would.
type reenteringDisk struct {
	*disk
	onSync func()
}

func (d *reenteringDisk) Sync() error {
	if hook := d.onSync; hook != nil {
		d.onSync = nil
		hook()
	}
	return d.disk.Sync()
}

// An Apply made while a resumed group is written or flushed stops resume:
// the group stays staged until its append returns (ADR 0027 §6).
func TestResumeRefusesAnApplyMadeWhileTheStagedGroupIsWritten(t *testing.T) {
	for _, failSync := range []bool{false, true} {
		resumeRefusesAnApplyDuringTheWrite(t, failSync)
	}
}

func resumeRefusesAnApplyDuringTheWrite(t *testing.T, failSync bool) {
	t.Helper()
	inner, recovery := matchingLog(t, nil)
	d := &reenteringDisk{disk: &disk{}}
	log, err := journal.CreateLog(d, testLogHeader())
	if err != nil {
		t.Fatal(err)
	}
	d.failSync = failSync
	r := journal.NewDurableRecorder(inner, log, journal.DefaultMaxRecords)
	var released []event.Envelope
	d.onSync = func() {
		released, _ = r.Apply(context.Background(), testEnvelope(2))
	}
	err = journal.Resume(t.Context(), r, r, recovery)
	if err == nil || !r.Failed() {
		t.Fatalf("resume did not stop: %v", err)
	}
	if len(released) != 0 {
		t.Errorf("the Apply made during the write released %d decisions", len(released))
	}
	if _, ok := r.Committed(testEnvelope(2).ID); ok {
		t.Error("the input applied during the write is indexed as committed")
	}
	// The original group was already being appended: a flush that succeeds
	// leaves it durable and committed. A failed flush leaves it uncommitted;
	// that it is also absent from recovery is a property of this simulated
	// disk, which drops unflushed bytes. A real disk may keep them (ADR 0027
	// §4).
	_, committed := r.Committed(testEnvelope(1).ID)
	durable := len(recoverLog(t, d.durable).Entries)
	if committed == failSync || (durable == len(recovery.Entries)) == failSync {
		t.Errorf("failSync=%t: original group committed=%t, %d durable entries", failSync, committed, durable)
	}
}

// An outer processing failure other than the one the recorder inspected
// would be returned in its place after the group is written, so resume
// stops unless the outer error still carries the inner failure (ADR 0027
// §6, ADR 0030 §3).
func TestResumeRefusesAnOuterProcessingFailureThatReplacesTheInnerOne(t *testing.T) {
	failed := &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: errors.New("synthetic failure")}
	for _, replacement := range []*event.ProcessingFailedError{
		{InputID: "other", InputType: testEnvelope(1).Type, Err: errors.New("synthetic failure")},
		{InputID: failed.InputID, InputType: failed.InputType, Refused: true, Err: errors.New("synthetic failure")},
	} {
		inner, recovery := matchingLog(t, failed)
		resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
			return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				out, err := r.Apply(ctx, in)
				if !errors.Is(err, failed) {
					return out, err
				}
				return out, replacement
			})
		})
	}
}

// The control: an outer error that wraps the inner failure is committed.
func TestResumeCommitsAnOuterErrorThatWrapsTheInnerProcessingFailure(t *testing.T) {
	failed := &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: errors.New("synthetic failure")}
	inner, recovery := matchingLog(t, failed)
	r := durableRecorder(t, inner, &disk{})
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		out, err := r.Apply(ctx, in)
		return out, fmt.Errorf("wrapped: %w", err)
	})
	err := journal.Resume(t.Context(), through, r, recovery)
	if !errors.Is(err, failed) {
		t.Fatalf("resume returned %v, want the inner failure", err)
	}
	if _, ok := r.Committed(testEnvelope(1).ID); !ok {
		t.Error("the matching group is not committed")
	}
}

// secondPanicError panics on its second formatting only, the one the
// replay engine's wrapper makes, where fmt prints the panic instead of
// propagating it.
type secondPanicError struct{ calls *int }

func (e secondPanicError) Error() string {
	*e.calls++
	if *e.calls == 2 {
		panic("Error called a second time")
	}
	return "refused once"
}

// A refusal whose message the replay engine could not format stops resume
// rather than committing under a wrapper that printed a panic (ADR 0027
// §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeRefusesARefusalThatPanicsInsideTheEngineWrapper(t *testing.T) {
	_, recovery := matchingLog(t, errors.New("refused once"))
	calls := new(int)
	inner := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(in.Sequence, 0)}, secondPanicError{calls}
	})
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		engine, err := replay.New(r)
		if err != nil {
			t.Fatal(err)
		}
		return engine
	})
}

// An outer refusal after the inner Apply succeeded would vanish from both
// the restart result and the redelivery index, so resume stops (ADR 0027
// §6).
func TestResumeRefusesAnOuterRefusalAfterASuccessfulInnerApply(t *testing.T) {
	inner, recovery := matchingLog(t, nil)
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := r.Apply(ctx, in)
			if err != nil {
				return out, err
			}
			return out, errors.New("refused")
		})
	})
}

// ownPanicError panics on its second formatting with its own message, so
// fmt's panic diagnostic in the replay engine's wrapper still contains it.
type ownPanicError struct{ calls *int }

func (e ownPanicError) Error() string {
	*e.calls++
	if *e.calls == 2 {
		panic("refused once")
	}
	return "refused once"
}

// The outer text must be the refusal as inspected, alone or after a
// wrapper's ": " prefix. Text that merely contains it, such as a panic
// diagnostic quoting it or a changed refusal, stops resume (ADR 0027 §6).
func TestResumeRefusesAnOuterTextThatOnlyContainsTheRefusal(t *testing.T) {
	t.Run("engine wrapper panic quoting the refusal", func(t *testing.T) {
		_, recovery := matchingLog(t, errors.New("refused once"))
		calls := new(int)
		inner := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
			return []event.Envelope{decisionFor(in.Sequence, 0)}, ownPanicError{calls}
		})
		resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
			engine, err := replay.New(r)
			if err != nil {
				t.Fatal(err)
			}
			return engine
		})
	})
	t.Run("changed refusal containing the original", func(t *testing.T) {
		inner, recovery := matchingLog(t, errors.New("refused once"))
		resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
			return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				out, err := r.Apply(ctx, in)
				return out, fmt.Errorf("%w and more", err)
			})
		})
	})
}

// The control: the replay engine's wrapper around a refusal it formatted
// cleanly commits the group with the refusal as inspected.
func TestResumeCommitsARefusalTheEngineWrapperFormatted(t *testing.T) {
	inner, recovery := matchingLog(t, errors.New("refused once"))
	r := durableRecorder(t, inner, &disk{})
	engine, err := replay.New(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Resume(t.Context(), engine, r, recovery); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.Committed(testEnvelope(1).ID); !ok || got.Refusal != "refused once" {
		t.Errorf("committed=%v %+v, want the refusal as inspected", ok, got)
	}
}

// A staged processing failure changed behind a wrapper that already
// formatted it would commit a group validated for another outcome, so
// resume stops (ADR 0030 §3).
func TestResumeRefusesAProcessingFailureChangedAfterStaging(t *testing.T) {
	for name, change := range map[string]func(*event.ProcessingFailedError){
		"refused":    func(f *event.ProcessingFailedError) { f.Refused = true },
		"input id":   func(f *event.ProcessingFailedError) { f.InputID = "other" },
		"input type": func(f *event.ProcessingFailedError) { f.InputType = "other" },
		"cause":      func(f *event.ProcessingFailedError) { f.Err = errors.New("synthetic failure") },
	} {
		t.Run(name, func(t *testing.T) {
			failed := &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: errors.New("synthetic failure")}
			inner, recovery := matchingLog(t, failed)
			resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
				return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					out, err := r.Apply(ctx, in)
					wrapped := fmt.Errorf("wrapped: %w", err)
					change(failed)
					return out, wrapped
				})
			})
		})
	}
}

// mutableCause is a processing-failure cause whose message can change in
// place, keeping its identity.
type mutableCause struct{ message string }

func (e *mutableCause) Error() string { return e.message }

// A wrapper can cache the failure's text and then change the cause in
// place: the outer text still states the refusal and the cause keeps its
// identity, but the failure no longer reads as it did when the group was
// staged, so resume stops before the group is written (ADR 0030 §3).
func TestResumeRefusesAProcessingFailureWhoseCauseChangedInPlace(t *testing.T) {
	cause := &mutableCause{message: "synthetic failure"}
	failed := &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: cause}
	inner, recovery := matchingLog(t, failed)
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := r.Apply(ctx, in)
			wrapped := fmt.Errorf("wrapped: %w", err)
			cause.message = "a different failure"
			return out, wrapped
		})
	})
}

// shiftingCause is a processing-failure cause whose message, once
// shifting, is different at every call.
type shiftingCause struct {
	shifting bool
	calls    int
}

func (e *shiftingCause) Error() string {
	if !e.shifting {
		return "synthetic failure"
	}
	e.calls++
	return fmt.Sprintf("synthetic failure %d", e.calls)
}

// A wrapper that cached its text can carry the same failure twice while
// the cause reads differently at each call, so neither the staging walk
// nor the outer walk proves the failure's text. Two unproven texts are
// not a match: resume stops before the group is written, flushed or
// committed (ADR 0030 §3).
func TestResumeRefusesAProcessingFailureWhoseTextIsUnproven(t *testing.T) {
	cause := &shiftingCause{}
	failed := &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: cause}
	cached := fmt.Errorf("%w / %w", failed, failed)
	inner, recovery := matchingLog(t, cached)
	cause.shifting = true
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			return r.Apply(ctx, in)
		})
	})
}

// firstMatch keeps the wrapped error's text and tree but makes its own As
// select match, so errors.As finds match first.
type firstMatch struct {
	error
	match *event.ProcessingFailedError
}

func (e firstMatch) Unwrap() error { return e.error }

func (e firstMatch) As(target any) bool {
	failed, ok := target.(**event.ProcessingFailedError)
	if ok {
		*failed = e.match
	}
	return ok
}

// The first processing failure is authoritative (ADR 0030 §3), so an
// outer error whose first failure differs from the inner one's stops
// resume even when it carries the same failures.
func TestResumeRefusesAnOuterErrorWithADifferentFirstFailure(t *testing.T) {
	first := &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: errors.New("synthetic first")}
	second := &event.ProcessingFailedError{InputID: testEnvelope(1).ID, InputType: testEnvelope(1).Type, Err: errors.New("synthetic second")}
	inner, recovery := matchingLog(t, errors.Join(first, second))
	resumeStopsWritingNothing(t, inner, recovery, func(r *journal.Recorder) replay.Handler {
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := r.Apply(ctx, in)
			return out, firstMatch{err, second}
		})
	})
}
