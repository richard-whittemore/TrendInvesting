package journal_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func markOf(version uint32, payload string) journal.Entry {
	return journal.Entry{Kind: journal.KindDecision, Envelope: event.Envelope{ID: "input-refused:x", Type: event.InputRefusedEventType, SchemaVersion: version, Payload: json.RawMessage(payload)}}
}

// TestRefusalsReadsEachMarkBesideItsInput: a mark is read only as the refusal
// of the input its own group begins with; any other, and one that does not
// read, is damaged, and an input with no mark is not returned.
func TestRefusalsReadsEachMarkBesideItsInput(t *testing.T) {
	input := func(id, eventType string) journal.Entry {
		return journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: id, Type: eventType}}
	}
	other := journal.Entry{Kind: journal.KindDecision, Envelope: event.Envelope{ID: "d", Type: event.OrderReleasedEventType}}
	fill := input("fill:1", event.FillEventType)
	const good = `{"input_id":"fill:1","input_type":"execution.fill","reason":"already terminal"}`
	const failed = `{"input_id":"fill:1","input_type":"execution.fill","outcome":"processing_failed","reason":"no buys"}`
	for name, c := range map[string]struct {
		entries []journal.Entry
		at      int
		reason  string // of the refusal at position at
		damaged string // what Damaged says, "" for none
	}{
		"a mark after another decision": {entries: []journal.Entry{input("fill:0", event.FillEventType), fill, other, markOf(1, good)}, at: 1, reason: "already terminal"},
		"not an object":                 {entries: []journal.Entry{fill, markOf(1, `"x"`)}, damaged: "decode"},
		"null":                          {entries: []journal.Entry{fill, markOf(1, `null`)}, damaged: "input id is required"},
		"an unknown version":            {entries: []journal.Entry{fill, markOf(3, good)}, damaged: "schema version 3"},
		"another input's":               {entries: []journal.Entry{fill, input("fill:2", event.FillEventType), markOf(1, good)}, at: 1, damaged: "recorded beside"},
		"another type":                  {entries: []journal.Entry{input("fill:1", event.OrderLifecycleEventType), markOf(1, good)}, damaged: "recorded beside"},
		"damaged, then readable":        {entries: []journal.Entry{fill, markOf(3, good), markOf(1, good)}, damaged: "fill:1 carries more than one mark"},
		"readable, then damaged":        {entries: []journal.Entry{fill, markOf(1, good), markOf(3, good)}, damaged: "fill:1 carries more than one mark"},
		"refused twice":                 {entries: []journal.Entry{fill, markOf(1, good), markOf(1, good)}, damaged: "fill:1 carries more than one mark"},
		"counted, then failed":          {entries: []journal.Entry{fill, markOf(2, failed)}, damaged: "state needs investigation: the engine counted execution.fill fill:1 and then failed: no buys"},
		"refused, then failed":          {entries: []journal.Entry{fill, markOf(1, good), markOf(2, failed)}, damaged: "fill:1 carries more than one mark"},
		"failed, then refused":          {entries: []journal.Entry{fill, markOf(2, failed), markOf(1, good)}, damaged: "fill:1 carries more than one mark"},
		"failed, then damaged":          {entries: []journal.Entry{fill, markOf(2, failed), markOf(1, `"x"`)}, damaged: "fill:1 carries more than one mark"},
		"a failure with no outcome":     {entries: []journal.Entry{fill, markOf(2, good)}, damaged: "outcome"},
		"a failure with another field":  {entries: []journal.Entry{fill, markOf(2, strings.Replace(failed, "{", `{"x":1,`, 1))}, damaged: "decode"},
		"a failure of another input":    {entries: []journal.Entry{fill, input("fill:2", event.FillEventType), markOf(2, failed)}, at: 1, damaged: "recorded beside"},
		"no input before it":            {entries: []journal.Entry{markOf(1, good), fill}, damaged: "follows no input"},
	} {
		t.Run(name, func(t *testing.T) {
			got := journal.Refusals(c.entries)
			r, ok := got[c.at]
			if len(got) != 1 || !ok || r.Reason != c.reason {
				t.Fatalf("read %+v, want one refusal at %d for %q", got, c.at, c.reason)
			}
			if (r.Damaged != nil) != (c.damaged != "") || r.Damaged != nil && !strings.Contains(r.Damaged.Error(), c.damaged) {
				t.Errorf("damaged: %v, want %q", r.Damaged, c.damaged)
			}
			// Only a lone, readable processing-failure mark says the engine
			// counted the report; a second mark leaves that unknown.
			if counted := strings.Contains(c.damaged, "state needs investigation"); errors.Is(r.Damaged, journal.ErrProcessingFailed) != counted {
				t.Errorf("damaged: %v is under ErrProcessingFailed: %t, want %t", r.Damaged, !counted, counted)
			}
			if twice := strings.Contains(c.damaged, "more than one mark"); errors.Is(r.Damaged, journal.ErrMoreThanOneMark) != twice {
				t.Errorf("damaged: %v is under ErrMoreThanOneMark: %t, want %t", r.Damaged, !twice, twice)
			}
		})
	}
	if got := journal.Refusals([]journal.Entry{fill, other}); len(got) != 0 {
		t.Errorf("a log with no mark reads %+v", got)
	}
}

