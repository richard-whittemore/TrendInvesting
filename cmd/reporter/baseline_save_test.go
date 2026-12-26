package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A state write before delivery that fails withholds no page: every page of
// the account goes, says once that the state could not be saved, and the
// firing fails without the heartbeat ping (ADR 0019, "Alerting": a page is
// never withheld; server.md, "After a clock step").

// atPing is printed when a firing reaches the heartbeat ping with no clock
// check configured.
const atPing = "heartbeat withheld: no clock check is configured"

// withHeartbeat is getenv with a heartbeat address.
func withHeartbeat(getenv func(string) string) func(string) string {
	return func(key string) string {
		if key == "TI_HEARTBEAT_URL" {
			return "https://heartbeat.test"
		}
		return getenv(key)
	}
}

// failingFlushes makes syncFile fail for the state file's writes (files) and
// for its folder (dirs), recording each call in order.
type failingFlushes struct {
	dir         string
	files, dirs bool
	// only, when positive, fails just the file write with that number.
	only   int
	writes int
	events []string
}

func (f *failingFlushes) install(t *testing.T, failure error) {
	t.Helper()
	withDurableSync(t)
	syncFile = func(file *os.File) error {
		if file.Name() == f.dir {
			f.events = append(f.events, "dir")
			if f.dirs {
				return failure
			}
			return durableSync(file)
		}
		f.writes++
		f.events = append(f.events, "file")
		if f.files && (f.only == 0 || f.only == f.writes) {
			return failure
		}
		return durableSync(file)
	}
}

// checkNoted fails unless every message starts with the title prefix, holds
// it once, and holds note once and no other fixed note.
func checkNoted(t *testing.T, messages []string, note string) {
	t.Helper()
	if len(messages) == 0 {
		t.Fatal("no page was delivered")
	}
	other := stateNotFlushed
	if note == stateNotFlushed {
		other = stateNotWritten
	}
	for _, m := range messages {
		if !strings.HasPrefix(m, report.StateNotSavedTitle) || strings.Count(m, report.StateNotSavedTitle) != 1 || strings.Count(m, note) != 1 || strings.Contains(m, other) {
			t.Errorf("a page does not say once that the state was not saved: %q", m)
		}
	}
}

func checkFailedFiring(t *testing.T, b *baselineRun, err, failure error) {
	t.Helper()
	if !errors.Is(err, failure) {
		t.Errorf("want the save error, got %v", err)
	}
	if got := b.to("heartbeat.test"); len(got) != 0 || strings.Contains(b.out.String(), atPing) {
		t.Errorf("a firing whose state was not saved reached the heartbeat: %q\n%s", got, b.out.String())
	}
}

