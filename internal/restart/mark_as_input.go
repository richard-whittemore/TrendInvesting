package restart

import (
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// markAsInput is the first refusal mark (strategy.input.refused, either
// version) entries records as an input rather than as a decision of its
// input's group; found is false when there is none. A mark is a decision of
// its input's group (ADR 0027, note of 2026-12-17, "a refused venue report
// is marked in the log"), so one recorded as an input marks nothing and the
// input it was meant to refuse reads as applied (journal.Refusals). The
// input ID it states decides nothing, so it is not read.
func markAsInput(entries []journal.Entry) (mark event.Envelope, found bool) {
	for _, entry := range entries {
		if entry.Kind == journal.KindInput && entry.Envelope.Type == event.InputRefusedEventType {
			return entry.Envelope, true
		}
	}
	return event.Envelope{}, false
}

// describeMarkAsInput says why mark, recorded as an input, cannot be read,
// naming its type and ID.
func describeMarkAsInput(mark event.Envelope) error {
	return fmt.Errorf("%s %s is recorded as an input, not among the decisions of the input it refuses, so whether the run applied that input is unknown; keep the adapter and engine stopped, leave the log unchanged and open an issue (docs/manual/restart.md, \"A refusal mark recorded as an input\")",
		mark.Type, mark.ID)
}

// checkAnyMarkAsInput refuses a reading of entries that holds any refusal
// mark recorded as an input, wherever it stands and whatever input ID it
// states. It is every approval reader's check (sale attempt, latch,
// incident, pending cash; approvalIndex) and the rebalance reading's, for a
// log of any strategy, a log whose strategy is missing, unreadable or
// unknown included, whatever its end state and whatever else it records:
// the report the mark was meant to refuse would read as counted, so a
// retirement could free the incident's one sale to be attempted twice, a
// sell the run held working could read as ended and the rebalance as none
// in progress (ADR 0019, amended 2026-10-15; ADR 0026, point 5; ADR 0027,
// note of 2026-12-17, "a refused venue report is marked in the log"; fail
// closed, AGENTS.md). Its refusal names logName, not the reading, as every
// reader shares it.
func checkAnyMarkAsInput(entries []journal.Entry, logName string) error {
	mark, found := markAsInput(entries)
	if !found {
		return nil
	}
	return fmt.Errorf("engine: %s cannot be read back: %w", logName, describeMarkAsInput(mark))
}
