package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// These tests cover a firing whose failed sample names a run a sibling
// reporter already resolved, while the unit holds a newer failure from a
// window that has closed (alerts-and-dashboard.md, "Maintenance windows").

// A sibling resolved the sampled run before this firing got the lock.
// The hook then held a different failure that recovers before the next
// check: the held failure pages in the releasing firing, and the healthy
// check after it sends its all-clear.
func TestAStaleSampleOfAHandledRunStillPagesANewerHeldRun(t *testing.T) {
	const unit = "ti-gateway.service"
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	r := &relay{sent: map[string][]string{}}
	step := func(at time.Time) {
		t.Helper()
		if err := firing(t, r, dir, systemd, at, unit); err != nil {
			t.Fatal(err)
		}
	}
	systemd.fail(unit)
	step(tuesday(17, 0))
	systemd.fail()
	step(tuesday(17, 5))
	if count(r.to(pdHost), `"event_action":"resolve"`) != 1 {
		t.Fatal("the sibling did not resolve the first run")
	}

	start, release := tuesday(17, 10), tuesday(17, 25)
	openWindow(t, dir, start, release)
	systemd.invoke(secondRun)
	systemd.say("second invocation failed")
	systemd.fail(unit)
	if err := notifyAt(t, r, dir, systemd, monitored(unit, secondRun), start, unit); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "unit-failures.json")
	key := report.UnitFailedKey(unit, secondRun)
	_, sent, _, _, err := loadUnitRecord(path)
	if err != nil || sent[handledKey(unit, firstRun)].IsZero() || sent[heldKey(release, key)].IsZero() {
		t.Fatalf("want first run handled and second held: %v, %v", sent, err)
	}

	systemd.invoke(firstRun) // replay the stale sample
	step(release)
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, unit); n != 2 || count(r.to(host), "second invocation failed") != 1 {
			t.Errorf("%s got %d pages, want one for each run including the held failure", host, n)
		}
	}
	_, sent, _, _, err = loadUnitRecord(path)
	if err != nil || !sent[channelKey("observed", key)].Equal(release) || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 {
		t.Errorf("want the observation at release in place of the hold: %v, %v", sent, err)
	}
	systemd.fail()
	step(release.Add(5 * time.Minute))
	if n := count(r.to(pdHost), `"event_action":"resolve"`); n != 2 {
		t.Errorf("got %d all-clears, want one for each run", n)
	}
}

