package journal_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

func invalidGroup(k int) []event.Envelope {
	out := []event.Envelope{decisionFor(2, 0), decisionFor(2, 1), decisionFor(2, 2)}
	out[k].Source = ""
	return out
}

type processingFailureAs struct {
	error
	failure *event.ProcessingFailedError
}

func (e processingFailureAs) Unwrap() error { return e.error }

func (e processingFailureAs) As(target any) bool {
	failed, ok := target.(**event.ProcessingFailedError)
	if !ok {
		return false
	}
	*failed = e.failure
	return true
}

// A custom As match must name the marked input even when the unwrapped
// failure and its refusal mark agree (ADR 0030 §3).
func TestRecorderRejectsInvalidProcessingFailureAs(t *testing.T) {
	steps := fatalSteps(t, "fill", "first", "counted")
	step := &steps[len(steps)-1]
	in := step.in
	var original *event.ProcessingFailedError
	if !errors.As(step.err, &original) {
		t.Fatalf("step error %v is not a processing failure", step.err)
	}
	other := *original
	other.InputID += "-other"
	for _, tc := range []struct {
		name    string
		failure *event.ProcessingFailedError
		fault   stateFault
		want    string
	}{
		{"nil", nil, intact, "has a nil processing failure"},
		{"outside_tree", &other, wrongFailureInput, fmt.Sprintf("has type %s but the processing failure names %s of type %s",
			in.Type, other.InputID, other.InputType)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step.err = processingFailureAs{original, tc.failure}
			safe := *step
			if tc.failure == nil {
				safe.err = original
			}
			r := newStateRun(t, steps, true, intact)
			r.commit(t, steps[:len(steps)-1], intact)
			before, prior := r.snapshot(t), r.Entries()
			out, err := r.Apply(t.Context(), in)
			want := fmt.Sprintf("journal: event %s at input %d %s", in.ID, in.Sequence, tc.want)
			diagnostic := func(err error) bool {
				var got *event.ProcessingFailedError
				return err != nil && strings.Contains(err.Error(), want) &&
					(tc.failure != nil || errors.As(err, &got) && got == original)
			}
			if out != nil || !r.Failed() || !diagnostic(err) {
				t.Fatalf("released=%d failed=%t err=%v, want %q", len(out), r.Failed(), err, want)
			}
			held := joined(prior, expectedGroup(*step, prior, step.prefix))
			r.checkRejectionEvidence(t, safe, before, held, tc.fault, diagnostic)
		})
	}
}

func TestRecorderRejectsNilProcessingFailure(t *testing.T) {
	var failure *event.ProcessingFailedError
	for _, tc := range []struct {
		name     string
		err      error
		badStamp bool
	}{
		{"direct", failure, false},
		{"joined", errors.Join(errors.New("context"), failure), false},
		{"bad_stamp", failure, true},
	} {
		for _, mode := range []string{"memory", "durable"} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				calls := 0
				handler := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					calls++
					if tc.badStamp {
						return invalidGroup(1), tc.err
					}
					return []event.Envelope{decisionFor(2, 0)}, tc.err
				})
				r := journal.NewRecorder(handler)
				d := &disk{}
				if mode == "durable" {
					r = durableRecorder(t, handler, d)
				}
				before := len(d.calls)
				for _, in := range testInputs(2) {
					out, err := r.Apply(t.Context(), in)
					c, committed := r.Committed(in.ID)
					var got *event.ProcessingFailedError
					if err == nil || errors.As(err, &got) || !strings.Contains(err.Error(), "nil processing failure") {
						t.Fatalf("want diagnostic without a nil processing failure: %v", err)
					}
					// A plain durable recorder keeps a stamp failure's input and
					// valid prefix as evidence, as for any stamp failure (ADR 0027).
					if keep := mode == "durable" && tc.badStamp && in.ID == "evt-1"; keep {
						if out != nil || !r.Failed() || !committed || len(c.Decisions) != 1 || len(d.calls) == before {
							t.Fatalf("stamp-failure evidence: released=%d failed=%t commit=%+v,%t log calls=%d err=%v",
								len(out), r.Failed(), c, committed, len(d.calls)-before, err)
						}
						before = len(d.calls)
						continue
					}
					if out != nil || !r.Failed() || calls != 1 || committed || (r.Len() != 0 && !tc.badStamp) || len(d.calls) != before ||
						strings.Contains(err.Error(), "cannot be journalled") != tc.badStamp {
						t.Fatalf("released=%d failed=%t calls=%d committed=%t records=%d log calls=%d err=%v",
							len(out), r.Failed(), calls, committed, r.Len(), len(d.calls)-before, err)
					}
				}
			})
		}
	}
}

