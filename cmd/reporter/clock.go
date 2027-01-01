package main

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/procgroup"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The clock check's bounds. The check (deploy/libexec/clock-check.sh) asks
// timedatectl, then tries three references, each request bounded at 10
// seconds by the script, so its own worst case is about 30 seconds;
// clockCheckTimeout leaves room above that. At the timeout the check's whole
// process group is killed, and clockCheckWaitDelay bounds the wait for any
// child that left the group yet still holds the output, so one check takes at
// most 45 seconds. It runs only after every incident alert of the firing has
// been sent, so it never holds one back (ADR 0019, "Alerting"). This bounds
// the check alone, not the run: the Gateway check, the clock alert or its
// resolve and the daily summary come after it, each bounded on its own, and
// the phone requests before it are bounded per request (channelDown), not in
// total. So a firing can still pass the unit's 4-minute TimeoutStartSec
// (deploy/systemd/ti-reporter@.service); systemd then stops it, and the next
// firing makes the period's check again. Tests shorten the bounds.
var (
	clockCheckTimeout   = 40 * time.Second
	clockCheckWaitDelay = 5 * time.Second
)

// clockCheckFresh is how long one check of the host's clock stands for every
// reporter on the host: half the timer's 5-minute period
// (deploy/systemd/ti-reporter@.timer), so the instances that fire in the same
// period share one check, and each period makes a new one.
const clockCheckFresh = 150 * time.Second

// clockPagesAfter is the threshold with a usable, saved count: two failures
// one timer period apart, so within 10 minutes of the clock going wrong.
// One passing check clears the failure (docs/manual/alerts-and-dashboard.md).
const clockPagesAfter = 2

// maxClockOutput is the most of the check's output kept for an alert.
const maxClockOutput = 1000

// runClockCheck runs the clock-check command (deploy/libexec/clock-check.sh:
// exit 0 is a good clock, anything else is not) and returns what it said. A
// command that is missing, not executable, silent or stopped at the timeout is
// a failed check that says which: an unchecked clock is not a checked one.
func runClockCheck(command string, now time.Time) report.ClockCheck {
	ctx, cancel := context.WithTimeout(context.Background(), clockCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command)
	// Its own process group, killed whole at the timeout, so a child such as
	// curl cannot keep it running.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return procgroup.Kill(cmd.Process.Pid) }
	cmd.WaitDelay = clockCheckWaitDelay
	out, err := cmd.CombinedOutput()
	said := strings.TrimSpace(string(out))
	if len(said) > maxClockOutput {
		said = said[:maxClockOutput]
	}
	c := report.ClockCheck{At: now, Passed: err == nil, Output: said}
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		c.Output = fmt.Sprintf("the check timed out after %s", clockCheckTimeout)
		if said != "" {
			c.Output += "; it had said: " + said
		}
	case errors.Is(err, fs.ErrNotExist) && !errors.As(err, &exit) && !exists(command):
		c.Output = "the check could not be run: " + command + " is missing"
	case errors.Is(err, fs.ErrPermission):
		c.Output = "the check could not be run: " + command + " is not executable by this user"
	case errors.As(err, &exit) && said == "":
		c.Output = fmt.Sprintf("the check failed and said nothing (exit status %d)", exit.ExitCode())
	case said == "":
		c.Output = "the check could not be run: " + err.Error()
	}
	return c
}

// hostClock is the host-level clock state, shared by every reporter instance
// on the host: the channels that took the clock alert, the last check, and how
// many checks in a row have failed. Resolving, as in the Gateway's record,
// says that the delivery records beside a failed check are an earlier
// incident's whose close is still pending, not this one's.
type hostClock struct {
	delivered
	Last      *report.ClockCheck `json:"last,omitempty"`
	Failures  int                `json:"consecutive_failures"`
	Resolving bool               `json:"resolving,omitempty"`
}

// errClockFailures is a refused consecutive failure count (refusedCount).
var errClockFailures = errors.New("consecutive failure count out of range")

