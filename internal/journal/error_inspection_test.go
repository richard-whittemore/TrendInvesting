package journal

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

func TestResumePreservesConstructionErrorWithNilLog(t *testing.T) {
	type promotedWriter struct{ AccountStateWriter }
	for _, tc := range []struct {
		name    string
		handler replay.Handler
		want    error
	}{
		{"promoted writer", promotedWriter{}, ErrAccountStateRecorderRequired},
		{"typed nil handler", (*Recorder)(nil), errNoHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewDurableRecorder(tc.handler, nil, DefaultMaxRecords)
			if err := Resume(t.Context(), r, r, Recovery{}); !errors.Is(err, tc.want) {
				t.Errorf("Resume() = %v, want cause %v", err, tc.want)
			}
		})
	}
}

func TestNilJournalErrorReceivers(t *testing.T) {
	type wrappedError interface {
		error
		Unwrap() error
	}
	for _, tc := range []struct {
		err  wrappedError
		want string
	}{
		{(*LogFailedError)(nil), "journal: nil log failure"},
		{(*LogReadError)(nil), "journal: nil log read error"},
		{(*DurabilityError)(nil), "journal: nil durability error"},
	} {
		if got := tc.err.Error(); got != tc.want {
			t.Errorf("%T.Error() = %q, want %q", tc.err, got, tc.want)
		}
		if got := tc.err.Unwrap(); got != nil {
			t.Errorf("%T.Unwrap() = %v, want nil", tc.err, got)
		}
	}
}

type preferredFailure struct {
	error
	match *event.ProcessingFailedError
}

func (e preferredFailure) Unwrap() error { return e.error }

func (e preferredFailure) As(target any) bool {
	failed, ok := target.(**event.ProcessingFailedError)
	if ok {
		*failed = e.match
	}
	return ok
}

// The first match supplies the refusal reason (ADR 0030 §3). As takes
// precedence over Unwrap even when it selects a later child.
func TestInspectBranchMovesExistingAsMatchToFront(t *testing.T) {
	first := &event.ProcessingFailedError{Err: errors.New("first")}
	second := &event.ProcessingFailedError{Err: errors.New("second")}
	third := &event.ProcessingFailedError{Err: errors.New("third")}
	last := &event.ProcessingFailedError{Err: errors.New("last")}
	err := preferredFailure{errors.Join(first, second, third, last), third}

	_, got, problem := new(errorWalk).inspectApplyError(event.Envelope{}, err)
	if problem != nil {
		t.Fatal(problem)
	}
	want := []*event.ProcessingFailedError{third, first, second, last}
	if !slices.Equal(got, want) {
		t.Errorf("failures = %v, want %v", got, want)
	}
}

func TestResumeErrorPreservesWrappedDurabilityError(t *testing.T) {
	cause := errors.New("flush failed")
	applyErr := fmt.Errorf("apply: %w", &DurabilityError{Input: "evt-1", Err: cause})
	var r Recorder
	got := r.resumeError(event.Envelope{ID: "evt-1"}, applyErr)
	if any(got) != any(applyErr) {
		t.Errorf("resumeError = %p, want original Apply error %p", got, applyErr)
	}
	if !errors.Is(got, cause) {
		t.Errorf("resumeError = %v, want cause %v", got, cause)
	}
}

type panicMatcher struct{ error }

func (panicMatcher) As(any) bool   { panic("unexpected As") }
func (panicMatcher) Is(error) bool { panic("unexpected Is") }

func TestResumeErrorKeepsRecorderFailureOnce(t *testing.T) {
	failure := errors.New("recording stopped")
	wrapped := fmt.Errorf("apply: %w", failure)
	// The recorder's failure may hold the error that panicked, so
	// neither error is kept, only the diagnostic (ADR 0027 §6).
	t.Run("panicking_matcher", func(t *testing.T) {
		r := Recorder{failed: failure}
		unsafe := errors.Join(panicMatcher{errors.New("other")}, wrapped)
		got := r.resumeError(event.Envelope{ID: "evt-1"}, unsafe)
		if any(got) == any(unsafe) || errors.Is(got, failure) || errors.As(got, new(*DurabilityError)) ||
			!strings.Contains(got.Error(), "cannot be inspected") {
			t.Fatalf("want only an inspection diagnostic, got %v", got)
		}
	})
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"nil", nil, failure},
		{"identical", failure, failure},
		{"wrapped", wrapped, wrapped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Recorder{failed: failure}
			if got := r.resumeError(event.Envelope{ID: "evt-1"}, tc.err); any(got) != any(tc.want) {
				t.Errorf("resume error = %v, want original %v", got, tc.want)
			}
		})
	}
}