func TestRecordingFailureKeepsDurableEvidenceAndStops(t *testing.T) {
	for k := range 3 {
		for _, counted := range []bool{false, true} {
			t.Run(fmt.Sprintf("invalid=%d/counted=%t", k, counted), func(t *testing.T) {
				d := &disk{}
				calls := 0
				var handlerErr error
				if counted {
					handlerErr = &event.ProcessingFailedError{InputID: "evt-2", InputType: "test.event", Err: errors.New("counted")}
				}
				r := durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
					calls++
					if in.Sequence == 2 {
						return invalidGroup(k), handlerErr
					}
					return []event.Envelope{decisionFor(in.Sequence, 0)}, nil
				}), d)
				driveRecorder(t, r, testInputs(1))
				want := r.Entries()
				out, err := r.Apply(t.Context(), testEnvelope(2))
				if !r.Failed() || out != nil || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("emission %d", k)) {
					t.Fatalf("released %d decisions, error %v", len(out), err)
				}
				var failure *event.ProcessingFailedError
				if counted && (!errors.As(err, &failure) || !errors.Is(failure, handlerErr)) {
					t.Errorf("handler error lost: %v", err)
				}
				c, ok := r.Committed("evt-2")
				if !ok || len(c.Decisions) != k || !strings.Contains(c.Refusal, "cannot be journalled") {
					t.Fatalf("commit = %+v, %t", c, ok)
				}
				want = append(want, journal.Entry{Kind: journal.KindInput, Envelope: testEnvelope(2)})
				for i := range k {
					want = append(want, journal.Entry{Kind: journal.KindDecision, Envelope: replay.Stamp(testEnvelope(2), decisionFor(2, i), uint64(i+2))})
				}
				assertEntries(t, recoverLog(t, d.durable).Entries, want)
				if out, err := r.Apply(t.Context(), testEnvelope(3)); err == nil || out != nil || calls != 2 {
					t.Errorf("later input reached handler: calls=%d, released=%d, err=%v", calls, len(out), err)
				}
				assertEntries(t, recoverLog(t, d.durable).Entries, want)
			})
		}
	}
}

func TestRecordingFailurePreservesAppendAndHandlerCauses(t *testing.T) {
	for _, stamp := range []bool{false, true} {
		t.Run(fmt.Sprintf("stamp=%t", stamp), func(t *testing.T) {
			d := &disk{}
			handlerErr := errors.New("handler failed")
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				if stamp {
					return invalidGroup(1), handlerErr
				}
				return []event.Envelope{decisionFor(2, 0)}, handlerErr
			}), d)
			d.failSync = true
			out, err := r.Apply(t.Context(), testEnvelope(2))
			var durability *journal.DurabilityError
			if out != nil || !errors.As(err, &durability) || !errors.Is(err, handlerErr) || stamp && !strings.Contains(err.Error(), "emission 1") {
				t.Errorf("released=%d, err=%v, want all causes", len(out), err)
			}
			assertCommitted(t, "failed sync", r, testEnvelope(2), false)
			if _, err := r.Apply(t.Context(), testEnvelope(3)); !errors.As(err, &durability) {
				t.Fatalf("later input: %v", err)
			}
		})
	}
}