// loadHostClock reads the host's clock record. A refused count is reported
// with errCountOutOfRange or errClockFailures along with the record as read,
// which the check still uses (countsRefused).
func loadHostClock(path string) (hostClock, error) {
	var h hostClock
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err == nil {
		err = countMembersValid(raw, "consecutive_failures")
	}
	if err == nil {
		err = json.Unmarshal(raw, &h)
	}
	if err == nil && refusedCount(h.Failures) {
		err = errClockFailures
	}
	if err == nil || errors.Is(err, errClockFailures) {
		if _, refused := splitRepeats(h.Repeats); len(refused) > 0 {
			err = errors.Join(err, errCountOutOfRange)
		}
	}
	if err != nil {
		return h, fmt.Errorf("reporter: the host clock state %s is unreadable and is not reset, since a reset forgets a page already sent: %w", path, err)
	}
	return h, nil
}

// clockStep checks the host's clock, under an exclusive lock on the shared
// clock state so that the host's reporters page and clear once between them.
// An instance that finds the lock held skips the check, since another is
// making it now, and reports the last one recorded. A check lying within
// clockCheckFresh of now, before or after it (a sibling's clock reading a
// moment later), is this period's and is reused rather than made again or
// counted again. A check dated further ahead than that means the clock went
// back, which is itself a failed check: it is counted, a new check is made
// for the evidence, and the two are one failure. A failure pages once
// clockPagesAfter checks in a row have failed, or at once if their count
// cannot be used or saved; an incident already delivered on any channel,
// and no longer pending its earlier close, is finished on the others at the
// next firing without waiting for the count. A lock that cannot be taken
// for any reason but a sibling holding it never withholds a page: the step
// runs unlocked, checks and sends any page due, marked unsaved, but saves
// nothing and closes nothing, and returns the lock's fault (ADR 0019,
// "Alerting"). While the earlier incident's close is pending, the page
// that comes due forgets the earlier records, so none suppresses it; a
// channel that can close and is set aside keeps its record. A working
// tracker's earlier close is kept only if the new page reaches it: the page
// says the earlier issue's state is unknown, to be checked and not closed,
// and a failed send returns errEarlierCloseLost rather than claiming the
// close. A passing check resolves the incident on each working channel
// that took it and can close it, and forgets it for every channel, so the
// next failure pages anew; the one exception is such a channel set aside
// this run or whose resolve failed, whose record is kept until a run in
// which it works (resolveAndForget). The resolve comes only after a save
// that holds the forget of the phone records, and a failed save closes
// nothing (alerts-and-dashboard.md, "How an issue closes"). It returns the
// check the summary shows, if any.
func clockStep(path, command, host string, senders []sender, setAside []channelFault, clock func() time.Time, every time.Duration) (_ *report.ClockCheck, retErr error) {
	// A lock that cannot be taken never withholds the check or its page: the
	// step goes on unlocked, a sibling may then page too, every page says the
	// state may not be saved, nothing is saved or closed, and the fault is
	// returned (ADR 0019, "Alerting": a page is never withheld, and a
	// repeated page is the safe side of that).
	var lockErr error
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		lockErr = fmt.Errorf("reporter: the host clock state's lock: %w", err)
	} else {
		defer func() { _ = lock.Close() }()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) {
				h, err := loadHostClock(path)
				return h.Last, err
			}
			lockErr = fmt.Errorf("reporter: the host clock state's lock: %w", err)
		}
	}
	defer func() { retErr = errors.Join(retErr, lockErr) }()
	h, loadErr := loadHostClock(path)
	if loadErr != nil && !countsRefused(loadErr) {
		return nil, loadErr
	}
	// A refused count is set aside, kept in every save and never used: the
	// check still runs and pages, and the firing fails afterwards. With a
	// refused failure count a failed check pages at once, and its page says
	// the run of failures is not known rather than state one; a refused
	// count under the issue tracker sets it aside (trackerAside) (ADR 0019,
	// "Alerting": a page is never withheld; alerts-and-dashboard.md, "The
	// delivery rules").
	defer func() { retErr = errors.Join(retErr, loadErr) }()
	repeatsRead, refused := splitRepeats(h.Repeats)
	senders, setAside, asideErr := trackerAside(refused, senders, setAside)
	defer func() { retErr = errors.Join(retErr, asideErr) }()
	storedFailures := h.Failures
	failuresRefused := refusedCount(h.Failures)
	if failuresRefused {
		h.Failures = 0
	}
	// The time is taken now, under the lock, not carried from the start of
	// the firing: the alerts delivered before this step can take seconds, and
	// a sibling may have recorded its check meanwhile.
	now := clock()
	seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
	for _, k := range h.Keys {
		seen[k] = true
	}
	for k, at := range h.Sent {
		sent[k] = at
	}
	for k, n := range repeatsRead {
		repeats[k] = n
	}
	// stateNote is set by the first failed save; every page after it says
	// the state could not be saved (deliverNoted). A failed save never stops,
	// skips or postpones a due page: the step goes on and returns the joined
	// error (ADR 0019, "Alerting": a page is never withheld, and a state that
	// cannot be saved is said).
	stateNote := ""
	if lockErr != nil {
		stateNote = clockUnlocked
	}
	record := func() error {
		// Without the lock the step writes no shared state: a sibling
		// holding it may be saving a newer check, which this would
		// overwrite. The unsaved count makes a failure page at once.
		if lockErr != nil {
			return errClockUnlocked
		}
		d := deliveredOf(seen, sent, keepRefused(repeats, refused), nil)
		failures := h.Failures
		if refusedCount(storedFailures) {
			failures = storedFailures
		}
		raw, err := json.Marshal(hostClock{delivered: d, Last: h.Last, Failures: failures, Resolving: h.Resolving})
		if err == nil {
			err = writeAtomic(path, raw)
		}
		if err != nil && stateNote == "" {
			stateNote = stateNotWritten
		}
		return err
	}
	var saveErr error
	// A receipt past its emergency goes whatever the channels now configured,
	// and with it the bookkeeping of a cleared alert it was the last record
	// of; the drop is saved even when no check is made this period.
	if pruneReceipts(seen, sent, repeats, now) {
		saveErr = record()
	}
	key := report.ClockDriftKey(host)
	// forgotten says the phone records of a recovered alert were forgotten
	// before the check save, and checkErr is that save's error: the close
	// waits on that save alone, not on any earlier one (alerts-and-dashboard.md,
	// "How an issue closes").
	forgotten := false
	var checkErr error
	age := time.Duration(0)
	if h.Last != nil {
		age = now.Sub(h.Last.At)
	}
	if h.Last == nil || age >= clockCheckFresh || age <= -clockCheckFresh {
		c := runClockCheck(command, now)
		switch {
		case h.Last != nil && age <= -clockCheckFresh:
			// The clock went back: that is itself the fault, a failed check
			// counted in its own right whatever the new check says.
			c = steppedBack(c, -age)
			h.Failures = nextCount(h.Failures)
		case c.Passed:
			h.Failures = 0
		default:
			h.Failures = nextCount(h.Failures)
		}
		// A saved pass beside a delivery is a pending close. A failure after
		// it keeps the close pending (Resolving) rather than dropping it: a
		// pass before any page is due still closes the earlier incident, and
		// its records are forgotten only just before a new page goes, as the
		// Gateway's are (alerts-and-dashboard.md, "How an issue closes").
		pending := h.Resolving || (h.Last != nil && h.Last.Passed && deliveredAnywhere(seen, key))
		h.Resolving = !c.Passed && pending && deliveredAnywhere(seen, key)
		h.Last = &c
		// A passing check of a delivered alert rides in one write with the
		// forget of its phone records, so no save creates a passing check
		// beside a phone record of the alert.
		if c.Passed && deliveredAnywhere(seen, key) {
			forgetBeforeClose(key, senders, seen, sent, repeats)
			forgotten = true
		}
		checkErr = record()
		saveErr = errors.Join(saveErr, checkErr)
	}
	switch {
	case h.Last.Passed && deliveredAnywhere(seen, key):
		// Without the lock nothing is closed: the close waits on a saved
		// forget, which only the lock's holder makes.
		if lockErr != nil {
			return h.Last, saveErr
		}
		if forgotten {
			if checkErr != nil {
				return h.Last, saveErr
			}
			return h.Last, errors.Join(saveErr, closeAfterForget(key, senders, setAside, seen, sent, repeats, now, nil, record))
		}
		return h.Last, errors.Join(saveErr, closeDurably(key, senders, setAside, seen, sent, repeats, now, nil, record))
	case !h.Last.Passed && (checkErr != nil || failuresRefused || h.Failures >= clockPagesAfter || (deliveredAnywhere(seen, key) && !h.Resolving)):
		// A lost first failure could leave every check one short of a page,
		// so a failure whose save fails pages now and says why; and an
		// incident already delivered on any channel is due on every other,
		// so a firing after a partial delivery finishes it rather than wait
		// for the count (ADR 0019, "Alerting": a failed save never withholds
		// a page).
		// No paging policy: a clock fault is capital-safety, which the policy
		// sends to every channel at once (alerts-and-dashboard.md, "Paging
		// invariant"). A count of zero says the run is not known.
		failures := h.Failures
		early := !failuresRefused && h.Failures < clockPagesAfter
		if failuresRefused || early {
			failures = 0
		}
		var outstanding []string
		if h.Resolving {
			// The new page is due while the earlier incident's close is
			// pending: its records are forgotten now, just before the page,
			// so none suppresses it. A channel set aside that can close
			// keeps its record, the open issue now standing for this
			// incident, and closes it when the clock next passes (the
			// Gateway's rule; alerts-and-dashboard.md, "How an issue
			// closes"). A working channel that can close keeps its close
			// only through the new page's delivery, so the page says the
			// earlier issue's state is unknown.
			keep := awaitingResolve(setAside)
			for _, s := range senders {
				if ch := s.name(); canResolve(ch) && seen[channelKey(ch, key)] {
					outstanding = append(outstanding, ch)
				}
			}
			for channel := range keep {
				delete(sent, channelKey(channel, key))
			}
			forgetAlert(key, keep, seen, sent, repeats)
			h.Resolving = false
		}
		page := report.ClockDriftAlert(host, *h.Last, failures)
		if early {
			page.Body = clockPagedEarly + page.Body
		}
		if len(outstanding) > 0 {
			page.Body = earlierCloseNotKept + page.Body
		}
		deliverErr := deliverNoted(senders, page, seen, sent, repeats, now, every, record, nil, func() string { return stateNote })
		// A failed send is never recorded as delivered, so the next firing
		// sends the new page again, and the earlier close it would have kept
		// is returned as unknown, never claimed (ADR 0019, "Alerting").
		for _, ch := range outstanding {
			if !seen[channelKey(ch, key)] {
				deliverErr = errors.Join(deliverErr, errEarlierCloseLost)
				break
			}
		}
		return h.Last, errors.Join(saveErr, deliverErr)
	}
	return h.Last, saveErr
}