// TestRefusalsRefusesAMarkStatingAFieldTwice: a mark of either version whose
// payload states a top-level field twice, in any case, is damaged whichever
// copy reads: encoding/json keeps the last copy, so the reading would depend
// on order (ADR 0015, fail closed). A processing failure's mark stays under
// ErrProcessingFailed only when every copy of its input's identity names its
// own group's input; a refusal's never is.
func TestRefusalsRefusesAMarkStatingAFieldTwice(t *testing.T) {
	fill := journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: "fill:1", Type: event.FillEventType}}
	for name, c := range map[string]struct {
		version uint32
		payload string
		counted bool // under ErrProcessingFailed: every copy names its own input
	}{
		"refused, reason malformed then valid":  {1, `{"input_id":"fill:1","input_type":"execution.fill","reason":"","reason":"already terminal"}`, false},
		"refused, reason valid then malformed":  {1, `{"input_id":"fill:1","input_type":"execution.fill","reason":"already terminal","reason":""}`, false},
		"refused, input id another then own":    {1, `{"input_id":"fill:2","input_id":"fill:1","input_type":"execution.fill","reason":"already terminal"}`, false},
		"refused, reason under another case":    {1, `{"input_id":"fill:1","input_type":"execution.fill","Reason":"x","reason":"already terminal"}`, false},
		"failed, reason malformed then valid":   {2, `{"input_id":"fill:1","input_type":"execution.fill","outcome":"processing_failed","reason":"","reason":"no buys"}`, true},
		"failed, reason valid then malformed":   {2, `{"input_id":"fill:1","input_type":"execution.fill","outcome":"processing_failed","reason":"no buys","reason":""}`, true},
		"failed, outcome under another case":    {2, `{"input_id":"fill:1","input_type":"execution.fill","OUTCOME":"x","outcome":"processing_failed","reason":"no buys"}`, true},
		"failed, input id another then own":     {2, `{"input_id":"fill:2","input_id":"fill:1","input_type":"execution.fill","outcome":"processing_failed","reason":"no buys"}`, false},
		"failed, input id own then another":     {2, `{"input_id":"fill:1","input_id":"fill:2","input_type":"execution.fill","outcome":"processing_failed","reason":"no buys"}`, false},
		"failed, input id under another case":   {2, `{"INPUT_ID":"fill:2","input_id":"fill:1","input_type":"execution.fill","outcome":"processing_failed","reason":"no buys"}`, false},
		"failed, input type another then own":   {2, `{"input_id":"fill:1","input_type":"execution.order.lifecycle","input_type":"execution.fill","outcome":"processing_failed","reason":"no buys"}`, false},
		"failed, another input, reason twice":   {2, `{"input_id":"fill:2","input_type":"execution.fill","outcome":"processing_failed","reason":"a","reason":"no buys"}`, false},
		"failed, no input id, reason twice":     {2, `{"input_type":"execution.fill","outcome":"processing_failed","reason":"a","reason":"no buys"}`, false},
		"failed, not an object":                 {2, `nope`, false},
		"failed, cut off after a field":         {2, `{"input_id":"fill:1","input_id":"fill:1",`, false},
		"failed, cut off before a value":        {2, `{"input_id":"fill:1","input_id":`, false},
		"failed, cut off after both identities": {2, `{"input_id":"fill:1","input_id":"fill:1","input_type":"execution.fill"`, false},
		"failed, data after the object":         {2, `{"input_id":"fill:1","input_id":"fill:1","input_type":"execution.fill"} {}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			got := journal.Refusals([]journal.Entry{fill, markOf(c.version, c.payload)})
			r, ok := got[0]
			if len(got) != 1 || !ok || r.Reason != "" {
				t.Fatalf("read %+v, want one damaged refusal at 0", got)
			}
			if r.Damaged == nil || !strings.Contains(r.Damaged.Error(), "input-refused:x does not read as a mark stating each field once") {
				t.Errorf("damaged: %v, want it to name the mark and say it does not state each field once", r.Damaged)
			}
			if failed := errors.Is(r.Damaged, journal.ErrProcessingFailed); failed != c.counted {
				t.Errorf("damaged: %v, under ErrProcessingFailed %v, want %v", r.Damaged, failed, c.counted)
			}
		})
	}
}

// TestRefusalsNeverCountsAMarkThatIsNotJSON: a processing failure's mark whose
// payload is not one whole JSON value is plain damage, never counted, on either
// encoding/json decoder, even when every copy it states before the cut names
// its own input (ADR 0015; fail closed, AGENTS.md).
func TestRefusalsNeverCountsAMarkThatIsNotJSON(t *testing.T) {
	fill := journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: "fill:1", Type: event.FillEventType}}
	for name, payload := range map[string]string{
		"input id twice, cut off after both identities":   `{"input_id":"fill:1","input_id":"fill:1","input_type":"execution.fill"`,
		"input type twice, cut off after both identities": `{"input_id":"fill:1","input_type":"execution.fill","input_type":"execution.fill"`,
		"cut off after both identities and a space":       `{"input_id":"fill:1","input_id":"fill:1","input_type":"execution.fill" `,
	} {
		t.Run(name, func(t *testing.T) {
			if json.Valid([]byte(payload)) {
				t.Fatalf("payload %s is valid JSON; the case needs one that is not", payload)
			}
			got := journal.Refusals([]journal.Entry{fill, markOf(event.InputProcessingFailedVersion, payload)})
			if r := got[0]; r.Damaged == nil || errors.Is(r.Damaged, journal.ErrProcessingFailed) {
				t.Errorf("damaged: %v, want plain damage, not under ErrProcessingFailed", r.Damaged)
			}
		})
	}
}