func TestRecordingFailureReleasesNoDecisionsThroughReplay(t *testing.T) {
	burst, _ := burstHandler(journal.MaxEmissionsPerInput+1, nil).Apply(t.Context(), testEnvelope(2))
	for _, name := range []string{"first", "middle", "last", "ceiling", "mixed ceiling"} {
		for _, mode := range []string{"Apply", "Run", "durable"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				out := burst
				switch name {
				case "first":
					out = invalidGroup(0)
				case "middle":
					out = invalidGroup(1)
				case "last":
					out = invalidGroup(2)
				case "mixed ceiling":
					// Keep the all-valid fixture independent of subtest order.
					out = append([]event.Envelope(nil), burst...)
					out[1].Source = ""
				}
				handlerErr := errors.New("handler failed")
				calls := 0
				handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
					calls++
					if in.Sequence == 2 {
						return out, handlerErr
					}
					return []event.Envelope{decisionFor(in.Sequence, 0)}, nil
				})
				r := journal.NewRecorder(handler)
				if mode == "durable" {
					r = durableRecorder(t, handler, &disk{})
				}
				engine, err := replay.New(r)
				if err != nil {
					t.Fatal(err)
				}
				var got []event.Envelope
				if mode == "Run" {
					got, err = engine.Run(t.Context(), testInputs(3))
					if len(got) != 1 || got[0].Sequence != 1 || got[0].ID != decisionFor(1, 0).ID {
						t.Errorf("Run released %d decisions, want only the first input's", len(got))
					}
					if _, ok := engine.Next(); ok {
						t.Error("Run moved Apply's cursor")
					}
				} else {
					if _, err := engine.Apply(t.Context(), testEnvelope(1)); err != nil {
						t.Fatal(err)
					}
					got, err = engine.Apply(t.Context(), testEnvelope(2))
					if got != nil {
						t.Errorf("Apply released %d decisions", len(got))
					}
					if next, ok := engine.Next(); !ok || next != 3 {
						t.Errorf("next=%d, %v", next, ok)
					}
				}
				var ceiling *journal.EmissionLimitError
				if !errors.Is(err, handlerErr) || errors.As(err, &ceiling) != (len(out) > journal.MaxEmissionsPerInput) {
					t.Errorf("causes: %v", err)
				}
				if got, err := engine.Apply(t.Context(), testEnvelope(3)); got != nil || err == nil || calls != 2 {
					t.Errorf("later Apply: released=%d, err=%v, calls=%d", len(got), err, calls)
				}
				if len(out) > journal.MaxEmissionsPerInput {
					assertCommitted(t, "ceiling", r, testEnvelope(2), false)
				}
			})
		}
	}
}

func TestRecordingFailureOnResumeIsDivergence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		handlerErr error
	}{
		{"matching prefix", errors.New("handler failed")},
		{"complete input only", errors.New("handler failed")},
		{"ceiling", errors.New("handler failed")},
		{"different prefix", errors.New("handler failed")},
		{"matching prefix", (*journal.DurabilityError)(nil)},
		{"different prefix", (*journal.DurabilityError)(nil)},
		{"matching prefix", fmt.Errorf("handler: %w", &journal.DurabilityError{Input: "evt-2", Err: errors.New("failed")})},
		{"different prefix", fmt.Errorf("handler: %w", &journal.DurabilityError{Input: "evt-2", Err: errors.New("failed")})},
	} {
		name, handlerErr := tc.name, tc.handlerErr
		t.Run(fmt.Sprintf("%s/%T", name, handlerErr), func(t *testing.T) {
			old := &disk{}
			log := createLog(t, old)
			for _, in := range testInputs(3) {
				group := []journal.Entry{{Kind: journal.KindInput, Envelope: in}}
				if in.Sequence == 2 && name == "matching prefix" {
					group = append(group, journal.Entry{Kind: journal.KindDecision, Envelope: replay.Stamp(in, decisionFor(2, 0), 1)})
				}
				if err := log.Append(group); err != nil {
					t.Fatal(err)
				}
			}
			recovery := recoverLog(t, old.durable)
			d := &disk{}
			calls := 0
			r := durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				calls++
				if in.Sequence != 2 {
					return nil, nil
				}
				switch name {
				case "ceiling":
					return make([]event.Envelope, journal.MaxEmissionsPerInput+1), handlerErr
				case "complete input only":
					return invalidGroup(0), handlerErr
				default:
					return invalidGroup(1), handlerErr
				}
			}), d)
			engine, err := replay.New(r)
			if err != nil {
				t.Fatal(err)
			}
			err = journal.Resume(t.Context(), replay.HandlerFunc(engine.Apply), r, recovery)
			var divergence *journal.ResumeDivergenceError
			var ceiling *journal.EmissionLimitError
			keptCause := errors.Is(err, handlerErr)
			if errors.Is(handlerErr, (*journal.DurabilityError)(nil)) {
				keptCause = !keptCause && err != nil && strings.Contains(err.Error(), "nil *journal.DurabilityError")
			}
			if !errors.As(err, &divergence) || divergence.Input != "evt-2" || !keptCause || errors.As(err, &ceiling) != (name == "ceiling") {
				t.Errorf("resume error = %v, want divergence at evt-2 with causes", err)
			}
			if _, err := r.Apply(t.Context(), testEnvelope(4)); err == nil || calls != 2 {
				t.Errorf("continued after failure: calls=%d, err=%v", calls, err)
			}
			assertEntries(t, recoverLog(t, d.durable).Entries, recovery.Entries[:1])
		})
	}
}

