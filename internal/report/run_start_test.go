package report_test

import (
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A session closing before the run's declared start only warms the
// indicators (docs/manual/alerts-and-dashboard.md, "Which days get a summary"): the
// start is the configuration input's own time, so the log alone says it.
func TestOnlySessionsAtOrAfterTheRunsStartAreSummarised(t *testing.T) {
	s := newStream(t)
	if start, ok := report.RunStart(s.out); !ok || !start.Equal(day(0).Add(-time.Hour)) {
		t.Fatalf("RunStart = %v %v, want the configuration's time", start, ok)
	}
	s.out[0].EventTime = day(2) // the run starts with the third session
	s.sessionClosed(0)
	s.sessionClosed(1)
	if got, ok := report.TradingSessionDate(s.out); ok {
		t.Fatalf("warm-up sessions closed before the start, yet %q is summarised", got)
	}
	s.sessionClosed(2)
	if got, ok := report.TradingSessionDate(s.out); !ok || got != "2024-01-04" {
		t.Fatalf("a session closing at the start is the first trading day: %q %v", got, ok)
	}
	s.sessionClosed(3)
	if got, _ := report.TradingSessionDate(s.out); got != "2024-01-05" {
		t.Fatalf("got %q, want the latest closed session", got)
	}
}

// A log naming no start (no configuration read) keeps every closed session.
func TestALogWithNoConfigurationSummarisesEveryClosedSession(t *testing.T) {
	s := newStream(t)
	s.sessionClosed(0)
	s.out = s.out[1:]
	if got, ok := report.TradingSessionDate(s.out); !ok || got != "2024-01-02" {
		t.Fatalf("got %q %v", got, ok)
	}
}
