package journal_test

import (
	"context"
	"errors"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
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

// laterError formats as first on its first two calls and as later after,
// so only a third formatting sees later.
type laterError struct {
	calls        int
	first, later string
	// onLater, when set, runs on each call past the second.
	onLater func()
}

func (e *laterError) Error() string {
	e.calls++
	if e.calls > 2 {
		if e.onLater != nil {
			e.onLater()
		}
		return e.later
	}
	return e.first
}

// A fatal mark is checked against the text inspection formatted, so a
// cause that formats differently later cannot validate a mark holding
// that later text (ADR 0030 §3, docs/manual/engine.md, "Apply error
// inspection").
func TestAccountStateFatalMarksAreCheckedAgainstTheInspectedText(t *testing.T) {
	for _, outcome := range []string{"counted", "stopping"} {
		t.Run(outcome, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")[:1]
			in := markedInput(t, steps[0].in, "snapshot", "snapshot", 2)
			cause := &laterError{first: "synthetic first text", later: "synthetic later text"}
			failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause, Refused: outcome == "stopping"}
			var mark event.Envelope
			if outcome == "counted" {
				mark = stateEnvelope(t, in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, event.InputProcessingFailedVersion,
					event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: cause.later})
			} else {
				later := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New(cause.later), Refused: true}
				mark = stateEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
					event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: later.Error()})
			}
			steps = append(steps, stateStep{in: in, err: failed, prefix: []event.Envelope{mark}})
			run := newStateRun(t, steps, true, intact)
			if _, err := run.Apply(t.Context(), steps[0].in); err != nil {
				t.Fatal(err)
			}
			_, _ = run.Apply(t.Context(), in)
			if !run.Failed() {
				t.Fatal("a mark holding text inspection never saw was accepted")
			}
			if _, ok := run.Committed(in.ID); ok {
				t.Fatal("the input is indexed as committed")
			}
		})
	}
}

// Validating a fatal mark on resume calls no method of the handler's
// error, so a cause that applies the input when formatted again cannot
// write the group twice. Its later Apply, while the outer error is
// inspected, finds the group staged and stops resume (ADR 0027 §6).
func TestResumeFatalMarkValidationAppliesNothing(t *testing.T) {
	steps := stateSteps(t, "quiet_first")[:1]
	in := markedInput(t, steps[0].in, "snapshot", "snapshot", 2)
	const text = "synthetic report error"
	cause := &laterError{first: text, later: text}
	failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause}
	mark := stateEnvelope(t, in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, event.InputProcessingFailedVersion,
		event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: text})
	steps = append(steps, stateStep{in: in, err: failed, prefix: []event.Envelope{mark}})
	source := newStateRun(t, steps, true, intact)
	source.commit(t, steps, intact)
	dest := newStateRun(t, steps, true, intact)
	cause.calls = -1000 // the source run's calls do not count
	applied := 0
	cause.onLater = nil
	last := steps[len(steps)-1]
	through := replay.HandlerFunc(func(ctx context.Context, env event.Envelope) ([]event.Envelope, error) {
		if env.ID == last.in.ID {
			cause.calls = 0
			cause.onLater = func() {
				if applied == 0 {
					applied++
					_, _ = dest.Apply(context.Background(), env)
				}
			}
		}
		return dest.through.Apply(ctx, env)
	})
	recovery := recoverLog(t, source.disk.durable)
	err := journal.Resume(t.Context(), through, dest.Recorder, recovery)
	var divergence *journal.ResumeDivergenceError
	if applied != 1 || err == nil || !dest.Failed() || !errors.As(err, &divergence) {
		t.Fatalf("applied=%d failed=%t err=%v, want the reentrant Apply to stop resume", applied, dest.Failed(), err)
	}
	seen := 0
	for _, entry := range dest.Entries() {
		if entry.Kind == journal.KindInput && entry.Envelope.ID == in.ID {
			seen++
		}
	}
	if seen != 0 {
		t.Errorf("the new journal holds input %s %d times, want none", in.ID, seen)
	}
	if _, ok := dest.Committed(in.ID); ok {
		t.Error("the rejected input is indexed as committed")
	}
	// The new log keeps exactly the committed prefix: the group before it.
	prefix := recovery.Entries[:len(recovery.Entries)-len(steps[len(steps)-1].prefix)-1]
	if got := recoverLog(t, dest.disk.durable).Entries; len(got) != len(prefix) {
		t.Errorf("the new log holds %d entries, want the %d of the committed prefix", len(got), len(prefix))
	}
}

// A cause that appears twice in the error and formats differently the
// second time proves no text, so its mark fails the check (ADR 0030 §3).
func TestAccountStateFailureCauseFormattedTwoWaysProvesNoMark(t *testing.T) {
	steps := stateSteps(t, "quiet_first")[:1]
	in := markedInput(t, steps[0].in, "snapshot", "snapshot", 2)
	cause := &laterError{first: "synthetic first text", later: "synthetic later text"}
	failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause}
	mark := stateEnvelope(t, in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, event.InputProcessingFailedVersion,
		event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: cause.first})
	steps = append(steps, stateStep{in: in, err: errors.Join(failed, cause), prefix: []event.Envelope{mark}})
	run := newStateRun(t, steps, true, intact)
	if _, err := run.Apply(t.Context(), steps[0].in); err != nil {
		t.Fatal(err)
	}
	_, _ = run.Apply(t.Context(), in)
	if !run.Failed() {
		t.Fatal("a cause formatted two ways validated its mark")
	}
	if _, ok := run.Committed(in.ID); ok {
		t.Fatal("the input is indexed as committed")
	}
}
