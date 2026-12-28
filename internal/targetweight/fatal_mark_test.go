package targetweight

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

type invalidFatalMark struct {
	attempts int
	cause    error
}

func (p *invalidFatalMark) Validate() error { p.attempts++; return p.cause }

// A failure to build the last mark must preserve the release, the typed
// outcome and the construction cause (ADR 0030 §§1, 3). No invalid input
// or missing ID is needed to trigger mark validation.
func TestFatalMarkConstruction(t *testing.T) {
	for _, kind := range []string{"F", "S"} {
		t.Run(kind, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			raw, err := os.ReadFile("../../cmd/engine/testdata/boost-dry-run.json")
			check(err)
			var cfg event.TargetWeightConfigurationPayload
			check(json.Unmarshal(raw, &cfg))
			cfg.DefaultCashBuffer()
			h, err := New(event.ComposeStrategyVersion(cfg.StrategyID, BoostRulesVersion, "test-build"), cfg, Options{DecideFrom: refusalAt})
			check(err)
			release := event.OrderReleasedPayload{AccountID: cfg.AccountID, PlanID: "order-planned:tw-1", ClientOrderID: "tw-1", Tag: "targets-decided:synthetic",
				InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, LimitPrice: 588.26, Mode: event.TradingModeDryRun, Send: false,
				Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 560.25, ExposureBefore: 0.98, ExposureAfter: 1.4, OrderFraction: 0.42, Mark: 560, MarkSet: true, MarkDeviation: 0.0004, OrdersInDecision: 1}}
			check(release.ValidateSchema(release.SchemaVersion()))
			var in event.Envelope
			if kind == "F" {
				fill := event.TargetWeightFillPayload{AccountID: cfg.AccountID, ClientOrderID: "tw-1", FillID: "execution:3", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, Price: 10, FilledAt: refusalAt}
				check(fill.ValidateSchema(fill.SchemaVersion()))
				in = reportOf(t, h, "input:3", event.FillEventType, fill.SchemaVersion(), fill)
			} else {
				snap := event.BrokerSnapshotPayload{AccountID: cfg.AccountID, AsOf: refusalAt, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
				check(snap.ValidateSchema(snap.SchemaVersion()))
				in = reportOf(t, h, "input:3", event.BrokerSnapshotEventType, snap.SchemaVersion(), snap)
			}
			in.Source, in.Sequence = cfg.Adapter, 3
			check(in.Validate())
			d, err := h.stamp("release", event.OrderReleasedEventType, release.SchemaVersion(), in.EventTime, in, release)
			check(err)
			check(replay.Stamp(in, d, 2).Validate())
			want := d
			want.Payload = bytes.Clone(d.Payload)
			cause := errors.New("synthetic " + kind + " failure")
			failed := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause, Refused: kind == "S"}
			saved := *failed
			prefix, version, reason := "input-processing-failed:", uint32(2), cause.Error()
			var valid interface{ Validate() error } = event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Reason: reason, Outcome: "processing_failed"}
			if failed.Refused {
				prefix, version, reason = "input-refused:", 1, failed.Error()
				valid = event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason}
			}
			out, err := h.recorded([]event.Envelope{d}, failed, prefix, version, in, valid)
			if !errors.Is(err, failed) || !errors.Is(failed, err) || len(out) != 2 || !reflect.DeepEqual(out[0], want) {
				t.Fatalf("intact result: %v (%d decisions)", err, len(out))
			}
			mark := replay.Stamp(in, out[1], 3)
			check(mark.Validate())
			got, err := event.RefusalMarkReason(in, mark)
			check(err)
			if got != reason || mark.ID != prefix+in.ID || mark.Type != event.InputRefusedEventType || mark.SchemaVersion != version {
				t.Fatalf("wrong intact mark %s: %q", mark.ID, got)
			}
			bad := &invalidFatalMark{cause: errors.New("synthetic " + kind + " mark validation failed")}
			out, err = h.recorded([]event.Envelope{d}, failed, prefix, version, in, bad)
			var typed *event.ProcessingFailedError
			if bad.attempts != 1 || len(out) != 1 || !reflect.DeepEqual(out[0], want) || !errors.As(err, &typed) || typed != failed || *typed != saved || !errors.Is(err, cause) || !strings.Contains(err.Error(), "the refusal could not be recorded") {
				t.Fatalf("lost prefix or outcome: %v", err)
			}
			if !errors.Is(err, bad.cause) {
				t.Fatalf("lost construction cause identity: %v", err)
			}
		})
	}
}
