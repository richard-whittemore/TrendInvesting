package journal

import (
	"encoding/json"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// Refusal is what a log's mark says of one venue report
// (strategy.input.refused; docs/manual/engine.md, "A venue report the engine
// refuses").
type Refusal struct {
	// Reason is the run's refusal of the report, as it recorded it.
	Reason string
	// Damaged is set, and Reason empty, when the mark cannot be read or does
	// not name its own group's input, so whether the run counted the report is
	// unknown.
	Damaged error
}

// Refusals returns the refusals marked in entries, a log's committed records
// in recording order, by the position of the input each is recorded beside
// (a group is one input followed by its decisions, ADR 0027). A damaged mark
// with no input before it stands at its own position.
//
// Invariant: a reader counts nothing from a report returned here, and takes a
// Damaged one as a record it cannot read (ADR 0015; fail closed, AGENTS.md).
// An input not returned is judged by the reader's own rule, never taken as
// counted: a log of target-weight rules before 1.43.0 marks none. A mark an
// engine defect made after the report was counted (targetweight's
// Handler.Apply) is returned like any other, so its order reads as unfinished.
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
		reason, err := refusalOf(entries[input].Envelope, entry.Envelope)
		if out[input].Damaged == nil {
			out[input] = Refusal{Reason: reason, Damaged: err}
		}
	}
	return out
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
	if p.InputID != input.ID || p.InputType != input.Type {
		return "", fmt.Errorf("%s %s names input %s %s, but is recorded beside %s %s", mark.Type, mark.ID, p.InputType, p.InputID, input.Type, input.ID)
	}
	return p.Reason, nil
}
