package journal_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

type cyclicCause struct {
	next  error
	calls int
}

func (e *cyclicCause) Error() string { return "cycle" }

func (e *cyclicCause) Unwrap() error {
	e.calls++
	// Break a missed cycle before it can exhaust the test process's stack.
	if e.calls > 1 {
		return nil
	}
	return e.next
}

func TestApplyErrorInspectionBounds(t *testing.T) {
	cycle := &cyclicCause{}
	cycle.next = &event.ProcessingFailedError{Err: cycle}
	deep := errors.New("leaf")
	for range 63 {
		deep = fmt.Errorf("wrap: %w", deep)
	}
	shared := errors.New("shared")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"cycle", errors.Join(cycle, shared), "cycle"},
		{"past_limit", fmt.Errorf("wrap: %w", deep), "depth"},
		{"at_limit", deep, ""},
		{"shared", errors.Join(shared, shared), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := journal.NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(1, 0)}, tc.err
			}))
			out, err := r.Apply(t.Context(), testEnvelope(1))
			_, committed := r.Committed("evt-1")
			if tc.want == "" {
				if r.Failed() || !committed || len(out) != 1 || !errors.Is(err, tc.err) {
					t.Fatalf("lost valid refusal: %v", err)
				}
				return
			}
			if !r.Failed() || committed || out != nil || err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, tc.err) {
				t.Fatalf("failed=%t committed=%t released=%d err=%v", r.Failed(), committed, len(out), err)
			}
			if tc.name == "cycle" && (cycle.calls != 1 || errors.Is(err, cycle) || !errors.Is(err, shared)) {
				t.Fatalf("unwrap calls=%d, want only safe sibling: %v", cycle.calls, err)
			}
		})
	}
}

type panicAs struct {
	error
	target any
}

func (e panicAs) As(target any) bool {
	if reflect.TypeOf(target) == reflect.TypeOf(e.target) {
		panic("As")
	}
	return false
}

type panicIs struct{ error }

func (panicIs) Is(error) bool { panic("Is") }

// An invalid custom match must stop even exempt inputs and a counted
// failure with an otherwise valid version 2 mark (ADR 0030 §3).
func TestRecorderRejectsUnsafeErrorMethods(t *testing.T) {
	steps := fatalSteps(t, "fill", "first", "counted")
	opening, marked := steps[0], steps[1]
	unmarked := stateStep{in: testEnvelope(1), prefix: []event.Envelope{decisionFor(1, 0)}}
	plain := errors.New("handler")
	bad := &event.ProcessingFailedError{InputID: marked.in.ID, InputType: marked.in.Type, Err: (*json.SyntaxError)(nil)}
	for _, tc := range []struct {
		name string
		step stateStep
		err  error
		want string
	}{
		{"nil_opening", opening, processingFailureAs{plain, nil}, "nil processing failure"},
		{"nil_unmarked", unmarked, processingFailureAs{plain, nil}, "nil processing failure"},
		{"nil_after_match", marked, errors.Join(marked.err, processingFailureAs{plain, nil}), "nil processing failure"},
		{"unprintable_cause", marked, processingFailureAs{plain, bad}, "cannot be inspected"},
		{"as_processing", unmarked, panicAs{plain, new(*event.ProcessingFailedError)}, "cannot be inspected"},
		{"as_durability", opening, panicAs{plain, new(*journal.DurabilityError)}, "cannot be inspected"},
		{"as_divergence", opening, panicAs{plain, new(*journal.ResumeDivergenceError)}, "cannot be inspected"},
		{"is", opening, panicIs{plain}, "cannot be inspected"},
	} {
		for _, mode := range []string{"memory", "plain", "writer", "resume_plain", "resume_writer"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("unsafe error method escaped: %v", p)
					}
				}()
				sibling := errors.New("sibling")
				handler := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					return tc.step.prefix, errors.Join(tc.err, sibling)
				})
				d := &disk{}
				r := journal.NewRecorder(handler)
				if mode != "memory" {
					r = recorderForMode(t, handler, d, strings.HasSuffix(mode, "writer"))
				}
				before := len(d.calls)
				var out []event.Envelope
				var err error
				if strings.HasPrefix(mode, "resume") {
					recovery := journal.Recovery{Header: testLogHeader(), Entries: expectedGroup(tc.step, nil, tc.step.prefix)}
					err = journal.Resume(t.Context(), r, r, recovery)
				} else {
					out, err = r.Apply(t.Context(), tc.step.in)
				}
				_, committed := r.Committed(tc.step.in.ID)
				if out != nil || !r.Failed() || committed || len(d.calls) != before {
					t.Fatalf("released=%d failed=%t committed=%t log calls=%d", len(out), r.Failed(), committed, len(d.calls)-before)
				}
				check := func(err error) {
					t.Helper()
					var failed *event.ProcessingFailedError
					var divergence *journal.ResumeDivergenceError
					// After a panic no error is kept, the sibling included.
					keepSibling := tc.want != "cannot be inspected"
					if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, tc.err) || errors.Is(err, sibling) != keepSibling ||
						errors.As(err, &divergence) || errors.As(err, &failed) && (failed == nil || failed == bad) {
						t.Fatalf("unsafe error or missing diagnostic: %v", err)
					}
				}
				check(err)
				_, err = r.Apply(t.Context(), tc.step.in)
				check(err)
			})
		}
	}
}

