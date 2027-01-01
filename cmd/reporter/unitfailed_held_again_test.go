package main

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A firing that sampled the opener failed can hold it again after another
// failure joined its episode. A healthy sample between the hold and that
// later failure covers only the opener (alerts-and-dashboard.md,
// "Maintenance windows"; ADR 0019, "Alerting").
func TestHoldingTheOpenerAgainDoesNotHandleANewerFailure(t *testing.T) {
	b := newUnsavedBench(t, false)
	journal := newStandInSystemd(t).journalctl()
	start := tuesday(20, 0)
	var notes []string
	note := func(line string) { notes = append(notes, line) }
	step := func(sample unitSample, sampled, at time.Time, window func() time.Time) {
		t.Helper()
		soft, hard := unitStep(b.u.path, []string{unsavedUnit}, nil, map[string]unitSample{unsavedUnit: sample},
			sampled, journal, nil, b.senders, nil, at, nil, sessionNear(at), time.Hour, window, nil, note, nil)
		if err := errors.Join(soft, hard); err != nil {
			t.Fatal(err)
		}
	}
	opener := unitSample{failed: true, invocation: firstRun}
	later := unitSample{failed: true, invocation: secondRun}
	step(opener, start, start, nil)
	// The later failure wins the lock. The delayed firing stamps its
	// hold with the time it started waiting, before the healthy sample.
	step(later, start.Add(7*time.Second), start.Add(7*time.Second), nil)
	step(opener, start.Add(time.Second), start.Add(5*time.Second), func() time.Time { return start.Add(10 * time.Second) })
	step(unitSample{state: "active"}, start.Add(6*time.Second), start.Add(11*time.Second), nil)
	_, sent, _, _, err := loadUnitRecord(b.u.path)
	if err != nil {
		t.Fatal(err)
	}
	if sent[handledKey(unsavedUnit, firstRun)].IsZero() {
		t.Fatal("the held opener was not handled")
	}
	if !sent[handledKey(unsavedUnit, secondRun)].IsZero() {
		t.Error("the held opener marked a failure newer than the healthy sample handled")
	}
	due := start.Add(unitReminderInterval)
	step(later, due, due, nil)
	if n := count(b.r.to(ntfyHost), unsavedUnit+" still failing"); n != 1 {
		t.Errorf("the newer failure got %d reminders, want 1", n)
	}
}

// A failed save must fail even a resolve-only check. Once the channels
// have closed the first incident, a distinct failure must page immediately
// on a fresh read of the record (ADR 0019, "Alerting").
func TestARecoverySaveFailureThenADistinctFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		file int
	}{
		{"first file flush", 1},
		{"directory flush", 0},
		{"file flush after close", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			systemd := newStandInSystemd(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "unit-failures.json")
			start := tuesday(20, 0)
			fail := func(run string, at time.Time) {
				t.Helper()
				sample := unitSample{state: "failed", failed: true, invocation: run}
				soft, hard := dataStep(t, r, path, systemd, at, currentIs(sample))
				if err := errors.Join(soft, hard); err != nil {
					t.Fatal(err)
				}
			}
			fail(firstRun, start)
			if pagesFor(r, ntfyHost, dataJob) != 1 || pagesFor(r, pdHost, dataJob) != 1 {
				t.Fatal("the first failure did not reach both channels")
			}

			fault := errors.New("recovery flush failed")
			flushes := failingFlushes{dir: dir, files: tc.file != 0, only: tc.file, dirs: tc.file == 0}
			flushes.install(t, fault)
			soft, hard := dataStep(t, r, path, systemd, start.Add(time.Minute), currentIs(unitSample{state: "inactive"}))
			flushes.files, flushes.dirs = false, false
			if soft != nil || !errors.Is(hard, fault) {
				t.Fatalf("soft = %v, hard = %v, want the save failure as a hard error", soft, hard)
			}
			if tc.file != 2 && count(pdEvents(r), "resolve ") != 0 {
				t.Error("the incident was closed before recovery was saved")
			}
			fail(secondRun, start.Add(2*time.Minute))
			if n := pagesFor(r, ntfyHost, dataJob); n != 2 {
				t.Errorf("ntfy page count across two distinct failures = %d, want 2", n)
			}
			if count(pdEvents(r), "trigger "+report.UnitFailedKey(dataJob, secondRun)) != 1 {
				t.Errorf("want one fresh incident for the distinct failure, got %v", pdEvents(r))
			}
			if count(pdEvents(r), "resolve "+report.UnitFailedKey(dataJob, firstRun)) == 0 {
				t.Error("the old incident was never closed")
			}
		})
	}
}

