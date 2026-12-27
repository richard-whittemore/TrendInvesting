package event_test

import (
	"errors"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func TestProcessingFailedErrorNil(t *testing.T) {
	var failed *event.ProcessingFailedError
	t.Run("Error", func(t *testing.T) {
		const want = "the engine's processing failure is nil, so its state needs investigation"
		if got := failed.Error(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("Unwrap", func(t *testing.T) {
		if got := failed.Unwrap(); got != nil {
			t.Errorf("nil failure has cause %v", got)
		}
	})
	t.Run("non_nil", func(t *testing.T) {
		cause := errors.New("duplicate key")
		failure := &event.ProcessingFailedError{InputType: event.FillEventType, InputID: "fill:1", Err: cause}
		for _, tc := range []struct {
			refused bool
			want    string
		}{
			{false, "the engine counted execution.fill fill:1 and then failed, so its state needs investigation: duplicate key"},
			{true, "the engine refused execution.fill fill:1, so its state needs investigation: duplicate key"},
		} {
			failure.Refused = tc.refused
			if got := failure.Error(); got != tc.want || !errors.Is(failure.Unwrap(), cause) {
				t.Errorf("got %q, want %q with its original cause", got, tc.want)
			}
		}
	})
}
