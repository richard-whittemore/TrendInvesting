package journalquery_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// markVersion is rules that record every refusal (docs/manual/engine.md,
// "A venue report the engine refuses").
const markVersion = "momentum/1.45.0+test"

// markOf is the engine's refusal of input number n (its envelope ID e<n>),
// of inputType, with a reason that names an account.
func markOf(n, inputType string) rec {
	return dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
		event.InputRefusedPayload{InputID: n, InputType: inputType, Reason: "report for account DU1234567 refused"})
}

// inBothFormats loads recs as a durable log and as an end-of-run journal.
func inBothFormats(t *testing.T, recs ...rec) map[string][]journalquery.Journal {
	t.Helper()
	return map[string][]journalquery.Journal{
		"log":     {load(t, "log", buildLogVersion(t, markVersion, false, recs...))},
		"journal": {load(t, "journal", buildVersion(t, markVersion, recs...))},
	}
}

func lifecycleRec(status string, when time.Time) rec {
	return rec{journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, when, event.LimitOrderLifecyclePayload{
		AccountID: "I", ClientOrderID: "c1", OrderID: "o1", InstrumentID: "AAA", Side: "sell", Status: status, Quantity: 5, LimitPrice: 2.5, OccurredAt: when,
	}}
}

func columnOf(t journalquery.Table, column string) []string {
	var out []string
	for row := range t.Rows {
		out = append(out, cell(t, row, column))
	}
	return out
}

// fewestAllocs is the fewest allocations one call of f makes in 100 calls.
// The race detector drops a random share of sync.Pool puts, so a single
// call's count, or an average of a few, varies with it; the fewest does not,
// and an allocation f always makes still raises it.
func fewestAllocs(f func()) float64 {
	fewest := testing.AllocsPerRun(1, f)
	for range 99 {
		fewest = min(fewest, testing.AllocsPerRun(1, f))
	}
	return fewest
}

func TestUnmarkedObservationsAddNoRows(t *testing.T) {
	const version = "boost/1.46.0+test"
	observations := []rec{
		{journal.KindInput, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, wireAt, json.RawMessage(`{"open_orders":[]}`)},
		{journal.KindInput, event.ReconciliationEventType, event.ReconciliationSchemaVersion, wireAt, json.RawMessage(`{"total_cash":123}`)},
	}
	skipped := rec{journal.KindInput, event.SessionClosedEventType, 1, wireAt, json.RawMessage(`{}`)}
	journals := func(records ...rec) []journalquery.Journal {
		return []journalquery.Journal{load(t, "log", buildLogVersion(t, version, false, records...))}
	}
	baseline, observed := journals(skipped, skipped), journals(observations...)
	for name, view := range allViews {
		t.Run(name, func(t *testing.T) {
			want, wantErr := view(baseline, journalquery.Filter{})
			got, err := view(observed, journalquery.Filter{})
			if !reflect.DeepEqual(got.Rows, want.Rows) || !reflect.DeepEqual(err, wantErr) {
				t.Errorf("got %v, %v, want unchanged rows %v, %v", got.Rows, err, want.Rows, wantErr)
			}
			// Both decoder paths must skip the records entirely. An empty
			// item costs space even when the view discards it before printing.
			if name == "fills" || name == "refusals" {
				allocs := func(js []journalquery.Journal) float64 {
					return fewestAllocs(func() { _, _ = view(js, journalquery.Filter{}) })
				}
				if got, want := allocs(observed), allocs(baseline); got > want {
					t.Errorf("unmarked observations allocated %g times, skipped inputs %g", got, want)
				}
			}
		})
	}
}

func TestRefusalsListsUnreadableObservations(t *testing.T) {
	for _, in := range []rec{
		{journal.KindInput, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, wireAt, json.RawMessage(`{"open_orders":{}}`)},
		{journal.KindInput, event.ReconciliationEventType, event.ReconciliationSchemaVersion, wireAt, json.RawMessage(`{"total_cash":"123"}`)},
	} {
		const version = "boost/1.46.0+test"
		mark := markOf("e1", in.typ)
		for name, raw := range map[string][]byte{
			"log":     buildLogVersion(t, version, false, in, mark),
			"journal": buildVersion(t, version, in, mark),
		} {
			t.Run(in.typ+"/"+name, func(t *testing.T) {
				got, err := journalquery.Refusals([]journalquery.Journal{load(t, name, raw)}, journalquery.Filter{})
				if err != nil || len(got.Rows) != 1 || cell(got, 0, "seq") != "1" || cell(got, 0, "event") != "report-refused" ||
					cell(got, 0, "reason") != "(withheld)" || cell(got, 0, "detail") != "(withheld)" {
					t.Errorf("got %v, %v, want the withheld refusal at the input", got.Rows, err)
				}
			})
		}
	}
}

// TestARefusedFillIsInNoFigure: the engine counted nothing from a fill it
// refused (ADR 0027; docs/manual/engine.md, "A venue report the engine
// refuses"), so totals, positions and reconcile count it nowhere, and a
// refused partial fill is not taken as the first delivery of the valid
// execution after it, which is counted once.
func TestARefusedFillIsInNoFigure(t *testing.T) {
	d := at(time.March, 2)
	recs := []rec{
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		limitFill("one", "buy", 2, 0.1, d), markOf("e2", event.FillEventType),
		limitFill("one", "buy", 3, 0.2, d),
		limitFill("one", "buy", 3, 0.2, d),
		limitFill("two", "buy", 4, 0.3, d), markOf("e6", event.FillEventType),
		cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 13}),
	}
	for name, js := range inBothFormats(t, recs...) {
		t.Run(name, func(t *testing.T) {
			requireWithheldTotals(t, js, journalquery.Filter{})
			positions, err := journalquery.Positions(js, journalquery.Filter{})
			if err != nil || len(positions.Rows) != 1 || cell(positions, 0, "seq") != "4" || cell(positions, 0, "position") != "(withheld)" {
				t.Errorf("positions = %v %v, want only the accepted fill at record 4", positions.Rows, err)
			}
			reconcile, err := journalquery.Reconcile(js, journalquery.Filter{})
			var notReconciled *journalquery.RefusedFillsError
			if !errors.As(err, &notReconciled) || notReconciled.Count != 2 || len(reconcile.Rows) != 1 || cell(reconcile, 0, "status") != "ok" {
				t.Errorf("reconcile = %v %v, want the accepted fill checked and both refused fills stated as not reconciled", reconcile.Rows, err)
			}
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil {
				t.Fatalf("refusals: %v", err)
			}
			if got := strings.Join(columnOf(refusals, "seq"), ","); got != "2,6" {
				t.Errorf("refusals seq = %s, want 2,6 (%v)", got, refusals.Rows)
			}
			for row := range refusals.Rows {
				if cell(refusals, row, "event") != "report-refused" || cell(refusals, row, "reason") != "(withheld)" || cell(refusals, row, "detail") != "(withheld)" {
					t.Errorf("refusals row %d = %v", row, refusals.Rows[row])
				}
			}
			fills, err := journalquery.Fills(js, journalquery.Filter{})
			if err != nil || len(fills.Rows) != 3 || cell(fills, 0, "reason") != "(withheld)" {
				t.Errorf("fills = %v %v, want the reason withheld", fills.Rows, err)
			}
		})
	}
}

