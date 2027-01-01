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

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Each sample loads the record afresh, as a firing after the hook does
// (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
type recoveryBench struct {
	path, unit, key string
	systemd         standInSystemd
	at              time.Time
	senders         []sender
	aside           []channelFault
	policy          *pagingPolicy
	clock, window   func() time.Time
	note            func(string)
}

func newRecoveryBench(t *testing.T, unit string, at time.Time) *recoveryBench {
	t.Helper()
	return &recoveryBench{path: filepath.Join(t.TempDir(), "unit-failures.json"), unit: unit,
		key: report.UnitFailedKey(unit, firstRun), systemd: newStandInSystemd(t), at: at, policy: &pagingPolicy{session: true}}
}

func (b *recoveryBench) load(t *testing.T) *unitState {
	t.Helper()
	seen, sent, repeats, baselines, err := loadUnitRecord(b.path)
	if err != nil {
		t.Fatal(err)
	}
	return &unitState{path: b.path, seen: seen, sent: sent, repeats: repeats, baselines: baselines}
}

func (b *recoveryBench) missedHook(t *testing.T) {
	t.Helper()
	r := &flakyRelay{relay: &relay{sent: map[string][]string{}}, failHost: "*"}
	err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), b.at, b.unit)
	if err == nil || !strings.Contains(err.Error(), "ntfy") || !strings.Contains(err.Error(), "incidents") {
		t.Fatalf("both hook sends must fail, got %v", err)
	}
	u := b.load(t)
	if !u.sent[channelKey("observed", b.key)].Equal(b.at) || deliveredAnywhere(u.seen, b.key) {
		t.Fatalf("hook state = %v %v", u.seen, u.sent)
	}
}

func (b *recoveryBench) sample(at time.Time, sample unitSample) error {
	soft, hard := unitStep(b.path, []string{b.unit}, nil, map[string]unitSample{b.unit: sample}, at, b.systemd.journalctl(), nil,
		b.senders, b.aside, at, b.clock, sessionNear(at), time.Hour, b.window, nil, b.note, b.policy)
	return errors.Join(soft, hard)
}

func (b *recoveryBench) well(at time.Time) error {
	return b.sample(at, unitSample{state: "active"})
}

func (b *recoveryBench) checkKept(t *testing.T, over bool) {
	t.Helper()
	u := b.load(t)
	if !u.sent[channelKey("observed", b.key)].Equal(b.at) || episodeOver(u, b.unit, firstRun) != over {
		t.Fatalf("want original observation, over=%v, got %v %v", over, u.sent, u.repeats)
	}
}

func (b *recoveryBench) checkClosed(t *testing.T) {
	t.Helper()
	u := b.load(t)
	if _, ok := unitRecords(u, b.unit)[firstRun]; ok || episodeOver(u, b.unit, firstRun) || !handledRun(u, b.unit, firstRun) {
		t.Fatalf("want only handled history for the first run, got %v %v %v", u.seen, u.sent, u.repeats)
	}
}

func TestAnUndeliveredFailureIsPagedOnceWhenItRecovers(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	r := &relay{sent: map[string][]string{}}
	for _, dt := range []time.Duration{time.Minute, 2 * time.Minute} {
		if err := firing(t, r, filepath.Dir(b.path), b.systemd, b.at.Add(dt), b.unit); err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{ntfyHost, pdHost} {
			if n := count(r.to(host), b.unit+" failed and recovered"); n != 1 {
				t.Errorf("%s after %v: %d recovery pages", host, dt, n)
			}
		}
		if n := count(r.to(pdHost), `"event_action":"resolve"`); n != 1 {
			t.Errorf("after %v: %d closes", dt, n)
		}
		b.checkClosed(t)
	}
}