// With the disk still full, keep the old incident open, send the next
// unit's page with the warning and fail the firing (ADR 0019, "Alerting";
// alerts-and-dashboard.md, "Maintenance windows").
func TestAnUnsavedRecoveryDoesNotCloseOrWithholdAnotherPage(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	start := tuesday(20, 0)
	if err := notifyAt(t, r, dir, systemd, monitored(unsavedUnit, firstRun), start, unsavedUnit); err != nil {
		t.Fatal(err)
	}
	senders, aside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	fault := errors.New("disk full")
	flushes := failingFlushes{dir: dir, files: true}
	flushes.install(t, fault)
	at := start.Add(time.Minute)
	soft, hard := unitStep(path, []string{unsavedUnit}, []string{dataJob}, map[string]unitSample{unsavedUnit: {state: "active"}},
		at, systemd.journalctl(), nil, senders, aside, at, nil, sessionNear(at), time.Hour, nil,
		currentIs(unitSample{failed: true, invocation: secondRun}), nil, nil)
	if soft != nil || !errors.Is(hard, fault) {
		t.Fatalf("soft = %v, hard = %v, want the save failure as a hard error", soft, hard)
	}
	if count(pdEvents(r), "resolve ") != 0 {
		t.Error("the reporter closed the incident without saving the recovery")
	}
	for _, host := range []string{ntfyHost, pdHost} {
		got := r.to(host)
		if len(got) != 2 || !strings.Contains(got[1], dataJob+" failed") || !strings.Contains(got[1], report.StateNotSavedTitle) {
			t.Errorf("%s: want a marked second page for the data job, got %v", host, got)
		}
	}
	flushes.files = false
	if err := firing(t, r, dir, systemd, at.Add(time.Minute), unsavedUnit); err != nil {
		t.Fatal(err)
	}
	if n := count(pdEvents(r), "resolve "+report.UnitFailedKey(unsavedUnit, firstRun)); n != 1 {
		t.Errorf("got %d closes, want one at the next healthy firing", n)
	}
}

// A later failure joined to the episode can be held by a delayed firing whose
// hold is stamped before the healthy sample. Its run record is newer than
// that sample, so the sample says nothing about it: it is not handled, the
// reporter's output does not call it recovered, and it is still reminded
// (alerts-and-dashboard.md, "Maintenance windows"; ADR 0019, "Alerting").
func TestAnOldHoldOfANewerFailureDoesNotHandleIt(t *testing.T) {
	b := newUnsavedBench(t, false)
	journal := newStandInSystemd(t).journalctl()
	start := tuesday(20, 0)
	var notes []string
	note := func(line string) { notes = append(notes, line) }
	step := func(sample unitSample, sampled, at time.Time, window func() time.Time) {
		t.Helper()
		soft, hard := unitStep(b.u.path, []string{unsavedUnit}, nil, map[string]unitSample{unsavedUnit: sample},
			sampled, journal, nil, b.senders, nil, at, nil, sessionNear(at), time.Hour, window, nil, note, nil)
		if err := errors.Join(soft, hard); err != nil {
			t.Fatal(err)
		}
	}
	later := unitSample{failed: true, invocation: secondRun}
	step(unitSample{failed: true, invocation: firstRun}, start, start, nil)
	step(later, start.Add(7*time.Second), start.Add(7*time.Second), nil)
	// The delayed firing holds the later run with a stamp before the sample.
	step(later, start.Add(time.Second), start.Add(5*time.Second), func() time.Time { return start.Add(10 * time.Second) })
	step(unitSample{state: "active"}, start.Add(6*time.Second), start.Add(11*time.Second), nil)
	_, sent, _, _, err := loadUnitRecord(b.u.path)
	if err != nil {
		t.Fatal(err)
	}
	if !sent[handledKey(unsavedUnit, secondRun)].IsZero() {
		t.Error("an old hold marked a failure newer than the healthy sample handled")
	}
	for _, line := range notes {
		if strings.Contains(line, "held during maintenance and recovered") {
			t.Errorf("a still-failing run was reported recovered: %q", line)
		}
	}
	due := start.Add(unitReminderInterval)
	step(later, due, due, nil)
	if n := count(b.r.to(ntfyHost), unsavedUnit+" still failing"); n != 1 {
		t.Errorf("the newer failure got %d reminders, want 1", n)
	}
}

