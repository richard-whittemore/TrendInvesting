package report_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// engineWireFixture adds to s the record the engine's tests journal into
// internal/targetweight/testdata/wire/name (internal/targetweight,
// TestTheHandlerJournalsTheMarginAlarmAndTheWithheldSaleTheReporterReads and
// its neighbours), as the journal would hold it, and returns its payload as
// the reporter's decoder reads it (ADR 0015).
func (s *stream) engineWireFixture(name, eventType string) json.RawMessage {
	s.t.Helper()
	raw, err := os.ReadFile("../targetweight/testdata/wire/" + name)
	if err != nil {
		s.t.Fatal(err)
	}
	var record struct {
		ID            string          `json:"id"`
		Type          string          `json:"type"`
		SchemaVersion uint32          `json:"schema_version"`
		EventTime     time.Time       `json:"event_time"`
		CausationID   string          `json:"causation_id"`
		Payload       json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		s.t.Fatal(err)
	}
	if record.Type != eventType {
		s.t.Fatalf("%s holds %s, want %s", name, record.Type, eventType)
	}
	sum := sha256.Sum256(record.Payload)
	s.seq++
	s.out = append(s.out, event.Envelope{
		ID: record.ID, Type: record.Type, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: record.SchemaVersion,
		EventTime: record.EventTime, RecordedAt: record.EventTime, Sequence: s.seq, CausationID: record.CausationID,
		Source: "test", StrategyVersion: "v", ConfigurationHash: "h", PayloadHash: hex.EncodeToString(sum[:]), Payload: record.Payload,
	})
	return record.Payload
}

// TestTheReporterReadsTheEnginesWireFixtures: the reporter decodes the
// margin alarm, the withheld sale and the reconciliation result as the
// engine's tests journal them, and states what it reads from each (ADR 0015).
func TestTheReporterReadsTheEnginesWireFixtures(t *testing.T) {
	s := newStream(t)
	at := time.Date(2025, time.January, 3, 18, 0, 0, 0, time.UTC)
	s.add(event.MarginReadingEventType, event.MarginReadingSchemaVersion, "margin:0", at,
		event.MarginReadingPayload{AccountID: "joint", AsOf: at, Currency: "USD", NetLiquidation: 4000, ExcessLiquidity: 400})
	s.engineWireFixture("margin-alarm.json", event.MarginAlarmEventType)
	s.engineWireFixture("sale-withheld.json", event.SaleWithheldEventType)
	s.engineWireFixture("reconciliation-result.json", event.ReconciliationResultEventType)
	got := alertsOf(t, s)

	alarms := ofKind(got, report.KindMarginAlarm)
	if len(alarms) != 1 || alarms[0].Severity != report.Urgent || alarms[0].AccountID != "joint" ||
		!strings.Contains(alarms[0].Body, "Excess Liquidity 400.00 of net liquidation 4000.00, 10.00%") ||
		!strings.Contains(alarms[0].Body, "warning below 40%, urgent below 20%") ||
		!strings.Contains(alarms[0].Body, "margin reading") || !strings.Contains(alarms[0].Body, "since 2025-01-03T18:00:00Z") ||
		!strings.Contains(alarms[0].Body, "the automatic sale was withheld to wait for a fresh account reading") {
		t.Errorf("margin alarm alerts %+v, want one urgent alert stating the reading and thresholds", alarms)
	}

	var stale []report.Alert
	for _, a := range got {
		if strings.HasPrefix(a.Key, "missing-data:sale-withheld:") {
			stale = append(stale, a)
		}
	}
	if len(stale) != 1 || stale[0].Severity != report.Urgent ||
		!strings.Contains(stale[0].Title, "sale of SPY withheld (stale-broker-snapshot)") ||
		!strings.Contains(stale[0].Body, "tw-4fcdb588642583d11b57e79f") || !strings.Contains(stale[0].Body, "margin-urgent") {
		t.Errorf("withheld sale alerts %+v, want one urgent alert naming the instrument, reason, order and trigger", stale)
	}

	results := ofKind(got, report.KindReconciliation)
	if len(results) != 1 || results[0].AccountID != "joint" ||
		!strings.Contains(results[0].Title, "unexplained") || !strings.Contains(results[0].Title, "close-snapshot:snapshot:1") ||
		!strings.Contains(results[0].Body, "an unexplained difference in [SPY]") || !strings.Contains(results[0].Body, "against the book snapshot:0") {
		t.Errorf("reconciliation alerts %+v, want one for close-snapshot:snapshot:1 naming the scope [SPY] and the book snapshot:0", results)
	}
}

