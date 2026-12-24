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
// A mark beside an input the engine never marks refuses every view
// (docs/manual/engine.md, "A venue report the engine refuses"). Only line
// positions identify the mark and input (docs/manual/journal-query.md, "Refused reports").
func fillOutcomes(j Journal) (fillEvidence, error) {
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
	input := -1
	for i, entry := range entries {
		if entry.Kind == journal.KindInput {
			input = i
		}
		if entry.Envelope.Type != event.InputRefusedEventType {
			continue
		}
		if entry.Envelope.SchemaVersion == event.InputProcessingFailedVersion {
			evidence.failureMarked = true
		}
		// Refusals indexes verdicts by input. Diagnose the decision itself,
		// including an orphan or a mark filed as an input (ADR 0027).
		line := j.markedLines[i]
		var damage error
		switch {
		case entry.Kind != journal.KindDecision:
			damage = fmt.Errorf("line %d: a refusal mark is recorded as an input", line)
		case input < 0:
			damage = fmt.Errorf("line %d: the refusal mark has no preceding input", line)
		case !event.RecordsRefusal(entries[input].Envelope.Type):
			return fillEvidence{}, fmt.Errorf("%s: line %d: refusal mark on unsupported input type at input line %d", j.Name, line, j.markedLines[input])
		default:
			cause := j.markedLines[input]
			mark := evidence.marks[input]
			if why := UndeclaredMark(entry.Envelope, entries[input].Envelope.ID); why != "" {
				damage = fmt.Errorf("line %d: the refusal mark after input line %d %s", line, cause, why)
				evidence.marks[input] = journal.Refusal{Damaged: damage}
			} else if mark.Damaged != nil {
				message := fmt.Sprintf("line %d: the refusal mark after input line %d is damaged", line, cause)
				if errors.Is(mark.Damaged, journal.ErrProcessingFailed) {
					message = fmt.Sprintf("line %d: %v: the engine counted input line %d and then failed", line, journal.ErrProcessingFailed, cause)
				}
				damage = withheldError{message, mark.Damaged}
			}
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
	return evidence, nil
}

// markFields is each mark version's declared fields, in the case they are
// recorded in (event.InputRefusedPayload, event.InputProcessingFailedPayload).
var markFields = map[uint32][]string{
	event.InputRefusedSchemaVersion:    {"input_id", "input_type", "reason"},
	event.InputProcessingFailedVersion: {"input_id", "input_type", "outcome", "reason"},
}

// UndeclaredMark is why mark, a refusal mark, is not read strictly, or "": a
// field its version does not declare (in any other case too), a field stated
// twice, or an envelope naming no causing input or another than the one it
// follows (the engine stamps the input's ID, replay.Stamp). It quotes none
// of the mark's text (ADR 0028). A payload that is not valid JSON is not
// read strictly either. A version this build does not read returns "" with
// neither its fields nor its cause checked, so a caller that must place
// every mark checks the cause itself. The JSON decoders match keys ignoring
// case and keep the last of two, so any such mark is damaged rather than read as a verdict (fail
// closed, AGENTS.md; ADR 0027). A version this build does not read, or a
// payload that is not an object, is left to journal.Refusals, which refuses
// it.
func UndeclaredMark(mark event.Envelope, inputID string) string {
	declared, known := markFields[mark.SchemaVersion]
	if !known {
		return ""
	}
	if !json.Valid(mark.Payload) {
		return "states a payload that does not read"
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
	if mark.CausationID != inputID {
		if mark.CausationID == "" {
			return "names no cause"
		}
		// The cause it names is the mark's own text, so it is not quoted.
		return "names another cause"
	}
	return ""
}

// topLevelKeys is the keys of payload's top-level object, in order, or none
// when payload is not an object. payload must be valid JSON.
func topLevelKeys(payload []byte) []string {
	d := json.NewDecoder(bytes.NewReader(payload))
	if t, _ := d.Token(); t != json.Delim('{') {
		return nil
	}
	var keys []string
	for d.More() {
		// In valid JSON an object's member is a string key and a value; the
		// caller reads only a payload json.Valid accepts, so each step
		// advances and the walk ends.
		t, _ := d.Token()
		key, _ := t.(string)
		keys = append(keys, key)
		var value json.RawMessage
		_ = d.Decode(&value)
	}
	return keys
}