// A hold of the episode's recorded later run keeps the episode open even
// when both runs were recorded before the healthy sample
// (alerts-and-dashboard.md, "Maintenance windows").
func TestHoldingALaterRunAfterAHealthySampleKeepsTheEpisodeOpen(t *testing.T) {
	b := newUnsavedBench(t, false)
	journal := newStandInSystemd(t).journalctl()
	start := tuesday(20, 0)
	step := func(sample unitSample, sampled, at time.Time, window func() time.Time) {
		t.Helper()
		soft, hard := unitStep(b.u.path, []string{unsavedUnit}, nil, map[string]unitSample{unsavedUnit: sample},
			sampled, journal, nil, b.senders, nil, at, nil, sessionNear(at), time.Hour, window, nil, nil, nil)
		if err := errors.Join(soft, hard); err != nil {
			t.Fatal(err)
		}
	}
	later := unitSample{failed: true, invocation: secondRun}
	recorded := start.Add(time.Second)
	healthy := start.Add(2 * time.Second)
	heldAt := start.Add(3 * time.Second)
	until := start.Add(4 * time.Second)
	step(unitSample{failed: true, invocation: firstRun}, start, start, nil)
	step(later, recorded, recorded, nil)
	step(later, heldAt, heldAt, func() time.Time { return until })
	step(unitSample{state: "active"}, healthy, until, nil)

	seen, sent, _, _, err := loadUnitRecord(b.u.path)
	if err != nil {
		t.Fatal(err)
	}
	key := report.UnitFailedKey(unsavedUnit, firstRun)
	if !seen[channelKey("ntfy", key)] || !sent[failedRunKey(secondRun, key)].Equal(recorded) {
		t.Error("the stale healthy sample closed the episode or lost its later run")
	}
	if !sent[handledKey(unsavedUnit, secondRun)].IsZero() {
		t.Error("the stale healthy sample marked the later run handled")
	}
	due := start.Add(unitReminderInterval)
	step(later, due, due, nil)
	if n := count(b.r.to(ntfyHost), unsavedUnit+" still failing"); n != 1 {
		t.Errorf("got %d reminders after reload, want 1", n)
	}
}

// A recovery marker counts only once a save of it succeeded, directory flush
// included: a unit named twice in one firing, or a second healthy firing
// while the directory still cannot be flushed, closes nothing (ADR 0019,
// "Alerting"; alerts-and-dashboard.md, "Maintenance windows").
func TestAnUnsavedRecoveryMarkerClosesNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		units   []string
		firings int
		flushes func(dir string) failingFlushes
	}{
		{"unit named twice, file flush failing", []string{unsavedUnit, unsavedUnit}, 1,
			func(dir string) failingFlushes { return failingFlushes{dir: dir, files: true} }},
		{"two firings, directory flush failing", []string{unsavedUnit}, 2,
			func(dir string) failingFlushes { return failingFlushes{dir: dir, dirs: true} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			systemd := newStandInSystemd(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "unit-failures.json")
			start := tuesday(20, 0)
			if err := notifyAt(t, r, dir, systemd, monitored(unsavedUnit, firstRun), start, unsavedUnit); err != nil {
				t.Fatal(err)
			}
			senders, aside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			fault := errors.New("recovery flush failed")
			flushes := tc.flushes(dir)
			flushes.install(t, fault)
			for i := range tc.firings {
				at := start.Add(time.Duration(i+1) * time.Minute)
				_, hard := unitStep(path, tc.units, nil, map[string]unitSample{unsavedUnit: {state: "active"}},
					at, systemd.journalctl(), nil, senders, aside, at, nil, sessionNear(at), time.Hour, nil, nil, nil, nil)
				if !errors.Is(hard, fault) {
					t.Fatalf("firing %d: hard = %v, want the save failure", i+1, hard)
				}
			}
			if n := count(pdEvents(r), "resolve "); n != 0 {
				t.Errorf("got %d closes without a saved recovery, want none", n)
			}
		})
	}
}

