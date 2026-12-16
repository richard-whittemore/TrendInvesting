package targetweight_test

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// The joint account's cash at the handler (ADR 0019, "Quantities and
// unexplained cash residuals both have zero tolerance"): a Boost book read
// from account.snapshot version 4 states IBKR's total cash, a margin loan as
// a negative figure, and a reconciliation compares it to the cent. The
// figures are synthetic.

// boostCashSnapshot is the joint account's version 4 snapshot id at session
// n's close: 147 SPY and cash.
func boostCashSnapshot(t *testing.T, s *stream, id string, n int, cash float64) event.Envelope {
	t.Helper()
	return s.envelope(t, event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, id, sessionEnd(n),
		event.AccountCashSnapshotPayload{
			AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: sessionEnd(n), NetLiquidation: 8530, Currency: "USD",
				Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 147}}},
			SettledCash: new(cash), TotalCash: cash,
		})
}

// cashBookedBoost is a configured Boost handler whose book is session 0's
// version 4 snapshot: 147 SPY on a margin loan of 4,700.00.
func cashBookedBoost(t *testing.T) (*targetweight.Handler, *stream) {
	t.Helper()
	h, s := configured(t)
	mustApply(t, h, boostCashSnapshot(t, s, "snapshot:0", 0, -4700))
	return h, s
}

func resultOf(t *testing.T, e event.Envelope) event.ReconciliationResultPayload {
	t.Helper()
	var r event.ReconciliationResultPayload
	decode(t, e, &r)
	return r
}

func TestTheJointAccountsCashIsComparedAndMatches(t *testing.T) {
	h, s := cashBookedBoost(t)
	out := mustApply(t, h, reconciliationInput(t, s, "reconciliation:1", observation("joint", 147, -4700)))
	if len(out) != 1 {
		t.Fatalf("a margin loan unchanged records the result alone: %+v", out)
	}
	if r := resultOf(t, out[0]); r.Classification != event.ReconciliationMatched || !r.CashCompared || r.Currency != "USD" {
		t.Errorf("result %+v", r)
	}
}

// TestTheJointAccountsCashOneCentShortDegradesOnCash: with no journalled
// event for it, one cent either way degrades the account on its total cash
// and freezes no instrument.
func TestTheJointAccountsCashOneCentShortDegradesOnCash(t *testing.T) {
	for name, cash := range map[string]float64{"short": -4700.01, "over": -4699.99} {
		t.Run(name, func(t *testing.T) {
			h, s := cashBookedBoost(t)
			out := mustApply(t, h, reconciliationInput(t, s, "reconciliation:1", observation("joint", 147, cash)))
			if len(out) != 2 {
				t.Fatalf("want the result and the engine state, got %+v", out)
			}
			if r := resultOf(t, out[0]); r.Classification != event.ReconciliationUnexplained || !r.CashCompared {
				t.Errorf("result %+v", r)
			}
			var state event.EngineStatePayload
			decode(t, out[1], &state)
			if state.State != event.EngineStateDegraded || len(state.ScopeInstrumentIDs) != 0 ||
				!slices.Equal(state.ScopeCashComponents, []string{event.ReconciliationComponentCash}) {
				t.Errorf("state %+v", state)
			}
		})
	}
}

// TestTheJointAccountsCashUnreadHalts: an unavailable balance is not zero
// (ADR 0019), so once the book states cash a reading without it is
// unverifiable.
func TestTheJointAccountsCashUnreadHalts(t *testing.T) {
	h, s := cashBookedBoost(t)
	obs := observation("joint", 147, 0)
	obs.Currency, obs.Unreadable = "", []string{event.ReconciliationComponentCash}
	out := mustApply(t, h, reconciliationInput(t, s, "reconciliation:1", obs))
	if len(out) != 2 || resultOf(t, out[0]).Classification != event.ReconciliationUnverifiable {
		t.Fatalf("want unverifiable and the state, got %+v", out)
	}
	var state event.EngineStatePayload
	decode(t, out[1], &state)
	if state.State != event.EngineStateHalted || state.Reason != event.EngineStateReasonReconciliationUnverifiable ||
		len(state.ScopeInstrumentIDs)+len(state.ScopeOrderIDs)+len(state.ScopeCashComponents) != 0 {
		t.Errorf("the whole account halts: %+v", state)
	}
}

