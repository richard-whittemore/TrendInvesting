package risklimit

import (
	"reflect"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A discarded IRA decision must leave the live gate unchanged (ADR 0017).
// Check the actual storage returned by StageIRADecision, including the
// ledger inside the gate. A nil field needs a fixture or a reason to share.
func TestStageIRADecisionIsolatesMutableFields(t *testing.T) {
	limits := event.MarginLimits{MaxExposure: 1, MaxOrdersPerDecision: 10, MaxOrderFraction: 0.7, PriceBand: 0.05}
	live, err := NewIRAGate("ira", limits, event.TradingModeDryRun, 0, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	live.pendingCash = []pendingCash{{inputID: "reconciliation:1"}}
	index := make([]*ledgerSell, 2)
	live.ledger.byInstrument["SPY"] = index[:0]
	live.ledger.release("tw-1", "SPY", 10)
	staged := live.StageIRADecision()

	// Shared storage is never written on the IRA decision path.
	shared := map[string]string{
		"scope":                  "degrade clones the slice before appending or sorting",
		"cashScope":              "a state change copies or clears the cash scope",
		"orderScope":             "a state change copies or clears the order scope",
		"orderInstruments":       "the freeze check only looks up instruments",
		"broker":                 "the holding and freshness checks only read the snapshot",
		"urgentWithheld":         "only margin alarms withhold urgent sales",
		"exitWithheld":           "only Boost withholds exit sales",
		"attempts":               "only the margin account attempts a sale back to 98%",
		"pending":                "only a margin sale consumes a pending sale ID",
		"retiredSales":           "only margin sale retirement counts attempts",
		"fills":                  "synthetic cancellations record no executions",
		"book":                   "reconciliation runs outside the decision",
		"changes":                "order releases and cancellations move no cash or shares",
		"classified":             "no reconciliation or change to positions occurs",
		"reported":               "only reconciliation reports residuals",
		"reportedAsOf":           "only reconciliation dates residuals",
		"haltedOn":               "only reconciliation records unverifiable readings",
		"corporateActions":       "corporate actions arrive as separate inputs",
		"cashMovements":          "transfers arrive as separate inputs",
		"costs":                  "costs and restatements arrive as separate inputs",
		"flex":                   "Flex status arrives as a separate input",
		"ledger.held":            "only snapshots record holdings",
		"ledger.refs":            "only snapshots add references",
		"ledger.openOrders":      "only broker snapshots add open order readings",
		"ledger.rejected":        "only Boost recovery restores rejected venue owners",
		"ledger.echoes":          "only broker snapshots and Boost recovery record client and venue pairings",
		"ledger.recoveredEchoes": "only Boost recovery restores additional venue claims",
		"ledger.firstEcho":       "only broker snapshots record the first echo",
		"ledger.unknown":         "synthetic cancellations have no venue ID to match to an unknown sell",
	}
	check := func(prefix string, original, next reflect.Value) {
		for i := range original.NumField() {
			field := original.Field(i)
			switch field.Kind() {
			case reflect.Map, reflect.Slice, reflect.Pointer:
				name := prefix + original.Type().Field(i).Name
				if shared[name] != "" {
					delete(shared, name)
					continue
				}
				if field.IsNil() || next.Field(i).IsNil() || field.Pointer() == next.Field(i).Pointer() {
					t.Errorf("%s: demonstrate independent storage or document why the IRA decision never writes it", name)
				}
			}
		}
	}
	check("", reflect.ValueOf(live).Elem(), reflect.ValueOf(staged).Elem())
	check("ledger.", reflect.ValueOf(live.ledger), reflect.ValueOf(staged.ledger))
	for name := range shared {
		t.Errorf("stale shared field %s", name)
	}
	staged.ledger.release("tw-2", "SPY", 5)
	if index[1] != nil {
		t.Error("staged release wrote into the live sell index's spare capacity")
	}
}