type errorList []error

func (errorList) Error() string     { return "errors" }
func (e errorList) Unwrap() []error { return e }

// Count the join itself as the first visit. Resume searches the limit
// plus its wrapper allowance. A failure just beyond that must still be
// reported exactly once (ADR 0027 §6).
func TestResumeErrorIdentityBudget(t *testing.T) {
	failure := errors.New("recording stopped")
	limit := maxApplyErrorNodes + resumeWrapperAllowance
	for _, position := range []int{limit, limit + 1} {
		t.Run(fmt.Sprintf("visit_%d", position), func(t *testing.T) {
			children := make([]error, position-1)
			for i := range children {
				children[i] = errors.New("handler context")
			}
			children[len(children)-1] = failure
			applyErr := errors.Join(children...)
			r := Recorder{failed: failure}
			got := r.resumeError(event.Envelope{ID: "evt-1"}, applyErr)
			if position == limit {
				if any(got) != any(applyErr) {
					t.Fatal("lost handler context at the search limit")
				}
				return
			}
			if !errors.Is(got, failure) || errors.Is(got, applyErr) || strings.Count(got.Error(), failure.Error()) != 1 ||
				!strings.Contains(got.Error(), fmt.Sprintf("inspection limit of %d errors", limit)) {
				t.Fatalf("want recorder failure once and a limit diagnostic, got %.150v", got)
			}
		})
	}
}

func TestInspectApplyErrorIdentity(t *testing.T) {
	target := errors.New("failure")
	cycle := make(errorList, 1)
	cycle[0] = cycle
	for _, tc := range []struct {
		name    string
		err     error
		found   bool
		problem string
	}{
		{"nil", nil, false, ""},
		{"typed_nil", (*DurabilityError)(nil), false, "nil *journal.DurabilityError"},
		{"empty", errorList{}, false, ""},
		{"same_text", errors.New("failure"), false, ""},
		{"wrapped", errorList{nil, panicMatcher{target}, fmt.Errorf("apply: %w", target)}, true, "cannot be inspected"},
		{"cycle", cycle, false, "inspection depth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			walk := errorWalk{target: target}
			_, _, problem := walk.inspectApplyError(event.Envelope{}, tc.err)
			if (walk.occurrences != 0) != tc.found || (problem == nil) != (tc.problem == "") ||
				problem != nil && !strings.Contains(problem.Error(), tc.problem) {
				t.Errorf("found=%t problem=%v, want %t, %q", walk.occurrences != 0, problem, tc.found, tc.problem)
			}
		})
	}
}

type resumeMatch struct{ error }

func (m resumeMatch) As(target any) bool { return errors.As(m.error, target) }

func TestResumeErrorHonorsCustomMatches(t *testing.T) {
	for _, cause := range []error{&ResumeDivergenceError{Input: "evt-1"}, &DurabilityError{Input: "evt-1", Err: errors.New("failed")}} {
		var r Recorder
		handler := resumeMatch{cause}
		if got := r.resumeError(event.Envelope{ID: "evt-1"}, handler); any(got) != handler {
			t.Errorf("resume ignored custom match for %T", cause)
		}
	}
}

// zeroArrError passes reflect's Comparable check, but == on it panics.
type zeroArrError [0]struct{ B []byte }

func (zeroArrError) Error() string { return "zero-length uncomparable array" }

// Matching the recorder's failure by identity never panics, for a value
// or a pointer failure: an error == cannot compare is not a match
// (ADR 0027 §6).
func TestInspectApplyErrorIdentityNeverPanics(t *testing.T) {
	pointer := errors.New("failure")
	for _, tc := range []struct {
		name   string
		target error
		err    error
		found  bool
	}{
		{"value", zeroArrError{}, errors.Join(zeroArrError{}), false},
		{"pointer", pointer, errors.Join(zeroArrError{}, pointer), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			walk := errorWalk{target: tc.target}
			if _, _, problem := walk.inspectApplyError(event.Envelope{}, tc.err); problem != nil || (walk.occurrences != 0) != tc.found {
				t.Errorf("found=%t problem=%v, want found=%t and no problem", walk.occurrences != 0, problem, tc.found)
			}
		})
	}
}