func TestARecoveryPageNoChannelTookIsKeptAndRetried(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	r := &flakyRelay{relay: &relay{sent: map[string][]string{}}, failHost: "*", failBody: b.unit}
	at := b.at.Add(time.Minute)
	out, err := b.fire(t, r, at, at, "ntfy,incidents")
	if err == nil || !strings.Contains(err.Error(), "ntfy:") || !strings.Contains(err.Error(), "incidents:") || len(r.to(recoveryHeartbeat)) != 0 {
		t.Fatalf("want both hard errors without a ping, got %v, pings %v, output %s", err, r.to(recoveryHeartbeat), out)
	}
	b.checkKept(t, true)
	var order []string
	for _, channel := range []string{"ntfy", "incidents"} {
		b.senders = append(b.senders, &recoverySender{policyRecorder: policyRecorder{channel: channel}, onSend: func(a report.Alert) error {
			order = append(order, a.Key)
			if (a.Key == b.key) != strings.HasSuffix(a.Title, "failed and recovered") {
				t.Errorf("wrong page for %s: %s", a.Key, a.Title)
			}
			return nil
		}})
	}
	for _, dt := range []time.Duration{2 * time.Minute, 3 * time.Minute} {
		if err := b.sample(b.at.Add(dt), unitSample{failed: true, invocation: secondRun}); err != nil {
			t.Fatal(err)
		}
	}
	next := report.UnitFailedKey(b.unit, secondRun)
	if !slices.Equal(order, []string{next, next, b.key, b.key}) {
		t.Fatalf("delivery order: %v", order)
	}
	b.checkClosed(t)
}

type recoverySender struct {
	policyRecorder
	onSend func(report.Alert) error
}

func (s *recoverySender) send(a report.Alert, repeat int) error {
	if err := s.onSend(a); err != nil {
		return err
	}
	return s.policyRecorder.send(a, repeat)
}

const recoveryHeartbeat = "heartbeat.test"

