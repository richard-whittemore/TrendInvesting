package risklimit

import (
	"math"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A cash decrease is printed as its size, never negated first: negating
// math.MinInt64 overflows back to itself, so the "decrease" would read as a
// negative amount (docs/manual/reconciliation.md, "A deposit or withdrawal
// you make").
func TestADecreaseIsPrintedAsItsSizeAtEveryResidual(t *testing.T) {
	for _, c := range []struct {
		residual int64
		want     string
	}{
		{-1, "0.01"},
		{-50000, "500.00"},
		{-123456, "1234.56"},
		{math.MinInt64 + 1, "92233720368547758.07"},
		{math.MinInt64, "92233720368547758.08"},
	} {
		if got := formatDecrease(c.residual); got != c.want {
			t.Errorf("formatDecrease(%d) = %q, want %q", c.residual, got, c.want)
		}
		if c.residual != math.MinInt64 {
			if got, old := formatDecrease(c.residual), event.FormatCents(-c.residual); got != old {
				t.Errorf("formatDecrease(%d) = %q, but every other residual prints as before, %q", c.residual, got, old)
			}
		}
	}
}