// clockPagedEarly opens a clock page sent at a failure whose save failed,
// before the run reached clockPagesAfter: a failed save never withholds a
// page (ADR 0019, "Alerting"; clockStep).
const clockPagedEarly = "The run of failures could not be saved, so the reporter is paging immediately. "

// clockPhoneNotes returns, for a clock page, each note clockStep opened its
// body with (earlierCloseNotKept, clockPagedEarly), after a space, so that
// Pushover, which sends no body, carries them in what to do, which it never
// cuts: every channel gets the warning and no page waits for it (ADR 0019,
// "Alerting"; alerts-and-dashboard.md, "Pushover details"). Only the body's
// opening is read, in the order clockStep writes it, so the check's output
// quoted later in the body never adds a note. The notes name no account, so
// they need no masking.
func clockPhoneNotes(a report.Alert) string {
	if a.Kind != report.KindClockDrift {
		return ""
	}
	out, rest := "", a.Body
	for _, note := range []string{earlierCloseNotKept, clockPagedEarly} {
		if after, ok := strings.CutPrefix(rest, note); ok {
			out += " " + strings.TrimSpace(note)
			rest = after
		}
	}
	return out
}

// errClockUnlocked is the save refused to a step that could not take the
// host clock state's lock (clockStep).
var errClockUnlocked = errors.New("reporter: the host clock state is not saved without its lock")

