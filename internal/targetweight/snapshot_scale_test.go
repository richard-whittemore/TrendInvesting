package targetweight

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// TestSnapshotScaleRefusalPreservesState checks the positions-snapshot seam's
// account-unit invariant without adopting a refused snapshot (ADR 0026 D7-F).
func TestSnapshotScaleRefusalPreservesState(t *testing.T) {
	raw, err := os.ReadFile("../../cmd/engine/testdata/momentum-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Execution.ShareQuantity = event.ShareQuantityFractional
	cfg.Mode = event.TradingModePaper
	cfg.AccountID = "DUfixture"
	at := time.Date(2025, 1, 2, 21, 0, 0, 0, time.UTC)
	makeHandler := func() *Handler {
		t.Helper()
		h, err := New("momentum/test", cfg, Options{DecideFrom: at})
		if err != nil {
			t.Fatal(err)
		}
		previous := event.AccountPositionsSnapshotPayload{
			AccountID: cfg.AccountID, AsOf: at, QuantityScale: event.FractionalQuantityScale,
			NetLiquidation: 1000, Currency: "USD",
			Positions: []event.AccountPosition{{InstrumentID: "AAA", Quantity: 123456}},
		}
		h.snapshot = &previous
		if err := h.gate.ObserveAccount(previous); err != nil {
			t.Fatal(err)
		}
		if err := h.gate.SetBook(reconcile.PositionsBook("previous", previous)); err != nil {
			t.Fatal(err)
		}
		return h
	}
	h, unchanged := makeHandler(), makeHandler()
	p := event.AccountPositionsSnapshotPayload{
		AccountID: cfg.AccountID, AsOf: at.Add(time.Minute), NetLiquidation: 2000, Currency: "USD",
		Positions: []event.AccountPosition{{InstrumentID: "AAA", Quantity: 7}},
	}
	if err := p.ValidateSchema(event.AccountSnapshotPositionsVersion); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	in := event.Envelope{ID: "wrong-scale", Type: event.AccountSnapshotEventType,
		SchemaVersion: event.AccountSnapshotPositionsVersion, EventTime: p.AsOf, Payload: payload}
	out, err := h.applySnapshot(in)
	if err == nil || !strings.Contains(err.Error(), "quantity scale 0 differs from account scale 10000") {
		t.Fatalf("want gate scale refusal, got %v", err)
	}
	if out != nil {
		t.Fatalf("refused snapshot emitted events: %+v", out)
	}
	if !reflect.DeepEqual(h, unchanged) {
		t.Fatal("refused snapshot changed handler or gate state")
	}
}

// TestAnIRASnapshotTheGateRefusesIsNotAdopted: the planner sizes sells from
// the snapshot the gate nets its pending sells for (ADR 0026, point 2.5), so
// one the gate cannot record is refused and never sized from.
func TestAnIRASnapshotTheGateRefusesIsNotAdopted(t *testing.T) {
	raw, err := os.ReadFile("../../cmd/engine/testdata/momentum-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2025, 1, 2, 21, 0, 0, 0, time.UTC)
	h, err := New("momentum/test", cfg, Options{DecideFrom: at})
	if err != nil {
		t.Fatal(err)
	}
	// The gate is set to other units than the run's.
	if err := h.gate.SetQuantityScale(event.FractionalQuantityScale - h.momentum.exec.QuantityScale()); err != nil {
		t.Fatal(err)
	}
	p := event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
		AccountID: cfg.AccountID, AsOf: at, NetLiquidation: 2000, Currency: "USD", QuantityScale: h.momentum.exec.QuantityScale(),
		Positions: []event.AccountPosition{{InstrumentID: "AAA", Quantity: 7}},
	}, SettledCash: new(float64(500)), TotalCash: 500}
	payload, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.momentum.applySnapshot(event.Envelope{ID: "snapshot", Type: event.AccountSnapshotEventType, SchemaVersion: p.SchemaVersion(), Payload: payload, EventTime: at})
	if err == nil || !strings.Contains(err.Error(), "differs from account scale") {
		t.Fatalf("error %v, want the gate's refusal", err)
	}
	if h.momentum.snapshot != nil {
		t.Error("a snapshot the gate refused was adopted")
	}
}

// ForgetWorkingOrders empties the momentum run's record of venue reports, so
// its rebalance-in-progress rule (ADR 0026, point 5) no longer sees an order
// still working while the gate still counts it. It exists only in test
// builds: a production run has no way to switch the rule off.
func ForgetWorkingOrders(h *Handler) { h.momentum.orders = event.NewOrderReports() }

// CheckSells puts sells through the gate against the book of the rebalance
// in progress, as the sell phase does, whatever the planner sized.
func CheckSells(h *Handler, in event.Envelope, sells ...event.OrderPlannedPayload) ([]event.Envelope, error) {
	r := h.momentum
	b := &emissions{h: h, in: in, at: r.rebalance.session}
	r.check(b, r.rebalance, sells, 0)
	return b.result()
}
