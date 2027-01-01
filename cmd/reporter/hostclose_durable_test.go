package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A host step closes an incident only after a save that holds the forget of
// every phone record of it (alerts-and-dashboard.md, "How an issue closes";
// ADR 0019, "Alerting": a page is never withheld).

var errSyntheticDisk = errors.New("synthetic disk fault")

// durableDisk models what survives a power cut for one state file: each
// successful flush of the file's folder copies the bytes of that file, the
// one whose rename the flush follows, and cut restores the last copy. hold
// stops the copying while it answers true; failTemp and failFlush fail the
// temp file's write or the folder's flush while they answer true.
type durableDisk struct {
	path                      string
	copied                    []byte
	hold, failTemp, failFlush func() bool
}

func newDurableDisk(t *testing.T, path string) *durableDisk {
	t.Helper()
	d := &durableDisk{path: path}
	d.copied, _ = os.ReadFile(path)
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if f.Name() == filepath.Dir(d.path) {
			if d.failFlush != nil && d.failFlush() {
				return errSyntheticDisk
			}
			if err := saved(f); err != nil {
				return err
			}
			if d.hold == nil || !d.hold() {
				d.copied, _ = os.ReadFile(d.path)
			}
			return nil
		}
		if strings.HasPrefix(filepath.Base(f.Name()), ".reporter-state-") && d.failTemp != nil && d.failTemp() {
			return errSyntheticDisk
		}
		return saved(f)
	}
	return d
}

