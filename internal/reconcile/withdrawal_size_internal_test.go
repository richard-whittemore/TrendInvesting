package reconcile

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

// TestAnOverdrawnWithdrawalIsNamedByItsSize: the overdrawn text names a
// withdrawal by the size of the cash it takes, never a negative amount, even
// at math.MinInt64, whose negation overflows back to itself
// (docs/manual/reconciliation.md, the "withdrawal ... which IBKR refuses"
// row). Every other withdrawal prints as before, byte for byte, since the
// text is journalled in the result's Detail (ADR 0016).
func TestAnOverdrawnWithdrawalIsNamedByItsSize(t *testing.T) {
	at := time.Date(2026, time.December, 1, 12, 0, 0, 0, nysecalendar.NewYork)
	for _, c := range []struct {
		cash int64
		want string
	}{
		{-1, "withdrawal w1 of 0.01 is more than the cash on hand before it, 0.00, which IBKR refuses"},
		{-123456, "withdrawal w1 of 1234.56 is more than the cash on hand before it, 0.00, which IBKR refuses"},
		{math.MinInt64 + 1, "withdrawal w1 of 92233720368547758.07 is more than the cash on hand before it, 0.00, which IBKR refuses"},
		{math.MinInt64, "withdrawal w1 of 92233720368547758.08 is more than the cash on hand before it, 0.00, which IBKR refuses"},
	} {
		got := overdrawnIn(0, []Change{{ID: "w1", Kind: ChangeCashMovement, At: at, Cash: c.cash}})
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("withdrawal of %d cents: overdrawn %q, want [%q]", c.cash, got, c.want)
		}
		if len(got) == 1 && strings.Contains(got[0], "of -") {
			t.Errorf("withdrawal of %d cents is named as a negative amount: %q", c.cash, got[0])
		}
	}
}