func TestRecordingFailureAsFirstRunInputReturnsNil(t *testing.T) {
	for _, ceiling := range []bool{false, true} {
		t.Run(fmt.Sprintf("ceiling=%t", ceiling), func(t *testing.T) {
			r := journal.NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				if ceiling {
					return make([]event.Envelope, journal.MaxEmissionsPerInput+1), nil
				}
				return invalidGroup(1), nil
			}))
			engine, err := replay.New(r)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := engine.Run(t.Context(), testInputs(1)); got != nil || err == nil {
				t.Errorf("Run released %d decisions, err=%v", len(got), err)
			}
			assertCommitted(t, "candidate", r, testEnvelope(1), false)
		})
	}
}

// A foreign wrapper whose Unwrap panics on a nil receiver stops recording
// on every recorder instead of panicking (ADR 0030 §3).
func TestRecorderRejectsPanickingNilWrapper(t *testing.T) {
	for _, mode := range []string{"memory", "durable"} {
		t.Run(mode, func(t *testing.T) {
			applyErr := fmt.Errorf("encode: %w", (*json.MarshalerError)(nil))
			handler := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(1, 0)}, applyErr
			})
			r := journal.NewRecorder(handler)
			d := &disk{}
			if mode == "durable" {
				r = durableRecorder(t, handler, d)
			}
			before := len(d.calls)
			out, err := r.Apply(t.Context(), testEnvelope(1))
			_, committed := r.Committed("evt-1")
			if out != nil || !r.Failed() || committed || len(d.calls) != before || err == nil ||
				!strings.Contains(err.Error(), "cannot be unwrapped") {
				t.Fatalf("released=%d failed=%t committed=%t log calls=%d err=%v",
					len(out), r.Failed(), committed, len(d.calls)-before, err)
			}
		})
	}
}

