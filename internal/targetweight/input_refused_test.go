package targetweight_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// Once the gate has changed its books, even a failure stamping its result
// must be recorded as counted (ADR 0027, note of 2026-12-17).
func TestCountedObservationFailureIsNeverARefusal(t *testing.T) {
	check := func(t *testing.T, h *targetweight.Handler, in event.Envelope, reason string) {
		t.Helper()
		out, err := h.Apply(t.Context(), in)
		var failed *event.ProcessingFailedError
		if !errors.As(err, &failed) || failed.Refused || !strings.Contains(err.Error(), reason) {
			t.Errorf("got %v, want a counted failure for %q", err, reason)
		}
		if len(out) != 1 || out[0].Type != event.InputRefusedEventType || out[0].SchemaVersion != event.InputProcessingFailedVersion {
			t.Fatal("want only the version 2 processing failure")
		}
		var mark event.InputProcessingFailedPayload
		decode(t, out[0], &mark)
		if mark.InputID != in.ID || mark.InputType != in.Type || mark.Outcome != event.OutcomeProcessingFailed || !strings.Contains(mark.Reason, reason) {
			t.Errorf("wrong failure mark %+v", mark)
		}
	}
	t.Run("broker snapshot", func(t *testing.T) {
		h, s := bookedBoost(t)
		// Both balances are finite but the alarm's ratio overflows.
		p := borrowing(sessionEnd(1))
		p.NetLiquidation, p.ExcessLiquidity = 0.5, -math.MaxFloat64
		check(t, h, s.broker(t, "broker", p), "ratio must be finite")
	})
	t.Run("reconciliation", func(t *testing.T) {
		h, s, at := bookedIRA(t)
		mustApply(t, h, flexStatusInput(t, s, event.FlexStateRead, "20250102", at.Add(30*time.Minute)))
		p := observation(iraAccount, 10, 1500)
		p.AsOf = newYorkDay("2025-01-03").Add(15 * time.Hour)
		mustApply(t, h, reconciliationInput(t, s, "first", p))
		// A collision between the first reading's reconciliation ID and
		// the second input ID makes its result name itself as a repeat.
		first := p.ReconciliationID
		p.AsOf, p.ReconciliationID = p.AsOf.Add(time.Hour), "reconnect:1"
		check(t, h, reconciliationInput(t, s, first, p), "a repeat names an earlier reading")
	})
}

// refusedReports are one of each venue report whose refusal is recorded,
// each naming an order no run released, for account.
func refusedReports(t *testing.T, s *stream, account string, at time.Time) []event.Envelope {
	t.Helper()
	return []event.Envelope{
		s.envelope(t, event.FillEventType, event.FillTargetWeightVersion, "fill:late", at, event.TargetWeightFillPayload{
			AccountID: account, ClientOrderID: "tw-unknown", FillID: "0001f4e8.refused.01.01", InstrumentID: "SPY",
			Side: event.OrderSideBuy, Quantity: 1, Price: 100, Commission: 1, FilledAt: at}),
		s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "lifecycle:late", at, event.LimitOrderLifecyclePayload{
			AccountID: account, ClientOrderID: "tw-unknown", OrderID: "order:11:7", InstrumentID: "SPY", Side: event.OrderSideBuy,
			Status: event.OrderLifecycleStatusCanceled, Quantity: 1, LimitPrice: 100, OccurredAt: at}),
		s.envelope(t, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:late", at, event.OrderRetiredPayload{
			AccountID: account, ClientOrderID: "tw-unknown", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 1, LimitPrice: 100,
			Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}),
		s.envelope(t, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "cleared:late", at, event.RebalanceClearedPayload{
			AccountID: account, AsOf: at, DecisionID: "d", ClientOrderIDs: []string{"tw-unknown"}, Operator: "owner", Detail: "x"}),
	}
}

// refusalOf is the one strategy.input.refused among out.
func refusalOf(t *testing.T, out []event.Envelope) event.InputRefusedPayload {
	t.Helper()
	if len(out) != 1 || out[0].Type != event.InputRefusedEventType || out[0].SchemaVersion != event.InputRefusedSchemaVersion {
		t.Fatalf("emissions %+v, want one %s", out, event.InputRefusedEventType)
	}
	var p event.InputRefusedPayload
	decode(t, out[0], &p)
	return p
}

