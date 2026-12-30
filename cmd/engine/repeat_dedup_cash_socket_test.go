package main

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// cashBookedRun is a paper run serving the socket with a buy it released to
// be sent, as countedFillRun, whose book states cash: anchorCash, in
// dollars, is the cash its latest account snapshot states, holding nothing,
// before the buy fills.
type cashBookedRun struct {
	countedFillRun
	anchorCash float64
}

// cashBookedRuns start a paper Boost run fed account snapshot version 4,
// which states cash, from its first session until it releases an order, and
// countedFillRuns' paper IRA Momentum run, whose month's snapshots state
// cash already. A run's book gains its cash only with a fresh run (ADR
// 0019), so Boost's snapshots state it from the first: the starting book's
// 4000 dollars, nothing held, as no order filled before the first release.
// The joint account's adapter sends version 3 today, which states no cash,
// so the engine compares Boost's cash only when its snapshots state it
// (docs/manual/reconciliation.md, "The joint account's cash").
func cashBookedRuns() map[string]func(*testing.T) cashBookedRun {
	momentum := countedFillRuns()["momentum"]
	return map[string]func(*testing.T) cashBookedRun{
		"boost": func(t *testing.T) cashBookedRun {
			opts, cfg := paperBoostOptions(t, t.TempDir())
			stop := startEngine(t, opts)
			feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", paperFirstInput)
			for i := 0; ; i++ {
				if i == 60 {
					t.Fatal("setup: no order was released in 60 sessions")
				}
				at, price := boostSession(i), boostClose(i)
				view := func(label string) event.PriceView {
					return event.PriceView{View: label, Open: price, High: price, Low: price, Close: price, Volume: 1e6}
				}
				feed.send(event.CompletedBarEventType, event.CompletedBarAdjustedVersion, fmt.Sprintf("bar:%d", i), at,
					event.CompletedBarAdjustedPayload{
						CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: at, SplitAdjusted: view(event.ViewSplitAdjusted), Raw: view(event.ViewRaw)},
						Adjusted:            view(event.ViewAdjusted), AdjustedBase: "2024-01-02",
					})
				snapshot := event.AccountCashSnapshotPayload{
					AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: feed.account, AsOf: at, Currency: "USD", NetLiquidation: feed.cash},
					SettledCash:                     new(feed.cash), TotalCash: feed.cash,
				}
				feed.send(event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, fmt.Sprintf("snapshot:%d", i), at, snapshot)
				feed.send(event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, fmt.Sprintf("mark:%d", i), at,
					event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: price, Source: event.AdapterIBKR})
				feed.send(event.SessionClosedEventType, event.SessionClosedSchemaVersion, fmt.Sprintf("session:%d", i), at,
					event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
				if len(feed.released) > 0 {
					return cashBookedRun{countedFillRun{opts, feed.released[0], at.Add(time.Minute), feed.trySend, &feed.sequence, feed.client.Close, stop, nil}, feed.cash}
				}
			}
		},
		"momentum": func(t *testing.T) cashBookedRun {
			// The month's last snapshot, of 2025-01-31, states 10000
			// dollars and nothing held.
			return cashBookedRun{momentum(t), 10000}
		},
	}
}

// bookedFillReconciliation runs start's paper run with its buy filled in
// part once, counted, then delivered again as redelivery says ("" none,
// "same" the idempotent redelivery, "conflicting" the reused-fill-ID
// refusal), and returns the result of a reconciliation read after them, and
// the counted fill. The reconciliation states the part held and the anchor's
// cash less the one fill's cost, so a fill booked once explains it exactly, and a fill
// whose cash or commission is booked twice leaves the residual of its second
// booking.
func bookedFillReconciliation(t *testing.T, start func(*testing.T) cashBookedRun, redelivery string) (event.ReconciliationResultPayload, event.TargetWeightFillPayload) {
	t.Helper()
	r := start(t)
	if r.order.Side != event.OrderSideBuy || r.order.Quantity < 2 {
		t.Fatalf("setup: order %s is %s %d, want a buy of at least two units to fill in part", r.order.ClientOrderID, r.order.Side, r.order.Quantity)
	}
	part := r.order.Quantity / 2
	counted := fillOf(r.order, "fill:"+r.order.ClientOrderID, part, 0.5, r.at)
	if err := r.send(event.FillEventType, counted.SchemaVersion(), "fill:counted", r.at, counted); err != nil {
		t.Fatalf("setup: the counted fill = %v, want it accepted", err)
	}
	switch redelivery {
	case "same":
		if err := r.send(event.FillEventType, counted.SchemaVersion(), "fill:redelivered", r.at.Add(time.Minute), counted); err != nil {
			t.Fatalf("the idempotent redelivery = %v, want it accepted", err)
		}
	case "conflicting":
		again := counted
		again.Commission = 0.75
		err := r.send(event.FillEventType, again.SchemaVersion(), "fill:redelivered", r.at.Add(time.Minute), again)
		if err == nil || !strings.Contains(err.Error(), "for a different execution") {
			t.Fatalf("the conflicting redelivery = %v, want the reused-fill-ID refusal", err)
		}
		// The refused redelivery is committed with its mark, so it spent
		// its sequence.
		*r.sequence++
	}
	obs := event.ReconciliationPayload{
		QuantityScale: r.order.QuantityScale, AccountID: r.order.AccountID, ReconciliationID: "reconcile", Trigger: event.ReconciliationTriggerMorning,
		AsOf: r.at.Add(2 * time.Minute), Unreadable: []string{},
		Positions: []event.AccountPosition{{InstrumentID: r.order.InstrumentID, Quantity: part}},
		TotalCash: (math.Round(r.anchorCash*100) - float64(fillCostCents(counted))) / 100, Currency: "USD",
	}
	if err := r.send(event.ReconciliationEventType, obs.SchemaVersion(), "reconcile", obs.AsOf, obs); err != nil {
		t.Fatalf("the reconciliation = %v, want it read", err)
	}
	_ = r.closeFeed()
	if err := r.stop(); err != nil {
		t.Fatalf("run = %v, want a clean stop", err)
	}
	for _, e := range recoverFile(t, r.opts.logPath).Entries {
		if e.Kind != journal.KindDecision || e.Envelope.Type != event.ReconciliationResultEventType {
			continue
		}
		var p event.ReconciliationResultPayload
		if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p.InputID == "reconcile" {
			return p, counted
		}
	}
	t.Fatal("the log holds no result for the reconciliation")
	return event.ReconciliationResultPayload{}, counted
}

