package journal_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func TestAccountStateWithoutDurableLog(t *testing.T) {
	steps := stateSteps(t, "release_after_state")
	control := newStateRun(t, steps, true, intact)
	control.commit(t, steps, intact)
	entries := control.Entries()
	start := len(entries) - 1 - len(control.emitted)
	err := journal.CheckAccountStateForTest(entries[:start], entries[start:])
	const want = "journal: event close at input 3: strategy.account.state at emission 1: no durable log header to compare"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("got %v, want error containing %q", err, want)
	}
}

// An unreadable committed state cannot be replaced as the identity
// reference by either of two disagreeing replacements (ADR 0030 §§2, 4).
func TestUnreadableAccountStateReference(t *testing.T) {
	steps := stateSteps(t, "release_after_state")
	steps[1].prefix = fatalPrefix(t, steps[1].in, "release")
	steps[2].prefix = nil
	control := newStateRun(t, steps, true, intact)
	control.commit(t, steps, intact)
	prior := control.Entries()[:4]
	ref := &prior[3].Envelope
	ref.SchemaVersion = 2
	stateCheck(t, ref.Validate())

	first := control.emitted[0]
	changeRunState(t, &first, func(p *event.AccountStatePayload) { p.AccountID = "foreign-account" })
	group := expectedGroup(steps[2], prior, []event.Envelope{first, control.emitted[0]})
	for _, e := range group[1:] {
		stateCheck(t, e.Envelope.Validate())
		_, err := event.DecodeAccountState(e.Envelope.Payload, e.Envelope.SchemaVersion)
		stateCheck(t, err)
	}
	err := journal.CheckAccountStateForTest(prior, group)
	const location = "journal: event close at input 3 cannot decode reference strategy.account.state account-state:2 at record 4 (decision 2, event bar:1 at input 2, emission 1): "
	if !hasStampCause(err, location, "unsupported account state schema version 2") {
		t.Errorf("lost the reference location or decode cause: %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "mismatch") {
		t.Errorf("compared replacements without a readable reference: %v", err)
	}
}

// Neither the opening configuration nor a processing failure on an
// unmarked input may supply the run's first state (ADR 0030 §§1–3).
func checkExemptStateGroups(t *testing.T) {
	for _, name := range []string{"opening", "unmarked_failure"} {
		t.Run(name, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")
			if name == "opening" {
				steps = steps[:1]
			} else {
				in := steps[1].in
				steps[1].err = stateFailure(t, event.ProcessingFailedError{
					InputID: in.ID, InputType: in.Type, Err: errors.New("synthetic bar error"),
				})
				steps[1].prefix = fatalPrefix(t, in, "engine_state")
			}
			last := len(steps) - 1
			step := &steps[last]
			in := step.in
			state, err := buildState(t, steps[0].in.ID, *step, false)
			stateCheck(t, err)
			index := len(step.prefix)
			step.prefix = append(step.prefix, state)
			if name == "opening" {
				step.prefix = append(step.prefix, fatalPrefix(t, in, "engine_state")...)
			}
			control := newStateRun(t, steps, true, intact)
			control.commit(t, steps[:last], intact)
			prior := control.Entries()
			group := expectedGroup(*step, prior, step.prefix)
			for _, e := range group {
				stateCheck(t, e.Envelope.Validate())
			}
			d := group[index+1].Envelope
			_, err = event.DecodeAccountState(d.Payload, d.SchemaVersion)
			stateCheck(t, err)

			source := newStateRun(t, steps, false, intact)
			source.commit(t, steps, intact)
			assertEntries(t, source.Entries(), joined(prior, group))
			want := fmt.Sprintf("journal: event %s at input %d has unexpected strategy.account.state at emission %d",
				in.ID, in.Sequence, index)
			diagnostic := func(err error, _ string) bool { return hasStampCause(err, "", want) }
			source.checkRejectedEmissions(t, steps, intact, step.prefix, prior, group, matchingPrefix, diagnostic, want)
		})
	}
}