// Recorder identity follows Unwrap only. A custom As can supply the
// failure without the error carrying it, so that is not a match
// (ADR 0027 §6).
func TestInspectApplyErrorIdentityIgnoresAsMatch(t *testing.T) {
	failure := &event.ProcessingFailedError{Err: errors.New("failed")}
	walk := errorWalk{target: failure}
	_, failures, problem := walk.inspectApplyError(event.Envelope{}, preferredFailure{errors.New("other"), failure})
	if problem != nil || walk.occurrences != 0 || !slices.Equal(failures, []*event.ProcessingFailedError{failure}) {
		t.Errorf("found=%t failures=%v problem=%v, want the As match only as a failure", walk.occurrences != 0, failures, problem)
	}
}

// Every child slot, nil included, counts toward the 1024-error limit, so
// a list of nils cannot make the walk unbounded (ADR 0030 §3).
func TestInspectApplyErrorCountsNilChildren(t *testing.T) {
	for _, tc := range []struct {
		nils    int
		limited bool
	}{{maxApplyErrorNodes - 1, false}, {maxApplyErrorNodes, true}} {
		t.Run(fmt.Sprint(tc.nils), func(t *testing.T) {
			_, _, problem := new(errorWalk).inspectApplyError(event.Envelope{}, make(errorList, tc.nils))
			if limited := problem != nil && strings.Contains(problem.Error(), "inspection limit of 1024 errors"); limited != tc.limited {
				t.Errorf("problem = %v, want limit diagnostic %t", problem, tc.limited)
			}
		})
	}
}

// A wide child list past the limit is cut without copying or scanning
// the children the walk never inspects (ADR 0030 §3).
func TestInspectApplyErrorDoesNotCopyUninspectedChildren(t *testing.T) {
	leaf := errors.New("leaf")
	wide := make(errorList, 1<<20)
	for i := range wide {
		wide[i] = leaf
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	safe, _, problem := new(errorWalk).inspectApplyError(event.Envelope{}, wide)
	runtime.ReadMemStats(&after)
	if problem == nil || !strings.Contains(problem.Error(), "inspection limit") {
		t.Fatalf("problem = %v, want the limit diagnostic", problem)
	}
	if kept := len(safe.(interface{ Unwrap() []error }).Unwrap()); kept != maxApplyErrorNodes-1 {
		t.Errorf("kept %d children, want the %d inspected", kept, maxApplyErrorNodes-1)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
		t.Errorf("inspection allocated %d bytes, want well under the %d-byte child list", grew, len(wide)*16)
	}
}

type panicZeroArr [0]struct{ B []byte }

func (panicZeroArr) Error() string { return "unidentifiable" }
func (panicZeroArr) Is(error) bool { panic("Is") }

// An unsafe error that cannot be told apart by identity could also sit
// elsewhere in the tree, so no error is kept, only the diagnostic
// (ADR 0027 §6).
func TestInspectApplyErrorKeepsNothingBesideAnUnidentifiableUnsafeError(t *testing.T) {
	safe, _, problem := new(errorWalk).inspectApplyError(event.Envelope{}, errors.Join(panicZeroArr{}, errors.New("sibling")))
	if safe != nil || problem == nil || !strings.Contains(problem.Error(), "panicZeroArr in the Apply error cannot be inspected") {
		t.Errorf("safe=%v problem=%v, want nothing kept and an inspection diagnostic", safe, problem)
	}
}

// freshPanics unwraps to a new panicking error on every call.
type freshPanics struct{}

func (freshPanics) Error() string { return "fresh" }
func (freshPanics) Unwrap() []error {
	return []error{panicMatcher{errors.New("new")}, errors.New("sibling")}
}

// An error that unwraps to a new panicking error each time is walked
// once, and no error is kept (ADR 0027 §6).
func TestInspectApplyErrorKeepsNothingBesideAFreshPanic(t *testing.T) {
	safe, _, problem := new(errorWalk).inspectApplyError(event.Envelope{}, freshPanics{})
	if safe != nil || problem == nil || !strings.Contains(problem.Error(), "cannot be inspected") {
		t.Errorf("safe=%v problem=%v, want nothing kept and an inspection diagnostic", safe, problem)
	}
}

// alternatingUnwrap unwraps to its child on odd calls and to nothing on
// even ones.
type alternatingUnwrap struct {
	child error
	calls int
}

func (e *alternatingUnwrap) Error() string { return "alternating" }
func (e *alternatingUnwrap) Unwrap() error {
	e.calls++
	if e.calls%2 == 1 {
		return e.child
	}
	return nil
}

// An unidentifiable error that panics only in the recorder's own failure
// could also sit in the handler's error, so resume keeps only the
// recorder's report (ADR 0027 §6).
func TestResumeErrorDropsHandlerErrorBesideAnUnidentifiableUnsafeFailure(t *testing.T) {
	other := errors.New("handler")
	r := Recorder{failed: errors.Join(panicZeroArr{}, errors.New("recording stopped"))}
	got := r.resumeError(event.Envelope{ID: "evt-1"}, other)
	if got == nil || errors.Is(got, other) || !strings.Contains(got.Error(), "panicZeroArr in the Apply error cannot be inspected") {
		t.Errorf("got %v, want only the recorder's inspection diagnostic", got)
	}
}

// fromSecondIs passes its first Is call and panics on every one after.
type fromSecondIs struct{ calls int }

func (*fromSecondIs) Error() string { return "from second Is" }
func (e *fromSecondIs) Is(error) bool {
	e.calls++
	if e.calls >= 2 {
		panic("Is")
	}
	return false
}

// Two wrappers can share a matcher that passes once and panics after,
// each hiding it on the next walk. Once any error in the tree panics, no
// error is kept, only the diagnostic, so a caller's errors.Is cannot
// reach it through either wrapper (ADR 0027 §6).
func TestInspectApplyErrorKeepsNothingAfterAPanic(t *testing.T) {
	m := &fromSecondIs{}
	first, second := &alternatingUnwrap{child: m}, &alternatingUnwrap{child: m}
	safe, _, problem := new(errorWalk).inspectApplyError(event.Envelope{}, errors.Join(first, second, errors.New("sibling")))
	if safe != nil || problem == nil || !strings.Contains(problem.Error(), "cannot be inspected") {
		t.Errorf("safe=%v problem=%v, want nothing kept and an inspection diagnostic", safe, problem)
	}
}

// Suppressing a repeated diagnostic cannot make the input valid (ADR 0030 §3).
func TestResumeApplyRefusesAlreadyReportedFailure(t *testing.T) {
	in := event.Envelope{ID: "evt-1", Sequence: 1}
	var bad *DurabilityError
	r := NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, bad
	}))
	r.expected = []Entry{{Kind: KindInput, Envelope: in}}
	var prior errorWalk
	_, _, _ = prior.inspectApplyError(in, bad)
	_ = r.report.diagnostics.include(&prior)

	_, err := r.Apply(t.Context(), in)
	if _, committed := r.Committed(in.ID); committed || !r.Failed() || err == nil || !strings.Contains(err.Error(), "nil *journal.DurabilityError") {
		t.Fatalf("committed=%t failed=%t err=%v", committed, r.Failed(), err)
	}
}