// staleUnitRecord starts with a resolved first run and one hold of run at
// heldAt, in a window that ended a minute later. Each check reloads the
// shared record from disk.
func staleUnitRecord(t *testing.T, unit, run string, heldAt time.Time, setup func(*unitState)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	err := withUnitState(path, heldAt, func(u *unitState) error {
		markHandled(u, unit, heldAt.Add(-time.Minute), firstRun)
		holdAlert(u.sent, heldAt.Add(time.Minute), heldAt, report.UnitFailedKey(unit, run))
		if setup != nil {
			setup(u)
		}
		return u.record()
	})
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// staleGatewayStep is a closed-window firing whose sample names the
// resolved first run of the Gateway, with no clock read under the lock.
func staleGatewayStep(path, journalctl string, at time.Time, senders ...sender) (soft, hard error) {
	const unit = "ti-gateway.service"
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
	return unitStep(path, []string{unit}, nil, samples, at.Add(-time.Minute), journalctl, nil, senders, nil,
		at, nil, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
}

// A lock or read failure still pages the sampled unit on every channel,
// even off session, without consuming the newer hold. This is the path
// main already had; it stays as it is.
func TestAStaleHandledSampleWithoutTheLockPagesTheUnitUnrecorded(t *testing.T) {
	const unit = "ti-gateway.service"
	shortUnitLockWait(t)
	for _, tc := range []struct{ name, note string }{
		{"locked", unrecordedNote},
		{"unreadable", unreadableNote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := staleUnitRecord(t, unit, secondRun, lockSaturday.Add(-5*time.Minute), nil)
			before := readRecord(t, path)
			if tc.name == "locked" {
				holdUnitLock(t, path)
			} else {
				before = append(before, '!')
				if err := os.WriteFile(path, before, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
			soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), lockSaturday, ntfy, phone)
			if soft != nil || !errors.As(hard, new(lockError)) {
				t.Errorf("want a hard lock or read error, got soft %v, hard %v", soft, hard)
			}
			for _, s := range []*policyRecorder{ntfy, phone} {
				if len(s.alerts) != 1 || s.alerts[0].Key != report.UnitFailedKey(unit, firstRun) || !strings.HasSuffix(s.alerts[0].Body, tc.note) {
					t.Errorf("%s: want one unrecorded page for the sampled run, got %v", s.name(), s.alerts)
				}
			}
			if !bytes.Equal(readRecord(t, path), before) {
				t.Error("lock or read failure changed the record")
			}
		})
	}
}

// The release is stamped and routed at the clock read under the lock, not
// at the step's earlier start: a hook that held the run after a scheduled
// IBKR interruption ended reaches Pushover, and the observation is no
// older than the hold (alerts-and-dashboard.md, "Paging invariant").
func TestAStaleHandledReleaseStampsAndRoutesAtTheClockUnderTheLock(t *testing.T) {
	const unit = "ti-gateway.service"
	start := time.Date(2026, 10, 31, 19, 59, 0, 0, newYork)
	heldAt := start.Add(2 * time.Minute)
	locked := heldAt.Add(time.Second)
	path := staleUnitRecord(t, unit, secondRun, heldAt, nil)
	phone := &policyRecorder{channel: "pushover"}
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
	soft, hard := unitStep(path, []string{unit}, nil, samples, start.Add(-time.Minute), newStandInSystemd(t).journalctl(), nil, []sender{phone}, nil,
		start, func() time.Time { return locked }, false, time.Hour, nil, nil, nil, &pagingPolicy{after: 0, schedule: scheduledWindow(t)})
	key := report.UnitFailedKey(unit, secondRun)
	if soft != nil || hard != nil || len(phone.alerts) != 1 || phone.alerts[0].Key != key {
		t.Fatalf("want Pushover to page the released run: %v %v %v", soft, hard, phone.alerts)
	}
	_, sent, _, _, err := loadUnitRecord(path)
	if err != nil || !sent[channelKey("observed", key)].Equal(locked) || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 {
		t.Errorf("want the observation at the clock under the lock in place of the hold: %v, %v", sent, err)
	}
}

// A clock read under the lock that is behind the step's start is still the
// clock the hold is checked against: a hold stamped after it is refused
// (alerts-and-dashboard.md, "Maintenance windows").
func TestAStaleHandledReleaseRefusesAHoldAfterABackwardClockUnderTheLock(t *testing.T) {
	const unit = "ti-gateway.service"
	start := time.Date(2026, 10, 31, 19, 59, 0, 0, newYork)
	locked := start.Add(-2 * time.Minute)
	heldAt := start.Add(-time.Minute)
	path := staleUnitRecord(t, unit, secondRun, heldAt, nil)
	before := readRecord(t, path)
	phone := &policyRecorder{channel: "pushover"}
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
	soft, hard := unitStep(path, []string{unit}, nil, samples, start.Add(-time.Minute), newStandInSystemd(t).journalctl(), nil, []sender{phone}, nil,
		start, func() time.Time { return locked }, false, time.Hour, nil, nil, nil, &pagingPolicy{after: 0, schedule: scheduledWindow(t)})
	if soft != nil || hard == nil || len(phone.alerts) != 1 || !strings.HasPrefix(phone.alerts[0].Key, report.UnitFailedKeyPrefix(unit)+"unrecorded-") {
		t.Fatalf("want a refusal paged unrecorded: %v %v %v", soft, hard, phone.alerts)
	}
	if !bytes.Equal(readRecord(t, path), before) {
		t.Error("refusal changed the record")
	}
}

// The first save of a release, before any channel is tried, already has
// the observation in place of the hold, so a restart then still has the
// failure as an open episode, and the next check that samples it pages
// every channel.
func TestAStaleHandledReleaseRecordsTheRunBeforeItsFirstSend(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	heldAt := at.Add(-2 * time.Second)
	path := staleUnitRecord(t, unit, secondRun, heldAt, nil)
	key := report.UnitFailedKey(unit, secondRun)
	journalctl := newStandInSystemd(t).journalctl()
	a, b := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "incidents"}
	var first []byte
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if f.Name() == filepath.Dir(path) && first == nil {
			if len(a.alerts)+len(b.alerts) != 0 {
				t.Fatal("first save followed delivery")
			}
			first = readRecord(t, path)
		}
		return saved(f)
	}
	if soft, hard := staleGatewayStep(path, journalctl, at, a, b); soft != nil || hard != nil {
		t.Fatal(errors.Join(soft, hard))
	}
	syncFile = saved
	restart := filepath.Join(t.TempDir(), "unit-failures.json")
	if err := os.WriteFile(restart, first, 0o600); err != nil {
		t.Fatal(err)
	}
	seen, sent, _, _, err := loadUnitRecord(restart)
	if err != nil || len(seen) != 0 || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 || !sent[channelKey("observed", key)].Equal(at) {
		t.Errorf("first save must replace the hold with the observation before delivery: %v %v %v", seen, sent, err)
	}
	a.alerts, b.alerts = nil, nil
	later := at.Add(5 * time.Minute)
	samples := map[string]unitSample{unit: {failed: true, invocation: secondRun}}
	if soft, hard := unitStep(restart, []string{unit}, nil, samples, later, journalctl, nil, []sender{a, b}, nil, later, nil, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true}); soft != nil || hard != nil {
		t.Fatal(errors.Join(soft, hard))
	}
	for _, s := range []*policyRecorder{a, b} {
		if len(s.alerts) != 1 || s.alerts[0].Key != key {
			t.Errorf("missing page on %s after the restart: %v", s.name(), s.alerts)
		}
	}
}