// Resume classifies the error after the recorder has already inspected
// it. A second call must not lose the stamp failure's divergence (ADR 0027 §6).
type repeatAs struct {
	error
	seen bool
}

func (e *repeatAs) As(target any) bool {
	if _, ok := target.(**journal.ResumeDivergenceError); ok {
		if e.seen {
			panic("repeated As")
		}
		e.seen = true
	}
	return false
}

func TestResumeRejectsPanickingSecondAs(t *testing.T) {
	handlerErr := &repeatAs{error: errors.New("handler")}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return invalidGroup(1), handlerErr
	}), &disk{})
	err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	var divergence *journal.ResumeDivergenceError
	if !r.Failed() || !errors.As(err, &divergence) || errors.Is(err, handlerErr) || !strings.Contains(err.Error(), "cannot be inspected") {
		t.Fatalf("failed=%t err=%v", r.Failed(), err)
	}
}

// fanOut is non-comparable, so the cycle check skips it, and it unwraps to
// itself twice: without a cap on total nodes the walk doubles at every
// level up to the depth bound (ADR 0030 §3).
type fanOut struct{ self []error }

func (e fanOut) Error() string   { return "fan-out" }
func (e fanOut) Unwrap() []error { return []error{e.self[0], e.self[0]} }

func TestApplyErrorInspectionBoundsTotalNodes(t *testing.T) {
	e := fanOut{self: make([]error, 1)}
	e.self[0] = e
	r := journal.NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(1, 0)}, e
	}))
	out, err := r.Apply(t.Context(), testEnvelope(1))
	if !r.Failed() || out != nil || err == nil || strings.Count(err.Error(), "exceeds inspection limit of 1024 errors, so it cannot be inspected") != 1 {
		t.Fatalf("failed=%t released=%d err=%.300v", r.Failed(), len(out), err)
	}
}

// secondAsPanics passes its first As call and panics on every later one.
type secondAsPanics struct {
	error
	calls int
}

func (e *secondAsPanics) As(target any) bool {
	if _, ok := target.(**event.ProcessingFailedError); ok {
		e.calls++
		if e.calls > 1 {
			panic("second As")
		}
	}
	return false
}

type countingIs struct {
	error
	calls int
}

func (e *countingIs) Is(error) bool {
	e.calls++
	return false
}