// A validation refusal from the log's Append is not a write or flush
// failure, so its text is kept as it is (docs/manual/engine.md, "Apply
// error inspection").
func TestAppendDiagnosticKeepsAValidationRefusal(t *testing.T) {
	refusal := errors.New("journal: a durable log group records one input; this one is empty")
	if got := appendDiagnostic(refusal); !sameError(got, refusal) {
		t.Fatalf("appendDiagnostic(%v) = %v, want the refusal itself", refusal, got)
	}
}

type panicErrorText struct{}

func (panicErrorText) Error() string { panic("Error") }

// Only fmt's wrapper from Append has already captured its text. Any
// other cause gets a fixed message, so no writer method runs again
// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestAppendDiagnosticTrustsOnlyAppendsWrapper(t *testing.T) {
	plain := &LogFailedError{Err: fmt.Errorf("flush: %w", errors.New("disk full"))}
	wrapped := &LogFailedError{Err: fmt.Errorf("flush: %w", fmt.Errorf("sync: %w", errors.New("disk full")))}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"typed nil", (*LogFailedError)(nil), "journal: log write failed"},
		{"nil cause", &LogFailedError{}, "journal: log write failed"},
		{"writer cause", &LogFailedError{Err: panicErrorText{}}, "journal: log write failed"},
		{"plain cause", plain, "flush: disk full"},
		{"wrapped chain", wrapped, "flush: sync: disk full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := appendDiagnostic(tc.err)
			if tc.err == nil {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				return
			}
			var failure *LogFailedError
			if !errors.As(got, &failure) || failure == nil || failure.Err == nil || failure.Err.Error() != tc.want {
				t.Fatalf("got %#v, want a LogFailedError with %q", got, tc.want)
			}
		})
	}
}

