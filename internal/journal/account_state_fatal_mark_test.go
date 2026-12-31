package journal_test

import (
	"bytes"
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

func TestStateRecordingFatalFailureIdentity(t *testing.T) {
	for _, tc := range []struct{ name, kind, outcome string }{
		{"F", "fill", "counted"},
		{"S/retirement", "retirement", "stopping"},
	} {
		for _, defect := range []string{"failure_input_id", "failure_input_type"} {
			for _, wrapper := range []string{"wrapf", "join", "join_nested", "wrong_first", "matching_first", "matching_cause", "matching_nested", "wrong_first_nested"} {
				t.Run(tc.name+"/"+defect+"/"+wrapper, func(t *testing.T) {
					steps := fatalSteps(t, tc.kind, "later", tc.outcome)
					newStateRun(t, steps, true, intact).commit(t, steps, intact)
					step := &steps[len(steps)-1]
					var original *event.ProcessingFailedError
					if !errors.As(step.err, &original) {
						t.Fatal("expected a typed failure")
					}
					other := *original
					if defect == "failure_input_id" {
						other.InputID += "-other"
					} else {
						other.InputType = event.OrderLifecycleEventType
					}
					wrong := stateFailure(t, other)
					switch wrapper {
					case "wrapf":
						step.err = fmt.Errorf("context: %w", wrong)
					case "join":
						step.err = errors.Join(wrong)
					case "join_nested":
						step.err = errors.Join(errors.New("independent context"), fmt.Errorf("context: %w", wrong))
					case "wrong_first":
						step.err = errors.Join(wrong, original)
					case "matching_first", "matching_cause", "matching_nested", "wrong_first_nested":
						switch wrapper {
						case "matching_first":
							step.err = errors.Join(original, wrong)
						case "matching_cause":
							outer := *original
							outer.Err = fmt.Errorf("context: %w", wrong)
							step.err = stateFailure(t, outer)
							// Match the outer failure's exact reason for either outcome (ADR 0030 §3).
							id, version, reason := fatalMarkExpectation(*step)
							in := step.in
							if outer.Refused {
								step.prefix[0] = stateEnvelope(t, in, id, event.InputRefusedEventType, version,
									event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason})
							} else {
								step.prefix[0] = stateEnvelope(t, in, id, event.InputRefusedEventType, version,
									event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: reason})
							}
						case "matching_nested":
							step.err = fmt.Errorf("context: %w", errors.Join(original, errors.Join(stateFailure(t, *original), wrong)))
						case "wrong_first_nested":
							step.err = errors.Join(original, errors.Join(wrong, errors.New("independent context")))
						}
						for _, throughEngine := range []bool{false, true} {
							checkHiddenFailure(t, steps, wrong, throughEngine)
						}
						return
					}
					if wrong.Refused {
						// Keep the v1 reason exact so only the failure identity is wrong (ADR 0030 §3).
						mark := &step.prefix[0]
						*mark = stateEnvelope(t, step.in, mark.ID, mark.Type, mark.SchemaVersion,
							event.InputRefusedPayload{InputID: step.in.ID, InputType: step.in.Type, Reason: wrong.Error()})
					}
					rejectMissing(t, steps, wrongFailureInput, false)
					rejectMissing(t, steps, wrongFailureInput, true)
				})
			}
		}
	}
}

// The first failure and the mark match. checkStateCause therefore expects
// intact even though the second failure must stop the append (ADR 0030 §3).
func checkHiddenFailure(t *testing.T, steps []stateStep, wrong *event.ProcessingFailedError, throughEngine bool) {
	t.Helper()
	r := newStateRun(t, steps, true, intact)
	r.commit(t, steps[:len(steps)-1], intact)
	step := steps[len(steps)-1]
	before, prior, builds := r.snapshot(t), r.Entries(), r.builds
	held := joined(prior, expectedGroup(step, prior, step.prefix))
	apply := r.Apply
	if throughEngine {
		apply = r.through.Apply
	}
	in := step.in
	in.Payload = bytes.Clone(in.Payload)
	out, err := apply(t.Context(), in)
	in.Payload[0] = '!'
	for _, d := range r.emitted {
		d.Payload[0] = '!'
	}
	want := fmt.Sprintf("event %s at input %d has conflicting processing failure Refused flags", in.ID, in.Sequence)
	if wrong.InputID != in.ID || wrong.InputType != in.Type {
		want = fmt.Sprintf("event %s at input %d has type %s but the processing failure names %s of type %s",
			in.ID, in.Sequence, in.Type, wrong.InputID, wrong.InputType)
	}
	diagnostic := func(err error) bool {
		return errors.Is(err, wrong) && strings.Contains(err.Error(), want) &&
			!errors.Is(err, errBuildState) && !strings.Contains(err.Error(), "missing final") &&
			!strings.Contains(err.Error(), "unexpected strategy.") && !strings.Contains(err.Error(), "has no valid")
	}
	checkStateCause(t, step, err, intact)
	if out != nil || !r.Failed() || r.builds != builds || !diagnostic(err) {
		t.Errorf("throughEngine=%t: released %d, failed=%t, err=%v, want %s", throughEngine, len(out), r.Failed(), err, want)
		return
	}
	r.checkRejectionEvidence(t, step, before, held, intact, diagnostic)
}