// A release whose sends fail fails the firing and keeps the run an open
// episode: the observation is saved, the hold is gone, and nothing marks
// it recovered (ADR 0019, "Alerting": a failed delivery is recorded and
// retried).
func TestAStaleHandledReleaseWithEveryChannelFailingKeepsTheRunOpen(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	path := staleUnitRecord(t, unit, secondRun, at.Add(-5*time.Minute), nil)
	fault := errors.New("channel down")
	s := &refusingSender{policyRecorder: policyRecorder{channel: "ntfy"}, err: fault}
	soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, s)
	key := report.UnitFailedKey(unit, secondRun)
	if soft != nil || !errors.Is(hard, fault) || len(s.alerts) != 1 || s.alerts[0].Key != key {
		t.Fatalf("want one failed attempt for the held run and a hard error: %v %v %v", soft, hard, s.alerts)
	}
	_, sent, repeats, _, err := loadUnitRecord(path)
	if err != nil || !sent[channelKey("observed", key)].Equal(at) || repeats[recoveredKey(key)] != 0 || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 {
		t.Errorf("want an open observation in place of the hold: %v %v %v", sent, repeats, err)
	}
}

// A stale sample cannot safely release any of these holds. Each firing
// pages the sampled unit unrecorded, including on Pushover off session,
// fails, and leaves the record untouched.
func TestAStaleHandledSampleRefusesAnAmbiguousRelease(t *testing.T) {
	const unit = "ti-gateway.service"
	const other = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	at := lockSaturday
	heldAt := at.Add(-5 * time.Minute)
	key := report.UnitFailedKey(unit, secondRun)
	evict := func(u *unitState) {
		markHandled(u, unit, heldAt, secondRun)
		for i := 1; i < maxHandledRuns; i++ {
			markHandled(u, unit, heldAt.Add(time.Duration(i)*time.Second), fmt.Sprintf("%032x", i))
		}
		markHandled(u, unit, at, firstRun)
		if handledRun(u, unit, secondRun) || !handledRun(u, unit, firstRun) {
			t.Fatal("want the held ID evicted and sampled ID handled")
		}
	}
	for _, tc := range []struct {
		name, run string
		setup     func(*unitState)
	}{
		{"multiple runs", secondRun, func(u *unitState) {
			holdAlert(u.sent, heldAt.Add(time.Minute), heldAt, report.UnitFailedKey(unit, other))
		}},
		{"same run in two windows", secondRun, func(u *unitState) {
			holdAlert(u.sent, heldAt.Add(-time.Minute), heldAt.Add(-2*time.Minute), key)
		}},
		{"bare unnamed", unnamedRun, nil},
		{"invalid invocation", "garbage", nil},
		{"timestamped run", "unnamed-" + heldAt.UTC().Format("20060102T150405.000000000Z"), nil},
		{"zero hold time", secondRun, func(u *unitState) {
			u.sent[heldKey(heldAt.Add(time.Minute), key)] = time.Time{}
		}},
		{"invalid window end", secondRun, func(u *unitState) {
			delete(u.sent, heldKey(heldAt.Add(time.Minute), key))
			u.sent[channelKey("held:not-a-time", key)] = heldAt
		}},
		{"invalid window offset", secondRun, func(u *unitState) {
			delete(u.sent, heldKey(heldAt.Add(time.Minute), key))
			u.sent[channelKey("held:2026-10-31T15:56:00-24:00", key)] = heldAt
		}},
		{"hold after window", secondRun, func(u *unitState) {
			u.sent[heldKey(heldAt.Add(time.Minute), key)] = heldAt.Add(2 * time.Minute)
		}},
		{"hold after the clock", secondRun, func(u *unitState) {
			delete(u.sent, heldKey(heldAt.Add(time.Minute), key))
			holdAlert(u.sent, at.Add(2*time.Hour), at.Add(time.Hour), key)
		}},
		{"held again at recovery", secondRun, func(u *unitState) {
			markHandled(u, unit, heldAt, secondRun)
		}},
		{"held again after recovery", secondRun, func(u *unitState) {
			markHandled(u, unit, heldAt.Add(-time.Minute), secondRun)
		}},
		{"open episode", secondRun, func(u *unitState) {
			u.sent[channelKey("observed", report.UnitFailedKey(unit, other))] = heldAt
		}},
		{"episode awaiting its close", secondRun, func(u *unitState) {
			old := report.UnitFailedKey(unit, firstRun)
			u.sent[channelKey("observed", old)] = heldAt.Add(-time.Hour)
			u.repeats[recoveredKey(old)] = 1
		}},
		{"recovery marker alone", secondRun, func(u *unitState) {
			u.repeats[recoveredKey(key)] = 1
		}},
		{"held run already a later run", secondRun, func(u *unitState) {
			u.sent[failedRunKey(other, key)] = heldAt
		}},
		{"handled after the clock", secondRun, func(u *unitState) {
			markHandled(u, unit, at.Add(time.Hour), secondRun)
		}},
		{"held run a later run of another episode", secondRun, func(u *unitState) {
			u.sent[failedRunKey(secondRun, report.UnitFailedKey(unit, other))] = heldAt
		}},
		{"held-prefixed repeat", secondRun, func(u *unitState) {
			u.repeats[channelKey("held:garbage", key)] = 1
		}},
		{"held run already reminded", secondRun, func(u *unitState) {
			u.sent[remindedKey("ntfy", key)] = heldAt
		}},
		{"handled ID evicted", secondRun, evict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := staleUnitRecord(t, unit, tc.run, heldAt, tc.setup)
			before := readRecord(t, path)
			journalctl := newStandInSystemd(t).journalctl()
			for _, when := range []time.Time{at, at.Add(5 * time.Minute)} {
				ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
				soft, hard := staleGatewayStep(path, journalctl, when, ntfy, phone)
				if soft != nil || hard == nil || !strings.Contains(hard.Error(), unit) {
					t.Errorf("want a hard refusal naming the unit, got soft %v, hard %v", soft, hard)
				}
				for _, s := range []*policyRecorder{ntfy, phone} {
					if len(s.alerts) != 1 || !strings.HasPrefix(s.alerts[0].Key, report.UnitFailedKeyPrefix(unit)+"unrecorded-") {
						t.Errorf("%s: want one page of the sampled unit, got %v", s.name(), s.alerts)
						continue
					}
					a := s.alerts[0]
					for _, body := range []string{a.Body, a.PublicBody} {
						if !strings.HasSuffix(body, heldReleaseNote) {
							t.Errorf("missing reason for the unrecorded page: %s", body)
						}
					}
					if pushoverUnrecorded(a) != " "+pushoverHeldReleaseWarning {
						t.Errorf("missing Pushover warning: %q", pushoverUnrecorded(a))
					}
				}
				if !bytes.Equal(readRecord(t, path), before) {
					t.Fatal("refusal changed the record")
				}
			}
		})
	}
}

