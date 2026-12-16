package targetweight_test

import (
	"bytes"
	"context"
	"math"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// TestARebalanceCostingItsCashToTheCentIsReleasedAndRebuilt runs a whole-share
// month whose two buys cost, worst case, exactly the cash they are funded
// from, where counting the cash down would leave the second a hair short: both
// are released and the account stays Normal (ADR 0026, point 2, "Scaling").
// The committed sum is recorded nowhere, so a run rebuilt from the journal's
// inputs alone, as a resume and a replay rebuild one, must add it up again to
// the same decisions (ADR 0017).
func TestARebalanceCostingItsCashToTheCentIsReleasedAndRebuilt(t *testing.T) {
	// 64 AAA and 119 CCC at 0.5% over their closes, plus $90.85 each, cost 10,000.
	mutate := func(c *event.TargetWeightConfigurationPayload) {
		c.Execution.MaxFeesPerOrder, c.Limits.PriceBand = 90.85, 0.005
	}
	r := simulateMomentum(t, momentumOptions{mutate: mutate, stopAfter: "2025-02-03"})
	buys := released(t, r.decisions)
	if len(buys) != 2 || buys[0].Quantity != 64 || buys[1].Quantity != 119 || len(ofType(r.decisions, event.OrderSkippedEventType)) != 0 {
		t.Fatalf("released %+v, want both buys whole", buys)
	}
	first, second := buys[0].Figures, buys[1].Figures
	if first.BuyCost+second.BuyCost != first.CashAvailable || !(second.BuyCost > second.CashAvailable) {
		t.Fatalf("costs %v and %v against %v, then %v: want a basket at its cash that the counted-down cash would refuse", first.BuyCost, second.BuyCost, first.CashAvailable, second.CashAvailable)
	}
	if states := ofType(r.decisions, event.EngineStateEventType); len(states) != 0 {
		t.Errorf("the account changed state: %s", states[0].Payload)
	}

	header, err := r.recorder.Header(r.hash, strategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := journal.Write(&buf, header, r.entries); err != nil {
		t.Fatal(err)
	}
	_, records, err := journal.Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	inputs, decisions, err := journal.Split(records)
	if err != nil {
		t.Fatal(err)
	}
	cfg := momentumConfiguration()
	mutate(&cfg)
	handler, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: closeOf("2025-01-02")})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := replay.New(handler)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := engine.Run(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if d := replay.Equivalent(decisions, rebuilt); d != nil {
		t.Fatalf("the rebuilt run decides differently: %+v", d)
	}
}

// TestTheBuyPhaseRunsOnceFromTheCashTheSellsLeft: February's buys wait for
// both sells and are then planned together, once. Their committed sum starts
// from the decision's cash plus the sells' proceeds net of commission, what
// the first buy records as available, and the buys' own fills plan no second
// phase from what is left (ADR 0026, point 2, "Budget").
func TestTheBuyPhaseRunsOnceFromTheCashTheSellsLeft(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{stopAfter: "2025-03-03", mutate: func(c *event.TargetWeightConfigurationPayload) {
		c.Execution.CashRule = event.CashRuleTotal
	}})
	orders := released(t, r.decisions)
	sells := map[string]bool{}
	for _, o := range orders[2:4] {
		sells[o.ClientOrderID] = o.Side == event.OrderSideSell
	}
	cash, proceeds, fills := 0.0, 0.0, 0
	for _, in := range r.inputs {
		switch in.Type {
		case event.AccountSnapshotEventType:
			if in.EventTime.Equal(closeOf("2025-02-28")) {
				var p event.AccountCashSnapshotPayload
				decode(t, in, &p)
				cash = p.TotalCash
			}
		case event.FillEventType:
			var p event.TargetWeightFillPayload
			decode(t, in, &p)
			if sells[p.ClientOrderID] {
				proceeds += event.SaleProceeds(p.Quantity, p.QuantityScale, p.Price, p.Commission)
				fills++
			}
		}
	}
	buys := orders[4:]
	if fills != 2 || len(buys) != 2 {
		t.Fatalf("%d sell fills and %d buys, want 2 of each", fills, len(buys))
	}
	if got, want := buys[0].Figures.CashAvailable, cash+proceeds; cash <= 0 || math.Abs(got-want) > 1e-6 {
		t.Errorf("the buys start from %v, want %v of cash and %v of proceeds", got, cash, proceeds)
	}
	planned := ofType(r.decisions, event.OrderPlannedEventType)[4:]
	if len(planned) != 2 || !planned[0].EventTime.Equal(planned[1].EventTime) {
		t.Errorf("%d buys planned, want both in one phase", len(planned))
	}
}
