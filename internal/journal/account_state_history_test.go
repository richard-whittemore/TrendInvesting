package journal_test

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// Change only the final state's relation to the run or Apply result.
// Require local validity before testing the recorder's checks (ADR 0030 §§2–4).
func rejectStateRelation(t *testing.T, steps []stateStep, resume bool, detail string, change func(*event.AccountStatePayload, []journal.Entry)) {
	t.Helper()
	control := newStateRun(t, steps, true, intact)
	control.commit(t, steps, intact)
	last := len(steps) - 1
	step := steps[last]
	decisions := slices.Clone(control.emitted)
	recorded := control.Entries()
	prior := recorded[:len(recorded)-1-len(decisions)]
	index := len(decisions) - 1
	want := changeRunState(t, &decisions[index], func(p *event.AccountStatePayload) { change(p, prior) })
	group := expectedGroup(step, prior, decisions)
	for _, e := range group {
		d := e.Envelope
		stateCheck(t, d.Validate())
		if d.Type == event.AccountStateEventType {
			got, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			stateCheck(t, err)
			if !reflect.DeepEqual(got, want) {
				t.Fatal("state substitution did not survive decoding")
			}
		}
	}

	// Supply all emissions together and suppress the stub's extra state.
	steps[last].prefix = decisions
	message := fmt.Sprintf("journal: event %s at input %d: strategy.account.state at emission %d: %s", step.in.ID, step.in.Sequence, index, detail)
	if resume {
		source := newStateRun(t, steps, false, dropState)
		source.commit(t, steps, dropState)
		assertEntries(t, source.Entries(), joined(prior, group))
		checkResumeStateFailure(t, steps, source, prior, "", message, false)
		return
	}
	diagnostic := func(err error, _ string) bool {
		if !hasStampCause(err, "", message) {
			return false
		}
		// On success the only cause must be the recording error, also
		// through the engine and on retry (ADR 0030 §§1, 3).
		if step.err == nil {
			for errors.Unwrap(err) != nil {
				err = errors.Unwrap(err)
			}
			return err.Error() == message
		}
		return true
	}
	control.checkRejectedEmissions(t, steps, dropState, decisions, prior, group, matchingPrefix, diagnostic, message, "recorder", "engine")
}

func checkConfigurationLink(t *testing.T) {
	steps := stateSteps(t, "release")
	steps[0].in.ID = "opening:synthetic"
	rejectStateRelation(t, steps, false, "configuration input ID mismatch", func(p *event.AccountStatePayload, prior []journal.Entry) {
		p.Start.ConfigurationInputID = "configuration:" + prior[0].Envelope.ConfigurationHash
	})
}

func checkFirstWithPredecessor(t *testing.T) {
	for _, variant := range []string{"a", "b"} {
		t.Run(variant, func(t *testing.T) {
			steps := stateSteps(t, "release")
			rejectStateRelation(t, steps, false, "missing first start", func(p *event.AccountStatePayload, prior []journal.Entry) {
				p.Start = nil
				p.PreviousStateID = &prior[0].Envelope.ID
				if variant == "b" {
					p.PreviousStateID = new("account-state:1")
				}
			})
		})
	}
}

func checkSecondStart(t *testing.T) {
	steps := stateSteps(t, "release_after_state")
	rejectStateRelation(t, steps, false, "second start", func(p *event.AccountStatePayload, prior []journal.Entry) {
		d := prior[len(prior)-1].Envelope
		first, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		stateCheck(t, err)
		p.Start, p.PreviousStateID = first.Start, nil
		p.Standing, p.Book = first.Standing, first.Book
	})
}

func checkPredecessor(t *testing.T) {
	t.Run("a", func(t *testing.T) { rejectStalePredecessor(t, false, false) })
	t.Run("b", func(t *testing.T) { rejectStalePredecessor(t, true, false) })
}

// The ordinary refusal at input 3 commits a replacement, so input 4
// must follow it even if input 4 is itself refused (ADR 0030 §§2–3).
func rejectStalePredecessor(t *testing.T, refused, resume bool) {
	steps := stateSteps(t, "quiet_first")
	base := steps[0].in
	earlier := refusalStep(t, base, "lifecycle", "earlier", "plain", 3)
	last := stateStep{in: markedInput(t, base, "lifecycle", "status", 4)}
	if refused {
		last = refusalStep(t, base, "lifecycle", "status", "plain", 4)
	}
	last.prefix = append(fatalPrefix(t, last.in, "release"), last.prefix...)
	steps = append(steps, earlier, last)
	rejectStateRelation(t, steps, resume, "predecessor mismatch", func(p *event.AccountStatePayload, prior []journal.Entry) {
		if *p.PreviousStateID != "account-state:3" || prior[2].Envelope.ID != "account-state:2" {
			t.Fatal("expected committed states 2 and 3 before the substitution")
		}
		p.PreviousStateID = &prior[2].Envelope.ID
	})
}

func checkPredecessorOnResume(t *testing.T) {
	rejectStalePredecessor(t, false, true)
}
