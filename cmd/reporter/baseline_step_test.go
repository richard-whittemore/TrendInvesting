package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Account delivery after a clock step (server.md, "After a clock step";
// alerts-and-dashboard.md, "The delivery rules"). The refusal is at t0.
const (
	standingKey = "ntfy|state-at-start:joint"
	refusalKey  = "ntfy|refusal:refuse"
)

type baselineRun struct {
	log, state, channels string
	getenv               func(string) string
	*relay
	out bytes.Buffer
}

func newBaselineRun(t *testing.T, entries []journal.Entry, d delivered) *baselineRun {
	t.Helper()
	withBaseline(t)
	dir := t.TempDir()
	b := &baselineRun{log: writeRun(t, dir, entries), state: filepath.Join(dir, "state.json"),
		channels: "ntfy", getenv: twoChannels(), relay: &relay{sent: map[string][]string{}}}
	seen := map[string]bool{}
	for _, k := range d.Keys {
		seen[k] = true
	}
	if err := saveState(b.state, seen, d.Sent, d.Repeats, d.Baselines); err != nil {
		t.Fatal(err)
	}
	return b
}

func (b *baselineRun) fire(now func() time.Time, transport http.RoundTripper) error {
	args := []string{"-journal", b.log, "-state", b.state, "-channel", b.channels}
	return run(args, b.getenv, now, &b.out, &http.Client{Transport: transport})
}

func (b *baselineRun) fireAt(t *testing.T, at time.Time) {
	t.Helper()
	if err := b.fire(func() time.Time { return at }, b.relay); err != nil {
		t.Fatal(err)
	}
}

func baselineState(t *testing.T, path string) delivered {
	t.Helper()
	d, _ := deliveryFixture(t, path)
	return *d
}

func checkCorrected(t *testing.T, d delivered, name string) {
	t.Helper()
	if at, ok := d.Baselines[name]; !ok || !at.IsZero() {
		t.Errorf("want a present zero for %s, got %v", name, d.Baselines)
	}
}

func withKillSwitch(t *testing.T, entries []journal.Entry) []journal.Entry {
	t.Helper()
	return append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, uint64(len(entries)+1),
		event.KillSwitchEventType, event.KillSwitchSchemaVersion, "kill", t0,
		event.KillSwitchPayload{AccountID: "joint", AsOf: t0, Engaged: true, Operator: "owner", Detail: "by hand"})})
}

func TestClockStepDeliversRefusalBeforeFiring(t *testing.T) {
	sample := t0.Add(time.Minute)
	for _, tc := range []struct {
		name            string
		baseline, start time.Time
	}{
		{"clock set back", t0.Add(time.Hour), sample},
		{"one nanosecond ahead", sample.Add(time.Nanosecond), sample},
		{"clock passes baseline during unit sampling", sample.Add(time.Second), sample.Add(2 * time.Second)},
		{"clock steps back during unit sampling", sample.Add(-15 * time.Second), sample.Add(-30 * time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBaselineRun(t, haltedEntries(t)[:4], delivered{Baselines: map[string]time.Time{"ntfy": tc.baseline}})
			at := sample
			if err := b.fire(func() time.Time {
				now := at
				at = tc.start
				return now
			}, b.relay); err != nil {
				t.Fatal(err)
			}
			d := baselineState(t, b.state)
			checkCorrected(t, d, "ntfy")
			if !slices.Contains(d.Keys, refusalKey) || !slices.Contains(d.Keys, standingKey) {
				t.Errorf("want the refusal and state-at-start keys, got %v", d.Keys)
			}
			b.fireAt(t, tc.baseline.Add(time.Minute))
			if got := b.to(ntfyHost); len(got) != 1 || count(got, "order refused") != 1 {
				t.Errorf("want only the refusal once, got %q", got)
			}
		})
	}
}

