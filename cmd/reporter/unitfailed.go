package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// unitCommandTimeout bounds each systemctl and journalctl call, so a hung one
// never holds back a page.
const unitCommandTimeout = 15 * time.Second

// unitSendTimeout is the hook's default bound on one send to one channel
// (-send-timeout). The hook unit's TimeoutStartSec covers the page's worst
// case counted from it, unitCommandTimeout, unitLockWait and unitReasonWait
// (docs/manual/server.md, "A failed unit").
const unitSendTimeout = 30 * time.Second

// unitReminderInterval is the shortest time between two reminders of one
// failure episode on one channel (ADR 0019, "Alerting": each incident once,
// and a fault that persists is not left silent).
const unitReminderInterval = time.Hour

// tradingUnit is the shape of every unit name the reporter hands systemctl or
// journalctl (-units, -self-unit and the hook's argument): the engine, the
// adapter (Boost's ti-adapter-boost.service, or an IRA's instance of the
// adapter template, ti-adapter@<instance>.service) or the reporter of one
// account, or one of the shared units: a data
// job (Boost's ti-data.service or an IRA's ti-data@<instance>.service) and the
// Gateway and its port guard (docs/manual/server.md, "A failed unit"), or
// the shared memory sampler (lessons-2026-10.md L1/L8), CPU steal check or
// network watchdog (docs/manual/server.md),
// nothing else, so no value can be
// read as an option or name another unit (ADR 0019, "Alerting"; ADR 0027,
// the restart model).
var tradingUnit = regexp.MustCompile(`^(ti-(engine@|adapter-|adapter@|gateway@|reporter@|data@|flex@)[a-z0-9][a-z0-9-]*|ti-data|ti-gateway|ti-gateway-guard|ti-memory|ti-cpu-steal|ti-network-watchdog)\.service$`)

// invocationShape is systemd's invocation ID: 32 lowercase hex digits.
var invocationShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// checkTradingUnits refuses any name that is not a trading unit's, before
// systemctl or journalctl is run on it.
func checkTradingUnits(flagName string, units []string) error {
	for _, unit := range units {
		if !tradingUnit.MatchString(unit) {
			return fmt.Errorf("reporter: %s %q is not a trading unit's name (ti-engine@<account>.service, ti-adapter-<account>.service, ti-adapter@<account>.service, ti-reporter@<account>.service, ti-gateway.service, ti-gateway@<account>.service, ti-gateway-guard.service, ti-data.service, ti-data@<account>.service, ti-flex@<account>.service, ti-memory.service, ti-cpu-steal.service or ti-network-watchdog.service)", flagName, unit)
		}
	}
	return nil
}

// unitCommand runs systemctl or journalctl, bounded by unitCommandTimeout,
// and returns what it printed.
func unitCommand(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), unitCommandTimeout)
	defer cancel()
	//nolint:gosec // G204: the binary is the operator's -systemctl or -journalctl flag, and every unit name in args matched tradingUnit and every invocation invocationShape before this call.
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("%s timed out after %s", filepath.Base(bin), unitCommandTimeout)
	}
	return stdout.String(), err
}

// unitState is the record of the failed-unit pages, one file for the host
// beside the reporters' state files, in the reporter's own state format: the
// channels that took each page. The hook and every reporter instance share
// it, so each failure pages once between them. unsaved is whether a save
// under this lock failed: a page sent after it says so, since it is never
// withheld for it (ADR 0019, "Alerting": a duplicate is better than a missed
// failure). hookRun names the hook's failed run and is empty for a periodic
// firing. The hook records its own observation before routing and waits for
// that run's late journal line. clock is read under the lock, including
// after that wait. Neither hookRun nor clock is saved.
type unitState struct {
	path      string
	seen      map[string]bool
	sent      map[string]time.Time
	repeats   map[string]int
	baselines map[string]time.Time
	unsaved   bool
	hookRun   string
	clock     func() time.Time
}

// now reads the clock for delivery or cancellation under the record's lock.
// Callers with a fixed time use at (alerts-and-dashboard.md, "Paging invariant").
func (u *unitState) now(at time.Time) time.Time {
	if u.clock != nil {
		return u.clock()
	}
	return at
}

// unitRecordUnsavedNote ends the text of a unit-failure page or reminder sent
// after a save of the unit-failure record failed.
const unitRecordUnsavedNote = "\nThe unit-failure record could not be saved, so this page may repeat and no all-clear may follow; acknowledge it by hand."

// withUnitRecordUnsaved returns a, the page or reminder to send once a save of the
// unit-failure record failed in this firing: its title starts with
// report.StateNotSavedTitle (once), since Pushover sends no body, and its body
// and public body end with unitRecordUnsavedNote. Its instruction is kept,
// since report.WhatToDo trims the prefix. A record that saved is no change;
// the page is never withheld (ADR 0019, "Alerting": a page is never withheld,
// and a state that cannot be saved is said).
func withUnitRecordUnsaved(u *unitState, a report.Alert) report.Alert {
	if !u.unsaved {
		return a
	}
	if !strings.HasPrefix(a.Title, report.StateNotSavedTitle) {
		a.Title = report.StateNotSavedTitle + a.Title
	}
	a.Body += unitRecordUnsavedNote
	if a.PublicBody != "" {
		a.PublicBody += unitRecordUnsavedNote
	}
	return a
}

func (u *unitState) record() error {
	if err := saveState(u.path, u.seen, u.sent, u.repeats, u.baselines); err != nil {
		u.unsaved = true
		return persistError{err}
	}
	return nil
}

// unitLockWait bounds how long a unit-failure page waits for the record's
// lock: the Gateway's bookkeeping bound, 10 seconds. The bound is short so
// that the page's own delivery (its journal reads, for the hook's own run with
// the wait for its late line, unitReasonWait, and a send to each channel, one
// after another) fits the hook's and the firing's start timeouts. A holder
// that is healthy but slow (its sends, journal reads and that wait run under
// the lock)
// can outlast it; the waiting party then sends an unrecorded duplicate page
// (pageUnrecorded). That is accepted: a repeated page is acceptable, a missed
// one isn't. Tests shorten it.
var unitLockWait = gatewayBookkeepingWait

// unitLockNow and unitLockSleep are the clock and the pause of the bounded
// lock wait (withUnitStateWait); tests replace them, so no test of the
// deadline depends on wall time.
var (
	unitLockNow   = time.Now
	unitLockSleep = time.Sleep
)

// withUnitState runs fn on the unit-failure record under an exclusive lock.
func withUnitState(path string, at time.Time, fn func(*unitState) error) error {
	return withUnitStateWait(path, at, 0, fn)
}

// withUnitStateWait is withUnitState that gives up, with an error, when the
// lock is not got within wait (0 waits as long as it takes). The Gateway's
// bookkeeping and both unit-failure pages (the hook and the firing's unit
// check) use it so that a stalled lock holder never delays a page. A lock
// that cannot be opened or got, or a record that cannot be read under it, is
// a lockError, and fn has not run: either way the page is still sent,
// unrecorded (pageUnrecorded; ADR 0019, "Alerting": a duplicate is better
// than a missed failure).
func withUnitStateWait(path string, at time.Time, wait time.Duration, fn func(*unitState) error) error {
	return withUnitStateClock(path, at, wait, nil, fn)
}

// withUnitStateClock checks receipt expiry and runs fn with the clock read
// after the lock wait (alerts-and-dashboard.md, "Maintenance windows").
func withUnitStateClock(path string, at time.Time, wait time.Duration, clock func() time.Time, fn func(*unitState) error) error {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return lockError{error: fmt.Errorf("reporter: the unit-failure record's lock: %w", err)}
	}
	defer func() { _ = lock.Close() }()
	if wait <= 0 {
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			return lockError{error: fmt.Errorf("reporter: the unit-failure record's lock: %w", err)}
		}
	} else {
		// The lock is tried every 50 ms, and once after every pause. The
		// last pause is cut to the time left, so the try after it lands at
		// the deadline, within the scheduler's delay. A try that fails at or
		// after the deadline is the final one: the wait gives up, with no
		// further pause or try (the page then goes unrecorded, on time).
		deadline := unitLockNow().Add(wait)
		for {
			err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				break
			}
			left := deadline.Sub(unitLockNow())
			if !errors.Is(err, syscall.EWOULDBLOCK) || left <= 0 {
				return lockError{error: fmt.Errorf("reporter: the unit-failure record's lock was not got within %s: %w", wait, err)}
			}
			unitLockSleep(min(left, 50*time.Millisecond))
		}
	}
	seen, sent, repeats, baselines, err := loadUnitRecord(path)
	if err != nil {
		return lockError{error: err, unreadable: true}
	}
	u := &unitState{path: path, seen: seen, sent: sent, repeats: repeats, baselines: baselines, clock: clock}
	// A receipt past its emergency is dropped, with the bookkeeping of an
	// episode it was the last record of, and the drop is saved here: the
	// callback may have nothing else to write.
	var pruneErr error
	if pruneReceipts(seen, sent, repeats, u.now(at)) {
		pruneErr = u.record()
	}
	return errors.Join(pruneErr, fn(u))
}

// loadUnitRecord reads the unit-failure record as loadState does, under
// its lock or (for the Gateway's hold check) without it, but opens it
// without blocking and checks the open descriptor: a FIFO or device in its
// place is not a regular file and is refused as unreadable, so it can never
// hold a page (the unrecorded page still goes; alerts-and-dashboard.md,
// "Maintenance windows"). A missing record is empty. Links are followed, as
// loadState and the ping's read of the same record follow them.
func loadUnitRecord(path string) (seen map[string]bool, sent map[string]time.Time, repeats map[string]int, baselines map[string]time.Time, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return stateFromRaw(path, nil)
	}
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("reporter: read state: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("reporter: read state: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, nil, nil, unreadableState(path, fmt.Errorf("not a regular file (%s)", info.Mode().Type()))
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("reporter: read state: %w", err)
	}
	if raw == nil {
		// An empty file is refused as unreadable, as loadState refuses it;
		// a nil raw would read as no record.
		raw = []byte{}
	}
	return stateFromRaw(path, raw)
}

// lockError is a unit-failure record's lock that could not be opened or got,
// or (unreadable) a record that could not be read under it: the callback did
// not run, so nothing was held or written.
type lockError struct {
	error
	unreadable bool
}

func (e lockError) Unwrap() error { return e.error }

// note is what a page sent without the record says of why.
func (e lockError) note() string {
	if e.unreadable {
		return unreadableNote
	}
	return unrecordedNote
}

// unrecordedNote is said in a page sent without the unit-failure record.
const unrecordedNote = "\nThe unit-failure record's lock could not be got, so this page could not be recorded: it may repeat and no all-clear may follow; acknowledge it by hand."

// unreadableNote is said in a page sent because the unit-failure record could
// not be read.
const unreadableNote = "\nThe unit-failure record could not be read, so this page could not be recorded: it may repeat and no all-clear may follow; acknowledge it by hand. If the record is damaged or not the record's format, move it aside; if it cannot be read for access or I/O reasons, fix the access and leave it in place (docs/manual/alerts-and-dashboard.md, troubleshooting)."

