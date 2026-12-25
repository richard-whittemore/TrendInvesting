package restart

import (
	"encoding/json"
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// markAsInput is the first refusal mark (strategy.input.refused, either
// version) entries records as an input rather than as a decision of the
// input it names, for which disputes reports true, with the input ID its
// payload states, "" when that cannot be read. A mark is a decision of its
// input's group (ADR 0027, note of 2026-12-17, "a refused venue report is
// marked in the log"), so one recorded as an input marks nothing: the group
// it names reads unmarked, and the input it disputes would be read as
// applied (journal.Refusals). found is false when there is none.
func markAsInput(entries []journal.Entry, disputes func(inputID string) bool) (mark event.Envelope, inputID string, found bool) {
	for _, entry := range entries {
		env := entry.Envelope
		if entry.Kind != journal.KindInput || env.Type != event.InputRefusedEventType {
			continue
		}
		var fields map[string]json.RawMessage
		var id string
		if json.Unmarshal(env.Payload, &fields) != nil || json.Unmarshal(fields["input_id"], &id) != nil {
			id = ""
		}
		if disputes(id) {
			return env, id, true
		}
	}
	return event.Envelope{}, "", false
}

// describeMarkAsInput says why mark, recorded as an input, cannot be read,
// naming it and the input ID it states.
func describeMarkAsInput(mark event.Envelope, inputID string) error {
	named := "no readable input ID"
	if inputID != "" {
		named = "input " + inputID
	}
	return fmt.Errorf("%s %s, which names %s, is recorded as an input, not among that input's decisions, so whether the run applied the input it disputes is unknown; keep the adapter and engine stopped, leave the log unchanged and open an issue (docs/manual/restart.md, \"A refusal mark recorded as an input\")",
		mark.Type, mark.ID, named)
}

// checkBoostMarkAsInput refuses a Boost reading of entries over a refusal
// mark recorded as an input that names a retirement, fill or order status
// the log records, or, while the log records any of them, names no input
// the log records (another mark is none) or none readably: read unmarked,
// that input could retire the incident's one sale back to 98% and free its
// attempt, so the sale could be attempted twice (ADR 0019, amended
// 2026-10-15; ADR 0027, note of 2026-12-17, "a refused venue report is
// marked in the log"; fail closed, AGENTS.md). A mark recorded as an input
// that names any other input the log records is left to the engine's start
// check, which refuses every such mark.
func checkBoostMarkAsInput(entries []journal.Entry, logName string) error {
	evidence, recorded := map[string]bool{}, map[string]bool{}
	for _, entry := range entries {
		switch env := entry.Envelope; {
		case entry.Kind != journal.KindInput, env.Type == event.InputRefusedEventType:
		case env.Type == event.OrderRetiredEventType, env.Type == event.FillEventType, env.Type == event.OrderLifecycleEventType:
			evidence[env.ID], recorded[env.ID] = true, true
		default:
			recorded[env.ID] = true
		}
	}
	mark, id, found := markAsInput(entries, func(id string) bool {
		return evidence[id] || ((id == "" || !recorded[id]) && len(evidence) != 0)
	})
	if !found {
		return nil
	}
	return fmt.Errorf("engine: the sale attempt in %s cannot be read back: %w", logName, describeMarkAsInput(mark, id))
}

// checkRebalanceMarkAsInput refuses RebalanceAtEnd's reading of entries
// over any refusal mark recorded as an input, for a log of any strategy, as
// that reading refuses every damaged mark: the report it disputes would be
// read as counted, so a sell the run held working could read as ended and
// the rebalance as none in progress (ADR 0026, point 5; ADR 0027, note of
// 2026-12-17, "a refused venue report is marked in the log"; fail closed,
// AGENTS.md). The engine and `operator approve` read a rebalance only from
// a log that reads as Momentum's (ReadEndState, CheckRebalanceInProgress),
// so a Boost log's approval is refused only as checkBoostMarkAsInput says.
func checkRebalanceMarkAsInput(entries []journal.Entry, logName string) error {
	mark, id, found := markAsInput(entries, func(string) bool { return true })
	if !found {
		return nil
	}
	return cannotReadBack(logName, describeMarkAsInput(mark, id))
}
