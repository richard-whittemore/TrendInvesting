package journal_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// TestADurableRecorderWithoutALogReleasesNothing: a durable Recorder is
// journal-before-send (ADR 0027), so one built without a durable log fails
// closed from the start. No input reaches its handler, no decision is
// returned and nothing is committed, rather than it quietly recording in
// memory only.
func TestADurableRecorderWithoutALogReleasesNothing(t *testing.T) {
	t.Parallel()

	calls := 0
	inner := emittingHandler()
	handler := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		calls++
		return inner.Apply(ctx, in)
	})
	recorder := journal.NewDurableRecorder(handler, nil, journal.DefaultMaxRecords)
	if !recorder.Failed() {
		t.Fatal("a durable recorder without a log reports that it is recording")
	}
	for _, in := range testInputs(2) {
		decisions, err := recorder.Apply(context.Background(), in)
		var durability *journal.DurabilityError
		if !errors.As(err, &durability) || len(decisions) != 0 {
			t.Fatalf("Apply(%s) = %d decisions, %v; want none and a *DurabilityError, the refusal of a durable recorder that has stopped", in.ID, len(decisions), err)
		}
		if _, ok := recorder.Committed(in.ID); ok {
			t.Fatalf("Committed(%s) reports a group no durable log holds", in.ID)
		}
	}
	if calls != 0 {
		t.Fatalf("the handler was applied %d times; want none", calls)
	}
	if got := recorder.Entries(); len(got) != 0 {
		t.Fatalf("recorded %d entries; want none", len(got))
	}
}

// evidence is everything a recorder hands out about what it recorded: its
// entries, the committed reply for each input, and the journal composed from
// them, so a test can tell whether any of it changed.
func evidence(t *testing.T, recorder *journal.Recorder, inputs []event.Envelope) []byte {
	t.Helper()
	var out bytes.Buffer
	for _, entry := range recorder.Entries() {
		out.Write(event.CanonicalEnvelopeBytes(entry.Envelope))
	}
	for _, in := range inputs {
		committed, ok := recorder.Committed(in.ID)
		if !ok {
			t.Fatalf("Committed(%s) reports nothing", in.ID)
		}
		out.Write(event.CanonicalEnvelopeBytes(committed.Input))
		for _, d := range committed.Decisions {
			out.Write(event.CanonicalEnvelopeBytes(d))
		}
	}
	header, err := recorder.Header(testConfigurationHash, testStrategyVersion)
	if err != nil {
		t.Fatalf("Header() error = %v", err)
	}
	if err := journal.Write(&out, header, recorder.Entries()); err != nil {
		t.Fatalf("Write() error = %v; the recorded evidence no longer composes a journal", err)
	}
	return out.Bytes()
}

// overwrite changes every byte of payload in place, as a caller holding the
// same backing array could.
func overwrite(payload []byte) {
	for i := range payload {
		payload[i] = 'x'
	}
}

// TestARecorderKeepsItsOwnCopyOfEveryPayload: the records a Recorder keeps
// are the evidence a journal and every re-delivered reply are built from
// (ADR 0017; ADR 0027, amendment "re-delivery on request"), so no byte a
// caller passed in or was handed out can alter them afterwards: not the
// input's payload, not a released decision's, not one read back from
// Entries, Committed or InputsRecordedBefore's match.
func TestARecorderKeepsItsOwnCopyOfEveryPayload(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		mutate func(recorder *journal.Recorder, inputs []event.Envelope, released [][]event.Envelope)
	}{
		{"the input after recording", func(_ *journal.Recorder, inputs []event.Envelope, _ [][]event.Envelope) {
			overwrite(inputs[0].Payload)
		}},
		{"a released decision", func(_ *journal.Recorder, _ []event.Envelope, released [][]event.Envelope) {
			overwrite(released[0][0].Payload)
		}},
		{"a returned entry", func(recorder *journal.Recorder, _ []event.Envelope, _ [][]event.Envelope) {
			entries := recorder.Entries()
			overwrite(entries[0].Envelope.Payload)
			overwrite(entries[1].Envelope.Payload)
		}},
		{"a committed reply", func(recorder *journal.Recorder, inputs []event.Envelope, _ [][]event.Envelope) {
			committed, _ := recorder.Committed(inputs[0].ID)
			overwrite(committed.Input.Payload)
			overwrite(committed.Decisions[0].Payload)
		}},
		{"a match argument", func(recorder *journal.Recorder, inputs []event.Envelope, _ [][]event.Envelope) {
			recorder.InputsRecordedBefore(inputs[1].ID, func(e event.Envelope) bool {
				overwrite(e.Payload)
				return true
			})
		}},
	} {
		for _, durable := range []bool{false, true} {
			name := test.name + ", in memory"
			if durable {
				name = test.name + ", durable"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				recorder := journal.NewRecorder(emittingHandler())
				if durable {
					recorder = durableRecorder(t, emittingHandler(), &disk{})
				}
				inputs := testInputs(2)
				var released [][]event.Envelope
				for _, in := range inputs {
					out, err := recorder.Apply(context.Background(), in)
					if err != nil {
						t.Fatalf("Apply(%s) error = %v", in.ID, err)
					}
					released = append(released, out)
				}
				// The comparison is against fresh inputs, which no mutation
				// can reach.
				before := evidence(t, recorder, testInputs(2))
				test.mutate(recorder, inputs, released)
				if after := evidence(t, recorder, testInputs(2)); !bytes.Equal(before, after) {
					t.Fatalf("the recorded evidence changed:\nbefore %s\nafter  %s", before, after)
				}
			})
		}
	}
}

// TestARecorderJournalsTheInputAsItArrived: the input a Recorder journals is
// the input as Apply received it (ADR 0017), and its handler is applied to
// exactly those bytes. Neither a caller reusing its buffer while the handler
// runs nor a handler changing its own argument alters the recorded input.
func TestARecorderJournalsTheInputAsItArrived(t *testing.T) {
	t.Parallel()

	for _, durable := range []bool{false, true} {
		in := testInputs(1)[0]
		want := append([]byte(nil), in.Payload...)
		var sawWrong bool
		inner := emittingHandler()
		handler := replay.HandlerFunc(func(ctx context.Context, arg event.Envelope) ([]event.Envelope, error) {
			overwrite(in.Payload)
			sawWrong = !bytes.Equal(arg.Payload, want)
			overwrite(arg.Payload)
			return inner.Apply(ctx, arg)
		})
		recorder := journal.NewRecorder(handler)
		if durable {
			recorder = durableRecorder(t, handler, &disk{})
		}
		if _, err := recorder.Apply(context.Background(), in); err != nil {
			t.Fatalf("durable %t: Apply() error = %v", durable, err)
		}
		if sawWrong {
			t.Errorf("durable %t: the handler was applied to bytes other than the input as it arrived", durable)
		}
		if got := recorder.Entries()[0].Envelope.Payload; !bytes.Equal(got, want) {
			t.Errorf("durable %t: recorded input payload %s, want %s", durable, got, want)
		}
	}
}