// TestARefusedEndReportIsNoEnd: an order keeps its state after a cancellation
// or a retirement the engine refused (docs/manual/engine.md, "A venue report
// the engine refuses"), so orders lists neither as an end report.
func TestARefusedEndReportIsNoEnd(t *testing.T) {
	d := at(time.March, 2)
	released := event.OrderReleasedPayload{AccountID: "I", ClientOrderID: "c1", PlanID: "p", Tag: "t", InstrumentID: "AAA", Side: "sell",
		Quantity: 5, LimitPrice: 2.5, Mode: "paper", Send: true, Figures: cashFigures}
	recs := []rec{
		wireInput(), dec(event.OrderReleasedEventType, released.SchemaVersion(), d, released),
		lifecycleRec("canceled", d), markOf("e3", event.OrderLifecycleEventType),
		retiredRec(retiredPayload(5, 0, d)), markOf("e5", event.OrderRetiredEventType),
	}
	for name, js := range inBothFormats(t, recs...) {
		t.Run(name, func(t *testing.T) {
			orders, err := journalquery.Orders(js, journalquery.Filter{})
			if err != nil {
				t.Fatalf("orders: %v", err)
			}
			want := []string{"(withheld)", "engine-refused-lifecycle", "engine-refused-retired"}
			if got := columnOf(orders, "event"); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("orders events = %v, want %v", got, want)
			}
			for row := 1; row < 3; row++ {
				if note := cell(orders, row, "note"); note != "(withheld)" {
					t.Errorf("row %d note = %q", row, note)
				}
			}
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil || strings.Join(columnOf(refusals, "seq"), ",") != "3,5" {
				t.Errorf("refusals = %v %v, want both reports", refusals.Rows, err)
			}
		})
	}
}

// TestARefusedClearanceIsNotPrintedAsCleared: a clearance the engine refused
// cleared nothing (docs/manual/engine.md, "A venue report the engine
// refuses").
func TestARefusedClearanceIsNotPrintedAsCleared(t *testing.T) {
	cleared := rec{journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, wireAt,
		event.RebalanceClearedPayload{AccountID: "I", AsOf: wireAt, DecisionID: "d1", ClientOrderIDs: []string{"c1"}, Operator: "owner", Detail: "sold by hand"}}
	for name, js := range inBothFormats(t, cleared, markOf("e1", event.RebalanceClearedEventType)) {
		t.Run(name, func(t *testing.T) {
			operator, err := journalquery.Operator(js, journalquery.Filter{})
			if err != nil || len(operator.Rows) != 1 {
				t.Fatalf("operator: %v %v", operator.Rows, err)
			}
			if action := cell(operator, 0, "action"); action != "refused, not cleared" {
				t.Errorf("action = %q", action)
			}
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil || len(refusals.Rows) != 1 || cell(refusals, 0, "instrument") != "(withheld)" || cell(refusals, 0, "detail") != "(withheld)" {
				t.Errorf("refusals = %v %v", refusals.Rows, err)
			}
			// A clearance has no instrument, so an instrument filter drops it.
			if refusals, err := journalquery.Refusals(js, journalquery.Filter{Instrument: "AAA"}); err != nil || len(refusals.Rows) != 0 {
				t.Errorf("refusals of AAA = %v %v", refusals.Rows, err)
			}
		})
	}
}

// TestADamagedMarkIsRefused: a view that counts or lists what became of a
// report cannot tell from a damaged mark whether the engine counted it, so
// it makes no figure (journal.Refusals; fail closed, AGENTS.md).
func TestADamagedMarkIsRefused(t *testing.T) {
	d := at(time.March, 2)
	first, second := limitFill("one", "buy", 3, 0, d), limitFill("two", "buy", 2, 0, d)
	asInput := markOf("e1", event.FillEventType)
	asInput.kind = journal.KindInput
	for name, c := range map[string]struct {
		recs []rec
		want error
	}{
		"names another input":     {[]rec{first, second, markOf("e1", event.FillEventType)}, nil},
		"two marks on one input":  {[]rec{first, markOf("e1", event.FillEventType), markOf("e1", event.FillEventType)}, journal.ErrMoreThanOneMark},
		"recorded as an input":    {[]rec{first, asInput}, nil},
		"with no reason recorded": {[]rec{first, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt, event.InputRefusedPayload{InputID: "e1", InputType: event.FillEventType})}, nil},
		// The JSON decoders keep a repeated key's last value, so a mark
		// naming two inputs would pass as the refusal of the second.
		"naming two inputs": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			json.RawMessage(`{"input_id":"e1","input_type":"`+event.FillEventType+`","reason":"refused","input_id":"e2"}`))}, nil},
		"naming two inputs in another case": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			json.RawMessage(`{"input_id":"e1","input_type":"`+event.FillEventType+`","reason":"refused","Input_ID":"e2"}`))}, nil},
		// encoding/json matches keys by Unicode simple folding, under which
		// U+017F is an s.
		"stating its reason twice under folding": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			json.RawMessage(`{"input_id":"e2","input_type":"`+event.FillEventType+`","reason":"refused","rea\u017fon":"second"}`))}, nil},
		// A version 1 mark has no outcome; one stating a processing failure
		// contradicts itself (ADR 0027).
		"version 1 stating a processing failure": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			json.RawMessage(`{"input_id":"e2","input_type":"`+event.FillEventType+`","reason":"refused","outcome":"`+event.OutcomeProcessingFailed+`"}`))}, nil},
		"not an object": {[]rec{first, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt, json.RawMessage(`["e1"]`))}, nil},
		// A mark is read strictly against its version's declared fields
		// (event.InputRefusedPayload): any other field, in any case, is
		// damage, as is an envelope naming another causing input.
		"version 1 with an undeclared field": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			json.RawMessage(`{"input_id":"e2","input_type":"`+event.FillEventType+`","reason":"refused","note":"x"}`))}, nil},
		"version 1 with a field in another case": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			json.RawMessage(`{"input_id":"e2","INPUT_TYPE":"`+event.FillEventType+`","reason":"refused"}`))}, nil},
		"naming another cause": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			stamped{payload: event.InputRefusedPayload{InputID: "e2", InputType: event.FillEventType, Reason: "refused"}, causation: "e1"})}, nil},
		// The engine stamps every mark with the input it follows
		// (replay.Stamp), so a mark naming no cause is not one it wrote.
		"version 1 naming no cause": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			stamped{payload: event.InputRefusedPayload{InputID: "e2", InputType: event.FillEventType, Reason: "refused"}, uncaused: true})}, nil},
		"version 2 naming no cause": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputProcessingFailedVersion, wireAt,
			stamped{payload: event.InputProcessingFailedPayload{InputID: "e2", InputType: event.FillEventType, Outcome: event.OutcomeProcessingFailed, Reason: "refused"}, uncaused: true})}, nil},
		"stating two outcomes": {[]rec{first, second, dec(event.InputRefusedEventType, event.InputProcessingFailedVersion, wireAt,
			json.RawMessage(`{"input_id":"e2","input_type":"`+event.FillEventType+`","outcome":"refused","reason":"broken","outcome":"`+event.OutcomeProcessingFailed+`"}`))}, nil},
	} {
		// A mark that repeats a key is refused by the shared reader at
		// load, before any report reads it (ADR 0027, "How it is read").
		if name == "naming two inputs" || name == "naming two inputs in another case" || name == "stating its reason twice under folding" || name == "stating two outcomes" {
			loadRefused(t, name+"/log", buildLogVersion(t, markVersion, false, c.recs...), 0)
			loadRefused(t, name+"/journal", buildVersion(t, markVersion, c.recs...), 0)
			continue
		}
		for format, js := range inBothFormats(t, c.recs...) {
			t.Run(name+"/"+format, func(t *testing.T) {
				for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
					"orders": journalquery.Orders, "refusals": journalquery.Refusals, "totals": journalquery.Totals,
					"positions": journalquery.Positions, "reconcile": journalquery.Reconcile, "operator": journalquery.Operator,
				} {
					_, err := query(js, journalquery.Filter{})
					if err == nil || !strings.Contains(err.Error(), "refusal mark") || c.want != nil && !errors.Is(err, c.want) {
						t.Errorf("%s: %v, want the damaged mark refused", report, err)
					}
				}
				// fills still lists the file, but gives no definite verdict
				// beside a damaged mark.
				fills, err := journalquery.Fills(js, journalquery.Filter{})
				if err == nil {
					for _, engine := range columnOf(fills, "engine") {
						if engine != "not recorded" {
							t.Errorf("fills = %v, want every fill not recorded", fills.Rows)
						}
					}
				}
			})
		}
	}
}

