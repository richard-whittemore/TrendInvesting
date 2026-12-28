package journal_test

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// Start from a committed control and change only its finished emissions,
// before the recorder stamps them (ADR 0030 §§1, 3).
type conclusion struct {
	steps     []stateStep
	step      stateStep
	control   *stateRun
	prior     []journal.Entry
	decisions []event.Envelope
}

func intactConclusion(t *testing.T, steps []stateStep) conclusion {
	t.Helper()
	control := newStateRun(t, steps, true, intact)
	control.commit(t, steps, intact)
	recorded := control.Entries()
	decisions := slices.Clone(control.emitted)
	prior := recorded[:len(recorded)-1-len(decisions)]
	return conclusion{steps, steps[len(steps)-1], control, prior, decisions}
}

// Even a byte-identical replay must fail the same check. Only the
// original journal retains the offending group (ADR 0030 §§1, 4).
func (c conclusion) reject(t *testing.T, detail string) {
	t.Helper()
	in := c.step.in
	group := expectedGroup(c.step, c.prior, c.decisions)
	marks := 0
	for _, entry := range group {
		d := entry.Envelope
		stateCheck(t, d.Validate())
		if d.Type == event.InputRefusedEventType {
			marks++
		}
		if d.Type == event.AccountStateEventType {
			c.control.checkState(t, c.step, d, c.prior)
		}
	}

	// Supply the entire group, suppressing just the stub's extra state.
	// Fatal inputs skip the builder and have no state to suppress.
	steps := slices.Clone(c.steps)
	last := len(steps) - 1
	steps[last].prefix = c.decisions
	source := newStateRun(t, steps, false, dropState)
	source.commit(t, steps[:last], intact)
	out, err := source.through.Apply(t.Context(), in)
	checkStateCause(t, c.step, err, dropState)
	if source.Failed() || len(out) != len(c.decisions) || source.builds != c.control.builds {
		t.Fatalf("opted-out source failed to reproduce %s: %v", in.ID, err)
	}
	wantEntries := joined(c.prior, group)
	source.checkLog(t, wantEntries)
	source.checkJournal(t, wantEntries)
	if marks == 2 {
		refusal := journal.Refusals(source.Entries())[len(c.prior)]
		if !errors.Is(refusal.Damaged, journal.ErrMoreThanOneMark) || refusal.Reason != "" ||
			errors.Is(refusal.Damaged, journal.ErrProcessingFailed) {
			t.Fatalf("two marks must leave the outcome unknown: %+v", refusal)
		}
	}

	want := fmt.Sprintf("journal: event %s at input %d %s", in.ID, in.Sequence, detail)
	if c.step.err != nil {
		want = c.step.err.Error() + "\n" + want
	}
	diagnostic := func(err error, _ string) bool {
		for errors.Unwrap(err) != nil {
			err = errors.Unwrap(err)
		}
		return err != nil && err.Error() == want
	}
	source.checkRejectedEmissions(t, steps, dropState, c.decisions, c.prior, group, matchingPrefix, diagnostic, want)
}

func lifecycleConclusion(t *testing.T, variant string) []stateStep {
	t.Helper()
	steps := stateSteps(t, "quiet_first")
	return append(steps, refusalStep(t, steps[0].in, "lifecycle", "lifecycle", variant, 3))
}

