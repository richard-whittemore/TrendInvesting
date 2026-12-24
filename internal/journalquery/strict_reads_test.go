package journalquery_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// TestARefusalOfAKillSwitchRefusesTheFile: a kill switch is an input the
// queries read but the engine never marks (docs/manual/engine.md, "A venue
// report the engine refuses"), so a mark beside one, whatever input type it
// names, refuses the whole file in both formats rather than standing as a
// refused report of a kind no view can describe.
func TestARefusalOfAKillSwitchRefusesTheFile(t *testing.T) {
	const id = "operator.kill-switch:DU0000000:2026-03-02T21:00:00Z"
	killed := identified(rec{journal.KindInput, event.KillSwitchEventType, event.KillSwitchSchemaVersion, wireAt,
		event.KillSwitchPayload{AccountID: "DU0000000", AsOf: wireAt, Engaged: true, Operator: "owner", Detail: "stop"}}, id)
	for _, named := range []string{event.KillSwitchEventType, event.FillEventType} {
		for format, js := range inBothFormats(t, limitFill("one", "buy", 3, 0, wireAt), killed, markOf(id, named)) {
			line := 3
			if format == "log" {
				line++
			}
			want := fmt.Sprintf("%s: line %d: refusal mark on unsupported input type at input line %d", format, line+1, line)
			for view, query := range allViews {
				tab, err := query(js, journalquery.Filter{})
				if err == nil || err.Error() != want || len(tab.Rows) != 0 {
					t.Errorf("%s/%s/%s: got %d rows and %v, want only %q", named, format, view, len(tab.Rows), err, want)
				}
			}
		}
	}
}

// TestAGroupedMarkOfAnUnknownVersionNamesItsInput: a refusal mark at a
// version this build does not read is refused (ADR 0015), and the error
// locates the mark and the input it is grouped with, as for any other mark
// it cannot read (docs/manual/journal-query.md, "Refused reports").
func TestAGroupedMarkOfAnUnknownVersionNamesItsInput(t *testing.T) {
	mark := dec(event.InputRefusedEventType, 3, wireAt, event.InputRefusedPayload{InputID: "e2", InputType: event.FillEventType, Reason: "for DU0000000"})
	for format, js := range inBothFormats(t, wireInput(), limitFill("one", "buy", 3, 0, wireAt), mark) {
		line := 3
		if format == "log" {
			line++
		}
		want := fmt.Sprintf("%s: line %d: unsupported refusal mark schema version after input line %d", format, line+1, line)
		for view, query := range allViews {
			if _, err := query(js, journalquery.Filter{}); err == nil || err.Error() != want {
				t.Errorf("%s/%s: %v, want %q", format, view, err, want)
			}
		}
	}
	// A mark before any input has no input to name.
	orphan := dec(event.InputRefusedEventType, 3, wireAt, event.InputRefusedPayload{InputID: "e0", InputType: event.FillEventType, Reason: "x"})
	js := []journalquery.Journal{load(t, "orphan", buildVersion(t, markVersion, orphan, wireInput()))}
	if _, err := journalquery.Orders(js, journalquery.Filter{}); err == nil || err.Error() != "orphan: line 2: unsupported refusal mark schema version" {
		t.Errorf("orphan: %v", err)
	}
}

// withDuplicate is r's payload as JSON with field stated a second time.
func withDuplicate(t *testing.T, r rec, field string) rec {
	t.Helper()
	raw, err := json.Marshal(r.payload)
	if err != nil {
		t.Fatal(err)
	}
	r.payload = json.RawMessage(string(raw[:len(raw)-1]) + `,"` + field + `":99}`)
	return r
}

// TestAFillStatingAFieldTwiceIsRefused: encoding/json keeps the last of two
// copies of a key, in any letter case, so a fill stating its quantity twice
// would count whichever came last. It is ambiguous evidence and is refused
// (ADR 0015, fail closed), in every view and both formats.
func TestAFillStatingAFieldTwiceIsRefused(t *testing.T) {
	turtle := rec{journal.KindInput, event.FillEventType, event.FillSchemaVersion, wireAt, event.FillPayload{
		FillID: "t1", ProposalID: "p-1", InstrumentID: "AAA", Kind: event.FillKindEntry, Direction: event.DirectionLong,
		Quantity: 3, Price: 2, Level: 2, FilledAt: wireAt}}
	for name, fill := range map[string]rec{
		"target-weight":        withDuplicate(t, limitFill("one", "buy", 3, 0, wireAt), "quantity"),
		"target-weight, cased": withDuplicate(t, limitFill("one", "buy", 3, 0, wireAt), "Quantity"),
		"fractional":           withDuplicate(t, scaledFill("I", "one", "buy", 30000, 10000, wireAt), "quantity"),
		"turtle":               withDuplicate(t, turtle, "quantity"),
	} {
		for format, raw := range map[string][]byte{
			"journal": build(t, wireInput(), fill),
			"log":     buildLogVersion(t, "s", false, wireInput(), fill),
		} {
			js := []journalquery.Journal{load(t, format, raw)}
			for view, query := range allViews {
				if _, err := query(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "more than once") {
					t.Errorf("%s/%s/%s: %v, want the fill refused for stating a field twice", name, format, view, err)
				}
			}
		}
	}
}

// TestAnUnsupportedQuantityScaleMasksTheAccount: an account number never
// leaves journal-query's errors unmasked (docs/live-trading/lessons-2026-10.md
// L12), even one stated by a record the queries otherwise pass over.
func TestAnUnsupportedQuantityScaleMasksTheAccount(t *testing.T) {
	unknown := rec{journal.KindInput, "test.unknown", 1, wireAt, json.RawMessage(`{"account_id":"DU0000000","quantity_scale":7}`)}
	js := []journalquery.Journal{load(t, "j", build(t, wireInput(), unknown))}
	for view, query := range aggregationViews {
		_, err := query(js, journalquery.Filter{})
		if err == nil || !strings.Contains(err.Error(), "unsupported quantity scale 7") || strings.Contains(err.Error(), "DU0000000") ||
			!strings.Contains(err.Error(), "…00") {
			t.Errorf("%s: %v, want the scale refused with the account masked", view, err)
		}
	}
}
