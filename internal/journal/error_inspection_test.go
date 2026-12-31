package journal

import (
	"errors"
	"fmt"
	"math"
	"reflect"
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

	_, got, problem := inspectApplyError(event.Envelope{}, err)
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
	t.Run("panicking_matcher", func(t *testing.T) {
		r := Recorder{failed: failure}
		unsafe := errors.Join(panicMatcher{errors.New("other")}, wrapped)
		got := r.resumeError(event.Envelope{ID: "evt-1"}, unsafe)
		if any(got) == any(unsafe) || !errors.Is(got, failure) || errors.As(got, new(*DurabilityError)) ||
			strings.Count(got.Error(), failure.Error()) != 1 || !strings.Contains(got.Error(), "cannot be inspected") {
			t.Fatalf("want recorder failure once and an inspection diagnostic, got %v", got)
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
		{"match_only", preferredFailure{errors.New("other"), &event.ProcessingFailedError{Err: target}}, false, ""},
		{"both", preferredFailure{target, &event.ProcessingFailedError{Err: target}}, true, ""},
		{"wrapped", errorList{nil, panicMatcher{target}, fmt.Errorf("apply: %w", target)}, true, "cannot be inspected"},
		{"cycle", cycle, false, "inspection depth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			walk := errorWalk{target: target}
			_, _, problem := walk.inspectApplyError(event.Envelope{}, tc.err)
			if walk.found != tc.found || (problem == nil) != (tc.problem == "") ||
				problem != nil && !strings.Contains(problem.Error(), tc.problem) {
				t.Errorf("found=%t problem=%v, want %t, %q", walk.found, problem, tc.found, tc.problem)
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

func TestResumeErrorIgnoresIdentityOutsideUnwrap(t *testing.T) {
	difference := &ResumeDivergenceError{Input: "evt-1", Reason: "first difference"}
	r := Recorder{failed: errors.Join(difference), divergence: difference}
	handler := preferredFailure{errors.New("handler"), &event.ProcessingFailedError{Err: r.failed}}
	got := r.resumeError(event.Envelope{ID: "evt-1"}, handler)
	var first *ResumeDivergenceError
	if !errors.As(got, &first) || first != difference || !errors.Is(got, r.failed) || !errors.Is(got, handler) {
		t.Fatalf("want recorder failure and handler context, got %v", got)
	}
}

// The uninspected suffix must cost neither visits nor a copy, even after
// an earlier bad child (ADR 0030 §3, docs/manual/engine.md, "Account state in tests").
func TestInspectApplyErrorWideChildren(t *testing.T) {
	children := make(errorList, 1<<20)
	kept, beyond := errors.New("kept"), errors.New("beyond budget")
	for _, name := range []string{"wide", "early_failure", "nil_children"} {
		t.Run(name, func(t *testing.T) {
			for i := range children[:maxApplyErrorNodes-1] {
				children[i] = kept
			}
			switch name {
			case "early_failure":
				children[0] = (*DurabilityError)(nil)
			case "nil_children":
				clear(children[1 : maxApplyErrorNodes-1])
			}
			children[maxApplyErrorNodes-1] = beyond
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			safe, _, problem := inspectApplyError(event.Envelope{}, children)
			runtime.ReadMemStats(&after)
			if problem == nil || strings.Count(problem.Error(), "inspection limit") != 1 ||
				!errors.Is(safe, kept) || errors.Is(safe, beyond) || any(children[maxApplyErrorNodes-1]) != any(beyond) {
				t.Errorf("want only inspected prefix, problem=%v", problem)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 2<<20 {
				t.Errorf("allocated %d bytes inspecting a shared child slice", allocated)
			}
		})
	}
}

func TestResumeJoinedFailureWithCustomMatch(t *testing.T) {
	first := &ResumeDivergenceError{Input: "evt-1"}
	other := &ResumeDivergenceError{Input: "handler"}
	r := Recorder{failed: errors.Join(first), divergence: first}
	outside := &event.ProcessingFailedError{Err: errors.New("outside")}
	handler := preferredFailure{errors.Join(other, r.failed), outside}
	got := r.resumeError(event.Envelope{ID: "evt-1"}, handler)
	var difference *ResumeDivergenceError
	if !errors.As(got, &difference) || difference != first || !errors.Is(got, other) ||
		!errors.Is(got, r.failed) || errors.Is(got, outside) {
		t.Fatalf("want recorder first and only unwrapped causes, got %v", got)
	}
}

// Reinspection may discard an alias of the first difference at the
// depth bound. Resume still owes that difference once (ADR 0027 §6,
// docs/manual/engine.md, "Account state in tests").
func TestResumeRestoresDifferenceDiscardedDuringInspection(t *testing.T) {
	first := &ResumeDivergenceError{Input: "evt-1"}
	var deep error = first
	for range maxApplyErrorDepth + resumeWrapperAllowance - 1 {
		deep = fmt.Errorf("wrap: %w", deep)
	}
	r := Recorder{failed: errors.Join(first, deep), divergence: first}
	got := r.resumeError(event.Envelope{ID: first.Input}, nil)
	var difference *ResumeDivergenceError
	if !errors.As(got, &difference) || difference != first || strings.Count(got.Error(), first.Error()) != 1 ||
		!strings.Contains(got.Error(), "inspection depth") {
		t.Fatalf("want first difference once and depth diagnostic, got %v", got)
	}
}

// nilMatch reports a successful As for one target type but leaves the
// result nil.
type nilMatch struct {
	error
	target reflect.Type
}

func (m nilMatch) As(target any) bool { return reflect.TypeOf(target) == m.target }

// A custom As that claims a divergence or durability match without
// supplying one cannot be classified, so resume stops (ADR 0027 §6).
func TestResumeErrorRejectsNilCustomStopMatch(t *testing.T) {
	for _, target := range []any{new(*ResumeDivergenceError), new(*DurabilityError)} {
		name := reflect.TypeOf(target).Elem().String()
		handler := nilMatch{errors.New("ordinary"), reflect.TypeOf(target)}
		t.Run("matching_replay/"+name, func(t *testing.T) {
			var r Recorder
			got := r.resumeError(event.Envelope{ID: "evt-1"}, handler)
			if got == nil || !strings.Contains(got.Error(), "cannot be inspected") || errors.Is(got, handler) {
				t.Fatalf("want an inspection diagnostic without the handler, got %v", got)
			}
		})
		t.Run("competing_recorder/"+name, func(t *testing.T) {
			first := &ResumeDivergenceError{Input: "evt-1", Reason: "first difference"}
			r := Recorder{failed: errors.Join(first), divergence: first}
			got := r.resumeError(event.Envelope{ID: "evt-1"}, errors.Join(handler, r.failed))
			var difference *ResumeDivergenceError
			if !errors.As(got, &difference) || difference != first || errors.Is(got, handler) ||
				strings.Count(got.Error(), first.Error()) != 1 || !strings.Contains(got.Error(), "cannot be inspected") {
				t.Fatalf("want recorder difference once and a diagnostic, got %v", got)
			}
		})
	}
}

// Reordering moves every Unwrap-reachable alias of the recorder failure,
// so its first difference is reported once (ADR 0027 §6).
func TestResumeErrorMovesEveryAliasOfRecorderFailure(t *testing.T) {
	first := &ResumeDivergenceError{Input: "evt-1", Reason: "first difference"}
	other := &ResumeDivergenceError{Input: "handler"}
	r := Recorder{failed: errors.Join(first), divergence: first}
	tail := errors.New("tail")
	handler := errors.Join(other, r.failed, fmt.Errorf("again: %w", r.failed), tail)
	got := r.resumeError(event.Envelope{ID: "evt-1"}, handler)
	var difference *ResumeDivergenceError
	if !errors.As(got, &difference) || difference != first || !errors.Is(got, other) || !errors.Is(got, tail) ||
		strings.Count(got.Error(), first.Error()) != 1 {
		t.Fatalf("want recorder difference once before handler causes, got %v", got)
	}
}

type nanError struct{ price float64 }

func (nanError) Error() string { return "NaN" }

func TestRejectionKey(t *testing.T) {
	plain := errors.New("plain")
	wrapped := fmt.Errorf("wrap: %w", fmt.Errorf("inner: %w", plain))
	typedNil := (*DurabilityError)(nil)
	for _, tc := range []struct {
		name string
		err  error
		want any
	}{
		{"nil", nil, nil},
		{"typed_nil", typedNil, typedNil},
		{"plain", plain, plain},
		{"wrapped_chain", wrapped, wrapped},
		{"value", nanError{1}, nanError{1}},
		{"empty_list", errorList{}, reflect.TypeFor[errorList]()},
		{"non_comparable", errorList{plain}, reflect.TypeFor[errorList]()},
		{"nan", nanError{math.NaN()}, reflect.TypeFor[nanError]()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rejectionKey(tc.err); got != tc.want {
				t.Errorf("rejectionKey(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