// The same refusal for the resolve-only data job: its page goes on every
// channel and the record is untouched, but, as for any of its delivery
// faults, the error is soft (unitStep).
func TestAStaleHandledDataJobSampleRefusesAnAmbiguousRelease(t *testing.T) {
	at := tuesday(17, 15)
	path := staleUnitRecord(t, dataJob, secondRun, at.Add(-5*time.Minute), func(u *unitState) {
		holdAlert(u.sent, at.Add(-4*time.Minute), at.Add(-5*time.Minute), report.UnitFailedKey(dataJob, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	})
	before := readRecord(t, path)
	rec := &policyRecorder{channel: "ntfy"}
	now := currentIs(unitSample{state: "failed", failed: true, invocation: firstRun})
	soft, hard := unitStep(path, nil, []string{dataJob}, nil, time.Time{}, newStandInSystemd(t).journalctl(), nil, []sender{rec}, nil, at, nil, false, time.Hour, nil, now, nil, &pagingPolicy{session: true})
	if hard != nil || soft == nil || !strings.Contains(soft.Error(), dataJob) {
		t.Errorf("want a soft refusal naming the job, got soft %v, hard %v", soft, hard)
	}
	if len(rec.alerts) != 1 || !strings.HasSuffix(rec.alerts[0].Body, heldReleaseNote) {
		t.Errorf("want one unrecorded page, got %v", rec.alerts)
	}
	if !bytes.Equal(readRecord(t, path), before) {
		t.Error("refusal changed the record")
	}
}

// With every delivery channel set aside, even a single named hold
// waits: nothing is consumed undelivered.
func TestAStaleHandledSampleWithNoDeliveringChannelKeepsTheHolds(t *testing.T) {
	for _, echo := range []bool{false, true} {
		t.Run(fmt.Sprintf("stdout=%t", echo), func(t *testing.T) {
			var out bytes.Buffer
			var senders []sender
			if echo {
				senders = append(senders, stdoutSender{out: &out})
			}
			path := staleUnitRecord(t, "ti-gateway.service", secondRun, lockSaturday.Add(-5*time.Minute), nil)
			before := readRecord(t, path)
			soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), lockSaturday, senders...)
			if soft != nil || hard != nil || out.Len() != 0 {
				t.Errorf("unexpected work without a sender: %v %v %q", soft, hard, out.String())
			}
			if !bytes.Equal(readRecord(t, path), before) {
				t.Error("consumed the hold with no delivery channel")
			}
		})
	}
}

