package journal_test

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A state or mark exemption never exempts an emission from stamping
// (ADR 0030 §§1, 3). Releases here test only the recorder's handling
// of a valid prefix, independent of any trading decision.
func checkGroupStamps(t *testing.T) {
	t.Run("typed_unmarked", func(t *testing.T) {
		t.Run("release", func(t *testing.T) {
			steps := unmarkedFailureSteps(t)
			last := &steps[len(steps)-1]
			last.prefix = append(fatalPrefix(t, last.in, "release"), last.prefix...)
			checkStampFailure(t, steps, 1, "source")
		})
		t.Run("no_release/first", func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")
			bar := &steps[1]
			bar.err = stateFailure(t, event.ProcessingFailedError{
				InputID: bar.in.ID, InputType: bar.in.Type, Err: errors.New("synthetic bar error"),
			})
			bar.prefix = fatalPrefix(t, bar.in, "engine_state")
			checkStampFailure(t, steps, 0, "source")
		})
		t.Run("no_release/later", func(t *testing.T) {
			checkStampFailure(t, unmarkedFailureSteps(t), 0, "source")
		})
	})
	t.Run("opening", func(t *testing.T) {
		steps := stateSteps(t, "quiet_first")[:1]
		t.Run("writer_off", func(t *testing.T) { checkLegacyStamp(t, steps, 0) })
		checkStampFailure(t, steps, 0, "source")
	})
	t.Run("plain_marked/lifecycle", func(t *testing.T) {
		steps := stateSteps(t, "quiet_first")
		step := refusalStep(t, steps[0].in, "lifecycle", "status", "plain", 3)
		step.prefix = append(fatalPrefix(t, step.in, "release"), step.prefix...)
		steps = append(steps, step)
		for i, name := range []string{"mark", "state", "after_state"} {
			t.Run(name, func(t *testing.T) { checkStampFailure(t, steps, i+1, "source") })
		}
		t.Run("after_state/writer_off", func(t *testing.T) { checkLegacyStamp(t, steps, 3) })
	})
	t.Run("plain_marked/snapshot", func(t *testing.T) {
		steps := fatalSteps(t, "snapshot", "later", "plain")
		last := &steps[len(steps)-1]
		last.prefix = append(fatalPrefix(t, last.in, "release"), last.prefix...)
		t.Run("mark", func(t *testing.T) { checkStampFailure(t, steps, 1, "source") })
		t.Run("after_mark", func(t *testing.T) { checkStampFailure(t, steps, 2, "source") })
		for _, kind := range []string{"snapshot", "reconciliation"} {
			for _, position := range []string{"first", "later"} {
				steps := fatalSteps(t, kind, position, "plain")
				name := "mark_only/" + kind + "/" + position
				t.Run(name+"/mark", func(t *testing.T) { checkStampFailure(t, steps, 0, "source") })
				t.Run(name+"/after_mark", func(t *testing.T) { checkStampFailure(t, steps, 1, "source") })
			}
		}
	})
}

// Without opt-in a trailing stamp failure commits the intact prefix,
// even when it ends in account state. Nothing is delivered (ADR 0027).
func checkLegacyStamp(t *testing.T, steps []stateStep, index int) {
	t.Helper()
	source := newStateRun(t, steps, false, intact)
	source.commit(t, steps, intact)
	last := len(steps) - 1
	step := steps[last]
	in := step.in
	want, ok := source.Committed(in.ID)
	if !ok || len(want.Decisions) != index {
		t.Fatalf("expected a committed prefix of %d decisions for %s", index, in.ID)
	}
	location := fmt.Sprintf("journal: emission %d of event %s cannot be journalled: ", index, in.ID)
	want.Sent = 0
	want.Refusal = location + "invalid event envelope: event source is required"
	for _, throughEngine := range []bool{false, true} {
		r := newStateRun(t, steps, false, badTrailingStamp)
		r.commit(t, steps[:last], intact)
		apply := r.Apply
		if throughEngine {
			apply = r.through.Apply
		}
		out, err := apply(t.Context(), in)
		checkStateCause(t, step, err, badTrailingStamp)
		if out != nil || !r.Failed() || !hasStampCause(err, location, "event source is required") {
			t.Fatalf("expected a stopped recorder at emission %d, got %d decisions and %v", index, len(out), err)
		}
		if got, ok := r.Committed(in.ID); !ok || !reflect.DeepEqual(got, want) || !bytes.Equal(r.disk.durable, source.disk.durable) {
			t.Fatalf("legacy recorder lost or changed the committed prefix for %s", in.ID)
		}
		r.checkLog(t, source.Entries())
		r.checkJournal(t, source.Entries())
		before := r.snapshot(t)
		next := in
		next.ID, next.Sequence = "next", in.Sequence+1
		for _, retry := range []event.Envelope{in, next} {
			stateCheck(t, retry.Validate())
			got, err := r.Apply(t.Context(), retry)
			checkStateCause(t, step, err, badTrailingStamp)
			if got != nil || !hasStampCause(err, location, "event source is required") ||
				r.calls != len(steps) || !reflect.DeepEqual(r.snapshot(t), before) {
				t.Fatalf("changed recording or lost stamp failure after %s: %v", retry.ID, err)
			}
			r.checkJournal(t, source.Entries())
		}
	}
}
