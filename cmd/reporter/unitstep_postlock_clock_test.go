package main

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The firing reads the failure just before the scheduled interruption ends.
// While it waits for the lock, the window closes and the hook can page first
// (alerts-and-dashboard.md, "Paging invariant" and "Maintenance windows").
func TestUnitStepAfterQuietWindowEndsDuringLockWait(t *testing.T) {
	end := lockSaturday.Add(-11 * time.Hour) // 01:00 ET
	at := end.Add(-time.Second)
	key := report.UnitFailedKey(lockUnit, firstRun)
	for _, tc := range []string{"first page", "hook emergency", "later run reminder"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "unit-failures.json")
			systemd := newStandInSystemd(t)
			settings := quietWindowAt(t, dir)
			settings["TI_ESCALATE_AFTER"] = "0"
			settings["MONITOR_UNIT"], settings["MONITOR_INVOCATION_ID"] = lockUnit, firstRun
			getenv := withSettings(settings, withPushover)
			policy, err := loadPagingPolicy(getenv)
			if err != nil {
				t.Fatal(err)
			}
			phone := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}
			ntfy := &policyRecorder{channel: "ntfy"}
			run := firstRun
			if tc == "later run reminder" {
				run = secondRun
				took := end.Add(-2 * unitReminderInterval) // Before the interruption.
				ck := channelKey("pushover", key)
				if err := saveState(path, map[string]bool{ck: true}, map[string]time.Time{ck: took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
					t.Fatal(err)
				}
			}
			release := heldLock(t, path)
			fakeUnitLockClock(t, at, func(now time.Time) {
				if now.Before(end) {
					return
				}
				release()
				if tc == "hook emergency" {
					transport := &pagingReceiptTransport{}
					if err := notifyAt(t, transport, dir, systemd, getenv, now, lockUnit, "-channel", "pushover", "-maintenance", filepath.Join(dir, "maintenance.json")); err != nil {
						t.Fatal(err)
					}
					if !slices.Equal(transport.paths, []string{"/1/messages.json"}) {
						t.Fatalf("hook requests = %v, want one emergency", transport.paths)
					}
				}
			})
			samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: run}}
			soft, hard := unitStep(path, []string{lockUnit}, nil, samples, at.Add(-time.Second), systemd.journalctl(), nil,
				[]sender{ntfy, phone}, nil, at, unitLockNow, false, time.Hour, nil, nil, nil, policy)
			if soft != nil || hard != nil {
				t.Fatalf("unit step: soft %v, hard %v", soft, hard)
			}
			seen, sent, _, _, err := loadUnitRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := sent[channelKey("ntfy", key)]; !got.Equal(at) {
				t.Errorf("page ordering stamp = %v, want pre-lock reading %v", got, at)
			}
			if tc == "hook emergency" {
				if len(phone.cancelled) != 0 || len(phone.alerts) != 0 {
					t.Errorf("firing cancelled %v and sent %d pages, want the hook emergency left ringing", phone.cancelled, len(phone.alerts))
				}
				receipt := channelKey(receiptChannel("pushover", "synthetic", end)+":"+string(report.Operational), key)
				if !seen[receipt] || seen["cancel:"+receipt] {
					t.Error("hook receipt missing or queued for cancellation")
				}
				return
			}
			if tc == "later run reminder" {
				if got := sent[failedRunKey(run, key)]; !got.Equal(at) {
					t.Errorf("later run stamp = %v, want %v", got, at)
				}
			} else if got := sent[channelKey("observed", key)]; !got.Equal(at) {
				t.Errorf("observation = %v, want %v", got, at)
			}
			if len(phone.alerts) != 1 {
				t.Fatalf("Pushover sends after interruption = %d, want 1", len(phone.alerts))
			}
			receipt := channelKey(receiptChannel("pushover", "synthetic-1", end)+":"+string(report.Operational), key)
			if !seen[receipt] || !sent[remindedKey("pushover", key)].Equal(end) {
				t.Errorf("receipt and reminder baseline must use delivery time %v", end)
			}
		})
	}
}

