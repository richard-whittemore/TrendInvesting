package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
