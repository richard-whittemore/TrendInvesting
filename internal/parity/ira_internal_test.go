package parity

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestAD7FSkipWithNoUsableReferencePriceMatchesNothing: a D7-F skip records
// money; with no positive finite reference price its shares cannot be
// derived, so they are NaN and the plan fails closed (ADR 0026).
func TestAD7FSkipWithNoUsableReferencePriceMatchesNothing(t *testing.T) {
	for _, price := range []float64{0, math.Inf(1)} {
		k := recordSkip(event.OrderSkippedPayload{InstrumentID: "ZZZ", Side: "buy",
			Reason: event.OrderSkippedBelowIncrement, RequestedValue: "1", ReferencePrice: price})
		if !math.IsNaN(k.Shares) || k.Reason != event.OrderSkippedBelowOneShare {
			t.Errorf("price %v: %+v", price, k)
		}
	}
}

// TestAD7FRecordWithANonFiniteCashIsRefused: the cash a D7-F budget is
// withheld from must be a finite amount, so a NaN or an infinity fails
// closed before the buffer rule is checked (ADR 0026, D7-F). encoding/json
// cannot decode either into a float64, so the guard is exercised here on
// the payload directly, the way any other producer of one would reach it.
func TestAD7FRecordWithANonFiniteCashIsRefused(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := func(v string) *string { return &v }
	for _, cash := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		p := iraPayload{NLV: f(1), Budget: f(1), Scale: f(1), CashBuffer: f(0.01), CashBufferFraction: f(0.01),
			Cash: f(cash), RoundingSlack: f(0.1), ShareQuantity: s("fractional"), Increment: s("1"), ScaleRatio: s("1")}
		m := IRAMonth{Month: "2001-01"}
		err := d7fSizing(&m, p)
		if want := fmt.Sprintf("parity: 2001-01: cash %v", cash); err == nil || err.Error() != want {
			t.Errorf("cash %v: got %v, want %q", cash, err, want)
		}
	}
}

// TestAD7FQuantityOffTheShareUnitFailsTheCheck: at increment "1" every
// D7-F quantity is whole shares of ticks (ADR 0026, amendment 2026-11-29);
// a quantity with a remainder fails the check instead of being truncated
// to the export's whole shares.
func TestAD7FQuantityOffTheShareUnitFailsTheCheck(t *testing.T) {
	c := &Check{}
	if got := wholeShares(c, "2020-05 buy AAA", 19_000_000, event.FractionalQuantityScale); got != 1900 || c.Failures != 0 {
		t.Errorf("exact: %d shares, %d failures", got, c.Failures)
	}
	wholeShares(c, "2020-05 buy AAA", 19_003_333, event.FractionalQuantityScale)
	if c.Failures != 1 || !strings.Contains(c.First, "not whole shares") {
		t.Errorf("remainder: %d failures, first %q", c.Failures, c.First)
	}
	if got := wholeShares(c, "x", -40, 1); got != -40 || c.Failures != 1 {
		t.Errorf("whole-share unit: %d, %d failures", got, c.Failures)
	}
}