func TestCorrectionSaveFailureStillDeliversAndSaysSo(t *testing.T) {
	future, sample := t0.Add(time.Hour), t0.Add(time.Minute)
	failure := errors.New("sync failed")
	// failed is a firing whose correction of ntfy's future start time cannot
	// be saved: with stage "file" every state file write fails before its
	// rename, with "directory" every folder flush fails after it.
	failed := func(t *testing.T, stage string, original delivered, channels string) (*baselineRun, *failingFlushes, error) {
		t.Helper()
		b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), original)
		b.channels = channels
		b.getenv = withHeartbeat(twoChannels())
		f := &failingFlushes{dir: filepath.Dir(b.state), files: stage == "file", dirs: stage == "directory"}
		f.install(t, failure)
		syncFile = func(saved func(*os.File) error) func(*os.File) error {
			return func(file *os.File) error {
				if file.Name() != f.dir && f.writes == 0 {
					d := baselineState(t, file.Name())
					checkCorrected(t, d, "ntfy")
					if len(d.Keys) != 0 {
						t.Errorf("the first write must include pruning: %+v", d)
					}
					// A channel added at this firing has its start time in
					// the same write.
					if _, had := original.Baselines["incidents"]; !had && strings.Contains(channels, "incidents") && d.Baselines["incidents"].IsZero() {
						t.Errorf("the first write must include the added channel's start time: %+v", d)
					}
				}
				return saved(file)
			}
		}(syncFile)
		err := b.fire(func() time.Time { return sample }, b.relay)
		return b, f, err
	}
	t.Run("file", func(t *testing.T) {
		b, _, err := failed(t, "file", delivered{Baselines: map[string]time.Time{"ntfy": future, "incidents": sample}}, "ntfy,incidents")
		checkFailedFiring(t, b, err, failure)
		got := b.to(ntfyHost)
		if count(got, "order refused") != 1 || count(got, "kill switch is engaged") != 1 {
			t.Errorf("want the refusal and the standing once each, got %q", got)
		}
		checkNoted(t, got, stateNotWritten)
		d := baselineState(t, b.state)
		if !d.Baselines["ntfy"].Equal(future) || !d.Baselines["incidents"].Equal(sample) || len(d.Keys) != 0 {
			t.Fatalf("the state file changed: %+v", d)
		}
		// A retry while the old start time is still ahead corrects again and
		// sends the refusal again: a repeat, never a miss.
		syncFile = durableSync
		b.fireAt(t, sample)
		if n := count(b.to(ntfyHost), "order refused"); n != 2 {
			t.Errorf("want the refusal twice over both firings, got %d", n)
		}
		d = baselineState(t, b.state)
		checkCorrected(t, d, "ntfy")
		if !slices.Contains(d.Keys, refusalKey) || !slices.Contains(d.Keys, standingKey) {
			t.Errorf("want the refusal and standing keys on file, got %v", d.Keys)
		}
	})
	t.Run("clock passes the old start time", func(t *testing.T) {
		b, _, err := failed(t, "file", delivered{Baselines: map[string]time.Time{"ntfy": future}}, "ntfy")
		checkFailedFiring(t, b, err, failure)
		syncFile = durableSync
		b.fireAt(t, future.Add(time.Minute))
		if n := count(b.to(ntfyHost), "order refused"); n != 1 {
			t.Errorf("want the refusal delivered once in all, by the failed firing, got %d", n)
		}
	})
	t.Run("directory", func(t *testing.T) {
		original := delivered{Baselines: map[string]time.Time{"ntfy": future},
			Keys: []string{channelKey(receiptChannel("pushover", "expired", t0.Add(-24*time.Hour)), "old")}}
		// Pushover has no secrets, so its channel fault is in the error too;
		// incidents is added in the same write (checked in failed).
		b, f, err := failed(t, "directory", original, "ntfy,incidents,pushover")
		checkFailedFiring(t, b, err, failure)
		if err == nil || !strings.Contains(err.Error(), "pushover") {
			t.Errorf("want the earlier channel fault, got %v", err)
		}
		if f.writes == 0 {
			t.Fatal("no state write was attempted")
		}
		got := b.to(ntfyHost)
		if count(got, "order refused") != 1 || count(got, "kill switch is engaged") != 1 || count(got, "pushover") == 0 {
			t.Errorf("want the refusal, the standing and the channel fault, got %q", got)
		}
		checkNoted(t, got, stateNotWritten)
		// The unsaved addition is dropped, so incidents is offered the
		// whole log.
		if n := count(b.to("incidents.test"), "order refused"); n != 1 {
			t.Errorf("want the added channel offered the refusal once, got %d: %q", n, b.to("incidents.test"))
		}
		d := baselineState(t, b.state)
		checkCorrected(t, d, "ntfy")
		if !slices.Contains(d.Keys, refusalKey) || !slices.Contains(d.Keys, standingKey) {
			t.Errorf("want the delivered keys on file, got %v", d.Keys)
		}
	})
	t.Run("zero and future, save fails", func(t *testing.T) {
		b, f, err := failed(t, "file", delivered{Baselines: map[string]time.Time{"ntfy": future, "incidents": {}}}, "ntfy,incidents")
		checkFailedFiring(t, b, err, failure)
		if len(f.events) < 2 || f.events[0] != "file" || f.events[1] != "dir" {
			t.Errorf("want the loaded zero's folder flushed after the failed save, got %v", f.events)
		}
		checkNoted(t, b.to(ntfyHost), stateNotWritten)
	})
	t.Run("before the first send", func(t *testing.T) {
		b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), delivered{Baselines: map[string]time.Time{"ntfy": future, "incidents": {}}})
		b.channels = "ntfy,incidents"
		f := &failingFlushes{dir: filepath.Dir(b.state), files: true}
		f.install(t, failure)
		flushedBefore := false
		syncFile = func(saved func(*os.File) error) func(*os.File) error {
			return func(file *os.File) error {
				if file.Name() == f.dir && len(b.to(ntfyHost)) == 0 {
					flushedBefore = true
				}
				return saved(file)
			}
		}(syncFile)
		_ = b.fire(func() time.Time { return sample }, b.relay)
		if !flushedBefore {
			t.Error("the loaded zero's folder was not flushed before the first send")
		}
	})
	t.Run("public relay", func(t *testing.T) {
		b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), delivered{Baselines: map[string]time.Time{"ntfy": future}})
		b.getenv = env(map[string]string{"TI_NTFY_TOPIC": "t"})
		f := &failingFlushes{dir: filepath.Dir(b.state), files: true}
		f.install(t, failure)
		err := b.fire(func() time.Time { return sample }, b.relay)
		checkFailedFiring(t, b, err, failure)
		got := b.to("ntfy.sh")
		if count(got, "order refused") != 1 {
			t.Errorf("want the public refusal once, got %q", got)
		}
		checkNoted(t, got, stateNotWritten)
	})
	t.Run("Pushover", func(t *testing.T) {
		b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), delivered{Baselines: map[string]time.Time{"ntfy": future, "pushover": future}})
		b.channels = "ntfy,pushover"
		b.getenv = withPushover
		f := &failingFlushes{dir: filepath.Dir(b.state), files: true}
		f.install(t, failure)
		err := b.fire(func() time.Time { return sample }, b.relay)
		checkFailedFiring(t, b, err, failure)
		forms := pushoverForms(t, b.relay)
		if len(forms) == 0 {
			t.Fatal("no Pushover page was delivered")
		}
		for _, form := range forms {
			parts := strings.Split(form.Get("message"), "\n\n")
			if !strings.HasPrefix(form.Get("title"), report.StateNotSavedTitle) || !strings.HasPrefix(parts[0], report.StateNotSavedTitle) {
				t.Errorf("a Pushover page does not say the state was not saved: %q", form.Get("message"))
			}
			if len(parts) < 2 || parts[1] == report.WhatToDo("") || strings.HasPrefix(parts[1], report.StateNotSavedTitle) {
				t.Errorf("the Pushover instruction changed: %q", form.Get("message"))
			}
		}
	})
}