func (b *recoveryBench) fire(t *testing.T, r http.RoundTripper, sample, delivery time.Time, channels string, extra ...string) (string, error) {
	t.Helper()
	dir := filepath.Dir(b.path)
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", channels,
		"-units", lockUnit, "-systemctl", b.systemd.systemctl(), "-journalctl", b.systemd.journalctl()}
	getenv := withSettings(map[string]string{"TI_HEARTBEAT_URL": "https://" + recoveryHeartbeat + "/ping", "INVOCATION_ID": secondRun,
		"TI_ESCALATE_AFTER": "session", "TI_REPORTER_CONFIG": filepath.Join(dir, "reporter.env"), "TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "windows.json")}, withPushover)
	first := true
	clock := func() time.Time {
		if first {
			first = false
			return sample
		}
		return delivery
	}
	var out bytes.Buffer
	err := run(withPassingClock(t, append(args, extra...)), getenv, clock, &out, &http.Client{Transport: r})
	return out.String(), err
}

// A resolve-only job whose failure page no channel took gets its first page
// when it is seen inactive, once; a repeat sample sends none. A phone key
// with no delivery stamp counts as owed, not delivered (ADR 0019, "Alerting").
func TestAResolveOnlyJobGetsItsFirstPageAtRecovery(t *testing.T) {
	b := newRecoveryBench(t, dataJob, lockSaturday)
	b.missedHook(t)
	b.systemd.state(dataJob, "inactive")
	r := &relay{sent: map[string][]string{}}
	for _, dt := range []time.Duration{time.Minute, 2 * time.Minute} {
		when := b.at.Add(dt)
		if out, err := b.fire(t, r, when, when, "ntfy,incidents", "-resolve-units", dataJob); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if n := count(r.to(ntfyHost), dataJob+" failed and recovered"); n != 1 {
			t.Fatalf("after %v: %d recovery pages on ntfy", dt, n)
		}
	}
	b.checkClosed(t)
}

// An unstamped phone key is a retained record, not proof of delivery: the
// page stays owed (alerts-and-dashboard.md, "Paging invariant").
func TestAnUnstampedPhoneKeyLeavesThePageOwed(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	u := b.load(t)
	u.seen[channelKey("ntfy", b.key)] = true
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	r := &relay{sent: map[string][]string{}}
	if err := firing(t, r, filepath.Dir(b.path), b.systemd, b.at.Add(time.Minute), b.unit); err != nil {
		t.Fatal(err)
	}
	if n := count(r.to(ntfyHost), b.unit+" failed and recovered"); n != 1 {
		t.Fatalf("%d recovery pages on ntfy: %v", n, r.to(ntfyHost))
	}
}

func TestAnExpiredReceiptDoesNotEraseAnOwedEpisode(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	u := b.load(t)
	receipt := receiptKey("old", b.at, b.key)
	u.seen[receipt], u.seen["cancel:"+receipt] = true, true
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	late := b.at.Add(pushoverExpire + receiptMargin + time.Minute)
	if err := withUnitState(b.path, late, func(*unitState) error { return nil }); err != nil {
		t.Fatal(err)
	}
	u = b.load(t)
	if len(u.seen) != 0 {
		t.Fatalf("expired receipt survived: %v", u.seen)
	}
	b.checkKept(t, false)
	n := &policyRecorder{channel: "ntfy"}
	b.senders = []sender{n}
	if err := b.well(late.Add(time.Minute)); err != nil || len(n.alerts) != 1 || !strings.HasSuffix(n.alerts[0].Title, "failed and recovered") {
		t.Fatalf("reload: %v %v", err, n.alerts)
	}
	b.checkClosed(t)
}

func TestARecoveryPageIsNotWithheldByAFailedSave(t *testing.T) {
	for _, tc := range []string{"first file", "every file", "directory", "delivery callback"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			b.missedHook(t)
			tracker := &gatewayIntentSender{policyRecorder: policyRecorder{channel: issuesChannel}}
			b.senders = []sender{tracker}
			fault := errors.New("recovery flush failed")
			withDurableSync(t)
			var interrupted []byte
			failed := false
			syncFile = func(f *os.File) error {
				dir := f.Name() == filepath.Dir(b.path)
				switch {
				case tc == "every file" && !dir,
					tc == "first file" && !dir && !failed,
					tc == "directory" && dir && !failed:
				case tc == "delivery callback" && !dir && len(tracker.alerts) == 1 && !failed:
					interrupted = readBytes(t, b.path)
				default:
					return durableSync(f)
				}
				failed = true
				return fault
			}
			tries := 1
			if tc == "every file" {
				tries = 2
			}
			for i := 1; i <= tries; i++ {
				err := b.well(b.at.Add(time.Duration(i) * time.Minute))
				if !errors.Is(err, fault) || len(tracker.alerts) != i {
					t.Fatalf("attempt %d: error %v, pages %v", i, err, tracker.alerts)
				}
				a := tracker.alerts[i-1]
				if tc != "delivery callback" {
					if len(tracker.resolutions) > 0 || !strings.HasPrefix(a.Title, report.StateNotSavedTitle) || !strings.HasSuffix(a.Body, unitRecordUnsavedNote) || !strings.HasSuffix(a.PublicBody, unitRecordUnsavedNote) {
						t.Fatalf("failed marker save: closes %v, page %+v", tracker.resolutions, a)
					}
					if tc != "every file" {
						b.checkKept(t, true)
						if b.load(t).sent[channelKey(issuesChannel, b.key)].IsZero() {
							t.Fatal("missing delivery stamp")
						}
					}
				}
			}
			syncFile = durableSync
			want := 1
			if tc == "every file" {
				want = tries + 1
			}
			if err := b.well(b.at.Add(3 * time.Minute)); err != nil || len(tracker.alerts) != want || len(tracker.resolutions) != 1 {
				t.Fatalf("reload: %v, pages %d, closes %v", err, len(tracker.alerts), tracker.resolutions)
			}
			b.checkClosed(t)
			if tc == "delivery callback" {
				// Replay the disk image before finish could repair the
				// callback save (ADR 0019, "Alerting").
				b.path = filepath.Join(t.TempDir(), "interrupted.json")
				if err := os.WriteFile(b.path, interrupted, 0o600); err != nil {
					t.Fatal(err)
				}
				b.checkKept(t, true)
				if err := b.well(b.at.Add(4 * time.Minute)); err != nil || len(tracker.alerts) != 2 {
					t.Fatalf("interrupted reload: %v %v", err, tracker.alerts)
				}
				b.checkClosed(t)
			}
		})
	}
}