// TestMarginInterestTheReaderRecordsExplainsTheJointAccountsCash: the
// month's interest on the margin loan is a decrease the Flex reader has not
// read, pending, until its account.cost explains it to the cent (ADR 0019,
// amended 2026-12-04); the same inputs replay to the same records.
func TestMarginInterestTheReaderRecordsExplainsTheJointAccountsCash(t *testing.T) {
	run := func() ([]event.Envelope, []event.Envelope) {
		h, s := cashBookedBoost(t)
		status := func(covered string, checked time.Time) event.Envelope {
			return s.envelope(t, event.FlexStatusEventType, event.FlexStatusSchemaVersion, "ibkr-flex-status:"+checked.Format(time.RFC3339), checked,
				event.FlexStatusPayload{AccountID: "joint", State: event.FlexStateRead, CheckedAt: checked, CoveredTo: covered})
		}
		mustApply(t, h, status("20250102", sessionEnd(0).Add(30*time.Minute)))
		obs := observation("joint", 147, -4712.34)
		obs.AsOf = newYorkDay("2025-01-03").Add(17 * time.Hour)
		pending := mustApply(t, h, reconciliationInput(t, s, "reconciliation:1", obs))
		mustApply(t, h, costInput(t, s, "I1", event.CostInterestPaid, -12.34, newYorkDay("2025-01-03")))
		mustApply(t, h, status("20250103", newYorkDay("2025-01-04").Add(2*time.Hour)))
		obs.AsOf, obs.ReconciliationID = newYorkDay("2025-01-06").Add(17*time.Hour), "morning:2"
		return pending, mustApply(t, h, reconciliationInput(t, s, "reconciliation:2", obs))
	}
	pending, settled := run()
	if len(pending) != 1 || resultOf(t, pending[0]).Classification != event.ReconciliationPendingCashRead {
		t.Fatalf("interest not yet read is pending and moves no state: %+v", pending)
	}
	if len(settled) != 2 || resultOf(t, settled[0]).Classification != event.ReconciliationExplained ||
		resultOf(t, settled[1]).Classification != event.ReconciliationExplained {
		t.Fatalf("the recorded interest explains the cash: %+v", settled)
	}
	againPending, againSettled := run()
	if !reflect.DeepEqual(pending, againPending) || !reflect.DeepEqual(settled, againSettled) {
		t.Error("the replay differs")
	}
}

// TestARunsBookNeverGainsOrLosesItsCash: a version 4 snapshot after a
// version 3 one would make a cash figure no reconciliation verified the
// anchor, and a version 3 one after a version 4 would stop the comparison
// unsaid, so each is refused and the book in force stays (ADR 0019,
// "Explained means", condition 1).
func TestARunsBookNeverGainsOrLosesItsCash(t *testing.T) {
	h, s := bookedBoost(t)
	mustRefuse(t, h, boostCashSnapshot(t, s, "snapshot:1", 1, -4700), "fresh run")
	out := mustApply(t, h, reconciliationInput(t, s, "reconciliation:1", observation("joint", 147, -4700)))
	if r := resultOf(t, out[0]); r.AnchorID != "snapshot:0" || r.CashCompared {
		t.Errorf("the version 3 book stays in force: %+v", r)
	}

	h, s = cashBookedBoost(t)
	mustRefuse(t, h, boostSnapshot(t, s, "snapshot:1", 1, 147), "fresh run")
	out = mustApply(t, h, reconciliationInput(t, s, "reconciliation:1", observation("joint", 147, -4700)))
	if r := resultOf(t, out[0]); r.AnchorID != "snapshot:0" || !r.CashCompared {
		t.Errorf("the version 4 book stays in force: %+v", r)
	}
}

// TestBoostRefusesACashSnapshotItCannotRead: a version 4 snapshot with no
// total cash is refused, never read as zero (ADR 0019), and Boost reads no
// fractional version (ADR 0026, D7-F is the IRA's).
func TestBoostRefusesACashSnapshotItCannotRead(t *testing.T) {
	h, s := configured(t)
	base := event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: sessionEnd(0), NetLiquidation: 8530, Currency: "USD", Positions: []event.AccountPosition{}}
	mustRefuse(t, h, s.envelope(t, event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, "a", sessionEnd(0), struct {
		event.AccountPositionsSnapshotPayload
		SettledCash float64 `json:"settled_cash"`
	}{base, 0}), "total cash is required")
	fractional := base
	fractional.QuantityScale = 10000
	mustRefuse(t, h, s.envelope(t, event.AccountSnapshotEventType, event.AccountSnapshotFractionalCashVersion, "b", sessionEnd(0),
		event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: fractional, SettledCash: new(1.0), TotalCash: 1}), "schema version")
}
