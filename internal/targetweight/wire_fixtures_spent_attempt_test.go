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

// TestTheHandlerJournalsTheSpentListedWithholdAndResumeKeepsIt: a Halted
// incident's sale back to 98% withheld beside a listed sell spends the
// incident's one attempt (ADR 0019, note of 2026-12-25, rules 1 and 3). The
// handler journals the withhold; once the listing clears, the urgent margin
// alarm fires the sale again and nothing is planned, released or withheld; crash resume replays
// the journalled inputs to the same decisions.
func TestTheHandlerJournalsTheSpentListedWithholdAndResumeKeepsIt(t *testing.T) {
	full := simulate(t, options{brokers: true})
	// The margin alarm turning urgent at session 22, after the listing
	// cleared, fires the incident's sale again (ADR 0019, amendment of
	// 2026-10-17); the attempt is spent, so it decides nothing.
	r := restartAt17(t, full, options{prelude: []event.Envelope{haltedState(t)}, brokerMutate: map[int]func(*event.BrokerSnapshotPayload){
		22: func(b *event.BrokerSnapshotPayload) { b.ExcessLiquidity = 0.1 * b.NetLiquidation },
		20: func(b *event.BrokerSnapshotPayload) {
			b.OpenOrders = append(b.OpenOrders, event.BrokerOrder{BrokerOrderID: "ib-9", InstrumentID: "SPY",
				Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 1})
		},
	}})
	withheld := ofType(r.decisions, event.SaleWithheldEventType)
	if len(ofType(r.decisions, event.MarginAlarmEventType)) == 0 {
		t.Fatal("setup: the margin alarm never fired")
	}
	if len(withheld) != 1 {
		t.Fatalf("the run journalled %d withheld sales, want one", len(withheld))
	}
	var w event.SaleWithheldPayload
	decode(t, withheld[0], &w)
	if w.Reason != event.SaleWithheldUnknownWorkingSell {
		t.Fatalf("withheld %+v, want unknown-working-sell", w)
	}
	if sold := sales(t, r.decisions); len(sold) != 0 {
		t.Errorf("planned a sale after the spent withhold: %+v", sold)
	}
	if released := ofType(r.decisions, event.OrderReleasedEventType); len(released) != 0 {
		t.Errorf("released %d orders after the spent withhold", len(released))
	}

	// Crash resume: the journalled inputs, replayed into a new handler,
	// reach the same decisions, so the attempt stays spent.
	header, records, err := journal.Read(bytes.NewReader(writeJournal(t, r)))
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.CheckIdentity(header, records); err != nil {
		t.Fatal(err)
	}
	inputs, decisions, err := journal.Split(records)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := targetweight.New(strategyVersion, testConfiguration(), targetweight.Options{DecideFrom: sessionEnd(0)})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := replay.New(handler)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := engine.Run(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if d := replay.Equivalent(decisions, replayed); d != nil {
		t.Fatalf("resume decided differently: %v", d)
	}
}
