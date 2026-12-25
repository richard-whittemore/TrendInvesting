package journal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// ErrProcessingFailed is in the chain of a Refusal's Damaged when the mark
// says the run counted the report and then failed
// (event.InputProcessingFailedPayload).
var ErrProcessingFailed = errors.New("state needs investigation")

// ErrMoreThanOneMark is in the chain of a Refusal's Damaged when one input
// carries more than one mark. A run records at most one per input, so which
// mark holds, and whether the run counted the report, is unknown: never
// under ErrProcessingFailed, which says the run counted it (fail closed,
// AGENTS.md).
var ErrMoreThanOneMark = errors.New("more than one mark")

// Refusal is what a log's mark says of one venue report
// (strategy.input.refused; docs/manual/engine.md, "A venue report the engine
// refuses" and "A report counted before the engine failed").
type Refusal struct {
	// Reason is the run's refusal of the report, as it recorded it.
	Reason string
	// Damaged is set, and Reason empty, when the mark cannot be read or does
	// not name its own group's input, or when the input carries more than one
	// mark (ErrMoreThanOneMark), so whether the run counted the report is
	// unknown, and when its one mark says the run counted the report and then
	// failed (ErrProcessingFailed). Either way the log's state is not known.
	Damaged error
}

// Refusals returns the refusals marked in entries, a log's committed records
// in recording order, by the position of the input each is recorded beside
// (a group is one input followed by its decisions, ADR 0027). A damaged mark
// with no input before it stands at its own position.
//
// Invariant: a reader counts nothing from a report returned here, and takes a
// Damaged one as a record it cannot read (ADR 0015; fail closed, AGENTS.md).
// The one exception is a report under ErrProcessingFailed, which the engine did
// count: a reader that pages from it, and decides nothing, may count it too.
// An input not returned is judged by the reader's own rule, never taken as
// counted: a log of target-weight rules before 1.43.0 marks none. A log of
// rules 1.43.0 marks as refused, at version 1, a report its engine counted and
// then failed on; nothing there tells it apart, so its order reads as
// unfinished.
func Refusals(entries []Entry) map[int]Refusal {
	out := map[int]Refusal{}
	input := -1
	for i, entry := range entries {
		if entry.Kind == KindInput {
			input = i
			continue
		}
		if entry.Envelope.Type != event.InputRefusedEventType {
			continue
		}
		if input < 0 {
			out[i] = Refusal{Damaged: fmt.Errorf("%s %s follows no input", entry.Envelope.Type, entry.Envelope.ID)}
			continue
		}
		if _, marked := out[input]; marked {
			out[input] = Refusal{Damaged: fmt.Errorf("input %s %s carries %w (another is %s %s)", entries[input].Envelope.Type, entries[input].Envelope.ID, ErrMoreThanOneMark, entry.Envelope.Type, entry.Envelope.ID)}
			continue
		}
		var reason string
		err := statedOnce(entries[input].Envelope, entry.Envelope)
		switch {
		case err != nil:
			// Damaged whichever copy would read: nothing is taken from it.
		case entry.Envelope.SchemaVersion == event.InputProcessingFailedVersion:
			err = processingFailureOf(entries[input].Envelope, entry.Envelope)
		default:
			reason, err = refusalOf(entries[input].Envelope, entry.Envelope)
		}
		out[input] = Refusal{Reason: reason, Damaged: err}
	}
	return out
}