func checkDuplicateStates(t *testing.T) {
	for _, tc := range []struct {
		name, fixture string
		at            int
	}{
		{"quiet_first", "quiet_first", 0},
		{"release", "release_after_state", 1},
		{"before_release", "release_after_state", 0},
		{"unmarked_bar", "unmarked_bar_error", 0},
		{"ordinary", "lifecycle", 0},
		{"distinct_payload", "release_after_state", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var steps []stateStep
			if tc.fixture == "lifecycle" {
				steps = lifecycleConclusion(t, "plain")
			} else {
				steps = stateSteps(t, tc.fixture)
			}
			c := intactConclusion(t, steps)
			final := c.decisions[len(c.decisions)-1]
			extra := final
			if tc.name == "distinct_payload" {
				changeRunState(t, &extra, func(p *event.AccountStatePayload) { p.Strategy.Boost.Latched = true })
				got, err := event.DecodeAccountState(extra.Payload, extra.SchemaVersion)
				stateCheck(t, err)
				original, err := event.DecodeAccountState(final.Payload, final.SchemaVersion)
				stateCheck(t, err)
				if !got.Strategy.Boost.Latched || original.Strategy.Boost.Latched ||
					bytes.Equal(extra.Payload, final.Payload) || extra.PayloadHash == final.PayloadHash {
					t.Fatal("expected distinct valid states with different latches and hashes")
				}
				got.Strategy.Boost.Latched = false
				if !reflect.DeepEqual(got, original) {
					t.Fatal("changed more than the Boost latch")
				}
			}
			c.decisions = slices.Insert(c.decisions, tc.at, extra)
			c.reject(t, fmt.Sprintf("has duplicate strategy.account.state at emission %d before the final state", tc.at))
		})
	}
}

func checkStateNotLast(t *testing.T) {
	for _, name := range []string{"release", "engine_state"} {
		t.Run(name, func(t *testing.T) {
			c := intactConclusion(t, stateSteps(t, "release_after_state"))
			if len(c.decisions) != 2 || c.decisions[0].Type != event.OrderReleasedEventType ||
				c.decisions[1].Type != event.AccountStateEventType {
				t.Fatal("expected a release followed by one state")
			}
			if name == "release" {
				c.decisions[0], c.decisions[1] = c.decisions[1], c.decisions[0]
			} else {
				tail := fatalPrefix(t, c.step.in, "engine_state")
				if len(tail) != 1 || tail[0].Type != event.EngineStateEventType {
					t.Fatal("expected one trailing engine state")
				}
				c.decisions = append(c.decisions, tail[0])
			}
			c.reject(t, "is missing final strategy.account.state decision")
		})
	}
}

func conclusionMark(t *testing.T, in event.Envelope, version uint32, inputType, reason string) event.Envelope {
	t.Helper()
	if version == 2 {
		return stateEnvelope(t, in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, 2,
			event.InputProcessingFailedPayload{InputID: in.ID, InputType: inputType, Outcome: event.OutcomeProcessingFailed, Reason: reason})
	}
	return stateEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
		event.InputRefusedPayload{InputID: in.ID, InputType: inputType, Reason: reason})
}

// Build a separate run at the same input position. A typed stopping
// refusal names its own input in the reason, so also use a plain refusal
// with the recipient's exact error text (ADR 0030 §3).
func donorMark(t *testing.T, recipient stateStep, sameReason bool) event.Envelope {
	t.Helper()
	steps := stateSteps(t, "quiet_first")
	in := recipient.in
	_, version, reason := fatalMarkExpectation(recipient)
	var donor stateStep
	if in.Type == event.OrderLifecycleEventType {
		donor = refusalStep(t, steps[0].in, "lifecycle", "donor", "plain", in.Sequence)
	} else {
		kind := "snapshot"
		if in.Type == event.FillEventType {
			kind = "fill"
		}
		other := markedInput(t, steps[0].in, kind, "donor", in.Sequence)
		donor.in = other
		if sameReason {
			donor.err = errors.New(reason)
		} else {
			var original *event.ProcessingFailedError
			if !errors.As(recipient.err, &original) {
				t.Fatal("expected typed failure")
			}
			donor.err = stateFailure(t, event.ProcessingFailedError{InputID: other.ID, InputType: other.Type,
				Refused: original.Refused, Err: errors.New(original.Err.Error())})
			if original.Refused {
				reason = donor.err.Error()
			}
		}
		donor.prefix = append(fatalPrefix(t, other, "release"), conclusionMark(t, other, version, other.Type, reason))
	}
	run := intactConclusion(t, append(steps, donor))
	index := len(donor.prefix) - 1
	mark := run.control.Entries()[len(run.prior)+1+index].Envelope
	got, err := event.RefusalMarkReason(donor.in, mark)
	stateCheck(t, err)
	id, _, _ := fatalMarkExpectation(donor)
	if donor.in.ID == in.ID || donor.in.Type != in.Type || donor.in.Sequence != in.Sequence ||
		!donor.in.EventTime.Equal(in.EventTime) || !donor.in.RecordedAt.Equal(in.RecordedAt) ||
		donor.in.ConfigurationHash != in.ConfigurationHash || donor.in.StrategyVersion != in.StrategyVersion ||
		mark.Type != event.InputRefusedEventType || mark.SchemaVersion != version || mark.ID != id || got != reason {
		t.Fatalf("wrong donor for %s: %+v", in.ID, mark)
	}
	return run.decisions[index]
}

