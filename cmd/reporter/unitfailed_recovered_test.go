package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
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

func TestRecoveryRequiresAnEpisodeDeliveryStamp(t *testing.T) {
	for _, tc := range []string{"first delivery", "reminder", "pending close"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			gh := &fakeGitHub{}
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				req = req.Clone(req.Context())
				if req.Body == nil {
					req.Body = http.NoBody
				}
				gh.handler(w, req)
				return w.Result(), nil
			})}
			issues, _, err := buildSenders("github-issues", env(issuesEnv("https://issues.test")), client, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			phone := &failingOnce{policyRecorder: policyRecorder{channel: "ntfy"}}
			both := slices.Concat(issues, []sender{phone})
			b.senders = both
			err = b.sample(b.at, unitSample{failed: true, state: "failed", invocation: firstRun})
			if err == nil || !phone.failed {
				t.Fatalf("expected failed phone send, got %v", err)
			}
			check := &asideBench{gh: gh}
			check.want(t, "first page", b.unit+" failed", true)
			u := b.load(t)
			if u.sent[channelKey(issuesChannel, b.key)].IsZero() {
				t.Fatal("missing first delivery stamp")
			}
			switch tc {
			case "reminder":
				// Even a posted reminder can match another episode's
				// ordinal. Only the page stamp counts (ADR 0019, "Alerting").
				delete(u.sent, channelKey(issuesChannel, b.key))
				if err := remindRun(u, b.unit, firstRun, firstRun, issues, b.at.Add(time.Minute), b.policy); err != nil {
					t.Fatal(err)
				}
				if count(gh.snapshot()[0].comments, "Still failing (reminder 1)") != 1 || b.load(t).sent[remindedKey(issuesChannel, b.key)].IsZero() {
					t.Fatalf("no posted and recorded reminder: %v", gh.snapshot())
				}
			case "pending close":
				b.senders, b.aside = []sender{phone}, []channelFault{{channel: issuesChannel, err: errors.New("unavailable")}}
				if err := b.well(b.at.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
				check.want(t, "pending close", b.unit+" failed", true)
				pending := b.load(t)
				if !pending.sent[channelKey("observed", b.key)].IsZero() || !pending.sent[channelKey(issuesChannel, b.key)].IsZero() {
					t.Fatal("pending close retained observation or delivery stamp")
				}
				b.senders, b.aside = both, nil
			}
			if err := b.well(b.at.Add(2 * time.Minute)); err != nil {
				t.Fatal(err)
			}
			check.want(t, "recovery", b.unit+" failed", false)
			if tc == "reminder" {
				if len(phone.alerts) != 1 || phone.alerts[0].Severity != report.Routine {
					t.Fatalf("reminder suppressed recovery: %v", phone.alerts)
				}
			} else if len(phone.alerts) != 0 {
				t.Fatalf("unexpected page: %v", phone.alerts)
			}
			b.checkClosed(t)
		})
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

func TestARecoveryInterruptedAfterItsFirstDeliveryStillLetsADistinctFailurePage(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	n := &policyRecorder{channel: "ntfy"}
	var snapshot []byte
	second := &recoverySender{policyRecorder: policyRecorder{channel: "incidents"}, onSend: func(report.Alert) error {
		snapshot = readBytes(t, b.path)
		return nil
	}}
	b.senders = []sender{n, second}
	if err := b.well(b.at.Add(time.Minute)); err != nil || len(snapshot) == 0 {
		t.Fatalf("missing second send: %v", err)
	}
	b.path = filepath.Join(t.TempDir(), "interrupted.json")
	if err := os.WriteFile(b.path, snapshot, 0o600); err != nil {
		t.Fatal(err)
	}
	b.checkKept(t, true)
	u := b.load(t)
	ck := channelKey(n.name(), b.key)
	if !u.seen[ck] || u.sent[ck].IsZero() || u.seen[channelKey(second.name(), b.key)] {
		t.Fatalf("first delivery snapshot: %v %v", u.seen, u.sent)
	}
	b.senders = []sender{n}
	if err := b.sample(b.at.Add(2*time.Minute), unitSample{failed: true, invocation: secondRun}); err != nil {
		t.Fatal(err)
	}
	if len(n.alerts) != 2 || n.alerts[1].Key != report.UnitFailedKey(b.unit, secondRun) || n.alerts[1].Severity != report.Urgent {
		t.Fatalf("pages: %v", n.alerts)
	}
	b.checkClosed(t)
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

func TestTheRecoveryPageFollowsTheFailuresRoute(t *testing.T) {
	t.Run("empty until session", func(t *testing.T) {
		b := newRecoveryBench(t, lockUnit, tuesday(5, 20))
		b.missedHook(t)
		r := &relay{sent: map[string][]string{}}
		for _, at := range []time.Time{tuesday(5, 25), tuesday(5, 30), tuesday(5, 35)} {
			out, err := b.fire(t, r, at, at, "pushover")
			if sessionNear(at) && err != nil {
				t.Fatalf("firing: %v %s", err, out)
			}
			pages := 0
			for _, form := range pushoverForms(t, r) {
				if strings.Contains(form.Get("title"), b.unit) {
					pages++
					if !strings.HasSuffix(form.Get("title"), "failed and recovered") || form.Get("priority") != "1" || form.Has("expire") || form.Has("retry") {
						t.Fatalf("wrong Pushover page: %v", form)
					}
				}
			}
			if !sessionNear(at) {
				if pages != 0 || err == nil || !strings.Contains(err.Error(), "no channel took") || len(r.to(recoveryHeartbeat)) != 0 {
					t.Fatalf("off hours: %d pages, error %v, output %s", pages, err, out)
				}
				b.checkKept(t, true)
			} else {
				if pages != 1 {
					t.Fatalf("near: %d pages", pages)
				}
				b.checkClosed(t)
			}
		}
	})
	quiet, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["Sat"],"start":"11:00","end":"14:00","zone":"America/New_York"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"quiet", "removed", "maintenance"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			b.missedHook(t)
			p, n, g := &policyRecorder{channel: "pushover"}, &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: issuesChannel}
			b.senders = []sender{n, p, g}
			b.policy = &pagingPolicy{schedule: quiet}
			switch tc {
			case "removed":
				b.senders = []sender{p}
				b.policy.after = 30 * time.Minute
				if err := b.well(b.at.Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "no channel took") || len(p.alerts) > 0 {
					t.Fatalf("quiet: %v %v", err, p.alerts)
				}
				b.policy.schedule = report.IBKRSchedule{}
				fault := errors.New("lost escalation start")
				failStateWrites(t, fault)
				if err := b.well(b.at.Add(2 * time.Minute)); !errors.Is(err, fault) || len(p.alerts) != 1 || !strings.HasPrefix(p.alerts[0].Title, report.StateNotSavedTitle) {
					t.Fatalf("removed: %v %v", err, p.alerts)
				}
				return
			case "maintenance":
				b.window = func() time.Time { return b.at.Add(time.Hour) }
				b.policy.schedule = report.IBKRSchedule{}
			}
			if err := b.well(b.at.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if len(n.alerts) != 1 || len(g.alerts) != 1 || len(p.alerts) != boolCount(tc == "maintenance") {
				t.Fatalf("ntfy %v, issues %v, Pushover %v", n.alerts, g.alerts, p.alerts)
			}
			for _, a := range []report.Alert{n.alerts[0], g.alerts[0]} {
				if strings.HasPrefix(a.Body, "scheduled IBKR interruption.") != (tc == "quiet") {
					t.Fatal(a.Body)
				}
			}
			b.checkClosed(t)
		})
	}
	for _, tc := range []string{"lock", "journal", "unit decision"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, tuesday(5, 20))
			b.missedHook(t)
			start, near := tuesday(5, 29), tuesday(5, 30)
			at := near
			p, n := &policyRecorder{channel: "pushover"}, &policyRecorder{channel: "ntfy"}
			b.senders = []sender{p, n}
			before := b.systemd.calls()
			switch tc {
			case "lock":
				release := heldLock(t, b.path)
				start = near.Add(-50 * time.Millisecond)
				fakeUnitLockClock(t, start, func(time.Time) { release() })
				b.clock = unitLockNow
			case "journal":
				b.clock = func() time.Time {
					if b.systemd.calls() == before {
						return start
					}
					return near
				}
			case "unit decision":
				at = tuesday(16, 0)
				b.clock = func() time.Time {
					if b.systemd.calls() == before {
						return tuesday(15, 59)
					}
					return at
				}
			}
			if err := b.well(start); err != nil || len(p.alerts) != 1 {
				t.Fatalf("err=%v Pushover=%v", err, p.alerts)
			}
			a := p.alerts[0]
			if !a.At.Equal(at) || !strings.Contains(a.Body, at.UTC().Format(time.RFC3339)) || !strings.Contains(a.Body, b.at.UTC().Format(time.RFC3339)) {
				t.Fatalf("notification and observation times: %+v", a)
			}
		})
	}
}