// The recorder inspects each occurrence of a shared error (ADR 0027 §6,
// ADR 0030 §3).
func TestApplyErrorInspectsSharedWrapperOnEveryVisit(t *testing.T) {
	plain := &cyclicCause{next: errors.New("cause")}
	matcher := &countingIs{error: errors.New("handler")}
	applyErr := errors.Join(plain, plain, matcher, matcher)
	r := journal.NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(1, 0)}, applyErr
	}))
	out, err := r.Apply(t.Context(), testEnvelope(1))
	_, committed := r.Committed("evt-1")
	if plain.calls != 2 || matcher.calls != 2 || r.Failed() || !committed || len(out) != 1 || any(err) != any(applyErr) {
		t.Fatalf("Unwrap calls=%d Is calls=%d failed=%t committed=%t released=%d err=%v", plain.calls, matcher.calls, r.Failed(), committed, len(out), err)
	}
	var failed *event.ProcessingFailedError
	if errors.As(err, &failed) {
		t.Fatalf("unexpected processing failure: %v", failed)
	}
}

type secondUnwrapPanics struct {
	error
	calls int
}

func (e *secondUnwrapPanics) Unwrap() error {
	e.calls++
	if e.calls > 1 {
		panic("second Unwrap")
	}
	return e.error
}

type secondMultiUnwrapPanics struct{ secondUnwrapPanics }

func (e *secondMultiUnwrapPanics) Unwrap() []error {
	return []error{e.secondUnwrapPanics.Unwrap()}
}

// Shared branches must pass the same inspection on every path before
// the recorder appends or releases a group (ADR 0027, ADR 0030 §3).
func TestApplyErrorRejectsUnsafeSharedBranches(t *testing.T) {
	leaf := errors.New("cause")
	sibling := errors.New("sibling")
	var matcher error = &secondAsPanics{error: leaf}
	parent := fmt.Errorf("ctx: %w", matcher)
	single := &secondUnwrapPanics{error: leaf}
	multi := &secondMultiUnwrapPanics{secondUnwrapPanics{error: leaf}}

	// Nine joins expand two initial errors to 1535 visits.
	var expanded error = &event.ProcessingFailedError{InputID: "evt-1", InputType: testEnvelope(1).Type, Err: leaf}
	for range 9 {
		expanded = errors.Join(expanded, expanded)
	}
	// The outer join puts the shared wrapper at depth 64 and its cause at 65.
	shared := fmt.Errorf("shared: %w", leaf)
	deep := shared
	for range 62 {
		deep = fmt.Errorf("wrap: %w", deep)
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"wrapped_as", errors.Join(parent, parent, sibling), "cannot be inspected"},
		{"unwrap", errors.Join(single, single), "cannot be unwrapped"},
		{"multi_unwrap", errors.Join(multi, multi), "cannot be unwrapped"},
		{"expanded", expanded, "exceeds inspection limit of 1024 errors"},
		{"shallow_first", errors.Join(shared, deep), "exceeds inspection depth 64"},
		{"deep_first", errors.Join(deep, shared), "exceeds inspection depth 64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &disk{}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(1, 0)}, tc.err
			}), d)
			before := len(d.calls)
			out, err := r.Apply(t.Context(), testEnvelope(1))
			_, committed := r.Committed("evt-1")
			if !r.Failed() || committed || out != nil || len(d.calls) != before || len(r.Entries()) != 0 ||
				err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("failed=%t committed=%t released=%d log calls=%d err=%.300v", r.Failed(), committed, len(out), len(d.calls)-before, err)
			}
			if tc.name == "wrapped_as" && errors.Is(err, sibling) {
				t.Fatalf("kept a sibling after a panic: %v", err)
			}
		})
	}
}

func TestApplyErrorRejectsSharedPanickingAsBeforeCommit(t *testing.T) {
	sibling := errors.New("sibling")
	w := &secondAsPanics{error: errors.New("handler")}
	d := &disk{}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(1, 0)}, errors.Join(w, w, sibling)
	}), d)
	before := len(d.calls)
	out, err := r.Apply(t.Context(), testEnvelope(1))
	_, committed := r.Committed("evt-1")
	if w.calls != 2 || !r.Failed() || committed || out != nil || len(d.calls) != before ||
		errors.Is(err, sibling) || !strings.Contains(err.Error(), "cannot be inspected") {
		t.Fatalf("As calls=%d failed=%t committed=%t released=%d log calls=%d err=%v", w.calls, r.Failed(), committed, len(out), len(d.calls)-before, err)
	}
}