// failureOf is the engine's mark that it counted input number n (its
// envelope ID e<n>) of inputType and then failed, with a reason that names
// an account.
func failureOf(n, inputType string) rec {
	return dec(event.InputRefusedEventType, event.InputProcessingFailedVersion, wireAt, event.InputProcessingFailedPayload{
		InputID: n, InputType: inputType, Outcome: event.OutcomeProcessingFailed, Reason: "the count for account DU1234567 is broken"})
}

// TestAGroupedDamageVerdictOutranksAProcessingFailure: only a single
// processing failure paired with its own report says the engine counted it
// (journal.Refusals). One beside a refusal of the same report, or naming
// another report, leaves whether the engine counted anything unknown, so
// every report, fills too, refuses with the damage verdict, never claiming
// a count; account numbers stay withheld in either verdict (fail closed,
// AGENTS.md; ADR 0028).
func TestAGroupedDamageVerdictOutranksAProcessingFailure(t *testing.T) {
	d := at(time.March, 2)
	first := limitFill("one", "buy", 3, 0, d)
	for name, c := range map[string]struct {
		recs    []rec
		counted bool
	}{
		"refusal then failure":  {[]rec{first, markOf("e1", event.FillEventType), failureOf("e1", event.FillEventType)}, false},
		"failure then refusal":  {[]rec{first, failureOf("e1", event.FillEventType), markOf("e1", event.FillEventType)}, false},
		"failure misplaced":     {[]rec{first, failureOf("clear:DU1234567:d1", event.FillEventType)}, false},
		"failure, paired alone": {[]rec{first, failureOf("e1", event.FillEventType)}, true},
	} {
		for format, js := range inBothFormats(t, c.recs...) {
			t.Run(name+"/"+format, func(t *testing.T) {
				for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
					"orders": journalquery.Orders, "refusals": journalquery.Refusals, "totals": journalquery.Totals,
					"positions": journalquery.Positions, "reconcile": journalquery.Reconcile, "operator": journalquery.Operator,
				} {
					_, err := query(js, journalquery.Filter{})
					if err == nil || errors.Is(err, journal.ErrProcessingFailed) != c.counted || strings.Contains(err.Error(), "DU1234567") {
						t.Errorf("%s: %v, want counted %t, withheld", report, err, c.counted)
					}
					if !c.counted && !strings.Contains(err.Error(), "refusal mark") {
						t.Errorf("%s: %v, want the damage verdict", report, err)
					}
				}
				fills, err := journalquery.Fills(js, journalquery.Filter{})
				if c.counted {
					if err == nil || !errors.Is(err, journal.ErrProcessingFailed) || strings.Contains(err.Error(), "DU1234567") {
						t.Errorf("fills: %v, want the processing failure, withheld", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), "refusal mark") || strings.Contains(err.Error(), "DU1234567") {
					t.Errorf("fills = %v %v, want the damage verdict, withheld", fills.Rows, err)
				}
			})
		}
	}
}

// TestALaterRefusedDeliveryLeavesTheAcceptedExecution: the engine accepted
// a fill and then refused a redelivery of its fill ID stating another
// execution (docs/manual/engine.md, "A venue report the engine refuses"), so
// the accepted execution is counted once and the refused delivery is a row
// of its own.
func TestALaterRefusedDeliveryLeavesTheAcceptedExecution(t *testing.T) {
	d := at(time.March, 2)
	recs := []rec{
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		limitFill("one", "buy", 3, 0.2, d),
		limitFill("one", "buy", 7, 0.5, d), markOf("e3", event.FillEventType),
		limitFill("one", "buy", 3, 0.2, d),
		cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 13}),
	}
	for name, js := range inBothFormats(t, recs...) {
		t.Run(name, func(t *testing.T) {
			requireWithheldTotals(t, js, journalquery.Filter{})
			positions, err := journalquery.Positions(js, journalquery.Filter{})
			if err != nil || len(positions.Rows) != 1 || cell(positions, 0, "seq") != "2" || cell(positions, 0, "position") != "(withheld)" {
				t.Errorf("positions = %v %v, want only the accepted fill at record 2", positions.Rows, err)
			}
			var notReconciled *journalquery.RefusedFillsError
			if tab, err := journalquery.Reconcile(js, journalquery.Filter{}); !errors.As(err, &notReconciled) || notReconciled.Count != 1 || len(tab.Rows) != 1 || cell(tab, 0, "status") != "ok" {
				t.Errorf("reconcile: %v, want the refused delivery stated as not reconciled", err)
			}
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil || strings.Join(columnOf(refusals, "seq"), ",") != "3" {
				t.Errorf("refusals = %v %v, want the refused delivery", refusals.Rows, err)
			}
		})
	}
}

