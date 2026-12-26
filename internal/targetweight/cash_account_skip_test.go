package targetweight

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// TestCashAccountSkipOfAFractionalBuyValidates: under D7-F a skipped
// whole buy records its exact requested value, never floating-point shares
// (ADR 0026, D7-F; amendment of 2026-12-25). Figures are synthetic.
func TestCashAccountSkipOfAFractionalBuyValidates(t *testing.T) {
	o := event.OrderPlannedPayload{
		AccountID: "ira-traditional", Tag: "t", ClientOrderID: "t-buy", InstrumentID: "AAA",
		Side: event.OrderSideBuy, Phase: event.OrderSideBuy, Quantity: 145000, QuantityScale: 10000,
		FractionalIncrement: "1", TargetWeight: 0.1, NetLiquidation: 1000, ReferencePrice: 10.101,
	}
	for _, reason := range []string{event.OrderSkippedCashAccountSold, event.OrderSkippedNegativeCash} {
		p := wholeBuySkip(o, reason)
		if err := p.Validate(); err != nil {
			t.Fatalf("%s: %v", reason, err)
		}
		if p.RequestedValue != "146.4645" || p.Shares != 0 {
			t.Errorf("%s: requested %q, shares %v; want 146.4645 and 0", reason, p.RequestedValue, p.Shares)
		}
	}
	// The record keeps every digit of the product, beyond twelve decimals
	// (the field's doc: an exact decimal).
	long := o
	long.Quantity, long.ReferencePrice = 1234, 80.67000000000002
	if p := wholeBuySkip(long, event.OrderSkippedCashAccountSold); p.Validate() != nil || p.RequestedValue != "9.954678000000002468" {
		t.Errorf("requested %q; want the exact 9.954678000000002468", p.RequestedValue)
	}
	// The scale-0 branch is defensive: validation refuses cash-account with
	// minimum-lot, so no cash-account run plans a whole-share buy (ADR 0026,
	// note of 2026-12-26, "cash-account is D7-F only").
	whole := o
	whole.Quantity, whole.QuantityScale, whole.FractionalIncrement = 12, 0, ""
	if p := wholeBuySkip(whole, event.OrderSkippedCashAccountSold); p.Validate() != nil || p.Shares != 12 {
		t.Errorf("a whole-share skip %+v is invalid or not 12 shares", p)
	}
}

// TestCashAccountSkipsBuysBesideASellHeldByWorkingSells: a plan whose only
// sell was skipped as held by working sells is still a selling rebalance
// under the cash-account rule (ADR 0026, amendment of 2026-12-25).
func TestCashAccountSkipsBuysBesideASellHeldByWorkingSells(t *testing.T) {
	raw, err := os.ReadFile("../../cmd/engine/testdata/momentum-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Execution.AccountType, cfg.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount
	cfg.Execution.ShareQuantity, cfg.Execution.FractionalIncrement = event.ShareQuantityFractional, "1"
	at := time.Date(2025, 1, 2, 21, 0, 0, 0, time.UTC)
	h, err := New("momentum/test", cfg, Options{DecideFrom: at})
	if err != nil {
		t.Fatal(err)
	}
	r := h.momentum
	r.snapshot = &event.AccountCashSnapshotPayload{TotalCash: 100}
	buy := event.OrderPlannedPayload{
		AccountID: cfg.AccountID, Tag: "t", ClientOrderID: "t-buy", InstrumentID: "AAA",
		Side: event.OrderSideBuy, Phase: event.OrderSideBuy, Quantity: 20000,
		QuantityScale: event.FractionalQuantityScale, FractionalIncrement: "1", TargetWeight: 0.1,
		NetLiquidation: 1000, ReferencePrice: 10,
	}
	held := event.OrderSkippedPayload{Side: event.OrderSideSell, Reason: event.OrderSkippedHeldByWorkingSells}
	b := &emissions{h: h, at: at}
	if !r.cashAccountSkips(b, orderplan.IRAPlan{Buys: []event.OrderPlannedPayload{buy}, Skipped: []event.OrderSkippedPayload{held}}, nil) {
		t.Fatal("a plan with a sell held by working sells planned its buy phase")
	}
	// Under D7-F the skip names the buy's requested value, not shares.
	var s event.OrderSkippedPayload
	if len(b.out) != 1 || b.out[0].Type != event.OrderSkippedEventType || json.Unmarshal(b.out[0].Payload, &s) != nil {
		t.Fatalf("the skipped buy phase emitted %+v; want one order skipped", b.out)
	}
	if s.Reason != event.OrderSkippedCashAccountSold || s.RequestedValue != "20" || s.Shares != 0 {
		t.Errorf("skip %+v; want cash-account-sold naming requested value 20 and no shares", s)
	}
	b = &emissions{h: h, at: at}
	if r.cashAccountSkips(b, orderplan.IRAPlan{Buys: []event.OrderPlannedPayload{buy}, Skipped: []event.OrderSkippedPayload{{Side: event.OrderSideBuy}}}, nil) {
		t.Error("a buy-only plan with non-negative cash skipped its buy phase")
	}
	// A sell skipped for rounding to nothing sold nothing and is not held by
	// a working sell: the note names only planned, working and held sells.
	for _, reason := range []string{event.OrderSkippedBelowIncrement, event.OrderSkippedBelowOneShare} {
		b = &emissions{h: h, at: at}
		small := event.OrderSkippedPayload{Side: event.OrderSideSell, Reason: reason}
		if r.cashAccountSkips(b, orderplan.IRAPlan{Buys: []event.OrderPlannedPayload{buy}, Skipped: []event.OrderSkippedPayload{small}}, nil) {
			t.Errorf("a plan whose only sell was skipped %s skipped its buy phase", reason)
		}
	}
}
