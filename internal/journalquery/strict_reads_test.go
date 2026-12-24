package journalquery_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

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

// TestAnUnsupportedQuantityScaleMasksTheAccount: an error naming an account
// masks its number (docs/live-trading/lessons-2026-10.md L12), even one stated
// by a record the queries otherwise pass over.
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

// firstKeyTwice is r's payload as JSON with its first key stated again, with
// the same value, at the end: it decodes to the same payload, so only the
// repetition can refuse it.
func firstKeyTwice(t *testing.T, r rec) rec {
	t.Helper()
	raw, ok := r.payload.(json.RawMessage)
	if !ok {
		var err error
		if raw, err = json.Marshal(r.payload); err != nil {
			t.Fatal(err)
		}
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("payload %s is not an object", raw)
	}
	key, err := d.Token()
	if err != nil {
		t.Fatal(err)
	}
	var value json.RawMessage
	if err := d.Decode(&value); err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimRight(string(raw), " \t\r\n")
	r.payload = json.RawMessage(trimmed[:len(trimmed)-1] + `,"` + key.(string) + `":` + string(value) + "}")
	return r
}

// TestEveryPayloadStatingAKeyTwiceIsRefused: the rule for fills holds for
// every payload the queries read (ADR 0015, fail closed): encoding/json would
// keep the last copy.
func TestEveryPayloadStatingAKeyTwiceIsRefused(t *testing.T) {
	d := at(time.March, 2)
	released := event.OrderReleasedPayload{AccountID: "I", ClientOrderID: "c1", PlanID: "p", Tag: "t", InstrumentID: "AAA", Side: "sell",
		Quantity: 5, LimitPrice: 2.5, Mode: "paper", Send: true, Figures: cashFigures}
	for name, r := range map[string]rec{
		"approval": {journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, d, event.OperatorRunApprovedPayload{
			AccountID: "A", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
			ApprovedBy: "owner", ApprovedAt: d, Boost: event.BoostStateInForce{Latched: new(true)},
		}},
		"planned":          dec(event.OrderPlannedEventType, 1, d, plannedPayload("AAA", "buy")),
		"released":         dec(event.OrderReleasedEventType, released.SchemaVersion(), d, released),
		"refused":          engineWire(t, "order-refused.json"),
		"sale withheld":    engineWire(t, "sale-withheld.json"),
		"skipped":          engineWire(t, "order-skipped.json"),
		"limit lifecycle":  limitLifecycle(d),
		"retired":          retiredRec(retiredPayload(5, 0, d)),
		"symbol change":    symbolChange("AAA", "BBB", d),
		"engine state":     dec(event.EngineStateEventType, event.EngineStateScopedVersion, d, event.EngineStatePayload{State: "halted", Reason: "risk-limit-breached", Detail: "x"}),
		"kill switch":      operatorWire(t, "kill-switch.json"),
		"clearance":        operatorWire(t, "rebalance-cleared.json"),
		"split":            split("AAA", 0, d),
		"delisting":        delisting("AAA", d),
		"cash in lieu":     cashInLieu("AAA", "e1", 3, d),
		"delisting exit":   delistingExit(t, "c", "AAA", 3, d),
		"snapshot":         cashSnap(d),
		"positions":        snap(d),
		"turtle lifecycle": {journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleSchemaVersion, d, event.OrderLifecyclePayload{InstrumentID: "AAA", OrderID: "o1", Status: "submitted", Tag: "t", Quantity: 1, StopPrice: 2, OccurredAt: d}},
	} {
		js := []journalquery.Journal{load(t, "j", build(t, wireInput(), firstKeyTwice(t, r)))}
		for view, query := range allViews {
			if _, err := query(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "more than once") {
				t.Errorf("%s/%s: %v, want the payload refused for stating a key twice", name, view, err)
			}
		}
	}
}