// TestARefusedVenueReportIsRecordedWithItsReason: each strategy records its
// refusal of a fill, a lifecycle report, a retirement or a clearance as a
// decision of that input, beside the error, which it still returns.
func TestARefusedVenueReportIsRecordedWithItsReason(t *testing.T) {
	boost, boostStream := configured(t)
	momentum, momentumStream := momentumHandler(t)
	for name, c := range map[string]struct {
		h       *targetweight.Handler
		s       *stream
		account string
	}{"boost": {boost, boostStream, "joint"}, "momentum": {momentum, momentumStream, iraAccount}} {
		for _, in := range refusedReports(t, c.s, c.account, sessionEnd(0)) {
			t.Run(name+"/"+in.Type, func(t *testing.T) {
				out, err := c.h.Apply(context.Background(), in)
				if err == nil {
					t.Fatal("the report was read")
				}
				want := event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: err.Error()}
				if got := refusalOf(t, out); got != want {
					t.Errorf("recorded %+v, want %+v", got, want)
				}
				if !out[0].EventTime.Equal(in.EventTime) || !out[0].RecordedAt.Equal(in.RecordedAt) {
					t.Errorf("recorded at %v and %v, want the input's times", out[0].EventTime, out[0].RecordedAt)
				}
			})
		}
		// One for another account, whose refusal names both accounts.
		for _, in := range refusedReports(t, c.s, "DU0000001", sessionEnd(0)) {
			t.Run(name+"/another account/"+in.Type, func(t *testing.T) {
				out, err := c.h.Apply(context.Background(), in)
				if err == nil {
					t.Fatal("the report was read")
				}
				want := event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: err.Error()}
				if got := refusalOf(t, out); got != want {
					t.Errorf("recorded %+v, want %+v", got, want)
				}
				if in.Type == event.FillEventType && (!strings.Contains(err.Error(), "DU0000001") || !strings.Contains(err.Error(), c.account)) {
					t.Errorf("refused with %q, want both accounts named", err)
				}
			})
		}
	}
}

// TestAVenueReportRefusedBeforeItIsReadIsRecorded: a report that comes
// before the configuration, or before a fresh run's approval, is refused
// without being read, and that refusal is recorded too.
func TestAVenueReportRefusedBeforeItIsReadIsRecorded(t *testing.T) {
	unconfigured, s := newHandler(t)
	in := refusedReports(t, s, "joint", sessionEnd(0))[0]
	out, err := unconfigured.Apply(context.Background(), in)
	if err == nil || refusalOf(t, out).Reason != err.Error() {
		t.Errorf("before the configuration: %v, %+v", err, out)
	}
	awaiting, s := configured(t)
	awaiting.AwaitApproval()
	in = refusedReports(t, s, "joint", sessionEnd(0))[0]
	out, err = awaiting.Apply(context.Background(), in)
	if err == nil || refusalOf(t, out).Reason != err.Error() {
		t.Errorf("before the approval: %v, %+v", err, out)
	}
}