func TestPruneOrAdditionSaveFailureStillDeliversAndSaysSo(t *testing.T) {
	past, sample := t0.Add(-2*time.Hour), t0.Add(time.Minute)
	failure := errors.New("sync failed")
	expired := channelKey(receiptChannel("pushover", "expired", t0.Add(-24*time.Hour)), "old")
	// The records set-aside page's key, as the reporter builds it.
	recordsErr := fmt.Errorf("its records in the state file are refused (%w), so nothing is written to it until they are corrected", errCountOutOfRange)
	aside := channelKey("ntfy", report.ChannelRecordsRefusedAlert("joint", issuesChannel, recordsErr, time.Time{}).Key)
	for _, tc := range []struct {
		name     string
		original delivered
		channels string
		noFile   bool
		flushes  failingFlushes
		note     string
	}{
		{"prune", delivered{Baselines: map[string]time.Time{"ntfy": past}, Keys: []string{expired}}, "ntfy", false, failingFlushes{files: true, only: 1}, stateNotWritten},
		{"prune with a loaded zero", delivered{Baselines: map[string]time.Time{"ntfy": past, "incidents": {}}, Keys: []string{expired}}, "ntfy,incidents", false, failingFlushes{files: true, only: 1}, stateNotWritten},
		{"addition, file present", delivered{Baselines: map[string]time.Time{"ntfy": past}}, "ntfy,incidents", false, failingFlushes{files: true, only: 1}, stateNotWritten},
		{"addition, no file", delivered{}, "ntfy", true, failingFlushes{files: true}, stateNotWritten},
		{"prune and flush both fail", delivered{Baselines: map[string]time.Time{"ntfy": past, "incidents": {}}, Keys: []string{expired}}, "ntfy,incidents", false, failingFlushes{files: true, dirs: true}, stateNotWritten},
		{"set-aside end", delivered{Baselines: map[string]time.Time{"ntfy": past}, Keys: []string{aside}}, "ntfy", false, failingFlushes{files: true, only: 1}, stateNotWritten},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBaselineRun(t, haltedEntries(t), tc.original)
			if tc.noFile {
				if err := os.Remove(b.state); err != nil {
					t.Fatal(err)
				}
			}
			b.channels = tc.channels
			b.getenv = withHeartbeat(twoChannels())
			f := tc.flushes
			f.dir = filepath.Dir(b.state)
			f.install(t, failure)
			err := b.fire(func() time.Time { return sample }, b.relay)
			checkFailedFiring(t, b, err, failure)
			if err == nil || !strings.Contains(err.Error(), "write state") {
				t.Errorf("want the write state error, got %v", err)
			}
			checkNoted(t, b.to(ntfyHost), tc.note)
			if tc.noFile {
				if _, err := os.Lstat(b.state); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("a state file was created: %v", err)
				}
			}
		})
	}
}