func TestAResolveOnlyUnitsRecoveryPageErrorsStaySoft(t *testing.T) {
	for _, tc := range []string{"delivery", "delivery and save"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, dataJob, lockSaturday)
			b.missedHook(t)
			b.systemd.state(dataJob, "inactive")
			r := &flakyRelay{relay: &relay{sent: map[string][]string{}}, failHost: "*", failBody: dataJob}
			at := b.at.Add(time.Minute)
			if tc == "delivery" {
				out, err := b.fire(t, r, at, at, "ntfy,incidents", "-resolve-units", dataJob)
				if err != nil || !strings.Contains(out, "retried at the next firing") || !strings.Contains(out, dataJob+": resolve") || len(r.to(recoveryHeartbeat)) != 1 {
					t.Fatalf("soft error and ping: %v %s", err, out)
				}
			} else {
				fault := errors.New("unit record flush failed")
				f := failingFlushes{dir: filepath.Dir(b.path), files: true, only: 1}
				f.install(t, fault)
				soft, hard := dataStep(t, r, b.path, b.systemd, at, currentIs(unitSample{state: "inactive"}))
				if !errors.Is(hard, fault) || soft == nil || errors.Is(soft, fault) || !strings.Contains(soft.Error(), "ntfy") || !strings.Contains(soft.Error(), "incidents") {
					t.Fatalf("soft %v, hard %v", soft, hard)
				}
			}
			b.checkKept(t, true)
			r.setFailing(false)
			for _, dt := range []time.Duration{2 * time.Minute, 3 * time.Minute} {
				when := b.at.Add(dt)
				if out, err := b.fire(t, r, when, when, "ntfy,incidents", "-resolve-units", dataJob); err != nil {
					t.Fatalf("%v %s", err, out)
				}
			}
			if count(r.to(ntfyHost), dataJob+" failed and recovered") != 1 {
				t.Fatalf("retry: %v", r.to(ntfyHost))
			}
			b.checkClosed(t)
		})
	}
}

func TestTheReportersOwnUndeliveredFailureIsPagedAtItsCleanFiring(t *testing.T) {
	for _, tc := range []string{"clean", "hard failure", "sample near"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, "ti-reporter@sample.service", tuesday(15, 50))
			b.missedHook(t)
			u := b.load(t)
			current := channelKey("observed", report.UnitFailedKey(b.unit, secondRun))
			u.sent[current] = b.at.Add(time.Minute)
			if err := u.record(); err != nil {
				t.Fatal(err)
			}
			r := &flakyRelay{relay: &relay{sent: map[string][]string{}}, failHost: ntfyHost, failBody: b.unit, healed: tc != "hard failure"}
			channels := "ntfy"
			if tc == "sample near" {
				channels = "pushover"
			}
			out, err := b.fire(t, r, tuesday(15, 59), tuesday(16, 1), channels, "-self-unit", b.unit)
			if tc == "hard failure" {
				if err == nil || !strings.Contains(err.Error(), "ntfy") || len(r.to(recoveryHeartbeat)) != 0 {
					t.Fatalf("failed self page: %v %s", err, out)
				}
				b.checkKept(t, true)
				return
			}
			if err != nil {
				t.Fatalf("self recovery: %v %s", err, out)
			}
			n := count(r.to(ntfyHost), b.unit+" failed and recovered")
			if tc == "sample near" {
				for _, form := range pushoverForms(t, r.relay) {
					if strings.HasSuffix(form.Get("title"), b.unit+" failed and recovered") {
						n++
					}
				}
			}
			u = b.load(t)
			if n != 1 || u.sent[current].IsZero() || !u.sent[channelKey("observed", b.key)].IsZero() {
				t.Fatalf("got %d pages, state %v", n, u.sent)
			}
		})
	}
}