func TestStateRecordingFatalFailureOutcome(t *testing.T) {
	for _, outcome := range []string{"counted", "stopping"} {
		t.Run(outcome+"_first", func(t *testing.T) {
			steps := fatalSteps(t, "fill", "later", outcome)
			step := &steps[len(steps)-1]
			var first *event.ProcessingFailedError
			if !errors.As(step.err, &first) {
				t.Fatal("expected a typed failure")
			}
			other := *first
			other.Err = errors.New("distinct cause")
			// commit checks the exact reason against the first failure (ADR 0030 §3).
			step.err = fmt.Errorf("context: %w", errors.Join(first, errors.Join(stateFailure(t, other))))
			newStateRun(t, steps, true, intact).commit(t, steps, intact)

			other.Refused = !first.Refused
			wrong := stateFailure(t, other)
			step.err = errors.Join(first, wrong)
			for _, throughEngine := range []bool{false, true} {
				checkHiddenFailure(t, steps, wrong, throughEngine)
			}
		})
	}
}

func unmarkedFailureSteps(t *testing.T) []stateStep {
	t.Helper()
	steps := stateSteps(t, "unmarked_error_with_prefix")
	last := &steps[len(steps)-1]
	last.err = stateFailure(t, event.ProcessingFailedError{InputID: last.in.ID, InputType: last.in.Type, Err: last.err})
	return steps
}

func TestStateRecordingUnmarkedFailure(t *testing.T) {
	steps := unmarkedFailureSteps(t)
	newStateRun(t, steps, true, intact).commit(t, steps, intact)
}

// A typed failure on the opening configuration that names that input
// commits with neither a mark nor a state (ADR 0030 §3).
func TestStateRecordingOpeningFailureMatching(t *testing.T) {
	steps := stateSteps(t, "unmarked_error_with_prefix")[:1]
	first := &steps[0]
	first.err = stateFailure(t, event.ProcessingFailedError{InputID: first.in.ID, InputType: first.in.Type, Err: errors.New("synthetic failure")})
	newStateRun(t, steps, true, intact).commit(t, steps, intact)
}

// Even without a mark, every processing failure must describe this
// input. The emitted decisions alone still match on resume (ADR 0030 §§1, 3–4).
func TestStateRecordingUnmarkedFailureIdentity(t *testing.T) {
	for _, name := range []string{"bar_id", "bar_joined_type", "bar_conflict", "opening_id"} {
		t.Run(name, func(t *testing.T) {
			steps := unmarkedFailureSteps(t)
			if name == "opening_id" {
				steps = steps[:1]
			}
			step := &steps[len(steps)-1]
			in := step.in
			source := newStateRun(t, steps, true, intact)
			source.commit(t, steps, intact)
			recorded := source.Entries()
			start := len(recorded) - 1 - len(step.prefix)
			prior, group := recorded[:start], recorded[start:]

			wrong := event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New("synthetic failure")}
			switch name {
			case "bar_joined_type":
				wrong.InputType = event.SessionClosedEventType
			case "bar_conflict":
				wrong.Refused = true
			case "bar_id", "opening_id":
				wrong.InputID += "-other"
			}
			failure := stateFailure(t, wrong)
			want := fmt.Sprintf("journal: event %s at input %d has type %s but the processing failure names %s of type %s",
				in.ID, in.Sequence, in.Type, wrong.InputID, wrong.InputType)
			if wrong.Refused {
				want = fmt.Sprintf("journal: event %s at input %d has conflicting processing failure Refused flags", in.ID, in.Sequence)
			}
			// checkStateCause checks the first failure, which still
			// matches when a later failure in the join is wrong.
			fault := intact
			if wrong.InputID != in.ID {
				step.err = failure
				fault = wrongFailureInput
			} else {
				step.err = errors.Join(step.err, failure)
			}
			diagnostic := func(err error, _ string) bool {
				return errors.Is(err, failure) && exactStateError(err, step.err, want)
			}
			source.checkRejectedEmissions(t, steps, fault, step.prefix, prior, group, matchingPrefix, diagnostic, want)
		})
	}
}

