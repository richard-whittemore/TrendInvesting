package report_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

func TestFlexTokenExpiryUsesNewYorkCalendarDays(t *testing.T) {
	// Still March 1 in New York. The warning window crosses the spring clock change.
	at := time.Date(2026, 3, 2, 4, 59, 0, 0, time.UTC)
	for _, tc := range []struct {
		date   string
		want   report.Severity
		repeat bool
	}{
		{"2026-04-01", "", false},
		{"2026-03-31", report.Routine, true},
		{"2026-03-09", report.Routine, true},
		{"2026-03-08", report.Urgent, false},
		{"2026-03-07", report.Urgent, false},
		{"2026-03-01", report.Urgent, false},
		{"2026-02-28", report.Urgent, false},
	} {
		t.Run(tc.date, func(t *testing.T) {
			a, ok := report.FlexTokenExpiryAlert("boost", tc.date, at)
			if ok != (tc.want != "") || a.Severity != tc.want || a.Repeat != tc.repeat {
				t.Fatalf("got %+v, %t", a, ok)
			}
			if tc.date == "2026-02-28" && !strings.Contains(a.Title, "expired") {
				t.Errorf("overdue token described as current: %q", a.Title)
			}
			if ok && (a.Class(true) != report.Operational || a.Class(false) != report.Operational ||
				!strings.Contains(a.Title, tc.date) || !strings.Contains(a.Body, "paper login") ||
				!strings.Contains(report.WhatToDoAbout(a), "paper login")) {
				t.Errorf("wrong route or renewal instructions: %+v", a)
			}
		})
	}
}

func TestFlexTokenExpirySettingWarnings(t *testing.T) {
	at := time.Date(2026, 3, 2, 15, 0, 0, 0, time.UTC)
	for _, raw := range []string{"", "2026-02-29", "2026-3-02", "2026-03-02x", "bad-input"} {
		a, ok := report.FlexTokenExpiryAlert("trad-ira", raw, at)
		if !ok || a.Severity != report.Routine || a.Repeat || a.AccountID != "trad-ira" ||
			!strings.Contains(a.Body, "YYYY-MM-DD") || raw != "" && strings.Contains(fmt.Sprint(a), raw) {
			t.Errorf("input %q should warn once without echoing it: %+v", raw, a)
		}
	}
}