// A refusal needs its own delivery even when the sampled run's issue
// remains open or was closed by hand, so it never reuses that run's key.
func TestAStaleHandledRefusalReachesGitHubDespiteAnEarlierIssue(t *testing.T) {
	const unit = "ti-gateway.service"
	key := report.UnitFailedKey(unit, firstRun)
	for _, open := range []bool{true, false} {
		t.Run(fmt.Sprintf("open=%t", open), func(t *testing.T) {
			at := lockSaturday
			path := staleUnitRecord(t, unit, secondRun, at.Add(-5*time.Minute), func(u *unitState) {
				u.repeats[recoveredKey(key)] = 1
				u.seen[channelKey(issuesChannel, key)] = true
			})
			tr := &fakeTracker{}
			if err := newIssues(tr).send(report.UnitFailedAlert(hostName(), unit, firstRun, "", at), 0); err != nil {
				t.Fatal(err)
			}
			tr.issues[0].open = open
			systemd := newStandInSystemd(t)
			systemd.say("sampled invocation failed")
			for i := 1; i <= 2; i++ {
				local := &policyRecorder{channel: "ntfy"}
				soft, hard := staleGatewayStep(path, systemd.journalctl(), at, newIssues(tr), local)
				if soft != nil || hard == nil {
					t.Fatalf("want hard refusal, got %v %v", soft, hard)
				}
				if len(local.alerts) != 1 || !strings.Contains(local.alerts[0].Body, "sampled invocation failed") {
					t.Fatalf("missing sampled journal line: %v", local.alerts)
				}
				if len(tr.issues) != i+1 || !strings.Contains(tr.issues[i].body, heldReleaseNote) || strings.Contains(tr.issues[i].body, issueMarker(key)) {
					t.Fatalf("refusal %d: want a fresh issue, got %d total", i, len(tr.issues))
				}
			}
		})
	}
}

// A failed save earlier under the same lock is said by a refusal too
// (alerts-and-dashboard.md, "Pushover details").
func TestAStaleHandledRefusalSaysAnEarlierSaveFailure(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	path := staleUnitRecord(t, unit, unnamedRun, at.Add(-5*time.Minute), nil)
	fault := errors.New("first save failed")
	flushes := failingFlushes{dir: filepath.Dir(path), files: true, only: 1}
	flushes.install(t, fault)
	samples := map[string]unitSample{unsavedUnit: {failed: true, invocation: firstRun}, unit: {failed: true, invocation: firstRun}}
	phone := &policyRecorder{channel: "pushover"}
	soft, hard := unitStep(path, []string{unsavedUnit, unit}, nil, samples, at, newStandInSystemd(t).journalctl(), nil, []sender{phone}, nil, at, nil, true, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
	if soft != nil || !errors.Is(hard, fault) || len(phone.alerts) != 2 {
		t.Fatalf("want failed save and two pages: %v %v %v", soft, hard, phone.alerts)
	}
	a := phone.alerts[1]
	if !strings.HasPrefix(a.Title, report.StateNotSavedTitle) || pushoverUnrecorded(a) == "" {
		t.Errorf("missing Pushover warning: %q %q", a.Title, pushoverUnrecorded(a))
	}
	for _, body := range []string{a.Body, a.PublicBody} {
		if !strings.HasSuffix(body, unitRecordUnsavedNote+heldReleaseNote) {
			t.Error("missing save or refusal warning")
		}
	}
}

// A unit named more than once is judged once per firing, so a refusal
// pages it once and reads its journal once before the next unit.
func TestAStaleHandledRefusalVisitsEachFailedUnitOnce(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	path := staleUnitRecord(t, unit, unnamedRun, at.Add(-5*time.Minute), nil)
	systemd := newStandInSystemd(t)
	systemd.say("sampled run failed")
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}, unsavedUnit: {failed: true, invocation: secondRun}}
	s := &policyRecorder{channel: "ntfy"}
	soft, hard := unitStep(path, []string{unit, unit, unsavedUnit, unit}, nil, samples, at, systemd.journalctl(), nil, []sender{s}, nil, at, nil, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
	if soft != nil || hard == nil || len(s.alerts) != 2 || pushoverUnrecorded(s.alerts[0]) == "" || s.alerts[1].Key != report.UnitFailedKey(unsavedUnit, secondRun) {
		t.Errorf("want one refusal then the next failure, got %d pages, soft %v hard %v", len(s.alerts), soft, hard)
	}
	if got := strings.Count(systemd.calls(), "_SYSTEMD_INVOCATION_ID="+firstRun); got != 1 {
		t.Errorf("got %d journal reads of the refused run, want 1", got)
	}
}

// An old, full handled history cannot prevent the release of a newer
// failure: only runs resolved since the hold could have evicted it.
func TestAStaleHandledSampleReleasesAHoldNewerThanAFullHistory(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	heldAt := at.Add(-5 * time.Minute)
	path := staleUnitRecord(t, unit, secondRun, heldAt, func(u *unitState) {
		for i := 1; i < maxHandledRuns; i++ {
			markHandled(u, unit, heldAt.Add(-time.Duration(i)*time.Hour), fmt.Sprintf("%032x", i))
		}
	})
	s := &policyRecorder{channel: "ntfy"}
	soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, s)
	key := report.UnitFailedKey(unit, secondRun)
	if soft != nil || hard != nil || len(s.alerts) != 1 || s.alerts[0].Key != key {
		t.Errorf("expected a recorded release, got soft %v hard %v, %d pages", soft, hard, len(s.alerts))
	}
	seen, sent, _, _, err := loadUnitRecord(path)
	if err != nil || !seen[channelKey(s.name(), key)] || !sent[channelKey("observed", key)].Equal(at) || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 {
		t.Errorf("release not saved: %v", err)
	}
}

