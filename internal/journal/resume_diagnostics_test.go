package journal_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// A handler can wrap the recorder's failure and join another error.
// Each inspection problem must reach the person who reviews the stop
// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeKeepsIndependentJoinedDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		inner, outer          error
		recorded, independent string
	}{
		{"panics", panicIs{errors.New("inner")}, panicAs{errors.New("outer"), new(*journal.DurabilityError)},
			"journal_test.panicIs in the Apply error", "journal_test.panicAs in the Apply error"},
		{"limit", leaves(1023), (*journal.DurabilityError)(nil),
			"inspection limit of 1032 errors", "nil *journal.DurabilityError in Apply error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := recorderForMode(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return invalidGroup(1), tc.inner
			}), &disk{}, true)
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, err := r.Apply(ctx, in)
				return nil, errors.Join(tc.outer, fmt.Errorf("handler: %w", err))
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if !r.Failed() || err == nil {
				t.Fatal("resume did not stop")
			}
			for _, want := range []string{tc.recorded, tc.independent, "event evt-1 did not reproduce"} {
				if n := strings.Count(err.Error(), want); n != 1 {
					t.Errorf("got %d copies of %q, want 1", n, want)
				}
			}
		})
	}
}

// The same matcher can occur inside and outside the recorder's error.
// Two independent matchers of the same type still need two diagnostics
// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeCountsInspectionFailuresByOrigin(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		at, calls, panics, nils int
	}{
		{"joined typed nil", 2, 2, 1, 1},
		{"joined shared", 2, 2, 1, 0},
		{"separate typed nil", 2, 2, 1, 1},
		{"wrapped typed nil", 2, 2, 1, 1},
		{"separate shared", 1, 1, 1, 0},
		{"separate distinct", 1, 1, 2, 0},
		{"separate repeated", 2, 2, 1, 0},
		{"nil", 2, 2, 1, 0},
		{"empty join", 2, 2, 1, 0},
		{"wrapped", 2, 2, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &laterPanic{error: errors.New("inner"), at: tc.at, panicked: new(bool)}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return invalidGroup(1), m
			}), &disk{})
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, err := r.Apply(ctx, in)
				switch tc.name {
				case "joined typed nil":
					return nil, errors.Join(err, (*event.ProcessingFailedError)(nil))
				case "joined shared":
					return nil, errors.Join(err, m)
				case "separate typed nil":
					return nil, (*event.ProcessingFailedError)(nil)
				case "wrapped typed nil":
					return nil, fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", (*event.ProcessingFailedError)(nil)))
				case "separate shared":
					return nil, m
				case "separate distinct":
					return nil, &laterPanic{error: errors.New("inner"), at: 1, panicked: new(bool)}
				case "separate repeated":
					return nil, errors.Join(m, m)
				case "nil":
					return nil, nil
				case "empty join":
					return nil, errors.Join(nil, nil)
				default:
					return nil, fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", err))
				}
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if !r.Failed() || err == nil {
				t.Fatal("resume did not stop")
			}
			inspectSafely(t, err)
			if got := strings.Count(err.Error(), "*journal_test.laterPanic in the Apply error cannot be inspected"); got != tc.panics {
				t.Errorf("got %d matcher diagnostics, want %d", got, tc.panics)
			}
			if got := strings.Count(err.Error(), "event evt-1 at input 1 has a nil processing failure"); got != tc.nils {
				t.Errorf("got %d nil processing failure diagnostics, want %d", got, tc.nils)
			}
			_, again := r.Apply(t.Context(), testEnvelope(2))
			inspectSafely(t, again)
			if m.calls != tc.calls {
				t.Errorf("got %d matcher calls, want %d", m.calls, tc.calls)
			}
		})
	}
}

