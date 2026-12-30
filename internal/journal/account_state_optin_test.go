package journal_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// Embedding a concrete writer promotes its marker. That alone must never
// select the state and refusal mark checks (ADR 0030 §§1, 3).
func TestDurableRecorderRefusesPromotedAccountStateWriter(t *testing.T) {
	type wrapper struct{ stateWriter }
	h := &runningTotal{}
	d := &disk{}
	r := durableRecorder(t, wrapper{stateWriter{h}}, d)
	before := len(d.calls)
	if !r.Failed() {
		t.Error("plain recorder accepted a promoted account-state writer")
	}
	for _, in := range testInputs(2) {
		out, err := r.Apply(t.Context(), in)
		var durability *journal.DurabilityError
		if !errors.As(err, &durability) || !errors.Is(err, journal.ErrAccountStateRecorderRequired) || len(out) != 0 {
			t.Errorf("Apply(%s) released %d decisions, error = %v", in.ID, len(out), err)
		}
		if _, ok := r.Committed(in.ID); ok {
			t.Errorf("committed %s", in.ID)
		}
	}
	if h.total != 0 || r.Len() != 0 || len(d.calls) != before {
		t.Errorf("handler total = %d, entries = %d, log operations = %v", h.total, r.Len(), d.calls[before:])
	}
}

func TestResumePreservesRecorderConstructionError(t *testing.T) {
	type wrapper struct{ stateWriter }
	resume := func(h replay.Handler) error {
		d := &disk{}
		r := durableRecorder(t, h, d)
		return journal.Resume(t.Context(), r, r, recoverLog(t, d.durable))
	}
	if err := resume(wrapper{stateWriter{&runningTotal{}}}); !errors.Is(err, journal.ErrAccountStateRecorderRequired) {
		t.Errorf("Resume with a promoted writer = %v, want ErrAccountStateRecorderRequired", err)
	}
	if err := resume((*runningTotal)(nil)); err == nil || !strings.Contains(err.Error(), "requires a handler") {
		t.Errorf("Resume with a typed nil = %v, want a missing handler error", err)
	}
}

// Embedding replay.Handler hides the marker. Only the original writer can
// be passed to NewAccountStateRecorder (ADR 0030 §§1, 3).
func TestHandlerWrapperStaysPlainAndAccountStateRecorderRequiresState(t *testing.T) {
	type wrapper struct{ replay.Handler }
	writer := stateWriter{replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, nil
	})}
	steps := stateSteps(t, "quiet_first")
	opening, bar := steps[0].in, steps[1].in
	header := journal.NewLogHeader(opening.ConfigurationHash, opening.StrategyVersion)
	for _, enabled := range []bool{false, true} {
		d := &disk{}
		log, err := journal.CreateLog(d, header)
		stateCheck(t, err)
		var r *journal.Recorder
		if enabled {
			r = journal.NewAccountStateRecorder(writer, log, journal.DefaultMaxRecords)
		} else {
			r = journal.NewDurableRecorder(wrapper{writer}, log, journal.DefaultMaxRecords)
		}
		_, err = r.Apply(t.Context(), opening)
		stateCheck(t, err)
		if c, ok := r.Committed(opening.ID); !ok || c.WritesAccountState != enabled {
			t.Errorf("opening committed = %t, WritesAccountState = %t, want %t", ok, c.WritesAccountState, enabled)
		}
		before := len(d.calls)
		out, err := r.Apply(t.Context(), bar)
		_, committed := r.Committed(bar.ID)
		if enabled {
			if err == nil || !strings.Contains(err.Error(), "missing final "+event.AccountStateEventType) ||
				!r.Failed() || committed || len(out) != 0 || len(d.calls) != before {
				t.Errorf("missing state: committed = %t, failed = %t, error = %v", committed, r.Failed(), err)
			}
		} else if err != nil || r.Failed() || !committed || len(recoverLog(t, d.durable).Entries) != 2 {
			t.Errorf("plain wrapper: committed = %t, failed = %t, error = %v", committed, r.Failed(), err)
		}
	}
}

func TestDurableRecorderRequiresHandler(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler replay.Handler
	}{
		{"nil", nil},
		{"typed nil", (*runningTotal)(nil)},
		{"nil function", replay.HandlerFunc(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &disk{}
			r := journal.NewDurableRecorder(tc.handler, createLog(t, d), journal.DefaultMaxRecords)
			before := len(d.calls)
			if !r.Failed() {
				t.Fatal("recorder did not fail at construction")
			}
			in := testEnvelope(1)
			out, err := r.Apply(t.Context(), in)
			var durability *journal.DurabilityError
			if !errors.As(err, &durability) || durability.Input != in.ID || !strings.Contains(err.Error(), "requires a handler") {
				t.Fatalf("Apply(%s) error = %v, want a durability error for a missing handler", in.ID, err)
			}
			if len(out) != 0 || r.Len() != 0 || len(d.calls) != before {
				t.Fatalf("released %d decisions, recorded %d entries, log operations = %v", len(out), r.Len(), d.calls[before:])
			}
		})
	}
}

func TestAccountStateRecorderRequiresLogAndHandler(t *testing.T) {
	h := &runningTotal{}
	var typedNil *stateWriter
	for _, tc := range []struct {
		name    string
		handler journal.AccountStateWriter
		noLog   bool
	}{
		{"nil log", stateWriter{h}, true},
		{"nil handler", nil, false},
		{"typed nil handler", typedNil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &disk{}
			var log *journal.LogWriter
			if !tc.noLog {
				log = createLog(t, d)
			}
			before := len(d.calls)
			r := journal.NewAccountStateRecorder(tc.handler, log, journal.DefaultMaxRecords)
			if !r.Failed() {
				t.Fatal("recorder did not fail at construction")
			}
			for _, in := range testInputs(2) {
				out, err := r.Apply(t.Context(), in)
				var durability *journal.DurabilityError
				if !errors.As(err, &durability) || len(out) != 0 {
					t.Fatalf("Apply(%s) released %d decisions, error = %v", in.ID, len(out), err)
				}
				if tc.noLog && !strings.Contains(err.Error(), "requires a durable log") {
					t.Errorf("wrong cause for missing log: %v", err)
				}
				if _, ok := r.Committed(in.ID); ok {
					t.Errorf("committed %s", in.ID)
				}
			}
			if h.total != 0 || r.Len() != 0 || len(d.calls) != before {
				t.Errorf("handler total = %d, entries = %d, log operations = %v", h.total, r.Len(), d.calls[before:])
			}
		})
	}
}
