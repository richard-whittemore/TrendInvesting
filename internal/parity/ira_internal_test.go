package parity

import (
	"math"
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