// Inspection must remain safe after the recorder stops, including when
// Resume classifies the error and when a later input is refused (ADR 0027).
func TestRecorderUninspectableApplyError(t *testing.T) {
	var bad *json.MarshalerError
	sibling := &event.ProcessingFailedError{InputID: "evt-1", InputType: "test.event", Err: errors.New("separate failure")}
	for _, tc := range []struct {
		name        string
		err         error
		wantSibling bool
	}{
		{"direct", bad, false},
		{"wrapped", fmt.Errorf("encode: %w", bad), false},
		{"joined", errors.Join(bad, sibling), true},
		{"invalid_sibling", errors.Join((*journal.LogFailedError)(nil), bad, sibling), true},
		{"nil_before_failure", errors.Join((*event.ProcessingFailedError)(nil), bad, sibling), true},
	} {
		for _, writer := range []bool{false, true} {
			for _, stamp := range []bool{false, true} {
				name := fmt.Sprintf("%s/writer=%t/stamp=%t", tc.name, writer, stamp)
				out := invalidGroup(1)
				if !stamp {
					out = out[:1]
				}
				handler := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					return out, tc.err
				})
				check := func(t *testing.T, err error, later bool) {
					t.Helper()
					var failed *event.ProcessingFailedError
					var durability *journal.DurabilityError
					var logFailure *journal.LogFailedError
					if err == nil || !strings.Contains(err.Error(), "cannot be unwrapped") ||
						errors.As(err, &logFailure) || errors.Is(err, (*event.ProcessingFailedError)(nil)) ||
						strings.Contains(err.Error(), "cannot be journalled") != stamp ||
						errors.As(err, &durability) != later || errors.Is(err, bad) ||
						errors.As(err, &failed) != tc.wantSibling || tc.wantSibling && failed != sibling || errors.Is(err, sibling) != tc.wantSibling {
						t.Fatalf("unsafe wrapper or missing diagnostic: %v", err)
					}
				}
				t.Run(name+"/apply", func(t *testing.T) {
					d := &disk{}
					r := recorderForMode(t, handler, d, writer)
					for _, in := range testInputs(2) {
						got, err := r.Apply(t.Context(), in)
						if got != nil || !r.Failed() {
							t.Fatalf("released=%d failed=%t", len(got), r.Failed())
						}
						check(t, err, in.Sequence == 2)
					}
					c, committed := r.Committed("evt-1")
					keep := stamp && !writer
					if committed != keep || keep && len(c.Decisions) != 1 {
						t.Fatalf("commit=%+v, %t", c, committed)
					}
					if keep {
						assertEntries(t, recoverLog(t, d.durable).Entries, r.Entries())
					} else {
						assertEntries(t, recoverLog(t, d.durable).Entries, nil)
					}
				})
				t.Run(name+"/resume", func(t *testing.T) {
					d := &disk{}
					r := recorderForMode(t, handler, d, writer)
					in := testEnvelope(1)
					recovery := journal.Recovery{Header: testLogHeader(), Entries: []journal.Entry{
						{Kind: journal.KindInput, Envelope: in},
						{Kind: journal.KindDecision, Envelope: replay.Stamp(in, out[0], 1)},
					}}
					err := journal.Resume(t.Context(), r, r, recovery)
					check(t, err, false)
					var divergence *journal.ResumeDivergenceError
					if !r.Failed() || errors.As(err, &divergence) != (stamp && !writer) {
						t.Fatalf("failed=%t err=%v", r.Failed(), err)
					}
					assertEntries(t, recoverLog(t, d.durable).Entries, nil)
				})
			}
		}
	}
}

func TestRecorderRejectsCauselessLogReadError(t *testing.T) {
	cause := &journal.LogReadError{}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"direct", cause},
		{"joined", errors.Join(errors.New("context"), cause)},
	} {
		t.Run(tc.name+"/format", func(t *testing.T) {
			if !strings.Contains(tc.err.Error(), "nil cause") {
				t.Fatalf("missing cause diagnostic: %v", tc.err)
			}
		})
		t.Run(tc.name+"/apply", func(t *testing.T) {
			d := &disk{}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{decisionFor(1, 0)}, tc.err
			}), d)
			before := len(d.calls)
			out, err := r.Apply(t.Context(), testEnvelope(1))
			if out != nil || !r.Failed() || len(d.calls) != before || r.Len() != 0 ||
				!errors.Is(err, cause) || !strings.Contains(err.Error(), "nil cause") {
				t.Fatalf("released=%d failed=%t log calls=%d err=%v", len(out), r.Failed(), len(d.calls)-before, err)
			}
		})
	}
}