func TestRestoredFutureBaselineLoadsAndDelivers(t *testing.T) {
	future := t0.Add(time.Hour)
	b := newBaselineRun(t, haltedEntries(t)[:4], delivered{Keys: []string{standingKey}, Baselines: map[string]time.Time{"ntfy": future}})
	if got := baselineState(t, b.state).Baselines["ntfy"]; !got.Equal(future) {
		t.Fatalf("decoder changed restored baseline to %v", got)
	}
	first := &killedAt{state: b.state, left: b.state + ".first", at: 1}
	if err := b.fire(func() time.Time { return t0 }, first); err != nil {
		t.Fatal(err)
	}
	if count(first.sends, "order refused") != 1 {
		t.Fatalf("refusal at the firing time was lost: %q", first.sends)
	}
	checkCorrected(t, baselineState(t, first.left), "ntfy")
}

func TestFutureBaselineWhileChannelUnavailable(t *testing.T) {
	for _, mode := range []string{"set aside", "omitted"} {
		t.Run(mode, func(t *testing.T) {
			b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), delivered{
				Baselines: map[string]time.Time{"ntfy": t0.Add(time.Hour)}})
			b.channels = "incidents"
			if mode == "set aside" {
				b.channels = "ntfy,incidents"
				b.getenv = env(map[string]string{"TEST_INCIDENTS_KEY": "k", "TEST_INCIDENTS_URL": "https://incidents.test"})
				err := b.fire(func() time.Time { return t0.Add(time.Minute) }, b.relay)
				if err == nil || !strings.Contains(err.Error(), "ntfy") || !anyContains(b.to(pdHost), "ntfy") {
					t.Fatalf("missing channel fault: %v, %q", err, b.to(pdHost))
				}
			} else {
				b.fireAt(t, t0.Add(time.Minute))
			}
			d := baselineState(t, b.state)
			checkCorrected(t, d, "ntfy")
			if len(b.to(ntfyHost)) != 0 || slices.Contains(d.Keys, standingKey) || slices.Contains(d.Keys, refusalKey) {
				t.Fatalf("unavailable channel credited with delivery: %v", d.Keys)
			}
			b.channels, b.getenv = "ntfy,incidents", twoChannels()
			b.checkBacklog(t)
		})
	}
}

func (b *baselineRun) checkBacklog(t *testing.T) {
	t.Helper()
	b.fireAt(t, t0.Add(2*time.Hour))
	d := baselineState(t, b.state)
	if !slices.Contains(d.Keys, standingKey) || !slices.Contains(d.Keys, refusalKey) {
		t.Errorf("missing delivery keys after restart: %v", d.Keys)
	}
	b.fireAt(t, t0.Add(2*time.Hour+time.Minute))
	if got := b.to(ntfyHost); len(got) != 2 || count(got, "kill switch is engaged") != 1 || count(got, "order refused") != 1 {
		t.Errorf("want the standing and refusal once each, got %q", got)
	}
}

func TestSavedCorrectionSurvivesStopBeforeDelivery(t *testing.T) {
	b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), delivered{
		Baselines: map[string]time.Time{"ntfy": t0.Add(time.Hour)}})
	stop := &killedAt{state: b.state, left: b.state + ".first", at: 1}
	if err := b.fire(func() time.Time { return t0.Add(time.Minute) }, stop); err != nil {
		t.Fatal(err)
	}
	b.state = stop.left
	d := baselineState(t, b.state)
	checkCorrected(t, d, "ntfy")
	if len(d.Keys) != 0 {
		t.Fatalf("keys before first send: %v", d.Keys)
	}
	b.checkBacklog(t)
}

