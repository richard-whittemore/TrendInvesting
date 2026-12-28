package journal_test

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// A matching log proves reproduction only. The destination chooses whether
// to check each state at its own version before commit (ADR 0030 §§1, 4).
func checkStrictStateResume(t *testing.T) {
	for _, tc := range []struct {
		name, detail                    string
		version2, missingReport, optOut bool
	}{
		{name: "resume_matching_malformed/a", detail: "account state.orders must be a list"},
		{name: "resume_matching_malformed/b", detail: "unsupported account state schema version 2", version2: true},
		{name: "resume_matching_nullable", detail: "account state.report is required", missingReport: true},
		{name: "resume_opted_out_control", detail: "account state.orders must be a list", optOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := stateSteps(t, "release_after_state")
			last := len(steps) - 1
			step := steps[last]
			control, decisions := stateReleaseControl(t, steps)
			recorded := control.Entries()
			prior := recorded[:len(recorded)-1-len(decisions)]
			state := &decisions[1]
			switch {
			case tc.version2:
				state.SchemaVersion = 2
			case tc.missingReport:
				changeStateKeys(t, state, `,"report":null`, "")
			default:
				state.Payload = bytes.Replace(state.Payload, []byte(`"orders":[]`), []byte(`"orders":null`), 1)
				state.PayloadHash = event.HashPayload(state.Payload)
			}
			group := expectedGroup(step, prior, decisions)
			for _, e := range group {
				stateCheck(t, e.Envelope.Validate())
			}
			bad := group[2].Envelope
			if _, err := event.DecodeAccountState(bad.Payload, bad.SchemaVersion); err == nil || err.Error() != tc.detail {
				t.Fatalf("expected only %q, got %v", tc.detail, err)
			}

			// Supply the pair to both handlers and drop the stub's extra state.
			// Only an opted-out recorder can commit the malformed source.
			steps[last].prefix = decisions
			if tc.optOut {
				checkStateResume(t, steps, false, dropState, dropState)
				return
			}
			source := newStateRun(t, steps, false, dropState)
			source.commit(t, steps, dropState)
			assertEntries(t, source.Entries(), joined(prior, group))
			location := fmt.Sprintf("journal: event %s at input %d cannot decode strategy.account.state at emission 1: ", step.in.ID, step.in.Sequence)
			checkResumeStateFailure(t, steps, source, prior, location, tc.detail, false)
			t.Run("intact_source", func(t *testing.T) {
				checkResumeStateFailure(t, steps, control, prior, location, tc.detail, true)
			})
		})
	}
}

// Exact replay still binds the replacement to input 3, even when both
// the payload and the state ID name input 4 (ADR 0030 §§1–2, 4).
func checkMatchingInputResume(t *testing.T) {
	steps := stateSteps(t, "release_after_state")
	source, prior, _ := stateReplacementSource(t, steps, false, wrongInputPair(t))
	step := steps[2]
	want := fmt.Sprintf("journal: event %s at input %d: strategy.account.state at emission 1: input sequence mismatch",
		step.in.ID, step.in.Sequence)
	checkResumeStateFailure(t, steps, source, prior, "", want, false)
	t.Run("opted_out", func(t *testing.T) {
		original := source.snapshot(t)
		dest := newStateRun(t, steps, false, dropState)
		_, _, _, err := resumeStateRun(t, source, dest, step)
		stateCheck(t, err)
		dest.checkReproduced(t, original)
	})
}

func checkResumeStateFailure(t *testing.T, steps []stateStep, source *stateRun, prior []journal.Entry, location, detail string, changed bool) {
	t.Helper()
	step := steps[len(steps)-1]
	in := step.in
	for _, path := range []string{"recorder", "engine"} {
		t.Run(path, func(t *testing.T) {
			dest := newStateRun(t, steps, true, dropState)
			if path == "recorder" {
				dest.through = dest.Recorder
			}
			before, held, out, err := resumeStateRun(t, source, dest, step)
			assertEntries(t, held, prior)
			assertEntries(t, before.recovery.Entries, prior)
			if !bytes.Equal(event.CanonicalEnvelopeBytes(dest.lastInput), event.CanonicalEnvelopeBytes(in)) ||
				!reflect.DeepEqual(dest.emitted, step.prefix) {
				t.Fatal("resume changed the input or the handler's release and state")
			}
			diagnostic := func(err error) bool {
				var divergence *journal.ResumeDivergenceError
				if changed {
					// The resumed group has the same length as the recorded
					// one; only the state at position 3 differs.
					recorded := source.Entries()[len(prior):]
					if recorded[2].Envelope.ID != step.prefix[1].ID {
						t.Fatalf("recorded position 3 is %s, want the state %s", recorded[2].Envelope.ID, step.prefix[1].ID)
					}
					checkStampDivergence(t, err, in.ID, 3, recorded, recorded)
				} else if errors.As(err, &divergence) {
					t.Fatalf("matching state reported as a divergence: %v", err)
				}
				return hasStampCause(err, location, detail)
			}
			checkStateCause(t, step, err, intact)
			if out != nil || !dest.Failed() || !diagnostic(err) {
				t.Fatalf("released=%d failed=%t err=%v, want %s%s", len(out), dest.Failed(), err, location, detail)
			}
			dest.checkLog(t, prior)
			dest.checkRejectionEvidence(t, step, before, held, intact, diagnostic)
		})
	}
}