func TestRecorderRejectsUnprintableApplyError(t *testing.T) {
	cause := errors.New("encoding failed")
	for _, tc := range []struct {
		name               string
		bad                error
		ceiling, wantCause bool
	}{
		{"leaf", (*json.SyntaxError)(nil), false, false},
		{"ceiling", (*json.SyntaxError)(nil), true, false},
		{"wrapper", &json.MarshalerError{Err: cause}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &disk{}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				if tc.ceiling {
					return make([]event.Envelope, journal.MaxEmissionsPerInput+1), tc.bad
				}
				return nil, tc.bad
			}), d)
			before := len(d.calls)
			out, err := r.Apply(t.Context(), testEnvelope(1))
			var limit *journal.EmissionLimitError
			if out != nil || !r.Failed() || len(d.calls) != before || err == nil ||
				!strings.Contains(err.Error(), "cannot be inspected") || errors.Is(err, tc.bad) ||
				errors.Is(err, cause) != tc.wantCause || errors.As(err, &limit) != tc.ceiling {
				t.Fatalf("released=%d failed=%t log calls=%d err=%v", len(out), r.Failed(), len(d.calls)-before, err)
			}
		})
	}
}

// After an opted-in recorder's stamp failure, the divergence lives in the
// recorder's own failure. A DurabilityError the handler returns in place of
// the recorder's error must not hide it: only the recorder's own
// DurabilityError speaks for the recorder (ADR 0027 §6, ADR 0030 §§1, 4).
func TestResumeHandlerDurabilityErrorKeepsStampDivergence(t *testing.T) {
	config := stateSteps(t, "quiet_first")[0].in
	header := journal.NewLogHeader(config.ConfigurationHash, config.StrategyVersion)
	log, err := journal.CreateLog(&disk{}, header)
	if err != nil {
		t.Fatal(err)
	}
	r := journal.NewAccountStateRecorder(stateWriter{replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return invalidGroup(1), nil
	})}, log, journal.DefaultMaxRecords)
	other := &journal.ResumeDivergenceError{Input: "other", Reason: "handler's own"}
	handlerErr := &journal.DurabilityError{Input: config.ID, Err: other}
	var recorderErr error
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		_, recorderErr = r.Apply(ctx, in)
		return nil, handlerErr
	})
	recovery := journal.Recovery{Header: header, Entries: []journal.Entry{{Kind: journal.KindInput, Envelope: config}}}
	err = journal.Resume(t.Context(), through, r, recovery)
	var divergence *journal.ResumeDivergenceError
	if !r.Failed() || !errors.As(err, &divergence) || divergence.Input != config.ID {
		t.Fatalf("failed=%t err=%v, want the stamp divergence at %s", r.Failed(), err, config.ID)
	}
	joined, ok := any(err).(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != 2 || any(joined.Unwrap()[0]) != any(recorderErr) || !errors.Is(err, handlerErr) || !errors.Is(err, other) {
		t.Fatalf("resume error = %v, want recorder failure first and handler durability error", err)
	}
}

// A fully stamped group can still differ from the log. The recorder's
// first difference must survive a handler's own failure (ADR 0027 §6).
func TestResumeHandlerDurabilityErrorKeepsDecisionDivergence(t *testing.T) {
	in := testEnvelope(1)
	recorded := decisionFor(1, 0)
	replayed := decisionFor(1, 1)
	recovery := journal.Recovery{
		Header:  testLogHeader(),
		Entries: expectedGroup(stateStep{in: in}, nil, []event.Envelope{recorded}),
	}
	d := &disk{}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return []event.Envelope{replayed}, nil
	}), d)
	before := len(d.calls)
	handlerErr := &journal.DurabilityError{Input: in.ID, Err: errors.New("handler's own")}
	var recorderErr error
	var original *journal.ResumeDivergenceError
	through := replay.HandlerFunc(func(ctx context.Context, input event.Envelope) ([]event.Envelope, error) {
		out, err := r.Apply(ctx, input)
		recorderErr = err
		if out != nil || !errors.As(err, &original) {
			t.Fatalf("released=%d err=%v, want a decision mismatch", len(out), err)
		}
		return nil, handlerErr
	})
	err := journal.Resume(t.Context(), through, r, recovery)
	var got *journal.ResumeDivergenceError
	joined, ok := any(err).(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != 2 || any(joined.Unwrap()[0]) != any(recorderErr) ||
		!errors.As(err, &got) || got != original || got.Input != in.ID ||
		!strings.Contains(got.Reason, "position 2") || !strings.Contains(got.Reason, recorded.ID) ||
		!strings.Contains(got.Reason, replayed.ID) || !errors.Is(err, handlerErr) {
		t.Fatalf("resume error = %v, want original mismatch %v before handler failure", err, original)
	}
	if _, committed := r.Committed(in.ID); !r.Failed() || committed || len(d.calls) != before {
		t.Fatalf("failed=%t committed=%t log calls=%d", r.Failed(), committed, len(d.calls)-before)
	}
}

