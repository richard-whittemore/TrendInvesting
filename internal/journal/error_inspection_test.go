package journal

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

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
	got := r.resumeError("evt-1", applyErr)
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
	wrapped := fmt.Errorf("apply: %w", errors.Join(panicMatcher{errors.New("other")}, fmt.Errorf("record: %w", failure)))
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
			if got := r.resumeError("evt-1", tc.err); any(got) != any(tc.want) {
				t.Errorf("resume error = %v, want original %v", got, tc.want)
			}
		})
	}
}

type errorList []error

func (errorList) Error() string     { return "errors" }
func (e errorList) Unwrap() []error { return e }

func TestContainsErrorIdentity(t *testing.T) {
	target := errors.New("failure")
	cycle := make(errorList, 1)
	cycle[0] = cycle
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"typed_nil", (*DurabilityError)(nil), false},
		{"empty", errorList{}, false},
		{"same_text", errors.New("failure"), false},
		{"wrapped", errorList{nil, panicMatcher{target}, fmt.Errorf("apply: %w", target)}, true},
		{"cycle", cycle, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := containsErrorIdentity(tc.err, target); got != tc.want {
				t.Errorf("containsErrorIdentity = %t, want %t", got, tc.want)
			}
		})
	}
}
