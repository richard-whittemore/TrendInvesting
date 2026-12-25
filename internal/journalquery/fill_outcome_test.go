package journalquery_test

import (
	"encoding/json"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

func refusedFill(id string) rec {
	return dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
		event.InputRefusedPayload{InputID: id, InputType: event.FillEventType, Reason: "already terminal"})
}

// A refused partial fill must not complete another order on the same stock
// and side (ADR 0027, "A venue report the engine refuses" in docs/manual/engine.md).
func TestFillsDistinguishOutcomesWithoutIdentifiers(t *testing.T) {
	release := func(id string) rec {
		p := event.OrderReleasedPayload{AccountID: "I", ClientOrderID: id, PlanID: "plan-" + id, Tag: "t", InstrumentID: "AAA",
			Side: "buy", Quantity: 5, LimitPrice: 2.5, Mode: "paper", Send: true, Figures: cashFigures}
		return dec(event.OrderReleasedEventType, p.SchemaVersion(), wireAt, p)
	}
	records := []rec{wireInput(), release("c-one"), release("c-two"),
		limitFill("one", "buy", 3, 0, wireAt), limitFill("two", "buy", 2, 0, wireAt), refusedFill("e5")}
	const version = "momentum/1.45.0+test"
	for name, data := range map[string][]byte{
		"log":     buildLogVersion(t, version, false, records...),
		"journal": buildVersion(t, version, records...),
	} {
		t.Run(name, func(t *testing.T) {
			fills, err := journalquery.Fills([]journalquery.Journal{load(t, name, data)}, journalquery.Filter{})
			if err != nil || len(fills.Rows) != 2 {
				t.Fatalf("fills: %v %v", fills.Rows, err)
			}
			for row, want := range []string{"accepted", "refused"} {
				if got := cell(fills, row, "engine"); got != want {
					t.Errorf("row %d engine = %q, want %q", row, got, want)
				}
				for _, column := range []string{"client_order_id", "fill_id", "quantity", "reason"} {
					if got := cell(fills, row, column); got != "(withheld)" {
						t.Errorf("row %d %s = %q, want it withheld", row, column, got)
					}
				}
			}
		})
	}
}

// A refusal belongs only to its own input. A redelivery may have a different
// outcome even though the execution ID is the same (journal.Refusals).
func TestFillsKeepRefusalsSeparateFromRedeliveries(t *testing.T) {
	fill := limitFill("one", "buy", 3, 0, wireAt)
	data := buildLogVersion(t, "boost/1.43.0+test", false, fill, refusedFill("e1"), fill, fill)
	fills, err := journalquery.Fills([]journalquery.Journal{load(t, "log", data)}, journalquery.Filter{})
	if err != nil || len(fills.Rows) != 2 || cell(fills, 0, "engine") != "refused" || cell(fills, 1, "engine") != "accepted" || cell(fills, 1, "seq") != "3" {
		t.Fatalf("want the refusal and one accepted execution, got %v %v", fills.Rows, err)
	}
}

func TestFillsNeverInferAcceptanceFromUncertainEvidence(t *testing.T) {
	first := limitFill("one", "buy", 3, 0, wireAt)
	second := limitFill("two", "buy", 2, 0, wireAt)
	misplaced := refusedFill("e1")
	misplaced.kind = journal.KindInput
	for name, data := range map[string][]byte{
		"mark recorded as an input":    buildLogVersion(t, "boost/1.45.0+test", false, first, misplaced),
		"before marks":                 buildLogVersion(t, "momentum/1.42.0+test", false, first),
		"unknown rules":                buildLogVersion(t, "boost/1.45.x+test", false, first),
		"short rules version":          buildLogVersion(t, "boost/1.45+test", false, first),
		"another strategy":             buildLogVersion(t, "turtle/1.45.0+test", false, first),
		"mark names a different input": buildLogVersion(t, "boost/1.45.0+test", false, first, second, refusedFill("e1")),
	} {
		t.Run(name, func(t *testing.T) {
			fills, err := journalquery.Fills([]journalquery.Journal{load(t, name, data)}, journalquery.Filter{})
			if err != nil || len(fills.Rows) == 0 {
				t.Fatalf("fills: %v %v", fills.Rows, err)
			}
			for row := range fills.Rows {
				if got := cell(fills, row, "engine"); got != "not recorded" {
					t.Errorf("row %d engine = %q, want not recorded", row, got)
				}
			}
		})
	}
}

// TestAMarkWhosePayloadDoesNotReadIsNotReadStrictly: a known-version mark
// whose payload is not valid JSON is refused at once, never read field by
// field without end (fail closed, AGENTS.md; ADR 0027).
func TestAMarkWhosePayloadDoesNotReadIsNotReadStrictly(t *testing.T) {
	for _, version := range []uint32{event.InputRefusedSchemaVersion, event.InputProcessingFailedVersion} {
		mark := event.Envelope{Type: event.InputRefusedEventType, SchemaVersion: version, CausationID: "in", Payload: json.RawMessage(`{!`)}
		if why := journalquery.UndeclaredMark(mark, "in"); why == "" {
			t.Errorf("version %d: a payload that does not read is read strictly", version)
		}
	}
}

// TestAMarkThatStatesADeclaredFieldTwiceIsNotReadStrictly: UndeclaredMark
// takes an envelope from any caller, not only the shared reader, so a
// known-version mark stating a declared field twice is named as such in
// both mark versions (fail closed, ADR 0027, "How it is read").
func TestAMarkThatStatesADeclaredFieldTwiceIsNotReadStrictly(t *testing.T) {
	for version, payload := range map[uint32]string{
		event.InputRefusedSchemaVersion:    `{"input_id":"in","input_type":"t","reason":"a","reason":"b"}`,
		event.InputProcessingFailedVersion: `{"input_id":"in","input_type":"t","outcome":"o","reason":"a","outcome":"p"}`,
	} {
		mark := event.Envelope{Type: event.InputRefusedEventType, SchemaVersion: version, CausationID: "in", Payload: json.RawMessage(payload)}
		if why := journalquery.UndeclaredMark(mark, "in"); why != "states a field twice" {
			t.Errorf("version %d: UndeclaredMark = %q, want states a field twice", version, why)
		}
	}
}