// The first differing decision survives an unsafe error from either
// the recorder's handler or the outer replay handler (ADR 0027 §6).
func TestResumeDecisionMismatchSurvivesInspectionFailure(t *testing.T) {
	in := testEnvelope(1)
	recorded, replayed := decisionFor(1, 0), decisionFor(1, 1)
	recovery := journal.Recovery{
		Header:  testLogHeader(),
		Entries: expectedGroup(stateStep{in: in}, nil, []event.Envelope{recorded}),
	}
	tree := fanOut{self: make([]error, 1)}
	tree.self[0] = tree
	plain := errors.New("handler")
	// The recorder's join adds nodes to a tree at the limit. Resume's
	// wrapper allowance covers them, so nothing is cut (ADR 0027 §6).
	children := make([]error, 1023)
	for i := range children {
		children[i] = plain
	}
	for _, tc := range []struct {
		name         string
		inner, outer error
		want         string
	}{
		{"fanOut", nil, tree, "inspection limit"},
		{"recorder_limit", errors.Join(children...), plain, ""},
		{"handler_panic", nil, panicAs{plain, new(*journal.ResumeDivergenceError)}, "cannot be inspected"},
		{"recorder_panic", &repeatAs{error: plain}, plain, "cannot be inspected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &disk{}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return []event.Envelope{replayed}, tc.inner
			}), d)
			before := len(d.calls)
			handlerErr := &journal.DurabilityError{Input: in.ID, Err: tc.outer}
			through := replay.HandlerFunc(func(ctx context.Context, input event.Envelope) ([]event.Envelope, error) {
				if out, err := r.Apply(ctx, input); out != nil || err == nil {
					t.Fatalf("released=%d err=%v, want a decision mismatch", len(out), err)
				}
				return nil, handlerErr
			})
			err := journal.Resume(t.Context(), through, r, recovery)
			var got *journal.ResumeDivergenceError
			if !errors.As(err, &got) || got.Input != in.ID || !strings.Contains(got.Reason, "position 2") ||
				!strings.Contains(got.Reason, recorded.ID) || !strings.Contains(got.Reason, replayed.ID) ||
				!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "not recorded again") ||
				errors.Is(err, handlerErr) != (tc.inner != nil) {
				t.Fatalf("want first mismatch without a missing group and %q, got %.500v", tc.want, err)
			}
			if strings.Count(err.Error(), got.Error()) != 1 {
				t.Fatalf("want exactly one recorder divergence, got %.500v", err)
			}
			if _, committed := r.Committed(in.ID); !r.Failed() || committed || len(d.calls) != before {
				t.Fatalf("failed=%t committed=%t log calls=%d", r.Failed(), committed, len(d.calls)-before)
			}
		})
	}
}

func TestResumeInspectionNamesRecoveredInput(t *testing.T) {
	in := testEnvelope(7)
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, nil
	}), &disk{})
	through := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, (*event.ProcessingFailedError)(nil)
	})
	err := journal.Resume(t.Context(), through, r, journal.Recovery{
		Header: testLogHeader(), Entries: []journal.Entry{{Kind: journal.KindInput, Envelope: in}},
	})
	if !r.Failed() || err == nil || !strings.Contains(err.Error(), "event evt-7 at input 7 has a nil processing failure") ||
		!strings.Contains(err.Error(), "not recorded again") {
		t.Fatalf("want missing group and inspection error at input 7, got %v", err)
	}
}

