package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	if err := notify(t, r, t.TempDir(), systemd, monitored(unit, secondRun), unit); err != nil {
		t.Fatal(err)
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
// read once to settle and once for the reason, with no pause between, and
// systemd's line explains the page.
func TestTheHookDoesNotWaitOnARefusedStart(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.invoke(secondRun)
	systemd.systemdSays(
		unit+": Failed to load environment files: No such file or directory",
		unit+": Failed with result 'resources'.")
	if err := notify(t, r, t.TempDir(), systemd, monitored(unit, secondRun), unit); err != nil {
		t.Fatal(err)
	}
	if page := strings.Join(r.to(ntfyHost), "\n"); !strings.Contains(page, "Failed to load environment files") {
		t.Errorf("a refused start is not explained by systemd's line: %q", page)
	}
	if got := strings.Count(systemd.calls(), "_SYSTEMD_INVOCATION_ID="); got != 2 {
		t.Errorf("a refused start read the run's own lines %d times, want 2", got)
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