// pushoverUnrecordedWarning and pushoverUnreadableWarning are the short form
// of unrecordedNote and unreadableNote that Pushover carries in what to do,
// since it sends no body and what to do is never cut
// (alerts-and-dashboard.md, "Pushover details").
const (
	pushoverUnrecordedWarning = "Not recorded (the unit-failure record's lock could not be got): it may repeat and no all-clear may follow; acknowledge it by hand."
	pushoverUnreadableWarning = "Not recorded (the unit-failure record could not be read): it may repeat and no all-clear may follow; acknowledge it by hand, and see alerts-and-dashboard.md, troubleshooting."
)

// pushoverUnrecorded returns a space and a short warning only for a failed-unit
// alert whose body ends with the exact note appended by pageUnrecorded.
// Pushover never cuts the instruction, so even a Pushover-only page says to
// acknowledge it by hand (alerts-and-dashboard.md, "Pushover details").
// The warning names no account, so it needs no masking (alerts-and-dashboard.md,
// "Account numbers on the phone").
func pushoverUnrecorded(a report.Alert) string {
	if a.Kind != report.KindUnitFailed {
		return ""
	}
	switch {
	case strings.HasSuffix(a.Body, unreadableNote):
		return " " + pushoverUnreadableWarning
	case strings.HasSuffix(a.Body, unrecordedNote):
		return " " + pushoverUnrecordedWarning
	}
	return ""
}

// pageUnrecorded pages run, a failed run of unit, when the unit-failure
// record's lock could not be opened or got in time, or the record could not
// be read; note says which: a page is never withheld
// for a lock or a record (ADR 0019, "Alerting": a duplicate is better than a missed
// failure; alerts-and-dashboard.md, "Maintenance windows"). With no record
// there is nothing to hold it in, nor to say a channel already took it, so it
// is not held, it is routed as near (the stricter routing: every channel), and
// it says it could not be recorded. Its deliveries are kept in memory only:
// the record file is never touched, and no state or record is added. The
// caller returns the lock's error with it, so the hook or the firing shows
// failed. systemd never runs that hook invocation again. The reporter's next
// periodic firing, if it gets the lock, handles failed units normally through
// the record (trading units and resolve-only jobs it samples still failed); if
// it also cannot get the lock, it pages unrecorded only the trading units it
// samples failed. readAt dates the failure in the text. Only delivery
// uses deliverAt, read after the lock attempt.
func pageUnrecorded(unit, run, journalctl string, secrets []string, senders []sender, readAt, deliverAt time.Time, every time.Duration, policy *pagingPolicy, note string) error {
	a := report.UnitFailedAlert(hostName(), unit, run, unitReason(journalctl, unit, run, secrets), readAt)
	a.Body += note
	if a.PublicBody != "" {
		a.PublicBody += note
	}
	unrecorded := func() error { return nil }
	return deliverClassified(senders, a, map[string]bool{}, map[string]time.Time{}, map[string]int{}, deliverAt, every, unrecorded, policy.classified(true), true, nil)
}

// notifyUnitFailed is `reporter notify-unit-failed <unit>`, run by the
// OnFailure hook (deploy/systemd/ti-unit-failed@.service) when a trading unit
// fails: one urgent page through the reporter's channels, naming the unit, the
// failed run's reason and the manual row, once per failure episode
// (failedRun). A channel that fails fails the command, so the hook unit shows
// failed, and only that channel is tried again by the next reporter firing
// (ADR 0019, "Alerting").
func notifyUnitFailed(args []string, getenv func(string) string, now func() time.Time, out io.Writer, client *http.Client) error {
	flags := flag.NewFlagSet("reporter notify-unit-failed", flag.ContinueOnError)
	flags.SetOutput(out)
	statePath := flags.String("state", "", "the host's record of failed-unit pages (unit-failures.json beside the reporters' state files)")
	channels := flags.String("channel", "ntfy,pushover", "comma-separated channels: ntfy, pushover, github-issues (one issue per page, with every secret removed)")
	secretsFile := flags.String("secrets-file", "", "KEY=VALUE file of channel secrets (under systemd: %d/secrets, the credential file)")
	journalctl := flags.String("journalctl", "journalctl", "the journal reader")
	systemctl := flags.String("systemctl", "systemctl", "the systemctl that names the failed run when systemd did not (MONITOR_INVOCATION_ID)")
	sendTimeout := flags.Duration("send-timeout", unitSendTimeout, "longest one send to one channel may take before it counts as failed")
	repeat := flags.Duration("repeat-interval", defaultRepeatInterval, "unused by a page that does not repeat; kept so the hook and the reporter share one delivery code")
	maintenanceFile := flags.String("maintenance", "", "the host's maintenance window marker (default: /run/ti-maintenance/maintenance.json): hold only operational failures until the window closes or the failure becomes capital-safety")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *statePath == "" || flags.NArg() != 1 || !tradingUnit.MatchString(flags.Arg(0)) {
		return errors.New("reporter: notify-unit-failed needs -state and exactly one trading unit's name, such as ti-adapter-boost.service")
	}
	if *sendTimeout <= 0 {
		return errors.New("reporter: -send-timeout must be positive")
	}
	unit := flags.Arg(0)
	var failures []error
	secrets := secretValues(getenv, *secretsFile)
	if *secretsFile != "" {
		var secretsErr error
		if getenv, secretsErr = withSecretsFile(getenv, *secretsFile); secretsErr != nil {
			failures = append(failures, secretsErr)
		}
	}
	policy, policyErr := loadPagingPolicy(getenv)
	if policyErr != nil {
		failures = append(failures, policyErr)
	}
	bounded := *client
	bounded.Timeout = *sendTimeout
	// With no working channel the hook still makes its hold decision under
	// the lock and records a hold, so a later firing knows the run; a failure
	// that must be delivered still fails the hook (ADR 0019, "Alerting": fail
	// closed; alerts-and-dashboard.md, "Maintenance windows").
	senders, faults, sendersErr := buildSenders(*channels, getenv, &bounded, out)
	if sendersErr != nil {
		// Its error already names each channel's fault.
		failures = append(failures, sendersErr)
		faults = nil
	}
	for _, f := range faults {
		failures = append(failures, f.err)
	}
	setAside := unavailable(faults)
	// An issue is public: it is given every secret the hook holds to remove,
	// as the reporter's firing gives its own.
	withRedaction(senders, secrets)
	at := now()
	run := failedInvocation(getenv, *systemctl, unit, at)
	heldOnly := false
	err := withUnitStateWait(*statePath, at, unitLockWait, func(u *unitState) error {
		// A run the reporter already saw well (a held failure that recovered, or
		// an episode resolved) is not paged by a delayed hook (ADR 0019,
		// "Alerting": each incident once).
		if suppressedRun(u, unit, run) {
			return nil
		}
		// The run's own last line can reach the journal after systemd's
		// result line: its page waits for it, under the lock and only once
		// the page is to be sent (pageRun, docs/manual/server.md, "A failed
		// unit").
		u.hookRun, u.clock = run, now
		// The hold and the route share one classification, near when either
		// the hook's own observation or the reading under the lock is near, as
		// a firing's is (alerts-and-dashboard.md, "Maintenance windows" and
		// "Paging invariant").
		routedAt := now()
		near := sessionNear(at) || sessionNear(routedAt)
		window := func() time.Time { return windowEnd(maintenancePath(*maintenanceFile), routedAt) }
		if until := holdFor(unitFailure(unit), near, window); !until.IsZero() {
			heldOnly = true
			holdAlert(u.sent, until, at, report.UnitFailedKey(unit, run))
			return u.record()
		}
		if len(senders) == 0 {
			// No channel works: buildSenders' error, already among
			// failures, fails the hook, and the unit's held records are
			// kept for a later firing. The failure is still recorded, so a
			// recovery before that firing pages it then
			// (alerts-and-dashboard.md, "Paging invariant"). A later run
			// of an open episode is recorded as one, so a sample read before
			// it cannot end the episode (alerts-and-dashboard.md,
			// "Maintenance windows"); a later run it already records has
			// its latest failure time advanced, so a sample read before this
			// hook cannot end the episode either. A reused invocation whose
			// old recovery is owed is kept under its own time key, as pageRun
			// keeps it.
			key := report.UnitFailedKey(unit, run)
			switch episode := openingRun(u, unit); {
			case episode != "":
				if run != episode {
					noteLaterRun(u, unit, episode, run, routedAt)
					if latest := failedRunKey(run, report.UnitFailedKey(unit, episode)); u.sent[latest].Before(routedAt) {
						u.sent[latest] = routedAt
					}
				}
			case owedRecovery(u, unit, run):
				timeKeyRun(u, unit, run, routedAt)
			default:
				if episodeOver(u, unit, run) {
					reopenRun(u, key, setAside)
				}
				u.sent[channelKey("observed", key)] = at
			}
			return u.record()
		}
		// Released for delivery: every held record of the unit is dropped and
		// none is marked handled, as a firing's release does, so a stale held
		// record never marks this run handled. A drop that cannot be saved
		// never withholds the page: the page says so, and the save's error
		// fails the hook after it (alerts-and-dashboard.md, "Maintenance
		// windows"; ADR 0019, "Alerting": delivery state is durable).
		var dropErr error
		if len(takeHeld(u.sent, report.UnitFailedKeyPrefix(unit), time.Time{})) > 0 {
			dropErr = u.record()
		}
		if !episodeOpen(u, unit) && !owedRecovery(u, unit, run) {
			// Retire a pending close before stamping the new observation.
			// Otherwise the old marker would claim the new run's page.
			key := report.UnitFailedKey(unit, run)
			if episodeOver(u, unit, run) {
				reopenRun(u, key, setAside)
			}
			u.sent[channelKey("observed", key)] = at
		}
		return errors.Join(dropErr, failedRun(u, unit, run, *journalctl, secrets, senders, setAside, routedAt, time.Time{}, *repeat, policy.classified(near)))
	})
	if locked := (lockError{}); errors.As(err, &locked) {
		// The lock could not be got within unitLockWait, or the record could
		// not be read under it: the page goes unrecorded and that error fails
		// the hook after it.
		err = errors.Join(err, pageUnrecorded(unit, run, *journalctl, secrets, senders, at, now(), *repeat, policy, locked.note()))
	}
	if heldOnly {
		// A held failure is delivered by a later reporter firing, which
		// reports its own channel faults (maintenance.go).
		return err
	}
	return errors.Join(append(failures, err)...)
}

// failedInvocation is systemd's invocation ID of the unit's failed run: the
// one systemd hands an OnFailure= unit (MONITOR_UNIT and
// MONITOR_INVOCATION_ID), else the unit's current one from systemctl. When
// neither names one, the run is named by the time of the page, so the page
// still goes: a duplicate is better than a missed failure (ADR 0019,
// "Alerting").
func failedInvocation(getenv func(string) string, systemctl, unit string, at time.Time) string {
	if id := getenv("MONITOR_INVOCATION_ID"); getenv("MONITOR_UNIT") == unit && invocationShape.MatchString(id) {
		return id
	}
	if id := unitInvocation(systemctl, unit); invocationShape.MatchString(id) {
		return id
	}
	return "unnamed-" + at.UTC().Format("20060102T150405.000000000Z")
}

