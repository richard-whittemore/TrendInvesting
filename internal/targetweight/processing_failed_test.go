package targetweight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// failedLogVersion is the strategy version the committed log of a processing
// failure was written under: evidence of the record's version 2, so a later
// rules version does not rewrite it (ADR 0016).
const failedLogVersion = "momentum/1.44.0+fixture"

// heldByTheGate is unknownToTheGate with the order held by the gate too, so
// the run reads a report on it.
func heldByTheGate(t *testing.T, path, instrument string) (*Handler, event.OrderReleasedPayload) {
	t.Helper()
	h, o := unknownToTheGate(t, path, instrument)
	if err := h.gate.RestoreReleased(o, nil, time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	return h, o
}

// lastSellWhoseBuysCannotBePlanned is a momentum run whose one working sell,
// returned, is the last of a rebalance with a buy no reservation represents.
// No stream of inputs makes that buy; it stands for any defect in planning.
func lastSellWhoseBuysCannotBePlanned(t *testing.T) (*Handler, event.OrderReleasedPayload) {
	t.Helper()
	h, o := heldByTheGate(t, "../../cmd/engine/testdata/momentum-dry-run.json", "AAA")
	h.strategyVersion = failedLogVersion
	h.momentum.snapshot = &event.AccountCashSnapshotPayload{}
	h.momentum.rebalance.buys = []event.OrderPlannedPayload{{ClientOrderID: "tw-buy", Quantity: 2, LimitPrice: math.MaxFloat64}}
	return h, o
}

// reportOf is the input id carrying p, as a driver delivers one.
func reportOf(t *testing.T, h *Handler, id, eventType string, version uint32, p any) event.Envelope {
	t.Helper()
	payload, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return event.Envelope{ID: id, Type: eventType, SchemaVersion: version, EnvelopeVersion: event.CurrentEnvelopeVersion, EventTime: refusalAt, RecordedAt: refusalAt,
		Sequence: 1, Source: "test", StrategyVersion: h.strategyVersion, ConfigurationHash: h.hash, PayloadHash: event.HashPayload(payload), Payload: payload}
}

// fillOf is a fill of shares of o.
func fillOf(t *testing.T, h *Handler, o event.OrderReleasedPayload, shares int64) event.Envelope {
	t.Helper()
	p := event.TargetWeightFillPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "e.1.01", InstrumentID: o.InstrumentID,
		Side: o.Side, Quantity: shares, QuantityScale: o.QuantityScale, Price: 10, FilledAt: refusalAt}
	return reportOf(t, h, "fill:last", event.FillEventType, p.SchemaVersion(), p)
}

// wantProcessingFailed checks out and err are a failure after in was
// counted: the one record of it, never that of a refusal.
func wantProcessingFailed(t *testing.T, in event.Envelope, out []event.Envelope, err error, reason string) {
	t.Helper()
	var failed *event.ProcessingFailedError
	if !errors.As(err, &failed) || !strings.Contains(err.Error(), reason) {
		t.Errorf("error %v, want a processing failure for %q", err, reason)
	}
	if len(out) != 1 || out[0].ID != "input-processing-failed:"+in.ID || out[0].Type != "strategy.input.refused" || out[0].SchemaVersion != 2 {
		t.Fatalf("emissions %+v, want one strategy.input.refused version 2", out)
	}
	var p map[string]string
	if err := json.Unmarshal(out[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if len(p) != 4 || p["input_id"] != in.ID || p["input_type"] != in.Type || p["outcome"] != "processing_failed" || !strings.Contains(p["reason"], reason) {
		t.Errorf("recorded %v", p)
	}
}

// TestACountedLastSellWhoseBuysCannotBePlannedIsAProcessingFailure: the
// report that ends the rebalance's last sell is counted before its buys are
// planned, so an error in planning them is never recorded as a refusal (ADR
// 0027, note of 2026-12-17).
func TestACountedLastSellWhoseBuysCannotBePlannedIsAProcessingFailure(t *testing.T) {
	for name, report := range map[string]func(*Handler, event.OrderReleasedPayload) event.Envelope{
		"fill": func(h *Handler, o event.OrderReleasedPayload) event.Envelope { return fillOf(t, h, o, o.Quantity) },
		"lifecycle": func(h *Handler, o event.OrderReleasedPayload) event.Envelope {
			p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "order:11:7", InstrumentID: o.InstrumentID,
				Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, OccurredAt: refusalAt}
			return reportOf(t, h, "lifecycle:last", event.OrderLifecycleEventType, p.SchemaVersion(), p)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, o := lastSellWhoseBuysCannotBePlanned(t)
			in := report(h, o)
			out, err := h.Apply(context.Background(), in)
			wantProcessingFailed(t, in, out, err, "buy tw-buy refused")
			if got, _ := h.momentum.orders.Order(o.ClientOrderID); !got.Terminal {
				t.Error("setup: the report was not counted")
			}
			if name == "fill" && h.gate.Filled(o.ClientOrderID) != o.Quantity {
				t.Error("setup: the gate did not count the fill")
			}
		})
	}
}

