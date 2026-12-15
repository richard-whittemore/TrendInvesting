package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The reporter pages from the adapter's incomplete-read episode record
// under its own once-per-key de-dup (ADR 0019, "Alerting"; ADR 0025,
// amended 2026-12-14; docs/manual/ibkr-adapter.md). Records are synthetic.

func writeEpisode(t *testing.T, path string, started time.Time, deliveries string) {
	t.Helper()
	raw := `{"attempts": 4, "deliveries_waiting": [` + deliveries + `], "last_read": "` + started.Add(21*time.Minute).Format(time.RFC3339) +
		`", "order_due": "", "reason": "IBKR's account could not be read in full (positions unread)", "start_known": true, "started": "` +
		started.Format(time.RFC3339) + `", "version": 1}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func episodeRun(t *testing.T, r *relay, dir, record string, at time.Time) error {
	t.Helper()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-account", "boost", "-incomplete-read", record}
	environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test", "TI_HEARTBEAT": "off"})
	return run(args, environment, func() time.Time { return at }, &bytes.Buffer{}, &http.Client{Transport: r})
}

func countContaining(sent []string, s string) int {
	n := 0
	for _, m := range sent {
		if strings.Contains(m, s) {
			n++
		}
	}
	return n
}

func TestTheReporterPagesAnIncompleteReadOnceAtSixtyMinutesAndAgainOnlyForANewEpisode(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	record := filepath.Join(dir, "pending.json.incomplete-read")
	started := t0.Add(30 * time.Minute)
	writeEpisode(t, record, started, "")
	const title = "waiting for a complete IBKR reading since"
	if err := episodeRun(t, r, dir, record, started.Add(59*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(r.to("ntfy.test"), title); n != 0 {
		t.Fatalf("paged before 60 minutes (%d)", n)
	}
	if err := episodeRun(t, r, dir, record, started.Add(60*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(r.to("ntfy.test"), title); n != 1 {
		t.Fatalf("want one page at 60 minutes, got %d: %v", n, r.to("ntfy.test"))
	}
	if err := episodeRun(t, r, dir, record, started.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(r.to("ntfy.test"), title); n != 1 {
		t.Fatalf("the same episode paged again: %d", n)
	}
	// The read completes: the adapter removes the record, and the reporter
	// forgets the episode's marks.
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := episodeRun(t, r, dir, record, started.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	state, err := os.ReadFile(filepath.Join(dir, "s.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(state), "incomplete-read:boost:") {
		t.Errorf("an ended episode's marks are kept: %s", state)
	}
	next := started.Add(5 * time.Hour)
	writeEpisode(t, record, next, "")
	if err := episodeRun(t, r, dir, record, next.Add(61*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(r.to("ntfy.test"), title); n != 2 {
		t.Fatalf("a new episode must page once of its own, got %d pages", n)
	}
}

func TestTheReporterPagesAWaitingDeliveryAtOnceAndOnce(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	record := filepath.Join(dir, "pending.json.incomplete-read")
	started := t0.Add(30 * time.Minute)
	writeEpisode(t, record, started, `"in-7"`)
	for _, at := range []time.Time{started.Add(time.Minute), started.Add(10 * time.Minute)} {
		if err := episodeRun(t, r, dir, record, at); err != nil {
			t.Fatal(err)
		}
	}
	if n := countContaining(r.to("ntfy.test"), "delivery in-7 waits for a complete IBKR reading"); n != 1 {
		t.Fatalf("want one page for the waiting delivery, got %d: %v", n, r.to("ntfy.test"))
	}
}

func TestAMissingRecordIsNoEpisodeAndAnUnreadableOneIsSaidOnce(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	record := filepath.Join(dir, "pending.json.incomplete-read")
	if err := episodeRun(t, r, dir, record, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	const notice = "cannot read the adapter's incomplete-read record"
	if n := countContaining(r.to("ntfy.test"), notice); n != 0 {
		t.Fatalf("a missing record is no episode, yet the reporter said %d notices", n)
	}
	if err := os.WriteFile(record, []byte(`{"version": 1`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{t0.Add(2 * time.Hour), t0.Add(3 * time.Hour)} {
		if err := episodeRun(t, r, dir, record, at); err != nil {
			t.Fatal(err)
		}
	}
	if n := countContaining(r.to("ntfy.test"), notice); n != 1 {
		t.Fatalf("want the unreadable record said once, got %d: %v", n, r.to("ntfy.test"))
	}
	// Readable again clears the notice, so a later fault is said again.
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := episodeRun(t, r, dir, record, t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := episodeRun(t, r, dir, record, t0.Add(5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(r.to("ntfy.test"), notice); n != 2 {
		t.Fatalf("a new fault after a clean read must be said again, got %d", n)
	}
}