func TestResumeRejectionReportsRecorderDivergenceFirst(t *testing.T) {
	for _, stamp := range []bool{false, true} {
		t.Run(fmt.Sprintf("stamp=%t", stamp), func(t *testing.T) {
			inner := &journal.ResumeDivergenceError{Input: "inner"}
			out := invalidGroup(1)
			if !stamp {
				out = out[:1]
			}
			r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return out, inner
			}), &disk{}, true)
			err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			var first *journal.ResumeDivergenceError
			if !r.Failed() || !errors.As(err, &first) || first.Input != "evt-1" ||
				!strings.Contains(first.Reason, "position 2") || !errors.Is(err, inner) ||
				strings.Contains(err.Error(), "emission 1") != stamp {
				t.Fatalf("want recorder divergence before inner error, got %v", err)
			}
		})
	}
}

// The replay engine wraps the recorder's failure on the production
// path, so the limit diagnostic is pinned once through a wrapper too
// (ADR 0027 §6).
func TestResumeKeepsIndexedStampFailureAtLimit(t *testing.T) {
	for _, tc := range []struct{ field, through string }{
		{"type", "recorder"}, {"version", "recorder"}, {"type", "wrapped"}, {"version", "wrapped"},
	} {
		field := tc.field
		t.Run(field+"/"+tc.through, func(t *testing.T) {
			out := invalidGroup(1)
			want := "event type is required"
			if field == "type" {
				out[1].Type = ""
			} else {
				out[1].EnvelopeVersion = 0
				want = "envelope version is required"
			}
			r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return out, leaves(1023)
			}), &disk{}, true)
			var through replay.Handler = r
			if tc.through == "wrapped" {
				through = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					out, err := r.Apply(ctx, in)
					return out, fmt.Errorf("apply: %w", err)
				})
			}
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			var first *journal.ResumeDivergenceError
			if !r.Failed() || !errors.As(err, &first) || first.Input != "evt-1" ||
				!strings.Contains(err.Error(), "emission 1 of event evt-1 cannot be journalled") ||
				!strings.Contains(err.Error(), "event source is required") || !strings.Contains(err.Error(), want) ||
				!strings.Contains(err.Error(), "inspection limit of 1032 errors") {
				t.Fatalf("want indexed stamp failure and the limit diagnostic: %.350v", err)
			}
			if strings.Count(err.Error(), first.Error()) != 1 || strings.Count(err.Error(), "inspection limit of 1032 errors") != 1 {
				t.Fatalf("want the divergence and the limit diagnostic once each: %.600v", err)
			}
		})
	}
}

// A missing final state the recorder finds on resume stays within the
// reinspection limit even when the handler's error fills it (ADR 0030 §3).
func TestResumeKeepsMissingStateAtLimit(t *testing.T) {
	r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return invalidGroup(1), leaves(1023)
	}), &disk{}, true)
	err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	var first *journal.ResumeDivergenceError
	if !r.Failed() || !errors.As(err, &first) || first.Input != "evt-1" ||
		!strings.Contains(err.Error(), "event source is required") ||
		!strings.Contains(err.Error(), "missing final strategy.account.state decision") ||
		!strings.Contains(err.Error(), "inspection limit of 1032 errors") {
		t.Fatalf("want divergence, stamp failure, missing state and the limit diagnostic: %.400v", err)
	}
}

// An outer handler that joins its own mismatch ahead of the recorder's
// error keeps that order; resume does not reorder errors it did not build
// (docs/manual/engine.md, "Account state in tests").
func TestResumeKeepsOuterHandlerJoinOrder(t *testing.T) {
	r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return invalidGroup(1)[:1], nil
	}), &disk{}, true)
	outer := &journal.ResumeDivergenceError{Input: "outer"}
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		_, err := r.Apply(ctx, in)
		return nil, errors.Join(outer, err)
	})
	err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	var first *journal.ResumeDivergenceError
	if !r.Failed() || !errors.As(err, &first) || first.Input != "outer" || !errors.Is(err, outer) ||
		!strings.Contains(err.Error(), "decision-2-0 at position 2") ||
		strings.Count(err.Error(), "event evt-1 did not reproduce") != 1 {
		t.Fatalf("want the outer mismatch first and one recorder divergence, got %.500v", err)
	}
}
