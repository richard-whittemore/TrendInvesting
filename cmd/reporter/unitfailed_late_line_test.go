package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A run's own stderr line can reach the journal after systemd's "Failed with
// result" line and after the hook's first read of it. The hook's page still
// names the run's own line, within a bounded wait taken under the record's
// lock (docs/manual/server.md, "A failed unit"). The stand-in journalctl
// lands a late line on the read after the first, so no test depends on the
// wall clock.

func lateLinePage(t *testing.T, unit string, pid1 ...string) (string, standInSystemd) {
	t.Helper()
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(pid1...)
	systemd.sayLate("marker-I")
	pauses := countPauses(t, nil)
	if err := notify(t, r, t.TempDir(), systemd, monitored(unit, secondRun), unit); err != nil {
		t.Fatal(err)
	}
	// The stand-in lands the line on the second read, so a page naming it
	// was sent after the wait's first pause, never by a read that skipped it.
	if *pauses == 0 {
		t.Errorf("the hook did not wait for the run's own line: journalctl %s", systemd.calls())
	}
	return strings.Join(r.to(ntfyHost), "\n"), systemd
}

func TestTheHookNamesTheRunsOwnLateLine(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	page, systemd := lateLinePage(t, unit,
		unit+": Main process exited, code=exited, status=1/FAILURE",
		unit+": Failed with result 'exit-code'.")
	if !strings.Contains(page, "marker-I") || strings.Contains(page, "Failed with result") {
		t.Errorf("the page does not name the run's own late line: %q\njournalctl %s", page, systemd.calls())
	}
}

// Only a line of systemd's showing a start it refused skips the wait: a
// result such as a timeout can follow a run that executed and wrote its
// reason late.
func TestTheHookWaitsOnAnAmbiguousSystemdResult(t *testing.T) {
	const unit = "ti-data@trad-ira.service"
	for _, result := range []string{"timeout", "oom-kill"} {
		page, systemd := lateLinePage(t, unit, unit+": Failed with result '"+result+"'.")
		if !strings.Contains(page, "marker-I") {
			t.Errorf("%s: the page does not name the run's own late line: %q\njournalctl %s", result, page, systemd.calls())
		}
	}
}

// Systemd's own lines can be late too: with none yet, the hook still waits.
func TestTheHookWaitsWhenSystemdsLinesAreLateToo(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	page, systemd := lateLinePage(t, unit)
	if !strings.Contains(page, "marker-I") {
		t.Errorf("the page does not name the run's own late line: %q\njournalctl %s", page, systemd.calls())
	}
}

// A start systemd refused wrote nothing to wait for: the run's own lines are
// read once, with no pause, and systemd's line explains the page.
func TestTheHookDoesNotWaitOnARefusedStart(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Failed to load environment files: No such file or directory",
		unit+": Failed with result 'resources'.")
	pauses := countPauses(t, nil)
	if err := notify(t, r, t.TempDir(), systemd, monitored(unit, secondRun), unit); err != nil {
		t.Fatal(err)
	}
	if page := strings.Join(r.to(ntfyHost), "\n"); !strings.Contains(page, "Failed to load environment files") {
		t.Errorf("a refused start is not explained by systemd's line: %q", page)
	}
	if got := strings.Count(systemd.calls(), "_SYSTEMD_INVOCATION_ID="); got != 1 || *pauses != 0 {
		t.Errorf("a refused start read the run's own lines %d times with %d pauses, want once with none", got, *pauses)
	}
}

