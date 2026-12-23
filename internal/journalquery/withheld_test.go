package journalquery_test

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

var allViews = map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
	"fills": journalquery.Fills, "orders": journalquery.Orders, "operator": journalquery.Operator, "refusals": journalquery.Refusals,
	"positions": journalquery.Positions, "totals": journalquery.Totals, "reconcile": journalquery.Reconcile,
}

func identified(r rec, id string) rec {
	r.payload = stamped{id: id, payload: r.payload}
	return r
}

// The producer can embed an account in the envelope ID itself (operator.record,
// ADR 0028). Only file positions identify reports in a marked file.
func TestRefusedEnvelopeIDsGiveWayToFileLines(t *testing.T) {
	const clearance = "operator.rebalance.cleared:DU0000000:2026-03-02T21:00:00Z"
	const retirement = "order-retired:tw-DU0000000:session:0"
	cleared := rec{journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, wireAt,
		event.RebalanceClearedPayload{AccountID: "DU0000000", AsOf: wireAt, DecisionID: "d", ClientOrderIDs: []string{"c"}, Operator: "owner", Detail: "detail"}}
	recs := []rec{identified(cleared, clearance), markOf(clearance, cleared.typ),
		identified(retiredRec(retiredPayload(5, 0, wireAt)), retirement), markOf(retirement, event.OrderRetiredEventType),
		identified(limitFill("sale", "sell", 3, 0, wireAt), "fill:DU0000000"), markOf("fill:DU0000000", event.FillEventType)}
	data := buildVersion(t, markVersion, recs...)
	for name, c := range map[string]struct {
		data  []byte
		lines []int
	}{
		"journal": {data, []int{2, 4, 6}},
		"blank":   {bytes.Replace(data, []byte("\n"), []byte("\n \t\n"), 1), []int{3, 5, 7}},
		"log":     {buildLogVersion(t, markVersion, false, recs...), []int{2, 5, 8}},
	} {
		js := []journalquery.Journal{load(t, name, c.data)}
		for view, indexes := range map[string][]int{"operator": {0}, "orders": {1}, "fills": {2}, "refusals": {0, 1, 2}} {
			tab, err := allViews[view](js, journalquery.Filter{})
			if err != nil || len(tab.Rows) != len(indexes) {
				t.Fatalf("%s/%s: %v %v", name, view, tab.Rows, err)
			}
			for i, index := range indexes {
				row := strings.Join(tab.Rows[i], " ")
				if strings.Contains(row, "DU0000000") || !strings.Contains(row, fmt.Sprintf("line %d", c.lines[index])) {
					t.Errorf("%s/%s: want line %d without an envelope ID, got %s", name, view, c.lines[index], row)
				}
			}
		}
	}
}

// A decision cannot deliver a target-weight execution, even one with the
// same ID as a refused input (docs/manual/engine.md, "A venue report the engine refuses").
func TestTargetWeightFillMustBeAnInput(t *testing.T) {
	fill := limitFill("DU0000000", "buy", 3, 0, wireAt)
	decision := fill
	decision.kind = journal.KindDecision
	fractional := scaledFill("DU0000000", "other", "buy", 3, 10000, wireAt)
	fractional.kind = journal.KindDecision
	for name, c := range map[string]struct {
		records []rec
		line    int
	}{
		"refused":  {[]rec{wireInput(), fill, markOf("e2", fill.typ), decision}, 5},
		"unmarked": {[]rec{wireInput(), fill, fractional}, 4},
	} {
		for format, js := range inBothFormats(t, c.records...) {
			line := c.line
			if format == "log" {
				line++
			}
			want := fmt.Sprintf("%s: line %d: target-weight fill must be an input", format, line)
			for view, query := range allViews {
				tab, err := query(js, journalquery.Filter{})
				if err == nil || err.Error() != want || len(tab.Rows) != 0 {
					t.Errorf("%s/%s/%s: got %d rows and %v, want only %q", name, format, view, len(tab.Rows), err, want)
				}
			}
		}
	}
}

