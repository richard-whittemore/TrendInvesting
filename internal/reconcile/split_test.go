package reconcile_test

import (
	"math"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// TestSplitShares pins the one split conversion the reconciliation and
// journal-query both use (ADR 0019, "Explained means"; ADR 0026 D7-F). The
// refusals are pinned word for word because the reconciliation records them
// in the journal as its reasons, and a replay must reproduce them.
func TestSplitShares(t *testing.T) {
	const ticks = 10000
	cases := map[string]struct {
		held, newShares, oldShares, scale int64
		want                              int64
		wantErr                           string
	}{
		"forward":                        {held: 11, newShares: 2, oldShares: 1, want: 22},
		"fraction truncated":             {held: 11, newShares: 3, oldShares: 2, want: 16},
		"reverse below one share":        {held: 9, newShares: 1, oldShares: 10, want: 0},
		"short truncated toward zero":    {held: -11, newShares: 3, oldShares: 2, want: -16},
		"nothing held":                   {held: 0, newShares: 3, oldShares: 2, want: 0},
		"exact at the fractional scale":  {held: 123456, newShares: 3, oldShares: 2, scale: ticks, want: 185184},
		"product past int64, result not": {held: math.MaxInt64 - 1, newShares: 3, oldShares: 6, want: (math.MaxInt64 - 1) / 2},
		"largest count":                  {held: math.MaxInt64, newShares: 5, oldShares: 5, want: math.MaxInt64},
		"smallest count":                 {held: math.MinInt64, newShares: 5, oldShares: 5, want: math.MinInt64},
		"sub-tick remainder": {held: 123456, newShares: 1, oldShares: 10, scale: ticks,
			wantErr: "split produces more than four decimal places; no fractional tick may be discarded"},
		"past int64": {held: math.MaxInt64, newShares: 2, oldShares: 1,
			wantErr: "9223372036854775807 shares split 2 for 1 is more shares than a book can count"},
		"below int64": {held: math.MinInt64, newShares: 2, oldShares: 1,
			wantErr: "-9223372036854775808 shares split 2 for 1 is more shares than a book can count"},
		"no old shares":       {held: 11, newShares: 2, oldShares: 0, wantErr: "a split of 2 new for 0 old shares is no split"},
		"no new shares":       {held: 11, newShares: 0, oldShares: 1, wantErr: "a split of 0 new for 1 old shares is no split"},
		"negative old shares": {held: 11, newShares: 2, oldShares: -1, wantErr: "a split of 2 new for -1 old shares is no split"},
		"negative new shares": {held: 11, newShares: -2, oldShares: 1, wantErr: "a split of -2 new for 1 old shares is no split"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := reconcile.SplitShares(tc.held, tc.newShares, tc.oldShares, tc.scale)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr || got != 0 {
					t.Fatalf("got %d, %v; want 0 and %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}
