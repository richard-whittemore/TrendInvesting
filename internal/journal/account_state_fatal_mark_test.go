package journal_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

func TestStateRecordingFatalMarkVariants(t *testing.T) {
	t.Run("conclusion/missing_fatal_mark", func(t *testing.T) {
		for _, tc := range []struct{ name, kind, outcome string }{
			{"F_wrapped", "fill", "counted"},
			{"S_wrapped", "snapshot", "stopping"},
			{"S_wrapped/retirement", "retirement", "stopping"},
		} {
			for _, wrapper := range []string{"wrapf", "join", "join_nested"} {
				t.Run(tc.name+"/"+wrapper, func(t *testing.T) {
					steps := fatalSteps(t, tc.kind, "later", tc.outcome)
					last := &steps[len(steps)-1]
					failed := last.err
					var branches []error
					switch wrapper {
					case "wrapf":
						last.err = fmt.Errorf("context: %w", failed)
					case "join":
						last.err = errors.Join(failed)
					case "join_nested":
						branches = []error{errors.New("independent context"), fmt.Errorf("context: %w", failed)}
						last.err = errors.Join(branches...)
					}
					checkFatalOmission(t, steps, branches...)
				})
			}
		}
		for _, tc := range []struct{ name, earlier, current string }{
			{"other_type", "fill", "snapshot"},
			{"same_type", "retirement", "retirement"},
		} {
			t.Run("S_after_refusal/"+tc.name, func(t *testing.T) {
				steps := fatalSteps(t, tc.current, "later", "stopping")
				steps[1] = refusalStep(t, steps[0].in, tc.earlier, "earlier", "plain", 2)
				checkFatalOmission(t, steps)
			})
		}
		for _, tc := range []struct{ name, kind, outcome string }{
			{"F", "fill", "counted"}, {"S", "snapshot", "stopping"},
		} {
			t.Run("resume_matching/"+tc.name, func(t *testing.T) {
				checkFatalResume(t, fatalSteps(t, tc.kind, "later", tc.outcome), dropFatalMark)
			})
			t.Run("resume_divergent/"+tc.name, func(t *testing.T) {
				checkFatalResume(t, fatalSteps(t, tc.kind, "later", tc.outcome), intact)
			})
		}
	})
}

// Only the final mark is dropped. The original Apply error, including
// every branch of a join, must survive the recording failure (ADR 0030 §3).
func checkFatalOmission(t *testing.T, steps []stateStep, branches ...error) *stateRun {
	t.Helper()
	control := newStateRun(t, steps, true, intact)
	control.commit(t, steps, intact)
	rejectMissing(t, steps, dropFatalMark, false)

	last := steps[len(steps)-1]
	r := newStateRun(t, steps, true, dropFatalMark)
	r.commit(t, steps[:len(steps)-1], intact)
	before, prior, builds := r.snapshot(t), r.Entries(), r.builds
	refusals := journal.Refusals(before.recovery.Entries)
	out, err := r.through.Apply(t.Context(), last.in)
	if r.builds != builds {
		t.Fatal("built state for a fatal outcome")
	}
	for _, branch := range branches {
		if !errors.Is(err, branch) {
			t.Errorf("lost joined branch %v in %v", branch, err)
		}
	}
	held := joined(prior, expectedGroup(last, prior, nil))
	r.checkRejected(t, last, before, held, out, err, dropFatalMark)
	if !reflect.DeepEqual(journal.Refusals(r.Entries()), refusals) ||
		!reflect.DeepEqual(journal.Refusals(recoverLog(t, r.disk.durable).Entries), refusals) {
		t.Fatalf("refusal lookups changed after rejecting %s", last.in.ID)
	}
	return control
}

// The recorder can commit an input-only fatal group only when opted
// out. Even then the processing failure stops resume (ADR 0030 §§1, 3).
func checkFatalResume(t *testing.T, steps []stateStep, sourceFault stateFault) {
	t.Helper()
	last := steps[len(steps)-1]
	source := checkFatalOmission(t, steps)
	builds := source.builds
	complete := source.Entries()
	prior := complete[:len(complete)-2] // The last group is the input and its mark.
	if sourceFault == dropFatalMark {
		source = newStateRun(t, steps, false, dropFatalMark)
		source.commit(t, steps[:len(steps)-1], intact)
		out, err := source.through.Apply(t.Context(), last.in)
		checkStateCause(t, last, err, dropFatalMark)
		if out != nil || source.Failed() || source.builds != builds {
			t.Fatalf("expected a committed input-only source group: %v", err)
		}
		source.checkLog(t, complete[:len(complete)-1])
		source.checkJournal(t, complete[:len(complete)-1])
	}
	original := source.snapshot(t)
	recovery := recoverLog(t, source.disk.durable)
	if sourceFault == dropFatalMark {
		off := newStateRun(t, steps, false, dropFatalMark)
		err := journal.Resume(t.Context(), off.through, off.Recorder, recovery)
		checkStateCause(t, last, err, dropFatalMark)
		var divergence *journal.ResumeDivergenceError
		want := source.snapshot(t)
		for i := range want.commits {
			want.commits[i].Sent = 0 // Resume delivers nothing (ADR 0027 §6).
		}
		if off.Failed() || errors.As(err, &divergence) || off.builds != builds ||
			!reflect.DeepEqual(off.snapshot(t), want) {
			t.Fatalf("opted-out destination did not commit the same fatal group: %v", err)
		}
		off.checkLog(t, original.recovery.Entries)
		off.checkJournal(t, original.recovery.Entries)
	}

	dest := newStateRun(t, steps, true, dropFatalMark)
	var before stateSnapshot
	var out []event.Envelope
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		if in.ID != last.in.ID {
			return dest.through.Apply(ctx, in)
		}
		before = dest.snapshot(t)
		dest.checkJournal(t, prior)
		var err error
		out, err = dest.through.Apply(ctx, in)
		return out, err
	})
	err := journal.Resume(t.Context(), through, dest.Recorder, recovery)
	if !reflect.DeepEqual(source.snapshot(t), original) || !reflect.DeepEqual(recovery, original.recovery) {
		t.Fatal("resume changed its source")
	}
	var divergence *journal.ResumeDivergenceError
	if sourceFault == intact {
		id, _, _ := fatalMarkExpectation(last)
		if !errors.As(err, &divergence) || divergence.Input != last.in.ID || !strings.Contains(divergence.Reason, id) {
			t.Errorf("expected resume divergence naming the missing mark %s: %v", id, err)
		}
	} else if errors.As(err, &divergence) {
		t.Errorf("matching omission reported as a divergence: %v", err)
	}
	if dest.builds != builds {
		t.Fatal("unexpected state build count on resume")
	}
	dest.checkRejected(t, last, before, prior, out, err, dropFatalMark)
	dest.checkLog(t, prior)
}