// cut restores the file as the last flush left it on disk.
func (d *durableDisk) cut(t *testing.T) {
	t.Helper()
	if d.copied == nil {
		_ = os.Remove(d.path)
		return
	}
	if err := os.WriteFile(d.path, d.copied, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeClockState writes a host clock record holding the given delivery
// keys, the last check and the failure count.
func writeClockState(t *testing.T, path string, keys []string, last *report.ClockCheck, failures int) {
	t.Helper()
	seen, sent := map[string]bool{}, map[string]time.Time{}
	for _, k := range keys {
		seen[k] = true
		sent[k] = last.At
	}
	raw, err := json.Marshal(hostClock{delivered: deliveredOf(seen, sent, map[string]int{}, nil), Last: last, Failures: failures})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// clockSenders are a phone channel and the issue tracker, which can close.
func clockSenders() (*policyRecorder, *gatewayIntentSender) {
	return &policyRecorder{channel: "ntfy"}, &gatewayIntentSender{policyRecorder: policyRecorder{channel: issuesChannel}}
}

const syntheticHost = "synthetic-host"

// clockDeliveredKeys are the records of a clock alert sent on ntfy and the
// issue tracker.
func clockDeliveredKeys() []string {
	key := report.ClockDriftKey(syntheticHost)
	return []string{channelKey("ntfy", key), channelKey(issuesChannel, key)}
}

// failTwiceAfter runs two failing checks one timer period apart after at.
func failTwiceAfter(t *testing.T, path string, check standInCheck, senders []sender, at time.Time) {
	t.Helper()
	check.fail(clockFailure)
	for i := 1; i <= 2; i++ {
		now := at.Add(time.Duration(i) * 5 * time.Minute)
		if _, err := clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return now }, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAClockCloseWaitsForADurableForget(t *testing.T) {
	now := t0.Add(time.Hour)
	t.Run("a Pushover emergency waits for the retry after a failed flush and a cut", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		key := report.ClockDriftKey(syntheticHost)
		at := now.Add(-5 * time.Minute)
		phone := channelKey("pushover", key)
		receipt := channelKey(receiptChannel("pushover", "synthetic-active", at)+":"+string(report.CapitalSafety), key)
		writeClockState(t, path, append(clockDeliveredKeys(), phone, receipt), &report.ClockCheck{At: at, Output: clockFailure}, 2)
		ntfy, tracker := clockSenders()
		push := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}
		senders := []sender{ntfy, push, tracker}
		check := newStandInCheck(t)
		d := newDurableDisk(t, path)
		d.failFlush = func() bool { return true }
		if _, err := clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return now }, time.Hour); !errors.Is(err, errSyntheticDisk) {
			t.Fatalf("got %v, want the failed pre-close flush", err)
		}
		if len(push.cancelled) != 0 || len(tracker.resolutions) != 0 {
			t.Fatal("cancelled the emergency or closed the issue before the forget was durable")
		}
		d.cut(t)
		d.failFlush = nil
		// Keep only what was durable before the cancel (ADR 0019, "Alerting";
		// alerts-and-dashboard.md, "How an issue closes").
		d.hold = func() bool { return len(push.cancelled) > 0 }
		retry := now.Add(5 * time.Minute)
		if _, err := clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return retry }, time.Hour); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(push.cancelled, []string{"synthetic-active"}) || !slices.Equal(tracker.resolutions, []string{key}) {
			t.Fatal("want exactly one cancellation of the original emergency and one issue close on retry")
		}
		d.cut(t)
		d.hold = nil
		h, err := loadHostClock(path)
		if err != nil || h.Last == nil || !h.Last.Passed || slices.Contains(h.Keys, phone) ||
			!slices.Contains(h.Keys, receipt) || !slices.Contains(h.Keys, "cancel:"+receipt) {
			t.Fatalf("want a saved pass with the phone forgotten and its cancel queued before cancellation, load error %v", err)
		}
		failTwiceAfter(t, path, check, senders, retry)
		if len(push.alerts) != 1 || len(tracker.alerts) != 1 || len(push.cancelled) != 1 {
			t.Fatalf("got %d Pushover pages, %d tracker alerts and %d cancels, want 1 each", len(push.alerts), len(tracker.alerts), len(push.cancelled))
		}
	})
	t.Run("a fresh passing check cut after its save pages a recurrence", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		writeClockState(t, path, clockDeliveredKeys(), &report.ClockCheck{At: now.Add(-10 * time.Minute), Output: clockFailure}, 2)
		ntfy, tracker := clockSenders()
		check := newStandInCheck(t)
		d := newDurableDisk(t, path)
		d.hold = func() bool { return len(tracker.resolutions) > 0 }
		if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy, tracker}, nil, func() time.Time { return now }, time.Hour); err != nil {
			t.Fatal(err)
		}
		d.cut(t)
		failTwiceAfter(t, path, check, []sender{ntfy, tracker}, now)
		if len(ntfy.alerts) != 1 {
			t.Fatalf("ntfy got %d pages after a recurrence, want 1", len(ntfy.alerts))
		}
	})
	t.Run("a reused check whose pre-close save fails closes nothing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		writeClockState(t, path, clockDeliveredKeys(), &report.ClockCheck{At: now.Add(-time.Minute), Passed: true}, 0)
		ntfy, tracker := clockSenders()
		check := newStandInCheck(t)
		d := newDurableDisk(t, path)
		d.failFlush = func() bool { return true }
		if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy, tracker}, nil, func() time.Time { return now }, time.Hour); err == nil || !strings.Contains(err.Error(), "write state") {
			t.Fatalf("got %v, want the failed save", err)
		}
		if len(tracker.resolutions) != 0 || check.runs() != 0 {
			t.Fatalf("resolved %v and ran %d checks, want no close and the check reused", tracker.resolutions, check.runs())
		}
	})
	t.Run("a reused check cut after its close pages a recurrence", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		writeClockState(t, path, clockDeliveredKeys(), &report.ClockCheck{At: now.Add(-time.Minute), Passed: true}, 0)
		ntfy, tracker := clockSenders()
		check := newStandInCheck(t)
		d := newDurableDisk(t, path)
		d.hold = func() bool { return len(tracker.resolutions) > 0 }
		if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy, tracker}, nil, func() time.Time { return now }, time.Hour); err != nil {
			t.Fatal(err)
		}
		d.cut(t)
		failTwiceAfter(t, path, check, []sender{ntfy, tracker}, now)
		if len(ntfy.alerts) != 1 {
			t.Fatalf("ntfy got %d pages after a recurrence, want 1", len(ntfy.alerts))
		}
	})
	t.Run("a prune save that works does not let a failed check save close", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		expired := channelKey(receiptChannel("pushover", "synthetic-receipt", now.Add(-24*time.Hour)), "other-alert")
		writeClockState(t, path, append(clockDeliveredKeys(), expired), &report.ClockCheck{At: now.Add(-10 * time.Minute), Output: clockFailure}, 2)
		ntfy, tracker := clockSenders()
		check := newStandInCheck(t)
		d := newDurableDisk(t, path)
		writes := 0
		d.failTemp = func() bool { writes++; return writes == 2 }
		if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy, tracker}, nil, func() time.Time { return now }, time.Hour); err == nil {
			t.Fatal("want the failed check save reported")
		}
		if writes < 2 || len(tracker.resolutions) != 0 {
			t.Fatalf("%d writes, resolved %v: want the prune and check saves and no close", writes, tracker.resolutions)
		}
	})
}

