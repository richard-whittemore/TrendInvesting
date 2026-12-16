package targetweight_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

var updateWireFixtures = flag.Bool("update-wire-fixtures", false, "rewrite internal/targetweight/testdata/wire from the handler's output")

// wireRecord is the part of a journalled envelope the programs that read the
// engine's log depend on: its identity, schema version and payload. The
// sequence, hashes and configuration are not held, so a changed
// configuration does not change a fixture (ADR 0015).
type wireRecord struct {
	ID            string          `json:"id"`
	Type          string          `json:"type"`
	SchemaVersion uint32          `json:"schema_version"`
	EventTime     time.Time       `json:"event_time"`
	CausationID   string          `json:"causation_id,omitempty"`
	Payload       json.RawMessage `json:"payload"`
}

// holdWireFixture compares what the handler journalled with the synthetic
// fixture the reporter's tests decode (internal/report,
// TestTheReporterReadsTheEnginesWireFixtures), so a changed field name on
// either side fails a test (ADR 0015).
// The record is stamped by replay.Stamp from the input that caused it, as
// the journal stamps every decision.
func holdWireFixture(t *testing.T, name string, input, e event.Envelope) {
	t.Helper()
	e = replay.Stamp(input, e, 1)
	got, err := json.MarshalIndent(wireRecord{ID: e.ID, Type: e.Type, SchemaVersion: e.SchemaVersion, EventTime: e.EventTime, CausationID: e.CausationID, Payload: e.Payload}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "wire", name)
	if *updateWireFixtures {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("the handler journalled\n%s\nthe fixture %s holds\n%s", got, name, want)
	}
}

// TestTheHandlerJournalsTheMarginAlarmAndTheWithheldSaleTheReporterReads: an
// urgent margin reading beside a stale broker snapshot journals the alarm and
// the withheld sale that the fixtures hold (ADR 0019, amendment of
// 2026-10-17, reading 1).
func TestTheHandlerJournalsTheMarginAlarmAndTheWithheldSaleTheReporterReads(t *testing.T) {
	h, s := configured(t)
	mustApply(t, h, s.broker(t, "k0", borrowing(sessionEnd(0))))
	at := sessionEnd(1).Add(-3 * time.Hour)
	in := s.marginReading(t, "margin:0", marginReading(at, 0.1))
	out := mustApply(t, h, in)
	if len(out) != 2 || out[0].Type != event.MarginAlarmEventType || out[1].Type != event.SaleWithheldEventType {
		t.Fatalf("emitted %+v, want the alarm and the withheld sale", out)
	}
	holdWireFixture(t, "margin-alarm.json", in, out[0])
	holdWireFixture(t, "sale-withheld.json", in, out[1])
}

// TestTheHandlerJournalsTheReconciliationResultTheReporterReads: a close
// snapshot holding three SPY no fill explains journals the result the
// fixture holds (ADR 0019, amended 2026-10-21).
func TestTheHandlerJournalsTheReconciliationResultTheReporterReads(t *testing.T) {
	h, s := bookedBoost(t)
	in := boostSnapshot(t, s, "snapshot:1", 1, 150)
	out := mustApply(t, h, in)
	if len(out) != 2 || out[0].Type != event.ReconciliationResultEventType {
		t.Fatalf("want the check's result and the engine state, got %+v", out)
	}
	holdWireFixture(t, "reconciliation-result.json", in, out[0])
}

// TestTheHandlerJournalsTheMatchedCashResultTheAdapterReads: a morning
// reading whose cash and holdings match the book journals the result with
// cash compared that the IBKR adapter's book basis counts as explained cash
// (adapter/ibkr/tests/test_reconciliation_result_fixture.py).
func TestTheHandlerJournalsTheMatchedCashResultTheAdapterReads(t *testing.T) {
	h, s := cashBookedBoost(t)
	in := reconciliationInput(t, s, "reconciliation:1", observation("joint", 147, -4700))
	out := mustApply(t, h, in)
	if len(out) != 1 || out[0].Type != event.ReconciliationResultEventType {
		t.Fatalf("want the result alone, got %+v", out)
	}
	holdWireFixture(t, "reconciliation-result-matched.json", in, out[0])
}