func TestAnOwedEpisodeSurvivesEveryInputThatMustNotResolveIt(t *testing.T) {
	for _, tc := range []string{"lock", "unreadable", "equal observation", "newer run", "newer hold", "handled hook", "held only", "overlap"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			n := &policyRecorder{channel: "ntfy"}
			b.senders = []sender{n}
			at := b.at.Add(time.Minute)
			if tc == "held only" {
				var notes []string
				b.note = func(s string) { notes = append(notes, s) }
				b.window = func() time.Time { return at }
				if err := b.sample(b.at, unitSample{failed: true, invocation: firstRun}); err != nil {
					t.Fatal(err)
				}
				if err := b.well(b.at.Add(time.Second)); err != nil || len(notes) != 0 {
					t.Fatalf("inside window: %v %v", err, notes)
				}
				b.window = nil
				if err := b.well(at); err != nil || len(n.alerts) != 0 || len(notes) != 1 || notes[0] != recoveredLine(b.unit, at) {
					t.Fatalf("after hold: %v %v %v", err, n.alerts, notes)
				}
				b.checkClosed(t)
				return
			}
			b.missedHook(t)
			switch tc {
			case "lock", "unreadable":
				raw := readBytes(t, b.path)
				var release func()
				if tc == "lock" {
					release = heldLock(t, b.path)
					fakeUnitLockClock(t, b.at, func(time.Time) {})
				} else if err := os.WriteFile(b.path, []byte("garbage"), 0o600); err != nil {
					t.Fatal(err)
				}
				before := readBytes(t, b.path)
				err := b.well(at)
				var locked lockError
				if !errors.As(err, &locked) || locked.unreadable != (tc == "unreadable") || !bytes.Equal(before, readBytes(t, b.path)) {
					t.Fatalf("record changed or wrong refusal: %v", err)
				}
				if release != nil {
					release()
				} else if err := os.WriteFile(b.path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			case "equal observation", "newer run", "newer hold":
				u := b.load(t)
				switch tc {
				case "equal observation":
					at = b.at
				case "newer run":
					u.sent[failedRunKey(secondRun, b.key)] = at.Add(time.Second)
				case "newer hold":
					holdAlert(u.sent, at.Add(time.Hour), at.Add(time.Second), b.key)
				}
				if err := u.record(); err != nil {
					t.Fatal(err)
				}
				if err := b.well(at); err != nil {
					t.Fatal(err)
				}
				b.checkKept(t, false)
			case "handled hook":
				u := b.load(t)
				handleRuns(u, b.unit, b.key, firstRun, at)
				u.repeats[recoveredKey(b.key)] = 1
				if err := u.record(); err != nil {
					t.Fatal(err)
				}
				r := &relay{sent: map[string][]string{}}
				if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), at, b.unit); err != nil || len(r.sent) != 0 {
					t.Fatalf("stale hook: %v %v", err, r.sent)
				}
				b.checkKept(t, true)
			case "overlap":
				// A pauses under the lock until B actually waits for it.
				locked, release := make(chan struct{}), make(chan struct{})
				done := make(chan error, 1)
				a := *b
				first := true
				a.clock = func() time.Time {
					if first {
						first = false
						close(locked)
						<-release
					}
					return at
				}
				old := unitLockSleep
				t.Cleanup(func() { unitLockSleep = old })
				unitLockSleep = func(time.Duration) {
					close(release)
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
				go func() { done <- a.well(at) }()
				select {
				case <-locked:
				case err := <-done:
					t.Fatalf("first instance missed lock: %v", err)
				}
				if err := b.well(at); err != nil {
					t.Fatal(err)
				}
				if len(n.alerts) != 1 {
					t.Fatalf("overlap: %v", n.alerts)
				}
				b.checkClosed(t)
				return
			}
			warnings := 0
			if tc == "unreadable" {
				warnings = 1
				if len(n.alerts) != 1 || n.alerts[0].Severity != report.Urgent || !strings.Contains(n.alerts[0].Title, "unit-failure state could not be trusted") {
					t.Fatalf("want only the record warning: %v", n.alerts)
				}
			}
			if len(n.alerts) != warnings {
				t.Fatalf("premature recovery: %v", n.alerts)
			}
			if err := b.well(b.at.Add(3 * time.Minute)); err != nil || len(n.alerts) != warnings+1 || n.alerts[warnings].Severity != report.Routine {
				t.Fatalf("fresh reload: %v %v", err, n.alerts)
			}
			b.checkClosed(t)
		})
	}
}

