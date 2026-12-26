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
	const unit = gatewayGuardUnit
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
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
	if _, err := unitStep(path, []string{unit}, nil, stopped, at, systemd.journalctl(), nil, senders, setAside, at, nil, false, time.Hour, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	return recordText(t, dir, "unit-failures.json"), r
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