// TestALineStatingAKeyTwiceIsRefused: a record line or its envelope stating
// a key twice (two payloads, say) verifies on the copy encoding/json kept, so
// it is refused as ambiguous in both formats (ADR 0015, fail closed; the
// durable reader's Envelope.Ambiguity).
func TestALineStatingAKeyTwiceIsRefused(t *testing.T) {
	fill := limitFill("one", "buy", 3, 0, wireAt)
	for name, mutate := range map[string]func(string) string{
		"payload": func(line string) string {
			return strings.Replace(line, `"envelope":{`, `"envelope":{"payload":{"quantity":99,"account_id":"I"},`, 1)
		},
		"kind": func(line string) string { return strings.Replace(line, "{", `{"kind":"decision",`, 1) },
	} {
		for format, raw := range map[string][]byte{
			"journal": build(t, wireInput(), fill),
			"log":     buildLogVersion(t, "s", false, wireInput(), fill),
		} {
			lines := strings.Split(string(raw), "\n")
			found := false
			for i, line := range lines {
				if strings.Contains(line, `"fill_id":"one"`) {
					lines[i], found = mutate(line), true
				}
			}
			if !found {
				t.Fatalf("%s: no fill line in %s", format, raw)
			}
			j, err := journalquery.Load(format, []byte(strings.Join(lines, "\n")))
			if err != nil {
				continue // refused whole, which is stricter still
			}
			for view, query := range allViews {
				if _, err := query([]journalquery.Journal{j}, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "more than once") {
					t.Errorf("%s/%s/%s: %v, want the line refused as ambiguous", name, format, view, err)
				}
			}
		}
	}
}

// TestARepeatedQuantityScaleIsRefused: the scale preflight reads every
// record, so a repeated quantity_scale, which would leave the last copy to
// decide, is refused (ADR 0015; ADR 0026 D7-F).
func TestARepeatedQuantityScaleIsRefused(t *testing.T) {
	for name, payload := range map[string]string{
		"same case":    `{"account_id":"I","quantity_scale":7,"quantity_scale":0}`,
		"another case": `{"account_id":"I","Quantity_Scale":7,"quantity_scale":10000}`,
	} {
		unknown := rec{journal.KindInput, "test.unknown", 1, wireAt, json.RawMessage(payload)}
		js := []journalquery.Journal{load(t, "j", build(t, wireInput(), unknown))}
		for view, query := range aggregationViews {
			if _, err := query(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "record 2") || !strings.Contains(err.Error(), "quantity_scale") {
				t.Errorf("%s/%s: %v, want the repeated scale refused", name, view, err)
			}
		}
	}
}

// TestErrorsNamingAnAccountMaskIt: every journal-query error that names an
// account masks its number (docs/live-trading/lessons-2026-10.md L12).
func TestErrorsNamingAnAccountMaskIt(t *testing.T) {
	const id = "DU0000000"
	d := at(time.March, 2)
	unknownView := snap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 11})
	p := unknownView.payload.(event.AccountPositionsSnapshotPayload)
	p.AccountID = id
	unknownView.payload = p
	for name, c := range map[string]struct {
		recs []rec
		want string
	}{
		"mixed scales": {[]rec{scaledFill(id, "f", "buy", 1, 10000, d), scaledSnapshot(id, 1, 0, d)}, "mixed quantity scales"},
		"upcast":       {[]rec{scaledSnapshot(id, -1, 0, d), scaledSnapshot(id, 10000, 10000, d)}, "cannot upcast"},
		"split view":   {[]rec{unknownView, split("AAA", 0, at(time.March, 3))}, "does not show whether"},
		"split ticks":  {[]rec{scaledSnapshot(id, 1, 10000, at(time.January, 1)), split("AAA", 0, at(time.March, 3)), scaledFill(id, "f-1", "sell", 1, 10000, at(time.March, 4))}, "the split of AAA in account"},
	} {
		_, err := journalquery.Positions([]journalquery.Journal{load(t, "j", build(t, c.recs...))}, journalquery.Filter{})
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "<account …00>") {
			t.Errorf("%s: %v, want %q with the account masked", name, err, c.want)
		}
	}
}
