package journal_test

import (
	"errors"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// shiftingError formats as its first text once. Each later call returns
// other text, or panics when panics is set.
type shiftingError struct {
	calls  int
	panics bool
}

const shiftingText = "synthetic report error"

func (e *shiftingError) Error() string {
	e.calls++
	if e.calls > 1 {
		if e.panics {
			panic("Error called again")
		}
		return "changed synthetic report error"
	}
	return shiftingText
}

// A refusal's mark is checked against the text inspection formatted, the
// text the recorder writes, so an error whose message changes or panics
// on a later call neither panics through Apply nor validates other text
// (ADR 0030 §3, docs/manual/engine.md, "Apply error inspection").
func TestAccountStateMarksAreCheckedAgainstTheInspectedText(t *testing.T) {
	for _, tc := range []struct{ name, kind string }{
		{"ordinary", "fill"},
		{"plain_stopping", "snapshot"},
	} {
		for _, panics := range []bool{false, true} {
			name := tc.name + "/changing"
			if panics {
				name = tc.name + "/panicking"
			}
			t.Run(name, func(t *testing.T) {
				steps := stateSteps(t, "quiet_first")[:1]
				in := markedInput(t, steps[0].in, tc.kind, tc.kind, 2)
				cause := &shiftingError{panics: panics}
				mark := stateEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
					event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: shiftingText})
				steps = append(steps, stateStep{in: in, err: cause, prefix: []event.Envelope{mark}})
				run := newStateRun(t, steps, true, intact)
				if _, err := run.Apply(t.Context(), steps[0].in); err != nil {
					t.Fatal(err)
				}
				var err error
				func() {
					defer func() {
						if p := recover(); p != nil {
							t.Fatalf("Apply panicked: %v", p)
						}
					}()
					_, err = run.Apply(t.Context(), in)
				}()
				if !errors.Is(err, cause) || run.Failed() {
					t.Fatalf("Apply refused the refusal itself: failed=%t", run.Failed())
				}
				c, ok := run.Committed(in.ID)
				if !ok || c.Refusal != shiftingText {
					t.Fatalf("committed=%t refusal=%q, want %q", ok, c.Refusal, shiftingText)
				}
			})
		}
	}
}

// A processing failure whose cause panics when formatted again stops
// recording instead of panicking through Apply (ADR 0030 §3).
func TestAccountStateFailureCauseFormattedUnderAGuard(t *testing.T) {
	for _, outcome := range []string{"counted", "stopping"} {
		t.Run(outcome, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")[:1]
			in := markedInput(t, steps[0].in, "snapshot", "snapshot", 2)
			cause := &shiftingError{panics: true}
			failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause, Refused: outcome == "stopping"}
			id, version := "input-processing-failed:"+in.ID, event.InputProcessingFailedVersion
			var mark event.Envelope
			if outcome == "counted" {
				mark = stateEnvelope(t, in, id, event.InputRefusedEventType, version,
					event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: shiftingText})
			} else {
				mark = stateEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
					event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: "unused"})
			}
			steps = append(steps, stateStep{in: in, err: failed, prefix: []event.Envelope{mark}})
			run := newStateRun(t, steps, true, intact)
			if _, err := run.Apply(t.Context(), steps[0].in); err != nil {
				t.Fatal(err)
			}
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("Apply panicked: %v", p)
					}
				}()
				_, _ = run.Apply(t.Context(), in)
			}()
			if !run.Failed() {
				t.Fatal("a failure whose cause cannot be formatted again was recorded")
			}
			if _, ok := run.Committed(in.ID); ok {
				t.Fatal("the input is indexed as committed")
			}
		})
	}
}