// TestASaveBeforeAPageMarksTheLaterPages: a save whose failure comes before
// a page of the firing (here the quiet standing's) marks every later page.
func TestASaveBeforeAPageMarksTheLaterPages(t *testing.T) {
	failure := errors.New("sync failed")
	b := newBaselineRun(t, haltedEntries(t)[:4], delivered{Baselines: map[string]time.Time{"ntfy": t0.Add(time.Hour)}})
	b.getenv = withHeartbeat(twoChannels())
	f := &failingFlushes{files: true, only: 2}
	f.dir = filepath.Dir(b.state)
	f.install(t, failure)
	err := b.fire(func() time.Time { return t0.Add(time.Minute) }, b.relay)
	checkFailedFiring(t, b, err, failure)
	got := b.to(ntfyHost)
	if count(got, "order refused") != 1 || count(got, "kill switch is engaged") != 0 {
		t.Errorf("want only the refusal, got %q", got)
	}
	checkNoted(t, got, stateNotWritten)
}

// TestASaveBetweenChannelsMarksTheLaterChannels: one alert sent to two
// channels, whose first state write fails after the first channel took it,
// reaches the second channel marked, since that page is sent after the
// failed save (ADR 0019, "Alerting"; alerts-and-dashboard.md, "The delivery
// rules": every page sent after the failure says so).
func TestASaveBetweenChannelsMarksTheLaterChannels(t *testing.T) {
	past := t0.Add(-2 * time.Hour)
	failure := errors.New("sync failed")
	b := newBaselineRun(t, haltedEntries(t)[:4], delivered{Baselines: map[string]time.Time{"ntfy": past, "pushover": past}})
	b.channels = "ntfy,pushover"
	b.getenv = withHeartbeat(withPushover)
	f := &failingFlushes{files: true, only: 1}
	f.dir = filepath.Dir(b.state)
	f.install(t, failure)
	// betweenChannels is whether the failing write came after ntfy took a
	// page and before Pushover took one.
	betweenChannels := false
	syncFile = func(saved func(*os.File) error) func(*os.File) error {
		return func(file *os.File) error {
			if file.Name() != f.dir && f.writes == 0 {
				betweenChannels = len(b.to(ntfyHost)) == 1 && len(b.to("api.pushover.net")) == 0
			}
			return saved(file)
		}
	}(syncFile)
	err := b.fire(func() time.Time { return t0.Add(time.Minute) }, b.relay)
	checkFailedFiring(t, b, err, failure)
	if !betweenChannels {
		t.Fatalf("the failing write did not come between the two channels' pages: ntfy %q", b.to(ntfyHost))
	}
	forms := pushoverForms(t, b.relay)
	if len(forms) != 1 || !strings.Contains(forms[0].Get("title"), "order refused") {
		t.Fatalf("want the refusal on Pushover once, got %v", forms)
	}
	// Pushover sends no body, so the title says it.
	if title := forms[0].Get("title"); !strings.HasPrefix(title, report.StateNotSavedTitle) || strings.Count(title, report.StateNotSavedTitle) != 1 {
		t.Errorf("the Pushover page sent after the failed save does not say so: %q", title)
	}
}

// TestARoutingSaveMarksThePagesAfterIt: under the paging policy an
// operational alert's escalation clock is saved before any channel is sent
// it; when that save fails, every page of the alert says the state was not
// saved (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
func TestARoutingSaveMarksThePagesAfterIt(t *testing.T) {
	failure := errors.New("sync failed")
	n := &policyRecorder{channel: "ntfy"}
	a := report.Alert{Key: "history:synthetic", Kind: report.KindHistoryUnavailable, Severity: report.Routine, Title: "history", Body: "body"}
	seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
	at := time.Date(2026, 10, 31, 18, 0, 0, 0, time.UTC)
	note, saves := "", 0
	record := func() error {
		saves++
		if saves == 1 {
			note = stateNotWritten
			return failure
		}
		return nil
	}
	err := deliverNoted([]sender{n}, a, seen, sent, repeats, at, time.Hour, record, &pagingPolicy{after: 30 * time.Minute}, func() string { return note })
	if !errors.Is(err, failure) {
		t.Errorf("want the routing save's error, got %v", err)
	}
	if saves < 2 {
		t.Fatalf("want the routing save and the delivery save, got %d saves", saves)
	}
	if len(n.alerts) != 1 {
		t.Fatalf("want the alert delivered once, got %v", n.alerts)
	}
	if got := n.alerts[0]; !strings.HasPrefix(got.Title, report.StateNotSavedTitle) || strings.Count(got.Body, stateNotWritten) != 1 {
		t.Errorf("the page sent after the failed routing save does not say so: %+v", got)
	}
}