// failedRun pages run, a failed run of unit, unless it belongs to a failure
// episode already paged. An episode begins with a page and lasts until the
// unit is seen well (a reporter firing that samples it not failed, or, for the
// reporter itself, a firing that finishes without a fault): every failed run
// before that, such as each timer firing of a reporter that keeps failing, is
// the same episode, so its incident is neither paged again nor resolved and
// triggered again, and each channel is reminded at most once an
// unitReminderInterval (ADR 0019, "Alerting": each incident once). An episode
// seen well whose recovery was marked is over (episodeOver), whether or not
// its channels have closed its incident yet: it is resolved again and the run
// pages afresh. A run systemd named no invocation
// for (unnamedRun) joins the open episode uncounted, since it may be the same
// run, or else begins one under a name of its own, so no two episodes share a
// key. The incidents of episodes that are over, kept for a channel that has
// yet to close them, are closed last (closeOver). sampledAt is the time of
// the pre-lock systemd sample, zero for a hook, a resolve-only check or a
// released guard run. A run the sample named joins uncounted when a later
// run was recorded at or after it, since that run is newer than the sample.
func failedRun(u *unitState, unit, run, journalctl string, secrets []string, senders []sender, setAside []channelFault, at, sampledAt time.Time, every time.Duration, policy *pagingPolicy) error {
	// A run already resolved does not page again, whichever unit and however
	// old the sample that names it (the Gateway is sampled by every instance,
	// and one's stale sample can be applied after another resolved the episode).
	if suppressedRun(u, unit, run) && (!remindsUnit(unit) || !sampledAt.IsZero()) {
		return nil
	}
	episode, opened := "", time.Time{}
	var over []string
	for invocation, recorded := range unitRecords(u, unit) {
		if episodeOver(u, unit, invocation) {
			over = append(over, invocation)
			continue
		}
		if episode == "" || recorded.Before(opened) || (recorded.Equal(opened) && invocation < episode) {
			episode, opened = invocation, recorded
		}
	}
	if episode == "" && slices.Contains(over, run) && !owedRecovery(u, unit, run) {
		reopenRun(u, report.UnitFailedKey(unit, run), setAside)
		// A firing observes the new failure now; the hook recorded its
		// own observation before this (alerts-and-dashboard.md, "Paging
		// invariant").
		if u.hookRun == "" {
			u.sent[channelKey("observed", report.UnitFailedKey(unit, run))] = at
		}
		over = slices.DeleteFunc(over, func(invocation string) bool { return invocation == run })
	}
	err := pageEpisode(u, unit, episode, run, journalctl, secrets, senders, at, sampledAt, every, policy)
	return errors.Join(err, closeOver(u, unit, over, journalctl, secrets, senders, setAside, at, every, policy))
}

// episodeOver reports whether the episode begun by invocation is over: its
// unit was seen well and the recovery was marked (recoveredKey). Its record
// stays while a page is owed or a channel still needs to close its incident
// (ADR 0019, "Alerting"). The marker precedes every close and can
// survive even successful closes if the final save fails.
func episodeOver(u *unitState, unit, invocation string) bool {
	return u.repeats[recoveredKey(report.UnitFailedKey(unit, invocation))] > 0
}

// owedRecovery reserves an ended episode's key and original observation
// until its page has been delivered (ADR 0019, "Alerting").
func owedRecovery(u *unitState, unit, run string) bool {
	return episodeOver(u, unit, run) && owesPage(u, report.UnitFailedKey(unit, run))
}

// episodeOpen reports whether unit has an episode that is not over.
func episodeOpen(u *unitState, unit string) bool { return openingRun(u, unit) != "" }

// openingRun is the run that began unit's open episode, the oldest recorded
// that is not over, ties broken by invocation as failedRun breaks them; empty
// when none is open (ADR 0019, "Alerting").
func openingRun(u *unitState, unit string) string {
	episode, opened := "", time.Time{}
	for invocation, recorded := range unitRecords(u, unit) {
		if episodeOver(u, unit, invocation) {
			continue
		}
		if episode == "" || recorded.Before(opened) || (recorded.Equal(opened) && invocation < episode) {
			episode, opened = invocation, recorded
		}
	}
	return episode
}

// reopenRun makes the run keyed key, whose episode was over, open again, so
// that it pages afresh and no close of the old episode ends the new one. Every
// channel forgets it but one set aside that can close what it opened: its
// incident is still open there and stands for the run failed again
// (awaitingResolve). Its delivery time goes, so no reminder dates the new
// episode from the old one, and the channel is reminded of the new one in the
// first firing in which it works (remindRun). The reminder counts stay
// (reminderCounts). The observation is kept for the caller to make the new
// failure's; the old escalation clock goes, so the new episode waits the full
// escalation delay (alerts-and-dashboard.md, "Paging invariant": a recovery
// clears the clock).
func reopenRun(u *unitState, key string, setAside []channelFault) {
	keep := awaitingResolve(setAside)
	for channel := range keep {
		delete(u.sent, channelKey(channel, key))
	}
	keep["observed"] = true
	counts := reminderCounts(u, key)
	forgetAlert(key, keep, u.seen, u.sent, u.repeats)
	maps.Copy(u.repeats, counts)
}

// reminderCounts are the records of how many reminders each channel took of
// the episode keyed key (remindedKey). They must outlive the episode while its
// issue is open: a reminder's comment is named by its ordinal, and one given
// an ordinal the issue already holds is taken as written and never posted.
func reminderCounts(u *unitState, key string) map[string]int {
	counts := map[string]int{}
	for k, n := range u.repeats {
		if strings.HasPrefix(k, "reminded:") && strings.HasSuffix(k, channelKey("", key)) {
			counts[k] = n
		}
	}
	return counts
}