func TestRecoveryReusedInvocationKeepsBothObligations(t *testing.T) {
	for _, tc := range []string{"failed fresh page", "successful fresh page", "hook"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			b.missedHook(t)
			u := b.load(t)
			u.repeats[recoveredKey(b.key)] = 1
			if err := u.record(); err != nil {
				t.Fatal(err)
			}
			at := b.at.Add(time.Hour)
			if tc == "hook" {
				r := &flakyRelay{relay: &relay{sent: map[string][]string{}}, failHost: "*", failBody: "episode has since ended"}
				err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), at, b.unit)
				if err == nil || count(r.to(ntfyHost), b.unit+" failed") != 1 {
					t.Errorf("hook: %v, pages %v", err, r.to(ntfyHost))
				}
			} else {
				var attempted []report.Alert
				b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(a report.Alert) error {
					attempted = append(attempted, a)
					if tc == "successful fresh page" && a.Severity == report.Urgent {
						return nil
					}
					return errors.New("unavailable")
				}}}
				err := b.sample(at, unitSample{failed: true, invocation: firstRun})
				if err == nil || len(attempted) != 2 || attempted[0].Severity != report.Urgent || attempted[1].Key != b.key || attempted[1].Severity != report.Routine {
					t.Errorf("reopen: %v, attempts %d", err, len(attempted))
				}
			}
			b.checkKept(t, true)
			if u := b.load(t); !episodeOpen(u, b.unit) || !owesPage(u, b.key) {
				t.Fatalf("lost episode: %v, %v", u.sent, u.repeats)
			}
			n := &policyRecorder{channel: "ntfy"}
			b.senders = []sender{n}
			want := 1
			if tc == "failed fresh page" {
				want = 2
			}
			if err := b.well(at.Add(time.Minute)); err != nil || len(n.alerts) != want {
				t.Fatalf("reload: %v, pages %v", err, n.alerts)
			}
			b.checkClosed(t)
		})
	}
}

// A recovery no channel took leaves its run handled; a later failure of the
// same invocation, sampled or hooked, still pages while that recovery is
// owed: a repeated page, never one silently dropped (alerts-and-dashboard.md,
// "Maintenance windows").
func TestAReusedInvocationPagesAfterAnUndeliveredRealRecovery(t *testing.T) {
	for _, tc := range []string{"sample", "hook"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			b.missedHook(t)
			down := &recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(report.Alert) error { return errors.New("unavailable") }}
			b.senders = []sender{down}
			if err := b.well(b.at.Add(time.Minute)); err == nil {
				t.Fatal("want the undelivered recovery's error")
			}
			if u := b.load(t); !handledRun(u, b.unit, firstRun) || !owedRecovery(u, b.unit, firstRun) {
				t.Fatalf("want a handled run with an owed recovery, got %v %v", u.sent, u.repeats)
			}
			at := b.at.Add(time.Hour)
			if tc == "hook" {
				r := &flakyRelay{relay: &relay{sent: map[string][]string{}}}
				if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), at, b.unit); err != nil {
					t.Fatal(err)
				}
				pages := r.to(ntfyHost)
				if n := count(pages, b.unit+" failed") - count(pages, "failed and recovered"); n != 1 {
					t.Fatalf("want the new failure paged once, got %d: %v", n, pages)
				}
				return
			}
			var urgent int
			b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(a report.Alert) error {
				if a.Severity == report.Urgent {
					urgent++
				}
				return nil
			}}}
			_ = b.sample(at, unitSample{failed: true, invocation: firstRun})
			if urgent != 1 {
				t.Fatalf("want the new failure paged once, got %d", urgent)
			}
		})
	}
}

