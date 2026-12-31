package journal_test

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A readable state must name the actual recorded input, even on
// an ordinary error and even before a valid final state (ADR 0030 §§1–3).
func checkStateInputBinding(t *testing.T) {
	release := stateSteps(t, "release_after_state")
	bar := stateSteps(t, "unmarked_bar_error")
	bar[2].prefix = fatalPrefix(t, bar[2].in, "release")

	config := stateSteps(t, "second_configuration")[1]
	config.in.Sequence = 3
	config.in.EventTime, config.in.RecordedAt = release[2].in.EventTime, release[2].in.RecordedAt
	config.prefix = fatalPrefix(t, config.in, "release")

	refused := refusalStep(t, release[0].in, "lifecycle", "status", "plain", 3)
	refused.prefix = append(fatalPrefix(t, refused.in, "release"), refused.prefix...)
	refusedStatus := append(stateSteps(t, "quiet_first"), refused)
	appliedStatus := builderReport(t, "quiet")
	appliedStatus[2].prefix = fatalPrefix(t, appliedStatus[2].in, "release")
	fill := builderReport(t, "release")

	// The repeat names the earlier execution in its report only. The
	// state still belongs to the new input (ADR 0030 §2).
	original := markedInput(t, release[0].in, "last_sell", "original", 2)
	repeat := markedInput(t, release[0].in, "last_sell", "repeat", 3)
	repeat.Payload, repeat.PayloadHash = original.Payload, original.PayloadHash
	repeated := []stateStep{
		release[0],
		{in: original},
		{in: repeat, prefix: fatalPrefix(t, repeat, "release"), repeatOf: original.ID},
	}

	quiet := slices.Clone(release)
	quiet[2].prefix = nil
	interleaved := slices.Clone(release)
	in := release[2].in
	var second event.OrderReleasedPayload
	stateCheck(t, event.DecodeStrict(release[2].prefix[0].Payload, &second))
	second.PlanID, second.ClientOrderID = "order-planned:tw-2", "tw-2"
	interleaved[2].prefix = append(slices.Concat(release[2].prefix, fatalPrefix(t, in, "engine_state")),
		stateEnvelope(t, in, "release-2", event.OrderReleasedEventType, second.SchemaVersion(), second))

	foreignID := func(p *event.AccountStatePayload) { p.InputID = "foreign-input" }
	retirement := func(p *event.AccountStatePayload) { p.InputType = event.OrderRetiredEventType }
	type bindingCase struct {
		name, diagnostic string
		steps            []stateStep
		extra            []int // Insert copies of the intact state at these emission indexes.
		index            int
		change           func(*event.AccountStatePayload)
	}
	cases := []bindingCase{
		{"first_state_id", "input ID mismatch", stateSteps(t, "quiet_first"), nil, 0, foreignID},
		{"id/a", "input ID mismatch", release, nil, 1, foreignID},
		{"id/b", "input ID mismatch", bar, nil, 1, foreignID},
		{"id/c", "input ID mismatch", builderSnapshot(t, "urgent_sale", "later"), nil, 1, foreignID},
		{"id/d/0", "input ID mismatch", quiet, []int{0}, 0, foreignID},
		{"id/e", "input ID mismatch", append(stateSteps(t, "quiet_first"), config), nil, 1, foreignID},
		{"id/ordinary_refusal", "input ID mismatch", refusedStatus, nil, 2, foreignID},
		{"type", "input type mismatch", release, nil, 1, func(p *event.AccountStatePayload) { p.InputType = event.CompletedBarEventType }},
		{"sequence/a", "input sequence mismatch", release, nil, 1, func(p *event.AccountStatePayload) { p.InputSequence = 4 }},
		{"sequence/b", "input sequence mismatch", release, nil, 1, func(p *event.AccountStatePayload) { p.InputSequence = 2 }},
		{"report_id/a", "input ID mismatch", appliedStatus, nil, 1, foreignID},
		// Restates id/ordinary_refusal under the report row's name, so the
		// refused status report row keeps its own subtest (ADR 0030 §2).
		{"report_id/b", "input ID mismatch", refusedStatus, nil, 2, foreignID},
		// Keep the applied execution consistent with the state so only
		// comparison with the recorded input exposes the fault (ADR 0030 §2).
		{"report_id/c", "input ID mismatch", fill, nil, 1, func(p *event.AccountStatePayload) {
			foreignID(p)
			p.Fills[0].InputID = p.InputID
		}},
		{"report_id/d", "input sequence mismatch", fill, nil, 1, func(p *event.AccountStatePayload) {
			p.InputSequence, p.Fills[0].InputSequence = 4, 4
		}},
		{"report_type_and_repeat/a1", "input type mismatch", appliedStatus, nil, 1, retirement},
		{"report_type_and_repeat/a2", "input type mismatch", refusedStatus, nil, 2, retirement},
		{"report_type_and_repeat/b", "input ID mismatch", repeated, nil, 1, func(p *event.AccountStatePayload) {
			p.InputID = original.ID
		}},
	}
	// Release, state, engine state, state, state, second release, state.
	for _, i := range []int{1, 3, 4, 6} {
		cases = append(cases, bindingCase{fmt.Sprintf("id/d/%d", i), "input ID mismatch", interleaved, []int{1, 3, 4}, i, foreignID})
	}
	// Type and sequence are bound on an ordinary error and on every
	// earlier state too, not only on a successful final state (ADR 0030 §§1–3).
	barType := func(p *event.AccountStatePayload) { p.InputType = event.CompletedBarEventType }
	closeType := func(p *event.AccountStatePayload) { p.InputType = event.SessionClosedEventType }
	staleSequence := func(p *event.AccountStatePayload) { p.InputSequence = 2 }
	cases = append(cases,
		bindingCase{"type/error", "input type mismatch", bar, nil, 1, closeType},
		bindingCase{"type/earlier", "input type mismatch", interleaved, []int{1, 3, 4}, 1, barType},
		bindingCase{"sequence/error", "input sequence mismatch", bar, nil, 1, staleSequence},
		bindingCase{"sequence/earlier_bar_error", "input sequence mismatch", bar, []int{1}, 1, staleSequence},
		bindingCase{"sequence/earlier_ordinary_refusal", "input sequence mismatch", refusedStatus, []int{1}, 1, staleSequence},
		bindingCase{"sequence/earlier", "input sequence mismatch", interleaved, []int{1, 3, 4}, 3, staleSequence},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps := slices.Clone(tc.steps)
			last := len(steps) - 1
			step := steps[last]
			control := newStateRun(t, steps, true, intact)
			control.commit(t, steps, intact)
			recorded := control.Entries()
			decisions := slices.Clone(control.emitted)
			prior := recorded[:len(recorded)-1-len(decisions)]
			final := decisions[len(decisions)-1]
			for _, i := range tc.extra {
				decisions = slices.Insert(decisions, i, final)
			}
			p := changeRunState(t, &decisions[tc.index], tc.change)

			group := expectedGroup(step, prior, decisions)
			stateCheck(t, group[0].Envelope.Validate())
			for i, entry := range group[1:] {
				d := entry.Envelope
				stateCheck(t, d.Validate())
				if i == tc.index {
					got, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
					stateCheck(t, err)
					if d.Type != event.AccountStateEventType || !reflect.DeepEqual(got, p) {
						t.Fatalf("wrong substitution at emission %d", i)
					}
				} else if d.Type == event.AccountStateEventType {
					control.checkState(t, step, d, prior)
				}
			}

			// Supply all emissions and suppress the stub's extra state. Replay
			// an identical opted-out log so divergence cannot cause rejection.
			steps[last].prefix = decisions
			source := newStateRun(t, steps, false, dropState)
			source.commit(t, steps, dropState)
			assertEntries(t, source.Entries(), joined(prior, group))
			want := fmt.Sprintf("journal: event %s at input %d: strategy.account.state at emission %d: %s",
				step.in.ID, step.in.Sequence, tc.index, tc.diagnostic)
			diagnostic := func(err error, _ string) bool {
				return exactStateError(err, step.err, want)
			}
			source.checkRejectedEmissions(t, steps, dropState, decisions, prior, group, matchingPrefix, diagnostic, want)
		})
	}
}

// Strip the engine and retry wrappers, then require the original Apply
// error and only the expected state problems in order (ADR 0030 §§2–4).
func exactStateError(err, applyErr error, problems ...string) bool {
	for errors.Unwrap(err) != nil {
		err = errors.Unwrap(err)
	}
	for _, problem := range problems {
		if !hasStampCause(err, "", problem) {
			return false
		}
	}
	want := strings.Join(problems, "\n")
	if applyErr != nil {
		want = applyErr.Error() + "\n" + want
	}
	return err != nil && err.Error() == want
}
