package reconcile

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

// TestDatedByDayAlone: the Flex reader stamps a posting IBKR dates by day
// alone at 00:00 New York (ADR 0019, amended 2026-12-04, "A cost dated by day
// alone"), in whatever zone the time is written.
func TestDatedByDayAlone(t *testing.T) {
	ny := func(month time.Month, day, hour, minute, second, nano int) time.Time {
		return time.Date(2026, month, day, hour, minute, second, nano, nysecalendar.NewYork)
	}
	for _, tt := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{"winter midnight", ny(time.January, 5, 0, 0, 0, 0), true},
		{"winter midnight in UTC", time.Date(2026, time.January, 5, 5, 0, 0, 0, time.UTC), true},
		{"summer midnight in UTC", time.Date(2026, time.July, 6, 4, 0, 0, 0, time.UTC), true},
		{"the day the clocks go forward", ny(time.March, 8, 0, 0, 0, 0), true},
		{"the day the clocks go back", ny(time.November, 1, 0, 0, 0, 0), true},
		{"UTC midnight", time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC), false},
		{"an hour on", ny(time.January, 5, 1, 0, 0, 0), false},
		{"a minute on", ny(time.January, 5, 0, 1, 0, 0), false},
		{"a second on", ny(time.January, 5, 0, 0, 1, 0), false},
		{"within the first second", ny(time.January, 5, 0, 0, 0, 1), false},
	} {
		if got := datedByDayAlone(tt.at); got != tt.want {
			t.Errorf("%s: datedByDayAlone(%v) = %v, want %v", tt.name, tt.at, got, tt.want)
		}
	}
}

// TestAWithdrawalWithinTheFirstSecondRunsAtTheEndOfItsDay: the overdrawn test
// reads times to the second, and a cost's window does not.
func TestAWithdrawalWithinTheFirstSecondRunsAtTheEndOfItsDay(t *testing.T) {
	midnight := time.Date(2026, time.January, 5, 0, 0, 0, 0, nysecalendar.NewYork)
	within := midnight.Add(time.Millisecond)
	if got, want := overdrawnAt(Change{Kind: ChangeCashMovement, Cash: -1, At: within}), midnight.AddDate(0, 0, 1); !got.Equal(want) {
		t.Errorf("the withdrawal runs at %v, want %v", got, want)
	}
	from := midnight.Add(16 * time.Hour)
	if got := countedFrom(Change{Kind: ChangeCost, At: within}, from); !got.Equal(from) {
		t.Errorf("the cost counts from %v, want %v", got, from)
	}
	if got := countedFrom(Change{Kind: ChangeCost, At: midnight}, from); !got.Equal(midnight) {
		t.Errorf("the cost dated by day alone counts from %v, want %v", got, midnight)
	}
}