// The wait runs under the record's lock, so no firing can open the episode
// during it and move the escalation's clock later: Pushover's deadline stays
// fixed by the hook's first observation, and the route is decided after the
// wait (alerts-and-dashboard.md, "Paging invariant").
func TestTheHooksWaitKeepsTheEscalationDeadline(t *testing.T) {
	systemd := newStandInSystemd(t)
	systemd.invoke(firstRun)
	systemd.systemdSays(lockUnit + ": Failed with result 'exit-code'.")
	systemd.sayLate("marker-E")
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	clock := lockSaturday
	sleep := unitReasonSleep
	t.Cleanup(func() { unitReasonSleep = sleep })
	lockedDuringWait := 0
	unitReasonSleep = func(d time.Duration) {
		sleep(d)
		clock = clock.Add(d)
		lock, err := os.OpenFile(path+".lock", os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
			lockedDuringWait++
		}
	}
	settings := map[string]string{"TI_ESCALATE_AFTER": "500ms", "TI_REPORTER_CONFIG": filepath.Join(dir, "reporter.env"), "TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "schedule.json")}
	get := func(k string) string {
		if v := settings[k]; v != "" {
			return v
		}
		if v := monitored(lockUnit, firstRun)(k); v != "" {
			return v
		}
		return withPushover(k)
	}
	r := &relay{sent: map[string][]string{}}
	if err := notifyUnitFailed([]string{"-state", path, "-channel", "ntfy,pushover", "-maintenance", filepath.Join(dir, "maintenance.json"), "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), lockUnit}, get, func() time.Time { return clock }, io.Discard, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	if lockedDuringWait == 0 {
		t.Fatal("the hook did not wait for its run's own line under the record's lock")
	}
	_, sent, _, _, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	key := report.UnitFailedKey(lockUnit, firstRun)
	if got := sent[channelKey("observed", key)]; !got.Equal(lockSaturday) {
		t.Errorf("the escalation's clock starts at %v, not the hook's first observation %v", got, lockSaturday)
	}
	if pushover := r.to("api.pushover.net"); len(pushover) != 1 {
		t.Errorf("Pushover was paged %d times once its deadline passed during the wait, want 1", len(pushover))
	}
	if ntfy := strings.Join(r.to(ntfyHost), "\n"); !strings.Contains(ntfy, "marker-E") {
		t.Errorf("the page does not name the run's own late line: %q", ntfy)
	}
}

// countPauses counts the wait's pauses (unitReasonSleep) until the test ends.
func countPauses(t *testing.T, each func()) *int {
	t.Helper()
	sleep := unitReasonSleep
	t.Cleanup(func() { unitReasonSleep = sleep })
	n := new(int)
	unitReasonSleep = func(d time.Duration) {
		sleep(d)
		*n++
		if each != nil {
			each()
		}
	}
	return n
}

// The hook's observation is on disk before it waits for the run's own line,
// so a hook stopped during the wait still leaves the failure known to the
// next firing (ADR 0019, "Alerting": delivery state is durable).
func TestTheHookSavesItsObservationBeforeItWaits(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(unit + ": Failed with result 'exit-code'.")
	systemd.sayLate("marker-D")
	unsaved := 0
	pauses := countPauses(t, func() {
		_, sent, _, _, err := loadState(path)
		if err != nil || sent[channelKey("observed", report.UnitFailedKey(unit, secondRun))].IsZero() {
			unsaved++
		}
	})
	r := &relay{sent: map[string][]string{}}
	if err := notify(t, r, dir, systemd, monitored(unit, secondRun), unit); err != nil {
		t.Fatal(err)
	}
	if *pauses == 0 || unsaved > 0 {
		t.Errorf("the hook paused %d times, %d of them before its observation was saved", *pauses, unsaved)
	}
	if page := strings.Join(r.to(ntfyHost), "\n"); !strings.Contains(page, "marker-D") {
		t.Errorf("the page does not name the run's own late line: %q", page)
	}
}

// A later failed run of an episode every channel already took is not paged,
// so the hook does not wait for its line, and the run is recorded at the
// hook's own time, never one taken after a wait (ADR 0019, "Alerting": each
// incident once).
func TestTheHookDoesNotWaitForARunItDoesNotPage(t *testing.T) {
	const unit = "ti-engine@boost.service"
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	r := &relay{sent: map[string][]string{}}
	if err := notify(t, r, dir, systemd, monitored(unit, firstRun), unit); err != nil {
		t.Fatal(err)
	}
	systemd.invoke(secondRun)
	systemd.systemdSays(unit + ": Failed with result 'exit-code'.")
	systemd.sayLate("marker-L")
	pauses := countPauses(t, nil)
	if err := notify(t, r, dir, systemd, monitored(unit, secondRun), unit); err != nil {
		t.Fatal(err)
	}
	if *pauses != 0 {
		t.Errorf("the hook paused %d times for a run it does not page", *pauses)
	}
	_, sent, _, _, err := loadState(filepath.Join(dir, "unit-failures.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := sent[failedRunKey(secondRun, report.UnitFailedKey(unit, firstRun))]; !got.Equal(t0.Add(time.Hour)) {
		t.Errorf("the later run is recorded at %v, not the hook's time %v", got, t0.Add(time.Hour))
	}
}

// systemd's line about a start it refused, once read, explains the page even
// when every later journal read fails.
func TestTheHookKeepsSystemdsRefusalWhenTheJournalThenFails(t *testing.T) {
	const unit = "ti-engine@boost.service"
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Failed to load environment files: No such file or directory",
		unit+": Failed with result 'resources'.")
	linkStandIn(t, systemd.dir, "failing-journalctl", "#!/bin/sh\nd=${0%/*}\nn=$(cat \"$d/reads\" 2>/dev/null || echo 0)\nn=$((n+1))\necho $n >\"$d/reads\"\ntest $n -le 2 || exit 1\nexec \"$d/journalctl\" \"$@\"\n")
	r := &relay{sent: map[string][]string{}}
	if err := notify(t, r, t.TempDir(), systemd, monitored(unit, secondRun), unit, "-journalctl", filepath.Join(systemd.dir, "failing-journalctl")); err != nil {
		t.Fatal(err)
	}
	if page := strings.Join(r.to(ntfyHost), "\n"); !strings.Contains(page, "Failed to load environment files") {
		t.Errorf("systemd's refusal, once read, is not the page's reason: %q", page)
	}
}

// sequenceJournal is a journalctl whose answers to the run's own lines are
// given in turn (own[i] for the i+1th read; "FAIL" exits 1, and reads past
// the end find nothing), with pid1 for every read of systemd's lines. It
// returns the command and a count of the own-line reads made.
func sequenceJournal(t *testing.T, pid1 string, own ...string) (journalctl string, reads func() int) {
	t.Helper()
	dir := t.TempDir()
	for i, line := range own {
		_ = os.WriteFile(filepath.Join(dir, "own-"+strconv.Itoa(i+1)), []byte(line+"\n"), 0o600)
	}
	_ = os.WriteFile(filepath.Join(dir, "pid1"), []byte(pid1+"\n"), 0o600)
	linkStandIn(t, dir, "journalctl", "#!/bin/sh\nd=${0%/*}\ncase \"$*\" in *_PID=1*) cat \"$d/pid1\"; exit 0 ;; esac\n"+
		"n=$(cat \"$d/reads\" 2>/dev/null || echo 0)\nn=$((n+1))\necho $n >\"$d/reads\"\n"+
		"if grep -qx FAIL \"$d/own-$n\" 2>/dev/null; then exit 1; fi\ncat \"$d/own-$n\" 2>/dev/null\nexit 0\n")
	return filepath.Join(dir, "journalctl"), func() int {
		raw, _ := os.ReadFile(filepath.Join(dir, "reads"))
		n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		return n
	}
}

// The wait is bounded and keeps the last line it read: a line that changes
// on every read ends it within unitReasonWait plus one read, and a line that
// vanishes or a read that fails ends it with the line seen before.
func TestTheHooksWaitIsBoundedAndKeepsItsLastLine(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	pid1 := unit + ": Failed with result 'exit-code'."
	var changing []string
	for i := 1; i <= 100; i++ {
		changing = append(changing, "line "+strconv.Itoa(i))
	}
	journal, reads := sequenceJournal(t, pid1, changing...)
	got := settledReason(journal, unit, secondRun, nil)
	if n := reads(); n > 2+int(unitReasonWait/unitReasonPause) || got != report.UnitFailedReason("line "+strconv.Itoa(n), nil) {
		t.Errorf("a line changing on every read: %d reads ending with %q, want at most %d ending with the last", n, got, 2+int(unitReasonWait/unitReasonPause))
	}
	for name, own := range map[string][]string{"vanishes": {"line A", "line B", ""}, "read fails": {"line A", "line B", "FAIL"}} {
		journal, _ := sequenceJournal(t, pid1, own...)
		if got := settledReason(journal, unit, secondRun, nil); got != report.UnitFailedReason("line B", nil) {
			t.Errorf("a line that %s mid-wait: reason %q, want the last line seen", name, got)
		}
	}
}

// hookOnClock runs the hook with a clock its own wait moves: each pause of
// the wait for the run's late line (unitReasonSleep) advances *clock too, as
// wall time passes during it.
func hookOnClock(t *testing.T, transport http.RoundTripper, dir string, systemd standInSystemd, getenv func(string) string, clock *time.Time, unit string, extra ...string) error {
	t.Helper()
	sleep := unitReasonSleep
	t.Cleanup(func() { unitReasonSleep = sleep })
	unitReasonSleep = func(d time.Duration) {
		sleep(d)
		*clock = clock.Add(d)
	}
	args := append([]string{"notify-unit-failed", "-state", filepath.Join(dir, "unit-failures.json"), "-channel", "ntfy,incidents", "-maintenance", filepath.Join(dir, "maintenance.json"), "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl()}, extra...)
	args = append(args, unit)
	return run(args, getenv, func() time.Time { return *clock }, io.Discard, &http.Client{Transport: transport})
}

// The hook's page is ordered by its observation, not by when the wait for
// the run's late line ended: a firing that sampled the unit well during that
// wait resolves the episode, so the next failure pages afresh (ADR 0019,
// "Alerting": each incident once, and a failure after a recovery is a new
// one).
func TestTheHooksWaitDoesNotHideARecoverySampledDuringIt(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	systemd.invoke(firstRun)
	systemd.systemdSays(unit + ": Failed with result 'exit-code'.")
	systemd.sayLate("marker-R")
	observed := t0.Add(time.Hour)
	clock := observed
	if err := hookOnClock(t, r, dir, systemd, monitored(unit, firstRun), &clock, unit); err != nil {
		t.Fatal(err)
	}
	if !clock.After(observed.Add(unitReasonPause)) {
		t.Fatalf("the hook's wait moved its clock only to %v", clock)
	}
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// Sampled well during the hook's wait, judged once the hook let go of
	// the lock.
	sampledAt := observed.Add(unitReasonPause)
	healthy := map[string]unitSample{unit: {state: "active"}}
	if _, err := unitStep(filepath.Join(dir, "unit-failures.json"), []string{unit}, nil, healthy, sampledAt, systemd.journalctl(), nil, senders, setAside, clock, nil, false, time.Hour, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	pages := pagesFor(r, ntfyHost, unit)
	systemd.invoke(secondRun)
	if err := notifyAt(t, r, dir, systemd, monitored(unit, secondRun), clock.Add(10*time.Minute), unit); err != nil {
		t.Fatal(err)
	}
	if got := pagesFor(r, ntfyHost, unit) - pages; got != 1 {
		t.Errorf("the failure after a recovery sampled during the hook's wait was paged %d times, want 1:\n%s", got, strings.Join(r.to(ntfyHost), "\n"))
	}
}

// quietWindowAt is a daily IBKR window from 23:40 to 01:00 New York time,
// with its settings: reminders and Pushover are held inside it.
func quietWindowAt(t *testing.T, dir string) map[string]string {
	t.Helper()
	settings := map[string]string{"TI_REPORTER_CONFIG": filepath.Join(dir, "reporter.env"), "TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "schedule.json")}
	if err := os.WriteFile(settings["TI_IBKR_MAINTENANCE_FILE"], []byte(`{"windows":[{"days":["daily"],"start":"23:40","end":"01:00","zone":"America/New_York"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return settings
}

// withSettings is getenv with settings put first.
func withSettings(settings map[string]string, getenv func(string) string) func(string) string {
	return func(k string) string {
		if v, ok := settings[k]; ok {
			return v
		}
		return getenv(k)
	}
}

// A hook whose wait crosses into a quiet window routes the reminder of the
// same episode at the time after the wait, as it does the page: no reminder
// is sent inside the window (alerts-and-dashboard.md, "Maintenance windows"
// and "Paging invariant").
func TestTheHooksReminderAfterItsWaitKeepsTheQuietWindow(t *testing.T) {
	const unit = "ti-engine@boost.service"
	dir := t.TempDir()
	start := time.Date(2026, 10, 31, 23, 39, 59, 500_000_000, newYork)
	key := report.UnitFailedKey(unit, firstRun)
	// A firing paged the run two hours ago on ntfy only: the incidents
	// channel has yet to take it, and ntfy is due a reminder.
	took := start.Add(-2 * time.Hour)
	if err := saveState(filepath.Join(dir, "unit-failures.json"), map[string]bool{channelKey("ntfy", key): true}, map[string]time.Time{channelKey("ntfy", key): took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	systemd := newStandInSystemd(t)
	systemd.invoke(firstRun)
	systemd.systemdSays(unit + ": Failed with result 'exit-code'.")
	systemd.sayLate("marker-Q")
	r := &relay{sent: map[string][]string{}}
	clock := start
	if err := hookOnClock(t, r, dir, systemd, withSettings(quietWindowAt(t, dir), monitored(unit, firstRun)), &clock, unit); err != nil {
		t.Fatal(err)
	}
	if !clock.After(time.Date(2026, 10, 31, 23, 40, 0, 0, newYork)) {
		t.Fatalf("the hook's wait ended at %v, before the window", clock)
	}
	if n := count(r.to(ntfyHost), "still failing"); n != 0 {
		t.Errorf("ntfy was reminded %d times inside the quiet window:\n%s", n, strings.Join(r.to(ntfyHost), "\n"))
	}
	if n := count(r.to(pdHost), "marker-Q"); n != 1 {
		t.Errorf("the incidents channel took the page %d times, want 1:\n%s", n, strings.Join(r.to(pdHost), "\n"))
	}
}

// cancelRefusing is a relay whose Pushover answers every cancellation with
// a server error, counting them.
type cancelRefusing struct {
	*relay
	cancels int
}

func (c *cancelRefusing) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/cancel.json") {
		c.cancels++
		_, _ = io.Copy(io.Discard, req.Body)
		return &http.Response{StatusCode: http.StatusInternalServerError, Status: "500", Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
	}
	return c.relay.RoundTrip(req)
}

// The hook asks Pushover to cancel an emergency at most once: the route
// decided again after the wait does not retry the cancellation the route
// before the wait tried, so the hook stays inside the delivery budget
// counted for it (docs/manual/server.md, "A failed unit").
func TestTheHooksRouteAfterItsWaitRetriesNoCancellation(t *testing.T) {
	const unit = "ti-engine@boost.service"
	dir := t.TempDir()
	start := time.Date(2026, 10, 31, 23, 45, 0, 0, newYork)
	key := report.UnitFailedKey(unit, firstRun)
	took := start.Add(-10 * time.Minute)
	receipt := channelKey(receiptChannel("pushover", "R1", took)+":"+string(report.Operational), key)
	if err := saveState(filepath.Join(dir, "unit-failures.json"), map[string]bool{channelKey("pushover", key): true, receipt: true}, map[string]time.Time{channelKey("pushover", key): took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
		t.Fatal(err)
	}
	systemd := newStandInSystemd(t)
	systemd.invoke(firstRun)
	systemd.systemdSays(unit + ": Failed with result 'exit-code'.")
	systemd.sayLate("marker-C")
	c := &cancelRefusing{relay: &relay{sent: map[string][]string{}}}
	clock := start
	_ = hookOnClock(t, c, dir, systemd, withSettings(quietWindowAt(t, dir), func(k string) string {
		if v := monitored(unit, firstRun)(k); v != "" {
			return v
		}
		return withPushover(k)
	}), &clock, unit, "-channel", "ntfy,pushover")
	if c.cancels != 1 {
		t.Errorf("the hook asked Pushover to cancel %d times, want once", c.cancels)
	}
	if page := strings.Join(c.to(ntfyHost), "\n"); !strings.Contains(page, "marker-C") {
		t.Errorf("ntfy did not take the page: %q", page)
	}
}

// A read that fails while the hook waits for a run with no line yet is not
// taken for a run that wrote nothing: with no line of systemd's either, the
// page says the journal could not be read.
func TestTheHooksWaitKeepsAFailedReadWhenNothingElseExplains(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	journal, _ := sequenceJournal(t, "", "", "FAIL")
	if got, want := settledReason(journal, unit, secondRun, nil), "(the unit's journal could not be read)"; got != want {
		t.Errorf("reason %q, want %q", got, want)
	}
}

// The run's line must stay the same for a full unitReasonQuiet, counted again
// from each change, before the wait ends with it.
func TestTheHooksWaitRestartsItsQuietSecondOnEachChange(t *testing.T) {
	const unit = "ti-data@roth-ira.service"
	own := []string{"line A", "line A", "line A", "line B"}
	for range 12 {
		own = append(own, "line B")
	}
	journal, reads := sequenceJournal(t, unit+": Failed with result 'exit-code'.", own...)
	began := unitReasonNow()
	got := settledReason(journal, unit, secondRun, nil)
	elapsed := unitReasonNow().Sub(began)
	// B is first read on the fourth read, three pauses in; the wait ends a
	// full quiet second after that.
	// The quiet interval is the documented second, asserted on its own so a
	// shorter unitReasonQuiet cannot pass with the sequence it shortens.
	changed := 3 * unitReasonPause
	if want := changed + time.Second; elapsed != want || got != report.UnitFailedReason("line B", nil) {
		t.Errorf("the wait took %s and gave %q, want %s and line B", elapsed, got, want)
	}
	if n, want := reads(), 4+int(time.Second/unitReasonPause); n != want {
		t.Errorf("%d reads of the run's own line, want %d", n, want)
	}
}

// A hook whose wait crosses into a quiet window requests the cancellation of
// the episode's operational Pushover emergency, saves the request before its
// page, and tries it once after the page. A request that fails then is kept,
// so a firing after the window has ended can still cancel the emergency
// (docs/manual/alerts-and-dashboard.md, "Paging invariant").
func TestTheHooksWaitIntoAQuietWindowKeepsTheCancellationForAfterIt(t *testing.T) {
	const unit = "ti-engine@boost.service"
	const page, cancel = "/t", "/1/receipts/R1/cancel.json"
	dir := t.TempDir()
	start := time.Date(2026, 10, 31, 23, 39, 59, 500_000_000, newYork)
	at := time.Date(2026, 10, 31, 23, 50, 0, 0, newYork)
	key := report.UnitFailedKey(unit, firstRun)
	took := start.Add(-10 * time.Minute)
	receipt := channelKey(receiptChannel("pushover", "R1", took)+":"+string(report.Operational), key)
	// A five-minute window, so the emergency is still live after it ends.
	settings := map[string]string{"TI_REPORTER_CONFIG": filepath.Join(dir, "reporter.env"), "TI_IBKR_MAINTENANCE_FILE": filepath.Join(dir, "schedule.json")}
	if err := os.WriteFile(settings["TI_IBKR_MAINTENANCE_FILE"], []byte(`{"windows":[{"days":["daily"],"start":"23:40","end":"23:45","zone":"America/New_York"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := withSettings(settings, func(k string) string {
		if v := monitored(unit, firstRun)(k); v != "" {
			return v
		}
		return withPushover(k)
	})
	runHook := func(t *testing.T, dir string, transport http.RoundTripper) error {
		t.Helper()
		state := filepath.Join(dir, "unit-failures.json")
		if err := saveState(state, map[string]bool{channelKey("pushover", key): true, receipt: true}, map[string]time.Time{channelKey("pushover", key): took, channelKey("observed", key): took}, map[string]int{}, nil); err != nil {
			t.Fatal(err)
		}
		systemd := newStandInSystemd(t)
		systemd.invoke(firstRun)
		systemd.systemdSays(unit + ": Failed with result 'exit-code'.")
		systemd.sayLate("marker-W")
		clock := start
		err := hookOnClock(t, transport, dir, systemd, getenv, &clock, unit, "-channel", "ntfy,pushover")
		if !clock.After(time.Date(2026, 10, 31, 23, 40, 0, 0, newYork)) {
			t.Fatalf("the hook's wait ended at %v, before the window", clock)
		}
		return err
	}
	checkAfterWindow := func(t *testing.T, dir string, want ...string) {
		t.Helper()
		retry := &pagingReceiptTransport{}
		if err := notifyAt(t, retry, dir, newStandInSystemd(t), getenv, at, unit, "-channel", "ntfy,pushover"); err != nil {
			t.Fatalf("hook after the window: %v", err)
		}
		if !slices.Equal(retry.paths, want) {
			t.Errorf("hook requests after the window = %v, want %v", retry.paths, want)
		}
	}

	t.Run("interrupted hook", func(t *testing.T) {
		withDurableSync(t)
		dir := t.TempDir()
		state := filepath.Join(dir, "unit-failures.json")
		refusing := &cancelRefusing{relay: &relay{sent: map[string][]string{}}}
		var requests []string
		snapshots := map[string][]byte{}
		capture := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			path := req.URL.Path
			requests = append(requests, path)
			if _, captured := snapshots[path]; !captured {
				raw, err := os.ReadFile(state)
				if err != nil {
					return nil, err
				}
				snapshots[path] = raw
			}
			return refusing.RoundTrip(req)
		})
		if err := runHook(t, dir, capture); !errors.Is(err, httpStatus(http.StatusInternalServerError)) {
			t.Errorf("hook error = %v, want the cancellation refusal (HTTP 500)", err)
		}
		if !slices.Equal(requests, []string{page, cancel}) {
			t.Errorf("hook requests %v, want the ntfy page then one cancellation of R1", requests)
		}
		if body := strings.Join(refusing.to(ntfyHost), "\n"); !strings.Contains(body, "marker-W") {
			t.Errorf("ntfy did not take the page: %q", body)
		}
		seen, _, _, _, err := loadState(state)
		if err != nil {
			t.Fatal(err)
		}
		if !seen["cancel:"+receipt] {
			t.Errorf("the refused cancellation was not kept for a later firing: %v", seen)
		}

		checkAfterWindow(t, dir, cancel)

		// Restart outside the window with the unit still failed. Only a
		// saved request can cause a cancellation then. Only the page that
		// had not yet been acknowledged should go out again.
		policy, err := loadPagingPolicy(getenv)
		if err != nil {
			t.Fatal(err)
		}
		samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
		for _, tc := range []struct {
			name, path string
			paged      bool
			want       []string
		}{
			{"at page", page, false, []string{cancel, page}},
			{"at cancellation", cancel, true, []string{cancel}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "unit-failures.json")
				if err := os.WriteFile(path, snapshots[tc.path], 0o600); err != nil {
					t.Fatal(err)
				}
				seen, _, _, _, err := loadState(path)
				if err != nil {
					t.Fatal(err)
				}
				if !seen[receipt] || !seen["cancel:"+receipt] {
					t.Errorf("R1 and its cancellation were not both on disk: %v", seen)
				}
				if got := seen[channelKey("ntfy", key)]; got != tc.paged {
					t.Errorf("ntfy delivery on disk = %t, want %t", got, tc.paged)
				}
				after := &pagingReceiptTransport{}
				senders, setAside, err := buildSenders("ntfy,pushover", getenv, &http.Client{Transport: after}, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				soft, hard := unitStep(path, []string{unit}, nil, samples, at, newStandInSystemd(t).journalctl(), nil, senders, setAside, at, nil, false, time.Hour, nil, nil, nil, policy)
				if err := errors.Join(soft, hard); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(after.paths, tc.want) {
					t.Errorf("periodic requests after the window = %v, want %v", after.paths, tc.want)
				}
			})
		}
	})

	// Fail only the write carrying the new request before ntfy is called.
	// The hook still sends a marked page and tries the cancellation
	// (docs/manual/server.md, "A failed unit"). The later saves keep only
	// a refused cancellation for retry.
	for _, tc := range []struct {
		name   string
		refuse bool
	}{
		{"refused", true},
		{"acknowledged", false},
	} {
		t.Run("failed pre-page save/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := &relay{sent: map[string][]string{}}
			var transport http.RoundTripper = r
			if tc.refuse {
				transport = &cancelRefusing{relay: r}
			}
			var requests []string
			capture := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.Path)
				return transport.RoundTrip(req)
			})
			diskFull := errors.New("disk full")
			saved := syncFile
			t.Cleanup(func() { syncFile = saved })
			syncFile = func(f *os.File) error {
				info, err := f.Stat()
				if err != nil {
					t.Fatal(err)
				}
				if info.IsDir() || len(r.to(ntfyHost)) != 0 {
					return saved(f)
				}
				seen, _, _, _, err := loadState(f.Name())
				if err != nil {
					t.Fatal(err)
				}
				if seen["cancel:"+receipt] {
					return diskFull
				}
				return saved(f)
			}
			err := runHook(t, dir, capture)
			if !errors.Is(err, diskFull) {
				t.Errorf("hook error = %v, want the failed cancellation save", err)
			}
			if got := errors.Is(err, httpStatus(http.StatusInternalServerError)); got != tc.refuse {
				t.Errorf("hook error = %v, want cancellation refusal = %t", err, tc.refuse)
			}
			if !slices.Equal(requests, []string{page, cancel}) {
				t.Errorf("hook requests %v, want the ntfy page then one cancellation of R1", requests)
			}
			pages := r.to(ntfyHost)
			if len(pages) != 1 || !strings.Contains(pages[0], "marker-W") ||
				!strings.Contains(pages[0], report.StateNotSavedTitle) || !strings.Contains(pages[0], unitRecordUnsavedNote) {
				t.Errorf("want one marked ntfy page with the late line and unsaved record warning, got %q", pages)
			}
			seen, _, _, _, err := loadState(filepath.Join(dir, "unit-failures.json"))
			if err != nil {
				t.Fatal(err)
			}
			if seen[receipt] != tc.refuse || seen["cancel:"+receipt] != tc.refuse {
				t.Errorf("R1 on disk = %t, cancellation pending = %t, want both %t", seen[receipt], seen["cancel:"+receipt], tc.refuse)
			}
			if tc.refuse {
				checkAfterWindow(t, dir, cancel)
			} else {
				checkAfterWindow(t, dir)
			}
		})
	}
}

// A page the hook delivers after its wait is first reminded a full
// unitReminderInterval after that delivery, not after the earlier reading the
// page is ordered by, and the record read back by the next firings keeps it
// so (docs/manual/server.md, "A failed unit"; ADR 0019, "Alerting").
func TestTheHooksPageAfterItsWaitIsRemindedAnIntervalAfterItsDelivery(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	systemd.invoke(firstRun)
	systemd.systemdSays(unit + ": Failed with result 'exit-code'.")
	systemd.sayLate("marker-D")
	observed := t0.Add(time.Hour)
	clock := observed
	if err := hookOnClock(t, r, dir, systemd, monitored(unit, firstRun), &clock, unit); err != nil {
		t.Fatal(err)
	}
	delivered := clock
	if !delivered.After(observed) {
		t.Fatalf("the hook's wait moved its clock only to %v", delivered)
	}
	for _, c := range []struct {
		at   time.Time
		want int
	}{{observed.Add(unitReminderInterval), 0}, {delivered.Add(unitReminderInterval), 1}} {
		before := count(r.to(ntfyHost), "still failing")
		if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), c.at, unit); err != nil {
			t.Fatal(err)
		}
		if got := count(r.to(ntfyHost), "still failing") - before; got != c.want {
			t.Errorf("at %v (%s after the delivery) ntfy was reminded %d times, want %d", c.at, c.at.Sub(delivered), got, c.want)
		}
	}
}

// Each channel's first reminder counts from its own delivery of the hook's
// page, so a channel that takes the page after a slower one is not reminded
// early, while every channel's taking keeps the hook's first reading, which
// orders the page against a recovery (docs/manual/server.md, "A failed
// unit"; ADR 0019, "Alerting").
func TestTheHooksPageAfterItsWaitIsRemindedFromEachChannelsOwnDelivery(t *testing.T) {
	const unit = "ti-engine@boost.service"
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	systemd.invoke(firstRun)
	systemd.systemdSays(unit + ": Failed with result 'exit-code'.")
	systemd.sayLate("marker-S")
	observed := t0.Add(time.Hour)
	clock := observed
	r := &relay{sent: map[string][]string{}}
	// ntfy answers at once; the incidents channel takes a minute, so it is
	// delivered later than ntfy by the hook's own clock.
	delivered := map[string]time.Time{}
	slow := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case ntfyHost:
			delivered["ntfy"] = clock
		case pdHost:
			clock = clock.Add(time.Minute)
			delivered["incidents"] = clock
		}
		return r.RoundTrip(req)
	})
	if err := hookOnClock(t, slow, dir, systemd, monitored(unit, firstRun), &clock, unit); err != nil {
		t.Fatal(err)
	}
	if !delivered["ntfy"].After(observed) || !delivered["incidents"].After(delivered["ntfy"]) {
		t.Fatalf("the deliveries were not after the wait and apart: observed %v, delivered %v", observed, delivered)
	}
	_, sent, _, _, err := loadState(filepath.Join(dir, "unit-failures.json"))
	if err != nil {
		t.Fatal(err)
	}
	key := report.UnitFailedKey(unit, firstRun)
	for channel, want := range delivered {
		if got := sent[channelKey(channel, key)]; !got.Equal(observed) {
			t.Errorf("%s's taking is stamped %v, not the hook's first reading %v", channel, got, observed)
		}
		if got := sent[remindedKey(channel, key)]; !got.Equal(want) {
			t.Errorf("%s's first reminder counts from %v, not its own delivery at %v", channel, got, want)
		}
	}
}