// TestARefusedFillIsNotReconciled: IBKR may still have made a trade the
// engine refused, and no snapshot in the journal can say which refused
// execution it covers, so reconcile never passes a selection holding a
// refused fill: it states the fills it did not reconcile, wherever they fall
// and whatever account they name, and -allow-trailing-fills does not accept
// them (docs/manual/journal-query.md, "Example questions"; fail closed, AGENTS.md).
func TestARefusedFillIsNotReconciled(t *testing.T) {
	d := at(time.March, 2)
	foreign := limitFill("one", "buy", 3, 0, d)
	p := foreign.payload.(event.TargetWeightFillPayload)
	p.AccountID = "DU7654321"
	foreign.payload = p
	for name, c := range map[string]struct {
		recs []rec
		// disagrees is whether a comparison also disagrees.
		disagrees bool
	}{
		"before the first snapshot": {recs: []rec{
			limitFill("one", "buy", 5, 0, at(time.January, 1)), markOf("e1", event.FillEventType),
			cashSnap(at(time.January, 2), event.AccountPosition{InstrumentID: "AAA", Quantity: 5}),
			cashSnap(at(time.January, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 5}),
		}},
		"under a snapshot taken before it": {recs: []rec{
			cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
			limitFill("one", "sell", 10, 0, d), markOf("e2", event.FillEventType),
			cashSnap(at(time.March, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		}},
		"after the last snapshot": {recs: []rec{
			cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
			cashSnap(at(time.March, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
			limitFill("one", "sell", 10, 0, d), markOf("e3", event.FillEventType),
			limitFill("two", "sell", 1, 0, d),
		}},
		"naming another account": {recs: []rec{
			cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
			foreign, markOf("e2", event.FillEventType),
			cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		}},
		// The refusal outranks the empty comparison: the operator is still
		// sent to IBKR.
		"with nothing compared": {recs: []rec{
			cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
			limitFill("one", "sell", 10, 0, d), markOf("e2", event.FillEventType),
		}},
		"beside a disagreement": {disagrees: true, recs: []rec{
			cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
			limitFill("one", "sell", 10, 0, d), markOf("e2", event.FillEventType),
			cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 4}),
		}},
	} {
		for format, js := range inBothFormats(t, c.recs...) {
			t.Run(name+"/"+format, func(t *testing.T) {
				// An account filter keeps a refused fill naming another
				// account: which account IBKR booked it to is not known.
				for _, f := range []journalquery.Filter{{}, {AllowTrailingFills: true}, {Account: "I"}} {
					_, err := journalquery.Reconcile(js, f)
					if err == nil || !strings.Contains(err.Error(), "1 fill(s) the engine refused are not reconciled") || strings.Contains(err.Error(), "DU7654321") {
						t.Errorf("reconcile %+v: %v, want the refused fill stated as not reconciled", f, err)
					}
					var disagreement *journalquery.DisagreementError
					var notReconciled *journalquery.RefusedFillsError
					switch {
					case c.disagrees && (!errors.As(err, &disagreement) || disagreement.Refused != 1):
						t.Errorf("reconcile %+v: %v, want the disagreement with its refused fill", f, err)
					case !c.disagrees && (!errors.As(err, &notReconciled) || notReconciled.Count != 1):
						t.Errorf("reconcile %+v: %v, want *RefusedFillsError", f, err)
					}
				}
			})
		}
	}
}

// TestARefusedReportsAccountIsWithheld: a report the engine refused can name
// another account (docs/manual/engine.md, "A venue report the engine
// refuses"), so its account column is withheld as its reason is (ADR 0028),
// and the account and date filters apply to it.
func TestARefusedReportsAccountIsWithheld(t *testing.T) {
	d := at(time.March, 2)
	foreign := limitFill("one", "buy", 3, 0, d)
	p := foreign.payload.(event.TargetWeightFillPayload)
	p.AccountID = "DU7654321"
	foreign.payload = p
	for name, js := range inBothFormats(t, foreign, markOf("e1", event.FillEventType)) {
		t.Run(name, func(t *testing.T) {
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil || len(refusals.Rows) != 1 || cell(refusals, 0, "account") != "(withheld)" {
				t.Errorf("refusals = %v %v, want the account withheld", refusals.Rows, err)
			}
			if refusals, err := journalquery.Refusals(js, journalquery.Filter{Account: "I"}); err != nil || len(refusals.Rows) != 0 {
				t.Errorf("refusals of account I = %v %v, want none", refusals.Rows, err)
			}
			if refusals, err := journalquery.Refusals(js, journalquery.Filter{Account: "DU7654321"}); err != nil || len(refusals.Rows) != 1 {
				t.Errorf("refusals of its own account = %v %v, want it", refusals.Rows, err)
			}
			later, err := journalquery.NewFilter("", "", "2026-03-03", "")
			if err != nil {
				t.Fatal(err)
			}
			if refusals, err := journalquery.Refusals(js, later); err != nil || len(refusals.Rows) != 0 {
				t.Errorf("refusals from March 3 = %v %v, want none", refusals.Rows, err)
			}
		})
	}
}

// TestARefusedForeignAccountLeavesFillAttributionAlone: fills attributes an
// accountless fill as every other view does. A report the engine refused for
// naming another account does not make that account the journal's
// (docs/manual/engine.md, "A venue report the engine refuses").
func TestARefusedForeignAccountLeavesFillAttributionAlone(t *testing.T) {
	d := at(time.March, 2)
	foreign := limitFill("one", "buy", 3, 0, d)
	p := foreign.payload.(event.TargetWeightFillPayload)
	p.AccountID = "DU7654321"
	foreign.payload = p
	for name, js := range inBothFormats(t,
		cashSnap(at(time.January, 1)), fillInput(validFill("t1", 2, d)), foreign, markOf("e3", event.FillEventType),
	) {
		t.Run(name, func(t *testing.T) {
			ofI := journalquery.Filter{Account: "I"}
			if fills, err := journalquery.Fills(js, ofI); err != nil || len(fills.Rows) != 1 || cell(fills, 0, "kind") != "(withheld)" {
				t.Errorf("fills of account I = %v %v, want the Turtle fill attributed to I", fills.Rows, err)
			}
			if fills, err := journalquery.Fills(js, journalquery.Filter{Account: "DU7654321"}); err != nil || len(fills.Rows) != 1 || cell(fills, 0, "engine") != "refused" {
				t.Errorf("fills of the refused report's account = %v %v, want only the refused report", fills.Rows, err)
			}
		})
	}
}

// TestARefusedClearanceWithholdsEveryAccount: a clearance the engine refused can
// name another account, in its own account field and inside its decision ID
// (targets-decided:<account>:<time>), so operator and refusals withhold every
// account number it names (ADR 0028; docs/manual/engine.md, "A
// venue report the engine refuses").
func TestARefusedClearanceWithholdsEveryAccount(t *testing.T) {
	cleared := rec{journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, wireAt,
		event.RebalanceClearedPayload{AccountID: "DU7654321", AsOf: wireAt, DecisionID: "targets-decided:DU7654321:2026-03-02T21:00:00Z", ClientOrderIDs: []string{"c1"}, Operator: "owner", Detail: "sold DU7654321 by hand"}}
	for name, js := range inBothFormats(t, cleared, markOf("e1", event.RebalanceClearedEventType)) {
		t.Run(name, func(t *testing.T) {
			for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
				"operator": journalquery.Operator, "refusals": journalquery.Refusals,
			} {
				table, err := query(js, journalquery.Filter{})
				if err != nil || len(table.Rows) != 1 {
					t.Fatalf("%s: %v %v", report, table.Rows, err)
				}
				for i, v := range table.Rows[0] {
					if strings.Contains(v, "DU7654321") {
						t.Errorf("%s: column %s = %q, want the account withheld", report, table.Columns[i], v)
					}
				}
				if account := cell(table, 0, "account"); account != "(withheld)" {
					t.Errorf("%s: account = %q, want it withheld", report, account)
				}
			}
		})
	}
}

// TestARefusedOrderReportWithholdsItsNote: a status the engine refused can name
// another account in its order ID, which orders prints as its note, so it is
// withheld there too (ADR 0028).
func TestARefusedOrderReportWithholdsItsNote(t *testing.T) {
	status := lifecycleRec("canceled", at(time.March, 2))
	p := status.payload.(event.LimitOrderLifecyclePayload)
	p.ClientOrderID = "c-DU7654321"
	status.payload = p
	for name, js := range inBothFormats(t, status, markOf("e1", event.OrderLifecycleEventType)) {
		t.Run(name, func(t *testing.T) {
			orders, err := journalquery.Orders(js, journalquery.Filter{})
			if err != nil || len(orders.Rows) != 1 || strings.Contains(strings.Join(orders.Rows[0], " "), "DU7654321") {
				t.Errorf("orders = %v %v, want the note's account withheld", orders.Rows, err)
			}
		})
	}
}

// TestARefusedReportNamesNoAccountOfTheJournal: a report the engine refused
// for naming another account does not make the journal one of two accounts,
// so a record naming no account is still the journal's own and an account
// filter keeps it (docs/manual/journal-query.md, "Running it").
func TestARefusedReportNamesNoAccountOfTheJournal(t *testing.T) {
	d := at(time.March, 2)
	foreign := limitFill("two", "buy", 3, 0, d)
	p := foreign.payload.(event.TargetWeightFillPayload)
	p.AccountID = "DU7654321"
	foreign.payload = p
	recs := []rec{
		limitFill("one", "buy", 2, 0, d),
		foreign, markOf("e2", event.FillEventType),
		dec(event.EngineStateEventType, event.EngineStateScopedVersion, d, event.EngineStatePayload{State: "halted", Reason: "risk-limit-breached", Detail: "x"}),
	}
	for name, js := range inBothFormats(t, recs...) {
		t.Run(name, func(t *testing.T) {
			refusals, err := journalquery.Refusals(js, journalquery.Filter{Account: "I"})
			if err != nil || len(refusals.Rows) != 1 || cell(refusals, 0, "event") == "report-refused" {
				t.Errorf("refusals of account I = %v %v, want the engine-state change", refusals.Rows, err)
			}
		})
	}
}

// TestARefusedReportStillDeclaresItsScale: a refused report is in no figure,
// but its quantities still declare its account's scale, so whole shares
// after fractional units are refused as they are for an accepted report
// (docs/manual/journal-query.md, "Running it"; ADR 0026, D7-F).
func TestARefusedReportStillDeclaresItsScale(t *testing.T) {
	d := at(time.March, 2)
	for name, js := range inBothFormats(t,
		scaledSnapshot("I", 50000, event.FractionalQuantityScale, at(time.March, 1)),
		limitFill("one", "buy", 3, 0, d), markOf("e2", event.FillEventType),
	) {
		t.Run(name, func(t *testing.T) {
			if _, err := journalquery.Totals(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "mixed quantity scales") {
				t.Errorf("totals: %v, want the whole-share refused fill after fractional units refused", err)
			}
		})
	}
}

// TestReconcileErrorsKeepTheirTable: reconcile returns its table with a
// disagreement, refused fills or trailing fills, so the command prints the
// rows before it fails and hides nothing; any other error has no table.
func TestReconcileErrorsKeepTheirTable(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&journalquery.DisagreementError{Count: 1}, true},
		{&journalquery.RefusedFillsError{Count: 1}, true},
		{&journalquery.TrailingFillsError{Count: 1}, true},
		{errors.New("reconcile compared nothing"), false},
		{nil, false},
	} {
		if got := journalquery.KeepsTable(c.err); got != c.want {
			t.Errorf("KeepsTable(%v) = %t, want %t", c.err, got, c.want)
		}
	}
}