func leaves(n int) error {
	errs := make([]error, n)
	for i := range errs {
		errs[i] = fmt.Errorf("leaf %d", i)
	}
	return errors.Join(errs...)
}

// The node budget is 1024 errors in the whole tree. A tree that fits
// exactly is kept; one more error, even a match a custom As supplies after
// the budget is spent, is refused as uninspectable (ADR 0030 §3).
func TestApplyErrorNodeBudgetBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"at_limit", leaves(1023), ""},
		{"at_limit_trailing_nil", errors.Join(leaves(1021), &cyclicCause{}), ""},
		{"past_limit", leaves(1024), "exceeds inspection limit"},
		{"as_match_past_limit", processingFailureAs{leaves(1022), &event.ProcessingFailedError{Err: errors.New("outside")}}, "exceeds inspection limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := journal.NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(1, 0)}, tc.err
			}))
			_, err := r.Apply(t.Context(), testEnvelope(1))
			if tc.want == "" {
				if r.Failed() || !errors.Is(err, tc.err) {
					t.Fatalf("lost valid refusal: %v", err)
				}
				return
			}
			if !r.Failed() || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Count(err.Error(), tc.want) != 1 {
				t.Fatalf("failed=%t err=%.300v", r.Failed(), err)
			}
		})
	}
}

func wrapChain(depth int) error {
	err := errors.New("leaf")
	for range depth - 1 {
		err = fmt.Errorf("wrap: %w", err)
	}
	return err
}

// A refusal accepted at either inspection limit is replayable through
// the production replay engine, which wraps the error once more, and
// the run continues past it (ADR 0027 §6, ADR 0030 §3).
func TestResumeReplaysLimitRefusalThroughEngine(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"node_limit", leaves(1023)},
		{"depth_limit", wrapChain(64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.Sequence == 1 {
					return []event.Envelope{decisionFor(1, 0)}, tc.err
				}
				return []event.Envelope{decisionFor(in.Sequence, 0)}, nil
			})
			d := &disk{}
			r := durableRecorder(t, handler, d)
			engine, err := replay.New(r)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Apply(t.Context(), testEnvelope(1)); r.Failed() || !errors.Is(err, tc.err) {
				t.Fatalf("limit refusal not accepted: failed=%t err=%.200v", r.Failed(), err)
			}
			if _, err := engine.Apply(t.Context(), testEnvelope(2)); err != nil {
				t.Fatal(err)
			}
			resumed := durableRecorder(t, handler, &disk{})
			through, err := replay.New(resumed)
			if err != nil {
				t.Fatal(err)
			}
			if err := journal.Resume(t.Context(), through, resumed, recoverLog(t, d.durable)); err != nil || resumed.Failed() {
				t.Fatalf("resume stopped on a reproduced refusal: %.300v", err)
			}
			if _, err := through.Apply(t.Context(), testEnvelope(3)); err != nil {
				t.Fatalf("next input after resume: %v", err)
			}
		})
	}
}

// A disk failure on a reproduced group whose refusal sits at the node
// limit stays discoverable after resume reinspects the recorder's
// failure (ADR 0027 §6).
func TestResumeKeepsDurabilityFailureBehindLimitRefusal(t *testing.T) {
	handlerErr := leaves(1023)
	handler := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(1, 0)}, handlerErr
	})
	d := &disk{}
	r := durableRecorder(t, handler, d)
	if _, err := r.Apply(t.Context(), testEnvelope(1)); r.Failed() || !errors.Is(err, handlerErr) {
		t.Fatalf("limit refusal not accepted: %.200v", err)
	}
	failing := &disk{}
	resumed := durableRecorder(t, handler, failing)
	failing.failSync = true
	err := journal.Resume(t.Context(), resumed, resumed, recoverLog(t, d.durable))
	var durability *journal.DurabilityError
	if !resumed.Failed() || !errors.As(err, &durability) || !errors.Is(err, errSync) {
		t.Fatalf("disk failure lost on resume: %.300v", err)
	}
}

