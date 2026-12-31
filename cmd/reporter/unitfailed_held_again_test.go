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