// A matcher can pass Apply and panic during either guarded resume walk.
// The recorder's own evidence must survive once, without the matcher or
// its siblings (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeKeepsRecorderDiagnosticsAfterSecondCallPanic(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
	}{
		{"ceiling", (&journal.EmissionLimitError{Input: "evt-1", Emitted: journal.MaxEmissionsPerInput + 1, Limit: journal.MaxEmissionsPerInput}).Error()},
		{"flush", ""},
		{"limit", "inspection limit of 1024 errors"},
		{"stamp", "emission 1 of event evt-1 cannot be journalled"},
	} {
		for _, path := range []string{"wrapped", "separate"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				m := &secondAsPanics{error: errors.New("matcher")}
				sibling := errors.New("safe sibling")
				d := &disk{}
				r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					switch tc.name {
					case "ceiling":
						return make([]event.Envelope, journal.MaxEmissionsPerInput+1), errors.Join(m, sibling)
					case "limit":
						return nil, errors.Join(m, sibling, leaves(1023))
					case "stamp":
						return invalidGroup(1), errors.Join(m, sibling)
					default:
						return nil, errors.Join(m, sibling)
					}
				}), d)
				d.failSync = tc.name == "flush"
				before := len(d.calls)
				through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					_, err := r.Apply(ctx, in)
					if path == "separate" {
						return nil, sibling
					}
					wrapped := fmt.Errorf("apply: %w", err)
					if tc.name == "ceiling" {
						return nil, errors.Join(wrapped, m)
					}
					return nil, wrapped
				})
				err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
				if !r.Failed() || err == nil {
					t.Fatal("resume did not stop")
				}
				if tc.name == "flush" {
					if _, ok := r.Committed("evt-1"); ok {
						t.Fatal("committed despite failed inspection or flush")
					}
					if path == "separate" {
						var durability *journal.DurabilityError
						if !errors.As(err, &durability) || durability.Input != "evt-1" || !errors.Is(err, errSync) || !errors.Is(err, sibling) || m.calls != 1 {
							t.Fatalf("want flush failure with handler context and no further matcher calls: calls=%d err=%v", m.calls, err)
						}
						out, again := r.Apply(t.Context(), testEnvelope(2))
						for _, got := range []error{err, again} {
							inspectSafely(t, got)
							if out != nil || !errors.Is(got, errSync) || !errors.Is(got, sibling) || errors.Is(got, m) || m.calls != 1 {
								t.Fatalf("lost flush failure or retained matcher: calls=%d err=%v", m.calls, got)
							}
						}
						return
					}
					if errors.Is(err, errSync) || len(d.calls) != before {
						t.Fatalf("attempted append before outer panic: calls=%v err=%v", d.calls, err)
					}
				}
				for _, want := range []string{tc.diagnostic, "*journal_test.secondAsPanics in the Apply error cannot be inspected"} {
					if want == "" {
						continue
					}
					if n := strings.Count(err.Error(), want); n != 1 {
						t.Errorf("got %d copies of %q, want 1", n, want)
					}
				}
				_, again := r.Apply(t.Context(), testEnvelope(2))
				for _, got := range []error{err, again} {
					inspectSafely(t, got)
					if errors.Is(got, m) || errors.Is(got, sibling) || m.calls != 2 {
						t.Fatalf("unsafe failure retained, matcher calls=%d", m.calls)
					}
				}
			})
		}
	}
}

// A handler that cannot be inspected must not hide why the recorder
// refused the whole group (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeKeepsRecordLimitAfterHandlerPanic(t *testing.T) {
	r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		t.Fatal("input reached the handler past the record limit")
		return nil, nil
	}), createLog(t, &disk{}), 0)
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		_, err := r.Apply(ctx, in)
		return nil, errors.Join(err, panicIs{errors.New("handler")})
	})
	err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	var limit *journal.RecordLimitError
	if !r.Failed() || !errors.As(err, &limit) || strings.Count(err.Error(), limit.Error()) != 1 ||
		strings.Count(err.Error(), "not recorded again") != 1 || strings.Count(err.Error(), "cannot be inspected") != 1 {
		t.Fatalf("want record limit, missing input and inspection diagnostic once each, got %v", err)
	}
}

type failingSync struct {
	disk
	cause error
}

func (d *failingSync) Sync() error {
	if d.cause != nil {
		return d.cause
	}
	return d.disk.Sync()
}

type panicUnwrapWriter struct{ error }

func (panicUnwrapWriter) Unwrap() error { panic("Unwrap") }