// zeroArr is a zero-length array of an uncomparable element type: reflect
// reports it comparable, but == on it panics and it cannot be a map key.
type zeroArr [0]struct{ B []byte }

func (zeroArr) Error() string { return "zero-length uncomparable array" }

// A handler error that == cannot compare or hash, beside a typed nil, is
// refused on Apply and on resume, never a panic (ADR 0027 §6, ADR 0030 §3).
func TestApplyErrorRefusesUncomparableValueWithoutPanic(t *testing.T) {
	handlerErr := errors.Join(zeroArr{}, (*journal.DurabilityError)(nil))
	handler := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, handlerErr
	})
	check := func(t *testing.T, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "nil *journal.DurabilityError in Apply error") {
			t.Fatalf("want a refusal naming the nil durability failure, got %v", err)
		}
	}
	t.Run("apply", func(t *testing.T) {
		r := durableRecorder(t, handler, &disk{})
		_, err := r.Apply(t.Context(), testEnvelope(1))
		check(t, err)
		if !r.Failed() {
			t.Fatal("recorder kept recording after the refusal")
		}
	})
	t.Run("resume", func(t *testing.T) {
		r := durableRecorder(t, handler, &disk{})
		err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
		check(t, err)
		if !r.Failed() {
			t.Fatal("recorder kept recording after the refusal")
		}
	})
	t.Run("resume_handler", func(t *testing.T) {
		r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return nil, nil
		}), &disk{})
		err := journal.Resume(t.Context(), handler, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
		check(t, err)
	})
}

// selfZeroArr is a zeroArr whose Unwrap returns a value of its own type,
// so a cycle check that compares it with == panics.
type selfZeroArr [0]struct{ B []byte }

func (selfZeroArr) Error() string   { return "self-unwrapping zero-length array" }
func (e selfZeroArr) Unwrap() error { return e }

type selfPointer struct{}

func (*selfPointer) Error() string   { return "self-unwrapping pointer" }
func (e *selfPointer) Unwrap() error { return e }

// A self-unwrapping error stops recording with a bounded diagnostic on
// Apply and on resume, whether == can compare it or not, and never
// panics (ADR 0027 §6, ADR 0030 §3).
func TestApplyErrorRefusesSelfUnwrappingErrorWithoutPanic(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"value", selfZeroArr{}, "exceeds inspection depth"},
		{"pointer", &selfPointer{}, "cycle through *journal_test.selfPointer"},
	} {
		handler := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return nil, tc.err
		})
		check := func(t *testing.T, r *journal.Recorder, err error) {
			t.Helper()
			if !r.Failed() || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("failed=%t, want a refusal containing %q, got %v", r.Failed(), tc.want, err)
			}
		}
		t.Run(tc.name+"/apply", func(t *testing.T) {
			r := durableRecorder(t, handler, &disk{})
			_, err := r.Apply(t.Context(), testEnvelope(1))
			check(t, r, err)
		})
		t.Run(tc.name+"/resume", func(t *testing.T) {
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return nil, nil
			}), &disk{})
			err := journal.Resume(t.Context(), handler, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if tc.name == "value" {
				// Resume refuses an unknown identity before unwrapping it.
				tc.want = "identity is unknown"
			}
			check(t, r, err)
		})
	}
}

