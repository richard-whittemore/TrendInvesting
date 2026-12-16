package targetweight_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestTheHandlerJournalsTheIncidentsWithheldSaleTheRestartCheckReads: a sale
// back to 98% withheld in a Halted incident because IBKR's open orders were
// unreadable journals the withhold the restart check counts as the
// incident's one attempt (ADR 0019, amendment of 2026-10-17;
// internal/restart, TestTheRestartCheckReadsTheEnginesWithheldSaleFixture).
func TestTheHandlerJournalsTheIncidentsWithheldSaleTheRestartCheckReads(t *testing.T) {
	full := simulate(t, options{brokers: true})
	r := restartAt17(t, full, options{prelude: []event.Envelope{haltedState(t)}, brokerMutate: map[int]func(*event.BrokerSnapshotPayload){
		20: func(b *event.BrokerSnapshotPayload) { b.Unreadable = []string{event.BrokerComponentOpenOrders} },
	}})
	withheld := ofType(r.decisions, event.SaleWithheldEventType)
	if len(withheld) != 1 {
		t.Fatalf("the run journalled %d withheld sales, want one", len(withheld))
	}
	holdWireFixture(t, "sale-withheld-incident.json", causeOf(t, r, withheld[0].ID), withheld[0])
}

// TestTheHandlerJournalsThePendingCashResultTheRestartCheckReads: a cash
// difference on a day the Flex reader has not read journals the pending
// result the restart check refuses a fresh run over until the owner states
// the book (ADR 0019, amended 2026-10-21; internal/restart,
// TestTheRestartCheckReadsTheEnginesPendingCashFixture).
func TestTheHandlerJournalsThePendingCashResultTheRestartCheckReads(t *testing.T) {
	h, s := cashBookedBoost(t)
	checked := sessionEnd(0).Add(30 * time.Minute)
	mustApply(t, h, s.envelope(t, event.FlexStatusEventType, event.FlexStatusSchemaVersion, "ibkr-flex-status:"+checked.Format(time.RFC3339), checked,
		event.FlexStatusPayload{AccountID: "joint", State: event.FlexStateRead, CheckedAt: checked, CoveredTo: "20250102"}))
	obs := observation("joint", 147, -4712.34)
	obs.AsOf = newYorkDay("2025-01-03").Add(17 * time.Hour).UTC()
	in := reconciliationInput(t, s, "reconciliation:1", obs)
	out := mustApply(t, h, in)
	if len(out) != 1 || out[0].Type != event.ReconciliationResultEventType {
		t.Fatalf("want the result alone, got %+v", out)
	}
	holdWireFixture(t, "reconciliation-result-pending.json", in, out[0])
}

// TestTheHandlerJournalsTheReleasedOrderTheRestartCheckReads: the first order
// released for the decision targets-decided.json holds is the one that
// leaves its rebalance in progress when no report on it follows (ADR 0026,
// point 5; internal/restart,
// TestTheRestartCheckReadsTheRebalanceOfTheEnginesDecisionFixture).
func TestTheHandlerJournalsTheReleasedOrderTheRestartCheckReads(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{noMark: map[string]string{"2025-02-28": "BBB"}, rawScale: map[string]float64{"IEF": 40}})
	for _, e := range ofType(r.decisions, event.OrderReleasedEventType) {
		var p event.OrderReleasedPayload
		decode(t, e, &p)
		if p.Tag == febDecisionID {
			holdWireFixture(t, "order-released.json", causeOf(t, r.run, e.ID), e)
			return
		}
	}
	t.Fatal("February released no order")
}