// The depth limit applies to the walk. Crossing it does not establish
// that the unseen error failed a method (ADR 0027 §6).
func TestResumeReportsShallowOriginAfterDepthLimit(t *testing.T) {
	var bad *DurabilityError
	var deep error = bad
	for range maxApplyErrorDepth + resumeWrapperAllowance - 1 {
		deep = fmt.Errorf("wrap: %w", deep)
	}
	var r Recorder
	got := r.resumeError(event.Envelope{}, errors.Join(deep, panicMatcher{errors.New("other")}, bad))
	for _, want := range []string{"inspection depth 72", "cannot be inspected", "nil *journal.DurabilityError"} {
		if got == nil || strings.Count(got.Error(), want) != 1 {
			t.Errorf("want %q once, got %v", want, got)
		}
	}
}

func TestResumeReportsDepthOnceAcrossWalks(t *testing.T) {
	failure := errors.New("leaf")
	for range maxApplyErrorDepth + resumeWrapperAllowance {
		failure = fmt.Errorf("wrap: %w", failure)
	}
	r := Recorder{failed: failure}
	got := r.resumeError(event.Envelope{}, fmt.Errorf("outer: %w", failure))
	if got == nil || strings.Count(got.Error(), "inspection depth 72") != 1 {
		t.Fatalf("want one depth diagnostic, got %v", got)
	}
}

func TestResumeCannotSuppressOnlyInspectionProblem(t *testing.T) {
	var bad *DurabilityError
	var r Recorder
	var prior errorWalk
	_, _, _ = prior.inspectApplyError(event.Envelope{}, bad)
	_ = r.report.diagnostics.include(&prior)
	got := r.resumeError(event.Envelope{}, bad)
	if !r.Failed() || got == nil || !strings.Contains(got.Error(), "nil *journal.DurabilityError") {
		t.Fatalf("lost inspection problem: failed=%t err=%v", r.Failed(), got)
	}
}

func TestResumeKeepsWrapperOfRepeatedFailure(t *testing.T) {
	failure := errors.New("recording stopped")
	wrapper := &event.ProcessingFailedError{InputID: "evt-1", InputType: "fill", Refused: true, Err: failure}
	r := Recorder{failed: failure}
	got := r.resumeError(event.Envelope{}, errors.Join(failure, wrapper, fmt.Errorf("handler context: %w", failure),
		fmt.Errorf("%w", failure), errors.Join(failure, failure)))
	var kept *event.ProcessingFailedError
	if !errors.As(got, &kept) || kept.InputID != wrapper.InputID || !kept.Refused || !strings.Contains(got.Error(), "the engine refused fill evt-1") ||
		!strings.Contains(got.Error(), "handler context") || !errors.Is(got, failure) || strings.Count(got.Error(), failure.Error()) != 1 {
		t.Fatalf("lost wrapper or repeated the recorder failure: %v", got)
	}
}

// Keep the explanation at each wrapper level and the other causes by
// identity, with one copy of the recorder failure (ADR 0027 §6).
func TestResumeKeepsContextWithSurvivingCauses(t *testing.T) {
	failure, other := errors.New("recording stopped"), errors.New("independent cause")
	for _, tc := range []struct {
		name    string
		wrapped error
		want    []string
	}{
		{"multi", fmt.Errorf("handler context: %w / %w", failure, other), []string{"handler context"}},
		{"last", fmt.Errorf("another: %w then %w", other, failure), []string{"another", "then"}},
		{"overlap", fmt.Errorf("independent causes: %w / %w", failure, other), []string{"independent causes"}},
		{"nested", fmt.Errorf("outer: %w", fmt.Errorf("inner: %w / %w", failure, other)), []string{"outer", "inner"}},
		{"joined", fmt.Errorf("group: %w", errors.Join(other, failure)), []string{"group"}},
		{"empty", fmt.Errorf("%w%w", failure, other), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Recorder{failed: failure}
			got := r.resumeError(event.Envelope{}, errors.Join(failure, tc.wrapped))
			if !errors.Is(got, failure) || !errors.Is(got, other) || strings.Count(got.Error(), other.Error()) != strings.Count(tc.wrapped.Error(), other.Error()) {
				t.Fatalf("lost cause: %v", got)
			}
			for _, want := range append(tc.want, failure.Error()) {
				if strings.Count(got.Error(), want) != 1 {
					t.Errorf("want %q once in %q", want, got)
				}
			}
		})
	}
}
