package journal_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func replacementFixtures(t *testing.T) (release, quiet, interleaved []stateStep) {
	t.Helper()
	release = stateSteps(t, "release_after_state")
	quiet = slices.Clone(release)
	quiet[2].prefix = nil

	interleaved = slices.Clone(release)
	in := release[2].in
	var second event.OrderReleasedPayload
	stateCheck(t, event.DecodeStrict(release[2].prefix[0].Payload, &second))
	second.PlanID, second.ClientOrderID = "order-planned:tw-2", "tw-2"
	interleaved[2].prefix = append(slices.Concat(release[2].prefix, fatalPrefix(t, in, "engine_state")),
		stateEnvelope(t, in, "release-2", event.OrderReleasedEventType, second.SchemaVersion(), second))

	return release, quiet, interleaved
}

// Every state envelope must use the recorded input sequence in canonical
// decimal form, even when a later state has the right ID (ADR 0030 §2).
func checkStateID(t *testing.T) {
	release, quiet, interleaved := replacementFixtures(t)
	for _, tc := range []struct {
		name, id string
		steps    []stateStep
		extra    []int
		index    int
	}{
		{"wrong_sequence", "account-state:4", release, nil, 1},
		{"leading_zero", "account-state:03", release, nil, 1},
		{"missing_prefix", "3", release, nil, 1},
		{"extra_digit", "account-state:30", release, nil, 1},
		{"wrong_prefix", "other-account-state:3", release, nil, 1},
		{"uppercase_prefix", "ACCOUNT-STATE:3", release, nil, 1},
		// Release, state, engine state, state, state, second release, state.
		{"wrong_sequence_in_middle", "account-state:4", interleaved, []int{1, 3, 4}, 3},
		{"wrong_sequence_without_release", "account-state:4", quiet, nil, 0},
	} {
		fault := stateEnvelopeFault{tc.name, "state ID", tc.steps, tc.extra, tc.index,
			func(_, d *event.Envelope) { d.ID = tc.id }}
		fault.check(t)
	}
}

// Change one replacement envelope after committing the intact control.
// The input can carry the same defect without changing the run (ADR 0030 §§1–2).
type stateEnvelopeFault struct {
	name, field string
	steps       []stateStep
	extra       []int // Insert copies of the intact state at these emission indexes.
	index       int
	change      func(in, state *event.Envelope)
}

func (tc stateEnvelopeFault) check(t *testing.T) {
	t.Helper()
	t.Run(tc.name, func(t *testing.T) {
		steps := slices.Clone(tc.steps)
		step := &steps[len(steps)-1]
		control := newStateRun(t, steps, true, intact)
		control.commit(t, steps, intact)
		recorded := control.Entries()
		decisions := slices.Clone(control.emitted)
		prior := recorded[:len(recorded)-1-len(decisions)]
		final := decisions[len(decisions)-1]
		for _, i := range tc.extra {
			decisions = slices.Insert(decisions, i, final)
		}
		wantID := fmt.Sprintf("account-state:%d", step.in.Sequence)
		if d := decisions[tc.index]; d.Type != event.AccountStateEventType || d.ID != wantID {
			t.Fatalf("expected %s at emission %d, got %s %s", wantID, tc.index, d.Type, d.ID)
		}
		tc.change(&step.in, &decisions[tc.index])
		group := expectedGroup(*step, prior, decisions)
		stateCheck(t, group[0].Envelope.Validate())
		for i, entry := range group[1:] {
			d := entry.Envelope
			stateCheck(t, d.Validate())
			if i == tc.index {
				_, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
				stateCheck(t, err)
			} else if d.Type == event.AccountStateEventType {
				control.checkState(t, *step, d, prior)
			}
		}

		// An opted-out source records the same envelopes so replay matches
		// byte for byte and only the state check can stop resume.
		step.prefix = decisions
		source := newStateRun(t, steps, false, dropState)
		source.commit(t, steps, dropState)
		assertEntries(t, source.Entries(), joined(prior, group))
		want := fmt.Sprintf("journal: event %s at input %d: strategy.account.state at emission %d: %s mismatch",
			step.in.ID, step.in.Sequence, tc.index, tc.field)
		diagnostic := func(err error, _ string) bool { return hasStampCause(err, "", want) }
		source.checkRejectedEmissions(t, steps, dropState, decisions, prior, group, matchingPrefix, diagnostic, want)
	})
}