// TestABoostRetirementItsCountFailsOnIsAProcessingFailure: the gate has ended
// the order before Boost's count reads its retirement, so an error of the
// count is never recorded as a refusal (ADR 0027, note of 2026-12-17).
func TestABoostRetirementItsCountFailsOnIsAProcessingFailure(t *testing.T) {
	h, o := heldByTheGate(t, "../../cmd/engine/testdata/boost-dry-run.json", "SPY")
	h.retireVerdict = func(string, string) error { return errors.New("the count is broken") }
	if n := h.gate.PendingSells(o.InstrumentID); n != o.Quantity {
		t.Fatalf("setup: %d shares pending, want the sell's", n)
	}
	eventType, version, p := retirementOf(o)
	in := reportOf(t, h, "retired:sell", eventType, version, p)
	out, err := h.Apply(context.Background(), in)
	wantProcessingFailed(t, in, out, err, "the count is broken")
	if n := h.gate.PendingSells(o.InstrumentID); n != 0 {
		t.Errorf("setup: the gate still counts %d shares as being sold", n)
	}
}

// TestARefusalAfterACountedReportIsStillPlain: that one report was counted
// says nothing of the next, so a later refusal is recorded as any other.
func TestARefusalAfterACountedReportIsStillPlain(t *testing.T) {
	for name, c := range map[string]struct{ path, instrument string }{
		"boost":    {"../../cmd/engine/testdata/boost-dry-run.json", "SPY"},
		"momentum": {"../../cmd/engine/testdata/momentum-dry-run.json", "AAA"},
	} {
		t.Run(name, func(t *testing.T) {
			h, o := heldByTheGate(t, c.path, c.instrument)
			if out, err := h.Apply(context.Background(), fillOf(t, h, o, 1)); err != nil || len(out) != 0 {
				t.Fatalf("setup: the fill was refused: %+v, %v", out, err)
			}
			unknown := o
			unknown.ClientOrderID = "tw-unknown"
			out, err := h.Apply(context.Background(), fillOf(t, h, unknown, 1))
			var failed *event.ProcessingFailedError
			if err == nil || errors.As(err, &failed) || len(out) != 1 || out[0].ID != "input-refused:fill:last" || out[0].SchemaVersion != event.InputRefusedSchemaVersion {
				t.Errorf("error %v, emissions %+v; want a plain refusal", err, out)
			}
		})
	}
}

// TestAProcessingFailureThatCannotBeRecordedIsStillOne: a report with no ID,
// which no driver delivers, makes no record, and the error still says the
// report was counted.
func TestAProcessingFailureThatCannotBeRecordedIsStillOne(t *testing.T) {
	h, o := lastSellWhoseBuysCannotBePlanned(t)
	in := fillOf(t, h, o, o.Quantity)
	in.ID = ""
	out, err := h.Apply(context.Background(), in)
	var failed *event.ProcessingFailedError
	if !errors.As(err, &failed) || len(out) != 0 || !strings.Contains(err.Error(), "could not be recorded") {
		t.Errorf("error %v, emissions %+v", err, out)
	}
}

// durableLog is a SyncWriter over memory.
type durableLog struct{ bytes.Buffer }

func (*durableLog) Sync() error { return nil }

// failedLog writes, through a durable recorder, the fill a momentum run
// counts and then fails to plan buys after, and returns the log.
func failedLog(t *testing.T) []byte {
	t.Helper()
	h, o := lastSellWhoseBuysCannotBePlanned(t)
	out := &durableLog{}
	log, err := journal.CreateLog(out, journal.NewLogHeader(h.hash, failedLogVersion))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.NewDurableRecorder(h, log, journal.DefaultMaxRecords).Apply(context.Background(), fillOf(t, h, o, o.Quantity)); err == nil {
		t.Fatal("setup: the buys were planned")
	}
	return out.Bytes()
}

// TestTheProcessingFailureLogFixtureIsTheLogTheEngineWrites pins the log the
// Python readers are tested against to the bytes the engine's handler and log
// writer produce (ADR 0015), and so that the same inputs make the same record
// again (ADR 0027). -update rewrites it.
func TestTheProcessingFailureLogFixtureIsTheLogTheEngineWrites(t *testing.T) {
	path := filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", "engine_log_processing_failed.jsonl")
	got := failedLog(t)
	if flag.Lookup("update").Value.String() == "true" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the engine writes\n%s\nwant the fixture\n%s", got, want)
	}
}

// TestAReplayMakesTheProcessingFailureAgain: a run in the same state, fed the
// log's inputs again, makes every record the log holds (ADR 0027).
func TestAReplayMakesTheProcessingFailureAgain(t *testing.T) {
	recovery, err := journal.RecoverLog(bytes.NewReader(failedLog(t)))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := lastSellWhoseBuysCannotBePlanned(t)
	recorder := journal.NewRecorder(h)
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			_, _ = recorder.Apply(context.Background(), e.Envelope)
		}
	}
	got, err := json.Marshal(recorder.Entries())
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(recovery.Entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(recovery.Entries) != 2 || !bytes.Equal(got, want) {
		t.Errorf("replayed\n%s\nthe log holds\n%s", got, want)
	}
}