// foreignFill is limitFill naming another account, DU7654321, in its account
// and in every identifier.
func foreignFill(id string, quantity, scale int64, when time.Time) rec {
	r := scaledFill("DU7654321", id, "buy", quantity, scale, when)
	p := r.payload.(event.TargetWeightFillPayload)
	p.InstrumentID, p.ClientOrderID, p.FillID = "DU7654321", "c-DU7654321-"+id, "f-DU7654321-"+id
	r.payload = p
	return r
}

// TestFractionalTotalsShowNoAccountOfARefusedReport: a refused report
// declares its scale but discloses no totals, and the mixed-scale refusal
// withholds its account (ADR 0028; docs/manual/engine.md, "A venue report the
// engine refuses").
func TestFractionalTotalsShowNoAccountOfARefusedReport(t *testing.T) {
	d := at(time.March, 2)
	for name, js := range inBothFormats(t,
		scaledSnapshot("I", 50000, event.FractionalQuantityScale, at(time.March, 1)),
		scaledFill("I", "one", "buy", 10000, event.FractionalQuantityScale, d),
		foreignFill("two", 10000, event.FractionalQuantityScale, d), markOf("e3", event.FillEventType),
	) {
		t.Run(name, func(t *testing.T) {
			requireWithheldTotals(t, js, journalquery.Filter{})
		})
	}
	for name, js := range inBothFormats(t,
		foreignFill("one", 10000, event.FractionalQuantityScale, d), markOf("e1", event.FillEventType),
		foreignFill("two", 1, 0, d), markOf("e3", event.FillEventType),
	) {
		t.Run("mixed/"+name, func(t *testing.T) {
			if _, err := journalquery.Totals(js, journalquery.Filter{}); err == nil || !strings.Contains(err.Error(), "mixed quantity scales") || strings.Contains(err.Error(), "DU7654321") {
				t.Errorf("totals: %v, want the mixed scales refused, withheld", err)
			}
		})
	}
}

