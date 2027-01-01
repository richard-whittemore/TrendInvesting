package main

import (
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// releaseHeldGuardRuns seeds the held records of the given runs (each with its
// hold time) for the Gateway port guard, then runs a firing after the window
// has closed that samples the guard stopped, and returns the record's text and
// the relay.
func releaseHeldGuardRuns(t *testing.T, runs map[string]time.Time) (string, *relay) {
	t.Helper()
	text, r, _, _ := releaseHeldGuardRunsIn(t, runs)
	return text, r
}

// releaseHeldGuardRunsIn is releaseHeldGuardRuns that also returns the
// record's directory and the stand-in systemd, for a later firing or hook.
func releaseHeldGuardRunsIn(t *testing.T, runs map[string]time.Time) (text string, r *relay, dir string, systemd standInSystemd) {
	t.Helper()
	return releaseHeldGuardRunsListed(t, runs, nil, []string{gatewayGuardUnit})
}

// releaseHeldGuardRunsListed is releaseHeldGuardRunsIn with the guard named in
// units or in resolveOnly, as the caller chooses.
func releaseHeldGuardRunsListed(t *testing.T, runs map[string]time.Time, units, resolveOnly []string) (text string, r *relay, dir string, systemd standInSystemd) {
	t.Helper()
	const unit = gatewayGuardUnit
	r = &relay{sent: map[string][]string{}}
	systemd = newStandInSystemd(t)
	dir = t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	until := tuesday(17, 20)
	err := withUnitStateWait(path, until, 0, func(u *unitState) error {
		for run, heldAt := range runs {
			holdAlert(u.sent, until, heldAt, report.UnitFailedKey(unit, run))
		}
		return u.record()
	})
	if err != nil {
		t.Fatal(err)
	}
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	at := tuesday(17, 30)
	stopped := map[string]unitSample{unit: {state: "inactive", subState: "dead"}}
	if _, err := unitStep(path, units, resolveOnly, stopped, at, systemd.journalctl(), nil, senders, setAside, at, nil, false, time.Hour, nil, func(string) (unitSample, error) { return stopped[unit], nil }, nil, nil); err != nil {
		t.Fatal(err)
	}
	return recordText(t, dir, "unit-failures.json"), r, dir, systemd
}

// Two guard runs held by a window and released together are one episode keyed
// by the run that began the failure, the earlier held, whatever order the
// record is read in; one page is sent and both runs are recorded (ADR 0019,
// "Alerting": each incident once; alerts-and-dashboard.md, "Maintenance
// windows").
func TestHeldGuardRunsReleaseInHoldOrderSoTheFirstKeysTheEpisode(t *testing.T) {
	first, second := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	text, r := releaseHeldGuardRuns(t, map[string]time.Time{
		first:  tuesday(17, 0),
		second: tuesday(17, 5),
	})
	if !strings.Contains(text, "observed|"+report.UnitFailedKey(gatewayGuardUnit, first)) {
		t.Errorf("the episode is not keyed by the run held first: %s", text)
	}
	if strings.Contains(text, "observed|"+report.UnitFailedKey(gatewayGuardUnit, second)) {
		t.Errorf("the run held second keys the episode: %s", text)
	}
	if !strings.Contains(text, second) {
		t.Errorf("the run held second is not recorded: %s", text)
	}
	if n := pagesFor(r, ntfyHost, gatewayGuardUnit); n != 1 {
		t.Errorf("the guard was paged %d times, want 1", n)
	}
}

// Held guard runs with no invocation each get a key of their own, from the
// time each was held, so a later such failure never reuses one.
func TestReleasedUnnamedGuardRunsKeepKeysOfTheirOwn(t *testing.T) {
	text, _ := releaseHeldGuardRuns(t, map[string]time.Time{unnamedRun: tuesday(17, 0)})
	if strings.Contains(text, report.UnitFailedKey(gatewayGuardUnit, unnamedRun)+"\"") {
		t.Errorf("the released run is recorded under the bare unnamed key: %s", text)
	}
	if !strings.Contains(text, unnamedRun+"-") {
		t.Errorf("the released run has no key of its own: %s", text)
	}
}

// A guard run with no invocation released with named ones joins the open
// episode uncounted: the newest named run stays the one the episode records,
// so it is marked handled at the resolve and a redelivered hook for it does
// not page again (ADR 0019, "Alerting": each incident once).
func TestAReleasedUnnamedGuardRunDoesNotReplaceTheNewestNamedRun(t *testing.T) {
	const unit = gatewayGuardUnit
	first, last := "11111111111111111111111111111111", "22222222222222222222222222222222"
	text, r, dir, systemd := releaseHeldGuardRunsIn(t, map[string]time.Time{
		first:      tuesday(17, 0),
		unnamedRun: tuesday(17, 2),
		last:       tuesday(17, 5),
	})
	if !strings.Contains(text, "run:"+last) {
		t.Errorf("the newest named run is not the episode's latest: %s", text)
	}
	if strings.Contains(text, "run:"+unnamedRun) {
		t.Errorf("the unnamed run replaced the newest named run: %s", text)
	}
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Errorf("the guard was paged %d times, want 1", n)
	}
	// The guard recovers: the episode resolves and the run it recorded is
	// handled, so a delayed hook for it pages nothing.
	path := filepath.Join(dir, "unit-failures.json")
	well := map[string]unitSample{unit: {state: "active", subState: "exited"}}
	at := tuesday(18, 0)
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unitStep(path, nil, []string{unit}, well, at, systemd.journalctl(), nil, senders, setAside, at, nil, false, time.Hour, nil, func(string) (unitSample, error) { return well[unit], nil }, nil, nil); err != nil {
		t.Fatal(err)
	}
	if rec := recordText(t, dir, "unit-failures.json"); !strings.Contains(rec, "handled|"+unit+"/"+last) {
		t.Errorf("the newest named run is not handled after the resolve: %s", rec)
	}
	before := pagesFor(r, ntfyHost, unit)
	if err := notifyAt(t, r, dir, systemd, monitored(unit, last), tuesday(18, 30), unit); err != nil {
		t.Fatal(err)
	}
	if n := pagesFor(r, ntfyHost, unit); n != before {
		t.Errorf("a redelivered hook for the newest run paged again: %d pages, had %d", n, before)
	}
}

