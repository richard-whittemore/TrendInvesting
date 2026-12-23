package main

import (
	"bytes"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// deliveredInputs keeps the first journalled input under each ID and
// where to find it. Resumes may copy the same input into several logs.
type deliveredInputs map[string]loggedInput

// loggedInput is a journalled input and the log holding it. A later
// input under its ID is skipped only when its content is identical; a
// different input under the ID is refused, stays pending and stops the run
// (ADR 0027, amendment "re-delivery on request").
type loggedInput struct {
	input event.Envelope
	log   string
}

// deliveryContent returns what is compared between two inputs under one
// ID, including the exact payload bytes. The sequence and the two run
// stamps are left out, since they differ between runs of the same input.
// Every other field is compared, including those the engine assigns (the
// envelope version, and for Flex the type, schema version, source and
// times), so a build that changes one turns a copy from an earlier
// build's log into a conflict (ADR 0027, "re-delivery on request").
func deliveryContent(in event.Envelope) []byte {
	in.Sequence, in.StrategyVersion, in.ConfigurationHash = 0, "", ""
	return event.CanonicalEnvelopeBytes(in)
}

// check refuses in unless it is an identical copy of original.
func (original loggedInput) check(in event.Envelope) error {
	if !bytes.Equal(deliveryContent(original.input), deliveryContent(in)) {
		return fmt.Errorf("ID %s conflicts with the input in %s at sequence %d", in.ID, original.log, original.input.Sequence)
	}
	return nil
}

// restore checks each source's history before the run can start. An ID
// naming two different inputs has no safe interpretation (ADR 0027).
func (d deliveredInputs) restore(log, source string, entries []journal.Entry) error {
	for _, entry := range entries {
		in := entry.Envelope
		if entry.Kind != journal.KindInput || in.Source != source {
			continue
		}
		if original, ok := d[in.ID]; ok {
			if err := original.check(in); err != nil {
				return fmt.Errorf("engine: %s input in %s at sequence %d: %w", source, log, in.Sequence, err)
			}
			continue
		}
		d[in.ID] = loggedInput{input: in, log: log}
	}
	return nil
}

// lookup returns the input held under in.ID, from the delivered index
// first (earlier logs, and inputs this run delivered) and else from this
// run's recorder, and whether one is held: found is true only for an
// identical copy. A held input that differs from in, in either place, is
// an error, since an operator copy may match an earlier run while another
// source now holds its ID (ADR 0027, amendment "re-delivery on request").
// Callers check each queued input at its turn, since an earlier record in
// the same exchange may have taken its ID. A nil recorder is not consulted.
func (d deliveredInputs) lookup(in event.Envelope, recorder *journal.Recorder, log string) (loggedInput, bool, error) {
	original, found := d[in.ID]
	if found {
		if err := original.check(in); err != nil {
			return loggedInput{}, false, err
		}
	}
	if recorder != nil {
		if group, ok := recorder.Committed(in.ID); ok {
			current := loggedInput{input: group.Input, log: log}
			if err := current.check(in); err != nil {
				return loggedInput{}, false, err
			}
			if !found {
				return current, true, nil
			}
		}
	}
	return original, found, nil
}

// checkRecoveredInputs refuses a resumed log that names two different
// inputs under one ID, whatever their sources and whichever delivery
// flags this run sets: the resume applies every recovered group, and the
// recorder indexes only the first, so the second would be history no
// delivery check saw (ADR 0027, amendment "re-delivery on request").
// An identical copy is refused too: one log commits one group per input
// ID, so a copy within it would be applied twice. Copies are legitimate
// only across logs (deliveredInputs.restore).
func checkRecoveredInputs(log string, entries []journal.Entry) error {
	seen := deliveredInputs{}
	for _, entry := range entries {
		in := entry.Envelope
		if entry.Kind != journal.KindInput {
			continue
		}
		if original, ok := seen[in.ID]; ok {
			if err := original.check(in); err != nil {
				return fmt.Errorf("engine: -resume %s: %s input at sequence %d: %w, so the run cannot start", log, in.Source, in.Sequence, err)
			}
			return fmt.Errorf("engine: -resume %s: %s input %s at sequence %d repeats the input at sequence %d; one log holds one group per input ID, and the resume would apply both, so the run cannot start", log, in.Source, in.ID, in.Sequence, original.input.Sequence)
		}
		seen[in.ID] = loggedInput{input: in, log: log}
	}
	return nil
}