// earlierCloseNotKept opens a clock page sent while the earlier incident's
// GitHub close was still pending: the reporter forgets that issue's record so
// it cannot suppress this page, and keeps it only if this page reaches GitHub
// (clockStep). It gives no close by hand: a hand-closed issue would absorb
// the tracker's retried send of this page (alerts-and-dashboard.md, "How an
// issue closes").
const earlierCloseNotKept = "An earlier GitHub issue for this alert may still be open, and its state is unknown: check it on GitHub, but do not close it. "

// errEarlierCloseLost is returned when the tracker's send of a clock page
// that forgot an earlier pending close failed, so that close is not claimed
// (ADR 0019, "Alerting"; clockStep).
var errEarlierCloseLost = errors.New("reporter: the tracker's send of the clock page failed while the earlier clock issue's close was pending, so that issue's state is unknown: check it on GitHub, but do not close it")

// clockUnlocked is the note on a clock page sent without the host clock
// state's lock (clockStep).
const clockUnlocked = "The reporter could not take the host clock state's lock, so its record is not saved and another reporter on this server may send this alert too. Check the reporter's output and the state folder's permissions."

// countsRefused reports a host record whose only fault is a refused count
// (refusedCount), which fails the firing but holds back no page.
func countsRefused(err error) bool {
	return errors.Is(err, errCountOutOfRange) || errors.Is(err, errClockFailures)
}

