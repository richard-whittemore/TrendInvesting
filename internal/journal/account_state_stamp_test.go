package journal_test

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// A state or mark exemption never exempts an emission from stamping
// (ADR 0030 §§1, 3). Releases here test only the recorder's handling
// of a valid prefix, independent of any trading decision.
func checkGroupStamps(t *testing.T) {
	t.Run("final_mark_wrapped", func(t *testing.T) { checkWrappedMarks(t, false) })
	t.Run("final_mark_multi_wrapped", func(t *testing.T) { checkWrappedMarks(t, true) })
	checkResumedStamps(t)
	t.Run("typed_unmarked_wrapped", func(t *testing.T) {
		for _, wrapper := range []string{"single", "join"} {
			t.Run(wrapper, func(t *testing.T) {
				steps := unmarkedFailureSteps(t)
				branches := wrapStampFailure(t, steps, wrapper == "join")
				checkStampFailure(t, steps, 1, "source", branches...)
			})
		}
	})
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

// A bad stamp leaves a prefix to compare against the intact source,
// even when only the input survives (ADR 0030 §§1, 4).
func checkResumedStamps(t *testing.T) {
	for _, tc := range []struct{ name, kind, outcome string }{
		{"F", "fill", "counted"}, {"S", "snapshot", "stopping"},
	} {
		for _, variant := range []string{"final_mark", "mark_only", "release_payload", "release_recorded_at"} {
			t.Run("resume_divergent/"+tc.name+"/"+variant, func(t *testing.T) {
				steps := fatalSteps(t, tc.kind, "later", tc.outcome)
				last := &steps[len(steps)-1]
				if variant != "mark_only" {
					last.prefix = append(fatalPrefix(t, last.in, "release"), last.prefix...)
				}
				source := newStateRun(t, steps, true, intact)
				source.commit(t, steps, intact)
				switch variant {
				case "mark_only":
					source.checkBadStamp(t, steps, 0, "source", 2)
				case "final_mark":
					source.checkBadStamp(t, steps, 1, "source", 3)
				default:
					replaySteps := slices.Clone(steps)
					target := &replaySteps[len(replaySteps)-1]
					target.prefix = slices.Clone(last.prefix)
					target.prefix[0] = changedRelease(t, last.prefix[0], variant)
					source.checkBadStamp(t, replaySteps, 2, "source", 2)
				}
			})
		}
		t.Run("resume_matching/"+tc.name, func(t *testing.T) {
			steps := fatalSteps(t, tc.kind, "later", tc.outcome)
			last := &steps[len(steps)-1]
			last.prefix = append(fatalPrefix(t, last.in, "release"), last.prefix...)
			t.Run("intact", func(t *testing.T) {
				source := newStateRun(t, steps, true, intact)
				source.commit(t, steps, intact)
				source.checkBadStamp(t, steps, 2, "source", matchingPrefix)
			})
			t.Run("writer_off_source", func(t *testing.T) {
				source := checkLegacyStamp(t, steps, 2)
				source.checkBadStamp(t, steps, 2, "source", matchingPrefix)
			})
		})
	}
}

// The first difference can be a missing, changed or extra decision.
// Position 1 is the input in both groups (ADR 0030 §4).
func checkStampDivergence(t *testing.T, err error, input string, position int, recorded, surviving []journal.Entry) string {
	t.Helper()
	var want string
	switch {
	case position > len(recorded):
		want = fmt.Sprintf("the resumed run decided %s at position %d of the group, beyond what the log records", surviving[position-1].Envelope.ID, position)
	case position > len(surviving):
		want = fmt.Sprintf("the log records decision %s at position %d of the group", recorded[position-1].Envelope.ID, position)
	default:
		want = fmt.Sprintf("position %d of the group: the log records decision %s,", position, recorded[position-1].Envelope.ID)
	}
	var divergence *journal.ResumeDivergenceError
	if !errors.As(err, &divergence) || divergence.Input != input || !strings.Contains(divergence.Reason, want) {
		t.Fatalf("want divergence for %s containing %q, got %v", input, want, err)
	}
	return divergence.Error()
}

// The release keeps its ID and the mark stays intact. Canonical comparison
// must detect a recording-time change even with identical payload bytes
// and hash (ADR 0030 §4).
func changedRelease(t *testing.T, release event.Envelope, variant string) event.Envelope {
	t.Helper()
	switch variant {
	case "release_payload":
		var order event.OrderReleasedPayload
		stateCheck(t, event.DecodeStrict(release.Payload, &order))
		order.LimitPrice = 588.25
		changed := stateEnvelope(t, release, release.ID, release.Type, release.SchemaVersion, order)
		if changed.PayloadHash == release.PayloadHash {
			t.Fatal("release payload did not change")
		}
		release.Payload, release.PayloadHash = changed.Payload, changed.PayloadHash
	case "release_recorded_at":
		release.RecordedAt = release.RecordedAt.Add(time.Millisecond)
	default:
		t.Fatalf("unknown release change %q", variant)
	}
	return release
}

// Wrap the typed failure before the intact control and keep the mark's
// original reason independent of that context (ADR 0030 §3).
func wrapStampFailure(t *testing.T, steps []stateStep, multi bool) []error {
	t.Helper()
	last := &steps[len(steps)-1]
	last.prefix = append(fatalPrefix(t, last.in, "release"), last.prefix...)
	failed := last.err
	wrapped := fmt.Errorf("context: %w", failed)
	last.err = wrapped
	if multi {
		contextErr := errors.New("independent context")
		last.err = errors.Join(contextErr, wrapped)
		return []error{contextErr, wrapped, failed}
	}
	return []error{failed}
}

func checkWrappedMarks(t *testing.T, multi bool) {
	for _, tc := range []struct{ name, kind, outcome string }{
		{"F", "fill", "counted"}, {"S", "snapshot", "stopping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := fatalSteps(t, tc.kind, "later", tc.outcome)
			branches := wrapStampFailure(t, steps, multi)
			t.Run("mark", func(t *testing.T) { checkStampFailure(t, steps, 1, "source", branches...) })
			t.Run("after_mark", func(t *testing.T) { checkStampFailure(t, steps, 2, "source", branches...) })
		})
	}
}

// Without opt-in a trailing stamp failure commits the intact prefix,
// even when it ends in account state. Nothing is delivered. Return the
// stopped engine run as a source for resume (ADR 0027 §6).
func checkLegacyStamp(t *testing.T, steps []stateStep, index int) *stateRun {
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
	var r *stateRun
	for _, throughEngine := range []bool{false, true} {
		r = newStateRun(t, steps, false, badTrailingStamp)
		r.commit(t, steps[:last], intact)
		apply := r.Apply
		if throughEngine {
			apply = r.through.Apply
		}
		out, err := apply(t.Context(), in)
		checkStateCause(t, step, err, badTrailingStamp)
		if out != nil || !r.Failed() || r.builds != source.builds || !hasStampCause(err, location, "event source is required") {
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
	return r
}
