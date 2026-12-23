package journalquery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	// failureMarked is whether the file holds any mark at
	// event.InputProcessingFailedVersion, paired or not.
	failureMarked bool
}

// fillOutcomes pairs marks before filtering or collapsing redeliveries.
// If a mark names the wrong input, even the unmarked report it names may
// have been refused. No unmarked fill in that file can prove acceptance.
// Neither verdict prints any text the mark recorded (withheldMark).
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
	for _, entry := range entries {
		if entry.Envelope.Type == event.InputRefusedEventType && entry.Envelope.SchemaVersion == event.InputProcessingFailedVersion {
			evidence.failureMarked = true
		}
	}
	// Refusals reads only decisions. A mark filed as an input cannot
	// establish which report was refused (ADR 0027).
	input := -1
	for i, entry := range entries {
		if entry.Kind == journal.KindInput {
			input = i
		}
		seq := j.Records[i].Sequence
		var damage error
		if entry.Kind != journal.KindDecision && entry.Envelope.Type == event.InputRefusedEventType {
			damage = fmt.Errorf("record %d: a refusal mark is recorded as an input, so which report it refuses is not known", seq)
		} else if why := undeclared(entry.Envelope, entries, input); why != "" {
			damage = fmt.Errorf("record %d: the refusal mark %s, so which report it refuses, and how, is not known", seq, why)
			// journal.Refusals may have read this mark as a plain verdict on
			// the input before it; no report may print that verdict (fail
			// closed, AGENTS.md; ADR 0027).
			if input >= 0 {
				evidence.marks[input] = journal.Refusal{Damaged: damage}
			}
		} else if mark, marked := evidence.marks[i]; marked && mark.Damaged != nil {
			damage = withheldMark{seq: seq, input: entry.Envelope.ID, err: mark.Damaged}
		}
		switch {
		case damage == nil:
		case errors.Is(damage, journal.ErrProcessingFailed):
			if evidence.failed == nil {
				evidence.failed = damage
			}
		case evidence.unpaired == nil:
			evidence.unpaired = damage
		}
	}
	evidence.recorded = evidence.unpaired == nil && evidence.failed == nil && recordsRefusals(version)
	return evidence
}

// withheldMark is a mark journal.Refusals could not read, or read as a
// processing failure, naming only its record and the input it follows: its
// text quotes what the mark recorded, which can name another account in any
// form, so it is never printed (docs/manual/journal-query.md, "Refused
// reports"; ADR 0028). errors.Is and errors.As still see err.
type withheldMark struct {
	seq   uint64
	input string
	err   error
}

func (w withheldMark) Error() string {
	if errors.Is(w.err, journal.ErrProcessingFailed) {
		// The sentinel's own words, never the mark's.
		return fmt.Sprintf("record %d: %v: the refusal mark on input %s says the engine counted it and then failed (its text withheld)", w.seq, journal.ErrProcessingFailed, w.input)
	}
	return fmt.Sprintf("record %d: the refusal mark on input %s is damaged (its text withheld), so which report it refuses, and how, is not known", w.seq, w.input)
}
func (w withheldMark) Unwrap() error { return w.err }

// markFields is each mark version's declared fields, in the case they are
// recorded in (event.InputRefusedPayload, event.InputProcessingFailedPayload).
var markFields = map[uint32][]string{
	event.InputRefusedSchemaVersion:    {"input_id", "input_type", "reason"},
	event.InputProcessingFailedVersion: {"input_id", "input_type", "outcome", "reason"},
}

// undeclared is why mark, a refusal mark, is not read strictly, or "": a
// field its version does not declare (in any other case too), a field stated
// twice, or an envelope naming no causing input or another than the one it
// follows (the engine stamps the input's ID, replay.Stamp). It quotes none
// of the mark's text (withheldMark). The JSON decoders match keys ignoring
// case and keep the last of two, so any such mark is damaged rather than read as a verdict (fail
// closed, AGENTS.md; ADR 0027). A version this build does not read, or a
// payload that is not an object, is left to journal.Refusals, which refuses
// it.
func undeclared(mark event.Envelope, entries []journal.Entry, input int) string {
	declared, known := markFields[mark.SchemaVersion]
	if mark.Type != event.InputRefusedEventType || !known {
		return ""
	}
	seen := map[string]bool{}
	for _, key := range topLevelKeys(mark.Payload) {
		if !slices.Contains(declared, key) {
			return "states a field its version does not declare"
		}
		if seen[key] {
			return "states a field twice"
		}
		seen[key] = true
	}
	if input >= 0 && mark.CausationID != entries[input].Envelope.ID {
		if mark.CausationID == "" {
			return fmt.Sprintf("names no cause, not the input %s it follows", entries[input].Envelope.ID)
		}
		// The cause it names is the mark's own text, so it is not quoted.
		return fmt.Sprintf("names another cause than the input %s it follows", entries[input].Envelope.ID)
	}
	return ""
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
