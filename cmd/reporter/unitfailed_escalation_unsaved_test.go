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

	t.Run("unsaved hook observation", func(t *testing.T) {
		dir := t.TempDir()
		settings := map[string]string{
			"TI_ESCALATE_AFTER":        delay.String(),
			"TI_REPORTER_CONFIG":       filepath.Join(dir, "reporter.env"),
			"TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "schedule.json"),
			"MONITOR_UNIT":             lockUnit,
			"MONITOR_INVOCATION_ID":    firstRun,
		}
		r := &relay{sent: map[string][]string{}}
		writeErr := errors.New("disk full")
		failStateWrites(t, writeErr)
		err := notifyAt(t, r, dir, newStandInSystemd(t), withSettings(settings, withPushover), lockSaturday, lockUnit,
			"-channel", "pushover", "-maintenance", filepath.Join(dir, "maintenance.json"))
		if got := len(r.to("api.pushover.net")); !errors.Is(err, writeErr) || got != 1 {
			t.Errorf("hook: err=%v Pushover=%d, want the failed save and one page", err, got)
		}
	})

	newPage := func(t *testing.T, policy *pagingPolicy, senders ...sender) func(time.Time) error {
		path := filepath.Join(t.TempDir(), "unit-failures.json")
		return func(at time.Time) error {
			return withUnitState(path, at, func(u *unitState) error {
				return pageRun(u, lockUnit, firstRun, journal, nil, senders, at, time.Hour, policy)
			})
		}
	}

	t.Run("removed window", func(t *testing.T) {
		phone := &policyRecorder{channel: "pushover"}
		policy := &pagingPolicy{after: delay, schedule: quiet}
		page := newPage(t, policy, phone)
		if err := page(lockSaturday); err != nil || len(phone.alerts) != 0 {
			t.Fatalf("inside window: err=%v Pushover=%d, want no error or page", err, len(phone.alerts))
		}
		// Both firings reload the old 14:00 end. Neither can save the
		// earlier start determined when the window disappeared.
		policy.schedule = report.IBKRSchedule{}
		writeErr := errors.New("disk full")
		failStateWrites(t, writeErr)
		removed := lockSaturday.Add(time.Minute)
		for _, elapsed := range []time.Duration{0, delay + time.Minute} {
			phone.alerts = nil
			if err := page(removed.Add(elapsed)); !errors.Is(err, writeErr) || len(phone.alerts) != 1 {
				t.Errorf("at +%v after removal: err=%v Pushover=%d, want the failed save and one page", elapsed, err, len(phone.alerts))
			}
		}
	})

	t.Run("saved observation", func(t *testing.T) {
		phone := &failingOnce{policyRecorder: policyRecorder{channel: "pushover"}}
		page := newPage(t, &pagingPolicy{after: delay}, phone)
		// The capital-safety route saves only the observation. After
		// 16:00 the retry can still count from that observation.
		start := tuesday(15, 59)
		if err := page(start); err == nil || !phone.failed {
			t.Fatalf("near session: err=%v, want a failed Pushover attempt", err)
		}
		writeErr := errors.New("disk full")
		failStateWrites(t, writeErr)
		if err := page(start.Add(delay - time.Second)); !errors.Is(err, writeErr) || len(phone.alerts) != 0 {
			t.Errorf("before the deadline: err=%v Pushover=%d, want the failed save and no page", err, len(phone.alerts))
		}
		phone.alerts = nil
		if err := page(start.Add(delay)); !errors.Is(err, writeErr) || len(phone.alerts) != 1 {
			t.Errorf("at the deadline: err=%v Pushover=%d, want the failed save and one page", err, len(phone.alerts))
		}
	})

	t.Run("backward clock step", func(t *testing.T) {
		phone := &failingOnce{policyRecorder: policyRecorder{channel: "pushover"}}
		policy := &pagingPolicy{after: delay, near: true}
		page := newPage(t, policy, phone)
		// A near firing saves only the observation and its Pushover
		// attempt fails; the clock then reads an hour earlier.
		start := tuesday(5, 31)
		if err := page(start); err == nil || !phone.failed {
			t.Fatalf("near firing: err=%v, want a failed Pushover attempt", err)
		}
		policy.near = false
		writeErr := errors.New("disk full")
		failStateWrites(t, writeErr)
		for _, elapsed := range []time.Duration{0, delay + time.Minute} {
			phone.alerts = nil
			at := start.Add(-time.Hour).Add(elapsed)
			if err := page(at); !errors.Is(err, writeErr) || len(phone.alerts) != 1 {
				t.Errorf("at %v: err=%v Pushover=%d, want the failed save and one page", at, err, len(phone.alerts))
			}
		}
	})

	// A missed window advances the saved start to its scheduled end
	// on every reload (alerts-and-dashboard.md, "Paging invariant").
	for _, tc := range []struct {
		name     string
		schedule report.IBKRSchedule
		start    time.Time
		due      time.Time
	}{
		{"saved", report.IBKRSchedule{}, lockSaturday, lockSaturday.Add(delay)},
		{"closed window", quiet, lockSaturday.Add(-2 * time.Hour), quiet.WindowEnd(lockSaturday).Add(delay)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
			page := newPage(t, &pagingPolicy{after: delay, schedule: tc.schedule}, ntfy, phone)
			if err := page(tc.start); err != nil {
				t.Fatal(err)
			}
			writeErr := errors.New("disk full")
			failStateWrites(t, writeErr)
			if err := page(tc.due.Add(-time.Second)); !errors.Is(err, writeErr) {
				t.Fatal(err)
			}
			if len(ntfy.alerts) != 1 || len(phone.alerts) != 0 {
				t.Errorf("before the deadline: ntfy=%d Pushover=%d, want 1 and 0", len(ntfy.alerts), len(phone.alerts))
			}
			if err := page(tc.due); !errors.Is(err, writeErr) || len(phone.alerts) != 1 {
				t.Errorf("at the deadline: err=%v Pushover=%d, want the failed save and one page", err, len(phone.alerts))
			}
		})
	}
}
