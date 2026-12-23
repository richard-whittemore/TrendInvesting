package journalquery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// recordsRefusals follows the adapter's _records_refusals (ADR 0016,
// event.InputRefusedEventType). Only Boost and Momentum from 1.43.0
// record every refusal. An unreadable version proves nothing.
func recordsRefusals(version string) bool {
	strategy, rules, _, err := event.DecomposeStrategyVersion(version)
	if err != nil || (strategy != event.TargetWeightStrategyBoost && strategy != event.TargetWeightStrategyMomentum) {
		return false
	}
	parts := strings.Split(rules, ".")
	if len(parts) != 3 {
		return false
	}
	major, e1 := strconv.ParseUint(parts[0], 10, 64)
	minor, e2 := strconv.ParseUint(parts[1], 10, 64)
	_, e3 := strconv.ParseUint(parts[2], 10, 64)
	return e1 == nil && e2 == nil && e3 == nil && (major > 1 || major == 1 && minor >= 43)
}

type fillEvidence struct {
	marks    map[int]journal.Refusal
	recorded bool
	// unpaired is why a mark cannot be paired with the report it refuses,
	// naming the first such record, or nil. It outranks failed: a journal
	// holding both cannot say whether the engine counted a report.
	unpaired error
	// failed is the first mark under journal.ErrProcessingFailed, a single
	// processing failure paired with its own report, or nil.
	failed error
}

// fillOutcomes pairs marks before filtering or collapsing redeliveries.
// If a mark names the wrong input, even the unmarked report it names may
// have been refused. No unmarked fill in that file can prove acceptance.
// Account numbers in either verdict are masked (ADR 0028).
func fillOutcomes(j Journal) fillEvidence {
	var entries []journal.Entry
	version := j.Header.StrategyVersion
	if j.Recovery != nil {
		entries = j.Recovery.Entries
		version = j.LogHeader.StrategyVersion
	} else {
		entries = make([]journal.Entry, len(j.Records))
		for i, r := range j.Records {
			entries[i] = journal.Entry{Kind: r.Kind, Envelope: r.Envelope}
		}
	}
	evidence := fillEvidence{marks: journal.Refusals(entries)}
	// Refusals reads only decisions. A mark filed as an input cannot
	// establish which report was refused (ADR 0027).
	input := -1
	for i, entry := range entries {
		if entry.Kind == journal.KindInput {
			input = i
		}
		var damage error
		if entry.Kind != journal.KindDecision && entry.Envelope.Type == event.InputRefusedEventType {
			damage = fmt.Errorf("record %d: %s %s is recorded as an input, so which report it refuses is not known", j.Records[i].Sequence, entry.Envelope.Type, entry.Envelope.ID)
		} else if entry.Envelope.Type == event.InputRefusedEventType && (repeatsAField(entry.Envelope.Payload) ||
			entry.Envelope.SchemaVersion == event.InputRefusedSchemaVersion && statesAnOutcome(entry.Envelope.Payload)) {
			damage = fmt.Errorf("record %d: %s %s states one of its fields twice, or an outcome its version has not, so which report it refuses, and how, is not known", j.Records[i].Sequence, entry.Envelope.Type, entry.Envelope.ID)
			// journal.Refusals read this mark as a plain verdict on the
			// input before it; no report may print that verdict (fail
			// closed, AGENTS.md; ADR 0027).
			if input >= 0 {
				evidence.marks[input] = journal.Refusal{Damaged: damage}
			}
		} else if mark, marked := evidence.marks[i]; marked && mark.Damaged != nil {
			damage = fmt.Errorf("record %d: %w", j.Records[i].Sequence, mark.Damaged)
		}
		switch {
		case damage == nil:
		case errors.Is(damage, journal.ErrProcessingFailed):
			if evidence.failed == nil {
				evidence.failed = masked{damage}
			}
		case evidence.unpaired == nil:
			evidence.unpaired = masked{damage}
		}
	}
	evidence.recorded = evidence.unpaired == nil && evidence.failed == nil && recordsRefusals(version)
	return evidence
}

// masked is err with every account number in its text masked; errors.Is and
// errors.As still see err (ADR 0028).
type masked struct{ err error }

func (m masked) Error() string { return maskAccounts(m.err.Error()) }
func (m masked) Unwrap() error { return m.err }

// repeatsAField is whether payload, a refusal mark, states a top-level field
// twice under Unicode simple case folding (strings.EqualFold), the rule
// encoding/json matches keys by. The JSON decoders keep the last of two
// equal keys, so such a mark could name one input and be read as another's
// refusal; it is damaged instead (fail closed, AGENTS.md; ADR 0027). The
// payload is valid JSON (event.Envelope.Validate); one that is not an object
// is left to the mark's own decoding, which refuses it.
func repeatsAField(payload []byte) bool {
	keys := topLevelKeys(payload)
	for i := range keys {
		for _, earlier := range keys[:i] {
			if strings.EqualFold(keys[i], earlier) {
				return true
			}
		}
	}
	return false
}

// statesAnOutcome is whether payload, a refusal mark, has an outcome field.
// A version 1 mark has none (event.InputRefusedPayload), and its decoding
// ignores one, so a version 1 mark stating one is damaged rather than read
// as a plain refusal (fail closed, AGENTS.md; ADR 0027).
func statesAnOutcome(payload []byte) bool {
	for _, key := range topLevelKeys(payload) {
		if strings.EqualFold(key, "outcome") {
			return true
		}
	}
	return false
}

// topLevelKeys is the keys of payload's top-level object, in order, or none
// when payload is not an object.
func topLevelKeys(payload []byte) []string {
	d := json.NewDecoder(bytes.NewReader(payload))
	if t, _ := d.Token(); t != json.Delim('{') {
		return nil
	}
	var keys []string
	for d.More() {
		// In valid JSON an object's member is a string key and a value.
		t, _ := d.Token()
		key, _ := t.(string)
		keys = append(keys, key)
		var value json.RawMessage
		_ = d.Decode(&value)
	}
	return keys
}