// A sibling saw the held run recover after its hold. A stale failure
// sample leaves the hold for the healthy close and its recovered line,
// and pages nothing.
func TestAStaleHandledSampleLeavesARecoveredHoldForTheHealthyClose(t *testing.T) {
	const unit = "ti-gateway.service"
	heldAt := lockSaturday.Add(-time.Minute)
	until := heldAt.Add(time.Minute)
	path := staleUnitRecord(t, unit, secondRun, heldAt, nil)
	phone := &policyRecorder{channel: "pushover"}
	journalctl := newStandInSystemd(t).journalctl()
	var lines []string
	healthy := func(at time.Time, window func() time.Time) {
		t.Helper()
		soft, hard := unitStep(path, []string{unit}, nil, map[string]unitSample{unit: {state: "active"}}, at, journalctl, nil, []sender{phone}, nil, at, nil, false, time.Hour, window, nil, func(line string) { lines = append(lines, line) }, &pagingPolicy{session: true})
		if soft != nil || hard != nil {
			t.Fatal(errors.Join(soft, hard))
		}
	}
	healthy(heldAt.Add(30*time.Second), func() time.Time { return until })
	before := readRecord(t, path)
	soft, hard := staleGatewayStep(path, journalctl, until, phone)
	if soft != nil || hard != nil || len(phone.alerts) != 0 || !bytes.Equal(before, readRecord(t, path)) {
		t.Errorf("already recovered hold: soft %v hard %v, %d pages", soft, hard, len(phone.alerts))
	}
	healthy(until.Add(time.Minute), nil)
	_, sent, _, _, err := loadUnitRecord(path)
	if err != nil || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 || len(lines) != 1 || lines[0] != recoveredLine(unit, until) {
		t.Errorf("healthy close: %v %v %v", sent, lines, err)
	}
}

// A resolve-only check asks systemd under the lock. Even if it names a
// handled run, the held failure pages once, with no reminders. A delivery
// error stays soft and a save error stays hard.
func TestAStaleHandledDataJobSamplePagesItsNewerHeldRun(t *testing.T) {
	for _, tc := range []struct {
		name           string
		delivery, save bool
	}{
		{name: "delivered without reminders"},
		{name: "failed delivery", delivery: true},
		{name: "failed save", save: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := tuesday(17, 15)
			path := staleUnitRecord(t, dataJob, secondRun, at.Add(-5*time.Minute), nil)
			systemd := newStandInSystemd(t)
			r := &refusingHost{relay: &relay{sent: map[string][]string{}}, host: pdHost, down: tc.delivery}
			fault := errors.New("unit record flush failed")
			if tc.save {
				flushes := failingFlushes{dir: filepath.Dir(path), files: true}
				flushes.install(t, fault)
			}
			soft, hard := dataStep(t, r, path, systemd, at, currentIs(unitSample{state: "failed", failed: true, invocation: firstRun}))
			if (soft != nil) != tc.delivery || (hard != nil) != tc.save || (tc.save && !errors.Is(hard, fault)) {
				t.Errorf("soft %v, hard %v, want only delivery soft and save hard", soft, hard)
			}
			if pagesFor(r.relay, ntfyHost, dataJob) != 1 || !strings.Contains(systemd.calls(), "_SYSTEMD_INVOCATION_ID="+secondRun) {
				t.Error("the held run did not page in the releasing check")
			}
			if tc.save {
				return
			}
			if tc.delivery {
				if pagesFor(r.relay, pdHost, dataJob) != 0 {
					t.Fatal("the failing channel unexpectedly took a page")
				}
				r.down = false
			}
			// Later checks sample the held run itself (the normal path),
			// so the channel that missed it takes it once.
			for _, after := range []time.Duration{5 * time.Minute, unitReminderInterval} {
				if soft, hard := dataStep(t, r, path, systemd, at.Add(after), currentIs(unitSample{state: "failed", failed: true, invocation: secondRun})); soft != nil || hard != nil {
					t.Fatal(errors.Join(soft, hard))
				}
				for _, host := range []string{ntfyHost, pdHost} {
					if n := pagesFor(r.relay, host, dataJob); n != 1 {
						t.Errorf("%s after %s got %d first pages, want one", host, after, n)
					}
					if n := count(r.to(host), dataJob+" still failing"); n != 0 {
						t.Errorf("%s after %s got %d reminders for a resolve-only job", host, after, n)
					}
				}
			}
		})
	}
}