func TestStateRecordingNilWrapper(t *testing.T) {
	for _, wrapper := range []error{(*journal.DurabilityError)(nil), (*journal.LogFailedError)(nil), (*journal.LogReadError)(nil)} {
		t.Run(fmt.Sprintf("%T", wrapper), func(t *testing.T) {
			steps := fatalSteps(t, "fill", "later", "counted")
			step := &steps[len(steps)-1]
			safe := *step
			step.err = errors.Join(step.err, wrapper)
			r := newStateRun(t, steps, true, intact)
			r.commit(t, steps[:len(steps)-1], intact)
			before, prior := r.snapshot(t), r.Entries()
			out, err := r.Apply(t.Context(), step.in)
			diagnostic := func(err error) bool {
				var divergence *journal.ResumeDivergenceError
				return errors.Is(err, safe.err) && !errors.Is(err, wrapper) && !errors.As(err, &divergence) &&
					strings.Contains(err.Error(), fmt.Sprintf("nil %T", wrapper))
			}
			if out != nil || !r.Failed() || !diagnostic(err) {
				t.Fatalf("released %d, failed=%t, expected rejection of %T", len(out), r.Failed(), wrapper)
			}
			held := joined(prior, expectedGroup(*step, prior, step.prefix))
			r.checkRejectionEvidence(t, safe, before, held, intact, diagnostic)
		})
	}
}

func TestStateRecordingFatalFailureNil(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []stateStep
		first bool
	}{
		{"later", fatalSteps(t, "fill", "later", "stopping"), false},
		{"first", fatalSteps(t, "fill", "later", "stopping"), true},
		{"bar/joined", unmarkedFailureSteps(t), false},
		{"bar/direct", unmarkedFailureSteps(t), true},
		{"opening", stateSteps(t, "quiet_first")[:1], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := tc.steps
			step := &steps[len(steps)-1]
			var nilFailure *event.ProcessingFailedError
			safe := *step
			if tc.first {
				step.err = nilFailure
				safe.err = nil
			} else {
				step.err = errors.Join(step.err, fmt.Errorf("context: %w", nilFailure))
			}
			r := newStateRun(t, steps, true, intact)
			r.commit(t, steps[:len(steps)-1], intact)
			before, prior := r.snapshot(t), r.Entries()
			held := joined(prior, expectedGroup(*step, prior, step.prefix))
			out, err := r.Apply(t.Context(), step.in)
			want := fmt.Sprintf("event %s at input %d has a nil processing failure", step.in.ID, step.in.Sequence)
			diagnostic := func(err error) bool {
				var got *event.ProcessingFailedError
				var divergence *journal.ResumeDivergenceError
				return err != nil && !errors.Is(err, nilFailure) && errors.As(err, &got) == !tc.first && (got == nil) == tc.first &&
					strings.Contains(err.Error(), want) && !errors.As(err, &divergence)
			}
			if out != nil || !r.Failed() || !diagnostic(err) {
				t.Fatalf("released %d, failed=%t, expected rejection without the typed nil: %v", len(out), r.Failed(), err)
			}
			r.checkRejectionEvidence(t, safe, before, held, intact, diagnostic)
		})
	}
}

func TestStateRecordingFatalFailureResume(t *testing.T) {
	t.Run("opening/nil", func(t *testing.T) {
		checkFatalFailureResume(t, stateSteps(t, "quiet_first")[:1], "nil")
	})
	for _, variant := range []string{"conflict", "nil", "joined_nil"} {
		t.Run(variant, func(t *testing.T) {
			checkFatalFailureResume(t, fatalSteps(t, "fill", "later", "counted"), variant)
		})
	}
	t.Run("bar/joined_nil", func(t *testing.T) {
		checkFatalFailureResume(t, unmarkedFailureSteps(t), "joined_nil")
	})
}