// steppedBack is the failed check for a clock found set back by about the
// given duration: the new check's evidence under the words for the step. A
// passing new check says nothing about the skew, since the clock now agrees
// with the reference only after the step.
func steppedBack(c report.ClockCheck, by time.Duration) report.ClockCheck {
	said := fmt.Sprintf("the clock stepped back by about %s: the last check was recorded that far ahead of now.", by.Round(time.Minute))
	if !c.Passed {
		said += " The check also fails now: " + c.Output
	}
	return report.ClockCheck{At: c.At, Passed: false, Output: said}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// resolver is a channel that can close an incident it opened: an alert's
// GitHub issue (issuesSender).
// ntfy posts are messages, with nothing to close, and a Pushover emergency is
// cancelled by its receipt (receipter).
type resolver interface {
	resolve(key string) error
}

// canResolve reports whether the channel named is of a kind that can close
// what it opened (resolver). It is asked by name because a channel set aside
// has no sender; the answer is still the sender type's (channelKinds).
func canResolve(channel string) bool {
	kind, ok := channelKindOf(channel)
	if !ok {
		return false
	}
	_, ok = kind.sender.(resolver)
	return ok
}

// awaitingResolve names the channels set aside that can close what they
// opened: each keeps its record of a recovered alert, in the state file, so
// that its resolve is sent in the first run in which it works.
func awaitingResolve(setAside []channelFault) map[string]bool {
	keep := map[string]bool{}
	for _, f := range setAside {
		if canResolve(f.channel) {
			keep[f.channel] = true
		}
	}
	return keep
}

// resolveAndForget ends the incident keyed key: it is closed on every working
// channel that took it and can close it, and each channel's record of it is
// cleared on its own (ADR 0019, "Alerting"). A working channel, or one no
// longer configured, forgets the incident at once, so a new fault pages it
// again. Two kinds of record are kept, and hold no other channel back: that
// of a channel set aside that can close the incident (awaitingResolve), and
// that of a channel whose resolve failed, to retry. The caller saves the
// state, and calls this only for an alert that is over.
func resolveAndForget(key string, senders []sender, setAside []channelFault, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, now time.Time) error {
	failed, err := resolveAll(senders, key, seen, now)
	keep := awaitingResolve(setAside)
	for _, name := range failed {
		keep[name] = true
	}
	forgetAlert(key, keep, seen, sent, repeats)
	return err
}

// forgetBeforeClose readies a close of the alert keyed key for a save made
// before it: every record of it is forgotten except those of the channels
// that can close it (resolver), whose close is still to come, and the
// cancels of its receipts are queued (queueReceiptCancellations), so a save
// that follows holds them and a power cut after the close cannot bring a
// phone record back beside it (alerts-and-dashboard.md, "How an issue
// closes").
func forgetBeforeClose(key string, senders []sender, seen map[string]bool, sent map[string]time.Time, repeats map[string]int) {
	keep := map[string]bool{}
	for k := range seen {
		ch, alert, _ := strings.Cut(k, "|")
		if alert == key && canResolve(ch) {
			keep[ch] = true
		}
	}
	for _, s := range senders {
		if _, ok := s.(resolver); ok {
			keep[s.name()] = true
		}
	}
	forgetAlert(key, keep, seen, sent, repeats)
	queueReceiptCancellations(seen, key, false)
}

// closeDurably closes the alert keyed key only after a save that holds its
// forget (forgetBeforeClose); a failed save closes nothing, so the incident
// stays open for a later firing. The close then keeps resolveAndForget's
// records and is saved (alerts-and-dashboard.md, "How an issue closes").
// Settle, if set, runs just before each of the two saves.
func closeDurably(key string, senders []sender, setAside []channelFault, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, now time.Time, settle func(), record func() error) error {
	forgetBeforeClose(key, senders, seen, sent, repeats)
	if settle != nil {
		settle()
	}
	if err := record(); err != nil {
		return err
	}
	return closeAfterForget(key, senders, setAside, seen, sent, repeats, now, settle, record)
}

// closeAfterForget is the close of an alert whose forget a save already holds
// (closeDurably): resolveAndForget, settle if set, then the save.
func closeAfterForget(key string, senders []sender, setAside []channelFault, seen map[string]bool, sent map[string]time.Time, repeats map[string]int, now time.Time, settle func(), record func() error) error {
	resolveErr := resolveAndForget(key, senders, setAside, seen, sent, repeats, now)
	if settle != nil {
		settle()
	}
	return errors.Join(resolveErr, record())
}

// resolveAll closes the incident keyed key on every channel that took it and
// can close it. It returns the names of the channels whose resolve failed and
// the joined error; the caller keeps only those channels' records so the next
// firing tries again.
func resolveAll(senders []sender, key string, seen map[string]bool, now time.Time) ([]string, error) {
	var failures []error
	var names []string
	for _, s := range senders {
		r, ok := s.(resolver)
		if !ok || !seen[channelKey(s.name(), key)] {
			continue
		}
		if err := r.resolve(key); err != nil {
			names = append(names, s.name())
			failures = append(failures, fmt.Errorf("%s: resolve %s: %w", s.name(), key, err))
		}
	}
	cancelled, err := cancelReceipts(senders, key, seen, now)
	return append(names, cancelled...), errors.Join(append(failures, err)...)
}

// osHostname looks up this machine's name for hostName; tests replace it so
// a page's host does not depend on the machine the suite runs on.
var osHostname = os.Hostname

// hostName names this server in the clock alert; the clock is the host's.
func hostName() string {
	h, err := osHostname()
	if err != nil || h == "" {
		return "this server"
	}
	return h
}

// forgetAlert removes every channel's record of the alert keyed key, except
// for the channels named in keep, so the incident is told afresh to the rest
// the next time it arises.
func forgetAlert(key string, keep, seen map[string]bool, sent map[string]time.Time, repeats map[string]int) {
	suffix := channelKey("", key)
	drop := func(k string) bool {
		ch, _, _ := strings.Cut(k, "|")
		// A receipt is dropped only by its cancel, or when its emergency is
		// over (pruneReceipts): a channel set aside while the incident
		// recovers still has the emergency to cancel when it returns.
		if receipt, pending := strings.CutPrefix(ch, "cancel:"); pending && seen[channelKey(receipt, key)] {
			return false
		}
		return strings.HasSuffix(k, suffix) && !keep[ch] && !strings.HasPrefix(ch, "receipt:")
	}
	for k := range seen {
		if drop(k) {
			delete(seen, k)
		}
	}
	for k := range sent {
		if drop(k) {
			delete(sent, k)
		}
	}
	for k := range repeats {
		if drop(k) {
			delete(repeats, k)
		}
	}
}

// The clock gate at the heartbeat ping. A ping says the firing finished well
// (ADR 0019, "Alerting": the outside heartbeat), and a firing on a wrong or
// unchecked clock has not: the clock drifting behind IBKR's withholds every
// sell (ADR 0019, the 2026-10-17 amendment, readings 1 and 10; ADR 0026,
// point 6; docs/manual/server.md, "The clock";
// docs/manual/alerts-and-dashboard.md, "The clock at the ping"). So the ping
// waits on the host clock record, read under the same lock clockStep takes,
// and goes only when the record is one the reporter writes and holds a fresh
// passing check with no failure counted.
//
// clockLockWait bounds how late the lock can still be taken: one routine
// holder's worst case, a check of at most 45 seconds (clockCheckTimeout plus
// clockCheckWaitDelay) and one durable write. It bounds acceptance, not the
// firing's wall time, which stays the unit's TimeoutStartSec. Tests shorten
// it.
var clockLockWait = 50 * time.Second

// clockLockBusy runs after each busy attempt at the lock. It does nothing in
// production; tests replace it to act only once the gate was seen waiting.
var clockLockBusy = func() {}

// clockLockAttempt runs just before each attempt at the lock. It does nothing
// in production; tests replace it to let the budget pass between the check
// before an attempt and a successful one.
var clockLockAttempt = func() {}

// clockLockPoll is the step between attempts at a busy lock.
const clockLockPoll = 50 * time.Millisecond

// maxHostClock is the most of the host clock record the gate reads.
const maxHostClock = 64 << 10

// hostClockPath is the host clock state: -clock-state, or host-clock.json
// beside the reporter's own state.
func hostClockPath(clockState, statePath string) string {
	if clockState != "" {
		return clockState
	}
	return filepath.Join(filepath.Dir(statePath), "host-clock.json")
}

// clockRecordAtPing is the gate's strict view of the host clock record: the
// members the deployed writer emits (hostClock), each required where the
// writer always writes it, and the delivery members accepted by name but not
// interpreted.
type clockRecordAtPing struct {
	Last *struct {
		At     *time.Time `json:"At"`
		Passed *bool      `json:"Passed"`
		Output *string    `json:"Output"`
	} `json:"last"`
	Failures  *int           `json:"consecutive_failures"`
	Keys      jsontext.Value `json:"keys"`
	Sent      jsontext.Value `json:"sent"`
	Repeats   jsontext.Value `json:"repeats"`
	Baselines jsontext.Value `json:"baselines"`
	Resolving jsontext.Value `json:"resolving"`
}

// clockAtPing judges the host clock record for the heartbeat ping. It returns
// "" for a record that lets the ping go, or one fixed reason why not, never
// built from the record, the path or the check's output, since the reason is
// logged (alerts-and-dashboard.md, "The clock at the ping"). It never writes the
// record, and the lock is released before it returns, so before any request.
func clockAtPing(command, path string, clock func() time.Time) string {
	if command == "" {
		return "no clock check is configured"
	}
	// The budget is on the monotonic clock, never the injected one, and
	// starts before the open, so a slow open spends it too.
	deadline := time.Now().Add(clockLockWait)
	busy := "the host clock lock stayed busy past " + clockLockWait.String()
	const lockFault = "the host clock lock could not be taken"
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return lockFault
	}
	defer func() { _ = lock.Close() }()
	for {
		// No attempt once the budget is spent, and a success that came
		// after it is not taken: a late lock is not this firing's.
		if !time.Now().Before(deadline) {
			return busy
		}
		clockLockAttempt()
		err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if !time.Now().Before(deadline) {
				return busy
			}
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return lockFault
		}
		clockLockBusy()
		time.Sleep(min(clockLockPoll, time.Until(deadline)))
	}
	// The lock taken must still be the file at the lock's path: one removed
	// and made again during the wait is a lock no other reporter takes, so
	// holding it orders nothing.
	held, err := lock.Stat()
	if err != nil {
		return lockFault
	}
	if current, err := os.Stat(path + ".lock"); err != nil || !os.SameFile(held, current) {
		return lockFault
	}
	// The record is opened without blocking and its descriptor checked, as
	// runEnvIsEmpty does, so a FIFO or device in its place cannot hold the
	// firing.
	const unreadable = "the clock record cannot be read"
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return "no clock check is recorded"
	}
	if err != nil {
		return unreadable
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxHostClock {
		return unreadable
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxHostClock+1))
	if err != nil || len(raw) > maxHostClock {
		return unreadable
	}
	// Strict: members match by exact name, unknown or duplicate members,
	// invalid UTF-8, trailing data and a null where a value is decoded are
	// all refused, and nothing defaults (the delivery state's rule,
	// decodeDeliveryState).
	rejectNull := jsonv2.UnmarshalFromFunc(func(dec *jsontext.Decoder, _ any) error {
		if dec.PeekKind() == jsontext.KindNull {
			return errors.New("unexpected null in the host clock record")
		}
		return errors.ErrUnsupported
	})
	var r clockRecordAtPing
	if err := jsonv2.Unmarshal(raw, &r, jsonv2.RejectUnknownMembers(true), jsonv2.WithUnmarshalers(rejectNull)); err != nil ||
		r.Last == nil || r.Last.At == nil || r.Last.Passed == nil || r.Last.Output == nil || r.Failures == nil ||
		// The writer emits resolving only as true beside a failed check,
		// which never lets the ping go: any other resolving member is not
		// the writer's record.
		(len(r.Resolving) != 0 && (*r.Last.Passed || string(r.Resolving) != "true")) {
		return "the clock record is not one the reporter writes"
	}
	// The time is read now, after the wait and the read, so a check that
	// aged past fresh while the gate waited is stale.
	now := clock()
	age := now.Sub(*r.Last.At)
	switch {
	case !*r.Last.Passed:
		return "the last clock check failed"
	case *r.Failures != 0:
		return "the clock record counts failures"
	case age < 0:
		return "the last clock check is dated in the future"
	case age >= clockCheckFresh:
		return "the last clock check is stale"
	}
	return ""
}