// Only the four reports in docs/manual/engine.md, "A venue report the
// engine refuses", can carry a refusal, even on an otherwise skipped input.
func TestRefusalOnAnotherInputTypeRefusesTheFile(t *testing.T) {
	for _, input := range []rec{snap(wireAt), wireInput()} {
		const id = "input:DU0000000"
		for format, js := range inBothFormats(t, limitFill("one", "buy", 3, 0, wireAt), identified(input, id), markOf(id, input.typ)) {
			line := 3
			if format == "log" {
				line++
			}
			want := fmt.Sprintf("%s: line %d: refusal mark on unsupported input type at input line %d", format, line+1, line)
			for view, query := range allViews {
				tab, err := query(js, journalquery.Filter{})
				if err == nil || err.Error() != want || len(tab.Rows) != 0 {
					t.Errorf("%s/%s/%s: got %d rows and %v, want only %q", input.typ, format, view, len(tab.Rows), err, want)
				}
			}
		}
	}
}

func TestMarkDiagnosticsNameOnlyMarkAndInputLines(t *testing.T) {
	const id = "fill:DU0000000"
	input := identified(limitFill("first", "buy", 3, 0, wireAt), id)
	for name, m := range map[string]rec{
		"mismatch":    markOf("other", input.typ),
		"processing":  failureOf(id, input.typ),
		"wrong cause": dec(event.InputRefusedEventType, 1, wireAt, stamped{causation: "elsewhere", payload: markOf(id, input.typ).payload}),
		"no cause":    dec(event.InputRefusedEventType, 1, wireAt, stamped{uncaused: true, payload: markOf(id, input.typ).payload}),
	} {
		for format, js := range inBothFormats(t, wireInput(), input, m) {
			_, err := journalquery.Orders(js, journalquery.Filter{})
			line := 3
			if format == "log" {
				line = 4
			}
			if err == nil || strings.Contains(err.Error(), "DU0000000") || !strings.Contains(err.Error(), fmt.Sprintf("line %d", line+1)) ||
				!strings.Contains(err.Error(), fmt.Sprintf("input line %d", line)) || errors.Is(err, journal.ErrProcessingFailed) != (name == "processing") {
				t.Errorf("%s/%s: %v", name, format, err)
			}
		}
	}
	orphan := identified(markOf("missing", input.typ), "orphan:DU0000000")
	js := []journalquery.Journal{load(t, "orphan", buildVersion(t, markVersion, orphan, wireInput()))}
	if _, err := journalquery.Orders(js, journalquery.Filter{}); err == nil || strings.Contains(err.Error(), "DU0000000") || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "no preceding input") {
		t.Errorf("orphan: %v", err)
	}
}

func TestMarkedFileWithholdsValidationErrors(t *testing.T) {
	const secret = "DU0000000"
	retired := retiredPayload(5, 0, wireAt)
	retired.RetiredBy = secret
	for _, bad := range []rec{limitFill("first", secret, 3, 0, wireAt), lifecycleRec(secret, wireAt), retiredRec(retired)} {
		for format, js := range inBothFormats(t, bad, markOf("e1", bad.typ)) {
			for view, query := range allViews {
				tab, err := query(js, journalquery.Filter{})
				if err == nil || len(tab.Rows) != 0 || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "line 2") {
					t.Errorf("%s/%s/%s: %v %v", bad.typ, format, view, tab.Rows, err)
				}
			}
		}
	}
}

func TestScalePreflightWithholdsAccountsAndValues(t *testing.T) {
	bad := scaledFill("DU0000000", "one", "buy", 3, 789, wireAt)
	mark := dec(event.InputRefusedEventType, 1, wireAt, map[string]any{"account_id": "DU0000000", "quantity_scale": 789})
	for name, recs := range map[string][]rec{
		"refused": {bad, markOf("e1", bad.typ)},
		"damaged": {wireInput(), mark},
	} {
		for format, js := range inBothFormats(t, recs...) {
			for view, query := range aggregationViews {
				_, err := query(js, journalquery.Filter{})
				line := "line 2"
				if name == "damaged" {
					line = "line 3"
				}
				if err == nil || !strings.Contains(err.Error(), line) || strings.Contains(err.Error(), "DU0000000") || strings.Contains(err.Error(), "789") {
					t.Errorf("%s/%s/%s: %v", name, format, view, err)
				}
			}
		}
	}
}

