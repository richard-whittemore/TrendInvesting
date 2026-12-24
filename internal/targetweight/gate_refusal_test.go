package targetweight

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// refusalAt is the time of every record these tests make.
var refusalAt = time.Date(2025, 1, 2, 21, 0, 0, 0, time.UTC)

// unknownToTheGate is a paper handler of the committed configuration at
// path, holding the order it returns as one it released, which its gate does
// not hold. No stream of inputs makes that state, since the handler tracks
// exactly the orders its gate releases; it stands for any refusal only the
// gate makes.
func unknownToTheGate(t *testing.T, path, instrument string) (*Handler, event.OrderReleasedPayload) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Mode, cfg.AccountID = event.TradingModePaper, "DUfixture"
	h, err := New("strategy/test", cfg, Options{DecideFrom: refusalAt})
	if err != nil {
		t.Fatal(err)
	}
	o := event.OrderReleasedPayload{AccountID: cfg.AccountID, ClientOrderID: "tw-sell", InstrumentID: instrument, Side: event.OrderSideSell,
		Quantity: 7, QuantityScale: cfg.Execution.QuantityScale(), LimitPrice: 10}
	if r := h.momentum; r != nil {
		r.orders.Release(o)
		r.rebalance = &rebalance{budget: orderplan.NewBudget(100), sold: map[string]int64{}, sells: []string{o.ClientOrderID}}
	} else {
		h.released = map[string]event.OrderReleasedPayload{o.ClientOrderID: o}
		h.watch = &watched{order: o}
		h.verdicts.Release(o.ClientOrderID)
	}
	h.configured, h.prelude = true, true
	return h, o
}

// retirementOf is the adapter's retirement of o as never sent.
func retirementOf(o event.OrderReleasedPayload) (eventType string, version uint32, payload any) {
	p := event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
		Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver,
		Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: refusalAt}
	return event.OrderRetiredEventType, p.SchemaVersion(), p
}

// TestAReportOnlyTheGateRefusesLeavesTheHandlerAsItWas: each strategy's own
// record of its orders changes only once the gate too has read the report,
// so one recorded as refused (Handler.Apply) is counted in neither
// (docs/manual/engine.md, "A venue report the engine refuses"). A refused
// fill or lifecycle report leaves one thing: its order is named, so it is
// never retired as never sent (ADR 0026, point 2, "Boost", clarified
// 2026-12-16). A refused retirement, no venue's word, names nothing.
func TestAReportOnlyTheGateRefusesLeavesTheHandlerAsItWas(t *testing.T) {
	for name, c := range map[string]struct{ path, instrument string }{
		"boost":    {"../../cmd/engine/testdata/boost-dry-run.json", "SPY"},
		"momentum": {"../../cmd/engine/testdata/momentum-dry-run.json", "AAA"},
	} {
		for kind, report := range map[string]func(event.OrderReleasedPayload) (string, uint32, any){
			"fill": func(o event.OrderReleasedPayload) (string, uint32, any) {
				p := event.TargetWeightFillPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "e.1.01", InstrumentID: o.InstrumentID,
					Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, Price: 10, FilledAt: refusalAt}
				return event.FillEventType, p.SchemaVersion(), p
			},
			"lifecycle": func(o event.OrderReleasedPayload) (string, uint32, any) {
				p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "order:11:7", InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, OccurredAt: refusalAt}
				return event.OrderLifecycleEventType, p.SchemaVersion(), p
			},
			"retirement": retirementOf,
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				h, o := unknownToTheGate(t, c.path, c.instrument)
				unchanged, _ := unknownToTheGate(t, c.path, c.instrument)
				if !reflect.DeepEqual(h, unchanged) {
					t.Fatal("setup: two handlers made alike differ")
				}
				eventType, version, p := report(o)
				payload, err := json.Marshal(p)
				if err != nil {
					t.Fatal(err)
				}
				in := event.Envelope{ID: "refused", Type: eventType, SchemaVersion: version, EventTime: refusalAt, Payload: payload}
				named := kind != "retirement"
				if named && h.momentum != nil {
					unchanged.momentum.orders.Refused(in)
				} else if named {
					unchanged.name(o.ClientOrderID)
				}
				out, err := h.Apply(context.Background(), in)
				if err == nil || !strings.Contains(err.Error(), "which the gate never released") {
					t.Fatalf("error %v, want the gate's refusal", err)
				}
				if !reflect.DeepEqual(h, unchanged) {
					t.Error("the refused report changed more than whether its order is named")
				}
				if len(out) != 1 || out[0].Type != event.InputRefusedEventType {
					t.Errorf("emissions %+v, want the one record of the refusal", out)
				}
				if !named {
					return
				}
				_, version, retirement := retirementOf(o)
				if payload, err = json.Marshal(retirement); err != nil {
					t.Fatal(err)
				}
				out, err = h.Apply(context.Background(), event.Envelope{ID: "retired", Type: event.OrderRetiredEventType, SchemaVersion: version, EventTime: refusalAt, Payload: payload})
				if err == nil || !strings.Contains(err.Error(), map[bool]string{true: "a venue record names", false: "a venue has named"}[h.momentum != nil]) {
					t.Errorf("the retirement after it: %v, want it refused as an order a venue named", err)
				}
				if len(out) != 1 || out[0].Type != event.InputRefusedEventType {
					t.Errorf("the refused retirement emits %+v, want the one record of its refusal", out)
				}
			})
		}
	}
}

// CheckMomentumBuyFailure simulates a defect in the buy phase after
// dry-run sells have been released and ended (ADR 0026, points 2 and 3).
// A validated configuration never supplies a negative fee.
func CheckMomentumBuyFailure(t *testing.T, live, before *Handler, in event.Envelope) {
	t.Helper()
	fee := live.momentum.exec.MaxFeesPerOrder
	live.momentum.exec.MaxFeesPerOrder = -1
	out, err := live.Apply(t.Context(), in)
	live.momentum.exec.MaxFeesPerOrder = fee
	if len(out) != 0 || err == nil || !strings.Contains(err.Error(), "buy cost: quantity, price and fees must be finite and nonnegative") {
		t.Fatalf("got %d emissions and %v, want only the buy reservation error", len(out), err)
	}
	if !reflect.DeepEqual(live.gate, before.gate) {
		t.Error("refusal changed the gate")
	}
	if !reflect.DeepEqual(live.released, before.released) {
		t.Error("refusal changed the handler's released orders")
	}
	if !reflect.DeepEqual(live.momentum.orders, before.momentum.orders) {
		t.Error("refusal changed the order reports")
	}
	if !reflect.DeepEqual(live.momentum.calendar, before.momentum.calendar) {
		t.Error("refusal changed the calendar")
	}
	if !reflect.DeepEqual(live.momentum.retracted, before.momentum.retracted) {
		t.Error("refusal changed the set of retracted sessions")
	}
}