func TestRecoveryPreliminarySaveFailureStillPagesEveryEpisode(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	u := b.load(t)
	tracker := &gatewayIntentSender{policyRecorder: policyRecorder{channel: issuesChannel}}
	b.senders = []sender{tracker}
	over := []string{firstRun, secondRun}
	for _, run := range over {
		key := report.UnitFailedKey(b.unit, run)
		u.sent[channelKey("observed", key)] = b.at
		u.repeats[recoveredKey(key)] = 1
	}
	at := b.at.Add(time.Minute)
	if err := pageRun(u, b.unit, strings.Repeat("a", 32), b.systemd.journalctl(), nil, b.senders, at, time.Hour, b.policy); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("preliminary save failed")
	f := failingFlushes{dir: filepath.Dir(b.path), files: true, only: 1}
	f.install(t, fault)
	err := closeOver(u, b.unit, over, b.systemd.journalctl(), nil, b.senders, nil, at, time.Hour, b.policy)
	if !errors.Is(err, fault) || len(tracker.alerts) != 3 || len(tracker.resolutions) != 0 {
		t.Fatalf("error %v, pages %d, closes %v", err, len(tracker.alerts), tracker.resolutions)
	}
	for i, a := range tracker.alerts[1:] {
		if a.Key != report.UnitFailedKey(b.unit, over[i]) || !strings.HasPrefix(a.Title, report.StateNotSavedTitle) || !strings.HasSuffix(a.Body, unitRecordUnsavedNote) || !strings.HasSuffix(a.PublicBody, unitRecordUnsavedNote) {
			t.Fatalf("missing recovery warning: %+v", a)
		}
	}
}

func TestRecoveryRequiresDurableDeliveryBeforeClosing(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	tr := &fakeTracker{}
	fault := errors.New("delivery flush failed")
	offline := errors.New("phone unavailable")
	phone := &recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(report.Alert) error { return offline }}
	b.senders = []sender{phone, newIssues(tr)}
	withDurableSync(t)
	syncFile = func(f *os.File) error {
		if len(tr.issues) > 0 {
			return fault
		}
		return durableSync(f)
	}
	err := b.well(b.at.Add(time.Minute))
	if !errors.Is(err, fault) || !errors.Is(err, offline) || len(tr.issues) != 1 || !tr.issues[0].open || len(tr.issues[0].comments) != 0 {
		t.Fatalf("want joined errors and one open incident, got %v, tracker writes %d", err, tr.writes)
	}
	b.checkKept(t, true)
	syncFile = durableSync
	b.senders = []sender{newIssues(tr)}
	if err := b.well(b.at.Add(2 * time.Minute)); err != nil || len(tr.issues) != 1 || tr.issues[0].open {
		t.Fatalf("restart: %v, tracker writes %d", err, tr.writes)
	}
	b.checkClosed(t)
}

func TestRecoveryIgnoresBookkeeping(t *testing.T) {
	for _, ch := range []string{"observed", "escalation", "handled", "reminded:ntfy"} {
		t.Run(ch, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			u := b.load(t)
			u.sent[channelKey("observed", b.key)] = b.at
			ck := channelKey(ch, b.key)
			u.seen[ck], u.sent[ck] = true, b.at
			if err := u.record(); err != nil {
				t.Fatal(err)
			}
			n := &policyRecorder{channel: "ntfy"}
			b.senders = []sender{n}
			if err := b.well(b.at.Add(time.Minute)); err != nil || len(n.alerts) != 1 {
				t.Fatalf("recovery: %v, pages %d", err, len(n.alerts))
			}
			b.checkClosed(t)
		})
	}
}

func TestRecoveryTrackerNoOpLeavesThePageOwed(t *testing.T) {
	for _, tc := range []string{"open", "closed", "missing reminder", "closed reminder"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			tr := &fakeTracker{}
			issues := newIssues(tr)
			if tc != "missing reminder" {
				if err := issues.send(report.UnitFailedAlert("host", b.unit, firstRun, "", b.at.Add(-time.Hour)), 0); err != nil {
					t.Fatal(err)
				}
				tr.issues[0].open = tc == "open"
			}
			u := b.load(t)
			u.sent[channelKey("observed", b.key)] = b.at
			ck := channelKey(issuesChannel, b.key)
			phone := &failingOnce{policyRecorder: policyRecorder{channel: "ntfy"}}
			b.senders = []sender{issues, phone}
			var err error
			if strings.HasSuffix(tc, "reminder") {
				u.seen[ck], u.seen[channelKey("ntfy", b.key)] = true, true
				err = remindRun(u, b.unit, firstRun, "", b.senders, b.at.Add(time.Minute), b.policy)
			} else {
				err = pageRun(u, b.unit, firstRun, b.systemd.journalctl(), nil, b.senders, b.at, time.Hour, b.policy)
			}
			if err == nil || !phone.failed {
				t.Fatalf("missing phone failure: %v", err)
			}
			u = b.load(t)
			if !owesPage(u, b.key) || !u.sent[ck].IsZero() || !u.sent[remindedKey(issuesChannel, b.key)].IsZero() {
				t.Fatalf("tracker no-op counted as delivery: %v", u.sent)
			}
			b.senders = []sender{phone}
			if err := b.well(b.at.Add(2 * time.Minute)); err != nil || len(phone.alerts) != 1 {
				t.Fatalf("recovery: %v, pages %d", err, len(phone.alerts))
			}
		})
	}
}

func TestRecoveryInheritedIssueNeedsAConfirmedComment(t *testing.T) {
	hostname := osHostname
	t.Cleanup(func() { osHostname = hostname })
	osHostname = func() (string, error) { return "private.ts.net", nil }
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	tr := &fakeTracker{}
	if err := newIssues(tr).send(report.UnitFailedAlert("host", b.unit, firstRun, "", b.at.Add(-time.Hour)), 0); err != nil {
		t.Fatal(err)
	}
	u := b.load(t)
	u.sent[channelKey("observed", b.key)] = b.at
	u.seen[channelKey(issuesChannel, b.key)] = true
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	offline := errors.New("cannot verify comments")
	tr.commentsFailing = offline
	b.senders = []sender{newIssues(tr)}
	if err := b.well(b.at.Add(time.Minute)); !errors.Is(err, offline) || !tr.issues[0].open {
		t.Fatalf("unconfirmed comment: %v, open %v", err, tr.issues[0].open)
	}
	b.checkKept(t, true)
	tr.commentsFailing = nil
	withDurableSync(t)
	fault := errors.New("comment save failed")
	syncFile = func(f *os.File) error {
		if len(tr.issues[0].comments) > 0 {
			return fault
		}
		return durableSync(f)
	}
	b.senders = []sender{newIssues(tr)}
	if err := b.well(b.at.Add(2 * time.Minute)); !errors.Is(err, fault) || !tr.issues[0].open || count(tr.issues[0].comments, "episode has since ended") != 1 {
		t.Fatalf("unsaved comment: %v, comments %v", err, tr.issues[0].comments)
	}
	if count(tr.issues[0].comments, "private.ts.net") != 0 {
		t.Fatal("the recovery comment exposed the host name")
	}
	syncFile = durableSync
	b.senders = []sender{newIssues(tr)}
	if err := b.well(b.at.Add(3 * time.Minute)); err != nil || len(tr.issues) != 1 || tr.issues[0].open || count(tr.issues[0].comments, "episode has since ended") != 1 {
		t.Fatalf("restart: %v, comments %v", err, tr.issues[0].comments)
	}
	b.checkClosed(t)
}