// TestARefusedReportWithholdsEveryIdentifier: a report the engine refused can
// name another account in any identifier, so fills, refusals and orders
// withhold them all (ADR 0028).
func TestARefusedReportWithholdsEveryIdentifier(t *testing.T) {
	d := at(time.March, 2)
	status := lifecycleRec("canceled", d)
	p := status.payload.(event.LimitOrderLifecyclePayload)
	p.InstrumentID = "DU7654321"
	status.payload = p
	for name, js := range inBothFormats(t, foreignFill("one", 3, 0, d), markOf("e1", event.FillEventType), status, markOf("e3", event.OrderLifecycleEventType)) {
		t.Run(name, func(t *testing.T) {
			for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
				"fills": journalquery.Fills, "refusals": journalquery.Refusals, "orders": journalquery.Orders,
			} {
				table, err := query(js, journalquery.Filter{})
				if err != nil || len(table.Rows) == 0 {
					t.Fatalf("%s: %v %v", report, table.Rows, err)
				}
				for _, row := range table.Rows {
					if strings.Contains(strings.Join(row, " "), "DU7654321") {
						t.Errorf("%s: row %v, want every account number withheld", report, row)
					}
				}
			}
		})
	}
}

// TestReconcileCountsRefusedFillsOfEveryJournal: with several journals,
// one that compared nothing does not hide another's refused fill, in
// either order (docs/manual/journal-query.md, "Example questions").
func TestReconcileCountsRefusedFillsOfEveryJournal(t *testing.T) {
	d := at(time.March, 2)
	a := load(t, "a", buildVersion(t, markVersion,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		limitFill("one", "sell", 10, 0, d), markOf("e2", event.FillEventType),
		cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 10})))
	b := load(t, "b", buildVersion(t, markVersion, cashSnap(at(time.January, 2), event.AccountPosition{InstrumentID: "AAA", Quantity: 10})))
	for name, js := range map[string][]journalquery.Journal{"refused first": {a, b}, "refused last": {b, a}} {
		t.Run(name, func(t *testing.T) {
			table, err := journalquery.Reconcile(js, journalquery.Filter{})
			var notReconciled *journalquery.RefusedFillsError
			if !errors.As(err, &notReconciled) || notReconciled.Count != 1 || !strings.Contains(err.Error(), "compared nothing in b") || len(table.Rows) != 1 {
				t.Errorf("reconcile = %v %v, want the refused fill and the empty journal both stated", table.Rows, err)
			}
		})
	}
}

// TestADamagedMarkQuotesNoAccount: the damage verdict on a mark stating an
// undeclared field prints no account number that field names (ADR 0028).
func TestADamagedMarkQuotesNoAccount(t *testing.T) {
	d := at(time.March, 2)
	mark := dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
		json.RawMessage(`{"input_id":"e1","input_type":"`+event.FillEventType+`","reason":"refused","\tDU7654321":"x"}`))
	for format, js := range inBothFormats(t, limitFill("one", "buy", 3, 0, d), mark) {
		_, err := journalquery.Totals(js, journalquery.Filter{})
		if err == nil || !strings.Contains(err.Error(), "refusal mark") || strings.Contains(err.Error(), "7654321") {
			t.Errorf("%s: %v, want the damaged mark refused with its account withheld", format, err)
		}
	}
}

// TestOrdersSelectsARefusedReportByItsRecordedInstrument: orders, like
// refusals, keeps a refused report whose recorded instrument is the one
// selected, and withholds the instrument in the output (ADR 0028).
func TestOrdersSelectsARefusedReportByItsRecordedInstrument(t *testing.T) {
	d := at(time.March, 2)
	status := lifecycleRec("canceled", d)
	p := status.payload.(event.LimitOrderLifecyclePayload)
	p.InstrumentID = "DU7654321"
	status.payload = p
	f, err := journalquery.NewFilter("", "DU7654321", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for name, js := range inBothFormats(t, status, markOf("e1", event.OrderLifecycleEventType)) {
		for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
			"refusals": journalquery.Refusals, "orders": journalquery.Orders,
		} {
			table, err := query(js, f)
			if err != nil || len(table.Rows) != 1 || strings.Contains(strings.Join(table.Rows[0], " "), "DU7654321") {
				t.Errorf("%s %s = %v %v, want the refused report, its instrument withheld", name, report, table.Rows, err)
			}
		}
	}
}

// TestReconcileCountsTrailingFillsOfAnEmptyJournal: a journal that compared
// nothing still has its fills after the baseline counted as unchecked in the
// combined verdict, unless trailing fills are allowed.
func TestReconcileCountsTrailingFillsOfAnEmptyJournal(t *testing.T) {
	d := at(time.March, 2)
	a := load(t, "a", buildVersion(t, markVersion,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		limitFill("one", "sell", 10, 0, d), markOf("e2", event.FillEventType),
		cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 10})))
	b := load(t, "b", buildVersion(t, markVersion,
		cashSnap(at(time.January, 2), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		limitFill("two", "buy", 2, 0, d)))
	for name, js := range map[string][]journalquery.Journal{"refused first": {a, b}, "refused last": {b, a}} {
		for _, allow := range []bool{false, true} {
			want := 1
			if allow {
				want = 0
			}
			_, err := journalquery.Reconcile(js, journalquery.Filter{AllowTrailingFills: allow})
			var notReconciled *journalquery.RefusedFillsError
			if !errors.As(err, &notReconciled) || notReconciled.Trailing != want || !strings.Contains(err.Error(), "compared nothing in b") {
				t.Errorf("%s, allowed %t: reconcile = %v, want %d trailing fill", name, allow, err, want)
			}
		}
	}
}

