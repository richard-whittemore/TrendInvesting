package targetweight_test

import (
	"bytes"
	"context"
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