func TestRecoveryWithoutAReceiverReturnsAnError(t *testing.T) {
	for _, tc := range []string{"empty", "closed issue", "missing issue", "orphan reminder", "only echo"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			b.missedHook(t)
			tr := &fakeTracker{}
			switch tc {
			case "closed issue", "missing issue", "orphan reminder":
				if tc != "missing issue" {
					if err := newIssues(tr).send(report.UnitFailedAlert("host", b.unit, firstRun, "", b.at), 0); err != nil {
						t.Fatal(err)
					}
					tr.issues[0].open = false
				}
				u := b.load(t)
				if tc == "orphan reminder" {
					u.sent[remindedKey(issuesChannel, b.key)] = b.at
				} else {
					u.seen[channelKey(issuesChannel, b.key)] = true
				}
				if err := u.record(); err != nil {
					t.Fatal(err)
				}
				b.senders = []sender{newIssues(tr)}
			case "only echo":
				b.senders = []sender{stdoutSender{&bytes.Buffer{}}}
			}
			if err := b.well(b.at.Add(time.Minute)); err == nil {
				t.Fatal("silent recovery without a delivery")
			}
			b.checkKept(t, true)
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

func TestRecoverySelfPageSuppressesDelayedHooks(t *testing.T) {
	b := newRecoveryBench(t, "ti-reporter@sample.service", lockSaturday)
	b.missedHook(t)
	u := b.load(t)
	noteLaterRun(u, b.unit, firstRun, secondRun, b.at.Add(time.Minute))
	current := strings.Repeat("a", 32)
	u.sent[channelKey("observed", report.UnitFailedKey(b.unit, current))] = b.at.Add(2 * time.Minute)
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	n := &policyRecorder{channel: "ntfy"}
	at := b.at.Add(3 * time.Minute)
	if err := clearUnit(b.path, b.unit, current, b.systemd.journalctl(), nil, []sender{n}, nil, at, nil, time.Hour, b.policy); err != nil || len(n.alerts) != 1 {
		t.Fatalf("self recovery: %v, pages %d", err, len(n.alerts))
	}
	r := &relay{sent: map[string][]string{}}
	for _, run := range []string{firstRun, secondRun} {
		if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, run), at.Add(time.Minute), b.unit); err != nil || len(r.sent) != 0 {
			t.Errorf("delayed hook for %s: %v, deliveries %d", run, err, len(r.sent))
		}
	}
	u = b.load(t)
	if !handledRun(u, b.unit, firstRun) || !handledRun(u, b.unit, secondRun) || handledRun(u, b.unit, current) {
		t.Fatalf("wrong handled history: %v", u.sent)
	}
}

func TestRecoveryOrderUsesObservationThenInvocation(t *testing.T) {
	for _, tc := range []string{"closeOver", "unitStep", "clearUnit"} {
		t.Run(tc, func(t *testing.T) {
			b := newRecoveryBench(t, lockUnit, lockSaturday)
			u := b.load(t)
			runs := []string{firstRun, secondRun, strings.Repeat("a", 32)}
			for _, run := range runs {
				key := report.UnitFailedKey(b.unit, run)
				u.sent[channelKey("observed", key)] = b.at
				u.repeats[recoveredKey(key)] = 1
			}
			u.sent[channelKey("observed", b.key)] = b.at.Add(time.Minute)
			if err := u.record(); err != nil {
				t.Fatal(err)
			}
			var attempts []string
			stopped := errors.New("channel stopped")
			n := &recoverySender{policyRecorder: policyRecorder{channel: "ntfy"}, onSend: func(a report.Alert) error {
				attempts = append(attempts, a.Key)
				if len(attempts) > 1 {
					return stopped
				}
				return nil
			}}
			b.senders = []sender{n}
			at := b.at.Add(time.Hour)
			var err error
			switch tc {
			case "closeOver":
				err = closeOver(u, b.unit, slices.Clone(runs), b.systemd.journalctl(), nil, b.senders, nil, at, time.Hour, b.policy)
			case "unitStep":
				err = b.well(at)
			case "clearUnit":
				err = clearUnit(b.path, b.unit, "", b.systemd.journalctl(), nil, b.senders, nil, at, nil, time.Hour, b.policy)
			}
			want := []string{report.UnitFailedKey(b.unit, runs[2]), report.UnitFailedKey(b.unit, secondRun), b.key}
			if !errors.Is(err, stopped) || !slices.Equal(attempts, want) || len(n.alerts) != 1 || n.alerts[0].Key != want[0] {
				t.Fatalf("recovery order %v, error %v", attempts, err)
			}
		})
	}
}

func TestRecoveryFlexExpiryChecksCurrentStateOnThePhone(t *testing.T) {
	const reason = "flex: error 1012: token expired: generate a new one with that account's paper login"
	a := report.UnitFailedRecoveredAlert("host", "ti-flex@boost.service", firstRun, reason, lockSaturday, lockSaturday.Add(time.Hour))
	r := &relay{sent: map[string][]string{}}
	p := &pushoverSender{url: "https://" + poHost, token: "t", user: "u", client: &http.Client{Transport: r}}
	if err := p.send(a, 0); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{report.WhatToDoAbout(a), singlePushoverForm(t, r).Get("message")} {
		if strings.Contains(text, "generate a new one") || !strings.Contains(text, "unit's current state") {
			t.Errorf("stale recovery instruction: %s", text)
		}
	}
}

