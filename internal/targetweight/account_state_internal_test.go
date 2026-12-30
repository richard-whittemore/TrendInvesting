package targetweight

import (
	"errors"
	"fmt"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

type typedCause struct{ code int }

func (e *typedCause) Error() string { return fmt.Sprintf("typed cause %d", e.code) }

type typedWrapper struct{ cause error }

func (w *typedWrapper) Error() string { return "wrapped: " + w.cause.Error() }
func (w *typedWrapper) Unwrap() error { return w.cause }

// emptyJoin unwraps to no cause at all.
type emptyJoin struct{}

func (emptyJoin) Error() string   { return "empty join" }
func (emptyJoin) Unwrap() []error { return nil }

// Only the handler can classify a processing failure, so a builder or stamp
// error keeps the text of wrappers on the path to a failure and preserves
// the identity of causes off that path (ADR 0030 §§1, 3).
func TestHideProcessingFailure(t *testing.T) {
	sentinel := errors.New("synthetic sentinel")
	inner := errors.New("synthetic failure cause")
	failure := &event.ProcessingFailedError{InputID: "in", InputType: "t", Err: inner}
	wrapper := &typedWrapper{cause: failure}
	var typedNil *event.ProcessingFailedError
	typed := &typedCause{code: 7}
	for _, tc := range []struct {
		name string
		err  error
		is   []error // causes that must still match errors.Is
		same bool    // returned unchanged
	}{
		{name: "nil"},
		{name: "plain", err: sentinel, is: []error{sentinel}, same: true},
		{name: "empty join", err: emptyJoin{}, same: true},
		{name: "joined without failure", err: errors.Join(sentinel, typed), is: []error{sentinel}, same: true},
		{name: "only a failure", err: failure, is: []error{inner}},
		{name: "typed nil", err: typedNil},
		{name: "wrapped typed nil", err: fmt.Errorf("building: %w", typedNil)},
		{name: "wrapped failure", err: fmt.Errorf("building: %w", failure), is: []error{inner}},
		{name: "typed wrapper", err: wrapper, is: []error{inner}},
		{name: "joined", err: errors.Join(sentinel, nil, typed, failure), is: []error{sentinel, inner}},
		{name: "wrapped join", err: fmt.Errorf("stamp: %w", errors.Join(fmt.Errorf("first: %w", sentinel), fmt.Errorf("second: %w", failure))), is: []error{sentinel, inner}},
		{name: "join of only a typed nil", err: errors.Join(nil, typedNil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := hideProcessingFailure(tc.err)
			if tc.err == nil {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				return
			}
			if got == nil || got.Error() != tc.err.Error() {
				t.Fatalf("got %v, want the text %q", got, tc.err.Error())
			}
			if tc.same && any(got) != any(tc.err) {
				t.Fatal("an error without a processing failure must be returned unchanged")
			}
			var failed *event.ProcessingFailedError
			if errors.As(got, &failed) {
				t.Fatal("the processing-failure classification survived")
			}
			var wrapped *typedWrapper
			if errors.Is(got, wrapper) || errors.As(got, &wrapped) {
				t.Fatal("a wrapper around the processing failure kept its identity or type")
			}
			for _, cause := range tc.is {
				if !errors.Is(got, cause) {
					t.Fatalf("lost cause %v", cause)
				}
			}
			var gotTyped *typedCause
			if errors.As(tc.err, &gotTyped) != errors.As(got, &gotTyped) || (gotTyped != nil && gotTyped != typed) {
				t.Fatal("the typed cause's identity changed")
			}
		})
	}
}