// A resolve-only release routed by the paging policy saves before it
// sends. When that first save fails the page still goes, saying the
// state was not saved, and the firing fails (ADR 0019, "Alerting").
func TestAStaleHandledDataJobReleaseSaysAFailedPreSendSave(t *testing.T) {
	at := tuesday(17, 15)
	path := staleUnitRecord(t, dataJob, secondRun, at.Add(-5*time.Minute), nil)
	systemd := newStandInSystemd(t)
	fault := errors.New("unit record flush failed")
	flushes := failingFlushes{dir: filepath.Dir(path), files: true, only: 1}
	flushes.install(t, fault)
	rec := &policyRecorder{channel: "ntfy"}
	now := currentIs(unitSample{state: "failed", failed: true, invocation: firstRun})
	samples := map[string]unitSample{dataJob: {failed: true, invocation: firstRun}}
	_, hard := unitStep(path, nil, []string{dataJob}, samples, time.Time{}, systemd.journalctl(), nil, []sender{rec}, nil, at, nil, sessionNear(at), time.Hour, nil, now, nil, &pagingPolicy{session: true})
	if !errors.Is(hard, fault) || flushes.writes == 0 {
		t.Fatalf("hard %v after %d writes, want the pre-send save fault", hard, flushes.writes)
	}
	if len(rec.alerts) != 1 || rec.alerts[0].Key != report.UnitFailedKey(dataJob, secondRun) || !strings.HasPrefix(rec.alerts[0].Title, report.StateNotSavedTitle) {
		t.Fatalf("want the released run paged saying the state was not saved: %v", rec.alerts)
	}
}

// heldBesideExpiredReceipts is a stale Gateway record whose two holds each
// sit beside a Pushover receipt past its emergency's life and margin: one of
// the held run itself, one of an alert whose key is the tail of the other
// hold's key after an embedded separator. The receipt prune forgets both
// alerts, and a hold is never forgotten with them: holds clear only through
// their own release or refusal (alerts-and-dashboard.md, "Maintenance
// windows"; ADR 0019, "Alerting": a duplicate is better than a missed
// failure). It returns the record's path and the holds' keys.
func heldBesideExpiredReceipts(t *testing.T, at time.Time, setup func(*unitState)) (path string, holds []string) {
	t.Helper()
	const unit = "ti-gateway.service"
	heldAt := at.Add(-5 * time.Minute)
	expired := at.Add(-24 * time.Hour)
	key := report.UnitFailedKey(unit, secondRun)
	piped := report.UnitFailedKey(unit, "bad") + "|halted:x"
	path = staleUnitRecord(t, unit, secondRun, heldAt, func(u *unitState) {
		u.seen[receiptKey("r", expired, key)] = true
		holdAlert(u.sent, heldAt.Add(time.Minute), heldAt, piped)
		u.seen[receiptKey("s", expired, "halted:x")] = true
		if setup != nil {
			setup(u)
		}
	})
	return path, []string{heldKey(heldAt.Add(time.Minute), key), heldKey(heldAt.Add(time.Minute), piped)}
}

// Every site that takes the unit-failure record's lock prunes receipts
// first, and none of them loses a hold to the prune.
func TestAReceiptPruneAtAnyLockLeavesEveryHold(t *testing.T) {
	at := lockSaturday
	for _, tc := range []struct {
		name  string
		setup func(*unitState)
		site  func(t *testing.T, path string) error
	}{
		{"the hook for another unit", nil, func(t *testing.T, path string) error {
			return notifyAt(t, &relay{sent: map[string][]string{}}, filepath.Dir(path), newStandInSystemd(t), twoChannels(), at, "ti-adapter-boost.service")
		}},
		{"the clear of another unit", nil, func(_ *testing.T, path string) error {
			return clearUnit(path, "ti-adapter-boost.service", "", nil, nil, at)
		}},
		{"a Gateway hold", nil, func(_ *testing.T, path string) error {
			return holdGateway(path, "synthetic", at.Add(time.Hour), at)
		}},
		{"a Gateway hold's close", func(u *unitState) {
			holdAlert(u.sent, at.Add(-time.Minute), at.Add(-2*time.Minute), gatewayHeldKey("synthetic"))
		}, func(_ *testing.T, path string) error {
			return closeGatewayHold(path, "synthetic", true, at, nil)
		}},
		{"an echo-only firing", nil, func(t *testing.T, path string) error {
			soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, stdoutSender{out: &bytes.Buffer{}})
			return errors.Join(soft, hard)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, holds := heldBesideExpiredReceipts(t, at, tc.setup)
			if err := tc.site(t, path); err != nil {
				t.Fatal(err)
			}
			seen, sent, _, _, err := loadUnitRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			if seen[receiptKey("r", at.Add(-24*time.Hour), report.UnitFailedKey("ti-gateway.service", secondRun))] {
				t.Error("the expired receipt was not pruned")
			}
			for _, h := range holds {
				if _, ok := sent[h]; !ok {
					t.Errorf("the prune dropped the hold %q: %v", h, sent)
				}
			}
		})
	}
}