// The writer's cause can fail either inspection. Only safe recording
// evidence may reach a later caller (ADR 0027 §6).
func TestResumeDropsUnsafeWriterCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  string
	}{
		{"Is", panicIs{errors.New("writer")}, "cannot be inspected"},
		{"Unwrap", panicUnwrapWriter{errors.New("writer")}, "cannot be unwrapped"},
		{"typed nil", (*event.ProcessingFailedError)(nil), "nil processing failure"},
		{"cycle", &selfPointer{}, "cycle through"},
	} {
		for _, path := range []string{"wrapped", "separate"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				d := &failingSync{}
				log, err := journal.CreateLog(d, testLogHeader())
				if err != nil {
					t.Fatal(err)
				}
				d.cause = tc.cause
				r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					return nil, nil
				}), log, journal.DefaultMaxRecords)
				through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					_, err := r.Apply(ctx, in)
					if path == "separate" {
						return nil, nil
					}
					return nil, fmt.Errorf("apply: %w", err)
				})
				err = journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
				var durability *journal.DurabilityError
				if _, committed := r.Committed("evt-1"); committed || !r.Failed() || !errors.As(err, &durability) || durability.Input != "evt-1" {
					t.Fatalf("want failed flush without a commit, got %v", err)
				}
				_, again := r.Apply(t.Context(), testEnvelope(2))
				for _, got := range []error{err, again} {
					inspectSafely(t, got)
					if errors.Is(got, tc.cause) || strings.Count(got.Error(), tc.want) != 1 {
						t.Fatalf("want only safe evidence and one diagnostic, got %v", got)
					}
				}
			})
		}
	}
}

// A second wrapper around the same failure must not duplicate the
// recorder's report or hide an independent cause (ADR 0027 §6).
func TestResumeCollapsesRepeatedRecorderFailure(t *testing.T) {
	for _, mode := range []string{"limit", "flush", "divergence"} {
		t.Run(mode, func(t *testing.T) {
			d := &disk{}
			limit := journal.DefaultMaxRecords
			if mode == "limit" {
				limit = 0
			}
			r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				if mode == "divergence" {
					return []event.Envelope{decisionFor(1, 0)}, nil
				}
				return nil, nil
			}), createLog(t, d), limit)
			d.failSync = mode == "flush"
			other := errors.New("handler context")
			var failure error
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, failure = r.Apply(ctx, in)
				if mode == "flush" {
					if failure != nil {
						t.Error("flush reached handler before outer inspection")
					}
					return nil, other
				}
				return nil, errors.Join(failure, fmt.Errorf("wrapped: %w", failure), other)
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if mode == "flush" {
				failure = errSync
			}
			if !r.Failed() || failure == nil || !errors.Is(err, failure) || !errors.Is(err, other) ||
				strings.Count(err.Error(), failure.Error()) != 1 {
				t.Fatalf("want one recorder failure and handler context, got %v", err)
			}
		})
	}
}

// The original Apply limit belongs to the recorder even when its
// diagnostic tail exceeds the resume allowance (ADR 0027 §6).
func TestResumeKeepsBoundedApplyDiagnostics(t *testing.T) {
	var children []error
	for range 8 {
		children = append(children, &journal.LogReadError{})
	}
	for range 1016 {
		children = append(children, errors.New("leaf"))
	}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, errors.Join(children...)
	}), &disk{})
	err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	if _, committed := r.Committed("evt-1"); committed || !r.Failed() || err == nil {
		t.Fatal("resume did not stop before commit")
	}
	for want, count := range map[string]int{
		"LogReadError with nil cause":     8,
		"inspection limit of 1024 errors": 1,
		"inspection limit of 1032 errors": 1,
	} {
		if n := strings.Count(err.Error(), want); n != count {
			t.Errorf("got %d copies of %q, want %d", n, want, count)
		}
	}
}

type sliceMatcher []int

func (sliceMatcher) Error() string { return "slice matcher" }
func (m sliceMatcher) Is(error) bool {
	m[0]++
	panic("Is")
}

// A slice has no identity, so resume refuses it before calling Is,
// once per message (ADR 0027 §6, docs/manual/engine.md, "Apply error
// inspection").
func TestResumeRefusesSliceMatchersBeforeIs(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			inner, outer := sliceMatcher{0}, sliceMatcher{0}
			if shared {
				outer = inner
			}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return nil, inner
			}), &disk{})
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, _ = r.Apply(ctx, in)
				return nil, outer
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if _, committed := r.Committed("evt-1"); committed || !r.Failed() || err == nil ||
				strings.Count(err.Error(), "sliceMatcher in the Apply error cannot be inspected because its identity is unknown") != 1 ||
				inner[0] != 0 || outer[0] != 0 {
				t.Fatalf("calls=%d/%d, want one diagnostic, got %v", inner[0], outer[0], err)
			}
		})
	}
}