// statedOnce refuses a mark, of either version, whose payload does not read
// as JSON stating each top-level field once, in any case: encoding/json keeps
// the last copy, so its reading would depend on the order of the copies, and
// such a mark is ambiguous evidence (ADR 0015, fail closed; docs/manual/engine.md,
// "A venue report the engine refuses"). A processing failure's mark says by
// its version that the engine counted the report and then failed, so it stays
// under ErrProcessingFailed when every copy of input_id and input_type names
// input, its own group's: no reader then takes the report as uncounted and
// asks again for what was already done. A copy naming any other input, or
// none, leaves it plain damage, as a mark beside another input is.
func statedOnce(input, mark event.Envelope) error {
	err := event.RefuseDuplicateKeys(mark.Payload, "payload")
	switch {
	case err == nil:
		return nil
	case mark.SchemaVersion == event.InputProcessingFailedVersion && namesOnly(mark.Payload, input):
		return fmt.Errorf("%s %s does not read as a mark stating each field once (%w), so what it says of the failure is unknown: %w", mark.Type, mark.ID, err, ErrProcessingFailed)
	default:
		return fmt.Errorf("%s %s does not read as a mark stating each field once: %w", mark.Type, mark.ID, err)
	}
}

// namesOnly reports whether payload is a JSON object stating input_id and
// input_type at least once each, in any case, and every copy of them as
// strings equal to input's ID and type, and nothing after the object. Anything
// else, a cut-off payload included, is false (ADR 0015; fail closed, AGENTS.md).
func namesOnly(payload json.RawMessage, input event.Envelope) bool {
	dec := json.NewDecoder(bytes.NewReader(payload))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	var ids, types int
	for dec.More() {
		tok, err := dec.Token()
		key, isKey := tok.(string)
		if err != nil || !isKey {
			return false
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return false
		}
		var want *int
		var value string
		switch {
		case strings.EqualFold(key, "input_id"):
			want, value = &ids, input.ID
		case strings.EqualFold(key, "input_type"):
			want, value = &types, input.Type
		default:
			continue
		}
		var got string
		if json.Unmarshal(raw, &got) != nil || got != value {
			return false
		}
		*want++
	}
	// More stops only at the object's closing brace (a read error reports more,
	// and fails above), so this consumes it; anything after it is refused.
	_, _ = dec.Token()
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return false
	}
	return ids > 0 && types > 0
}

// refusalOf reads mark as the refusal of input.
func refusalOf(input, mark event.Envelope) (string, error) {
	var p event.InputRefusedPayload
	if mark.SchemaVersion != event.InputRefusedSchemaVersion {
		return "", fmt.Errorf("%s %s is at schema version %d, not the %d this build reads", mark.Type, mark.ID, mark.SchemaVersion, event.InputRefusedSchemaVersion)
	}
	if err := json.Unmarshal(mark.Payload, &p); err != nil {
		return "", fmt.Errorf("decode %s %s: %w", mark.Type, mark.ID, err)
	}
	if err := p.Validate(); err != nil {
		return "", fmt.Errorf("%s %s: %w", mark.Type, mark.ID, err)
	}
	if err := besideItsInput(input, mark, p.InputID, p.InputType); err != nil {
		return "", err
	}
	return p.Reason, nil
}

// processingFailureOf is why mark, a processing failure's, leaves the log's
// state unknown: never nil, since a failure recorded in full says that itself
// (ErrProcessingFailed).
func processingFailureOf(input, mark event.Envelope) error {
	var p event.InputProcessingFailedPayload
	if err := event.DecodeStrict(mark.Payload, &p); err != nil {
		return fmt.Errorf("decode %s %s: %w", mark.Type, mark.ID, err)
	}
	if err := p.Validate(); err != nil {
		return fmt.Errorf("%s %s: %w", mark.Type, mark.ID, err)
	}
	if err := besideItsInput(input, mark, p.InputID, p.InputType); err != nil {
		return err
	}
	return fmt.Errorf("%s %s: %w: the engine counted %s %s and then failed: %s", mark.Type, mark.ID, ErrProcessingFailed, p.InputType, p.InputID, p.Reason)
}

// besideItsInput refuses a mark naming another input than its group's.
func besideItsInput(input, mark event.Envelope, id, inputType string) error {
	if id != input.ID || inputType != input.Type {
		return fmt.Errorf("%s %s names input %s %s, but is recorded beside %s %s", mark.Type, mark.ID, inputType, id, input.Type, input.ID)
	}
	return nil
}