func checkFatalFailureResume(t *testing.T, steps []stateStep, variant string) {
	t.Helper()
	source := newStateRun(t, steps, true, intact)
	source.commit(t, steps, intact)
	original := source.snapshot(t)
	recovery := recoverLog(t, source.disk.durable)
	last := &steps[len(steps)-1]
	safe := *last
	var wrong *event.ProcessingFailedError
	switch variant {
	case "conflict":
		wrong = stateFailure(t, event.ProcessingFailedError{InputID: last.in.ID, InputType: last.in.Type, Refused: true, Err: errors.New("refused")})
		last.err = errors.Join(last.err, wrong)
		safe.err = last.err
	case "nil":
		last.err = wrong
		safe.err = nil
	case "joined_nil":
		last.err = errors.Join(last.err, wrong)
	}
	dest := newStateRun(t, steps, true, intact)
	var before stateSnapshot
	var out []event.Envelope
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		if in.ID == last.in.ID {
			before = dest.snapshot(t)
		}
		var err error
		out, err = dest.through.Apply(ctx, in)
		return out, err
	})
	err := journal.Resume(t.Context(), through, dest.Recorder, recovery)
	if !reflect.DeepEqual(source.snapshot(t), original) || !reflect.DeepEqual(recovery, original.recovery) {
		t.Fatal("resume changed its source")
	}
	var divergence *journal.ResumeDivergenceError
	diagnostic := func(err error) bool {
		if wrong != nil {
			return errors.Is(err, wrong)
		}
		return !errors.Is(err, wrong) && strings.Contains(err.Error(), "nil processing failure")
	}
	checkStateCause(t, safe, err, intact)
	if err == nil || out != nil || !dest.Failed() || errors.As(err, &divergence) || !diagnostic(err) {
		t.Fatalf("matching group with invalid failure: released %d, failed=%t, err=%v", len(out), dest.Failed(), err)
	}
	prior := original.recovery.Entries[:len(original.recovery.Entries)-1-len(last.prefix)]
	dest.checkRejectionEvidence(t, safe, before, prior, intact, diagnostic)
	dest.checkLog(t, prior)
}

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

// For input types that record refusals (event.RecordsRefusal), only an
// opted-out live recorder can commit an input-only fatal group. Even
// then the processing failure stops resume before commit (ADR 0030 §§1, 3).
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
		if _, committed := off.Committed(last.in.ID); committed || !off.Failed() || errors.As(err, &divergence) || off.builds != builds {
			t.Fatalf("matching fatal group must stop before commit: committed=%t failed=%t err=%v", committed, off.Failed(), err)
		}
		off.checkLog(t, prior)
		off.checkJournal(t, prior)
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

type changingReason struct {
	first, later string
	calls        int
}

func (e *changingReason) Error() string {
	e.calls++
	if e.calls == 1 {
		return e.first
	}
	return e.later
}

// A shared failure is inspected twice, but only its first occurrence
// supplies the reason for the final mark (ADR 0030 §3).
func TestStateRecordingFirstSharedFailureReason(t *testing.T) {
	for _, outcome := range []string{"counted", "stopping"} {
		for _, matchesFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/first=%t", outcome, matchesFirst), func(t *testing.T) {
				steps := fatalSteps(t, "fill", "first", outcome)
				step := &steps[1]
				var match *event.ProcessingFailedError
				if !errors.As(step.err, &match) || match == nil {
					t.Fatal("expected a processing failure")
				}
				original := *match
				cause := &changingReason{first: original.Err.Error(), later: "different"}
				if !matchesFirst {
					cause.first, cause.later = cause.later, cause.first
				}
				original.Err = cause
				failed := stateFailure(t, original)
				step.err = errors.Join(failed, failed)
				r := newStateRun(t, steps, true, intact)
				r.commit(t, steps[:1], intact)
				out, err := r.Apply(t.Context(), step.in)
				_, committed := r.Committed(step.in.ID)
				if cause.calls != 2 || !errors.Is(err, failed) || committed != matchesFirst || r.Failed() == matchesFirst ||
					(len(out) == 1) != matchesFirst {
					t.Fatalf("calls=%d committed=%t failed=%t decisions=%d", cause.calls, committed, r.Failed(), len(out))
				}
				if matchesFirst {
					cause.calls = 0
					dest := newStateRun(t, steps, true, intact)
					through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
						_, _ = dest.Apply(ctx, in)
						return nil, nil
					})
					err := journal.Resume(t.Context(), through, dest.Recorder, recoverLog(t, r.disk.durable))
					if err == nil || !dest.Failed() || !strings.Contains(err.Error(), cause.first) || strings.Contains(err.Error(), cause.later) {
						t.Fatalf("want the validated reason after suppression, got %v", err)
					}
				}
			})
		}
	}
}