const wrongGroupInput = "the refusal does not match its group's input"

// Check the substituted mark after predicting the recipient's stamp.
// A complete opposite outcome is locally readable but contradicts Apply
// (ADR 0030 §3).
func (c conclusion) checkMark(t *testing.T, index int, defect string) {
	t.Helper()
	mark := expectedGroup(c.step, c.prior, c.decisions)[index+1].Envelope
	stateCheck(t, mark.Validate())
	in := c.step.in
	id, version, reason := fatalMarkExpectation(c.step)
	got, err := event.RefusalMarkReason(in, mark)
	switch defect {
	case "foreign", "foreign_same_reason", "foreign_prefix", "payload_input_type":
		if err == nil || err.Error() != wrongGroupInput {
			t.Fatalf("emission %d: expected a mark for another input, got %v", index, err)
		}
		return
	case "version_3", "unsupported_prefix":
		if err == nil || err.Error() != "expected a version 1 refusal or version 2 processing failure" {
			t.Fatalf("emission %d: expected unsupported version, got %v", index, err)
		}
		return
	case "opposite_outcome", "conflicting_v2":
		if version == 1 {
			id, version = "input-processing-failed:"+in.ID, 2
		} else {
			id, version = "input-refused:"+in.ID, 1
		}
	}
	stateCheck(t, err)
	if mark.Type != event.InputRefusedEventType || mark.SchemaVersion != version || mark.ID != id || got != reason {
		t.Fatalf("wrong mark at emission %d: %+v", index, mark)
	}
}

func checkWrongMarks(t *testing.T) {
	for _, tc := range []struct {
		name, kind, outcome string
		defects             []string
	}{
		{"ordinary", "lifecycle", "plain", []string{"foreign", "version_3", "opposite_outcome"}},
		{"F", "fill", "counted", []string{"foreign", "payload_input_type", "opposite_outcome"}},
		{"S", "snapshot", "stopping", []string{"foreign", "foreign_same_reason", "payload_input_type", "opposite_outcome"}},
	} {
		for _, defect := range tc.defects {
			t.Run(tc.name+"/"+defect, func(t *testing.T) {
				var steps []stateStep
				if tc.name == "ordinary" {
					steps = lifecycleConclusion(t, "plain")
				} else {
					steps = fatalSteps(t, tc.kind, "later", tc.outcome)
					step := &steps[len(steps)-1]
					step.prefix = append(fatalPrefix(t, step.in, "release"), step.prefix...)
				}
				c := intactConclusion(t, steps)
				in := c.step.in
				index := len(c.step.prefix) - 1
				id, version, reason := fatalMarkExpectation(c.step)
				want := fmt.Sprintf("is missing final strategy.input.refused version %d mark %s with its original reason", version, id)
				if tc.name == "ordinary" {
					want = "has no valid strategy.input.refused mark. An ordinary refusal needs its own version 1 mark " +
						"immediately before the final state, with the exact error text from Apply as its reason"
				}
				switch defect {
				case "foreign", "foreign_same_reason":
					c.decisions[index] = donorMark(t, c.step, defect == "foreign_same_reason")
				case "version_3":
					c.decisions[index].SchemaVersion = 3
				case "payload_input_type":
					other := event.OrderLifecycleEventType
					if tc.name == "S" {
						other = event.ReconciliationEventType
					}
					c.decisions[index] = conclusionMark(t, in, version, other, reason)
					want += "\n" + wrongGroupInput
				case "opposite_outcome":
					opposite := event.InputProcessingFailedVersion
					if version == event.InputProcessingFailedVersion {
						opposite = event.InputRefusedSchemaVersion
					}
					c.decisions[index] = conclusionMark(t, in, opposite, in.Type, reason)
				}
				c.checkMark(t, index, defect)
				c.reject(t, want)
			})
		}
	}
}

