package main

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// When a hold ends early, the first check without it starts the escalation
// delay (docs/manual/alerts-and-dashboard.md, "Paging invariant").
func TestPagingEarlyHoldEndStartsEscalationDelay(t *testing.T) {
	const delay = 30 * time.Minute
	for _, tc := range []struct {
		name     string
		start    time.Time
		schedule report.IBKRSchedule
		held     report.Alert
	}{
		{
			name:     "removed window",
			start:    time.Date(2026, 10, 31, 19, 0, 0, 0, newYork),
			schedule: scheduledWindow(t),
			held:     report.GatewayLoggedOutAlert("synthetic", time.Time{}, time.Time{}, "refused"),
		},
		{
			name:  "superseded reset wait",
			start: time.Date(2026, 10, 31, 0, 0, 0, 0, newYork),
			held:  report.GatewayResetWaitAlert("synthetic", time.Time{}, "refused"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := &pagingPolicy{after: delay, schedule: tc.schedule}
			senders := []sender{&policyRecorder{channel: "pushover"}}
			sent := map[string]time.Time{}
			check := func(at time.Time, alert report.Alert, wantPushover bool) {
				t.Helper()
				allowed, _, _, _, err := policy.route(senders, alert, sent, at, time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				if got := len(allowed) > 0; got != wantPushover {
					t.Errorf("at %s: Pushover allowed = %t, want %t", at, got, wantPushover)
				}
			}

			check(tc.start, tc.held, false)
			key := channelKey("escalation", tc.held.Key)
			if want := tc.start.Add(time.Hour); !sent[key].Equal(want) {
				t.Fatalf("saved hold end = %s, want %s", sent[key], want)
			}

			policy.schedule = report.IBKRSchedule{}
			first := tc.start.Add(10 * time.Minute)
			logout := report.GatewayLoggedOutAlert("synthetic", tc.start, first, "still refused")
			check(first, logout, false)
			check(first.Add(delay-time.Second), logout, false)
			check(first.Add(delay), logout, true)
		})
	}
}