func TestUnpairedMarkWithholdsEveryFill(t *testing.T) {
	first := foreignFill("one", 3, 0, at(time.March, 2))
	second := foreignFill("two", 2, 0, wireAt)
	asInput := markOf("e1", first.typ)
	asInput.kind = journal.KindInput
	for name, m := range map[string]rec{"wrong input": markOf("e1", first.typ), "filed as input": asInput} {
		for format, js := range inBothFormats(t, first, second, m) {
			tab, err := journalquery.Fills(js, journalquery.Filter{})
			if err != nil || len(tab.Rows) != 2 {
				t.Fatalf("%s/%s: %v %v", name, format, tab.Rows, err)
			}
			for i, row := range tab.Rows {
				if cell(tab, i, "engine") != "not recorded" || !strings.Contains(row[0], "line ") {
					t.Errorf("%s/%s: missing position or uncertain outcome: %v", name, format, row)
				}
				for k, v := range row[2:] {
					if tab.Columns[k+2] != "engine" && v != "(withheld)" {
						t.Errorf("%s/%s: fill data exposed: %v", name, format, row)
						break
					}
				}
			}
		}
	}
}

// A mark protects the whole file, even rows before the mark and tables
// returned with a reconciliation error (docs/manual/journal-query.md, "Refused reports").
func TestMarkedFileWithholdsOtherRecordsInEveryView(t *testing.T) {
	d := wireAt
	const secret = "DU0000000"
	recs := []rec{
		scaledSnapshot(secret, 0, 10000, d),
		scaledFill(secret, secret, "buy", 12345, 10000, d),
		scaledSnapshot(secret, 12345, 10000, d),
		{journal.KindInput, event.KillSwitchEventType, event.KillSwitchSchemaVersion, d, event.KillSwitchPayload{AccountID: secret, AsOf: d, Operator: secret, Detail: secret}},
		dec(event.EngineStateEventType, event.EngineStateScopedVersion, d, event.EngineStatePayload{State: "halted", Reason: "risk-limit-breached", Detail: secret}),
		dec(event.OrderPlannedEventType, 1, d, plannedPayload(secret, "buy")),
		limitFill("refused", "buy", 1, 0, d), markOf("e7", event.FillEventType),
	}
	for format, js := range inBothFormats(t, recs...) {
		for view, query := range allViews {
			tab, err := query(js, journalquery.Filter{})
			var refused *journalquery.RefusedFillsError
			if len(tab.Rows) == 0 || (view == "reconcile" && !errors.As(err, &refused)) || (view != "reconcile" && err != nil) {
				t.Errorf("%s/%s: %v %v", format, view, tab.Rows, err)
				continue
			}
			for _, row := range tab.Rows {
				text := strings.Join(row, " ")
				if strings.Contains(text, secret) || strings.Contains(text, "1.2345") || strings.Contains(text, "2026-") || !strings.Contains(text, "(withheld)") {
					t.Errorf("%s/%s: recorded values in %s", format, view, text)
				}
			}
		}
	}
}