// An unrelated alert's expired Pushover receipt, pruned under the lock, does
// not change the stale check of any unit: the one releasable hold is
// released and paged under its own key, on Pushover too while the session
// is near; off session Pushover is kept for capital-safety and escalations
// (alerts-and-dashboard.md, "Maintenance windows" and "Paging invariant").
func TestAnUnrelatedReceiptPruneLeavesTheStaleReleaseAlone(t *testing.T) {
	const unit = "ti-gateway.service"
	for _, tc := range []struct {
		name      string
		at        time.Time
		wantPhone bool
	}{
		{"off session", lockSaturday, false},
		{"in session", tuesday(11, 0), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := tc.at
			path := staleUnitRecord(t, unit, secondRun, at.Add(-5*time.Minute), func(u *unitState) {
				u.seen[receiptKey("r", at.Add(-24*time.Hour), "halted:x")] = true
			})
			ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
			soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, ntfy, phone)
			if soft != nil || hard != nil {
				t.Fatalf("want the release, got soft %v, hard %v", soft, hard)
			}
			key := report.UnitFailedKey(unit, secondRun)
			if len(ntfy.alerts) != 1 || ntfy.alerts[0].Key != key {
				t.Errorf("ntfy: want one page of the released run, got %v", ntfy.alerts)
			}
			if tc.wantPhone && len(phone.alerts) == 0 {
				t.Error("pushover: want the released run paged, got no page")
			}
			for _, a := range phone.alerts {
				if a.Key != key {
					t.Errorf("pushover: want only the released run's page, got %v", phone.alerts)
				}
			}
		})
	}
}

// pruneAndReload takes the record's lock at at, so that its receipt prune
// runs and is saved, and reloads the record from disk.
func pruneAndReload(t *testing.T, path string, at time.Time) *unitState {
	t.Helper()
	if err := withUnitState(path, at, func(*unitState) error { return nil }); err != nil {
		t.Fatal(err)
	}
	seen, sent, repeats, baselines, err := loadUnitRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	return &unitState{path: path, seen: seen, sent: sent, repeats: repeats, baselines: baselines}
}

// assertStaleRefusal runs a stale firing on ntfy and Pushover and wants the
// refusal: a hard error naming the unit and one unrecorded page on each.
func assertStaleRefusal(t *testing.T, path, unit string, at time.Time) {
	t.Helper()
	ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
	soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, ntfy, phone)
	if soft != nil || hard == nil || !strings.Contains(hard.Error(), unit) {
		t.Errorf("want a hard refusal naming the unit, got soft %v, hard %v", soft, hard)
	}
	for _, s := range []*policyRecorder{ntfy, phone} {
		if len(s.alerts) != 1 || !strings.HasPrefix(s.alerts[0].Key, report.UnitFailedKeyPrefix(unit)+"unrecorded-") {
			t.Errorf("%s: want one unrecorded page of the unit, got %v", s.name(), s.alerts)
		}
	}
}

// An episode whose last record is an expired Pushover receipt is forgotten
// by the prune, but not its later run while that run is held: the held run
// is still a later run of an episode after the saved prune is reloaded, so
// the stale check refuses it and pages unrecorded rather than taking it for
// a new failure (alerts-and-dashboard.md, "Maintenance windows"; ADR 0019,
// "Alerting": a duplicate is better than a missed failure).
func TestAReceiptPruneKeepsTheLaterRunOfAHeldRun(t *testing.T) {
	const unit = "ti-gateway.service"
	const episode = "cccccccccccccccccccccccccccccccc"
	at := lockSaturday
	heldAt := at.Add(-5 * time.Minute)
	other := report.UnitFailedKey(unit, episode)
	later := failedRunKey(secondRun, other)
	path := staleUnitRecord(t, unit, secondRun, heldAt, func(u *unitState) {
		u.sent[channelKey("observed", other)] = heldAt.Add(-time.Hour)
		u.sent[later] = heldAt.Add(-30 * time.Minute)
		u.seen[receiptKey("r", at.Add(-24*time.Hour), other)] = true
	})
	u := pruneAndReload(t, path, at)
	if u.seen[receiptKey("r", at.Add(-24*time.Hour), other)] {
		t.Fatal("the expired receipt was not pruned")
	}
	if _, ok := u.sent[later]; !ok {
		t.Fatalf("the prune forgot the held run's later-run entry: %v", u.sent)
	}
	if run, ok := releasableRun(u, unit, at); ok {
		t.Fatalf("the held run %q was accepted as a new episode", run)
	}
	assertStaleRefusal(t, path, unit, at)
}

// A held-prefixed entry in the repeats, the ambiguous shape the stale check
// must refuse, is kept by a prune that forgets its alert, so the reloaded
// record is still refused with an unrecorded page (alerts-and-dashboard.md,
// "Maintenance windows").
func TestAReceiptPruneKeepsAHeldPrefixedRepeat(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	heldAt := at.Add(-5 * time.Minute)
	key := report.UnitFailedKey(unit, secondRun)
	odd := channelKey("held:garbage", key)
	path := staleUnitRecord(t, unit, secondRun, heldAt, func(u *unitState) {
		u.repeats[odd] = 1
		u.seen[receiptKey("r", at.Add(-24*time.Hour), key)] = true
	})
	u := pruneAndReload(t, path, at)
	if u.seen[receiptKey("r", at.Add(-24*time.Hour), key)] {
		t.Fatal("the expired receipt was not pruned")
	}
	if u.repeats[odd] != 1 {
		t.Fatalf("the prune forgot the held-prefixed repeat: %v", u.repeats)
	}
	if run, ok := releasableRun(u, unit, at); ok {
		t.Fatalf("the damaged record was accepted as releasable: %q", run)
	}
	assertStaleRefusal(t, path, unit, at)
}