func TestFutureBaselineRetriesFailedStanding(t *testing.T) {
	for _, when := range []string{"before step", "during correction"} {
		t.Run(when, func(t *testing.T) {
			// Even the first event (t0 minus an hour) is ahead of the stepped clock.
			before, after := t0.Add(time.Hour), t0.Add(-2*time.Hour)
			b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:3]), delivered{
				Baselines: map[string]time.Time{"ntfy": before}})
			failAt, retryAt := before, after
			if when == "during correction" {
				failAt, retryAt = after, before.Add(time.Minute)
			}
			down := &refusingHost{relay: b.relay, host: ntfyHost, down: true}
			if err := b.fire(func() time.Time { return failAt }, down); err == nil || !strings.Contains(err.Error(), "ntfy") {
				t.Fatalf("want a failed standing send, got %v", err)
			}
			d := baselineState(t, b.state)
			if slices.Contains(d.Keys, standingKey) {
				t.Fatal("failed standing counted as delivered")
			}
			if when == "during correction" {
				checkCorrected(t, d, "ntfy")
			}
			b.fireAt(t, retryAt)
			d = baselineState(t, b.state)
			checkCorrected(t, d, "ntfy")
			if !slices.Contains(d.Keys, standingKey) {
				t.Errorf("standing retry not recorded: %v", d.Keys)
			}
			b.fireAt(t, retryAt.Add(time.Minute))
			if got := b.to(ntfyHost); len(got) != 1 || count(got, "kill switch is engaged") != 1 {
				t.Errorf("want one successful standing retry, got %q", got)
			}
		})
	}
}

func TestCorrectionSyncFailureStopsAllDelivery(t *testing.T) {
	for _, stage := range []string{"file", "directory"} {
		t.Run(stage, func(t *testing.T) {
			future, sample := t0.Add(time.Hour), t0.Add(time.Minute)
			original := delivered{Baselines: map[string]time.Time{"ntfy": future, "incidents": sample}}
			channels := "ntfy,incidents"
			if stage == "directory" {
				delete(original.Baselines, "incidents")
				original.Keys = []string{channelKey(receiptChannel("pushover", "expired", t0.Add(-24*time.Hour)), "old")}
				channels += ",pushover" // Also accumulate a missing-secret error.
			}
			b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), original)
			b.channels = channels
			b.getenv = func(key string) string {
				if key == "TI_HEARTBEAT_URL" {
					return "https://heartbeat.test"
				}
				return twoChannels()(key)
			}
			withDurableSync(t)
			failure := errors.New("sync failed")
			var writes int
			syncFile = func(f *os.File) error {
				dir := f.Name() == filepath.Dir(b.state)
				if !dir {
					writes++
					if writes == 1 {
						d := baselineState(t, f.Name())
						checkCorrected(t, d, "ntfy")
						if len(d.Keys) != 0 || !d.Baselines["incidents"].Equal(sample) {
							t.Errorf("first write must include pruning and additions: %+v", d)
						}
					}
				}
				if dir == (stage == "directory") {
					return failure
				}
				return durableSync(f)
			}
			err := b.fire(func() time.Time { return sample }, b.relay)
			if !errors.Is(err, failure) || (stage == "directory" && !strings.Contains(err.Error(), "pushover")) {
				t.Errorf("want the sync error and any earlier channel fault, got %v", err)
			}
			if writes != 1 || len(b.sent) != 0 {
				t.Errorf("want one attempted write and no delivery or heartbeat, got %d and %v", writes, b.sent)
			}
			d := baselineState(t, b.state)
			if stage == "file" {
				if !d.Baselines["ntfy"].Equal(future) || !d.Baselines["incidents"].Equal(sample) || len(d.Keys) != 0 {
					t.Fatalf("original state changed: %+v", d)
				}
				// Restart while the old start time is still ahead.
				syncFile = durableSync
				b.channels, b.getenv = "ntfy", twoChannels()
				b.fireAt(t, sample)
				checkCorrected(t, baselineState(t, b.state), "ntfy")
				if count(b.to(ntfyHost), "order refused") != 1 {
					t.Error("retry lost the refusal")
				}
			} else {
				checkCorrected(t, d, "ntfy")
				if len(d.Keys) != 0 || !d.Baselines["incidents"].Equal(sample) {
					t.Errorf("unexpected replacement after rename: %+v", d)
				}
			}
		})
	}
}

