package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestStoppedMarginReadingsPageOncePerEpisode: the reporter's firings over
// the joint account's journal, its margin readings as the IBKR adapter sends
// them. A healthy feed pages nothing; one that stops pages once, however
// many firings find it stopped; and a check that cannot run (here a year the
// NYSE calendar does not cover) says so (ADR 0026, point 6; ADR 0019,
// "Alerting").
func TestStoppedMarginReadingsPageOncePerEpisode(t *testing.T) {
	opened := time.Date(2024, time.January, 3, 14, 30, 0, 0, time.UTC)
	entries := haltedEntries(t)[:3]
	reading := func(minutes int) {
		at := opened.Add(time.Duration(minutes) * time.Minute)
		entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, uint64(len(entries)+1), event.MarginReadingEventType, event.MarginReadingSchemaVersion,
			"margin:"+at.Format(time.RFC3339), at, event.MarginReadingPayload{AccountID: "joint", AsOf: at, Currency: event.MarginReadingCurrency, NetLiquidation: 4000, ExcessLiquidity: 2400})})
	}
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	environment := env(map[string]string{"TI_NTFY_TOPIC": "topic", "TI_NTFY_SERVER": "https://ntfy.test"})
	fireAt := func(at time.Time) error {
		t.Helper()
		var buf bytes.Buffer
		if err := journal.Write(&buf, journal.NewHeader("h", "v", entries[0].Envelope.EventTime, entries[len(entries)-1].Envelope.EventTime), entries); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "joint.journal")
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"-journal", path, "-state", filepath.Join(dir, "state.json"), "-channel", "ntfy"}
		return run(args, environment, func() time.Time { return at }, &bytes.Buffer{}, &http.Client{Transport: r})
	}
	fire := func(at time.Time) {
		t.Helper()
		if err := fireAt(at); err != nil {
			t.Fatal(err)
		}
	}
	pages := func(title string, want int) {
		t.Helper()
		if got := count(r.to("ntfy.test"), title); got != want {
			t.Fatalf("%d pages of %q, want %d:\n%s", got, title, want, strings.Join(r.to("ntfy.test"), "\n"))
		}
	}
	const stale, unchecked = "no Excess Liquidity reading for 30 minutes", "cannot check for a stale Excess Liquidity reading"
	for minutes := 0; minutes <= 60; minutes += 5 {
		reading(minutes)
		fire(opened.Add(time.Duration(minutes) * time.Minute))
	}
	fire(opened.Add(89 * time.Minute))
	pages(stale, 0)
	fire(opened.Add(90 * time.Minute))
	fire(opened.Add(95 * time.Minute))
	pages(stale, 1)
	reading(100)
	fire(opened.Add(105 * time.Minute))
	pages(stale, 1)
	fire(opened.Add(130 * time.Minute))
	pages(stale, 2)
	pages(unchecked, 0)
	outside := time.Date(2040, time.January, 3, 15, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{outside, outside.Add(5 * time.Minute)} {
		// The firing itself fails too, its heartbeat check needing the same calendar.
		if err := fireAt(at); err == nil {
			t.Fatal("a firing outside the calendar: want an error")
		}
	}
	pages(unchecked, 1)
}