// An earlier failed save in the firing does not hold back the close of an
// episode whose page was delivered and whose recovery marker saved: only this
// resolution's own saves gate its close (ADR 0019, "Alerting").
func TestAnEarlierFailedSaveDoesNotHoldBackADeliveredClose(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	r := &flakyRelay{relay: &relay{sent: map[string][]string{}}}
	if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), b.at, b.unit); err != nil {
		t.Fatal(err)
	}
	u := b.load(t)
	if owesPage(u, b.key) {
		t.Fatalf("want a delivered page, got %v", u.sent)
	}
	u.unsaved = true
	n := &policyRecorder{channel: "ntfy"}
	if err := resolveKey(u, b.unit, firstRun, b.systemd.journalctl(), nil, []sender{n}, nil, b.at.Add(time.Minute), time.Hour, b.policy); err != nil {
		t.Fatal(err)
	}
	if _, ok := unitRecords(b.load(t), b.unit)[firstRun]; ok {
		t.Fatalf("close skipped for an earlier unrelated save failure: %v", b.load(t).sent)
	}
}

type recoveryTracker struct{ recoverySender }

func (recoveryTracker) tracksIssues() {}

// An issue tracker's answer to a recovery page does not discharge it: an
// already open issue takes it without posting anything, so with every phone
// down the page stays owed and the episode kept (ADR 0019, "Alerting").
func TestAnIssueTrackerDoesNotDischargeARecoveryPage(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	b.senders = []sender{
		&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(report.Alert) error { return errors.New("unavailable") }},
		&recoveryTracker{recoverySender{policyRecorder: policyRecorder{channel: "incidents"}, onSend: func(report.Alert) error { return nil }}},
	}
	if err := b.well(b.at.Add(time.Minute)); err == nil {
		t.Fatal("want an error: no phone took the recovery page")
	}
	if u := b.load(t); !owesPage(u, b.key) {
		t.Fatalf("issue tracker discharged the recovery page: %v", u.sent)
	}
	b.checkKept(t, true)
}

// A unit newly failed is paged before any earlier unit's owed recovery page,
// so a channel that gives out during the step has tried the failure first
// (alerts-and-dashboard.md, "Paging invariant").
func TestANewFailureIsPagedBeforeAnOwedRecovery(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	other := "ti-engine@momentum.service"
	var order []report.Alert
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(a report.Alert) error {
		order = append(order, a)
		return nil
	}}}
	at := b.at.Add(time.Minute)
	soft, hard := unitStep(b.path, []string{lockUnit, other}, nil,
		map[string]unitSample{lockUnit: {state: "active"}, other: {failed: true, invocation: secondRun}}, at, b.systemd.journalctl(), nil,
		b.senders, nil, at, nil, sessionNear(at), time.Hour, nil, nil, nil, b.policy)
	if err := errors.Join(soft, hard); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0].Key != report.UnitFailedKey(other, secondRun) || order[1].Key != b.key {
		t.Fatalf("want the new failure first, then the recovery, got %v", order)
	}
}

// A reused invocation whose fresh page no channel took stays paged after the
// old episode's recovery is delivered: the handled run names the new open
// episode, so a later failed sample still pages it (alerts-and-dashboard.md,
// "Paging invariant").
func TestAReusedInvocationKeepsPagingAfterTheOldRecoveryIsDelivered(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(report.Alert) error { return errors.New("unavailable") }}}
	if err := b.well(b.at.Add(time.Minute)); err == nil {
		t.Fatal("want the undelivered recovery's error")
	}
	at := b.at.Add(time.Hour)
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(a report.Alert) error {
		if a.Severity == report.Urgent {
			return errors.New("unavailable")
		}
		return nil
	}}}
	if err := b.sample(at, unitSample{failed: true, invocation: firstRun}); err == nil {
		t.Fatal("want the fresh page's error")
	}
	if u := b.load(t); !handledRun(u, b.unit, firstRun) || owedRecovery(u, b.unit, firstRun) || !episodeOpen(u, b.unit) {
		t.Fatalf("want the old recovery delivered and the new episode open: %v %v", u.sent, u.repeats)
	}
	var urgent int
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(a report.Alert) error {
		if a.Severity == report.Urgent {
			urgent++
		}
		return nil
	}}}
	if err := b.sample(at.Add(time.Hour), unitSample{failed: true, invocation: firstRun}); err != nil || urgent != 1 {
		t.Fatalf("want the open episode paged once: %v, urgent %d", err, urgent)
	}
}