// TestReconcileCountsTrailingFillsBesideAnEmptyJournal: with no refusal or
// disagreement, a journal that compared nothing does not hide another
// journal's fills after its last snapshot (it prints no table, as for any
// empty journal), and -allow-trailing-fills still leaves the empty
// journal's failure.
func TestReconcileCountsTrailingFillsBesideAnEmptyJournal(t *testing.T) {
	a := load(t, "a", buildVersion(t, markVersion,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		limitFill("one", "buy", 2, 0, at(time.March, 4))))
	b := load(t, "b", buildVersion(t, markVersion, cashSnap(at(time.January, 2), event.AccountPosition{InstrumentID: "AAA", Quantity: 10})))
	for name, js := range map[string][]journalquery.Journal{"trailing first": {a, b}, "trailing last": {b, a}} {
		table, err := journalquery.Reconcile(js, journalquery.Filter{})
		if err == nil || !strings.Contains(err.Error(), "1 fills not yet covered by a snapshot") || !strings.Contains(err.Error(), "compared nothing in b") || journalquery.KeepsTable(err) || len(table.Rows) != 0 {
			t.Errorf("%s: reconcile = %v %v, want 1 trailing fill and the empty journal stated, with no table", name, table.Rows, err)
		}
		_, err = journalquery.Reconcile(js, journalquery.Filter{AllowTrailingFills: true})
		if err == nil || strings.Contains(err.Error(), "not yet covered") || !strings.Contains(err.Error(), "compared nothing in b") {
			t.Errorf("%s, trailing fills allowed: reconcile = %v, want only the empty journal stated", name, err)
		}
	}
}

// TestReconcileStatesADisagreementBesideAnEmptyJournal: a journal that
// compared nothing does not hide another's disagreement, and the table of
// what was compared is kept.
func TestReconcileStatesADisagreementBesideAnEmptyJournal(t *testing.T) {
	a := load(t, "a", buildVersion(t, markVersion,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		cashSnap(at(time.March, 3), event.AccountPosition{InstrumentID: "AAA", Quantity: 4})))
	b := load(t, "b", buildVersion(t, markVersion, cashSnap(at(time.January, 2), event.AccountPosition{InstrumentID: "AAA", Quantity: 10})))
	table, err := journalquery.Reconcile([]journalquery.Journal{a, b}, journalquery.Filter{})
	var disagreement *journalquery.DisagreementError
	if !errors.As(err, &disagreement) || !strings.Contains(err.Error(), "compared nothing in b") || !journalquery.KeepsTable(err) || len(table.Rows) != 1 {
		t.Errorf("reconcile = %v %v, want the disagreement and the empty journal both stated", table.Rows, err)
	}
}

// TestALateRefusedFillIsInTheSelection: a refused fill recorded on a day
// the selection holds is counted, whatever execution time it states.
func TestALateRefusedFillIsInTheSelection(t *testing.T) {
	late := limitFill("one", "sell", 10, 0, at(time.March, 2))
	late.payload = stamped{payload: late.payload, recorded: at(time.March, 6)}
	from, err := journalquery.NewFilter("", "", "2026-03-06", "")
	if err != nil {
		t.Fatal(err)
	}
	for name, js := range inBothFormats(t,
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		cashSnap(at(time.March, 5), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		late, markOf("e3", event.FillEventType),
		cashSnap(at(time.March, 7), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
	) {
		t.Run(name, func(t *testing.T) {
			var notReconciled *journalquery.RefusedFillsError
			if _, err := journalquery.Reconcile(js, from); !errors.As(err, &notReconciled) || notReconciled.Count != 1 {
				t.Errorf("reconcile from March 6: %v, want the late refused fill stated", err)
			}
		})
	}
}

// TestARefusedReportPrintsNothingItRecorded: a report the engine refused can
// name another account anywhere, inside a longer identifier or escaped in
// the engine's reason, so no view prints its identifiers, account or reason:
// each prints "(withheld)" and the input line (docs/manual/journal-query.md,
// "Refused reports"; ADR 0028; fail closed, AGENTS.md).
func TestARefusedReportPrintsNothingItRecorded(t *testing.T) {
	d := at(time.March, 2)
	fillRec := limitFill("one", "buy", 3, 0, d)
	fp := fillRec.payload.(event.TargetWeightFillPayload)
	fp.AccountID, fp.ClientOrderID, fp.FillID, fp.InstrumentID = "DU7654321", "orderDU7654321", "fillDU7654321", "xDU7654321"
	fillRec.payload = fp
	status := lifecycleRec("canceled", d)
	sp := status.payload.(event.LimitOrderLifecyclePayload)
	sp.ClientOrderID, sp.OrderID = "cDU7654321", "oDU7654321"
	status.payload = sp
	cleared := rec{journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, wireAt,
		event.RebalanceClearedPayload{AccountID: "DU7654321", AsOf: wireAt, DecisionID: "dDU7654321", ClientOrderIDs: []string{"cDU7654321"}, Operator: "oDU7654321", Detail: "hDU7654321"}}
	escaped := func(n, inputType string) rec {
		return dec(event.InputRefusedEventType, event.InputRefusedSchemaVersion, wireAt,
			event.InputRefusedPayload{InputID: n, InputType: inputType, Reason: `account "\tDU7654321" is not this engine's`})
	}
	for name, js := range inBothFormats(t, fillRec, escaped("e1", event.FillEventType), status, escaped("e3", event.OrderLifecycleEventType),
		cleared, escaped("e5", event.RebalanceClearedEventType)) {
		t.Run(name, func(t *testing.T) {
			for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
				"fills": journalquery.Fills, "refusals": journalquery.Refusals, "orders": journalquery.Orders, "operator": journalquery.Operator,
			} {
				table, err := query(js, journalquery.Filter{})
				if err != nil || len(table.Rows) == 0 {
					t.Fatalf("%s: %v %v", report, table.Rows, err)
				}
				for _, row := range table.Rows {
					line := strings.Join(row, " ")
					if strings.Contains(line, "7654321") || !strings.Contains(line, "(withheld)") || !strings.Contains(line, "line ") {
						t.Errorf("%s: row %v, want (withheld) and the input line", report, row)
					}
				}
			}
		})
	}
}

// TestADamagedMarkPrintsNoTextItRecorded: a damaged mark's verdict prints
// none of the mark's own text, an escaped key or an invalid value
// included, at either version (docs/manual/journal-query.md, "Refused
// reports"; ADR 0028).
func TestADamagedMarkPrintsNoTextItRecorded(t *testing.T) {
	d := at(time.March, 2)
	for name, payload := range map[string]struct {
		version uint32
		raw     string
	}{
		"version 1 escaped key": {event.InputRefusedSchemaVersion, `{"input_id":"e1","input_type":"` + event.FillEventType + `","reason":"refused","\tDU7654321":"x"}`},
		"version 2 escaped key": {event.InputProcessingFailedVersion, `{"input_id":"e1","input_type":"` + event.FillEventType + `","outcome":"refused","reason":"refused","\tDU7654321":"x"}`},
		"version 2 bad outcome": {event.InputProcessingFailedVersion, `{"input_id":"e1","input_type":"` + event.FillEventType + `","outcome":"\tDU7654321","reason":"refused"}`},
		"version 1 bad type":    {event.InputRefusedSchemaVersion, `{"input_id":"e1","input_type":"\tDU7654321","reason":"refused"}`},
		"version 2 bad type":    {event.InputProcessingFailedVersion, `{"input_id":"e1","input_type":"\tDU7654321","outcome":"refused","reason":"refused"}`},
	} {
		mark := dec(event.InputRefusedEventType, payload.version, wireAt, json.RawMessage(payload.raw))
		for format, js := range inBothFormats(t, limitFill("one", "buy", 3, 0, d), mark) {
			for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
				"orders": journalquery.Orders, "refusals": journalquery.Refusals, "totals": journalquery.Totals,
				"positions": journalquery.Positions, "reconcile": journalquery.Reconcile, "operator": journalquery.Operator,
			} {
				_, err := query(js, journalquery.Filter{})
				if err == nil || !strings.Contains(err.Error(), "refusal mark") || strings.Contains(err.Error(), "7654321") {
					t.Errorf("%s/%s/%s: %v, want the damaged mark refused with none of its text", name, format, report, err)
				}
			}
		}
	}
}