// Every state belongs to the same account and strategy as the run's
// first state, even before a valid final replacement (ADR 0030 §§1–2).
func checkStateRunIdentity(t *testing.T) {
	release, quiet, interleaved := replacementFixtures(t)
	bar := stateSteps(t, "unmarked_bar_error")
	bar[2].prefix = fatalPrefix(t, bar[2].in, "release")
	refused := refusalStep(t, release[0].in, "lifecycle", "status", "plain", 3)
	refused.prefix = append(fatalPrefix(t, refused.in, "release"), refused.prefix...)
	lifecycle := append(stateSteps(t, "quiet_first"), refused)

	quiet[1].prefix = fatalPrefix(t, quiet[1].in, "release")

	// The stub links replacements to input 2. Supply input 4's complete
	// control explicitly so it follows the intact replacement at input 3.
	fourth := stateStep{in: markedInput(t, release[2].in, "snapshot", "snapshot", 4)}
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
		if p.Start != nil {
			// The Momentum dry start includes its cash rule (ADR 0030 §2, cmd/engine/testdata/momentum-dry-run.json).
			p.CashAccount = []event.StateCashAccount{{AccountID: p.AccountID, CashRule: event.CashRuleSettled}}
		}
	}
	foreignBoth := func(p *event.AccountStatePayload) {
		foreignAccount(p)
		foreignStrategy(p)
	}
	type identityCase struct {
		name        string
		diagnostics []string
		steps       []stateStep
		control     stateFault
		extra       []int // Insert copies of the intact state at these emission indexes.
		index       int
		change      func(*event.AccountStatePayload)
	}
	accountMismatch := []string{"account mismatch"}
	strategyMismatch := []string{"strategy mismatch"}
	cases := []identityCase{
		{"account/a", accountMismatch, release, intact, nil, 1, foreignAccount},
		{"account/b", accountMismatch, quiet, intact, nil, 0, foreignAccount},
		{"account/c", accountMismatch, release, intact, []int{1}, 1, foreignAccount},
		{"account/a_input4", accountMismatch, later, dropState, nil, 1, foreignAccount},
		{"account/first_group", accountMismatch, quiet[:2], intact, []int{1}, 2, foreignAccount},
		{"strategy", strategyMismatch, release, intact, nil, 1, foreignStrategy},
		{"strategy/c", strategyMismatch, release, intact, []int{1}, 1, foreignStrategy},
		{"strategy/d/3", strategyMismatch, interleaved, intact, []int{1, 3, 4}, 3, foreignStrategy},
		{"strategy/first_group", strategyMismatch, quiet[:2], intact, []int{1}, 2, foreignStrategy},
		{"both", []string{"account mismatch", "strategy mismatch"}, release, intact, nil, 1, foreignBoth},
		{"account/unmarked_bar_error", accountMismatch, bar, intact, nil, 1, foreignAccount},
		{"strategy/unmarked_bar_error", strategyMismatch, bar, intact, nil, 1, foreignStrategy},
		{"account/ordinary_refusal", accountMismatch, lifecycle, intact, nil, 2, foreignAccount},
		{"strategy/ordinary_refusal", strategyMismatch, lifecycle, intact, nil, 2, foreignStrategy},
	}
	// Release, state, engine state, state, state, second release, state.
	for _, i := range []int{1, 3, 4, 6} {
		cases = append(cases, identityCase{fmt.Sprintf("account/d/%d", i), accountMismatch, interleaved, intact, []int{1, 3, 4}, i, foreignAccount})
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
			location := fmt.Sprintf("journal: event %s at input %d: strategy.account.state at emission %d: ",
				step.in.ID, step.in.Sequence, tc.index)
			diagnostic := func(err error, _ string) bool {
				for _, detail := range tc.diagnostics {
					if !hasStampCause(err, "", location+detail) {
						return false
					}
				}
				return true
			}
			source.checkRejectedEmissions(t, steps, dropState, decisions, prior, group, matchingPrefix, diagnostic,
				location+strings.Join(tc.diagnostics, " and "))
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

// A replacement names the run opened by the log header, including the
// build, and comes from target-weight (ADR 0016, ADR 0030 §§1–2).
func checkStateRunEnvelope(t *testing.T) {
	release, quiet, interleaved := replacementFixtures(t)
	var other event.TargetWeightConfigurationPayload
	stateCheck(t, event.DecodeStrict(release[0].in.Payload, &other))
	other.AccountID = "other-synthetic-account"
	stateCheck(t, other.Validate())
	hash := event.TargetWeightConfigurationHash(other)
	id, rules, build, err := event.DecomposeStrategyVersion(release[0].in.StrategyVersion)
	stateCheck(t, err)
	version := event.ComposeStrategyVersion(id, rules, build+"-other")

	bothHash := func(in, d *event.Envelope) { in.ConfigurationHash, d.ConfigurationHash = hash, hash }
	bothVersion := func(in, d *event.Envelope) { in.StrategyVersion, d.StrategyVersion = version, version }
	foreignSource := func(_, d *event.Envelope) { d.Source = "foreign-source" }
	for _, tc := range []stateEnvelopeFault{
		{"configuration_hash/a", "configuration hash", release, nil, 1, func(_, d *event.Envelope) { d.ConfigurationHash = hash }},
		{"configuration_hash/b", "configuration hash", release, nil, 1, bothHash},
		{"configuration_hash/b_quiet", "configuration hash", quiet, nil, 0, bothHash},
		{"configuration_hash/first_group", "configuration hash", quiet[:2], []int{0}, 1, func(_, d *event.Envelope) { d.ConfigurationHash = hash }},
		{"strategy_version/a", "strategy version", release, nil, 1, func(_, d *event.Envelope) { d.StrategyVersion = "foreign-version" }},
		{"strategy_version/b", "strategy version", release, nil, 1, func(_, d *event.Envelope) { d.StrategyVersion = version }},
		{"strategy_version/c", "strategy version", release, nil, 1, bothVersion},
		{"strategy_version/c_quiet", "strategy version", quiet, nil, 0, bothVersion},
		{"strategy_version/first_group", "strategy version", quiet[:2], []int{0}, 1, func(_, d *event.Envelope) { d.StrategyVersion = version }},
		{"source/a", "source", release, nil, 1, foreignSource},
		{"source/b", "source", quiet, nil, 0, foreignSource},
		{"source/first_group", "source", quiet[:2], []int{0}, 1, foreignSource},
		{"configuration_hash/earlier", "configuration hash", interleaved, []int{1, 3, 4}, 3,
			func(_, d *event.Envelope) { d.ConfigurationHash = hash }},
	} {
		tc.check(t)
	}
	// Release, state, engine state, state, state, second release, state.
	for _, i := range []int{1, 3, 4, 6} {
		tc := stateEnvelopeFault{fmt.Sprintf("source/interleaved/%d", i), "source", interleaved, []int{1, 3, 4}, i, foreignSource}
		tc.check(t)
	}
}
