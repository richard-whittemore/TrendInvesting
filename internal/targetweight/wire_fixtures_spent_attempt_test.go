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

// spentListedRun restarts full Halted at session 17 (internal/risklimit
// fires, decides). Session 20's broker snapshot is changed by at20; sessions
// 21 and 22 keep session 20's SPY holding, so the account stays above 98%
// where the full run had already sold, and at session 22 the margin alarm
// turns urgent, which fires the incident's sale again (ADR 0019, amendment
// of 2026-10-17).
func spentListedRun(t *testing.T, full run, at20 func(*event.BrokerSnapshotPayload)) run {
	t.Helper()
	var held int64
	keep := func(b *event.BrokerSnapshotPayload) {
		for i := range b.Positions {
			if b.Positions[i].InstrumentID == "SPY" {
				b.Positions[i].Quantity = held
			}
		}
	}
	return restartAt17(t, full, options{prelude: []event.Envelope{haltedState(t)}, brokerMutate: map[int]func(*event.BrokerSnapshotPayload){
		20: func(b *event.BrokerSnapshotPayload) {
			for _, p := range b.Positions {
				if p.InstrumentID == "SPY" {
					held = p.Quantity
				}
			}
			at20(b)
		},
		21: keep,
		22: func(b *event.BrokerSnapshotPayload) {
			keep(b)
			b.ExcessLiquidity = 0.1 * b.NetLiquidation
		},
	}})
}

// TestTheHandlerJournalsTheSpentListedWithholdAndResumeKeepsIt: a Halted
// incident's sale back to 98% withheld beside a listed sell (ADR 0019, note
// of 2026-12-25, rule 1) spends the incident's one attempt (rule 2) and it
// stays spent (rule 3). The handler journals the withhold; once the listing
// clears, the account still above 98%, the urgent margin alarm fires the
// sale again and nothing is planned, released or withheld; crash resume
// replays the journalled inputs to the same decisions. The control run,
// withheld instead for values that are not positive (no attempt), sells
// from the same later snapshots, so the no-sale checks can fail.
func TestTheHandlerJournalsTheSpentListedWithholdAndResumeKeepsIt(t *testing.T) {
	full := simulate(t, options{brokers: true})
	control := spentListedRun(t, full, func(b *event.BrokerSnapshotPayload) { b.NetLiquidation = 0 })
	if sold := sales(t, control.decisions); len(sold) == 0 {
		t.Fatal("control: with the attempt unspent the later snapshots planned no sale, so the no-sale check below is vacuous")
	}
	r := spentListedRun(t, full, func(b *event.BrokerSnapshotPayload) {
		b.OpenOrders = append(b.OpenOrders, event.BrokerOrder{BrokerOrderID: "ib-9", InstrumentID: "SPY",
			Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 1})
	})
	if len(ofType(r.decisions, event.MarginAlarmEventType)) == 0 {
		t.Fatal("setup: the margin alarm never fired")
	}
	withheld := ofType(r.decisions, event.SaleWithheldEventType)
	if len(withheld) != 1 {
		t.Fatalf("the run journalled %d withheld sales, want one", len(withheld))
	}
	var w event.SaleWithheldPayload
	decode(t, withheld[0], &w)
	if w.Reason != event.SaleWithheldUnknownWorkingSell || w.Tag != "engine-state:joint:recorded" || !w.Attempted() {
		t.Fatalf("withheld %+v, want the incident's unknown-working-sell, attempted", w)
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
