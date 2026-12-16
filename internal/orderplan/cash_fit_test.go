package orderplan_test

import (
	"math"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// TestCommittedFitsTheRunningSum is the one sum the fit and the gate share
// (ADR 0026, point 2, "Scaling"): costs added in release order and compared
// with the starting cash, never the cash counted down.
func TestCommittedFitsTheRunningSum(t *testing.T) {
	c := orderplan.NewCommitted(6166.49)
	if !c.Fits(6166.49) || c.Fits(6166.50) {
		t.Error("a first cost fits up to the cash and no further")
	}
	c.Add(2794.89)
	if c.Total() != 2794.89 || c.Cash() != 6166.49 || !c.Fits(3371.60) || c.Fits(3371.61) {
		t.Errorf("after %v: 3371.60 fits %v, 3371.61 fits %v", c.Total(), c.Fits(3371.60), c.Fits(3371.61))
	}
	nan := orderplan.NewCommitted(math.NaN())
	if nan.Fits(0) || c.Fits(math.NaN()) || c.Fits(math.Inf(1)) {
		t.Error("NaN cash, a NaN cost or an infinite one must fit nothing")
	}
}

// TestAScaledBasketIsTrimmedUntilItFits: a scaled whole-share basket whose
// worst-case sum lands a hair above the budget loses one share at a time
// from its last buy, which is how the code makes the scaled result fit the
// budget with worst-case fees included (ADR 0026, amendment of 2026-10-17,
// "Buy scaling always fits the budget").
func TestAScaledBasketIsTrimmedUntilItFits(t *testing.T) {
	// Scaled by 0.5: 7 x 1.03 + 2 = 9.21 and 26 x 3.09 + 2 = 82.34, which sum
	// to 91.55000000000001.
	kept, skipped, scale := orderplan.ScaleBuys([]event.OrderPlannedPayload{buy("AAA", 14, 1.03), buy("BBB", 52, 3.09)}, 91.55, 2)
	sameLegs(t, "one share trimmed", kept, leg{"AAA", event.OrderSideBuy, 7}, leg{"BBB", event.OrderSideBuy, 25})
	if len(skipped) != 0 || scale >= 1 {
		t.Errorf("skipped %+v at scale %v", skipped, scale)
	}
}

// TestABasketAtItsCashToTheCentIsScaledWhenTheSumLandsAbove: 9.21 and 82.34
// are 91.55 to the cent but sum to 91.55000000000001, so the unscaled basket
// does not fit. It is scaled by a hair under 1, and rounding down takes a
// share from each buy, not only the last (ADR 0026, point 2, "Scaling").
func TestABasketAtItsCashToTheCentIsScaledWhenTheSumLandsAbove(t *testing.T) {
	kept, skipped, scale := orderplan.ScaleBuys([]event.OrderPlannedPayload{buy("AAA", 7, 1.03), buy("BBB", 26, 3.09)}, 91.55, 2)
	sameLegs(t, "a share from each", kept, leg{"AAA", event.OrderSideBuy, 6}, leg{"BBB", event.OrderSideBuy, 25})
	if len(skipped) != 0 || !(scale < 1) {
		t.Errorf("skipped %+v at scale %v", skipped, scale)
	}
}

// TestATrimThatLeavesNoShareIsSkipped: the last buy's only share is dropped,
// with its fee, so the buy is recorded as skipped with no share rather than
// dropped silently.
func TestATrimThatLeavesNoShareIsSkipped(t *testing.T) {
	// Scaled by 0.5: 2 x 31.59 + 2 = 65.18 and 1 x 56.49 + 2 = 58.49, which
	// sum to 123.67000000000002.
	kept, skipped, scale := orderplan.ScaleBuys([]event.OrderPlannedPayload{buy("AAA", 4, 31.59), buy("BBB", 2, 56.49)}, 123.67, 2)
	sameLegs(t, "the last buy trimmed away", kept, leg{"AAA", event.OrderSideBuy, 2})
	if len(skipped) != 1 || skipped[0].InstrumentID != "BBB" || skipped[0].Reason != event.OrderSkippedScaledBelowOneShare || skipped[0].Shares != 0 || skipped[0].Scale != scale {
		t.Errorf("skipped %+v at scale %v, want BBB with no share", skipped, scale)
	}
}

// TestNaNBudgetKeepsNoBuy: an unknown budget holds nothing, and each buy is
// recorded as skipped (fail closed).
func TestNaNBudgetKeepsNoBuy(t *testing.T) {
	kept, skipped, scale := orderplan.ScaleBuys([]event.OrderPlannedPayload{buy("AAA", 4, 10), buy("BBB", 2, 10)}, math.NaN(), 2)
	if len(kept) != 0 || len(skipped) != 2 || scale != 0 {
		t.Errorf("kept %v, skipped %+v at scale %v", legs(kept), skipped, scale)
	}
}
