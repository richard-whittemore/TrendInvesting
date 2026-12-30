package journal

import (
	"errors"
	"fmt"
	"slices"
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
	got := r.resumeError("evt-1", applyErr)
	if any(got) != any(applyErr) {
		t.Errorf("resumeError = %p, want original Apply error %p", got, applyErr)
	}
	if !errors.Is(got, cause) {
		t.Errorf("resumeError = %v, want cause %v", got, cause)
	}
}