// A recovery cancels only receipts still live when the firing can act on
// them (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
func TestUnitStepRecoverySkipsReceiptThatExpiredDuringLockWait(t *testing.T) {
	at := lockSaturday
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	key := report.UnitFailedKey(lockUnit, firstRun)
	ck := channelKey("pushover", key)
	took := at.Add(-pushoverExpire - receiptMargin)
	receipt := channelKey(receiptChannel("pushover", "synthetic", took)+":"+string(report.Operational), key)
	// Only the initial prune touches the unsampled job's receipt.
	other := channelKey(receiptChannel("pushover", "other", took)+":"+string(report.Operational), report.UnitFailedKey("ti-data.service", firstRun))
	if err := saveState(path, map[string]bool{ck: true, receipt: true, other: true}, map[string]time.Time{ck: took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	release := heldLock(t, path)
	fakeUnitLockClock(t, at, func(time.Time) { release() })
	transport := &pagingReceiptTransport{}
	phone := &pushoverSender{url: "https://synthetic.test/1/messages.json", client: &http.Client{Transport: transport}}
	healthy := map[string]unitSample{lockUnit: {state: "active"}}
	soft, hard := unitStep(path, []string{lockUnit}, nil, healthy, at, "", nil,
		[]sender{phone}, nil, at, unitLockNow, false, time.Hour, nil, nil, nil, nil)
	if soft != nil || hard != nil {
		t.Fatalf("unit step: soft %v, hard %v", soft, hard)
	}
	if len(transport.paths) != 0 {
		t.Errorf("recovery sent %v for an expired receipt", transport.paths)
	}
	seen, _, _, _, err := loadUnitRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	if seen[ck] || seen[receipt] || seen["cancel:"+receipt] {
		t.Error("recovery left an open page or pending cancellation")
	}
	if seen[other] {
		t.Error("post-lock prune left the unsampled job's expired receipt")
	}
}

// The job's receipt is live at the initial prune but expires while
// systemd answers (alerts-and-dashboard.md, "Paging invariant").
func TestUnitStepRecoverySkipsReceiptThatExpiredAfterPrune(t *testing.T) {
	const job = "ti-data.service"
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	at := lockSaturday
	took := at.Add(-pushoverExpire - receiptMargin)
	key := report.UnitFailedKey(job, firstRun)
	ck := channelKey("pushover", key)
	receipt := channelKey(receiptChannel("pushover", "synthetic", took)+":"+string(report.Operational), key)
	if err := saveState(path, map[string]bool{ck: true, receipt: true}, map[string]time.Time{ck: took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	now := at
	current := func(string) (unitSample, error) {
		now = at.Add(time.Second)
		return unitSample{state: "inactive", invocation: secondRun}, nil
	}
	transport := &pagingReceiptTransport{}
	phone := &pushoverSender{url: "https://synthetic.test/1/messages.json", client: &http.Client{Transport: transport}}
	soft, hard := unitStep(path, nil, []string{job}, nil, at, "", nil,
		[]sender{phone}, nil, at, func() time.Time { return now }, false, time.Hour, nil, current, nil, nil)
	if soft != nil || hard != nil {
		t.Fatalf("unit step: soft %v, hard %v", soft, hard)
	}
	if len(transport.paths) != 0 {
		t.Errorf("resolve sent %v for a receipt that expired after pruning", transport.paths)
	}
	seen, _, _, _, err := loadUnitRecord(path)
	if err != nil || seen[ck] || seen[receipt] || seen["cancel:"+receipt] {
		t.Errorf("recovery did not clear the expired receipt and page: %v", err)
	}
}

// An engine failure becomes capital-safety at 05:30 ET even if the journal
// read began earlier (alerts-and-dashboard.md, "Paging invariant").
func TestPeriodicUnitPageRechecksSessionAfterJournal(t *testing.T) {
	boundary := time.Date(2026, 10, 30, 5, 30, 0, 0, newYork)
	at := boundary.Add(-time.Second)
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	systemd := newStandInSystemd(t)
	clock := func() time.Time {
		if systemd.calls() == "" {
			return at
		}
		return boundary
	}
	ntfy := &policyRecorder{channel: "ntfy"}
	phone := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	soft, hard := unitStep(path, []string{lockUnit}, nil, samples, at, systemd.journalctl(), nil,
		[]sender{ntfy, phone}, nil, at, clock, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
	if soft != nil || hard != nil {
		t.Fatalf("unit step: soft %v, hard %v", soft, hard)
	}
	if len(ntfy.alerts) != 1 || len(phone.alerts) != 1 {
		t.Fatalf("pages after session boundary: ntfy %d, Pushover %d, want one each", len(ntfy.alerts), len(phone.alerts))
	}
	seen, sent, _, _, err := loadUnitRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	key := report.UnitFailedKey(lockUnit, firstRun)
	for _, channel := range []string{"observed", "ntfy", "pushover"} {
		if got := sent[channelKey(channel, key)]; !got.Equal(at) {
			t.Errorf("%s stamp = %v, want reading %v", channel, got, at)
		}
	}
	receipt := channelKey(receiptChannel("pushover", "synthetic-1", boundary)+":"+string(report.CapitalSafety), key)
	if !seen[receipt] || !sent[remindedKey("pushover", key)].Equal(boundary) {
		t.Error("missing capital-safety receipt or reminder baseline at delivery")
	}
}

// seedUnitEmergencies saves two operational emergencies of one episode.
// Only the first has a pending cancellation (alerts-and-dashboard.md,
// "Paging invariant").
func seedUnitEmergencies(t *testing.T, path, unit string, took time.Time) (old, fresh string) {
	t.Helper()
	key := report.UnitFailedKey(unit, firstRun)
	ck := channelKey("pushover", key)
	old = channelKey(receiptChannel("pushover", "pending", took)+":"+string(report.Operational), key)
	fresh = channelKey(receiptChannel("pushover", "fresh", took)+":"+string(report.Operational), key)
	seen := map[string]bool{ck: true, old: true, "cancel:" + old: true, fresh: true}
	if err := saveState(path, seen, map[string]time.Time{ck: took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	return old, fresh
}

// Whether the journal reads or ntfy delivery cross into a quiet window,
// cancel each operational emergency once and retain failed requests past
// the window (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
func TestPeriodicUnitQuietWindowEntry(t *testing.T) {
	for _, during := range []string{"journal", "ntfy before reminder"} {
		t.Run(during, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "unit-failures.json")
			systemd := newStandInSystemd(t)
			start := lockSaturday.Add(11*time.Hour + 40*time.Minute)
			at := start.Add(-time.Second)
			schedule, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["daily"],"start":"23:40","end":"23:45","zone":"America/New_York"}]}`))
			if err != nil {
				t.Fatal(err)
			}
			policy := &pagingPolicy{schedule: schedule}
			old, fresh := seedUnitEmergencies(t, path, lockUnit, at.Add(-time.Minute))
			ntfy := &policyRecorder{channel: "ntfy"}
			phone := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}, fail: true}
			clock := func() time.Time {
				if (during == "journal" && systemd.calls() != "") || len(ntfy.alerts) > 0 {
					return start
				}
				return at
			}
			samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
			step := func(readAt time.Time, clock func() time.Time) error {
				t.Helper()
				soft, hard := unitStep(path, []string{lockUnit}, nil, samples, readAt, systemd.journalctl(), nil,
					[]sender{ntfy, phone}, nil, readAt, clock, false, time.Hour, nil, nil, nil, policy)
				if soft != nil {
					t.Fatal(soft)
				}
				return hard
			}
			if err := step(at, clock); err == nil {
				t.Fatal("missing cancellation failure")
			}
			if len(ntfy.alerts) != 1 || strings.HasPrefix(ntfy.alerts[0].Body, "scheduled IBKR interruption.") != (during == "journal") {
				t.Error("ntfy page missing or quiet-window marking disagrees with delivery time")
			}
			if !slices.Equal(phone.cancelled, []string{"pending", "fresh"}) {
				t.Errorf("cancelled %v, want pending then fresh once each", phone.cancelled)
			}
			seen, _, _, _, err := loadUnitRecord(path)
			if err != nil {
				t.Fatal(err)
			}
			if !seen["cancel:"+fresh] || !seen["cancel:"+old] {
				t.Fatal("failed requests missing after entry")
			}
			phone.fail, phone.cancelled = false, nil
			if err := step(start.Add(5*time.Minute), nil); err != nil {
				t.Fatal(err)
			}
			slices.Sort(phone.cancelled)
			if !slices.Equal(phone.cancelled, []string{"fresh", "pending"}) {
				t.Errorf("retried after window: %v, want both requests", phone.cancelled)
			}
			seen, _, _, _, err = loadUnitRecord(path)
			if err != nil || seen[fresh] || seen[old] || seen["cancel:"+fresh] || seen["cancel:"+old] {
				t.Errorf("retried receipts not cleared: %v", err)
			}
		})
	}
}

// The reporter's own recovery can be the firing's only unit lock wait.
// An expired receipt must not fail the firing (ADR 0019, "Alerting").
func TestUnitSelfRecoverySkipsReceiptThatExpiredDuringLockWait(t *testing.T) {
	const self = "ti-reporter@boost.service"
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	at := lockSaturday
	took := at.Add(-pushoverExpire - receiptMargin)
	key := report.UnitFailedKey(self, firstRun)
	ck := channelKey("pushover", key)
	receipt := channelKey(receiptChannel("pushover", "expired", took)+":"+string(report.Operational), key)
	if err := saveState(path, map[string]bool{ck: true, receipt: true}, map[string]time.Time{ck: took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	release := heldLock(t, path)
	fakeUnitLockClock(t, at, func(time.Time) { release() })
	transport := &pagingReceiptTransport{fail: true}
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "pushover", "-self-unit", self}
	if err := run(args, withPushover, unitLockNow, io.Discard, &http.Client{Transport: transport}); err != nil {
		t.Fatalf("self-recovery failed: %v, requests %v", err, transport.paths)
	}
	if !unitLockNow().After(at) || slices.Contains(transport.paths, "/1/receipts/expired/cancel.json") {
		t.Errorf("expected a lock wait and no expired cancellation, got %v at %v", transport.paths, unitLockNow())
	}
	seen, _, _, _, err := loadUnitRecord(path)
	if err != nil || seen[ck] || seen[receipt] || seen["cancel:"+receipt] {
		t.Errorf("self-recovery did not clear the page and receipt: %v", err)
	}
}

// The lock timeout does not establish that the unit is still failed.
// The fallback names the sample but routes as near even off-session
// (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
func TestUnitUnrecordedPageKeepsFailureReading(t *testing.T) {
	at := lockSaturday
	path, _ := lockCase(t, "held")
	fakeUnitLockClock(t, at, func(time.Time) {})
	var routedAt time.Time
	clock := func() time.Time {
		routedAt = unitLockNow()
		return routedAt
	}
	phone := &policyRecorder{channel: "pushover"}
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	soft, hard := unitStep(path, []string{lockUnit}, nil, samples, at, newStandInSystemd(t).journalctl(), nil,
		[]sender{phone}, nil, at, clock, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
	if soft != nil || hard == nil || len(phone.alerts) != 1 {
		t.Fatalf("want lock failure and one page, got soft %v, hard %v, pages %d", soft, hard, len(phone.alerts))
	}
	if !routedAt.Equal(at.Add(unitLockWait)) {
		t.Errorf("fallback clock = %v, want end of lock wait", routedAt)
	}
	a := phone.alerts[0]
	want := "is failed as of " + at.UTC().Format(time.RFC3339)
	if !a.At.Equal(at) || !strings.Contains(a.Body, want) || !strings.Contains(a.PublicBody, want) {
		t.Errorf("unrecorded page timestamp = %v, want failure reading %v in both texts", a.At, at)
	}
}

// The trading failure was sampled before the lock. The data failure is
// first observed only when systemd answers under it, so the escalation
// delays start separately (alerts-and-dashboard.md, "Paging invariant").
func TestUnitResolveOnlyEscalatesFromItsOwnReading(t *testing.T) {
	const job = "ti-data.service"
	const delay = 30 * time.Second
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	systemd := newStandInSystemd(t)
	at := lockSaturday
	jobAt := at.Add(40 * time.Second)
	now := at
	clock := func() time.Time { return now }
	failed := unitSample{failed: true, state: "failed", invocation: firstRun}
	current := func(string) (unitSample, error) {
		now = jobAt
		return failed, nil
	}
	phone := &policyRecorder{channel: "pushover"}
	ntfy := &policyRecorder{channel: "ntfy"}
	policy := &pagingPolicy{after: delay}
	step := func(readAt time.Time) {
		t.Helper()
		soft, hard := unitStep(path, []string{lockUnit}, []string{job}, map[string]unitSample{lockUnit: failed},
			readAt, systemd.journalctl(), nil, []sender{ntfy, phone}, nil, readAt, clock, false, time.Hour, nil, current, nil, policy)
		if soft != nil || hard != nil {
			t.Fatalf("unit step: soft %v, hard %v", soft, hard)
		}
	}
	step(at)
	if len(phone.alerts) != 0 || len(ntfy.alerts) != 2 {
		t.Errorf("first observation: ntfy %d, Pushover %d, want 2 and 0", len(ntfy.alerts), len(phone.alerts))
	}
	_, sent, _, _, err := loadUnitRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	for unit, want := range map[string]time.Time{lockUnit: at, job: jobAt} {
		key := report.UnitFailedKey(unit, firstRun)
		for _, ch := range []string{"observed", "escalation", "ntfy"} {
			if got := sent[channelKey(ch, key)]; !got.Equal(want) {
				t.Errorf("%s %s = %v, want %v", unit, ch, got, want)
			}
		}
	}
	current = currentIs(failed)
	now = jobAt.Add(delay - time.Second)
	step(now)
	if len(phone.alerts) != 1 || phone.alerts[0].Key != report.UnitFailedKey(lockUnit, firstRun) {
		t.Fatal("only the trading failure should have escalated")
	}
	now = jobAt.Add(delay)
	step(now)
	if len(phone.alerts) != 2 || phone.alerts[1].Key != report.UnitFailedKey(job, firstRun) {
		t.Error("data failure did not escalate at its own deadline")
	}
}

// A data job has no reminder to catch a quiet window that opens during
// a pending cancellation (alerts-and-dashboard.md, "Paging invariant").
func TestPeriodicUnitQuietWindowDuringCancellationWithoutAnotherPage(t *testing.T) {
	const job = "ti-data.service"
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	start := lockSaturday.Add(11*time.Hour + 40*time.Minute)
	at := start.Add(-time.Second)
	policy, err := loadPagingPolicy(withSettings(quietWindowAt(t, t.TempDir()), withPushover))
	if err != nil {
		t.Fatal(err)
	}
	seedUnitEmergencies(t, path, job, at.Add(-time.Minute))
	phone := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}
	clock := func() time.Time {
		if len(phone.cancelled) > 0 {
			return start
		}
		return at
	}
	failed := unitSample{failed: true, state: "failed", invocation: firstRun}
	soft, hard := unitStep(path, nil, []string{job}, nil, at, "", nil, []sender{phone}, nil,
		at, clock, false, time.Hour, nil, currentIs(failed), nil, policy)
	if soft != nil || hard != nil {
		t.Fatalf("unit step: soft %v, hard %v", soft, hard)
	}
	if len(phone.alerts) != 0 || !slices.Equal(phone.cancelled, []string{"pending", "fresh"}) {
		t.Errorf("got %d pages, cancellations %v, want no page and both cancellations", len(phone.alerts), phone.cancelled)
	}
}

// diskCheckSender reads the saved record at each cancellation, as a reporter
// stopped during the request would leave it.
type diskCheckSender struct {
	incidentReceiptSender
	path    string
	durable []bool
}

func (s *diskCheckSender) cancel(receipt string) error {
	seen, _, _, _, err := loadUnitRecord(s.path)
	saved := false
	for k := range seen {
		if strings.HasPrefix(k, "cancel:receipt:pushover:"+receipt+":") {
			saved = true
		}
	}
	s.durable = append(s.durable, err == nil && saved)
	return s.incidentReceiptSender.cancel(receipt)
}

// A quiet window found by the firing's first route saves the cancellation
// request before trying it, so a reporter stopped during the request leaves
// it for the next firing even after the window ends (ADR 0019, "Alerting":
// delivery state is durable; alerts-and-dashboard.md, "Paging invariant").
func TestPeriodicUnitQuietWindowSavesCancellationBeforeTrying(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	systemd := newStandInSystemd(t)
	at := lockSaturday.Add(11*time.Hour + 41*time.Minute) // inside 23:40-23:45 ET
	policy, err := loadPagingPolicy(withSettings(quietWindowAt(t, t.TempDir()), withPushover))
	if err != nil {
		t.Fatal(err)
	}
	key := report.UnitFailedKey(lockUnit, firstRun)
	ck := channelKey("pushover", key)
	took := at.Add(-time.Minute)
	fresh := channelKey(receiptChannel("pushover", "fresh", took)+":"+string(report.Operational), key)
	if err := saveState(path, map[string]bool{ck: true, fresh: true}, map[string]time.Time{ck: took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	phone := &diskCheckSender{incidentReceiptSender: incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}, path: path}
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	soft, hard := unitStep(path, []string{lockUnit}, nil, samples, at, systemd.journalctl(), nil,
		[]sender{phone}, nil, at, nil, false, time.Hour, nil, nil, nil, policy)
	if soft != nil || hard != nil {
		t.Fatalf("unit step: soft %v, hard %v", soft, hard)
	}
	if !slices.Equal(phone.cancelled, []string{"fresh"}) || !slices.Equal(phone.durable, []bool{true}) {
		t.Errorf("cancelled %v, saved first %v, want fresh once with its request on disk", phone.cancelled, phone.durable)
	}
}

// A reminder states the failure as of the systemd reading, not the later
// clock read under the lock after a slow page (alerts-and-dashboard.md,
// "Paging invariant").
func TestUnitReminderDatedAtFailureReading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	systemd := newStandInSystemd(t)
	readAt := lockSaturday
	key := report.UnitFailedKey(lockUnit, firstRun)
	ck := channelKey("ntfy", key)
	took := readAt.Add(-2 * time.Hour)
	if err := saveState(path, map[string]bool{ck: true}, map[string]time.Time{ck: took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	ntfy := &policyRecorder{channel: "ntfy"}
	later := readAt.Add(2 * time.Minute)
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	soft, hard := unitStep(path, []string{lockUnit}, nil, samples, readAt, systemd.journalctl(), nil,
		[]sender{ntfy}, nil, readAt, func() time.Time { return later }, false, time.Hour, nil, nil, nil, nil)
	if soft != nil || hard != nil {
		t.Fatalf("unit step: soft %v, hard %v", soft, hard)
	}
	if len(ntfy.alerts) != 1 {
		t.Fatalf("got %d reminders, want 1", len(ntfy.alerts))
	}
	asOf := "as of " + readAt.UTC().Format(time.RFC3339)
	if a := ntfy.alerts[0]; !strings.Contains(a.Body, asOf) || !strings.Contains(a.PublicBody, asOf) {
		t.Errorf("reminder %q, want %q", a.Body, asOf)
	}
	_, sent, _, _, err := loadUnitRecord(path)
	if err != nil || !sent[remindedKey("ntfy", key)].Equal(later) {
		t.Errorf("reminder baseline = %v (%v), want the delivery clock %v", sent[remindedKey("ntfy", key)], err, later)
	}
}

// A deadline that passes while an earlier channel delivers is not rechecked
// within the send: the channel not yet paged is paged by the next firing,
// as for any deadline between firings (alerts-and-dashboard.md, "Paging
// invariant").
func TestPeriodicUnitPageDeadlineDuringEarlierChannelPagesNextFiring(t *testing.T) {
	boundary := time.Date(2026, 10, 30, 5, 30, 0, 0, newYork)
	at := boundary.Add(-time.Second)
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	systemd := newStandInSystemd(t)
	ntfy := &policyRecorder{channel: "ntfy"}
	phone := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}
	clock := func() time.Time {
		if len(ntfy.alerts) > 0 {
			return boundary
		}
		return at
	}
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	step := func(readAt time.Time, clock func() time.Time) {
		t.Helper()
		soft, hard := unitStep(path, []string{lockUnit}, nil, samples, readAt, systemd.journalctl(), nil,
			[]sender{ntfy, phone}, nil, readAt, clock, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
		if soft != nil || hard != nil {
			t.Fatalf("unit step: soft %v, hard %v", soft, hard)
		}
	}
	step(at, clock)
	if len(ntfy.alerts) != 1 || len(phone.alerts) != 0 {
		t.Fatalf("first firing: ntfy %d, Pushover %d, want 1 and 0", len(ntfy.alerts), len(phone.alerts))
	}
	step(boundary.Add(5*time.Minute), nil)
	if len(ntfy.alerts) != 1 || len(phone.alerts) != 1 {
		t.Errorf("next firing: ntfy %d, Pushover %d, want 1 each", len(ntfy.alerts), len(phone.alerts))
	}
}

// When the page's first route cannot save a cancellation, the reporter
// tries no cancellation, neither that one nor one an earlier firing left
// pending, and delivers the due page with a warning. A later successful save
// preserves both requests (alerts-and-dashboard.md, "Paging invariant" and
// "Maintenance windows").
func TestPeriodicUnitQuietWindowFailedSaveTriesNoCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	systemd := newStandInSystemd(t)
	at := lockSaturday.Add(11*time.Hour + 41*time.Minute) // inside 23:40-01:00 ET
	policy, err := loadPagingPolicy(withSettings(quietWindowAt(t, t.TempDir()), withPushover))
	if err != nil {
		t.Fatal(err)
	}
	old, fresh := seedUnitEmergencies(t, path, lockUnit, at.Add(-time.Minute))
	fault := errors.New("first route save failed")
	flushes := failingFlushes{dir: filepath.Dir(path), files: true, only: 1}
	flushes.install(t, fault)
	ntfy := &policyRecorder{channel: "ntfy"}
	phone := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}
	samples := map[string]unitSample{lockUnit: {failed: true, state: "failed", invocation: firstRun}}
	soft, hard := unitStep(path, []string{lockUnit}, nil, samples, at, systemd.journalctl(), nil,
		[]sender{ntfy, phone}, nil, at, nil, false, time.Hour, nil, nil, nil, policy)
	if soft != nil || !errors.Is(hard, fault) {
		t.Errorf("soft = %v, hard = %v, want the first save failure as a hard error", soft, hard)
	}
	if len(phone.cancelled) != 0 {
		t.Errorf("cancelled %v before its request was saved, want none", phone.cancelled)
	}
	if len(ntfy.alerts) != 1 {
		t.Fatalf("got %d ntfy pages, want the due page delivered", len(ntfy.alerts))
	}
	if a := ntfy.alerts[0]; !strings.HasPrefix(a.Title, report.StateNotSavedTitle) || !strings.Contains(a.Body, unitRecordUnsavedNote) {
		t.Errorf("page missing the unsaved-state warning: %q %q", a.Title, a.Body)
	}
	seen, _, _, _, err := loadUnitRecord(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, receipt := range map[string]string{"earlier": old, "new": fresh} {
		if !seen[receipt] || !seen["cancel:"+receipt] {
			t.Errorf("the %s request: receipt kept = %t, cancellation pending = %t, want both", name, seen[receipt], seen["cancel:"+receipt])
		}
	}
}