// orderRecoveries puts the oldest observations first, breaking ties by
// invocation so a channel that stops mid-firing reaches the same episodes
// on replay (ADR 0019, "Alerting").
func orderRecoveries(u *unitState, unit string, runs []string) []string {
	observed := func(run string) time.Time {
		return u.sent[channelKey("observed", report.UnitFailedKey(unit, run))]
	}
	slices.SortFunc(runs, func(a, b string) int {
		if c := observed(a).Compare(observed(b)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return runs
}

// closeOver retries owed pages and closes for ended episodes, each begun by the run
// named. It runs after the page of the failure now open, which no issue
// tracker may hold back (ADR 0019, "Alerting"). A failed preliminary
// save warns on every owed page and defers every close to a later firing.
func closeOver(u *unitState, unit string, over []string, journalctl string, secrets []string, senders []sender, setAside []channelFault, at time.Time, every time.Duration, policy *pagingPolicy) error {
	if len(over) == 0 {
		return nil
	}
	errs := []error{u.record()}
	for _, invocation := range orderRecoveries(u, unit, over) {
		errs = append(errs, resolveKey(u, unit, invocation, journalctl, secrets, senders, setAside, at, every, policy))
	}
	return errors.Join(errs...)
}

// pageEpisode pages run, a failed run of unit, as the first of an episode when
// episode, the run that began the open one, is empty, and otherwise as a later
// run of it (failedRun).
func pageEpisode(u *unitState, unit, episode, run, journalctl string, secrets []string, senders []sender, at, sampledAt time.Time, every time.Duration, policy *pagingPolicy) error {
	var errs []error
	if run == unnamedRun {
		if episode == "" {
			run = unnamedRun + "-" + at.UTC().Format("20060102T150405.000000000Z")
		} else {
			run = ""
		}
	}
	if episode != "" && run != "" && run != episode && !sampledAt.IsZero() && !latestRun(u, report.UnitFailedKey(unit, episode)).Before(sampledAt) {
		run = ""
	}
	if episode == "" {
		return pageRun(u, unit, run, journalctl, secrets, senders, at, every, policy)
	}
	if episode == run {
		// The unit is failed under the run that opened the episode: still
		// the same failure, so a reminder falls due even though no later run
		// was named.
		errs = append(errs, pageRun(u, unit, episode, journalctl, secrets, senders, at, every, policy))
		if !remindsUnit(unit) {
			return errors.Join(errs...)
		}
		return errors.Join(append(errs, remindRun(u, unit, episode, "", senders, at, policy))...)
	}
	// A channel that has not yet taken the episode's page is sent it first.
	errs = append(errs, pageRun(u, unit, episode, journalctl, secrets, senders, at, every, policy))
	if !remindsUnit(unit) {
		noteLaterRun(u, unit, episode, run, at)
		return errors.Join(append(errs, u.record())...)
	}
	return errors.Join(append(errs, remindRun(u, unit, episode, run, senders, at, policy))...)
}

// remindsUnit is whether a failed unit is reminded hourly. The data job is
// not: its timer runs it again. The Gateway port guard also pages once and
// is resolved when loaded (docs/manual/server.md, "A failed unit"). The episode
// ends when a run ends well (ADR 0019, "Alerting": each incident once, and a
// fault that persists is not left silent). Its latest later failed run is
// still recorded (noteLaterRun), so that the episode's resolve marks that run
// handled (handleRuns) and it does not page again.
func remindsUnit(unit string) bool { return !dataJobUnit.MatchString(unit) }

// dataJobUnit matches jobs and the Gateway port guard that page once and
// are only resolved (docs/manual/server.md, "A failed unit"): Boost's data job
// ti-data.service, an IRA's ti-data@<account>.service, or an account's Flex reader
// ti-flex@<account>.service, or ti-memory.service (lessons-2026-10.md
// L1/L8), or ti-cpu-steal.service or ti-network-watchdog.service
// (docs/manual/server.md, "CPU steal" and "The network watchdog"), or
// ti-gateway-guard.service. A unit it matches is paged once by its
// OnFailure hook and then only resolved, never reminded, and never holds back
// the heartbeat (ADR 0019, "Alerting": each incident once, and a fault that
// persists is not left silent). Only these
// jobs and the port guard may match: the engine, the adapter and the
// reporter must stay excluded, or their failures would lose their reminders.
var dataJobUnit = regexp.MustCompile(`^(ti-data(@[a-z0-9][a-z0-9-]*)?|ti-flex@[a-z0-9][a-z0-9-]*|ti-memory|ti-cpu-steal|ti-network-watchdog|ti-gateway-guard)\.service$`)

// unnamedRun is what a firing names a failed unit systemd gave no invocation
// for.
const unnamedRun = "unnamed"

// recoveredKey marks an episode whose unit was seen well. Its channels
// still need closing, but a new failure already starts a new episode
// (alerts-and-dashboard.md, "Maintenance windows"). The marker counts as
// durable only once a save of it has succeeded under the current lock, so
// resolveKey saves it before every close (ADR 0019, "Alerting").
func recoveredKey(key string) string { return channelKey("recovered", key) }

// failedRunKey identifies the latest later run and, for a time-keyed
// episode, its named opener at the observation time (ADR 0019, "Alerting").
// Only later runs contribute to runsKey.
func failedRunKey(run, key string) string { return channelKey("run:"+run, key) }

// runsKey counts the later failed runs of the episode keyed key.
func runsKey(key string) string { return channelKey("runs", key) }

// latestRun is when the episode keyed key last recorded a later failed run.
func latestRun(u *unitState, key string) time.Time {
	var latest time.Time
	for k, at := range u.sent {
		if strings.HasPrefix(k, "run:") && strings.HasSuffix(k, channelKey("", key)) && at.After(latest) {
			latest = at
		}
	}
	return latest
}

// remindedKey names the channel's reminder baseline for this episode.
// The hook and periodic firing record any page delivery later than the
// failure reading here. Each reminder replaces that time (ADR 0019,
// "Alerting"; alerts-and-dashboard.md, "Paging invariant").
func remindedKey(channel, key string) string { return channelKey("reminded:"+channel, key) }

// noteLaterRun records run, a later failed run of the episode begun by
// episode, as its latest and counts it once (none when run is empty): the
// record the reminders count and, for the data job, the one handleRuns reads
// when the episode resolves (ADR 0019, "Alerting").
func noteLaterRun(u *unitState, unit, episode, run string, at time.Time) {
	key := report.UnitFailedKey(unit, episode)
	if run == "" || !u.sent[failedRunKey(run, key)].IsZero() {
		return
	}
	for k, recorded := range u.sent {
		if strings.HasPrefix(k, "run:") && strings.HasSuffix(k, channelKey("", key)) {
			// The opener still identifies holds and delayed hooks after
			// a later run joins (alerts-and-dashboard.md, "Maintenance windows").
			if strings.HasPrefix(episode, unnamedRun+"-") && recorded.Equal(u.sent[channelKey("observed", key)]) {
				continue
			}
			delete(u.sent, k)
		}
	}
	u.sent[failedRunKey(run, key)] = at
	u.repeats[runsKey(key)] = nextCount(u.repeats[runsKey(key)])
}

// remindRun counts a later failed run, if named, and reminds each channel
// due since its page or last reminder (ADR 0019, "Alerting";
// alerts-and-dashboard.md, "Paging invariant"). Only readAt orders failed
// runs. The clock under the lock controls routing and reminder eligibility.
// A failed reminder stays due for the next firing that finds the unit failed.
func remindRun(u *unitState, unit, episode, run string, senders []sender, readAt time.Time, policy *pagingPolicy) error {
	key := report.UnitFailedKey(unit, episode)
	noteLaterRun(u, unit, episode, run, readAt)
	at := u.now(readAt)
	interval := unitReminderInterval
	var policyErr error
	if policy != nil {
		a := report.Alert{Key: key, Kind: report.KindUnitFailed, Repeat: true}
		all := senders
		var quiet bool
		senders, _, interval, quiet, policyErr = policy.route(all, a, u.sent, at, interval)
		if quiet {
			// Delivery may have crossed into the window. Save new requests
			// before trying them, even if the window ends before the next
			// firing (alerts-and-dashboard.md, "Paging invariant").
			if fresh := newCancellations(u.seen, key); len(fresh) > 0 {
				policyErr = errors.Join(policyErr, u.record())
				policyErr = errors.Join(policyErr, retryOnly(all, key, u.seen, fresh, u.now(at)))
			}
			return errors.Join(policyErr, u.record())
		}
	}
	runs, since := 1+u.repeats[runsKey(key)], u.sent[channelKey("observed", key)]
	var due, echoes []sender
	for _, s := range senders {
		if _, echo := s.(echoOnly); echo {
			echoes = append(echoes, s)
			continue
		}
		took := u.sent[channelKey(s.name(), key)]
		if !u.seen[channelKey(s.name(), key)] {
			continue
		}
		// No time means an incident kept from an earlier episode (reopenRun):
		// the channel has not been told of this one, so it is due now.
		if !took.IsZero() && (since.IsZero() || took.Before(since)) {
			since = took
		}
		last := u.sent[remindedKey(s.name(), key)]
		if last.IsZero() {
			last = took
		}
		if at.Sub(last) >= interval {
			due = append(due, s)
		}
	}
	if since.IsZero() {
		since = readAt
	}
	errs := []error{policyErr}
	if len(due) > 0 {
		// The reminder states the failure as of its reading; the clock under
		// the lock only decides when it is due (alerts-and-dashboard.md,
		// "Paging invariant").
		a := withUnitRecordUnsaved(u, report.UnitStillFailedAlert(hostName(), unit, episode, since, runs, readAt))
		for _, s := range echoes {
			_ = s.send(a, 0)
		}
		// The paging channels are reminded before an issue tracker, so a
		// slow tracker never holds back a page (ADR 0019, "Alerting"); a
		// tracker is given the reminder's own ordinal, so it comments on the
		// open issue rather than taking the reminder for the first page.
		for _, s := range trackersLast(due) {
			var err error
			if is, ok := s.(*issuesSender); ok {
				ordinal := nextCount(u.repeats[remindedKey(s.name(), key)])
				if err = is.remind(a, ordinal); err == nil {
					u.repeats[remindedKey(s.name(), key)] = ordinal
				}
			} else {
				if err = s.send(a, 0); err == nil {
					keepReceipt(s, a, u.seen, at, policy.nearAt(at))
				}
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", s.name(), err))
				continue
			}
			u.sent[remindedKey(s.name(), key)] = at
		}
	}
	return errors.Join(append(errs, u.record())...)
}

// pageRun pages each eligible channel that has yet to take the failed run
// (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
func pageRun(u *unitState, unit, invocation, journalctl string, secrets []string, senders []sender, readAt time.Time, every time.Duration, policy *pagingPolicy) error {
	episode := invocation
	if owedRecovery(u, unit, invocation) {
		// The invocation cannot distinguish these episodes. Use the
		// usual time key for the new one, retaining the invocation for
		// the journal read and the original key for closeOver.
		episode = timeKeyRun(u, unit, invocation, readAt)
	}
	return pageAlert(u, unit, invocation, journalctl, secrets, senders, readAt, every, policy, func(reason string, _ time.Time) report.Alert {
		return report.UnitFailedAlert(hostName(), unit, episode, reason, readAt)
	})
}

// timeKeyRun records invocation, a reused run whose old episode's recovery
// is still owed, as a new episode named by readAt, and returns that name
// (ADR 0019, "Alerting"). The real invocation is kept for holds and delayed
// hooks; it is the first run, so it adds nothing to the later-run count.
func timeKeyRun(u *unitState, unit, invocation string, readAt time.Time) string {
	episode := unnamedRun + "-" + readAt.UTC().Format("20060102T150405.000000000Z")
	key := report.UnitFailedKey(unit, episode)
	u.sent[channelKey("observed", key)] = readAt
	u.sent[failedRunKey(invocation, key)] = readAt
	return episode
}

// pageAlert routes a failure or its owed recovery page under the same key
// (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
// The builder receives the notification time from the routing check after
// the journal read. Its key identifies the episode, while invocation
// identifies the journal to read.
// readAt orders failed runs against a firing's systemd sample. The clock
// under the lock controls routing after cancellations and journal reads,
// including the hook's late line (docs/manual/server.md, "A failed unit").
// Any delivery later than the failure reading, by the hook or a firing,
// sets that channel's first reminder baseline.
func pageAlert(u *unitState, unit, invocation, journalctl string, secrets []string, senders []sender, readAt time.Time, every time.Duration, policy *pagingPolicy, build func(string, time.Time) report.Alert) error {
	base := build("", readAt)
	key := base.Key
	all := senders
	deliverAt := readAt
	if u.hookRun == "" {
		deliverAt = u.now(readAt)
	}
	var policyErr error
	// Every delivery needs its observation, even when routing is bypassed
	// (alerts-and-dashboard.md, "Paging invariant").
	observed := channelKey("observed", key)
	loadedObserved := u.sent[observed]
	if loadedObserved.IsZero() {
		u.sent[observed] = readAt
	}
	if policy != nil {
		escalation := channelKey("escalation", key)
		loadedEscalation := u.sent[escalation]
		// If this first route's save fails, skip all pending cancellations
		// for this alert here, including earlier requests. A new request
		// depends on a later save in this firing to survive a restart.
		// Every due page still goes (alerts-and-dashboard.md,
		// "Maintenance windows"; ADR 0019, "Alerting").
		var quiet bool
		senders, _, _, quiet, policyErr = policy.route(all, base, u.sent, deliverAt, every)
		if quiet {
			queueReceiptCancellations(u.seen, key, true)
		}
		// A hook, a reopened run or a released guard can set observed
		// before pageRun. When starting a delay from that value, check
		// the locked record before the save can replace it. Only a saved
		// observation can reproduce the start (alerts-and-dashboard.md,
		// "Paging invariant").
		if policy.after > 0 && loadedEscalation.IsZero() && !loadedObserved.IsZero() && !u.sent[escalation].IsZero() {
			_, saved, _, _, err := loadUnitRecord(u.path)
			// An unreadable record counts as unsaved, which only pages
			// sooner; it adds no error to a firing whose save succeeds.
			if err != nil || !saved[observed].Equal(loadedObserved) {
				loadedObserved = time.Time{}
			}
		}
		if saveErr := u.record(); saveErr != nil {
			policyErr = errors.Join(policyErr, saveErr)
			// A removed window resets a future start to now on every
			// firing. A closed window's end, in contrast, is reproducible.
			// Waive only this page's delay (alerts-and-dashboard.md,
			// "Paging invariant").
			// Route starts from the saved observation when no escalation
			// start was saved, so a future one (a backward clock step) is
			// reset the same way.
			savedStart := loadedEscalation
			if savedStart.IsZero() {
				savedStart = loadedObserved
			}
			lostStart := savedStart.IsZero()
			resetFuture := savedStart.After(deliverAt) && u.sent[escalation].Before(savedStart)
			if policy.after > 0 && (lostStart || resetFuture) {
				immediate := *policy
				immediate.after = 0
				policy = &immediate
			}
		} else {
			_, cancelErr := retryReceiptCancellations(all, key, u.seen, deliverAt, false)
			policyErr = errors.Join(policyErr, cancelErr)
		}
	}
	// Cancellations and journal reads can span a window boundary or an
	// escalation deadline. Recheck against the original channels and alert
	// before skipping a page or delivering it. Save new requests before
	// delivery and try them afterwards, once per receipt (ADR 0019,
	// "Alerting"; alerts-and-dashboard.md, "Paging invariant").
	var cancelAfter map[string]bool
	interval := every
	recheck := func(reason string) report.Alert {
		deliverAt = u.now(readAt)
		a := build(reason, deliverAt)
		var routeErr error
		var quiet bool
		senders, a, interval, quiet, routeErr = policy.route(all, a, u.sent, deliverAt, every)
		policyErr = errors.Join(policyErr, routeErr)
		if quiet {
			cancelAfter = newCancellations(u.seen, key)
			policyErr = errors.Join(policyErr, u.record())
		}
		return a
	}
	finish := func(pageErr error) error {
		if len(cancelAfter) > 0 {
			policyErr = errors.Join(policyErr, retryOnly(all, key, u.seen, cancelAfter, u.now(deliverAt)))
		}
		return errors.Join(policyErr, pageErr, u.record())
	}
	if base.Severity != report.Routine && allTook(senders, key, u.seen) {
		recheck("")
		if allTook(senders, key, u.seen) {
			return finish(nil)
		}
	}
	var reason string
	if u.hookRun != "" && u.hookRun == invocation && u.clock != nil {
		// Save before waiting for the hook's late line so a stopped hook
		// leaves the observation for the next firing (docs/manual/server.md,
		// "A failed unit"; ADR 0019, "Alerting").
		policyErr = errors.Join(policyErr, u.record())
		reason = settledReason(journalctl, unit, invocation, secrets)
	} else {
		reason = unitReason(journalctl, unit, invocation, secrets)
	}
	a := recheck(reason)
	note := func() string {
		if u.unsaved {
			return unitRecordUnsavedNote
		}
		return ""
	}
	// Stamp active failures with the step's reading (readAt), never the
	// delivery time after a wait. A firing resolves no page stamped at or after its own
	// sample of systemd, so a sample taken during the wait still resolves it.
	// Read the reminder baseline as each delivery is recorded so a slow
	// channel gets its full interval (remindedKey).
	// A retained incident with no time still needs a reminder (remindRun).
	// For an owed recovery, deliverClassified stamps the actual send,
	// including a notification on such an incident.
	before := maps.Clone(u.seen)
	recovery := report.IsUnitFailedRecovered(a)
	record := func() error {
		var now time.Time
		for _, s := range senders {
			// A tracker never stamps a recovery page (deliverClassified).
			if _, tracker := s.(issueTracking); recovery && tracker {
				continue
			}
			if ck := channelKey(s.name(), key); u.seen[ck] && !before[ck] && u.sent[ck].IsZero() {
				u.sent[ck] = readAt
				if deliverAt.After(readAt) {
					if now.IsZero() {
						now = u.now(deliverAt)
					}
					u.sent[remindedKey(s.name(), key)] = now
				}
			}
		}
		return u.record()
	}
	// No paging policy here: it has already routed this page above, and its
	// senders, text and interval are the ones passed on.
	err := deliverClassified(senders, a, u.seen, u.sent, u.repeats, deliverAt, interval, record, nil, policy.nearAt(deliverAt), note)
	return finish(err)
}

// newCancellations requests the cancellation of the operational receipts of
// the alert keyed key (queueReceiptCancellations) and returns the requests
// that were not already pending: a pending one was tried by the route that
// found it, and is left for the next firing
// (docs/manual/alerts-and-dashboard.md, "Paging invariant").
func newCancellations(seen map[string]bool, key string) map[string]bool {
	pending := map[string]bool{}
	for k := range seen {
		if strings.HasPrefix(k, "cancel:") {
			pending[k] = true
		}
	}
	queueReceiptCancellations(seen, key, true)
	fresh := map[string]bool{}
	for k := range seen {
		if strings.HasPrefix(k, "cancel:") && !pending[k] {
			fresh[strings.TrimPrefix(k, "cancel:")] = true
		}
	}
	return fresh
}

// retryOnly tries the requested cancellations of the receipts named in only
// (retryReceiptCancellations) and none other, and clears from seen each one
// made or no longer needed; one that fails stays requested in seen for the
// next firing (docs/manual/alerts-and-dashboard.md, "Paging invariant").
func retryOnly(senders []sender, key string, seen, only map[string]bool, now time.Time) error {
	view := map[string]bool{}
	for k := range only {
		if seen[k] && seen["cancel:"+k] {
			view[k], view["cancel:"+k] = true, true
		}
	}
	_, err := retryReceiptCancellations(senders, key, view, now, false)
	for k := range only {
		if !view["cancel:"+k] {
			delete(seen, k)
			delete(seen, "cancel:"+k)
		}
	}
	return err
}

// unitReason is the failed run's own last journal line
// (_SYSTEMD_INVOCATION_ID), cleaned for a page. A run that wrote nothing (a
// start systemd refused, such as a missing EnvironmentFile) is explained by
// systemd's own first "Failed" line about that run (UNIT= and INVOCATION_ID=
// from PID 1). It is never a line from an earlier run, nor journalctl's own
// notice that it found nothing ("-- No entries --"): it is run with -q, and a
// line it prints beginning "-- " is not the run's.
func unitReason(journalctl, unit, invocation string, secrets []string) string {
	if !invocationShape.MatchString(invocation) {
		return "(systemd named no invocation for the failed run, so its journal lines were not read)"
	}
	own, err := unitCommand(journalctl, "-q", "_SYSTEMD_UNIT="+unit, "_SYSTEMD_INVOCATION_ID="+invocation, "-n", "1", "-o", "cat", "--no-pager")
	if err != nil {
		return "(the unit's journal could not be read)"
	}
	if lines := journalLines(own); len(lines) > 0 {
		return report.UnitFailedReason(lines[0], secrets)
	}
	systemd, err := unitCommand(journalctl, "-q", "_PID=1", "UNIT="+unit, "INVOCATION_ID="+invocation, "-n", "50", "-o", "cat", "--no-pager")
	if err != nil {
		return "(the unit's journal could not be read)"
	}
	for _, line := range journalLines(systemd) {
		if strings.Contains(line, "Failed") {
			return report.UnitFailedReason(line, secrets)
		}
	}
	return report.UnitFailedReason("", secrets)
}

// unitReasonWait and unitReasonPause bound the hook's wait for a run's own
// last line (settledReason); unitReasonQuiet is how long that line must stay
// the same to count as the run's final one. unitReasonNow and unitReasonSleep
// are the wait's clock and pause; tests replace them, so no test depends on
// wall time.
const (
	unitReasonWait  = 3 * time.Second
	unitReasonPause = 250 * time.Millisecond
	unitReasonQuiet = time.Second
)

var (
	unitReasonNow   = time.Now
	unitReasonSleep = time.Sleep
)

// settledReason is the hook's reason for its own failed run (unitReason),
// once the run's own last journal line has settled. A run that executed may
// write its reason through its output stream, which journald can take in
// after PID 1's own result line, and the hook cannot make the journal catch
// up (journalctl --sync needs root). So unless PID 1's lines show a start it
// refused, the run's own last line is read again, unitReasonPause apart,
// until it has stayed the same for unitReasonQuiet or about unitReasonWait
// is up, plus at most one more read. A read that fails, or one that finds
// nothing after a line was seen, ends the wait with the last line seen, so a
// line once read is never lost. A run with no line of its own is explained
// by PID 1's first "Failed" line, read again after the wait, or else the one
// read before it; with neither, a read that failed during the wait means the
// journal could not be read, not that the run wrote nothing
// (docs/manual/server.md, "A failed unit").
func settledReason(journalctl, unit, invocation string, secrets []string) string {
	if !invocationShape.MatchString(invocation) {
		return unitReason(journalctl, unit, invocation, secrets)
	}
	last, err := ownLastLine(journalctl, unit, invocation)
	if err != nil {
		return unitReason(journalctl, unit, invocation, secrets)
	}
	failed, refused, _ := systemdFailed(journalctl, unit, invocation)
	if refused {
		if last == "" {
			last = failed
		}
		return report.UnitFailedReason(last, secrets)
	}
	start := unitReasonNow()
	changed := start
	var readErr error
	for unitReasonNow().Sub(start)+unitReasonPause <= unitReasonWait {
		unitReasonSleep(unitReasonPause)
		line, err := ownLastLine(journalctl, unit, invocation)
		if err != nil || line == "" && last != "" {
			readErr = err
			break
		}
		if line != last {
			last, changed = line, unitReasonNow()
			continue
		}
		if line != "" && unitReasonNow().Sub(changed) >= unitReasonQuiet {
			break
		}
	}
	if last != "" {
		return report.UnitFailedReason(last, secrets)
	}
	again, _, err := systemdFailed(journalctl, unit, invocation)
	switch {
	case err == nil && again != "":
		failed = again
	case failed == "" && (err != nil || readErr != nil):
		return "(the unit's journal could not be read)"
	}
	return report.UnitFailedReason(failed, secrets)
}

// ownLastLine is the run's own last journal line, or "" when the journal has
// none of its lines.
func ownLastLine(journalctl, unit, invocation string) (string, error) {
	own, err := unitCommand(journalctl, "-q", "_SYSTEMD_UNIT="+unit, "_SYSTEMD_INVOCATION_ID="+invocation, "-n", "1", "-o", "cat", "--no-pager")
	if err != nil {
		return "", err
	}
	if lines := journalLines(own); len(lines) > 0 {
		return lines[0], nil
	}
	return "", nil
}

// refusedStarts are PID 1's lines that show a start it refused, so the run
// never executed and wrote nothing to wait for. Any other line, such as a
// timeout or out-of-memory result, can follow a run that executed
// (docs/manual/server.md, "A failed unit").
var refusedStarts = []string{"Failed to load environment files", "Failed to spawn"}

// systemdFailed is PID 1's first "Failed" line about the run ("" when it has
// none) and whether its lines positively show a start it refused. A read that
// fails shows neither.
func systemdFailed(journalctl, unit, invocation string) (failed string, refused bool, err error) {
	systemd, err := unitCommand(journalctl, "-q", "_PID=1", "UNIT="+unit, "INVOCATION_ID="+invocation, "-n", "50", "-o", "cat", "--no-pager")
	if err != nil {
		return "", false, err
	}
	for _, line := range journalLines(systemd) {
		if failed == "" && strings.Contains(line, "Failed") {
			failed = line
		}
		for _, r := range refusedStarts {
			refused = refused || strings.Contains(line, r)
		}
	}
	return failed, refused, nil
}

// journalLines are the non-blank lines journalctl printed, without its own
// notices, which begin "-- " ("-- No entries --").
func journalLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(strings.TrimSpace(line), "-- ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// secretValues are the values of the secrets the reporter holds, so that a
// journal line echoing one is cleaned before it is sent: the environment's
// and every line of the secrets file. Under systemd that file holds only the
// reporter's own keys, so another unit's secret is not among them: each
// program keeps its own out of its journal lines (docs/manual/server.md,
// "Where the secrets live").
func secretValues(getenv func(string) string, secretsFile string) []string {
	var values []string
	for _, k := range []string{"TI_NTFY_TOPIC", "TI_NTFY_SERVER", "TI_PUSHOVER_APP_TOKEN", "TI_PUSHOVER_USER_KEY", "TI_PUSHOVER_URL", "TI_HEARTBEAT_URL", "TI_GITHUB_ISSUES_TOKEN"} {
		if v := getenv(k); v != "" {
			values = append(values, v)
		}
	}
	if secretsFile == "" {
		return values
	}
	raw, err := os.ReadFile(secretsFile)
	if err != nil {
		return values
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if _, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && strings.TrimSpace(v) != "" {
			values = append(values, strings.TrimSpace(v))
		}
	}
	return values
}

// unitSample is what systemd said of a unit at the start of a firing: whether
// it was failed, and its current invocation (the failed run's, when failed).
type unitSample struct {
	failed     bool
	state      string // systemd's ActiveState
	subState   string // systemd's SubState
	invocation string
}

// sampleUnits asks systemd for the state and invocation of each unit
// (`systemctl show -p ActiveState -p SubState -p InvocationID`). A systemctl that cannot
// be run, gives an answer that cannot be read (report.ParseSystemdShow),
// does not answer, or answers an ActiveState systemd does not define
// (knownActiveStates) is an error, never "none failed": an unchecked unit is
// not a healthy one. Each such unit is left out of the samples and named in
// the error with what follows for it: these are trading units, so the caller
// skips the whole unit step, keeping every record, and withholds the
// heartbeat.
func sampleUnits(systemctl string, units []string) (map[string]unitSample, error) {
	return sampleUnitsFor(systemctl, units, "the trading-unit check was incomplete, so there is no unit-failure backup page, reminder or resolution at this firing, the firing fails and no heartbeat ping is sent")
}

// sampleUnitsFor is sampleUnits with the consequence its error names for an
// unchecked unit; what follows is the caller's (a resolve-only caller neither
// fails the firing nor withholds the heartbeat).
func sampleUnitsFor(systemctl string, units []string, consequence string) (map[string]unitSample, error) {
	samples := map[string]unitSample{}
	var failures []error
	for _, unit := range units {
		props, err := showUnit(systemctl, unit)
		if err != nil {
			failures = append(failures, fmt.Errorf("reporter: systemctl show %s failed or its answer was unreadable: %w: %s", unit, err, consequence))
			continue
		}
		state, answered := props["ActiveState"]
		if !answered {
			failures = append(failures, fmt.Errorf("reporter: systemctl show %s answered no ActiveState: %s", unit, consequence))
			continue
		}
		// An empty or unrecognised ActiveState is unusable evidence, not "not
		// failed": the unit is left out of the samples, so no incident of it is
		// resolved on its word (ADR 0019, "Alerting": fail closed;
		// docs/manual/alerts-and-dashboard.md, "The reporter itself", the row
		// `<host>: <unit> failed`).
		if !knownActiveStates[state] {
			failures = append(failures, fmt.Errorf("reporter: systemctl show %s answered ActiveState=%q, which is not a state systemd defines: %s", unit, state, consequence))
			continue
		}
		samples[unit] = unitSample{failed: state == "failed", state: state, subState: props["SubState"], invocation: props["InvocationID"]}
	}
	return samples, errors.Join(failures...)
}

// gatewayGuardUnit is the Gateway port guard, a oneshot with
// RemainAfterExit=yes (deploy/systemd/ti-gateway-guard.service).
const gatewayGuardUnit = "ti-gateway-guard.service"

// guardLoaded is whether a sample shows the guard's rules loaded: active with
// SubState=exited, its oneshot's state after a successful load. Inactive
// (stopped or never loaded) is not that evidence (docs/manual/server.md,
// "A failed unit").
func guardLoaded(sample unitSample) bool {
	return sample.state == "active" && sample.subState == "exited"
}

// showUnit is `systemctl show -p ActiveState -p SubState -p InvocationID
// <unit>`, read into its properties, with no judgement of what they say.
func showUnit(systemctl, unit string) (map[string]string, error) {
	out, err := unitCommand(systemctl, "show", "-p", "ActiveState", "-p", "SubState", "-p", "InvocationID", unit)
	if err != nil {
		return nil, err
	}
	return report.ParseSystemdShow(out)
}

// unitInvocation is the unit's current InvocationID as systemctl answers it,
// or "" if systemctl failed, its answer was unreadable or ActiveState was missing.
// An ActiveState that is empty or not systemd's is not judged here: it is
// unusable as recovery evidence (sampleUnitsFor), but it does not make the
// invocation systemd named any less the run's identity, so the hook keys its
// page by it as before (docs/manual/server.md, "A failed unit": one page per
// failure, keyed by systemd's invocation ID).
func unitInvocation(systemctl, unit string) string {
	props, err := showUnit(systemctl, unit)
	if _, answered := props["ActiveState"]; err != nil || !answered {
		return ""
	}
	return props["InvocationID"]
}

// checkResolveUnits refuses, at startup, a -resolve-units name that is not a
// unit the reporter may only resolve (a job or the Gateway port guard: remindsUnit
// is false) or that -units also names. A -resolve-units unit is left out of
// the heartbeat's hold and the state-at-start page, and its delivery errors
// are soft, so a trading unit listed there would lose both (ADR 0019,
// "Alerting": a fault that persists is not left silent); the two lists stay
// disjoint so a unit has one treatment.
func checkResolveUnits(resolveOnly, monitored []string) error {
	if err := checkTradingUnits("-resolve-units", resolveOnly); err != nil {
		return err
	}
	for _, unit := range resolveOnly {
		if slices.Contains(monitored, unit) {
			return fmt.Errorf("reporter: -resolve-units %q is also in -units: a unit is either monitored or only resolved", unit)
		}
		if remindsUnit(unit) {
			return fmt.Errorf("reporter: -resolve-units %q is a trading unit (the engine, the adapter or the reporter): only a data job, Flex reader, memory sampler, CPU steal check, network watchdog or Gateway port guard (ti-data.service, ti-data@<account>.service, ti-flex@<account>.service, ti-memory.service, ti-cpu-steal.service, ti-network-watchdog.service or ti-gateway-guard.service) may be only resolved, since a trading unit must be paged, reminded and held against the heartbeat", unit)
		}
	}
	return nil
}

// splitUnits is the -units list.
func splitUnits(list string) []string {
	var units []string
	for _, u := range strings.Split(list, ",") {
		if u = strings.TrimSpace(u); u != "" {
			units = append(units, u)
		}
	}
	return units
}

// unitStep pages each failed trading unit's failed run that has not been
// paged (the hook does this at the moment of failure; this catches a hook
// that could not deliver, a unit that failed before the hook was installed,
// and a start refused while the unit was already failed, which systemd does
// not hand to OnFailure=) unless its episode was paged (failedRun), and
// resolves the episode of every unit seen not failed. samples are systemd's
// answers at the start of the firing, sampledAt their time: an episode whose
// page or latest failed run was recorded since then has a run newer than the
// sample, so it is never ended on the sample's word. Both reporters and the hook share the record under a lock.
// The failure reading (at) orders runs. The step reads clock under the lock
// for holds, routes, deliveries and cancellations, so it never holds a failure
// decided near or requests a cancellation for a window that ended while it
// waited (alerts-and-dashboard.md, "Maintenance windows" and "Paging invariant").
//
// A resolve-only unit (the data job) is judged by run identity instead of a
// clock: current asks systemd for its state under the lock, so no older
// sample can page or resolve on a newer run's word. A failed run is paged
// once (failedRun), and not again while it is among the newest resolved runs
// (the bounded handled record, saved with the recovery), and an inactive or active
// unit under any run resolves its episode (ADR 0019, "Alerting": each
// incident once). The Gateway port guard, monitored or resolve-only,
// resolves only when active with SubState=exited (guardLoaded), and a failure
// of it a window held pages once the window has closed while it is not. The returned errors split by cause: a failure to deliver or
// sample for a resolve-only unit is soft (logged by the caller and retried at
// the next firing), and every other error, including any failure to persist
// the record, is hard and fails the firing (ADR 0019: delivery state is
// durable).
func unitStep(path string, units, resolveOnly []string, samples map[string]unitSample, sampledAt time.Time, journalctl string, secrets []string, senders []sender, setAside []channelFault, at time.Time, clock func() time.Time, near bool, every time.Duration, window func() time.Time, current func(string) (unitSample, error), note func(string), policy *pagingPolicy) (soft, hard error) {
	var softErrs, hardErrs []error
	// Every route of the step keeps the firing's classification, near, while
	// each delivery keeps its own time (pagingPolicy.classified).
	policy = policy.classified(near)
	if clock == nil {
		clock = func() time.Time { return at }
	}
	err := withUnitStateClock(path, at, unitLockWait, clock, func(u *unitState) error {
		// Held records are a window's. Whether one holds a failed unit is asked
		// of window at that unit's decision, under this lock, never once for
		// the step. Only operational failures wait (alerts-and-dashboard.md,
		// "Maintenance windows"). A unit that recovered has its older held
		// runs marked handled, so a stale redelivery of one never pages it, and,
		// once the window has closed, the hold is forgotten and note is given one
		// line saying it was held and recovered. A record newer than the sample,
		// or of a unit this instance does not sample, is left exactly as it is
		// (maintenance.go).
		changed := false
		// Units sampled failed go first, so an owed recovery page of an
		// earlier unit never uses up a channel before a new failure is tried
		// (alerts-and-dashboard.md, "Paging invariant"). Otherwise the order
		// is the configuration's.
		order := append([]string{}, units...)
		slices.SortStableFunc(order, func(a, b string) int {
			switch fa, fb := samples[a].failed, samples[b].failed; {
			case fa && !fb:
				return -1
			case fb && !fa:
				return 1
			}
			return 0
		})
		for _, unit := range append(order, resolveOnly...) {
			sample := samples[unit]
			resolves := slices.Contains(resolveOnly, unit)
			// A resolve-only unit's soft error names the unit and what could
			// not be done (op, a page or a resolve), since several kinds of
			// unit are only resolved (checkResolveUnits).
			fail := func(op string, err error) {
				if err == nil {
					return
				}
				if !resolves {
					hardErrs = append(hardErrs, err)
					return
				}
				persist, other := splitPersist(err)
				if persist != nil {
					hardErrs = append(hardErrs, persist)
				}
				if other != nil {
					softErrs = append(softErrs, fmt.Errorf("%s: %s: %w", unit, op, other))
				}
			}
			readAt := at
			if resolves {
				now, err := current(unit)
				if err != nil {
					softErrs = append(softErrs, err)
					continue
				}
				sample = now
				// Only this answer observes the job's failure. Time spent on
				// earlier units cannot count toward its escalation delay
				// (alerts-and-dashboard.md, "Paging invariant").
				if sample.failed {
					readAt = u.now(at)
				}
				if !sample.failed && sample.state != "inactive" && sample.state != "active" {
					// A retry in flight (activating): the failure is not over.
					continue
				}
			}
			// The firing's classification only ever adds near: the step's
			// start and the clock read at this unit's decision, under the
			// lock as the window is, count too (alerts-and-dashboard.md,
			// "Maintenance windows": a capital-safety unit failure is never
			// held).
			decided := func() bool {
				return near || sessionNear(at) || (resolves && sessionNear(readAt)) || sessionNear(clock())
			}
			// The page's sample time: none for a resolve-only unit, which is
			// asked under the lock (failedRun).
			pageSampledAt := sampledAt
			if resolves {
				pageSampledAt = time.Time{}
			}
			if !sample.failed && unit == gatewayGuardUnit && !guardLoaded(sample) {
				// The guard's incident ends only once its rules are known
				// loaded, whichever list names it; stopped, never loaded or a
				// missing SubState keeps it open, failing closed. A failure a
				// window held is not over either: once the window has closed
				// it pages as a failed run, never left silent (ADR 0019,
				// "Alerting"; docs/manual/server.md, "A failed unit";
				// alerts-and-dashboard.md, "Maintenance windows"). Every
				// firing after the window pages each open episode again, so a
				// channel that missed its page gets it; one that took it is
				// sent nothing (pageRun). A released run already seen recovered
				// is over and only said in the recovered line; any other
				// released run is recorded observed
				// before its held record is dropped, as the hook does, so a
				// page every channel missed stays an open episode; with no
				// channel at all the held records are kept. The guard rule
				// decides no new resolve, but an ended episode's close still
				// waiting on a channel is retried at every firing, as it is
				// anywhere (closeOver; a repeat within the firing re-sends
				// only to a channel whose resolve failed, as one that took
				// it is forgotten).
				var runs []string
				if (window == nil || window().IsZero()) && len(senders) > 0 {
					prefix := report.UnitFailedKeyPrefix(unit)
					// Released in hold order, then by key, so the run that
					// began the failure keys the episode (the first not
					// handled is recorded observed below) whatever order the
					// record is read in. A run systemd named no invocation
					// for is named by the time it was held, so a later such
					// failure never shares its key, unless it joins an episode
					// already open or begun earlier in this release, where it
					// joins uncounted and so never displaces the newest run
					// that episode records (failedRun).
					released := takeHeld(u.sent, prefix, time.Time{})
					slices.SortFunc(released, func(a, b held) int {
						if c := a.at.Compare(b.at); c != 0 {
							return c
						}
						return strings.Compare(a.alertKey, b.alertKey)
					})
					for _, h := range released {
						changed = true
						run := strings.TrimPrefix(h.alertKey, prefix)
						if run == unnamedRun && !episodeOpen(u, unit) && len(runs) == 0 {
							run = unnamedRun + "-" + h.at.UTC().Format("20060102T150405.000000000Z")
						}
						if suppressedRun(u, unit, run) && u.sent[handledKey(unit, run)].After(h.at) {
							// Seen recovered inside the window: over, as at
							// any close, unless an episode of the run still
							// owes its page. Only a healthy sample newer than
							// the hold covers it; a handled marker older than
							// the hold pages it, a repeated page rather than a
							// missed one (alerts-and-dashboard.md,
							// "Maintenance windows"; ADR 0019, "Alerting").
							if note != nil {
								note(recoveredLine(unit, h.until))
							}
							continue
						}
						if !episodeOpen(u, unit) && run != unnamedRun && !episodeOver(u, unit, run) {
							u.sent[channelKey("observed", report.UnitFailedKey(unit, run))] = at
						}
						if !slices.Contains(runs, run) {
							runs = append(runs, run)
						}
					}
					// The episodes already open come first, the runs released
					// after them in hold order, so the later run an episode
					// keeps is the newest held.
					var open []string
					for invocation := range unitRecords(u, unit) {
						if !episodeOver(u, unit, invocation) && !slices.Contains(runs, invocation) {
							open = append(open, invocation)
						}
					}
					slices.Sort(open)
					runs = append(open, runs...)
					// Released runs come from held records, not from this
					// firing's sample, so they are paged with no sample time
					// whichever list names the guard: an earlier release of the
					// episode must not drop a newer one as older than the
					// sample (ADR 0019, "Alerting": each incident once).
					for _, run := range runs {
						fail("page", failedRun(u, unit, run, journalctl, secrets, senders, setAside, at, time.Time{}, every, policy.classified(decided())))
					}
				}
				var over []string
				for invocation := range unitRecords(u, unit) {
					if episodeOver(u, unit, invocation) {
						over = append(over, invocation)
					}
				}
				fail("resolve", closeOver(u, unit, over, journalctl, secrets, senders, setAside, at, every, policy))
				if note != nil && episodeOpen(u, unit) {
					note(fmt.Sprintf("%s is %s (%s) and not active (exited): its incident is kept open", unit, sample.state, sample.subState))
				}
				continue
			}
			if sample.failed {
				if sample.invocation == "" {
					sample.invocation = unnamedRun
				}
				decided := decided()
				if hold := holdFor(unitFailure(unit), decided, window); !hold.IsZero() {
					holdAlert(u.sent, hold, readAt, report.UnitFailedKey(unit, sample.invocation))
					changed = true
					continue
				}
				// The window closed or the failure became capital-safety: every
				// held record of the unit is dropped and none is marked handled,
				// so the failure pages through its episode as any other. A
				// delayed hook for a held run may then page once more: a repeat,
				// never a lost page (ADR 0019, "Alerting": a duplicate is better
				// than a missed failure; alerts-and-dashboard.md, "Maintenance
				// windows").
				if len(takeHeld(u.sent, report.UnitFailedKeyPrefix(unit), time.Time{})) > 0 {
					changed = true
				}
				// The page is routed with the same decision as the hold, so a
				// failure decided near reaches every near channel in this
				// firing (alerts-and-dashboard.md, "Paging invariant").
				routed := policy.classified(decided)
				switch {
				case resolves && suppressedRun(u, unit, sample.invocation):
				default:
					fail("page", failedRun(u, unit, sample.invocation, journalctl, secrets, senders, setAside, readAt, pageSampledAt, every, routed))
				}
				continue
			}
			// Only a sample newer than a held failure says anything about it.
			cutoff := sampledAt
			if resolves {
				cutoff = time.Time{}
			}
			stillFailing := map[string]bool{}
			holds := heldOf(u.sent, report.UnitFailedKeyPrefix(unit))
			for _, h := range holds {
				if !cutoff.IsZero() && !h.at.Before(cutoff) {
					continue
				}
				// The hold covers only this run, and only when the run's own
				// record, as an opener or as a later run of an episode, is
				// older than the sample, whatever the hold's stamp, and so is
				// every other window's hold of it: a run recorded or held
				// again at or after the sample still needs its reminders or
				// its page (ADR 0019, "Alerting"; alerts-and-dashboard.md,
				// "Maintenance windows").
				run := strings.TrimPrefix(h.alertKey, report.UnitFailedKeyPrefix(unit))
				if !cutoff.IsZero() && !latestHeld(holds, h.alertKey, runRecordedAt(u, unit, run)).Before(cutoff) {
					stillFailing[h.alertKey] = true
					continue
				}
				markHandled(u, unit, at, run)
				changed = true
			}
			if window == nil || window().IsZero() {
				for _, h := range takeHeld(u.sent, report.UnitFailedKeyPrefix(unit), cutoff) {
					// Only a run marked handled above recovered: the hold of
					// a run the sample says nothing about is dropped without
					// the recovered line, and the run's open episode keeps
					// reminding (alerts-and-dashboard.md, "Maintenance
					// windows").
					if note != nil && !stillFailing[h.alertKey] {
						note(recoveredLine(unit, h.until))
					}
					changed = true
				}
			}
			records := unitRecords(u, unit)
			if len(records) == 0 {
				continue
			}
			routed := policy.classified(decided())
			for _, invocation := range orderRecoveries(u, unit, slices.Collect(maps.Keys(records))) {
				recorded := records[invocation]
				key := report.UnitFailedKey(unit, invocation)
				// The sample ends the episode only if it is newer than the
				// opener's record, its later run's record, and every hold of
				// either, from any window, read before any hold was dropped
				// above. A run held again at or after the sample is still
				// failed: its episode stays open and keeps paging, failing
				// closed (alerts-and-dashboard.md, "Maintenance windows").
				newest := latestHeld(holds, key, recorded)
				for k := range u.sent {
					if run, ok := strings.CutPrefix(k, "run:"); ok && strings.HasSuffix(run, channelKey("", key)) {
						newest = latestHeld(holds, report.UnitFailedKey(unit, strings.TrimSuffix(run, channelKey("", key))), newest)
					}
				}
				if !resolves && (!newest.Before(sampledAt) || !latestRun(u, key).Before(sampledAt)) {
					continue
				}
				handleRuns(u, unit, key, invocation, at)
				fail("resolve", resolveKey(u, unit, invocation, journalctl, secrets, senders, setAside, at, every, routed))
			}
		}
		if changed {
			hardErrs = append(hardErrs, u.record())
		}
		return nil
	})
	if locked := (lockError{}); errors.As(err, &locked) {
		// The lock could not be got within unitLockWait, or the record could
		// not be read under it: each trading unit
		// sampled failed is paged unrecorded, once however often units names
		// it, and nothing is held or resolved. A run systemd named no
		// invocation for is named by the time of the page, as the hook names
		// one, so two unnamed failures are never one incident. A resolve-only
		// unit waits for the next firing; the lock's hard error fails this one.
		paged := map[string]bool{}
		for _, unit := range units {
			sample := samples[unit]
			if !sample.failed || paged[unit] {
				continue
			}
			paged[unit] = true
			if sample.invocation == "" {
				sample.invocation = unnamedRun + "-" + at.UTC().Format("20060102T150405.000000000Z")
			}
			hardErrs = append(hardErrs, pageUnrecorded(unit, sample.invocation, journalctl, secrets, senders, at, clock(), every, policy, locked.note()))
		}
	}
	return errors.Join(softErrs...), errors.Join(append(hardErrs, err)...)
}

// maxHandledRuns bounds the record of resolved failed runs kept per unit.
const maxHandledRuns = 16

// handledKey is where a resolved failed run of unit is recorded.
func handledKey(unit, invocation string) string { return channelKey("handled", unit+"/"+invocation) }

// handledRun is whether the failed run of unit is among the newest
// maxHandledRuns resolved ones: such a run does not page or open an episode
// again, however old the sample that names it (ADR 0019, "Alerting": each
// incident once). The de-duplication is bounded, not permanent: a run evicted
// by maxHandledRuns newer ones would page again if its hook were redelivered.
//
// The bare placeholder unnamedRun names no one run, so it is never recorded
// or honoured as handled: a later failure systemd names no run for still
// pages (ADR 0019, "Alerting": a duplicate is better than a missed failure).
func handledRun(u *unitState, unit, invocation string) bool {
	return invocation != unnamedRun && !u.sent[handledKey(unit, invocation)].IsZero()
}

// suppressedRun is whether a failure of run of unit is not paged: it is
// handled and no recorded episode it belongs to, as opener or as a recorded
// run (failedRunKey), is still open or still owes its page. While such an
// episode is, the run's failure was never fully reported, so a failure naming
// it pages (pageRun gives it an episode of its own, or it joins the open one)
// rather than be taken for a stale redelivery: a repeated page, never one
// silently dropped (alerts-and-dashboard.md, "Maintenance windows").
func suppressedRun(u *unitState, unit, run string) bool {
	if !handledRun(u, unit, run) {
		return false
	}
	for invocation := range unitRecords(u, unit) {
		key := report.UnitFailedKey(unit, invocation)
		if invocation != run && u.sent[failedRunKey(run, key)].IsZero() {
			continue
		}
		if !episodeOver(u, unit, invocation) || owesPage(u, key) {
			return false
		}
	}
	return true
}

// handleRuns marks the opener of the episode keyed key and its latest
// later run handled; the runs in between are not recorded (failedRunKey),
// so they are not remembered (ADR 0019, "Alerting"). The caller must know
// the unit was seen well after every run of the episode, and saves the
// marks: with the recovery (resolveKey) in unitStep, directly in clearUnit.
func handleRuns(u *unitState, unit, key, episode string, at time.Time) {
	runs := []string{episode}
	for k := range u.sent {
		if run, ok := strings.CutPrefix(k, "run:"); ok && strings.HasSuffix(run, channelKey("", key)) {
			runs = append(runs, strings.TrimSuffix(run, channelKey("", key)))
		}
	}
	markHandled(u, unit, at, runs...)
}

// runRecordedAt is the latest time run of unit was recorded as a failure:
// as an episode's opener (unitRecords) or as a later failed run of any
// episode of the unit (failedRunKey). The zero time when neither holds. A
// healthy sample covers the run only if it is strictly newer than this, as
// a repeated page is better than a missed one (alerts-and-dashboard.md,
// "Maintenance windows").
func runRecordedAt(u *unitState, unit, run string) time.Time {
	latest := unitRecords(u, unit)[run]
	prefix := channelKey("run:"+run, report.UnitFailedKeyPrefix(unit))
	for k, at := range u.sent {
		if strings.HasPrefix(k, prefix) && at.After(latest) {
			latest = at
		}
	}
	return latest
}

// latestHeld is the later of since and the newest stamp among holds of
// alertKey, whichever window held it: a healthy sample covers a held run only
// if it is newer than every hold of it (alerts-and-dashboard.md,
// "Maintenance windows").
func latestHeld(holds []held, alertKey string, since time.Time) time.Time {
	for _, h := range holds {
		if h.alertKey == alertKey && h.at.After(since) {
			since = h.at
		}
	}
	return since
}

// markHandled keeps the newest maxHandledRuns of unit, breaking ties
// toward the greater invocation ID (ADR 0019, "Alerting": each incident
// once, within that bound). The unnamed placeholder identifies no run.
func markHandled(u *unitState, unit string, at time.Time, runs ...string) {
	for _, invocation := range runs {
		if invocation != unnamedRun {
			u.sent[handledKey(unit, invocation)] = at
		}
	}
	prefix := channelKey("handled", unit+"/")
	var mine []string
	for k := range u.sent {
		if strings.HasPrefix(k, prefix) {
			mine = append(mine, k)
		}
	}
	if len(mine) <= maxHandledRuns {
		return
	}
	sort.Slice(mine, func(i, j int) bool {
		if a, b := u.sent[mine[i]], u.sent[mine[j]]; !a.Equal(b) {
			return a.After(b)
		}
		return mine[i] > mine[j]
	})
	for _, k := range mine[maxHandledRuns:] {
		delete(u.sent, k)
	}
}

// persistError marks a failure to save the unit-failure record, which is
// never soft: delivery state must be durable (ADR 0019, "Alerting"; unitStep).
type persistError struct{ error }

func (e persistError) Unwrap() error { return e.error }

// splitPersist separates the persistence failures of err (a joined tree),
// which stay hard, from its other, delivery, failures, which are soft for the
// data job (ADR 0019, "Alerting": delivery state must be durable).
func splitPersist(err error) (persist, other error) {
	var ps, others []error
	var walk func(error)
	walk = func(e error) {
		if j, ok := e.(interface{ Unwrap() []error }); ok {
			for _, c := range j.Unwrap() {
				walk(c)
			}
			return
		}
		var pe persistError
		if errors.As(e, &pe) {
			ps = append(ps, e)
		} else {
			others = append(others, e)
		}
	}
	walk(err)
	return errors.Join(ps...), errors.Join(others...)
}

// unitRecords are the failed runs of unit that some channel took, each with
// the latest time a channel took it.
func unitRecords(u *unitState, unit string) map[string]time.Time {
	prefix := report.UnitFailedKeyPrefix(unit)
	runs := map[string]time.Time{}
	// Observation survives even if every channel failed or was held. Use its
	// actual time, never the future window end (alerts-and-dashboard.md,
	// "Paging invariant").
	for k, at := range u.sent {
		if ch, key, ok := strings.Cut(k, "|"); ok && ch == "observed" && strings.HasPrefix(key, prefix) {
			runs[strings.TrimPrefix(key, prefix)] = at
		}
	}
	for k, took := range u.seen {
		_, key, ok := strings.Cut(k, "|")
		if !took || !ok || !strings.HasPrefix(key, prefix) {
			continue
		}
		invocation := strings.TrimPrefix(key, prefix)
		if at := u.sent[k]; at.After(runs[invocation]) {
			runs[invocation] = at
		} else if _, known := runs[invocation]; !known {
			runs[invocation] = at
		}
	}
	return runs
}

// allTook reports whether every delivery channel has taken the alert.
func allTook(senders []sender, key string, seen map[string]bool) bool {
	for _, s := range senders {
		if _, echo := s.(echoOnly); !echo && !seen[channelKey(s.name(), key)] {
			return false
		}
	}
	return true
}

// clearUnit retries owed pages and resolves every failed run of unit but
// current (the reporter's own run, which is not failed while it runs), under
// the record's lock. It waits for the lock no longer than the pages do
// (unitLockWait), so a stalled holder never keeps the firing running. A lock
// not got within that wait, one that cannot be opened, an unreadable record,
// or any other error, is returned and fails the firing (fail closed): a
// firing that succeeded without recording its recovery would leave the
// failure's episode open, so the unit's next failure would be taken for the
// same episode and not paged. The failed firing is paged by its own failure
// hook, and a later firing that gets the lock resolves (ADR 0019, "Alerting":
// a duplicate is better than a missed failure). The firing's clock checks
// receipt expiry under the lock (alerts-and-dashboard.md, "Paging invariant").
func clearUnit(path, unit, current, journalctl string, secrets []string, senders []sender, setAside []channelFault, at time.Time, clock func() time.Time, every time.Duration, policy *pagingPolicy) error {
	err := withUnitStateClock(path, at, unitLockWait, clock, func(u *unitState) error {
		var failures []error
		// The unit's own held failures are seen well: handled, not forgotten, so
		// a delayed hook for one of those runs is silent.
		if taken := takeHeld(u.sent, report.UnitFailedKeyPrefix(unit), time.Time{}); len(taken) > 0 {
			for _, h := range taken {
				handleRuns(u, unit, h.alertKey, strings.TrimPrefix(h.alertKey, report.UnitFailedKeyPrefix(unit)), at)
			}
			failures = append(failures, u.record())
		}
		runs := slices.Collect(maps.Keys(unitRecords(u, unit)))
		for _, invocation := range orderRecoveries(u, unit, runs) {
			if invocation == current {
				continue
			}
			key := report.UnitFailedKey(unit, invocation)
			// Save the handled runs with the recovery marker, while the
			// episode still names its latest run (ADR 0019, "Alerting").
			if owesPage(u, key) && !handledRun(u, unit, invocation) {
				handleRuns(u, unit, key, invocation, at)
			}
			if err := resolveKey(u, unit, invocation, journalctl, secrets, senders, setAside, at, every, policy); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	})
	return err
}

// owesPage requires a recorded send for an observed episode. A key with no
// send time, issue ownership or a reminder ordinal alone cannot prove
// delivery, so it keeps the page owed: a repeated page is better than a
// missed one (ADR 0019, "Alerting").
func owesPage(u *unitState, key string) bool {
	return !u.sent[channelKey("observed", key)].IsZero() && !unitPageDelivered(u.seen, u.sent, key)
}

// unitPageDelivered counts only a recorded send, never a reminder or a
// retained incident (alerts-and-dashboard.md, "Paging invariant").
func unitPageDelivered(seen map[string]bool, sent map[string]time.Time, key string) bool {
	for _, kind := range channelKinds {
		ck := channelKey(kind.sender.name(), key)
		if seen[ck] && !sent[ck].IsZero() {
			return true
		}
	}
	return false
}

// resolveKey marks an episode over and sends any owed page before closing
// its incidents (ADR 0019, "Alerting"). A channel set aside or unable to
// close keeps its record and reminder count for retry. Restore the marker
// after resolveAndForget drops the episode bookkeeping so a distinct failure
// starts a new episode even while a close is pending.
func resolveKey(u *unitState, unit, invocation, journalctl string, secrets []string, senders []sender, setAside []channelFault, at time.Time, every time.Duration, policy *pagingPolicy) error {
	key := report.UnitFailedKey(unit, invocation)
	// Save the recovery before closing any incident, every time: a marker
	// already in memory or on disk is not proof it is durable (a save that
	// failed, or a renamed file whose directory flush failed), so only a
	// save that succeeds here lets the close go ahead. If the save after
	// the close fails, the next failure must still page afresh and the
	// old close can be retried (ADR 0019, "Alerting"). On a failed
	// first save, leave the close pending and still make the final save:
	// a transient fault must not lose the recovery or its error.
	u.repeats[recoveredKey(key)] = 1
	owed := owesPage(u, key)
	saveErr := u.record()
	var pageErr error
	if owed {
		// Every delivery save must include the marker. A failed marker
		// save prevents the close but never the page (ADR 0019, "Alerting").
		observed := u.sent[channelKey("observed", key)]
		pageErr = pageAlert(u, unit, invocation, journalctl, secrets, senders, at, every, policy, func(reason string, notified time.Time) report.Alert {
			return report.UnitFailedRecoveredAlert(hostName(), unit, invocation, reason, observed, notified)
		})
	}
	// A failed save of this resolution, its marker or its own page's
	// delivery, leaves the close pending: an in-memory stamp after a failed
	// delivery save cannot authorize a close. A save that failed earlier
	// under the lock, for another step, does not (ADR 0019, "Alerting").
	var pageSave persistError
	unsaved := saveErr != nil || errors.As(pageErr, &pageSave)
	owed = owesPage(u, key)
	if owed && pageErr == nil {
		pageErr = fmt.Errorf("reporter: no channel took the recovery page for %s", unit)
	}
	if unsaved || owed {
		return errors.Join(saveErr, pageErr, u.record())
	}
	counts := reminderCounts(u, key)
	resolveErr := resolveAndForget(key, senders, setAside, u.seen, u.sent, u.repeats, u.now(at))
	for k, n := range counts {
		if u.seen[strings.TrimPrefix(k, "reminded:")] {
			u.repeats[k] = n
		}
	}
	if deliveredAnywhere(u.seen, key) {
		// A pending close keeps ownership only. The delivery times leave
		// with their observation (alerts-and-dashboard.md, "Paging invariant").
		for _, kind := range channelKinds {
			delete(u.sent, channelKey(kind.sender.name(), key))
		}
		u.repeats[recoveredKey(key)] = 1
	}
	return errors.Join(pageErr, resolveErr, u.record())
}