// An error that passes inspection once and panics the next time is
// removed everywhere it appears: after a panic no error is kept, so a
// caller's later errors.As cannot panic (ADR 0027 §6, ADR 0030 §3).
func TestApplyErrorDropsEveryOccurrenceOfAnUnsafeError(t *testing.T) {
	plain := errors.New("handler")
	shared := &repeatAs{error: plain}
	sibling := errors.New("sibling")
	r := journal.NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{decisionFor(1, 0)}, errors.Join(fmt.Errorf("wrap: %w", error(shared)), sibling, shared)
	}))
	_, err := r.Apply(t.Context(), testEnvelope(1))
	if !r.Failed() || err == nil || !strings.Contains(err.Error(), "*journal_test.repeatAs in the Apply error cannot be inspected") {
		t.Fatalf("failed=%t err=%v, want an inspection diagnostic", r.Failed(), err)
	}
	var divergence *journal.ResumeDivergenceError
	func() {
		defer func() {
			if recover() != nil {
				t.Fatalf("errors.As panicked on the recorder's error %v", err)
			}
		}()
		errors.As(err, &divergence)
	}()
	if errors.Is(err, sibling) || strings.Contains(err.Error(), "wrap:") {
		t.Fatalf("want only the diagnostic, got %v", err)
	}
}

// A wrapper can unwrap to a panicking child once and to nothing after.
// The failure stands although the wrapper next unwraps to nothing, so
// the group is neither committed nor released, on Apply or on Resume
// (ADR 0027 §6).
func TestApplyErrorKeepsFirstWalkFailureWhenUnsafeChildDisappears(t *testing.T) {
	step := stateStep{in: testEnvelope(1), prefix: []event.Envelope{decisionFor(1, 0)}}
	for _, mode := range []string{"apply", "resume"} {
		t.Run(mode, func(t *testing.T) {
			wrapper := &cyclicCause{next: panicIs{errors.New("child")}}
			handler := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return step.prefix, wrapper
			})
			d := &disk{}
			r := recorderForMode(t, handler, d, false)
			before := len(d.calls)
			var out []event.Envelope
			var err error
			if mode == "resume" {
				err = journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: expectedGroup(step, nil, step.prefix)})
			} else {
				out, err = r.Apply(t.Context(), step.in)
			}
			_, committed := r.Committed(step.in.ID)
			if out != nil || !r.Failed() || committed || len(d.calls) != before || err == nil || !strings.Contains(err.Error(), "cannot be inspected") {
				t.Fatalf("released=%d failed=%t committed=%t log calls=%d err=%v", len(out), r.Failed(), committed, len(d.calls)-before, err)
			}
		})
	}
}

// panicOnCall panics on exactly one Is call and passes on the others.
type panicOnCall struct {
	error
	at, calls int
}

func (e *panicOnCall) Is(error) bool {
	e.calls++
	if e.calls == e.at {
		panic("Is")
	}
	return false
}

// Resume reinspects the recorder's failure after classifying the handler
// error. An error that panicked in the first walk is not kept by the
// second, even if it passes there (ADR 0027 §6).
func TestResumeDropsErrorThatPanickedInAnEarlierWalk(t *testing.T) {
	for at := 1; at <= 8; at++ {
		t.Run(fmt.Sprint(at), func(t *testing.T) {
			handlerErr := &panicOnCall{error: errors.New("handler"), at: at}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return invalidGroup(1), handlerErr
			}), &disk{})
			err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if handlerErr.calls >= at && errors.Is(err, handlerErr) {
				t.Fatalf("calls=%d kept an error that panicked: %v", handlerErr.calls, err)
			}
		})
	}
}

// laterPanic is comparable and passes its first Is calls, then panics
// from call at onwards.
type laterPanic struct {
	error
	at, calls int
	panicked  *bool
}

func (e *laterPanic) Is(error) bool {
	e.calls++
	if e.calls >= e.at {
		*e.panicked = true
		panic("Is")
	}
	return false
}

// evenPanic cannot be compared with == and panics on every second Is call.
type evenPanic struct {
	calls    *int
	panicked *bool
	_        []byte
}

func (evenPanic) Error() string { return "even panic" }
func (e evenPanic) Is(error) bool {
	*e.calls++
	if *e.calls%2 == 0 {
		*e.panicked = true
		panic("Is")
	}
	return false
}

