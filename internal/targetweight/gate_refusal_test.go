package targetweight

import (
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
	return h, o
}

// TestAReportOnlyTheGateRefusesLeavesTheHandlerAsItWas: each strategy's own
// record of its orders changes only once the gate too has read the report,
// so one recorded as refused (Handler.Apply) is counted in neither
// (docs/manual/engine.md, "A venue report the engine refuses").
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
			"retirement": func(o event.OrderReleasedPayload) (string, uint32, any) {
				p := event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
					Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver,
					Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: refusalAt}
				return event.OrderRetiredEventType, p.SchemaVersion(), p
			},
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
				switch {
				case h.momentum != nil && kind == "fill":
					_, err = h.momentum.applyFill(in)
				case h.momentum != nil && kind == "lifecycle":
					_, err = h.momentum.applyLifecycle(in)
				case h.momentum != nil:
					_, err = h.momentum.applyRetired(in)
				case kind == "fill":
					err = h.applyFill(in)
				case kind == "lifecycle":
					err = h.applyLifecycle(in)
				default:
					err = h.applyRetired(in)
				}
				if err == nil || !strings.Contains(err.Error(), "which the gate never released") {
					t.Fatalf("error %v, want the gate's refusal", err)
				}
				if !reflect.DeepEqual(h, unchanged) {
					t.Error("the refused report changed the handler's state")
				}
			})
		}
	}
}
