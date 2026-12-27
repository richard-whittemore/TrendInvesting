package journal_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Every state belongs to the same account and strategy as the run's
// first state, even before a valid final replacement (ADR 0030 §§1–2).
func checkStateRunIdentity(t *testing.T) {
	release := stateSteps(t, "release_after_state")
	quiet := slices.Clone(release)
	quiet[1].prefix = fatalPrefix(t, quiet[1].in, "release")
	quiet[2].prefix = nil

	interleaved := slices.Clone(release)
	in := release[2].in
	var second event.OrderReleasedPayload
	stateCheck(t, event.DecodeStrict(release[2].prefix[0].Payload, &second))
	second.PlanID, second.ClientOrderID = "order-planned:tw-2", "tw-2"
	interleaved[2].prefix = append(slices.Concat(release[2].prefix, fatalPrefix(t, in, "engine_state")),
		stateEnvelope(t, in, "release-2", event.OrderReleasedEventType, second.SchemaVersion(), second))

	// The stub links replacements to input 2. Supply input 4's complete
	// control explicitly so it follows the intact replacement at input 3.
	fourth := stateStep{in: markedInput(t, in, "snapshot", "snapshot", 4)}
	state, err := buildState(t, release[0].in.ID, fourth, false)
	stateCheck(t, err)
	changeRunState(t, &state, func(p *event.AccountStatePayload) { p.PreviousStateID = new("account-state:3") })
	fourth.prefix = append(fatalPrefix(t, fourth.in, "release"), state)
	later := append(slices.Clone(release), fourth)
	later[2].prefix = nil

	foreignAccount := func(p *event.AccountStatePayload) {
		p.AccountID = "foreign-account"
		for i := range p.Standing {
			p.Standing[i].AccountID = p.AccountID
		}
	}
	foreignStrategy := func(p *event.AccountStatePayload) {
		p.StrategyID = event.TargetWeightStrategyMomentum
		p.Strategy = event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}}
		p.Releases = []event.StateRelease{}
		p.CashAccount = []event.StateCashAccount{}
	}
	type identityCase struct {
		name, diagnostic string
		steps            []stateStep
		control          stateFault
		extra            []int // Insert copies of the intact state at these emission indexes.
		index            int
		change           func(*event.AccountStatePayload)
	}
	cases := []identityCase{
		{"account/a", "account mismatch", release, intact, nil, 1, foreignAccount},
		{"account/b", "account mismatch", quiet, intact, nil, 0, foreignAccount},
		{"account/c", "account mismatch", release, intact, []int{1}, 1, foreignAccount},
		{"account/a_input4", "account mismatch", later, dropState, nil, 1, foreignAccount},
		{"account/first_group", "account mismatch", quiet[:2], intact, []int{1}, 2, foreignAccount},
		{"strategy", "strategy mismatch", release, intact, nil, 1, foreignStrategy},
	}
	// Release, state, engine state, state, state, second release, state.
	for _, i := range []int{1, 3, 4, 6} {
		cases = append(cases, identityCase{fmt.Sprintf("account/d/%d", i), "account mismatch", interleaved, intact, []int{1, 3, 4}, i, foreignAccount})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps := slices.Clone(tc.steps)
			last := len(steps) - 1
			step := steps[last]
			control := newStateRun(t, steps, true, tc.control)
			control.commit(t, steps, tc.control)
			recorded := control.Entries()
			decisions := slices.Clone(control.emitted)
			prior := recorded[:len(recorded)-1-len(decisions)]
			control.checkState(t, step, recorded[len(recorded)-1].Envelope, prior)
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

			// Replay the same emissions from an opted-out log so the
			// identity check alone must stop the resumed recorder.
			steps[last].prefix = decisions
			source := newStateRun(t, steps, false, dropState)
			source.commit(t, steps, dropState)
			assertEntries(t, source.Entries(), joined(prior, group))
			want := fmt.Sprintf("journal: event %s at input %d: strategy.account.state at emission %d: %s",
				step.in.ID, step.in.Sequence, tc.index, tc.diagnostic)
			diagnostic := func(err error, _ string) bool { return hasStampCause(err, "", want) }
			source.checkRejectedEmissions(t, steps, dropState, decisions, prior, group, matchingPrefix, diagnostic, want)
		})
	}
}

func changeRunState(t *testing.T, state *event.Envelope, change func(*event.AccountStatePayload)) event.AccountStatePayload {
	t.Helper()
	p, err := event.DecodeAccountState(state.Payload, state.SchemaVersion)
	stateCheck(t, err)
	change(&p)
	stateCheck(t, p.Validate())
	state.Payload, err = json.Marshal(p)
	stateCheck(t, err)
	state.PayloadHash = event.HashPayload(state.Payload)
	return p
}