// Two windows can hold the same run, each hold stamped with its firing
// time. A healthy sample between the two stamps says nothing about the run's
// newer hold, so the older hold does not mark it handled, and the run pages
// once the window closes (alerts-and-dashboard.md, "Maintenance windows";
// ADR 0019, "Alerting").
func TestAnOlderWindowsHoldDoesNotHandleARunHeldAgainLater(t *testing.T) {
	b := newUnsavedBench(t, false)
	journal := newStandInSystemd(t).journalctl()
	start := tuesday(20, 0)
	step := func(sample unitSample, sampled, at time.Time, window func() time.Time) {
		t.Helper()
		soft, hard := unitStep(b.u.path, []string{unsavedUnit}, nil, map[string]unitSample{unsavedUnit: sample},
			sampled, journal, nil, b.senders, nil, at, nil, sessionNear(at), time.Hour, window, nil, nil, nil)
		if err := errors.Join(soft, hard); err != nil {
			t.Fatal(err)
		}
	}
	failed := unitSample{failed: true, invocation: firstRun}
	step(failed, start.Add(time.Second), start.Add(2*time.Second), func() time.Time { return start.Add(10 * time.Second) })
	step(failed, start.Add(8*time.Second), start.Add(8*time.Second), func() time.Time { return start.Add(20 * time.Second) })
	// A delayed healthy sample, taken between the two holds.
	step(unitSample{state: "active"}, start.Add(5*time.Second), start.Add(9*time.Second), nil)
	_, sent, _, _, err := loadUnitRecord(b.u.path)
	if err != nil {
		t.Fatal(err)
	}
	if !sent[handledKey(unsavedUnit, firstRun)].IsZero() {
		t.Error("the older window's hold marked a run held again after the healthy sample handled")
	}
	step(failed, start.Add(30*time.Second), start.Add(30*time.Second), nil)
	if n := pagesFor(b.r, ntfyHost, unsavedUnit); n != 1 {
		t.Errorf("the run held twice paged %d times after the window, want 1", n)
	}
}