func TestLoadedZeroDeliversStandingBeforeAnyRewrite(t *testing.T) {
	b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:3]), delivered{
		Baselines: map[string]time.Time{"ntfy": {}}})
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if count(b.to(ntfyHost), "kill switch is engaged") == 0 {
			t.Fatal("loaded zero triggered a save before delivery")
		}
		return saved(f)
	}
	b.fireAt(t, t0)
	if !slices.Contains(baselineState(t, b.state).Keys, standingKey) {
		t.Error("standing key missing")
	}
}

func TestOnlyTheFutureChannelReplaysHistory(t *testing.T) {
	sample := t0.Add(time.Minute)
	for _, cutoff := range []time.Time{sample, sample.Add(-time.Second)} {
		b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), delivered{
			Baselines: map[string]time.Time{"ntfy": t0.Add(time.Hour), "incidents": cutoff}})
		b.channels = "ntfy,incidents"
		b.fireAt(t, sample)
		d := baselineState(t, b.state)
		checkCorrected(t, d, "ntfy")
		if !d.Baselines["incidents"].Equal(cutoff) || count(b.to(pdHost), "order refused") != 0 ||
			count(b.to(pdHost), "kill switch is engaged") != 1 || count(b.to(ntfyHost), "order refused") != 1 {
			t.Errorf("cutoff %v: baselines %v, sends %v", cutoff, d.Baselines, b.sent)
		}
	}
}

func TestFutureBaselineNeverPrintsStoredNames(t *testing.T) {
	const secret = "abcdefghijklmnopqrstuvwxyzabcd"
	future := t0.Add(time.Hour)
	b := newBaselineRun(t, haltedEntries(t)[:4], delivered{Baselines: map[string]time.Time{"ntfy": future, secret: future}})
	b.fireAt(t, t0)
	b.fireAt(t, t0.Add(time.Minute))
	d := baselineState(t, b.state)
	checkCorrected(t, d, secret)
	checkCorrected(t, d, "ntfy")
	out := b.out.String()
	if strings.Count(out, "baseline") != 1 || strings.Contains(out, secret) || strings.Contains(out, "ntfy") {
		t.Errorf("want one correction note without names, got %q", out)
	}
}

func TestFutureBaselineFillsGapWithoutResending(t *testing.T) {
	entries := haltedEntries(t)
	later := entries[3]
	later.Envelope.ID, later.Envelope.Sequence = "later", 6
	later.Envelope.EventTime = t0.Add(time.Minute)
	later.Envelope.RecordedAt = later.Envelope.EventTime
	entries = append(entries, later)
	halt := channelKey("ntfy", alertKey(t, entries, report.KindHalted))
	const taken = "ntfy|refusal:later"
	last := t0.Add(2 * time.Minute)
	b := newBaselineRun(t, entries, delivered{
		Keys:      []string{standingKey, taken, halt},
		Sent:      map[string]time.Time{taken: last, halt: last},
		Repeats:   map[string]int{halt: 2},
		Baselines: map[string]time.Time{"ntfy": t0.Add(time.Hour)},
	})
	b.fireAt(t, last.Add(time.Minute))
	b.fireAt(t, last.Add(2*time.Minute))
	d := baselineState(t, b.state)
	if !slices.Contains(d.Keys, refusalKey) || !slices.Contains(d.Keys, standingKey) ||
		!d.Sent[taken].Equal(last) || !d.Sent[halt].Equal(last) || d.Repeats[halt] != 2 {
		t.Errorf("missing refusal or changed delivery history: %+v", d)
	}
	if got := b.to(ntfyHost); len(got) != 1 || count(got, "order refused") != 1 {
		t.Errorf("want only the earlier refusal, got %q", got)
	}
	b.fireAt(t, last.Add(defaultRepeatInterval))
	if got := b.to(ntfyHost); len(got) != 2 || count(got, "engine halted") != 1 || baselineState(t, b.state).Repeats[halt] != 3 {
		t.Errorf("want only the due reminder after the refusal, got %q", got)
	}
}
