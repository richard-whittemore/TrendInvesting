package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// writeWarmUpJournal is the run's journal with a configuration at start and
// one session closed at each of closes, in order.
func writeWarmUpJournal(t *testing.T, dir string, start time.Time, closes ...time.Time) string {
	t.Helper()
	entries := haltedEntries(t)[:1]
	entries[0].Envelope.EventTime, entries[0].Envelope.RecordedAt = start, start
	for i, at := range closes {
		closed := event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}}
		entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, uint64(2+i), event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session"+at.Format("20060102"), at, closed)})
	}
	var buf bytes.Buffer
	from, to := closes[0], start
	if closes[len(closes)-1].After(to) {
		to = closes[len(closes)-1]
	}
	if err := journal.Write(&buf, journal.NewHeader("h", "v", from, to), entries); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "joint.journal")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNoSummaryIsSentForWarmUpSessionsBeforeTheRunsStart(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	start := t0.AddDate(0, 0, 2)
	path := writeWarmUpJournal(t, dir, start, t0, t0.AddDate(0, 0, 1))
	args := []string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy", "-summary"}
	now := func() time.Time { return start.Add(time.Hour) }
	var out bytes.Buffer
	if err := run(args, fakeEnv, now, &out, fakeClient); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "daily summary") {
		t.Fatalf("a warm-up session was summarised:\n%s", out.String())
	}
}

func TestTheFirstSessionAtTheRunsStartSendsItsSummaryOnce(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	start := t0.AddDate(0, 0, 2)
	path := writeWarmUpJournal(t, dir, start, t0, t0.AddDate(0, 0, 1), start)
	args := []string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy", "-summary"}
	now := func() time.Time { return start.Add(time.Hour) }
	var first, second bytes.Buffer
	if err := run(args, fakeEnv, now, &first, fakeClient); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(first.String(), "daily summary, "+start.Format("2006-01-02")); n != 1 {
		t.Fatalf("summaries for the start day: %d\n%s", n, first.String())
	}
	if err := run(args, fakeEnv, now, &second, fakeClient); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(second.String(), "daily summary") {
		t.Fatalf("summary repeated:\n%s", second.String())
	}
}