// A later run recorded in an episode whose recovery no channel took is
// handled with it, yet a new failure naming that run still pages while the
// recovery is owed (alerts-and-dashboard.md, "Paging invariant").
func TestALaterRunOfAnOwedEpisodePagesWhenItFailsAgain(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(report.Alert) error { return errors.New("unavailable") }}}
	_ = b.sample(b.at.Add(time.Minute), unitSample{failed: true, invocation: secondRun})
	if err := b.well(b.at.Add(2 * time.Minute)); err == nil {
		t.Fatal("want the undelivered recovery's error")
	}
	if u := b.load(t); !handledRun(u, b.unit, secondRun) || !owedRecovery(u, b.unit, firstRun) {
		t.Fatalf("want a handled later run of an owed episode: %v %v", u.sent, u.repeats)
	}
	var urgent int
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(a report.Alert) error {
		if a.Severity == report.Urgent {
			urgent++
		}
		return nil
	}}}
	if err := b.sample(b.at.Add(time.Hour), unitSample{failed: true, invocation: secondRun}); err != nil || urgent != 1 {
		t.Fatalf("want the later run's failure paged once: %v, urgent %d", err, urgent)
	}
}

// A resolve-only job's failed sample naming a handled run whose recovery no
// channel took still pages the failure: the run is not taken for a stale
// repeat while its page is owed (alerts-and-dashboard.md, "Paging invariant").
func TestAResolveOnlyFailureOfAnOwedRunPages(t *testing.T) {
	const job = "ti-data.service"
	b := newRecoveryBench(t, job, lockSaturday)
	step := func(at time.Time, s unitSample) error {
		soft, hard := unitStep(b.path, nil, []string{job}, map[string]unitSample{job: s}, at, b.systemd.journalctl(), nil,
			b.senders, nil, at, nil, sessionNear(at), time.Hour, b.window, func(string) (unitSample, error) { return s, nil }, nil, b.policy)
		return errors.Join(soft, hard)
	}
	b.missedHook(t)
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(report.Alert) error { return errors.New("unavailable") }}}
	if err := step(b.at.Add(time.Minute), unitSample{state: "active"}); err == nil {
		t.Fatal("want the undelivered recovery's error")
	}
	if u := b.load(t); !handledRun(u, job, firstRun) || !owedRecovery(u, job, firstRun) {
		t.Fatalf("want a handled run with an owed recovery: %v %v", u.sent, u.repeats)
	}
	var failed int
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(a report.Alert) error {
		if !report.IsUnitFailedRecovered(a) {
			failed++
		}
		return nil
	}}}
	_ = step(b.at.Add(time.Hour), unitSample{failed: true, invocation: firstRun})
	if failed != 1 {
		t.Fatalf("want the failure paged once, got %d", failed)
	}
}

// A hook with no working channel still records the failure it was given,
// so a recovery before the next firing pages it then (alerts-and-dashboard.md,
// "Paging invariant").
func TestAHookWithNoChannelKeepsTheFailureForItsRecovery(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	r := &flakyRelay{relay: &relay{sent: map[string][]string{}}}
	if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), b.at, b.unit, "-channel", "nosuch"); err == nil {
		t.Fatal("want the channel error")
	}
	n := &policyRecorder{channel: "ntfy"}
	b.senders = []sender{n}
	if err := b.well(b.at.Add(time.Minute)); err != nil || len(n.alerts) != 1 || !report.IsUnitFailedRecovered(n.alerts[0]) {
		t.Fatalf("want the recovery paged once: %v, %v", err, n.alerts)
	}
}

