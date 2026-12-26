package targetweight_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// TestAFreshRunReadsTheGroupsTheEngineWroteWhole: the reconciliation groups
// the real handler and gate write (a pending cash difference, its repeat,
// a close snapshot between, and both decided together by a later reading)
// read whole, so a fresh run's approval is not refused past them (ADR 0019, note
// of 2026-12-25). Each output is recorded in its input's group, as the
// recorder stamps it.
func TestAFreshRunReadsTheGroupsTheEngineWroteWhole(t *testing.T) {
	h, s, at := bookedIRA(t)
	var entries []journal.Entry
	apply := func(in event.Envelope) []event.Envelope {
		t.Helper()
		out := mustApply(t, h, in)
		entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: in})
		for _, o := range out {
			o.CausationID = in.ID
			entries = append(entries, journal.Entry{Kind: journal.KindDecision, Envelope: o})
		}
		return out
	}
	apply(flexStatusInput(t, s, event.FlexStateRead, "20250102", at.Add(30*time.Minute)))
	obs := observation(iraAccount, 10, 1500)
	obs.AsOf = newYorkDay("2025-01-03").Add(15 * time.Hour)
	apply(reconciliationInput(t, s, "reconciliation:1", obs))
	obs.AsOf, obs.ReconciliationID = obs.AsOf.Add(time.Hour), "reconnect:1"
	apply(reconciliationInput(t, s, "reconciliation:2", obs))
	next := closeOf("2025-01-03")
	apply(s.envelope(t, event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, "snapshot:1", next, event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: iraAccount, AsOf: next, NetLiquidation: 30500, Currency: "USD",
			Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 10}}},
		SettledCash: new(float64(1500)), TotalCash: 1500,
	}))
	apply(flexStatusInput(t, s, event.FlexStateRead, "20250103", newYorkDay("2025-01-03").Add(21*time.Hour+30*time.Minute)))
	obs.AsOf, obs.ReconciliationID = newYorkDay("2025-01-06").Add(9*time.Hour), "morning:2"
	if got := len(ofType(apply(reconciliationInput(t, s, "reconciliation:3", obs)), event.ReconciliationResultEventType)); got != 3 {
		t.Fatalf("want both readings decided and the new reading's result, got %d results", got)
	}
	approval := event.OperatorRunApprovedPayload{AccountID: iraAccount, Momentum: &event.MomentumStateInForce{}}
	for _, book := range []*event.StartingBook{nil, {Positions: []event.AccountPosition{}, TotalCash: 1500, Currency: "USD"}} {
		approval.StartingBook = book
		if err := restart.CheckPendingCash(entries, approval, "run-1.log"); err != nil {
			t.Errorf("CheckPendingCash(book=%t) = %v, want nil", book != nil, err)
		}
	}
	// The same log without the repeat's settlement is refused: the check
	// reads the engine's groups, not a hand-built shape.
	var broken []journal.Entry
	for _, e := range entries {
		if e.Envelope.ID != "reconciliation-result:"+iraAccount+":reconciliation:3:pending-cash:reconciliation:2" {
			broken = append(broken, e)
		}
	}
	if len(broken) != len(entries)-1 {
		t.Fatalf("the engine wrote no settlement of the repeat: %d entries", len(entries))
	}
	approval.StartingBook = nil
	if err := restart.CheckPendingCash(broken, approval, "run-1.log"); err == nil {
		t.Error("CheckPendingCash(repeat's settlement dropped) = nil, want a broken group")
	}
}
