package targetweight_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// The cost seam at the handler (ADR 0019, amended 2026-12-04): a
// commission, fee or broker-interest posting the Flex reader journalled,
// account.cost version 1, is an input that explains the cash it moved as a
// transfer does. The amounts are synthetic.

func costInput(t *testing.T, s *stream, id, kind string, amount float64, at time.Time) event.Envelope {
	return s.envelope(t, event.CostEventType, event.CostSchemaVersion, event.FlexLedgerIDPrefix+id, at,
		event.CostPayload{Kind: kind, Amount: amount, Currency: "USD", AsOf: at, TransactionID: id})
}

// interestMonth is the inputs of a month's interest credit: a reconciliation
// finds it before the reader has read its day, the reader records it and
// covers the day, and the next reconciliation settles it.
func interestMonth(t *testing.T, s *stream, at time.Time, recorded float64) []event.Envelope {
	obs := observation(iraAccount, 10, 1012.34)
	obs.AsOf = newYorkDay("2025-01-03").Add(17 * time.Hour)
	later := obs
	later.AsOf, later.ReconciliationID = newYorkDay("2025-01-06").Add(17*time.Hour), "morning:2"
	return []event.Envelope{
		flexStatusInput(t, s, event.FlexStateRead, "20250102", at.Add(30*time.Minute)),
		reconciliationInput(t, s, "reconciliation:1", obs),
		costInput(t, s, "I1", event.CostInterestReceived, recorded, newYorkDay("2025-01-03")),
		flexStatusInput(t, s, event.FlexStateRead, "20250103", newYorkDay("2025-01-04").Add(2*time.Hour)),
		reconciliationInput(t, s, "reconciliation:2", later),
	}
}

func TestAnInterestPostingTheReaderRecordsSettlesThePendingIncrease(t *testing.T) {
	h, s, at := bookedIRA(t)
	var outs [][]event.Envelope
	inputs := interestMonth(t, s, at, 12.34)
	for _, in := range inputs {
		outs = append(outs, mustApply(t, h, in))
	}
	var pending event.ReconciliationResultPayload
	decode(t, outs[1][0], &pending)
	if pending.Classification != event.ReconciliationPendingCashRead {
		t.Fatalf("the credit the reader has not read: %s: %s", pending.Classification, pending.Detail)
	}
	if outs[2] != nil {
		t.Fatalf("a cost decides nothing: %+v", outs[2])
	}
	last := outs[4]
	if len(last) != 2 {
		t.Fatalf("want the settled difference and the result, got %+v", last)
	}
	var settled, result event.ReconciliationResultPayload
	decode(t, last[0], &settled)
	decode(t, last[1], &result)
	if settled.Classification != event.ReconciliationExplained || settled.Components[0].Residual != 0 || result.Classification != event.ReconciliationExplained {
		t.Fatalf("settled %s (%+v), result %s: %s", settled.Classification, settled.Components, result.Classification, result.Detail)
	}

	// Replay determinism: the same inputs into a fresh handler give the
	// same decisions, byte for byte (ADR 0016).
	again, _, _ := bookedIRA(t)
	for i, in := range inputs {
		out := mustApply(t, again, in)
		if len(out) != len(outs[i]) {
			t.Fatalf("replay of %s: %d outputs, want %d", in.ID, len(out), len(outs[i]))
		}
		for j := range out {
			if !bytes.Equal(event.CanonicalEnvelopeBytes(out[j]), event.CanonicalEnvelopeBytes(outs[i][j])) {
				t.Fatalf("replay of %s differs: %s", in.ID, out[j].ID)
			}
		}
	}
}

func TestAPostingThatExplainsPartOfAPendingIncreaseDegradesOnCash(t *testing.T) {
	h, s, at := bookedIRA(t)
	var last []event.Envelope
	for _, in := range interestMonth(t, s, at, 10) {
		last = mustApply(t, h, in)
	}
	var settled event.ReconciliationResultPayload
	decode(t, last[0], &settled)
	if settled.Classification != event.ReconciliationUnexplained || settled.Components[0].Residual != 234 {
		t.Fatalf("settled %s: %+v", settled.Classification, settled.Components)
	}
}

func TestCostInputsAreChecked(t *testing.T) {
	h, s, at := bookedIRA(t)
	mustRefuse(t, h, s.envelope(t, event.CostEventType, 2, "ibkr-flex:I1", at,
		event.CostPayload{Kind: event.CostFee, Amount: -1, Currency: "USD", AsOf: at, TransactionID: "I1"}), "schema version")
	mustRefuse(t, h, costInput(t, s, "I1", event.CostFee, 0, at), "non-zero")
	mustRefuse(t, h, s.envelope(t, event.CostEventType, event.CostSchemaVersion, "ibkr-flex:I1", at, "not a cost"), "decode")
	mustRefuse(t, h, s.envelope(t, event.CostEventType, event.CostSchemaVersion, "ibkr-flex:I9", at,
		event.CostPayload{Kind: event.CostFee, Amount: -1, Currency: "USD", AsOf: at, TransactionID: "I1"}), "record ID")
	mustApply(t, h, costInput(t, s, "I1", event.CostFee, -1, at))
	mustRefuse(t, h, costInput(t, s, "I1", event.CostFee, -2, at), "reused")
	// A reversal is a restatement to nothing.
	mustApply(t, h, s.envelope(t, event.CostEventType, event.CostSchemaVersion, "ibkr-flex:I1"+event.FlexCostRestated+"1", at,
		event.CostPayload{Kind: event.CostFee, Amount: 0, Currency: "USD", AsOf: at, TransactionID: "I1"}))
	// Boost reads it too: its book states no cash, so it changes no result.
	b, bs := bookedBoost(t)
	if out := mustApply(t, b, costInput(t, bs, "I1", event.CostInterestReceived, 5, sessionEnd(0))); out != nil {
		t.Errorf("Boost: %+v", out)
	}
}