type unknownWrapper struct {
	zeroArr
	calls *int
}

func (w unknownWrapper) Unwrap() error {
	*w.calls++
	panic("unidentifiable wrapper")
}

func TestResumeRefusesUnknownErrorIdentity(t *testing.T) {
	var calls int
	for _, bad := range []error{zeroArr{}, unknownWrapper{calls: &calls}, sliceMatcher{}} {
		r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return nil, bad
		}), &disk{})
		err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
		if _, committed := r.Committed("evt-1"); committed || !r.Failed() || err == nil || strings.Count(err.Error(), "identity") != 1 || calls != 0 {
			t.Fatalf("%T: committed=%t failed=%t calls=%d err=%v", bad, committed, r.Failed(), calls, err)
		}
	}
}

type selfUnwrapSlice []int

func (selfUnwrapSlice) Error() string { return "self-unwrapping slice" }
func (s selfUnwrapSlice) Unwrap() error {
	s[0]++
	if s[0] == 1 {
		return s
	}
	return nil
}

// A slice has no identity a cycle check can use, so resume refuses it
// before calling any of its methods (ADR 0027 §6, docs/manual/engine.md,
// "Apply error inspection").
func TestResumeRefusesSelfUnwrappingSlice(t *testing.T) {
	bad := selfUnwrapSlice{0}
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, bad
	}), &disk{})
	err := journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	if _, committed := r.Committed("evt-1"); committed || !r.Failed() || err == nil ||
		strings.Count(err.Error(), "identity is unknown") != 1 || bad[0] != 0 {
		t.Fatalf("unwraps=%d committed=%t err=%v", bad[0], committed, err)
	}
}

// Every resume walk refuses an error of unknown identity before
// unwrapping it: the outer handler's error and a writer's cause too
// (ADR 0027 §6, docs/manual/engine.md, "Apply error inspection").
func TestResumeRefusesUnknownIdentityBeforeUnwrap(t *testing.T) {
	for _, path := range []string{"outer", "writer"} {
		t.Run(path, func(t *testing.T) {
			var calls int
			d := &failingSync{}
			log, err := journal.CreateLog(d, testLogHeader())
			if err != nil {
				t.Fatal(err)
			}
			if path == "writer" {
				d.cause = unknownWrapper{calls: &calls}
			}
			r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return nil, nil
			}), log, journal.DefaultMaxRecords)
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, err := r.Apply(ctx, in)
				if path == "outer" {
					return nil, unknownWrapper{calls: &calls}
				}
				return nil, fmt.Errorf("apply: %w", err)
			})
			err = journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if err == nil || calls != 0 || !strings.Contains(err.Error(), "identity is unknown") {
				t.Fatalf("unwraps=%d err=%v", calls, err)
			}
		})
	}
}

// A matching group is provisional until the outer handler returns a
// replayable result (ADR 0019, ADR 0027 §6).
func TestResumeInspectsOuterErrorBeforeCommit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		outer error
		want  string
	}{
		{"inspection", panicIs{errors.New("outer")}, "cannot be inspected"},
		{"refusal", &event.ProcessingFailedError{InputID: "evt-1", InputType: testEnvelope(1).Type, Refused: true, Err: errors.New("outer refusal")}, "outer refusal"},
		{"divergence", &journal.ResumeDivergenceError{Input: "evt-1", Reason: "outer mismatch"}, "outer mismatch"},
		{"durability", &journal.DurabilityError{Input: "evt-1", Err: errSync}, errSync.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &disk{}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return nil, nil
			}), d)
			before := len(d.calls)
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if _, err := r.Apply(ctx, in); err != nil {
					t.Fatal(err)
				}
				if _, ok := r.Committed(in.ID); ok || len(d.calls) != before || r.Len() != 0 {
					t.Errorf("group visible before outer inspection: committed=%t calls=%v held=%d", ok, d.calls[before:], r.Len())
				}
				return nil, tc.outer
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if _, ok := r.Committed("evt-1"); ok || len(d.calls) != before || r.Len() != 0 || !r.Failed() {
				t.Fatalf("after stop: committed=%t calls=%v held=%d failed=%t", ok, d.calls[before:], r.Len(), r.Failed())
			}
		})
	}
}