// TestAProcessingFailureNamingNoCauseIsDamage: an otherwise valid
// processing-failure mark naming no cause is not one the engine wrote
// (replay.Stamp), so every view, fills included, reports damage, never a
// processing failure, and says it names no cause (ADR 0027).
func TestAProcessingFailureNamingNoCauseIsDamage(t *testing.T) {
	d := at(time.March, 2)
	mark := dec(event.InputRefusedEventType, event.InputProcessingFailedVersion, wireAt,
		stamped{payload: event.InputProcessingFailedPayload{InputID: "e2", InputType: event.FillEventType, Outcome: event.OutcomeProcessingFailed, Reason: "broken"}, uncaused: true})
	for format, js := range inBothFormats(t, limitFill("one", "buy", 3, 0, d), limitFill("two", "buy", 2, 0, d), mark) {
		for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
			"orders": journalquery.Orders, "refusals": journalquery.Refusals, "totals": journalquery.Totals, "fills": journalquery.Fills,
			"positions": journalquery.Positions, "reconcile": journalquery.Reconcile, "operator": journalquery.Operator,
		} {
			_, err := query(js, journalquery.Filter{})
			if err == nil || errors.Is(err, journal.ErrProcessingFailed) || !strings.Contains(err.Error(), "names no cause") {
				t.Errorf("%s/%s: %v, want damage naming no cause", format, report, err)
			}
		}
	}
}

// TestARefusedObservationIsListedUnderItsOwnAccount: the engine can refuse a
// broker snapshot or reconciliation for naming another account, so refusals
// lists one under the account its input names when that account_id is one
// string stated once, and under every account filter when it cannot be read
// so (fail closed, AGENTS.md; docs/manual/journal-query.md, "Refused
// reports"). The account stays withheld, as every value in a marked file is.
func TestARefusedObservationIsListedUnderItsOwnAccount(t *testing.T) {
	const version = "boost/1.46.0+test"
	d := at(time.March, 2)
	other := cashSnap(at(time.January, 1))
	p := other.payload.(event.AccountCashSnapshotPayload)
	p.AccountID = "DU7654321"
	other.payload = p
	journals := map[string][]rec{
		// The journal's records name only account I, so a guessed account
		// would be I.
		"one account":  {cashSnap(at(time.January, 1))},
		"two accounts": {cashSnap(at(time.January, 1)), other},
	}
	observations := map[string]string{
		event.BrokerSnapshotEventType: `"open_orders":[]`,
		event.ReconciliationEventType: `"total_cash":123`,
	}
	accounts := map[string]struct {
		payload  string
		ofI, ofB bool
		repeats  bool
	}{
		// BODY is the observation's other field; stated twice, it makes
		// the payload invalid while its account stays readable.
		"names B":            {`{"account_id":"DU7654321",BODY}`, false, true, false},
		"names B, invalid":   {`{"account_id":"DU7654321",BODY,BODY}`, false, true, true},
		"names no account":   {`{BODY}`, true, true, false},
		"names it twice":     {`{"account_id":"DU7654321","account_id":"I",BODY}`, true, true, true},
		"names it in a case": {`{"account_id":"DU7654321","Account_ID":"I",BODY}`, true, true, true},
		"names a number":     {`{"account_id":7654321,BODY}`, true, true, false},
		"names it empty":     {`{"account_id":"",BODY}`, true, true, false},
		"names null":         {`{"account_id":null,BODY}`, true, true, false},
		"is not an object":   {`[{BODY}]`, true, true, false},
	}
	for setup, before := range journals {
		for typ, body := range observations {
			for name, c := range accounts {
				in := rec{journal.KindInput, typ, event.BrokerSnapshotSchemaVersion, d, json.RawMessage(strings.ReplaceAll(c.payload, "BODY", body))}
				if typ == event.ReconciliationEventType {
					in.schema = event.ReconciliationSchemaVersion
				}
				recs := append(append([]rec{}, before...), in, markOf(fmt.Sprintf("e%d", len(before)+1), typ))
				for format, raw := range map[string][]byte{
					"log":     buildLogVersion(t, version, false, recs...),
					"journal": buildVersion(t, version, recs...),
				} {
					t.Run(setup+"/"+typ+"/"+name+"/"+format, func(t *testing.T) {
						// A repeated key is refused by the shared reader at
						// load (ADR 0027, "How it is read").
						if c.repeats {
							loadRefused(t, format, raw, 0)
							return
						}
						js := []journalquery.Journal{load(t, format, raw)}
						for account, want := range map[string]bool{"I": c.ofI, "DU7654321": c.ofB, "DU1111111": c.ofI && c.ofB} {
							got, err := journalquery.Refusals(js, journalquery.Filter{Account: account})
							if err != nil {
								t.Fatalf("refusals of account %s: %v", account, err)
							}
							var listed bool
							for row := range got.Rows {
								if cell(got, row, "event") == "report-refused" {
									listed = true
									if v := cell(got, row, "account"); v != "(withheld)" {
										t.Errorf("refusals of account %s: account = %q, want it withheld", account, v)
									}
								}
							}
							if listed != want {
								t.Errorf("refusals of account %s = %v, want the refused observation listed: %t", account, got.Rows, want)
							}
						}
					})
				}
			}
		}
	}
}