// TestTheReporterReadsTheEnginesDecisionFixtures: the reporter reads the
// month's decision, its skipped trade and its missing-mark refusal as the
// engine's tests journal them (internal/targetweight,
// TestTheHandlerJournalsTheMonthsDecisionSkipAndRefusalTheReporterReads).
// The withheld pick is paged once, so its refusal raises no page of its own
// (ADR 0026, amendment of 2026-10-29), and the summary lists the decision,
// the skip and the refusal (ADR 0026, point 8). The journal holds the
// refused order's strategy.order.planned before its refusal; it is left out
// here, so the order's line is read from the refusal alone.
func TestTheReporterReadsTheEnginesDecisionFixtures(t *testing.T) {
	const account = "DUIRA"
	raw, err := os.ReadFile("../../cmd/engine/testdata/momentum-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.AccountID = account
	s := &stream{t: t, account: account}
	s.add(event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), "configuration", time.Date(2025, time.January, 2, 13, 0, 0, 0, time.UTC), cfg)
	s.engineWireFixture("targets-decided.json", event.TargetsDecidedEventType)
	s.engineWireFixture("order-skipped.json", event.OrderSkippedEventType)
	s.engineWireFixture("order-refused.json", event.OrderRefusedEventType)

	got := alertsOf(t, s)
	picks := ofKind(got, report.KindPickWithheld)
	if len(picks) != 1 || picks[0].AccountID != account || !strings.Contains(picks[0].Title, "BBB withheld this month (missing mark: unknown") ||
		!strings.Contains(picks[0].Body, "session ending 2025-02-28") || !strings.Contains(picks[0].Body, "no mark recorded for BBB") {
		t.Errorf("withheld pick alerts %+v, want one for BBB in the session ending 2025-02-28", picks)
	}
	if refusals := ofKind(got, report.KindRefusal); len(refusals) != 0 {
		t.Errorf("refusal alerts %+v, want none beside the withheld pick's page", refusals)
	}

	decided, err := report.Summarize(s.out, "2025-02-28", "SPY")
	if err != nil {
		t.Fatal(err)
	}
	if len(decided.Decisions) != 1 {
		t.Fatalf("decisions %+v, want one", decided.Decisions)
	}
	d := decided.Decisions[0]
	if d.Outcome != event.TargetsOutcomeDecided || len(d.Targets) != 3 || d.Targets[2].InstrumentID != "IEF" || d.Targets[2].Weight != 0.49 ||
		len(d.WithheldPicks) != 1 || d.WithheldPicks[0].InstrumentID != "BBB" || d.WithheldPicks[0].Reason != event.RefusedMissingMark {
		t.Errorf("decision %+v, want three targets, IEF at 0.49, and BBB withheld for its mark", d)
	}

	traded, err := report.Summarize(s.out, "2025-03-03", "SPY")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2025, time.March, 3, 14, 34, 0, 0, time.UTC)
	skip := report.SkippedLine{At: at, ClientOrderID: "tw-e42396be844d3d946f271d5f", InstrumentID: "IEF", Side: event.OrderSideBuy,
		Reason: event.OrderSkippedScaledBelowOneShare, Shares: 0.08018185077450772}
	if len(traded.Skipped) != 1 || traded.Skipped[0] != skip {
		t.Errorf("skipped %+v, want %+v", traded.Skipped, skip)
	}
	refused := report.OrderLine{ClientOrderID: "tw-3963f281ca5794a3b89e7ea2", InstrumentID: "BBB", Side: event.OrderSideBuy, Quantity: 1,
		LimitPrice: 110.77, Status: report.OrderRefused, Reason: event.RefusedMissingMark}
	if traded.Refusals != 1 || len(traded.Orders) != 1 || traded.Orders[0] != refused {
		t.Errorf("orders %+v with %d refusals, want %+v", traded.Orders, traded.Refusals, refused)
	}
}