func TestRecoveryIgnoresReminderTimes(t *testing.T) {
	for _, offset := range []time.Duration{-time.Hour, time.Hour} {
		b := newRecoveryBench(t, lockUnit, lockSaturday)
		u := b.load(t)
		u.sent[channelKey("observed", b.key)] = b.at
		u.seen[channelKey(issuesChannel, b.key)] = true
		u.sent[remindedKey(issuesChannel, b.key)] = b.at.Add(offset)
		if err := u.record(); err != nil {
			t.Fatal(err)
		}
		n := &policyRecorder{channel: "ntfy"}
		b.senders = []sender{n}
		if err := b.well(b.at.Add(time.Minute)); err != nil || len(n.alerts) != 1 {
			t.Fatalf("reminder offset %v: %v, pages %d", offset, err, len(n.alerts))
		}
		b.checkClosed(t)
	}
}

func TestRecoveryHookPendingCloseDoesNotCreateAnOwedPage(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	u := b.load(t)
	u.repeats[recoveredKey(b.key)] = 1
	u.seen[channelKey(issuesChannel, b.key)] = true
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	r := &relay{sent: map[string][]string{}}
	at := b.at.Add(time.Hour)
	if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), at, b.unit); err != nil {
		t.Fatal(err)
	}
	u = b.load(t)
	if episodeOver(u, b.unit, firstRun) || !u.sent[channelKey("observed", b.key)].Equal(at) || len(r.to(ntfyHost)) != 1 {
		t.Fatalf("want only the reopened failure: pages %d, state %v", len(r.to(ntfyHost)), u.sent)
	}
}