type onceText struct {
	text  string
	calls int
	block chan struct{}
}

func (e *onceText) Error() string {
	e.calls++
	if e.calls > 1 {
		if e.block == nil {
			panic("repeated Error")
		}
		<-e.block
	}
	return e.text
}

// Refusal indexing and mark comparisons must use the guarded text
// even when the next call would panic (ADR 0030 §3, ADR 0027 §6).
func TestRecorderUsesInspectedText(t *testing.T) {
	for _, mode := range []string{"ordinary", "plain", "stopping", "counted"} {
		t.Run(mode, func(t *testing.T) {
			kind := "fill"
			if mode == "plain" {
				kind = "snapshot"
			}
			var steps []stateStep
			if mode == "ordinary" {
				steps = stateSteps(t, "quiet_first")
				steps[1] = refusalStep(t, steps[0].in, "fill", "fill", "plain", 2)
			} else {
				steps = fatalSteps(t, kind, "first", mode)
			}
			last := &steps[1]
			want := last.err.Error()
			once := &onceText{}
			var failure *event.ProcessingFailedError
			if errors.As(last.err, &failure) {
				once.text = failure.Err.Error()
				copyFailure := *failure
				copyFailure.Err = once
				last.err = stateFailure(t, copyFailure)
			} else {
				once.text = want
				last.err = once
			}
			r := newStateRun(t, steps, true, intact)
			if _, err := r.Apply(t.Context(), steps[0].in); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("unsafe mark or commit text: %v", p)
				}
			}()
			_, err := r.Apply(t.Context(), last.in)
			c, ok := r.Committed(last.in.ID)
			if !ok || r.Failed() || !errors.Is(err, last.err) || c.Refusal != want || once.calls != 1 {
				t.Fatalf("committed=%t calls=%d refusal=%q, want one call and %q", ok, once.calls, c.Refusal, want)
			}
		})
	}
}

// Release a blocked second call so a regression cannot hang the suite
// (docs/manual/engine.md, "Apply error inspection").
func TestRecorderNeverBlocksReformattingRefusal(t *testing.T) {
	for _, mode := range []string{"live", "live engine", "live stamp", "live invalid", "live invalid stamp", "resume", "engine",
		"mismatch", "stamp", "ceiling", "mismatch suppressed", "stamp suppressed", "ceiling suppressed"} {
		t.Run(mode, func(t *testing.T) {
			once := &onceText{text: "ordinary refusal", block: make(chan struct{})}
			d := &disk{}
			r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				switch strings.TrimSuffix(mode, " suppressed") {
				case "live invalid":
					return nil, errors.Join(once, (*event.ProcessingFailedError)(nil))
				case "live invalid stamp":
					return invalidGroup(1), errors.Join(once, (*event.ProcessingFailedError)(nil))
				case "mismatch":
					return []event.Envelope{decisionFor(1, 0)}, once
				case "ceiling":
					return make([]event.Envelope, journal.MaxEmissionsPerInput+1), once
				case "live stamp", "stamp":
					return invalidGroup(1), once
				}
				return nil, once
			}), d)
			before := len(d.calls)
			var through replay.Handler = r
			if strings.HasSuffix(mode, " suppressed") {
				through = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					_, _ = r.Apply(ctx, in)
					return nil, nil
				})
			} else if mode != "live" && mode != "resume" {
				engine, err := replay.New(r)
				if err != nil {
					t.Fatal(err)
				}
				through = engine
			}
			done := make(chan error, 1)
			go func() {
				if strings.HasPrefix(mode, "live") {
					_, err := through.Apply(t.Context(), testEnvelope(1))
					done <- err
					return
				}
				done <- journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
			}()
			select {
			case once.block <- struct{}{}:
				close(once.block)
				t.Fatalf("blocked on a second Error call (eventual result %T)", <-done)
			case err := <-done:
				c, ok := r.Committed("evt-1")
				var want error
				if strings.HasPrefix(mode, "live") {
					want = once
					var cause *onceText
					if !errors.As(err, &cause) || cause != once {
						t.Fatalf("lost refusal cause in %T", err)
					}
				}
				if strings.HasPrefix(mode, "live invalid") {
					if !r.Failed() || once.calls != 1 || !strings.Contains(err.Error(), "nil processing failure") || !strings.Contains(err.Error(), once.text) {
						t.Fatalf("lost inspection diagnostic or safe cause: calls=%d err=%v", once.calls, err)
					}
					if mode == "live invalid" {
						if ok || len(d.calls) != before {
							t.Fatal("invalid error reached the log")
						}
						return
					}
				}
				if mode == "live stamp" || mode == "live invalid stamp" {
					if !ok || !r.Failed() || once.calls != 1 || !strings.Contains(c.Refusal, "cannot be journalled") || !errors.Is(err, want) {
						t.Fatalf("stamp evidence: committed=%t calls=%d refusal=%q err=%T", ok, once.calls, c.Refusal, err)
					}
					return
				}
				if !strings.HasPrefix(mode, "live") && mode != "resume" && mode != "engine" {
					var divergence *journal.ResumeDivergenceError
					if ok || !r.Failed() || len(d.calls) != before || once.calls != 1 || !errors.Is(err, once) || !errors.As(err, &divergence) {
						t.Fatalf("want divergence without append: committed=%t calls=%d err=%T", ok, once.calls, err)
					}
					return
				}
				if !ok || once.calls != 1 || c.Refusal != once.text || r.Failed() || !errors.Is(err, want) {
					t.Fatalf("committed=%t calls=%d refusal=%q err=%T", ok, once.calls, c.Refusal, err)
				}
			}
		})
	}
}