func checkDuplicateMarks(t *testing.T) {
	for _, defect := range []string{"adjacent", "separated", "conflicting_v2", "foreign_prefix", "unsupported_prefix"} {
		t.Run(defect, func(t *testing.T) {
			c := intactConclusion(t, lifecycleConclusion(t, "with_prefix"))
			in := c.step.in
			if len(c.decisions) != 3 || c.decisions[0].Type != event.EngineStateEventType ||
				c.decisions[2].Type != event.AccountStateEventType {
				t.Fatal("expected an explanation, refusal mark and state")
			}
			extra := c.decisions[1]
			index := 0
			switch defect {
			case "adjacent":
				index = 1
			case "conflicting_v2":
				extra = conclusionMark(t, in, 2, in.Type, c.step.err.Error())
			case "foreign_prefix":
				extra = donorMark(t, c.step, false)
			case "unsupported_prefix":
				extra.SchemaVersion = 3
			}
			c.decisions = slices.Insert(c.decisions, index, extra)
			c.checkMark(t, index, defect)
			c.checkMark(t, 2, "intact")
			c.reject(t, fmt.Sprintf("has multiple strategy.input.refused marks at emission %d and emission 2", index))
		})
	}
}

// A successful Apply and inputs that never record refusals forbid even
// one mark, with or without a required final state (ADR 0030 §§1, 3–4).
func TestStateRecordingUnexpectedMarks(t *testing.T) {
	for _, fixture := range []string{"applied_fill", "plain_bar_error", "opening", "failed_bar"} {
		for _, variant := range []string{"v1", "v2", "foreign", "unsupported", "duplicate"} {
			t.Run(fixture+"/"+variant, func(t *testing.T) {
				var steps []stateStep
				switch fixture {
				case "applied_fill":
					steps = builderReport(t, "release")
				case "plain_bar_error":
					steps = stateSteps(t, "unmarked_bar_error")
				case "opening":
					steps = stateSteps(t, "quiet_first")[:1]
					if variant == "duplicate" {
						steps[0].prefix = []event.Envelope{}
					}
				case "failed_bar":
					steps = unmarkedFailureSteps(t)
				}
				c := intactConclusion(t, steps)
				in := c.step.in
				index := len(c.step.prefix)
				// Only the fill can have a locally valid mark. For the other
				// inputs keep their ID but name a type that records refusals.
				const reason = "synthetic report error"
				mark := conclusionMark(t, in, 1, event.FillEventType, reason)
				switch variant {
				case "v2":
					mark = conclusionMark(t, in, 2, event.FillEventType, reason)
				case "foreign":
					donor := stateSteps(t, "quiet_first")
					step := refusalStep(t, donor[0].in, "fill", "donor", "plain", 3)
					mark = intactConclusion(t, append(donor, step)).decisions[0]
				case "unsupported":
					mark.SchemaVersion = 3
				case "duplicate":
					c.decisions = slices.Insert(c.decisions, index, mark)
				}
				c.decisions = slices.Insert(c.decisions, index, mark)
				if fixture == "applied_fill" && (variant == "v1" || variant == "v2") {
					stamped := expectedGroup(c.step, c.prior, c.decisions)[index+1].Envelope
					got, err := event.RefusalMarkReason(in, stamped)
					stateCheck(t, err)
					if got != reason {
						t.Fatalf("wrong mark reason %q", got)
					}
				}
				c.reject(t, fmt.Sprintf("has unexpected strategy.input.refused at emission %d", index))
			})
		}
	}
}