// A suspect stamp refuses the entire record before even a stale sample
// can skip resolution (ADR 0019, "Alerting"). Check the bytes on disk,
// including the malformed value that a normal load must refuse.
func TestUnitRefusesUntrustedDeliveryStamp(t *testing.T) {
	for _, tc := range []string{"future", "before observation", "no observation", "malformed", "unrecognised key", "zero", "incomplete key", "self recovery"} {
		t.Run(tc, func(t *testing.T) {
			unit := lockUnit
			if tc == "no observation" {
				unit = dataJob
			}
			b := newRecoveryBench(t, unit, lockSaturday)
			u := b.load(t)
			now := b.at.Add(time.Minute)
			observed := channelKey("observed", b.key)
			u.sent[observed] = b.at
			ck, stamp := channelKey("ntfy", b.key), b.at.Add(time.Second)
			switch tc {
			case "future", "self recovery":
				stamp = now.Add(time.Hour)
			case "before observation":
				stamp = b.at.Add(-time.Second)
			case "no observation":
				delete(u.sent, observed)
			case "unrecognised key":
				ck = channelKey("retired", b.key)
			case "zero":
				stamp = time.Time{}
			case "incomplete key":
				ck = "ntfy|unit-failed:"
				u.sent["observed|unit-failed:"] = b.at
			}
			u.seen[ck], u.sent[ck] = true, stamp
			if err := u.record(); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(b.path)
			if err != nil {
				t.Fatal(err)
			}
			if tc == "malformed" {
				before = bytes.Replace(before, []byte(stamp.Format(time.RFC3339Nano)), []byte("invalid"), 1)
				if !bytes.Contains(before, []byte("invalid")) {
					t.Fatal("missing malformed stamp")
				}
				if err := os.WriteFile(b.path, before, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			page := &policyRecorder{channel: "ntfy"}
			b.senders = []sender{page}
			failed := unitSample{failed: true, state: "failed", invocation: firstRun}
			switch tc {
			case "future":
				b.clock = func() time.Time { return now }
				err = b.well(b.at.Add(-time.Minute))
			case "no observation":
				_, err = unitStep(b.path, nil, []string{unit}, nil, now, b.systemd.journalctl(), nil,
					b.senders, nil, now, nil, true, time.Hour, nil, currentIs(failed), nil, nil)
			case "malformed":
				err = b.sample(now, failed)
			case "self recovery":
				err = clearUnit(b.path, unit, "", "", nil, b.senders, nil, now, nil, time.Hour, b.policy)
			default:
				err = b.well(now)
			}
			if err == nil {
				t.Error("untrusted record did not fail the firing")
			}
			if len(page.alerts) != 1 || page.alerts[0].Severity != report.Urgent ||
				!strings.Contains(page.alerts[0].Body, "unit-failure state could not be trusted") {
				t.Errorf("want an urgent warning about the record, got %v", page.alerts)
			}
			after, err := os.ReadFile(b.path)
			if err != nil || !bytes.Equal(before, after) {
				t.Errorf("refusal changed the record: %v, before %s, after %s", err, before, after)
			}
		})
	}
}

func TestUnitUntrustedStampPagesGitHubDespiteOpenIssue(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	tr := &fakeTracker{}
	if err := newIssues(tr).send(report.UnitFailedAlert("host", b.unit, firstRun, "", b.at), 0); err != nil {
		t.Fatal(err)
	}
	u := b.load(t)
	ck := channelKey(issuesChannel, b.key)
	u.seen[ck], u.sent[ck] = true, b.at.Add(time.Hour)
	u.sent[channelKey("observed", b.key)] = b.at
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	before := readBytes(t, b.path)
	b.senders = []sender{newIssues(tr)}
	if err := b.sample(b.at.Add(time.Minute), unitSample{failed: true, state: "failed", invocation: firstRun}); err == nil {
		t.Error("untrusted record did not fail the firing")
	}
	if !bytes.Equal(before, readBytes(t, b.path)) || !b.load(t).seen[ck] {
		t.Error("refusal changed the original record")
	}
	for _, issue := range tr.issues {
		if strings.Contains(issue.body, "unit-failure state could not be trusted") || count(issue.comments, "unit-failure state could not be trusted") > 0 {
			return
		}
	}
	t.Fatal("the existing issue suppressed the warning")
}

func TestUnitRetryKeepsIssueOwnershipThroughLookupFailure(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	tr := &fakeTracker{}
	if err := newIssues(tr).send(report.UnitFailedAlert("host", b.unit, firstRun, "", b.at.Add(-time.Hour)), 0); err != nil {
		t.Fatal(err)
	}
	u := b.load(t)
	ck := channelKey(issuesChannel, b.key)
	u.seen[ck] = true
	u.sent[channelKey("observed", b.key)] = b.at
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	phone := &policyRecorder{channel: "ntfy"}
	tr.failing = errors.New("tracker unavailable")
	tr.onCall = func() {
		if !b.load(t).seen[ck] {
			t.Error("phone delivery save lost issue ownership before lookup")
		}
	}
	b.senders = []sender{phone, newIssues(tr)}
	if err := b.sample(b.at.Add(time.Minute), unitSample{failed: true, state: "failed", invocation: firstRun}); !errors.Is(err, tr.failing) {
		t.Errorf("want a failed issue lookup, got %v", err)
	}
	if u := b.load(t); !u.seen[ck] || !u.sent[ck].IsZero() {
		t.Errorf("want issue ownership without delivery, got %v %v", u.seen, u.sent)
	}
	tr.onCall, tr.failing = nil, nil
	b.senders = []sender{phone, newIssues(tr)}
	if err := b.well(b.at.Add(2 * time.Minute)); err != nil || tr.issues[0].open || len(phone.alerts) != 1 {
		t.Errorf("recovery: %v, open %v, phone pages %d", err, tr.issues[0].open, len(phone.alerts))
	}
}

func TestUnitPageRecordsObservationWithoutRouting(t *testing.T) {
	for _, policy := range []*pagingPolicy{nil, {bypass: true}} {
		b := newRecoveryBench(t, lockUnit, lockSaturday)
		b.policy = policy
		b.senders = []sender{&policyRecorder{channel: "ntfy"}}
		if err := b.sample(b.at, unitSample{failed: true, state: "failed", invocation: firstRun}); err != nil {
			t.Fatal(err)
		}
		if u := b.load(t); !u.sent[channelKey("observed", b.key)].Equal(b.at) {
			t.Errorf("page without observation: %v", u.sent)
		}
	}
}

func TestUnitUnconfirmedOpenIssueRespectsReminderInterval(t *testing.T) {
	for _, mode := range []string{"engine", "resolve only", "bypass", "no policy", "quiet"} {
		t.Run(mode, func(t *testing.T) {
			unit := lockUnit
			if mode == "resolve only" {
				unit = dataJob
			}
			b := newRecoveryBench(t, unit, lockSaturday)
			switch mode {
			case "bypass":
				b.policy = &pagingPolicy{bypass: true}
			case "no policy":
				b.policy = nil
			case "quiet":
				quiet, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["Sat"],"start":"11:00","end":"14:00","zone":"America/New_York"}]}`))
				if err != nil {
					t.Fatal(err)
				}
				b.policy.schedule = quiet
			}
			tr := &fakeTracker{}
			if err := newIssues(tr).send(report.UnitFailedAlert("host", unit, firstRun, "", b.at.Add(-time.Hour)), 0); err != nil {
				t.Fatal(err)
			}
			original := tr.issues[0]
			failed := unitSample{failed: true, state: "failed", invocation: firstRun}
			for i := range 12 {
				at := b.at.Add(time.Duration(i) * 5 * time.Minute)
				b.senders = []sender{newIssues(tr)}
				var err error
				if unit == dataJob {
					var hard error
					err, hard = unitStep(b.path, nil, []string{unit}, nil, at, b.systemd.journalctl(), nil,
						b.senders, nil, at, nil, false, time.Hour, nil, currentIs(failed), nil, b.policy)
					if hard != nil {
						t.Fatal(hard)
					}
				} else {
					err = b.sample(at, failed)
				}
				if !errors.Is(err, errUnitIssueUnconfirmed) || !owesPage(b.load(t), b.key) {
					t.Fatalf("firing %d: want unconfirmed delivery still owed, got %v", i, err)
				}
				want := 1
				if mode == "quiet" {
					want = 0
				}
				if len(tr.issues) != 1 || !original.open || count(original.comments, "still failing since "+b.at.UTC().Format(time.RFC3339)) != want {
					t.Errorf("firing %d: want %d reminders, got %d", i, want, len(original.comments))
				}
			}
		})
	}
}

func TestUnitResolveOnlyRetriesAnUnconfirmedIssue(t *testing.T) {
	b := newRecoveryBench(t, dataJob, lockSaturday)
	tr := &fakeTracker{}
	if err := newIssues(tr).send(report.UnitFailedAlert("host", b.unit, firstRun, "", b.at.Add(-time.Hour)), 0); err != nil {
		t.Fatal(err)
	}
	current := func(string) (unitSample, error) {
		return unitSample{failed: true, state: "failed", invocation: firstRun}, nil
	}
	for i := range 3 {
		at := b.at.Add(time.Duration(i) * time.Minute)
		if i == 1 {
			// An older record may already link the issue without a stamp.
			u := b.load(t)
			u.seen[channelKey(issuesChannel, b.key)] = true
			u.seen[channelKey("retired", b.key)] = true
			if err := u.record(); err != nil {
				t.Fatal(err)
			}
		}
		if i == 2 {
			tr.issues = nil
		}
		soft, hard := unitStep(b.path, nil, []string{b.unit}, nil, at, b.systemd.journalctl(), nil,
			[]sender{newIssues(tr)}, nil, at, nil, false, time.Hour, nil, current, nil, b.policy)
		u := b.load(t)
		ck := channelKey(issuesChannel, b.key)
		if i < 2 {
			if hard != nil || !errors.Is(soft, errUnitIssueUnconfirmed) || !u.seen[ck] || !u.sent[ck].IsZero() {
				t.Errorf("attempt %d: want a retryable delivery error, got %v, %v, %v, %v", i, soft, hard, u.seen, u.sent)
			}
		} else if soft != nil || hard != nil || len(tr.issues) != 1 || !u.sent[ck].Equal(at) {
			t.Errorf("missing retry: %v, %v, %v", soft, hard, u.sent)
		}
	}
}

func TestRecoveryRetriesOpeningAnUnconfirmedIssue(t *testing.T) {
	for _, inherited := range []bool{false, true} {
		b := newRecoveryBench(t, lockUnit, lockSaturday)
		b.missedHook(t)
		tr := &fakeTracker{}
		if err := newIssues(tr).send(report.UnitFailedAlert("host", b.unit, firstRun, "", b.at), 0); err != nil {
			t.Fatal(err)
		}
		tr.issues[0].open = false
		ck := channelKey(issuesChannel, b.key)
		if inherited {
			u := b.load(t)
			u.seen[ck] = true
			if err := u.record(); err != nil {
				t.Fatal(err)
			}
		}
		b.senders = []sender{newIssues(tr)}
		if err := b.well(b.at.Add(time.Minute)); err == nil || b.load(t).seen[ck] != inherited {
			t.Errorf("inherited=%v: ownership changed on unconfirmed recovery, error %v", inherited, err)
		}
		b.checkKept(t, true)
		original := tr.issues
		tr.issues = nil
		b.senders = []sender{newIssues(tr)}
		if inherited {
			if err := b.well(b.at.Add(2 * time.Minute)); err == nil || !b.load(t).seen[ck] || len(tr.issues) != 0 {
				t.Fatal("a missing inherited issue lost ownership or counted as a delivery")
			}
			b.checkKept(t, true)
			tr.issues = original
			tr.issues[0].open = true
			b.senders = []sender{newIssues(tr)}
		}
		if err := b.well(b.at.Add(3 * time.Minute)); err != nil || len(tr.issues) != 1 || tr.issues[0].open {
			t.Errorf("inherited=%v: recovery did not deliver and close the issue: %v", inherited, err)
		}
	}
}

func TestRecoveryWarnsEachChannelAfterAFailedDeliverySave(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	first := &policyRecorder{channel: "ntfy"}
	second := &policyRecorder{channel: "incidents"}
	tr := &fakeTracker{}
	b.senders = []sender{newIssues(tr), first, second}
	fault := errors.New("delivery save failed")
	withDurableSync(t)
	syncFile = func(f *os.File) error {
		if len(first.alerts) == 1 && len(second.alerts) == 0 {
			return fault
		}
		return durableSync(f)
	}
	err := b.well(b.at.Add(time.Minute))
	if !errors.Is(err, fault) || len(first.alerts) != 1 || len(second.alerts) != 1 || len(tr.issues) != 1 || !tr.issues[0].open {
		t.Fatalf("delivery or save error lost: %v, pages %d/%d, issues %d", err, len(first.alerts), len(second.alerts), len(tr.issues))
	}
	if strings.Contains(first.alerts[0].Title, report.StateNotSavedTitle) {
		t.Error("first channel warned before the save failed")
	}
	a := second.alerts[0]
	for _, title := range []string{a.Title, tr.issues[0].title} {
		if !strings.HasPrefix(title, report.StateNotSavedTitle) || strings.Count(title, report.StateNotSavedTitle) != 1 {
			t.Errorf("want one title warning: %q", title)
		}
	}
	for _, body := range []string{a.Body, a.PublicBody, tr.issues[0].body} {
		if strings.Count(body, unitRecordUnsavedNote) != 1 {
			t.Errorf("want one body warning: %q", body)
		}
	}
}

func TestRecoveryReusedInvocationHonorsItsHoldAndDelayedHook(t *testing.T) {
	b := newRecoveryBench(t, lockUnit, lockSaturday)
	b.missedHook(t)
	u := b.load(t)
	u.repeats[recoveredKey(b.key)] = 1
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	at := b.at.Add(time.Hour)
	n := &policyRecorder{channel: "ntfy"}
	b.senders = []sender{n}
	if err := b.sample(at, unitSample{failed: true, invocation: firstRun}); err != nil || len(n.alerts) != 2 || n.alerts[0].Severity != report.Urgent || n.alerts[1].Severity != report.Routine {
		t.Fatalf("reopening: %v, pages %v", err, n.alerts)
	}
	u = b.load(t)
	if !runRecordedAt(u, b.unit, firstRun).Equal(at) || u.repeats[runsKey(n.alerts[0].Key)] != 0 {
		t.Errorf("opener lost or counted twice: %v %v", u.sent, u.repeats)
	}
	if err := b.sample(at.Add(time.Second), unitSample{failed: true, invocation: secondRun}); err != nil {
		t.Fatal(err)
	}
	u = b.load(t)
	if u.repeats[runsKey(n.alerts[0].Key)] != 1 || !runRecordedAt(u, b.unit, firstRun).Equal(at) {
		t.Errorf("later run displaced the opener or changed the count: %v %v", u.sent, u.repeats)
	}
	holdAlert(u.sent, at.Add(time.Hour), at.Add(2*time.Minute), b.key)
	if err := u.record(); err != nil {
		t.Fatal(err)
	}
	if err := b.well(at.Add(time.Minute)); err != nil || !episodeOpen(b.load(t), b.unit) {
		t.Errorf("stale sample ended the held episode: %v", err)
	}
	if err := b.well(at.Add(3 * time.Minute)); err != nil || episodeOpen(b.load(t), b.unit) {
		t.Fatalf("later recovery: %v", err)
	}
	r := &relay{sent: map[string][]string{}}
	if err := notifyAt(t, r, filepath.Dir(b.path), b.systemd, monitored(b.unit, firstRun), at.Add(4*time.Minute), b.unit); err != nil || len(r.sent) != 0 {
		t.Fatalf("delayed hook: %v, sends %v", err, r.sent)
	}
}
