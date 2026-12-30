package journal_test

import (
	"reflect"
	"testing"
)

// TestCommittedReplyStateCount keeps the projection offset local to the
// group even when the preceding input was refused without a mark (ADR 0030 §§1, 3).
func TestCommittedReplyStateCount(t *testing.T) {
	steps := stateSteps(t, "unmarked_bar_error")
	closeStep := stateSteps(t, "release_after_state")[2]
	closeStep.in.Sequence = 4
	steps = append(steps, closeStep)
	for _, enabled := range []bool{false, true} {
		// Both handlers emit identical synthetic state decisions. Only the
		// opted-in durable recorder can treat them as internal (ADR 0030 §1).
		r := newStateRun(t, steps, enabled, intact)
		r.commit(t, steps, intact)
		before := r.snapshot(t)
		for i, step := range steps {
			want := uint64(0)
			if enabled && i > 1 {
				want = uint64(i - 1)
			}
			c, ok := r.Committed(step.in.ID)
			if !ok || c.AccountStatesBefore != want || c.WritesAccountState != enabled || c.Sent != step.in.Sequence+100 {
				t.Fatalf("writer %t, input %d: earlier states=%d, want %d, sent=%d", enabled, i+1, c.AccountStatesBefore, want, c.Sent)
			}
			clear(c.Input.Payload)
			for j := range c.Decisions {
				clear(c.Decisions[j].Payload)
				c.Decisions[j].Sequence = 0
			}
		}
		if !reflect.DeepEqual(before, r.snapshot(t)) {
			t.Fatal("lookup aliases committed evidence")
		}
	}
}

// TestResumeRebuildsStateCount checks that a recorder resumed from the
// log rebuilds each group's count of earlier account states, which lives in
// memory only, so a reply served after a restart numbers its decisions as
// the first answer did (ADR 0030 §1, ADR 0027 §6).
func TestResumeRebuildsStateCount(t *testing.T) {
	steps := stateSteps(t, "unmarked_bar_error")
	closeStep := stateSteps(t, "release_after_state")[2]
	closeStep.in.Sequence = 4
	steps = append(steps, closeStep)
	for _, enabled := range []bool{false, true} {
		source := newStateRun(t, steps, enabled, intact)
		source.commit(t, steps, intact)
		dest := newStateRun(t, steps, enabled, intact)
		if _, _, _, err := resumeStateRun(t, source, dest, steps[len(steps)-1]); err != nil {
			t.Fatalf("writer %t: resume: %v", enabled, err)
		}
		for i, step := range steps {
			want, _ := source.Committed(step.in.ID)
			got, ok := dest.Committed(step.in.ID)
			if !ok || got.AccountStatesBefore != want.AccountStatesBefore || got.WritesAccountState != enabled {
				t.Fatalf("writer %t, input %d: resumed earlier states=%d writes=%t, want %d and %t", enabled, i+1, got.AccountStatesBefore, got.WritesAccountState, want.AccountStatesBefore, enabled)
			}
			if enabled && i > 1 && got.AccountStatesBefore == 0 {
				t.Fatalf("input %d: the fixture must count earlier states", i+1)
			}
		}
	}
}