// The guard runs released together are paged in hold order, so the later run
// the episode keeps is the newest held, whatever its ID sorts as.
func TestReleasedGuardRunsKeepTheNewestHeldAsTheLaterRun(t *testing.T) {
	first, second, third := "11111111111111111111111111111111", "33333333333333333333333333333333", "22222222222222222222222222222222"
	text, _ := releaseHeldGuardRuns(t, map[string]time.Time{
		first:  tuesday(17, 0),
		second: tuesday(17, 3),
		third:  tuesday(17, 5),
	})
	if !strings.Contains(text, "run:"+third) || strings.Contains(text, "run:"+second) {
		t.Errorf("the later run kept is not the newest held: %s", text)
	}
}

// The newest held run is the one the episode keeps whether the guard is named
// in the sampled units or only resolved: released runs come from held records,
// not from the firing's sample, so none is dropped as older than it (ADR 0019,
// "Alerting": each incident once).
func TestReleasedGuardRunsKeepTheNewestHeldWhenTheGuardIsSampled(t *testing.T) {
	first, second, third := "11111111111111111111111111111111", "22222222222222222222222222222222", "33333333333333333333333333333333"
	text, _, _, _ := releaseHeldGuardRunsListed(t, map[string]time.Time{
		first:  tuesday(17, 0),
		second: tuesday(17, 3),
		third:  tuesday(17, 5),
	}, []string{gatewayGuardUnit}, nil)
	if !strings.Contains(text, "run:"+third) || strings.Contains(text, "run:"+second) {
		t.Errorf("the later run kept is not the newest held: %s", text)
	}
}

