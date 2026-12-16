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
// its neighbour), as the journal would hold it, and returns its payload as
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
		!strings.Contains(alarms[0].Body, "The automatic sale waits for a fresh account reading") {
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