func TestRecorderUsesInspectedTextInJoin(t *testing.T) {
	once := &onceText{text: "ordinary refusal"}
	joined := errors.Join(errors.New("context"), once)
	r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, joined
	}), &disk{})
	_, err := r.Apply(t.Context(), testEnvelope(1))
	c, ok := r.Committed("evt-1")
	if !ok || !errors.Is(err, joined) || once.calls != 1 || c.Refusal != "context\nordinary refusal" {
		t.Fatalf("committed=%t calls=%d refusal=%q", ok, once.calls, c.Refusal)
	}
}

// Neither suppression nor a changing Unwrap can undo a stopping result
// observed during Apply (ADR 0027 §6, ADR 0030 §3).
func TestResumeKeepsInnerStop(t *testing.T) {
	in := testEnvelope(1)
	for _, failure := range []error{
		&event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New("unfinished")},
		&journal.DurabilityError{Input: in.ID, Err: errSync},
		&journal.ResumeDivergenceError{Input: in.ID, Reason: "inner mismatch"},
	} {
		for _, path := range []string{"suppressed", "alternating", "unsafe outer", "independent"} {
			t.Run(fmt.Sprintf("%T/%s", failure, path), func(t *testing.T) {
				d := &disk{}
				calls := 0
				changing := &hidingWrap{child: failure}
				other := errors.New("handler context")
				r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					calls++
					if path == "alternating" {
						return nil, changing
					}
					return nil, failure
				}), d)
				before := len(d.calls)
				through := replay.HandlerFunc(func(ctx context.Context, input event.Envelope) ([]event.Envelope, error) {
					_, err := r.Apply(ctx, input)
					switch path {
					case "alternating":
						return nil, fmt.Errorf("outer: %w", err)
					case "unsafe outer":
						return nil, panicIs{errors.New("unsafe")}
					case "independent":
						return nil, other
					default:
						return nil, nil
					}
				})
				err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: joined(group(1), group(2))})
				if _, ok := r.Committed(in.ID); ok || !r.Failed() || calls != 1 || len(d.calls) != before || r.Len() != 0 {
					t.Fatalf("failed=%t committed=%t calls=%d log=%v", r.Failed(), ok, calls, d.calls)
				}
				// Count only replay's inspections. The caller's Is and As below
				// also unwrap the retained outer error (ADR 0027 §6).
				if path == "alternating" && changing.calls != 2 {
					t.Fatalf("unwrap calls=%d, want two guarded inspections", changing.calls)
				}
				_, again := r.Apply(t.Context(), testEnvelope(2))
				for _, got := range []error{err, again} {
					inspectSafely(t, got)
					if got == nil || strings.Count(got.Error(), failure.Error()) != 1 ||
						path == "independent" && !errors.Is(got, other) ||
						path == "unsafe outer" && !strings.Contains(got.Error(), "cannot be inspected") {
						t.Fatalf("lost stopping diagnostic: %v", got)
					}
				}
			})
		}
	}
}