// A run whose episode is over and fails again opens a new episode: the old
// episode's escalation clock goes, so Pushover waits the full delay from
// the new failure, not from the old one (alerts-and-dashboard.md, "Paging
// invariant"; ADR 0019, "Alerting").
func TestAReopenedRunStartsAFreshEscalationClock(t *testing.T) {
	b := newUnsavedBench(t, false)
	journal := newStandInSystemd(t).journalctl()
	at := tuesday(20, 0)
	key := report.UnitFailedKey(dataJob, firstRun)
	old := at.Add(-2 * time.Hour)
	// Only the close is pending. An undelivered episode would also
	// owe a recovery page under its original clock (ADR 0019, "Alerting").
	ck := channelKey("ntfy", key)
	b.u.seen[ck], b.u.sent[ck] = true, old
	b.u.sent[channelKey("observed", key)] = old
	b.u.sent[channelKey("escalation", key)] = old
	b.u.repeats[recoveredKey(key)] = 1
	if err := failedRun(b.u, dataJob, firstRun, journal, nil, b.senders, nil, at, at, time.Hour, &pagingPolicy{after: 30 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	if pagesFor(b.r, ntfyHost, dataJob) != 1 {
		t.Fatalf("the reopened run did not page: %v", b.r.to(ntfyHost))
	}
	if forms := pushoverForms(t, b.r); len(forms) != 0 {
		t.Errorf("Pushover took %d messages at once, want none before the delay", len(forms))
	}
	if got := b.u.sent[channelKey("escalation", key)]; got.Before(at) {
		t.Errorf("escalation clock = %v, want it from the new failure at %v", got, at)
	}
}

// A resolve-only job can reopen the same run without a pre-lock sample.
// Its full delay starts from when systemd reports the failure under the lock,
// later than the firing's start, across firings (alerts-and-dashboard.md,
// "Paging invariant").
func TestReopenedResolveOnlyJobWaitsTheFullEscalationDelay(t *testing.T) {
	const delay = 30 * time.Minute
	b := newUnsavedBench(t, false)
	journal := newStandInSystemd(t).journalctl()
	at := tuesday(20, 0)
	reported := at.Add(5 * time.Minute)
	key := report.UnitFailedKey(dataJob, firstRun)
	old := at.Add(-2 * time.Hour)
	// Only the close is pending. An undelivered episode would also
	// owe a recovery page under its original clock (ADR 0019, "Alerting").
	ck := channelKey("ntfy", key)
	b.u.seen[ck], b.u.sent[ck] = true, old
	b.u.sent[channelKey("observed", key)] = old
	b.u.sent[channelKey("escalation", key)] = old
	b.u.repeats[recoveredKey(key)] = 1
	if err := b.u.record(); err != nil {
		t.Fatal(err)
	}
	current := currentIs(unitSample{state: "failed", failed: true, invocation: firstRun})
	// start is the firing's start; locked is what the clock reads under the
	// lock.
	step := func(start, locked time.Time, want int) {
		t.Helper()
		clock := func() time.Time { return locked }
		soft, hard := unitStep(b.u.path, nil, []string{dataJob}, nil, start, journal, nil, b.senders, nil,
			start, clock, sessionNear(start), time.Hour, nil, current, nil, &pagingPolicy{after: delay})
		if err := errors.Join(soft, hard); err != nil {
			t.Fatal(err)
		}
		if n := len(pushoverForms(t, b.r)); n != want {
			t.Errorf("%v after the report: got %d Pushover pages, want %d", locked.Sub(reported), n, want)
		}
	}
	step(at, reported, 0)
	if n := pagesFor(b.r, ntfyHost, dataJob); n != 1 {
		t.Fatalf("got %d immediate ntfy pages, want 1", n)
	}
	_, sent, repeats, _, err := loadUnitRecord(b.u.path)
	if err != nil {
		t.Fatal(err)
	}
	if repeats[recoveredKey(key)] != 0 {
		t.Error("the reopened job still has its recovery marker")
	}
	for _, ch := range []string{"observed", "escalation"} {
		if got := sent[channelKey(ch, key)]; !got.Equal(reported) {
			t.Errorf("saved %s = %v, want %v", ch, got, reported)
		}
	}
	early, due := reported.Add(delay-time.Second), reported.Add(delay)
	step(early, early, 0)
	step(due, due, 1)
	again := due.Add(time.Second)
	step(again, again, 1)
}

// latestHeld takes the newest hold of the one alert key, from any window,
// and never goes back before since (alerts-and-dashboard.md, "Maintenance
// windows").
func TestLatestHeld(t *testing.T) {
	base := tuesday(20, 0)
	key, other := report.UnitFailedKey(unsavedUnit, firstRun), report.UnitFailedKey(unsavedUnit, secondRun)
	holds := []held{
		{alertKey: key, at: base.Add(2 * time.Second), until: base.Add(10 * time.Second)},
		{alertKey: key, at: base.Add(8 * time.Second), until: base.Add(20 * time.Second)},
		{alertKey: other, at: base.Add(30 * time.Second)},
	}
	for _, tc := range []struct {
		name        string
		holds       []held
		since, want time.Time
	}{
		{"no holds", nil, base, base},
		{"zero since, no holds", nil, time.Time{}, time.Time{}},
		{"newest of two windows", holds, time.Time{}, base.Add(8 * time.Second)},
		{"since newer than every hold", holds, base.Add(9 * time.Second), base.Add(9 * time.Second)},
		{"another key's hold ignored", holds[2:], base, base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := latestHeld(tc.holds, key, tc.since); !got.Equal(tc.want) {
				t.Errorf("latestHeld = %v, want %v", got, tc.want)
			}
		})
	}
}

// A run already paged and then held by two windows stays failed when a
// healthy sample taken between the two holds arrives: the newer hold says the
// run failed after that sample, so its episode is neither handled nor
// resolved, and it keeps reminding, after a reload of the record too.
// A repeated page is accepted, a missed one is not
// (alerts-and-dashboard.md, "Maintenance windows").
func TestAPagedRunHeldAgainAfterAHealthySampleStaysOpen(t *testing.T) {
	b := newUnsavedBench(t, false)
	journal := newStandInSystemd(t).journalctl()
	start := tuesday(20, 0)
	step := func(sample unitSample, sampled, at time.Time, window func() time.Time) {
		t.Helper()
		soft, hard := unitStep(b.u.path, []string{unsavedUnit}, nil, map[string]unitSample{unsavedUnit: sample},
			sampled, journal, nil, b.senders, nil, at, nil, sessionNear(at), time.Hour, window, nil, nil, nil)
		if err := errors.Join(soft, hard); err != nil {
			t.Fatal(err)
		}
	}
	failed := unitSample{failed: true, invocation: firstRun}
	step(failed, start, start, nil)
	if n := pagesFor(b.r, ntfyHost, unsavedUnit); n != 1 {
		t.Fatalf("the failure paged %d times, want 1", n)
	}
	step(failed, start.Add(time.Second), start.Add(2*time.Second), func() time.Time { return start.Add(10 * time.Second) })
	step(failed, start.Add(8*time.Second), start.Add(8*time.Second), func() time.Time { return start.Add(20 * time.Second) })
	// A delayed healthy sample, taken between the two holds.
	step(unitSample{state: "active"}, start.Add(5*time.Second), start.Add(9*time.Second), nil)
	_, sent, repeats, _, err := loadUnitRecord(b.u.path)
	if err != nil {
		t.Fatal(err)
	}
	key := report.UnitFailedKey(unsavedUnit, firstRun)
	if !sent[handledKey(unsavedUnit, firstRun)].IsZero() {
		t.Error("a healthy sample older than the run's newer hold marked the run handled")
	}
	if repeats[recoveredKey(key)] != 0 {
		t.Error("a healthy sample older than the run's newer hold resolved its episode")
	}
	due := start.Add(unitReminderInterval)
	step(failed, due, due, nil)
	if n := count(b.r.to(ntfyHost), unsavedUnit+" still failing"); n != 1 {
		t.Errorf("the run held again got %d reminders, want 1", n)
	}
}