// gatewayDurableSenders are a phone channel and an incidents channel, which
// can close.
func gatewayDurableSenders() (*policyRecorder, *gatewayIntentSender) {
	return &policyRecorder{channel: "ntfy"}, &gatewayIntentSender{policyRecorder: policyRecorder{channel: "incidents"}}
}

// pagedGatewayOutage pages a logged-out Gateway on both channels at 9:10.
func pagedGatewayOutage(t *testing.T) (standInGateway, string, *policyRecorder, *gatewayIntentSender) {
	t.Helper()
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	g.logout()
	g.unit(0, "active", "running")
	ntfy, incidents := gatewayDurableSenders()
	for _, at := range []time.Time{tuesday(9, 0), tuesday(9, 10)} {
		if err := gatewaySaveStep(t, g, path, at, nil, ntfy, incidents); err != nil {
			t.Fatal(err)
		}
	}
	if len(ntfy.alerts) != 1 || len(incidents.alerts) != 1 {
		t.Fatalf("opening pages: ntfy %d, incidents %d", len(ntfy.alerts), len(incidents.alerts))
	}
	g.login(tuesday(9, 15))
	return g, path, ntfy, incidents
}

func TestAGatewayCloseWaitsForADurableForget(t *testing.T) {
	t.Run("a recovery whose pre-close flush fails closes nothing", func(t *testing.T) {
		g, path, ntfy, incidents := pagedGatewayOutage(t)
		d := newDurableDisk(t, path)
		d.failFlush = func() bool { return true }
		if err := gatewaySaveStep(t, g, path, tuesday(9, 20), nil, ntfy, incidents); !errors.Is(err, errSyntheticDisk) {
			t.Fatalf("got %v, want the failed save", err)
		}
		if len(incidents.resolutions) != 0 {
			t.Fatalf("resolved %v before a durable forget", incidents.resolutions)
		}
	})
	t.Run("a failed post-close save then a logged-in Gateway opens no outage", func(t *testing.T) {
		g, path, ntfy, incidents := pagedGatewayOutage(t)
		d := newDurableDisk(t, path)
		d.failTemp = func() bool { return len(incidents.resolutions) > 0 }
		if err := gatewaySaveStep(t, g, path, tuesday(9, 20), nil, ntfy, incidents); !errors.Is(err, errSyntheticDisk) {
			t.Fatalf("got %v, want the failed post-close save", err)
		}
		d.failTemp = nil
		if err := gatewaySaveStep(t, g, path, tuesday(9, 25), nil, ntfy, incidents); err != nil {
			t.Fatal(err)
		}
		if len(ntfy.alerts) != 1 || len(incidents.alerts) != 1 || len(incidents.resolutions) != 2 {
			t.Fatalf("ntfy %d, incidents %d pages, resolutions %v: want no outage and one re-resolve", len(ntfy.alerts), len(incidents.alerts), incidents.resolutions)
		}
	})
	t.Run("a cut after the close then a new logout pages after the grace", func(t *testing.T) {
		g, path, ntfy, incidents := pagedGatewayOutage(t)
		d := newDurableDisk(t, path)
		d.hold = func() bool { return len(incidents.resolutions) > 0 }
		if err := gatewaySaveStep(t, g, path, tuesday(9, 20), nil, ntfy, incidents); err != nil {
			t.Fatal(err)
		}
		d.cut(t)
		g.ibc(stamp(tuesday(9, 15), ibcCompleted), stamp(tuesday(9, 25), ibcRefused))
		if err := gatewaySaveStep(t, g, path, tuesday(9, 26), nil, ntfy, incidents); err != nil {
			t.Fatal(err)
		}
		if len(ntfy.alerts) != 1 {
			t.Fatalf("ntfy got %d pages inside the grace, want the first only", len(ntfy.alerts))
		}
		if err := gatewaySaveStep(t, g, path, tuesday(9, 37), nil, ntfy, incidents); err != nil {
			t.Fatal(err)
		}
		if len(ntfy.alerts) != 2 {
			t.Fatalf("ntfy got %d pages after the grace, want the new outage paged", len(ntfy.alerts))
		}
	})
}