// A held guard run, handled by an earlier episode whose recovery page no
// channel took, is released as a failure and paged when the window closes,
// not taken for a recovery: a repeated page, never one silently dropped
// (alerts-and-dashboard.md, "Maintenance windows").
func TestAReleasedGuardRunOfAnOwedEpisodePages(t *testing.T) {
	const unit = gatewayGuardUnit
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	key := report.UnitFailedKey(unit, firstRun)
	until := tuesday(17, 20)
	err := withUnitStateWait(path, until, 0, func(u *unitState) error {
		u.sent[channelKey("observed", key)] = tuesday(16, 0)
		u.repeats[recoveredKey(key)] = 1
		u.sent[handledKey(unit, firstRun)] = tuesday(16, 30)
		holdAlert(u.sent, until, tuesday(17, 0), key)
		return u.record()
	})
	if err != nil {
		t.Fatal(err)
	}
	seen, sent, repeats, baselines, err := loadUnitRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if u := (&unitState{seen: seen, sent: sent, repeats: repeats, baselines: baselines}); !handledRun(u, unit, firstRun) || !owedRecovery(u, unit, firstRun) {
		t.Fatalf("want a handled run whose recovery is owed: %v %v", u.sent, u.repeats)
	}
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	at := tuesday(17, 30)
	stopped := map[string]unitSample{unit: {state: "inactive", subState: "dead"}}
	_, _ = unitStep(path, nil, []string{unit}, stopped, at, systemd.journalctl(), nil, senders, setAside, at, nil, false, time.Hour, nil, func(string) (unitSample, error) { return stopped[unit], nil }, nil, nil)
	pages := r.to(ntfyHost)
	if n := count(pages, unit+" failed") - count(pages, "failed and recovered"); n != 1 {
		t.Fatalf("want the released failure paged once, got %d: %v", n, pages)
	}
}

// A held guard run whose only record is a handled marker older than its hold,
// left once the earlier episode's recovery page was delivered inside the
// window, is released as a failure and paged: only a healthy sample newer
// than the hold covers it (alerts-and-dashboard.md, "Maintenance windows";
// ADR 0019, "Alerting": a duplicate is better than a missed failure).
func TestAReleasedGuardRunHeldAfterItsHandledMarkerPages(t *testing.T) {
	const unit = gatewayGuardUnit
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	key := report.UnitFailedKey(unit, firstRun)
	until := tuesday(17, 20)
	err := withUnitStateWait(path, until, 0, func(u *unitState) error {
		u.sent[handledKey(unit, firstRun)] = tuesday(16, 30)
		holdAlert(u.sent, until, tuesday(17, 0), key)
		return u.record()
	})
	if err != nil {
		t.Fatal(err)
	}
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	at := tuesday(17, 30)
	stopped := map[string]unitSample{unit: {state: "inactive", subState: "dead"}}
	_, _ = unitStep(path, nil, []string{unit}, stopped, at, systemd.journalctl(), nil, senders, setAside, at, nil, false, time.Hour, nil, func(string) (unitSample, error) { return stopped[unit], nil }, nil, nil)
	pages := r.to(ntfyHost)
	if n := count(pages, unit+" failed") - count(pages, "failed and recovered"); n != 1 {
		t.Fatalf("want the released failure paged once, got %d: %v", n, pages)
	}
}

// A held guard run seen well by a firing after its hold is over at release:
// said in the recovered line, not paged (alerts-and-dashboard.md,
// "Maintenance windows").
func TestAReleasedGuardRunHandledAfterItsHoldIsNotPaged(t *testing.T) {
	const unit = gatewayGuardUnit
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	key := report.UnitFailedKey(unit, firstRun)
	until := tuesday(17, 20)
	err := withUnitStateWait(path, until, 0, func(u *unitState) error {
		u.sent[handledKey(unit, firstRun)] = tuesday(17, 10)
		holdAlert(u.sent, until, tuesday(17, 0), key)
		return u.record()
	})
	if err != nil {
		t.Fatal(err)
	}
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	at := tuesday(17, 30)
	stopped := map[string]unitSample{unit: {state: "inactive", subState: "dead"}}
	_, _ = unitStep(path, nil, []string{unit}, stopped, at, systemd.journalctl(), nil, senders, setAside, at, nil, false, time.Hour, nil, func(string) (unitSample, error) { return stopped[unit], nil }, nil, nil)
	if pages := r.to(ntfyHost); count(pages, unit+" failed") != 0 {
		t.Fatalf("want a run seen well after its hold kept silent: %v", pages)
	}
}
