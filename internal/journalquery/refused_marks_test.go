package journalquery_test

import (
	"errors"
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

// maskedReason is markOf's reason as journal-query prints it.
const maskedReason = "report for account <account …67> refused"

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
			totals, err := journalquery.Totals(js, journalquery.Filter{})
			if err != nil {
				t.Fatalf("totals: %v", err)
			}
			if last := len(totals.Rows) - 1; last < 0 || cell(totals, last, "fills") != "1" || cell(totals, last, "bought") != "3" || cell(totals, last, "commission") != "0.20" {
				t.Errorf("totals = %v, want one fill of 3 shares, commission 0.20", totals.Rows)
			}
			positions, err := journalquery.Positions(js, journalquery.Filter{})
			if err != nil || len(positions.Rows) != 1 || cell(positions, 0, "position") != "13" {
				t.Errorf("positions = %v %v, want one fill leaving 13", positions.Rows, err)
			}
			if _, err := journalquery.Reconcile(js, journalquery.Filter{}); err != nil {
				t.Errorf("reconcile: %v", err)
			}
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil {
				t.Fatalf("refusals: %v", err)
			}
			if got := strings.Join(columnOf(refusals, "seq"), ","); got != "2,6" {
				t.Errorf("refusals seq = %s, want 2,6 (%v)", got, refusals.Rows)
			}
			for row := range refusals.Rows {
				if cell(refusals, row, "event") != "report-refused" || cell(refusals, row, "reason") != maskedReason || !strings.Contains(cell(refusals, row, "detail"), event.FillEventType) {
					t.Errorf("refusals row %d = %v", row, refusals.Rows[row])
				}
			}
			fills, err := journalquery.Fills(js, journalquery.Filter{})
			if err != nil || len(fills.Rows) != 3 || cell(fills, 0, "reason") != maskedReason {
				t.Errorf("fills = %v %v, want the masked reason", fills.Rows, err)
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
			want := []string{"released", "engine-refused-lifecycle-canceled", "engine-refused-retired"}
			if got := columnOf(orders, "event"); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("orders events = %v, want %v", got, want)
			}
			for row := 1; row < 3; row++ {
				if note := cell(orders, row, "note"); !strings.Contains(note, "c1") || !strings.HasSuffix(note, "refused by the engine: "+maskedReason) {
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
			if action := cell(operator, 0, "action"); action != "refused, not cleared d1: c1: "+maskedReason {
				t.Errorf("action = %q", action)
			}
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil || len(refusals.Rows) != 1 || cell(refusals, 0, "instrument") != "-" || cell(refusals, 0, "detail") != event.RebalanceClearedEventType+": d1: c1" {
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
	} {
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
// every report but fills refuses with the damage verdict, never claiming a
// count, and fills shows every fill "not recorded"; account numbers stay
// masked in either verdict (fail closed, AGENTS.md; ADR 0028).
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
						t.Errorf("%s: %v, want counted %t, masked", report, err, c.counted)
					}
					if !c.counted && !strings.Contains(err.Error(), "refusal mark") {
						t.Errorf("%s: %v, want the damage verdict", report, err)
					}
				}
				fills, err := journalquery.Fills(js, journalquery.Filter{})
				if c.counted {
					if err == nil || !errors.Is(err, journal.ErrProcessingFailed) || strings.Contains(err.Error(), "DU1234567") {
						t.Errorf("fills: %v, want the processing failure, masked", err)
					}
					return
				}
				if err != nil || len(fills.Rows) != 1 || cell(fills, 0, "engine") != "not recorded" {
					t.Errorf("fills = %v %v, want the fill not recorded", fills.Rows, err)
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
			totals, err := journalquery.Totals(js, journalquery.Filter{})
			if last := len(totals.Rows) - 1; err != nil || last < 0 || cell(totals, last, "fills") != "1" || cell(totals, last, "bought") != "3" || cell(totals, last, "commission") != "0.20" {
				t.Errorf("totals = %v %v, want one fill of 3 shares", totals.Rows, err)
			}
			positions, err := journalquery.Positions(js, journalquery.Filter{})
			if err != nil || len(positions.Rows) != 1 || cell(positions, 0, "position") != "13" {
				t.Errorf("positions = %v %v, want 13", positions.Rows, err)
			}
			if _, err := journalquery.Reconcile(js, journalquery.Filter{}); err != nil {
				t.Errorf("reconcile: %v", err)
			}
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil || strings.Join(columnOf(refusals, "seq"), ",") != "3" {
				t.Errorf("refusals = %v %v, want the refused delivery", refusals.Rows, err)
			}
		})
	}
}

// TestARefusedFillAfterTheLastSnapshotIsUnchecked: IBKR may still have made
// a trade the engine refused (docs/manual/journal-query.md), so a refused
// fill no snapshot has covered leaves reconcile unfinished, as an unchecked
// fill does (fail closed, AGENTS.md).
func TestARefusedFillAfterTheLastSnapshotIsUnchecked(t *testing.T) {
	d := at(time.March, 2)
	recs := []rec{
		cashSnap(at(time.January, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		cashSnap(at(time.March, 1), event.AccountPosition{InstrumentID: "AAA", Quantity: 10}),
		limitFill("one", "sell", 10, 0, d), markOf("e3", event.FillEventType),
	}
	for name, js := range inBothFormats(t, recs...) {
		t.Run(name, func(t *testing.T) {
			_, err := journalquery.Reconcile(js, journalquery.Filter{})
			var trailing *journalquery.TrailingFillsError
			if !errors.As(err, &trailing) || trailing.Count != 1 || !strings.Contains(err.Error(), "refused") {
				t.Errorf("reconcile: %v, want the refused fill unchecked", err)
			}
			if _, err := journalquery.Reconcile(js, journalquery.Filter{AllowTrailingFills: true}); err != nil {
				t.Errorf("reconcile allowing trailing fills: %v", err)
			}
		})
	}
}

// TestARefusedReportsAccountIsMasked: a report the engine refused can name
// another account (docs/manual/engine.md, "A venue report the engine
// refuses"), so its account column is masked as its reason is (ADR 0028),
// and the account and date filters apply to it.
func TestARefusedReportsAccountIsMasked(t *testing.T) {
	d := at(time.March, 2)
	foreign := limitFill("one", "buy", 3, 0, d)
	p := foreign.payload.(event.TargetWeightFillPayload)
	p.AccountID = "DU7654321"
	foreign.payload = p
	for name, js := range inBothFormats(t, foreign, markOf("e1", event.FillEventType)) {
		t.Run(name, func(t *testing.T) {
			refusals, err := journalquery.Refusals(js, journalquery.Filter{})
			if err != nil || len(refusals.Rows) != 1 || cell(refusals, 0, "account") != "<account …21>" {
				t.Errorf("refusals = %v %v, want the account masked", refusals.Rows, err)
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