// fillCostCents returns buy p's cost in cents. ADR 0019 (amended 2026-12-02)
// rounds the exact fill value and the order's total commission separately,
// half away from zero. The fill must be the order's only fill.
func fillCostCents(p event.TargetWeightFillPayload) int64 {
	roundCents := func(dollars *big.Rat) int64 {
		cents := new(big.Rat).Mul(dollars, big.NewRat(100, 1))
		cents.Add(cents, big.NewRat(int64(cents.Sign()), 2))
		return new(big.Int).Quo(cents.Num(), cents.Denom()).Int64()
	}
	shares := big.NewRat(p.Quantity, event.QuantityUnits(p.QuantityScale))
	value := new(big.Rat).Mul(event.DecimalRat(p.Price), shares)
	return roundCents(value) + roundCents(event.DecimalRat(p.Commission))
}

func TestFillCostCentsRoundsHalfCentsSeparately(t *testing.T) {
	p := event.TargetWeightFillPayload{
		Side: event.OrderSideBuy, Quantity: 305000, QuantityScale: event.FractionalQuantityScale,
		Price: 79.71, Commission: 0.005,
	}
	// 30.5 × $79.71 is exactly $2431.155. ADR 0019 (amended 2026-12-02)
	// rounds the fill to 243116 cents and the order's commission to 1 cent.
	if got := fillCostCents(p); got != 243117 {
		t.Errorf("fillCostCents = %d cents, want 243117", got)
	}
}

// The commission and cash of a fill a paper run counted, Boost or Momentum,
// are booked once however the fill is delivered again cleanly: after an
// idempotent redelivery under a fresh envelope ID, or the ordinary
// reused-fill-ID refusal, a reconciliation's result is the one a control run
// that never received the redelivery records, and that result is the single
// booking, the anchor's cash less the fill's one cost, explained by that one
// fill (ADR 0019, "Explained means": a fill already applied can never be
// added again to erase a difference; ADR 0019, amended 2026-12-02; fail
// closed, AGENTS.md). It sees the booking only through the reconciliation,
// which is built from the risk gate's fill changes: cash or budget a
// strategy keeps for its own sizing is not checked here.
func TestACleanRedeliveryOfACountedFillBooksItsCommissionAndCashOnce(t *testing.T) {
	for strategy, start := range cashBookedRuns() {
		t.Run(strategy, func(t *testing.T) {
			control, counted := bookedFillReconciliation(t, start, "")
			cost := fillCostCents(counted)
			cash, found := event.ReconciliationComponent{}, false
			for _, c := range control.Components {
				if c.Component == event.ReconciliationComponentCash {
					cash, found = c, true
				}
			}
			switch {
			case !control.CashCompared || !found:
				t.Fatalf("the control's reconciliation compared no cash: %+v", control)
			case cash.Book-cash.Expected != cost:
				t.Errorf("the control books cash %d to %d cents, want the one fill's cost %d", cash.Book, cash.Expected, cost)
			case cash.Residual != 0 || !slices.Equal(cash.Explanations, []string{counted.FillID}):
				t.Errorf("the control's cash is explained by %v with residual %d, want the one fill %s and none", cash.Explanations, cash.Residual, counted.FillID)
			case control.Classification != event.ReconciliationExplained:
				t.Errorf("the control's reconciliation is %s (%s), want the one booking explained", control.Classification, control.Detail)
			}
			for _, redelivery := range []string{"same", "conflicting"} {
				t.Run(redelivery+" execution", func(t *testing.T) {
					got, _ := bookedFillReconciliation(t, start, redelivery)
					if !reflect.DeepEqual(got, control) {
						t.Errorf("after the redelivery the reconciliation is\n%+v\nwant the control's\n%+v", got, control)
					}
				})
			}
		})
	}
}
