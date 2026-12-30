package main

import (
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// An unacknowledged halt repeats from the corrected clock, even after a
// restart (docs/manual/server.md, "After a clock step"; ADR 0019, "Alerting").
func TestFutureSendRepeatsFromClock(t *testing.T) {
	entries := haltedEntries(t)
	halt := channelKey("ntfy", alertKey(t, entries, report.KindHalted))
	b := newBaselineRun(t, entries, delivered{
		Keys:    []string{refusalKey, halt},
		Sent:    map[string]time.Time{halt: t0.Add(time.Hour)},
		Repeats: map[string]int{halt: 2},
	})
	b.fireAt(t, t0)
	if d := baselineState(t, b.state); !d.Sent[halt].Equal(t0) || d.Repeats[halt] != 2 {
		t.Errorf("want the clock saved without counting a repeat, got %+v", d)
	}
	due := t0.Add(defaultRepeatInterval)
	b.fireAt(t, due.Add(-time.Nanosecond))
	if got := b.to(ntfyHost); len(got) != 0 {
		t.Errorf("sent before the repeat interval: %q", got)
	}
	b.fireAt(t, due)
	if got := b.to(ntfyHost); len(got) != 1 || count(got, "engine halted") != 1 || baselineState(t, b.state).Repeats[halt] != 3 {
		t.Errorf("want one halt reminder at the corrected deadline, got %q", got)
	}
}

func TestFutureSendOnlyMovesChannelTimes(t *testing.T) {
	future := t0.Add(time.Hour)
	unit := report.UnitFailedKey("ti-adapter.service", "run")
	key := report.HistoryUnavailableKeyPrefix("joint") + "log:previous:missing"
	issue := channelKey(issuesChannel, key)
	omitted := channelKey("private-channel", "alert|with|pipes")
	sent := map[string]time.Time{
		issue:                                   future,
		omitted:                                 t0.Add(time.Nanosecond),
		refusalKey:                              t0.Add(-time.Minute),
		channelKey("observed", unit):            future,
		channelKey("escalation", unit):          future,
		handledKey("ti-adapter.service", "run"): future,
		failedRunKey("run", unit):               future,
		remindedKey("ntfy", unit):               future,
	}
	holdAlert(sent, future.Add(time.Minute), future, report.GatewayKey("host"))
	repeats := map[string]int{
		closeTriesKey(key): 2, unclosedKey(key, 7): 1, closedCursorKey(unclosedKey(key, 7)): 1,
		runsKey(unit): 3, recoveredKey(unit): 1,
	}
	b := newBaselineRun(t, haltedEntries(t)[:4], delivered{
		Keys: []string{issue, omitted, refusalKey}, Sent: sent, Repeats: repeats,
	})
	b.fireAt(t, t0)
	b.fireAt(t, t0.Add(time.Minute))
	d := baselineState(t, b.state)
	sent[issue], sent[omitted] = t0, t0
	if !maps.Equal(d.Sent, sent) || !maps.Equal(d.Repeats, repeats) {
		t.Errorf("want only the two future sends moved, got %+v", d)
	}
	if out := b.out.String(); strings.Count(out, "ahead of the clock") != 1 || strings.Contains(out, "private-channel") || strings.Contains(out, issuesChannel) {
		t.Errorf("want one correction note without channel names, got %q", out)
	}
}

func TestFutureSendSavedOnEarlyExit(t *testing.T) {
	b := newBaselineRun(t, haltedEntries(t)[:4], delivered{
		Keys: []string{refusalKey}, Sent: map[string]time.Time{refusalKey: t0.Add(time.Hour)},
	})
	exit := noChannel()
	exit.set(t, b)
	_ = b.fireEarly(t, exit)
	if at := baselineState(t, b.state).Sent[refusalKey]; !at.Equal(exitSample) {
		t.Errorf("saved send time %v, want %v", at, exitSample)
	}
}

func TestFutureSendSaveFailureStillPages(t *testing.T) {
	entries := haltedEntries(t)
	halt := channelKey("ntfy", alertKey(t, entries, report.KindHalted))
	b := newBaselineRun(t, entries, delivered{
		Keys: []string{halt}, Sent: map[string]time.Time{halt: t0.Add(time.Hour)},
	})
	failure := errors.New("sync failed")
	f := failingFlushes{dir: filepath.Dir(b.state), files: true}
	f.install(t, failure)
	err := b.fire(func() time.Time { return t0 }, b.relay)
	checkFailedFiring(t, b, err, failure)
	got := b.to(ntfyHost)
	if count(got, "engine halted") != 1 || count(got, "order refused") != 1 {
		t.Errorf("want the unsaved reminder and the new page, got %q", got)
	}
	checkNoted(t, got, stateNotWritten)
}

// A missing expiry setting can leave several saved warnings to check.
// Saving the first reminder also saves the second warning's corrected time
// (docs/manual/reconciliation.md, "Flex token expiry"; server.md, "After a clock step").
func TestFutureSendLaterSaveRestoresRepeatInterval(t *testing.T) {
	d := delivered{Sent: map[string]time.Time{}}
	for _, date := range []string{"2024-01-22", "2024-01-23"} {
		a, _, _ := report.FlexTokenExpiryAlert("boost", date, t0, nil)
		k := channelKey("ntfy", a.Key)
		d.Keys = append(d.Keys, k)
		d.Sent[k] = t0.Add(time.Hour)
		d.Sent[channelKey("observed", a.Key)] = t0
		d.Sent[channelKey("escalation", a.Key)] = t0
	}
	b := newBaselineRun(t, haltedEntries(t)[:3], d)
	b.args = []string{"-account", "boost"}
	failure := errors.New("first write failed")
	f := failingFlushes{dir: filepath.Dir(b.state), files: true, only: 1}
	f.install(t, failure)
	err := b.fire(func() time.Time { return t0 }, b.relay)
	checkFailedFiring(t, b, err, failure)
	if got := b.to(ntfyHost); len(got) != 1 || count(got, "2024-01-22") != 1 {
		t.Errorf("want only the first reminder before the save succeeded, got %q", got)
	}
}
