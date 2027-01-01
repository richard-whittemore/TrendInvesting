package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Each firing reloads the same failed run. A lost start must never restart
// the delay, but an already saved start still governs the page
// (alerts-and-dashboard.md, "Paging invariant" and "Maintenance windows").
func TestUnitFailureEscalationStart(t *testing.T) {
	const delay = 30 * time.Minute
	quiet, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["Sat"],"start":"11:00","end":"14:00","zone":"America/New_York"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	journal := newStandInSystemd(t).journalctl()
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	for _, tc := range []struct {
		name     string
		policy   pagingPolicy
		window   func() time.Time
		wantNtfy int
		wantPush int
	}{
		{"unsaved", pagingPolicy{after: delay}, nil, 1, 1},
		{"quiet", pagingPolicy{after: delay, schedule: quiet}, nil, 1, 0},
		{"session", pagingPolicy{session: true}, nil, 1, 0},
		{"held", pagingPolicy{after: delay}, func() time.Time { return lockSaturday.Add(time.Hour) }, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "unit-failures.json")
			writeErr := errors.New("disk full")
			failStateWrites(t, writeErr)
			for _, elapsed := range []time.Duration{0, delay + time.Minute} {
				at := lockSaturday.Add(elapsed)
				ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
				soft, hard := unitStep(path, []string{lockUnit}, nil, samples, at, journal, nil,
					[]sender{ntfy, phone}, nil, at, nil, false, time.Hour, tc.window, nil, nil, &tc.policy)
				if soft != nil || !errors.Is(hard, writeErr) {
					t.Fatalf("unit step: soft %v, hard %v, want the failed save", soft, hard)
				}
				if len(ntfy.alerts) != tc.wantNtfy || len(phone.alerts) != tc.wantPush {
					t.Errorf("at +%v: ntfy=%d Pushover=%d, want %d and %d", elapsed, len(ntfy.alerts), len(phone.alerts), tc.wantNtfy, tc.wantPush)
				}
			}
		})
	}

	t.Run("saved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "unit-failures.json")
		ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
		policy := &pagingPolicy{after: delay}
		page := func(at time.Time) error {
			return withUnitState(path, at, func(u *unitState) error {
				return pageRun(u, lockUnit, firstRun, journal, nil, []sender{ntfy, phone}, at, time.Hour, policy)
			})
		}
		if err := page(lockSaturday); err != nil {
			t.Fatal(err)
		}
		writeErr := errors.New("disk full")
		failStateWrites(t, writeErr)
		if err := page(lockSaturday.Add(delay - time.Second)); !errors.Is(err, writeErr) {
			t.Fatal(err)
		}
		if len(ntfy.alerts) != 1 || len(phone.alerts) != 0 {
			t.Errorf("before the deadline: ntfy=%d Pushover=%d, want 1 and 0", len(ntfy.alerts), len(phone.alerts))
		}
		if err := page(lockSaturday.Add(delay)); !errors.Is(err, writeErr) || len(phone.alerts) != 1 {
			t.Errorf("at the deadline: err=%v Pushover=%d, want the failed save and one page", err, len(phone.alerts))
		}
	})
}