// A second Apply cannot enter live recording until Resume finishes the
// current input (ADR 0019, ADR 0027 §6).
func TestResumeRefusesSecondApply(t *testing.T) {
	for _, path := range []string{"nil", "wrapped", "panic", "during inspection"} {
		t.Run(path, func(t *testing.T) {
			d := &disk{}
			calls := 0
			r := durableRecorder(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				calls++
				return []event.Envelope{decisionFor(in.Sequence, 0)}, nil
			}), d)
			before := len(d.calls)
			var second error
			applyAgain := func() {
				var out []event.Envelope
				out, second = r.Apply(t.Context(), testEnvelope(2))
				if out != nil || second == nil || !r.Failed() {
					t.Errorf("second Apply released=%d failed=%t err=%v", len(out), r.Failed(), second)
				}
			}
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if _, err := r.Apply(ctx, in); err != nil {
					t.Fatal(err)
				}
				if path == "during inspection" {
					return nil, &onInspect{call: applyAgain}
				}
				applyAgain()
				switch path {
				case "wrapped":
					return nil, fmt.Errorf("outer: %w", second)
				case "panic":
					return nil, panicIs{errors.New("unsafe")}
				}
				return nil, nil
			})
			entries := expectedGroup(stateStep{in: testEnvelope(1)}, nil, []event.Envelope{decisionFor(1, 0)})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: entries})
			var divergence *journal.ResumeDivergenceError
			if !errors.As(err, &divergence) || divergence.Input != "evt-1" || second == nil || !r.Failed() ||
				calls != 1 || len(d.calls) != before || r.Len() != 0 {
				t.Fatalf("calls=%d log=%v held=%d err=%v", calls, d.calls, r.Len(), err)
			}
			for _, in := range testInputs(2) {
				if _, ok := r.Committed(in.ID); ok {
					t.Fatalf("committed %s", in.ID)
				}
			}
		})
	}
}

type onInspect struct{ call func() }

func (*onInspect) Error() string { return "outer" }
func (e *onInspect) Is(error) bool {
	e.call()
	return false
}

// A plain observation refusal stops replay even when its final mark
// matches the durable source (ADR 0030 §3).
func TestResumeStopsOnPlainObservationRefusal(t *testing.T) {
	for _, kind := range []string{"snapshot", "reconciliation"} {
		for _, path := range []string{"engine", "suppressed", "outer only"} {
			t.Run(kind+"/"+path, func(t *testing.T) {
				steps := fatalSteps(t, kind, "first", "plain")
				last := steps[1]
				if path == "outer only" {
					steps[1] = stateStep{in: last.in}
				}
				source := newStateRun(t, steps, true, intact)
				source.commit(t, steps, intact)
				recovery := recoverLog(t, source.disk.durable)
				next := markedInput(t, steps[0].in, "fill", "later", 3)
				recovery.Entries = append(recovery.Entries, journal.Entry{Kind: journal.KindInput, Envelope: next})
				dest := newStateRun(t, steps, true, intact)
				through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					if in.ID == next.ID {
						t.Fatal("applied an input after a stopping refusal")
					}
					out, err := dest.through.Apply(ctx, in)
					if in.ID == last.in.ID {
						switch path {
						case "suppressed":
							return out, nil
						case "outer only":
							return out, fmt.Errorf("outer: %w", last.err)
						}
					}
					return out, err
				})
				err := journal.Resume(t.Context(), through, dest.Recorder, recovery)
				if _, ok := dest.Committed(last.in.ID); ok || !dest.Failed() || dest.calls != 2 ||
					err == nil || !strings.Contains(err.Error(), last.err.Error()) || errors.As(err, new(*journal.ResumeDivergenceError)) {
					t.Fatalf("committed=%t calls=%d failed=%t err=%v", ok, dest.calls, dest.Failed(), err)
				}
				dest.checkLog(t, recovery.Entries[:1])
				dest.checkJournal(t, recovery.Entries[:1])
			})
		}
	}
}