// A hook with no working channel, given a reused invocation whose old
// recovery is still owed, records the new failure under its own time key, so
// a recovery before the next firing pages both (alerts-and-dashboard.md,
// "Paging invariant").
func TestAHookWithNoChannelKeepsAReusedFailureOfAnOwedEpisode(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	b.senders = []sender{&recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(report.Alert) error { return errors.New("unavailable") }}}
	if err := b.well(b.at.Add(time.Minute)); err == nil {
		t.Fatal("want the undelivered recovery's error")
	}
	r := &flakyRelay{relay: &relay{sent: map[string][]string{}}}
	if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), b.at.Add(time.Hour), b.unit, "-channel", "nosuch"); err == nil {
		t.Fatal("want the channel error")
	}
	n := &policyRecorder{channel: "ntfy"}
	b.senders = []sender{n}
	if err := b.well(b.at.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	recovered := map[string]bool{}
	for _, a := range n.alerts {
		if report.IsUnitFailedRecovered(a) {
			recovered[a.Key] = true
		}
	}
	if len(recovered) != 2 {
		t.Fatalf("want the old and the new failure's recoveries paged, got %v", n.alerts)
	}
}

// A hook with no working channel, given a later run of an open episode,
// records that run, so a healthy sample read before the hook cannot end the
// episode (alerts-and-dashboard.md, "Maintenance windows": a run failed at or
// after the sample keeps its episode open).
func TestAHookWithNoChannelRecordsALaterRunOfAnOpenEpisode(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	r := &flakyRelay{relay: &relay{sent: map[string][]string{}}}
	if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, secondRun), b.at.Add(2*time.Minute), b.unit, "-channel", "nosuch"); err == nil {
		t.Fatal("want the channel error")
	}
	sampled, at := b.at.Add(time.Minute), b.at.Add(3*time.Minute)
	n := &policyRecorder{channel: "ntfy"}
	well := unitSample{state: "active"}
	soft, hard := unitStep(b.path, []string{b.unit}, nil, map[string]unitSample{b.unit: well}, sampled, b.systemd.journalctl(), nil,
		[]sender{n}, nil, at, nil, sessionNear(at), time.Hour, nil, nil, nil, b.policy)
	if err := errors.Join(soft, hard); err != nil {
		t.Fatal(err)
	}
	if u := b.load(t); !episodeOpen(u, b.unit) || len(n.alerts) != 0 {
		t.Fatalf("a sample older than the hook's run ended the episode: %v %v %v", u.sent, u.repeats, n.alerts)
	}
}

// A hook with no working channel, given a later run its open episode already
// recorded, advances that run's latest failure time, so a healthy sample read
// before this hook cannot end the episode (alerts-and-dashboard.md,
// "Maintenance windows": a run failed at or after the sample keeps its episode
// open).
func TestAHookWithNoChannelAdvancesARecordedLaterRun(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	r := &flakyRelay{relay: &relay{sent: map[string][]string{}}}
	for _, at := range []time.Time{b.at.Add(2 * time.Minute), b.at.Add(10 * time.Minute)} {
		if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, secondRun), at, b.unit, "-channel", "nosuch"); err == nil {
			t.Fatal("want the channel error")
		}
	}
	sampled, at := b.at.Add(5*time.Minute), b.at.Add(11*time.Minute)
	n := &policyRecorder{channel: "ntfy"}
	well := unitSample{state: "active"}
	soft, hard := unitStep(b.path, []string{b.unit}, nil, map[string]unitSample{b.unit: well}, sampled, b.systemd.journalctl(), nil,
		[]sender{n}, nil, at, nil, sessionNear(at), time.Hour, nil, nil, nil, b.policy)
	if err := errors.Join(soft, hard); err != nil {
		t.Fatal(err)
	}
	if u := b.load(t); !episodeOpen(u, b.unit) || len(n.alerts) != 0 {
		t.Fatalf("a sample older than the hook's run ended the episode: %v %v %v", u.sent, u.repeats, n.alerts)
	}
}