// TestOnlyAVenueReportsRefusalIsRecorded: a refused approval records
// nothing (ADR 0027), nor does a refused bar or an unknown input.
func TestOnlyAVenueReportsRefusalIsRecorded(t *testing.T) {
	h, s := configured(t)
	at := sessionEnd(0)
	for _, in := range []event.Envelope{
		s.envelope(t, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", at, struct{}{}),
		s.envelope(t, event.CompletedBarEventType, 1, "bar", at, bar(100, at)),
		s.envelope(t, "no.such.input", 1, "unknown", at, struct{}{}),
	} {
		if out, err := h.Apply(context.Background(), in); err == nil || len(out) != 0 {
			t.Errorf("%s: error %v, emissions %+v; want a refusal recording nothing", in.Type, err, out)
		}
	}
}

// TestARefusalThatCannotBeRecordedSaysSoBesideTheRefusal: a report with no
// ID, which no driver delivers, makes no record, and the error still holds
// the refusal.
func TestARefusalThatCannotBeRecordedSaysSoBesideTheRefusal(t *testing.T) {
	h, s := configured(t)
	in := refusedReports(t, s, "joint", sessionEnd(0))[0]
	in.ID = ""
	out, err := h.Apply(context.Background(), in)
	if err == nil || len(out) != 0 || !strings.Contains(err.Error(), "tw-unknown") || !strings.Contains(err.Error(), "could not be recorded") {
		t.Errorf("error %v, emissions %+v", err, out)
	}
}

// durableBuffer is a SyncWriter over memory.
type durableBuffer struct{ bytes.Buffer }

func (*durableBuffer) Sync() error { return nil }

// refusedLogVersion is the strategy version the committed log of refused
// reports was written under: evidence of the record's version 1, so a later
// rules version does not rewrite it (ADR 0016).
const refusedLogVersion = "boost/1.43.0+fixture"

// refusedLog writes, through a durable recorder, a Boost run that refuses
// one of each venue report, and returns the log.
func refusedLog(t *testing.T) []byte {
	t.Helper()
	cfg := testConfiguration()
	h, err := targetweight.New(refusedLogVersion, cfg, targetweight.Options{DecideFrom: sessionEnd(0)})
	if err != nil {
		t.Fatal(err)
	}
	out := &durableBuffer{}
	log, err := journal.CreateLog(out, journal.NewLogHeader(h.ConfigurationHash(), refusedLogVersion))
	if err != nil {
		t.Fatal(err)
	}
	recorder := journal.NewDurableRecorder(h, log, journal.DefaultMaxRecords)
	s := &stream{hash: h.ConfigurationHash()}
	inputs := append([]event.Envelope{s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", sessionEnd(0), cfg)},
		refusedReports(t, s, cfg.AccountID, sessionEnd(0))...)
	for i, in := range inputs {
		in.StrategyVersion = refusedLogVersion
		if _, err := recorder.Apply(context.Background(), in); (err != nil) != (i > 0) {
			t.Fatalf("%s: %v", in.ID, err)
		}
	}
	return out.Bytes()
}

// TestTheRefusedInputsLogFixtureIsTheLogTheEngineWrites pins the log the
// IBKR adapter's reader is tested against to the bytes the engine's handler
// and log writer produce (ADR 0015); -update rewrites it.
func TestTheRefusedInputsLogFixtureIsTheLogTheEngineWrites(t *testing.T) {
	path := filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", "engine_log_refused.jsonl")
	got := refusedLog(t)
	if *updateHeldReplay {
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

// TestALogHoldingRefusalsReplaysRecordForRecord: the same build, fed a
// marked log's inputs again as a resume feeds them, makes every record the
// log holds, refusals among them (ADR 0027).
func TestALogHoldingRefusalsReplaysRecordForRecord(t *testing.T) {
	recovery, err := journal.RecoverLog(bytes.NewReader(refusedLog(t)))
	if err != nil {
		t.Fatal(err)
	}
	h, err := targetweight.New(refusedLogVersion, testConfiguration(), targetweight.Options{DecideFrom: sessionEnd(0)})
	if err != nil {
		t.Fatal(err)
	}
	recorder := journal.NewRecorder(h)
	for _, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			_, _ = recorder.Apply(context.Background(), e.Envelope)
		}
	}
	if got := recorder.Entries(); normalized(t, got) != normalized(t, recovery.Entries) {
		t.Fatalf("replayed %d records, the log holds %d, or they differ", len(got), len(recovery.Entries))
	}
}

// normalized is entries as JSON, so a time's location never counts.
func normalized(t *testing.T, entries []journal.Entry) string {
	t.Helper()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A malformed observation can hide a listing or a reason to halt (ADR 0019).
// It was never counted, so its stop must not claim a counted report.
func TestARefusedObservationStopsWithItsRefusal(t *testing.T) {
	obs := observation("joint", 0, 1000)
	obs.Unreadable = []string{event.ReconciliationComponentPositions}
	h, s := bookedBoost(t)
	out := mustApply(t, h, reconciliationInput(t, s, "reading", obs))
	var state event.EngineStatePayload
	if len(out) != 2 || out[1].Type != event.EngineStateEventType {
		t.Fatalf("without the duplicate, want the result and Halt, got %+v", out)
	}
	decode(t, out[1], &state)
	if state.State != event.EngineStateHalted {
		t.Fatalf("unreadable positions left the account %s", state.State)
	}

	for _, tc := range []struct {
		name, field, replacement, reason string
		broker                           bool
	}{
		{"identical liquidity", `"excess_liquidity":`, `"excess_liquidity":2500,"excess_liquidity":`, `key "excess_liquidity" is stated more than once`, true},
		{"hidden listing", `"open_orders":[]`, `"open_orders":[{"client_order_id":"sent","instrument_id":"SPY"}],"open_orders":[]`, `key "open_orders" is stated more than once`, true},
		{"unreadable positions", `"total_cash":`, `"total_cash":0,"total_cash":`, `key "total_cash" is stated more than once`, false},
		{"invalid snapshot", `"account_id":"joint"`, `"account_id":""`, "account id is required", true},
		{"invalid reconciliation", `"account_id":"joint"`, `"account_id":""`, "account id is required", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s := bookedBoost(t)
			var in event.Envelope
			if tc.broker {
				in = s.broker(t, "reading", borrowing(obs.AsOf))
			} else {
				in = reconciliationInput(t, s, "reading", obs)
			}
			in.Payload = bytes.Replace(in.Payload, []byte(tc.field), []byte(tc.replacement), 1)
			in.PayloadHash = event.HashPayload(in.Payload)
			out, err := h.Apply(t.Context(), in)
			var failed *event.ProcessingFailedError
			if !errors.As(err, &failed) || failed.InputID != in.ID || failed.InputType != in.Type || !strings.Contains(failed.Err.Error(), tc.reason) || strings.Contains(err.Error(), "engine counted") {
				t.Errorf("got %v, want a processing failure for %s", err, tc.reason)
			}
			if got := refusalOf(t, out); got.InputID != in.ID || got.InputType != in.Type || got.Reason != err.Error() || got.Validate() != nil {
				t.Errorf("refusal %+v, want the uncounted input and its reason", got)
			}
		})
	}
}
