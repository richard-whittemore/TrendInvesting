package journalquery

import (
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
	// naming the first such record, or nil.
	unpaired error
}

// fillOutcomes pairs marks before filtering or collapsing redeliveries.
// If a mark names the wrong input, even the unmarked report it names may
// have been refused. No unmarked fill in that file can prove acceptance.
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
	marks := journal.Refusals(entries)
	// Refusals reads only decisions. A mark filed as an input cannot
	// establish which report was refused (ADR 0027).
	for i, entry := range entries {
		if entry.Kind != journal.KindDecision && entry.Envelope.Type == event.InputRefusedEventType {
			return fillEvidence{marks: marks, unpaired: fmt.Errorf("record %d: %s %s is recorded as an input, so which report it refuses is not known", j.Records[i].Sequence, entry.Envelope.Type, entry.Envelope.ID)}
		}
		if mark, marked := marks[i]; marked && mark.Damaged != nil {
			return fillEvidence{marks: marks, unpaired: fmt.Errorf("record %d: %w", j.Records[i].Sequence, mark.Damaged)}
		}
	}
	return fillEvidence{marks: marks, recorded: recordsRefusals(version)}
}