func TestMarkedFileWithholdsErrorsOutsideTheRefusedInput(t *testing.T) {
	const secret = "DU0000000"
	stop := rec{journal.KindInput, event.AdapterRunStoppedEventType, 1, wireAt, event.AdapterRunStoppedPayload{Reason: event.AdapterRunStoppedReasonDelisted, InstrumentID: "AAA", Detail: "delisted"}}
	for name, recs := range map[string][]rec{
		"malformed": {lifecycleRec(secret, wireAt)},
		"conflict":  {limitFill(secret, "buy", 3, 0, wireAt), limitFill(secret, "buy", 4, 0, wireAt)},
		"mixed":     {scaledSnapshot(secret, 50000, 10000, wireAt), scaledFill(secret, "clean", "buy", 2, 0, wireAt)},
		"stopped":   {stop, rec{journal.KindInput, secret, 1, wireAt, map[string]any{}}},
	} {
		recs = append(recs, limitFill("last", "buy", 1, 0, wireAt), markOf(fmt.Sprintf("e%d", len(recs)+1), event.FillEventType))
		for format, js := range inBothFormats(t, recs...) {
			if _, err := journalquery.Reconcile(js, journalquery.Filter{}); err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "line ") {
				t.Errorf("%s/%s: %v", name, format, err)
			}
		}
	}
}

func TestVerificationNeverQuotesUntrustedFileText(t *testing.T) {
	recs := []rec{limitFill("first", "buy", 3, 0, wireAt), markOf("e1", event.FillEventType)}
	for name, data := range map[string][]byte{"journal": build(t, recs...), "log": buildLog(t, false, recs...)} {
		damaged := bytes.Replace(data, []byte(`"kind":"input"`), []byte(`"kind":"DU0000000"`), 1)
		if _, err := journalquery.Load(name, damaged); err == nil || strings.Contains(err.Error(), "DU0000000") {
			t.Errorf("%s: %v", name, err)
		}
	}
	j := load(t, "journal", build(t, recs...))
	if err := j.CheckFinalHash("different"); err == nil || strings.Contains(err.Error(), j.FinalRecordHash()) {
		t.Errorf("anchor mismatch: %v", err)
	}
}

func requireWithheldTotals(t *testing.T, js []journalquery.Journal, f journalquery.Filter) journalquery.Table {
	t.Helper()
	totals, err := journalquery.Totals(js, f)
	if err != nil || len(totals.Rows) != 1 || len(totals.Rows[0]) != len(totals.Columns) {
		t.Fatalf("totals = %v %v, want one withheld row", totals, err)
	}
	for _, v := range totals.Rows[0] {
		if v != "(withheld)" {
			t.Errorf("totals = %v, want every value withheld", totals.Rows)
			break
		}
	}
	return totals
}

// Withholding leaves arithmetic checked. Only the accepted delivery can
// overflow the running sum (ADR 0026 D7-F, ADR 0027).
func TestWithheldTotalsCheckOnlyCountedFills(t *testing.T) {
	large := scaledFill("DU0000000", "large", "buy", math.MaxInt64, 10000, wireAt)
	tick := scaledFill("DU0000000", "tick", "buy", 1, 10000, wireAt)
	for _, js := range inBothFormats(t, large, tick, markOf("e2", event.FillEventType)) {
		requireWithheldTotals(t, js, journalquery.Filter{})
	}
	for format, js := range inBothFormats(t, large, tick, markOf("e2", event.FillEventType), tick) {
		for name, query := range aggregationViews {
			if _, err := query(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "overflow") || !strings.Contains(err.Error(), "line ") || strings.Contains(err.Error(), "DU0000000") || strings.Contains(err.Error(), "AAA") {
				t.Errorf("%s/%s: %v, want overflow at the accepted delivery", format, name, err)
			}
		}
	}
}

func TestOnlyMarkedFileRowsAndCombinedTotalsAreWithheld(t *testing.T) {
	clean := load(t, "clean", buildVersion(t, markVersion, limitFill("ordinary", "buy", 1, 0, wireAt)))
	for format, js := range inBothFormats(t, foreignFill("private", 1, 0, wireAt), markOf("e1", event.FillEventType)) {
		js = append(js, clean)
		fills, err := journalquery.Fills(js, journalquery.Filter{})
		if err != nil || len(fills.Rows) != 2 || cell(fills, 0, "fill_id") != "(withheld)" || cell(fills, 1, "fill_id") != "ordinary" {
			t.Errorf("%s: %v %v", format, fills, err)
		}
		requireWithheldTotals(t, js, journalquery.Filter{Account: "I"})
	}
}
