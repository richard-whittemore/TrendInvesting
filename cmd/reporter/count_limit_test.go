package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Every count a firing writes is one the next firing's decoder accepts
// (refusedCount): a count at the largest accepted value stays there, so a
// due page is still sent and the state never turns refused under it
// (alerts-and-dashboard.md, "The delivery rules"; ADR 0019, "Alerting": a
// page is never withheld).

func TestNextCountNeverWritesACountTheDecoderRefuses(t *testing.T) {
	for _, c := range []struct{ in, want int }{
		{0, 1},
		{math.MaxInt - 2, math.MaxInt - 1},
		{math.MaxInt - 1, math.MaxInt - 1},
		// The per-account decoder refuses these, but the host clock and
		// Gateway states are read without refusedCount, so a damaged count
		// can reach a writer there: below the cap it advances as it always
		// has, and at or above it the result is the cap.
		{-1, 0},
		{math.MinInt, math.MinInt + 1},
		{math.MaxInt, math.MaxInt - 1},
	} {
		if got := nextCount(c.in); got != c.want {
			t.Errorf("nextCount(%d) = %d, want %d", c.in, got, c.want)
		}
		if c.in >= 0 && refusedCount(nextCount(c.in)) {
			t.Errorf("nextCount(%d) = %d: an accepted count became a refused one", c.in, nextCount(c.in))
		}
	}
}

// setStateCount rewrites one repeat count in a state file and keeps every
// other field as it was, as a checked copy would.
func setStateCount(t *testing.T, path, key string, count int) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	repeats := map[string]int{}
	if r, ok := doc["repeats"]; ok {
		if err := json.Unmarshal(r, &repeats); err != nil {
			t.Fatal(err)
		}
	}
	repeats[key] = count
	if doc["repeats"], err = json.Marshal(repeats); err != nil {
		t.Fatal(err)
	}
	if raw, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// savedCount is the repeat count under key, read the way a firing reads it.
func savedCount(t *testing.T, path, key string) int {
	t.Helper()
	_, _, repeats, _, err := loadState(path)
	if err != nil {
		t.Fatalf("the saved state is refused by the next firing: %v", err)
	}
	return repeats[key]
}

func TestARepeatAtTheLargestAcceptedCountIsSentAndLeavesTheStateReadable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "boost.reporter.json")
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", writeJournal(t, dir), "-state", path, "-channel", "ntfy"}
	fire := func(n int) error {
		at := t0.Add(time.Duration(n) * defaultRepeatInterval)
		return run(args, twoChannels(), func() time.Time { return at }, io.Discard, &http.Client{Transport: r})
	}
	for n := 0; n <= 1; n++ {
		if err := fire(n); err != nil {
			t.Fatalf("firing %d: %v", n, err)
		}
	}
	d, _ := deliveryFixture(t, path)
	key := ""
	for _, k := range d.Keys {
		if strings.HasPrefix(k, channelKey("ntfy", "engine-state:")) {
			key = k
		}
	}
	if key == "" {
		t.Fatal("the Halted alert's ntfy record is missing")
	}
	setStateCount(t, path, key, math.MaxInt-1)
	before := len(r.to("ntfy.private.test"))
	if err := fire(2); err != nil {
		t.Fatalf("the firing at the largest accepted count: %v", err)
	}
	if len(r.to("ntfy.private.test")) == before {
		t.Fatal("the due repeat was withheld")
	}
	if got := savedCount(t, path, key); got != math.MaxInt-1 {
		t.Fatalf("saved count %d, want it kept at %d", got, math.MaxInt-1)
	}
	before = len(r.to("ntfy.private.test"))
	if err := fire(3); err != nil {
		t.Fatalf("the next firing: %v", err)
	}
	if len(r.to("ntfy.private.test")) == before {
		t.Fatal("the next due repeat was withheld")
	}
}

func TestAUnitEpisodeAtTheLargestAcceptedRunCountIsRemindedAndLeavesTheRecordReadable(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	const unit = "ti-engine@boost.service"
	path := filepath.Join(dir, "unit-failures.json")
	base := t0.Add(time.Hour)
	key := runsKey(report.UnitFailedKey(unit, firstRun))
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), base, unit); err != nil {
		t.Fatal(err)
	}
	if err := notifyAt(t, r, dir, systemd, monitored(unit, secondRun), base.Add(10*time.Minute), unit); err != nil {
		t.Fatal(err)
	}
	setStateCount(t, path, key, math.MaxInt-1)
	before := count(r.to("ntfy.private.test"), "still failing since")
	if err := notifyAt(t, r, dir, systemd, monitored(unit, fmt.Sprintf("%032x", 3)), base.Add(61*time.Minute), unit); err != nil {
		t.Fatalf("the run at the largest accepted count: %v", err)
	}
	if count(r.to("ntfy.private.test"), "still failing since") == before {
		t.Fatal("the due reminder was withheld")
	}
	if got := savedCount(t, path, key); got != math.MaxInt-1 {
		t.Fatalf("saved run count %d, want it kept at %d", got, math.MaxInt-1)
	}
	if err := notifyAt(t, r, dir, systemd, monitored(unit, fmt.Sprintf("%032x", 4)), base.Add(70*time.Minute), unit); err != nil {
		t.Fatalf("the next run: %v", err)
	}
}

func TestATrackerReminderAtTheLargestAcceptedOrdinalLeavesTheRecordReadable(t *testing.T) {
	const unit = "ti-engine@boost.service"
	b, systemd, dir := newAsideBench(t), newStandInSystemd(t), t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
	fails := func(run string, minutes int) error {
		t.Helper()
		settings := b.settings(false)
		settings["MONITOR_UNIT"], settings["MONITOR_INVOCATION_ID"] = unit, run
		return notifyAt(t, b, dir, systemd, env(settings), at(minutes), unit, "-channel", "ntfy,github-issues")
	}
	if err := fails(firstRun, 0); err != nil {
		t.Fatal(err)
	}
	if err := fails(secondRun, 65); err != nil {
		t.Fatal(err)
	}
	key := remindedKey(issuesChannel, report.UnitFailedKey(unit, firstRun))
	if got := savedCount(t, path, key); got != 1 {
		t.Fatalf("the first reminder's ordinal is %d, want 1", got)
	}
	setStateCount(t, path, key, math.MaxInt-1)
	ntfy := func() int { return count(b.relay.to("ntfy.private.test"), "still failing since") }
	before := ntfy()
	if err := fails(fmt.Sprintf("%032x", 3), 130); err != nil {
		t.Fatalf("the run at the largest accepted ordinal: %v", err)
	}
	if ntfy() == before {
		t.Fatal("the due reminder was withheld")
	}
	if got := savedCount(t, path, key); got != math.MaxInt-1 {
		t.Fatalf("saved ordinal %d, want it kept at %d", got, math.MaxInt-1)
	}
	if err := fails(fmt.Sprintf("%032x", 4), 195); err != nil {
		t.Fatalf("the next run: %v", err)
	}
}
