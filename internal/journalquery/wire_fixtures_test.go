package journalquery_test

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// wireAt is the time a fixture that states none is journalled at.
var wireAt = time.Date(2026, time.October, 17, 14, 30, 5, 0, time.UTC)

// readWire decodes the fixture at path, from this package's directory, into v.
func readWire(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// engineWire is the decision the engine's tests journal into
// internal/targetweight/testdata/wire/name (ADR 0015).
func engineWire(t *testing.T, name string) rec {
	t.Helper()
	var env event.Envelope
	readWire(t, "../targetweight/testdata/wire/"+name, &env)
	return dec(env.Type, env.SchemaVersion, env.EventTime, env.Payload)
}

// adapterWire is each report the IBKR adapter's tests write into
// adapter/ibkr/tests/testdata/name, as the inputs the engine journals.
func adapterWire(t *testing.T, name string) []rec {
	t.Helper()
	var reports []struct {
		EventType     string          `json:"event_type"`
		SchemaVersion uint32          `json:"schema_version"`
		Payload       json.RawMessage `json:"payload"`
	}
	readWire(t, "../../adapter/ibkr/tests/testdata/"+name, &reports)
	var out []rec
	for _, r := range reports {
		out = append(out, rec{journal.KindInput, r.EventType, r.SchemaVersion, wireAt, r.Payload})
	}
	return out
}

// operatorWire is the record the operator tool writes into the engine's
// inbox fixture name, as the input the engine journals.
func operatorWire(t *testing.T, name string) rec {
	t.Helper()
	var env event.Envelope
	readWire(t, "../operator/testdata/"+name, &env)
	return rec{journal.KindInput, env.Type, env.SchemaVersion, wireAt, env.Payload}
}

// wireInput is the synthetic input a journal of decisions alone needs for
// its span.
func wireInput() rec {
	return rec{journal.KindInput, event.SessionClosedEventType, event.SessionClosedSchemaVersion, wireAt, map[string]string{"x": "y"}}
}

// requireRows checks report's rows over recs, without the journal and
// sequence columns, each cell separated by "|".
func requireRows(t *testing.T, report func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error), recs []rec, want ...string) {
	t.Helper()
	table, err := report([]journalquery.Journal{load(t, "wire.journal", build(t, recs...))}, journalquery.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range table.Rows {
		got = append(got, strings.Join(row[2:], "|"))
	}
	if !slices.Equal(got, want) {
		t.Errorf("rows\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestJournalQueryReadsTheEnginesWireFixtures: journal-query lists the
// release, skip, refusal and withheld sales the engine's tests journal, with
// each field it prints (ADR 0015).
func TestJournalQueryReadsTheEnginesWireFixtures(t *testing.T) {
	recs := []rec{wireInput()}
	for _, name := range []string{"order-released.json", "order-skipped.json", "order-refused.json", "sale-withheld.json", "sale-withheld-incident.json"} {
		recs = append(recs, engineWire(t, name))
	}
	requireRows(t, journalquery.Orders, recs,
		"2025-02-28|DUIRA|AAA|released|sell|62|48.26|mode=paper,send=true,client_order_id=tw-f1ad18a7d3a715ad2b4c51f7",
		"2025-03-03|DUIRA|IEF|skipped|buy|0|3894.00|scaled-below-one-share: 0.080182 shares wanted",
		"2025-03-03|DUIRA|BBB|refused|buy|1|110.77|missing-mark")
	requireRows(t, journalquery.Refusals, recs,
		"2025-03-03|DUIRA|BBB|refused|missing-mark|no mark recorded for BBB at or after the session's close",
		"2025-01-03|joint|SPY|sale-withheld|stale-broker-snapshot|broker snapshot k0 is 21h0m0s old at the trigger; the most allowed is 30m0s; the sale waits for a fresh snapshot",
		"2025-01-30|joint|SPY|sale-withheld|broker-values-unreadable|broker snapshot broker:20 could not read open-orders; act by hand")
}

// TestJournalQueryReadsTheAdaptersReportFixtures: journal-query lists the
// acknowledgement, fills and retirement the IBKR adapter's tests write, with
// each field it prints (ADR 0015, ADR 0025).
func TestJournalQueryReadsTheAdaptersReportFixtures(t *testing.T) {
	requireRows(t, journalquery.Orders, slices.Concat(adapterWire(t, "paper_reports.json"), adapterWire(t, "paper_retired.json")),
		"2026-10-17|DU0000001|SPY|lifecycle-submitted|buy|9|401.50|tw-paper-1",
		"2026-10-17|DU0000001|SPY|retired|buy|9|401.50|tw-paper-1: session over, by adapter at 2026-10-17T13:30:00Z: order tw-paper-1 was released for the session of 2026-10-16, not today's (2026-10-17); its session is over, so it is never sent (docs/manual/paper-trading.md)")
	requireRows(t, journalquery.Fills, adapterWire(t, "paper_reports.json"),
		"2026-10-17|SPY|buy|4|401.25|1.00|tw-paper-1|0001f4e8.paper.01.01|not recorded|-",
		"2026-10-17|SPY|buy|5|401.30|0.35|tw-paper-1|0001f4e8.paper.02.01|not recorded|-")
}

// TestJournalQueryReadsTheOperatorToolsFixtures: journal-query lists the kill
// switch, the clearance and the fresh run's approval the operator tool's
// tests write, with the previous log and the incident in force (ADR 0015; ADR 0026,
// points 3 and 5; ADR 0027).
func TestJournalQueryReadsTheOperatorToolsFixtures(t *testing.T) {
	var approval json.RawMessage
	readWire(t, "../../cmd/operator/testdata/run-approved-fresh.json", &approval)
	requireRows(t, journalquery.Operator, []rec{
		operatorWire(t, "kill-switch.json"), operatorWire(t, "rebalance-cleared.json"),
		{journal.KindInput, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, wireAt, approval},
	},
		"2026-10-17T14:30:05Z|acct-fixture-1|kill-switch|engaged|owner|synthetic fixture",
		"2026-10-17T14:30:05Z|acct-fixture-1|rebalance-cleared|cleared decision-fixture-1: order-fixture-1;order-fixture-2|owner|synthetic fixture",
		"2026-10-17T14:30:05Z|joint|run-approved|after run-1.log, latched true; incident engine-state:joint:1 in force, degraded on SPY;total-cash, orders order-fixture-1 (SPY) (each freezing its instrument), sale attempted true|owner|-")
}

// TestJournalQueryReadsTheAdaptersSnapshotFixture: journal-query takes the
// holding of the account snapshot the IBKR adapter's tests write, so a later
// one that agrees reconciles (ADR 0015, ADR 0025).
func TestJournalQueryReadsTheAdaptersSnapshotFixture(t *testing.T) {
	var payload json.RawMessage
	readWire(t, "../../adapter/ibkr/tests/testdata/account_snapshot.json", &payload)
	snapshot := rec{journal.KindInput, event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, wireAt, payload}
	requireRows(t, journalquery.Reconcile, []rec{snapshot, snapshot}, "2026-10-17|DU0000001|SPY|147|147|ok")
}