// inspectSafely fails the test if errors.Is or errors.As on err panics.
func inspectSafely(t *testing.T, err error) {
	t.Helper()
	defer func() {
		if recover() != nil {
			t.Fatalf("inspecting the returned error panicked: %.300v", err)
		}
	}()
	errors.Is(err, journal.ErrProcessingFailed)
	errors.As(err, new(*journal.ResumeDivergenceError))
}

// Once inspection meets an error that panics, resume keeps neither the
// recorder's failure nor the handler's error that held it, whatever the
// handler path wraps or adds: only diagnostics are returned, so a
// caller's errors.Is or errors.As cannot reach it (ADR 0027 §6). An
// error that never panicked during inspection is outside this check.
func TestResumeReturnsNoErrorThatPanicked(t *testing.T) {
	for _, shape := range []string{"recorder", "wrapped", "joined", "separate"} {
		for _, kind := range []string{"comparable", "uncomparable"} {
			for at := 1; at <= 6; at++ {
				t.Run(fmt.Sprintf("%s/%s/%d", shape, kind, at), func(t *testing.T) {
					var panicked bool
					var bad error = &laterPanic{error: errors.New("handler"), at: at, panicked: &panicked}
					if kind == "uncomparable" {
						if at > 2 {
							t.Skip("the even-call matcher has no threshold")
						}
						calls := at - 1
						bad = evenPanic{calls: &calls, panicked: &panicked}
					}
					r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
						return invalidGroup(1), bad
					}), &disk{})
					var through replay.Handler = r
					switch shape {
					case "wrapped":
						through = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
							out, err := r.Apply(ctx, in)
							if err != nil {
								err = fmt.Errorf("apply: %w", err)
							}
							return out, err
						})
					case "joined":
						through = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
							out, err := r.Apply(ctx, in)
							return out, errors.Join(err, bad)
						})
					case "separate":
						through = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
							out, _ := r.Apply(ctx, in)
							return out, bad
						})
					}
					err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
					if !r.Failed() || err == nil {
						t.Fatalf("failed=%t err=%v, want resume to stop", r.Failed(), err)
					}
					if !panicked {
						t.Skip("the error never panicked during inspection")
					}
					inspectSafely(t, err)
					_, again := r.Apply(t.Context(), testEnvelope(2))
					inspectSafely(t, again)
				})
			}
		}
	}
}

// hidingWrap unwraps to its child on odd calls and to nothing on even
// ones.
type hidingWrap struct {
	child error
	calls int
}

func (e *hidingWrap) Error() string { return "hiding" }
func (e *hidingWrap) Unwrap() error {
	e.calls++
	if e.calls%2 == 1 {
		return e.child
	}
	return nil
}

// When reinspecting the recorder's failure on resume meets an error that
// panics, the handler's separate error may hold that error too, by any
// path and however it unwraps next time. Resume keeps none of the
// handler's error, only the recorder's report, so a caller's errors.Is
// or errors.As cannot reach it, now or on a later Apply (ADR 0027 §6).
func TestResumeKeepsNoHandlerErrorAfterTheRecorderFailurePanics(t *testing.T) {
	for _, shape := range []string{"shared", "hidden"} {
		t.Run(shape, func(t *testing.T) {
			var panicked bool
			var inner, outer error
			switch shape {
			case "shared":
				a := &laterPanic{error: errors.New("a"), at: 2, panicked: &panicked}
				b := &laterPanic{error: errors.New("b"), at: 5, panicked: &panicked}
				inner, outer = errors.Join(a, b), b
			case "hidden":
				m := &laterPanic{error: errors.New("matcher"), at: 3, panicked: &panicked}
				inner, outer = m, &hidingWrap{child: m}
			}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return invalidGroup(1), inner
			}), &disk{})
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				out, _ := r.Apply(ctx, in)
				return out, outer
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if !r.Failed() || err == nil || !panicked {
				t.Fatalf("failed=%t panicked=%t err=%v, want resume to stop after a panic", r.Failed(), panicked, err)
			}
			for range 4 {
				inspectSafely(t, err)
			}
			_, again := r.Apply(t.Context(), testEnvelope(2))
			inspectSafely(t, again)
		})
	}
}