// The recovered input belongs to its first Apply even while the reducer
// or its error methods are running (ADR 0027 §6).
func TestResumeRefusesReentrantApply(t *testing.T) {
	for _, path := range []string{"reducer", "inspection"} {
		t.Run(path, func(t *testing.T) {
			d := &disk{}
			calls := 0
			var r *journal.Recorder
			var second error
			r = durableRecorder(t, replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				calls++
				if calls != 1 {
					return nil, nil
				}
				reapply := func() {
					_, second = r.Apply(ctx, in)
				}
				if path == "inspection" {
					return nil, &onInspect{call: reapply}
				}
				reapply()
				return nil, nil
			}), d)
			before := len(d.calls)
			var first error
			through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				_, first = r.Apply(ctx, in)
				return nil, nil
			})
			err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: joined(group(1), group(2))})
			_, again := r.Apply(t.Context(), testEnvelope(2))
			for _, got := range []error{second, first, err, again} {
				var divergence *journal.ResumeDivergenceError
				if !errors.As(got, &divergence) || divergence.Input != "evt-1" {
					t.Errorf("want divergence for the first input, got %v", got)
				}
			}
			if _, ok := r.Committed("evt-1"); ok || !r.Failed() || calls != 1 || len(d.calls) != before || r.Len() != 0 {
				t.Fatalf("committed=%t failed=%t calls=%d log=%v held=%d", ok, r.Failed(), calls, d.calls, r.Len())
			}
		})
	}
}

type nilStopMatch struct{ cause error }

func (nilStopMatch) Error() string        { return "refusal" }
func (e nilStopMatch) As(target any) bool { return errors.As(e.cause, target) }

// A nil stopping error is invalid whether it comes from As or appears
// directly in the tree (docs/manual/engine.md, "Apply error inspection").
func TestResumeRejectsNilStopMatch(t *testing.T) {
	for _, cause := range []error{(*journal.DurabilityError)(nil), (*journal.ResumeDivergenceError)(nil)} {
		for _, path := range []string{"inner", "outer"} {
			t.Run(fmt.Sprintf("%T/%s", cause, path), func(t *testing.T) {
				d := &disk{}
				calls := 0
				r := durableRecorder(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
					calls++
					if path == "inner" {
						return nil, nilStopMatch{cause}
					}
					return nil, nil
				}), d)
				before := len(d.calls)
				through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					_, err := r.Apply(ctx, in)
					if path == "outer" {
						return nil, nilStopMatch{cause}
					}
					return nil, err
				})
				err := journal.Resume(t.Context(), through, r, journal.Recovery{Header: testLogHeader(), Entries: joined(group(1), group(2))})
				_, again := r.Apply(t.Context(), testEnvelope(2))
				want := fmt.Sprintf("nil %T in Apply error", cause)
				for _, got := range []error{err, again} {
					if got == nil || !strings.Contains(got.Error(), want) || errors.Is(got, nilStopMatch{cause}) {
						t.Errorf("want %q without the matcher, got %v", want, got)
					}
				}
				if _, ok := r.Committed("evt-1"); ok || !r.Failed() || calls != 1 || len(d.calls) != before || r.Len() != 0 {
					t.Fatalf("committed=%t failed=%t calls=%d log=%v held=%d", ok, r.Failed(), calls, d.calls, r.Len())
				}
			})
		}
	}
}

type reentrantSync struct {
	disk
	call func()
}

func (d *reentrantSync) Sync() error {
	if d.call != nil {
		d.call()
	}
	return d.disk.Sync()
}

// A second Apply during the flush must stop Resume even when the
// original write succeeds (ADR 0027 §6).
func TestResumeRefusesSecondApplyDuringFlush(t *testing.T) {
	d := &reentrantSync{}
	log, err := journal.CreateLog(d, testLogHeader())
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		calls++
		return nil, nil
	}), log, journal.DefaultMaxRecords)
	var second error
	d.call = func() { _, second = r.Apply(t.Context(), testEnvelope(2)) }
	err = journal.Resume(t.Context(), r, r, journal.Recovery{Header: testLogHeader(), Entries: group(1)})
	var divergence *journal.ResumeDivergenceError
	if !errors.As(err, &divergence) || !errors.Is(err, second) || !r.Failed() || calls != 1 {
		t.Fatalf("calls=%d failed=%t err=%v second=%v", calls, r.Failed(), err, second)
	}
	assertEntries(t, recoverLog(t, d.durable).Entries, group(1))
}
