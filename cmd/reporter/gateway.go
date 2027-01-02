package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const (
	// gatewayPagesAfter is how long the Gateway must be logged out, counted
	// from the end of any restart window, before it pages: two timer periods
	// (5 minutes each) of margin over a login that is merely slow (ADR 0019,
	// "Alerting").
	gatewayPagesAfter = 10 * time.Minute
	// gatewayRemindEvery is the reminder interval while it stays logged out.
	gatewayRemindEvery = time.Hour
)

// gatewaySchedule is when the Gateway is documented to log in again: the
// nightly restart (TI_GATEWAY_RESTART_TIME, 12-hour clock, default 11:45 PM)
// and the Sunday cold restart (TI_GATEWAY_COLD_RESTART, 24-hour, default
// 09:00), both New York time, read from the same settings the IBC render uses
// (deploy/libexec/render-ibc-config.sh). Being logged out near them pages
// nothing; the grace counts from the window's end.
type gatewaySchedule struct {
	nightly, cold int // minutes after midnight
	loc           *time.Location
}

// loadNewYork loads the zone the restart times are in; a test replaces it. A
// host without the zone data cannot place the windows, so the firing fails
// rather than guess another zone.
var loadNewYork = func() (*time.Location, error) { return time.LoadLocation("America/New_York") }

// The window around a restart: it opens gatewayWindowLead before it, and
// closes after the nightly restart's login (the Gateway restarts, then logs in
// and may wait on the phone) or the Sunday cold restart's, which waits on the
// phone prompt.
const (
	gatewayWindowLead        = 5 * time.Minute
	gatewayNightlyWindowTail = 45 * time.Minute
	gatewayColdWindowTail    = 30 * time.Minute
)

func gatewayScheduleFrom(getenv func(string) string) (gatewaySchedule, error) {
	pick := func(name, fallback string) string { return cmp.Or(getenv(name), fallback) }
	nightly, err := time.Parse("3:04 PM", pick("TI_GATEWAY_RESTART_TIME", "11:45 PM"))
	if err != nil {
		return gatewaySchedule{}, fmt.Errorf("reporter: TI_GATEWAY_RESTART_TIME must be HH:MM AM/PM, as IBC's AutoRestartTime is: %w", err)
	}
	cold, err := time.Parse("15:04", pick("TI_GATEWAY_COLD_RESTART", "09:00"))
	if err != nil {
		return gatewaySchedule{}, fmt.Errorf("reporter: TI_GATEWAY_COLD_RESTART must be HH:MM on a 24-hour clock, as IBC's ColdRestartTime is: %w", err)
	}
	loc, err := loadNewYork()
	if err != nil {
		return gatewaySchedule{}, fmt.Errorf("reporter: the Gateway's restart windows are in New York time and the host has no time zone data for it (install tzdata): %w", err)
	}
	return gatewaySchedule{nightly: nightly.Hour()*60 + nightly.Minute(), cold: cold.Hour()*60 + cold.Minute(), loc: loc}, nil
}

type gatewayWindow struct{ start, end time.Time }

// windows returns every restart window that touches [from, to]. The dates
// run from the day before from to the day after to, so a window that opens the
// previous evening (a restart just after midnight) is found.
func (s gatewaySchedule) windows(from, to time.Time) []gatewayWindow {
	from, to = from.In(s.loc), to.In(s.loc)
	var out []gatewayWindow
	add := func(w gatewayWindow) {
		if w.end.After(from) && !w.start.After(to) {
			out = append(out, w)
		}
	}
	for d := time.Date(from.Year(), from.Month(), from.Day()-1, 0, 0, 0, 0, s.loc); !d.After(to.AddDate(0, 0, 1)); d = d.AddDate(0, 0, 1) {
		at := func(mins int) time.Time {
			return time.Date(d.Year(), d.Month(), d.Day(), mins/60, mins%60, 0, 0, s.loc)
		}
		n := at(s.nightly)
		add(gatewayWindow{n.Add(-gatewayWindowLead), n.Add(gatewayNightlyWindowTail)})
		if d.Weekday() == time.Sunday {
			c := at(s.cold)
			add(gatewayWindow{c.Add(-gatewayWindowLead), c.Add(gatewayColdWindowTail)})
		}
	}
	return out
}

// inWindow reports whether t is inside a restart window.
func (s gatewaySchedule) inWindow(t time.Time) bool {
	for _, w := range s.windows(t, t) {
		if !t.Before(w.start) && t.Before(w.end) {
			return true
		}
	}
	return false
}

// graceFrom is when the page threshold starts counting for an outage seen
// since: that time, or the end of the latest restart window the outage
// overlaps, whichever is later.
func (s gatewaySchedule) graceFrom(since, now time.Time) time.Time {
	from := since
	for _, w := range s.windows(since, now) {
		if w.end.After(from) && w.start.Before(now) && w.end.After(since) {
			from = w.end
		}
	}
	return from
}

// hostGateway is the host's record of the Gateway: the channels that took its
// page and since when it has been seen logged out.
type hostGateway struct {
	SessionNotifiedThrough *time.Time             `json:"session_notified_through,omitempty"`
	SessionNotices         []gatewaySessionNotice `json:"session_notices,omitempty"`
	delivered
	Since *time.Time `json:"logged_out_since,omitempty"`
	// IBKRUnreachable keeps the guarded remedy for this incident across
	// journal rotation (docs/manual/server.md, "The Gateway is logged out").
	IBKRUnreachable bool `json:"ibkr_unreachable,omitempty"`
	// Resolving is set when the Gateway has recovered but a channel has not yet
	// taken the resolution: the next firing retries it and does not read the
	// receipts that remain as an outage still open.
	Resolving bool `json:"resolving,omitempty"`
	// The restart rule's state (advanceRestartRule): the unit's restart count at
	// the last good sample, the quiet baseline, the run of quiet firings, and
	// whether a failing start is open and opened the outage alone.
	Restarts     *int `json:"restarts,omitempty"`      // NRestarts at the last good sample
	Baseline     *int `json:"baseline,omitempty"`      // NRestarts when the unit was last seen quiet twice in a row
	Quiet        int  `json:"quiet,omitempty"`         // consecutive good quiet firings
	StartFailing bool `json:"start_failing,omitempty"` // a failing start is open, until it closes
	RestartOnly  bool `json:"restart_only,omitempty"`  // the outage was opened by the restart rule alone
	// Held is the end of the maintenance window that held this outage's page:
	// a record only, that the outage was seen and not paged inside it
	// (maintenance.go).
	Held *time.Time `json:"held_in_maintenance_until,omitempty"`
}

// loadHostGateway reads a Gateway record. A refused repeat count is reported
// with errCountOutOfRange along with the record as read, which the check
// still uses (countsRefused).
func loadHostGateway(path string) (hostGateway, error) {
	var h hostGateway
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return h, nil
	}
	if err == nil {
		err = countMembersValid(raw, "quiet", "restarts", "baseline")
	}
	if err == nil {
		err = json.Unmarshal(raw, &h)
	}
	if err == nil {
		if _, refused := splitRepeats(h.Repeats); len(refused) > 0 {
			err = errCountOutOfRange
		}
	}
	if err != nil {
		return h, fmt.Errorf("reporter: the gateway state %s is unreadable and is not reset, since a reset forgets a page already sent: %w", path, err)
	}
	return h, nil
}

// step checks the Gateway under an exclusive lock on the host's
// gateway state, so a check is made by one reporter at a time (the caller
// runs it only for the owning instance; a firing that finds the lock held
// says so and leaves the check to the next). A logged-out Gateway is timed
// from the first firing that saw it, from the end of a restart window it was
// seen in, or from the end of IBKR's reset night after a reset wait; it
// pages once the time passes gatewayPagesAfter outside a window, and is
// reminded from each channel's saved delivery after gatewayRemindEvery
// (or its escalation period, if longer). Unsaved deliveries may repeat
// at every firing. A completed login newer than the outage's start resolves
// the page and forgets it, so the next outage pages anew (docs/manual/server.md,
// "The Gateway is logged out"). The resolve comes only after a save that holds
// the forget of the phone records, and a failed save closes nothing
// (alerts-and-dashboard.md, "How an issue closes").
func (target gatewayTarget) step(path string, check gatewayChecker, sample func() (gatewayUnitSample, error), host string, sched gatewaySchedule, window func() time.Time, unitState string, note func(string), senders []sender, setAside []channelFault, clock func() time.Time, policy *pagingPolicy) (retErr error) {
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("reporter: the gateway state's lock: %w", err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			// Another reporter holds this state file: this check is skipped,
			// not lost, as the next firing makes it; the line keeps the skip
			// visible in the journal (docs/manual/server.md, "The Gateway is
			// logged out").
			if note != nil {
				note(fmt.Sprintf("%s: check skipped: another reporter holds the lock on %s; the next firing checks again", target.name(), path))
			}
			return nil
		}
		return fmt.Errorf("reporter: the gateway state's lock: %w", err)
	}
	h, loadErr := loadHostGateway(path)
	if loadErr != nil && !countsRefused(loadErr) {
		return loadErr
	}
	// A refused repeat count is set aside, kept in every save and never used:
	// the check still runs and pages, and the firing fails afterwards (ADR
	// 0019, "Alerting": a page is never withheld; alerts-and-dashboard.md,
	// "The delivery rules"). One under the issue tracker sets it aside
	// (trackerAside).
	defer func() { retErr = errors.Join(retErr, loadErr) }()
	_, refusedRead := splitRepeats(h.Repeats)
	senders, setAside, asideErr := trackerAside(refusedRead, senders, setAside)
	defer func() { retErr = errors.Join(retErr, asideErr) }()
	now := clock()
	unit, sampleErr := sample()
	// Owner intent gates instance evidence before reading old login failures
	// (docs/manual/server.md, "The Traditional IRA's Gateway"). An uncertain
	// systemd sample cannot authorize either a skip or an incident resolution.
	skipped := sampleErr == nil && target.instance != "" && unit.skipped != ""
	var ev gatewayEvidence
	var checkErr error
	if skipped {
		if note != nil {
			note(unit.skipped)
		}
		// RestartOnly goes only with the closure below, never in an open
		// record a stop could leave (server.md, "The Gateway is logged out").
		h.Restarts, h.Baseline, h.Quiet = nil, nil, 0
		h.StartFailing = false
	} else {
		ev, checkErr = check(now)
	}
	defer func() { retErr = errors.Join(retErr, ev.sessionErr) }()
	if checkErr != nil && !ev.out {
		return checkErr
	}
	// An adapter read fault cannot suppress IBC's outage, but still fails this
	// firing after its decision, including during grace or maintenance
	// (docs/manual/server.md, "The Gateway is logged out"; ADR 0019, "Alerting").
	defer func() { retErr = errors.Join(retErr, checkErr) }()
	// A systemctl failure still permits the journal
	// evidence to page below, and then fails the firing (ADR 0019, "Alerting").
	defer func() { retErr = errors.Join(retErr, sampleErr) }()
	out, said := ev.out, ev.said
	restartOut := false
	if sampleErr == nil && !skipped {
		var detail string
		restartOut, _, detail = h.advanceRestartRule(unit)
		said += strings.ReplaceAll(detail, gatewayUnit, target.unit())
	} else if sampleErr != nil {
		// A firing whose sample failed leaves the baseline alone and counts no
		// quiet firing (it breaks the streak); while a failing start is open the
		// outage stays open whatever the journal shows.
		h.Quiet = 0
		if h.StartFailing {
			restartOut = true
			said += " " + target.unit() + " keeps failing to start; systemd could not be asked at this firing."
		}
	}
	out = out || restartOut
	seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
	for _, k := range h.Keys {
		seen[k] = true
	}
	for k, at := range h.Sent {
		sent[k] = at
	}
	repeatsRead, refused := splitRepeats(h.Repeats)
	for k, n := range repeatsRead {
		repeats[k] = n
	}
	// A restart-only incident (RestartOnly) never gives the hand restart and
	// is never closed by quiet: two quiet firings end the start loop only, and
	// the incident then closes as any other, on a completed login or a
	// restored or reconciled link at or after its start. Link loss keeps it.
	// Only IBC's own logout or refused-login evidence hands it to the logout's
	// handling. Once the loop has ended that evidence is a new outage: the
	// start moves to this observation, so older recovery cannot close it, and
	// each channel's reminder clock restarts, so its page skips only the grace
	// and the escalation delay counted from the hand-over (restart windows,
	// maintenance holds and quiet routing still apply; docs/manual/server.md,
	// "The Gateway is logged out"; ADR 0019, "Alerting").
	handedOver := false
	repage := ev.ibcOut && h.Since != nil && (h.IBKRUnreachable || h.RestartOnly)
	if ev.ibcOut && h.RestartOnly {
		h.RestartOnly = false
		if !h.StartFailing && h.Since != nil {
			handedOver = true
			t := now
			h.Since = &t
			// Delivery times and the escalation clock go; receipts and
			// pending cancellations (kept in seen) stay with their page. The
			// observed clock keeps the incident's first start, so an observed
			// clock older than the start says, at every later firing, that
			// the hand-over's grace and delay were already waived.
			for k := range sent {
				if ch, alert, _ := strings.Cut(k, "|"); alert == report.GatewayKey(target.scope(host)) && ch != "observed" && !strings.Contains(ch, ":") {
					delete(sent, k)
				}
			}
		}
	}
	// A stored start or delivery time ahead of the clock was written before
	// the clock stepped back (docs/manual/server.md, "After a clock step"; ADR
	// 0019, "Alerting"). Grace counted from such a start would postpone the
	// page by the step, and a real login dated before it could not resolve the
	// incident; a channel's delivery time ahead would postpone its hourly
	// reminder by the step. Each moves to the clock, which can only make a
	// page or reminder earlier. The escalation clock is not evidence of a
	// step: inside a scheduled IBKR window the paging policy sets it to the
	// window's end, ahead of the clock by design (alerts-and-dashboard.md,
	// "Paging invariant"). Only a future start moves it here. The
	// note says how far the furthest was ahead: the clock stepped back by at
	// least that much.
	gkey := report.GatewayKey(target.scope(host))
	escalationKey := channelKey("escalation", gkey)
	var movedDeliveries []string
	var startAhead, ahead time.Duration
	// A corrected start counts only once a write includes the correction.
	savedStart := h.Since != nil && !h.Since.After(now)
	if h.Since != nil && h.Since.After(now) {
		startAhead = h.Since.Sub(now)
		if sent[escalationKey].After(now) {
			sent[escalationKey] = now
		}
	}
	ahead = startAhead
	for k, at := range sent {
		if _, alert, _ := strings.Cut(k, "|"); alert == gkey && k != escalationKey && at.After(now) {
			ahead = max(ahead, at.Sub(now))
			sent[k] = now
			if seen[k] {
				movedDeliveries = append(movedDeliveries, k)
			}
		}
	}
	if ahead > 0 && note != nil {
		moved := "its reminders are"
		if startAhead > 0 {
			moved = fmt.Sprintf("the outage's stored start %s was ahead of the clock; it and its reminders are", h.Since.UTC().Format(time.RFC3339))
		}
		note(fmt.Sprintf("%s: stored times were up to %s ahead of the clock (the clock stepped back by at least %s); %s counted from %s instead", target.name(), ahead, ahead, moved, now.UTC().Format(time.RFC3339)))
	}
	if startAhead > 0 {
		t := now
		h.Since = &t
	}
	// An open incident whose saved state refuses the hand restart (a guarded
	// page: login status unknown, or IBKR's servers unreachable; repage, read
	// before the hand-over above clears the flag) and that IBC's own logout
	// evidence now shows logged out is paged again under the same key: each
	// channel's delivery time goes here, after the clock-step correction above
	// has read it, so a time ahead of the clock still proves its grace and
	// delay passed, and before the firing's first save, so every saved state
	// that has dropped the guarded flag has dropped the delivery times too, and
	// a failed send, a failed save or a stop repeats the page rather than
	// missing it. The incident's observed clock and its receipts stay. Its
	// escalation clock stays too, except for a restart-only incident whose
	// start loop has ended: the hand-over above moves the start and drops the
	// escalation clock with it (docs/manual/server.md, "The Gateway is logged
	// out" and "After a clock step"; ADR 0019, "Alerting").
	if repage {
		for k := range sent {
			if ch, alert, _ := strings.Cut(k, "|"); alert == report.GatewayKey(target.scope(host)) && ch != "observed" && ch != "escalation" && !strings.Contains(ch, ":") {
				delete(sent, k)
			}
		}
	}
	// Every write, including the session cursor's, saves the corrected
	// clocks (docs/manual/server.md, "After a clock step").
	// stateNote is set by the first failed save; each session notice sent
	// after it says the state could not be saved (deliverNoted; ADR 0019,
	// "Alerting": a page is never withheld, and a state that cannot be saved
	// is said).
	recorded, stateNote := false, ""
	record := func() error {
		state := h
		state.delivered = deliveredOf(seen, sent, keepRefused(repeats, refused), nil)
		raw, err := json.Marshal(state)
		if err == nil {
			err = writeAtomic(path, raw)
		}
		if err != nil {
			if stateNote == "" {
				stateNote = stateNotWritten
			}
			return err
		}
		recorded = true
		savedStart = h.Since != nil
		return nil
	}
	// Notice faults must not prevent logout detection or recovery (server.md,
	// "When another login takes the Gateway's session").
	retErr = errors.Join(retErr, target.sessionNotices(&h, ev.sessions, !skipped && ev.sessionErr == nil, host, senders, setAside, seen, sent, repeats, now, record, func() string { return stateNote }))
	scope := target.scope(host)
	key := report.GatewayKey(scope)
	observed, escalation := sent[channelKey("observed", key)], sent[channelKey("escalation", key)]
	var pruneErr error
	if pruneReceipts(seen, sent, repeats, now) {
		// Expiring an earlier receipt cannot erase an open incident's clocks
		// (ADR 0019; alerts-and-dashboard.md, "Paging invariant").
		if h.Since != nil {
			if !observed.IsZero() {
				sent[channelKey("observed", key)] = observed
			}
			if !escalation.IsZero() {
				sent[channelKey("escalation", key)] = escalation
			}
		}
		pruneErr = record()
	}
	// Unless owner intent skips the instance, an open outage is closed only
	// by a completed login or a restored link
	// NEWER than its start. Silence in the journals, or events older than the
	// outage that remain once the evidence of it has rotated away, prove
	// nothing; none is opened from them either.
	// A pending resolution of an earlier incident is not an open outage, but a
	// Since is: a new outage needs fresh evidence of recovery even while an old
	// resolution is pending.
	open := h.Since != nil || (deliveredAnywhere(seen, key) && !h.Resolving)
	// An equal time counts as newer: the journal's times are to the
	// microsecond, and a login in the same instant as the firing is a login.
	// A line dated ahead of the clock never resolves (docs/manual/server.md,
	// "The Gateway is logged out").
	if !skipped && !out && open && (h.Since == nil || ev.ahead != "" || ev.recoveredAt.Before(*h.Since)) {
		out = true
		if ev.ahead != "" {
			said = ev.ahead + " (after a clock step); it cannot close the outage. " + said
		} else {
			said = "no completed login or restored link newer than the outage's start is in the journals (the evidence may have rotated away); the outage remains open. " + said
		}
		if h.Since == nil {
			t := now
			h.Since = &t
		}
	}
	if !out {
		if pruneErr != nil {
			return errors.Join(retErr, pruneErr)
		}
		// A Gateway that logged in again while a window held its outage is
		// handled at the window's close, not before. The bookkeeping of that
		// never stands between an outage and its page: a fault in it is
		// reported with the firing's errors and nothing else waits on it.
		if skipped || gatewayHold(now, window).IsZero() {
			holdNote := note
			if skipped {
				holdNote = nil
			}
			retErr = errors.Join(retErr, closeGatewayHold(unitState, scope, true, now, holdNote, target.name()))
			h.Held = nil
		}
		h.Since, h.RestartOnly = nil, false
		h.IBKRUnreachable = false
		delete(sent, channelKey("escalation", key))
		delete(sent, channelKey("observed", key))
		if !deliveredAnywhere(seen, key) {
			h.Resolving = false
			return errors.Join(retErr, record())
		}
		// The close waits on a save of the cleared start with the phone
		// records forgotten and Resolving set while a close is pending: left
		// on disk, that state re-resolves on a logged-in Gateway and, on a
		// new logout, pages the phones afresh (alerts-and-dashboard.md, "How
		// an issue closes").
		settle := func() { h.Resolving = deliveredAnywhere(seen, key) }
		return errors.Join(retErr, closeDurably(key, senders, setAside, seen, sent, repeats, now, settle, record))
	}
	if h.Since == nil {
		t := now
		h.Since = &t
		h.RestartOnly = !ev.out && restartOut
	}
	// Only IBC logout evidence can bring back the restart instruction during
	// an open incident (docs/manual/server.md, "Gateway healer").
	if ev.ibcOut {
		h.IBKRUnreachable = false
	} else if ev.ibkrUnreachable {
		h.IBKRUnreachable = true
	}
	if sent[channelKey("observed", key)].IsZero() {
		sent[channelKey("observed", key)] = *h.Since
	}
	if sent[escalationKey].IsZero() {
		sent[escalationKey] = *h.Since
	}
	// A failed save fails the firing but cannot withhold a due page
	// (ADR 0019, "Alerting"; alerts-and-dashboard.md, "Paging invariant").
	// The warning reports only this save: it writes the whole state, so it
	// supersedes a failed prune save.
	saveErr := record()
	retErr = errors.Join(retErr, pruneErr, saveErr)
	// A maintenance window records the outage and pages nothing, reminders
	// included. It does not move the outage's start, so the ten minutes still
	// count from it: an outage already that old pages at the first firing after
	// the window closes, and a shorter one waits out the rest (restart windows
	// still count).
	if hold := gatewayHold(now, window); !hold.IsZero() {
		// The shared hold is written first, then this file's: a stop between
		// leaves the shared hold, which the close always looks for.
		retErr = errors.Join(retErr, holdGateway(unitState, scope, hold, now))
		h.Held = &hold
		return errors.Join(retErr, record())
	}
	// Past a window an outage not yet ten minutes old keeps its hold: if it
	// logs in before it pages, the window's hold is handled and said then.
	a := report.GatewayLoggedOutAlert(host, *h.Since, now, said)
	// Only presentation changes for link evidence with a completed IBC login;
	// the host's incident, routing and clocks stay the same (docs/manual/server.md,
	// "The Gateway is logged out" and "Gateway healer"; ADR 0019, "Alerting").
	// The title and its refusal of a hand restart stay while the incident is
	// open and IBC shows no logout. The three-hour sentence is said only when a
	// qualifying three-hour loss establishes the outage at this firing
	// (ev.out). The saved remedy alone establishes neither a current loss nor
	// which adapters are affected, so it says only that the incident is open.
	if h.IBKRUnreachable {
		known := "The Gateway incident is still open. IBKR's servers were reported unreachable, or treated as unreachable while the Gateway was starting, earlier in it, and this check shows no IBC logout."
		if restartOut && !ev.ibkrUnreachable && !ev.out {
			known += " The Gateway keeps failing to start."
		}
		if ev.ibkrUnreachable || ev.out {
			known = "An adapter reports a lost IBKR link that has not been restored."
			if ev.ibkrUnreachable && ev.out {
				known = "IBKR's servers have been unreachable from a logged-in Gateway for over three hours (elapsed time, scheduled IBKR windows included)."
			} else if restartOut {
				known = "The Gateway keeps failing to start, and an adapter reports a lost IBKR link that has not been restored."
			}
			known += " The affected accounts' adapters are named in the check evidence below."
		}
		if ev.starting {
			known = "The Gateway has not completed a login since its newest start, and IBC's journal shows no logout, so the journals do not establish whether it is logged in."
		}
		a.Title = fmt.Sprintf("%s: IB Gateway is logged in but IBKR's servers are unreachable", host)
		if ev.starting {
			// No completed login: the title must not claim one (Pushover
			// shows the title alone; docs/manual/server.md, "The Gateway is
			// logged out").
			a.Title = fmt.Sprintf("%s: IB Gateway: IBKR's servers treated as unreachable (login status unknown)", host)
		}
		a.Body = fmt.Sprintf("%s Other accounts' trading status is not established by this check. The Gateway outage has been observed since about %s (checked at %s). "+
			"Remedy: Do not restart the Gateway or start the affected adapters yourself. The healer may still be on its way to its own adapter start, and an adapter may be handing an order over. Read the healer journal (`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`) for diagnosis only; inside a scheduled IBKR window, wait for the healer: the adapter waits and the Gateway healer restarts the Gateway when the window ends. The Gateway healer acts only when an adapter stops at the end of a scheduled window, and only on exit 3 with the restart remedy, so no row for this outage means it may not have run. "+
			"Otherwise stop and tell the developer, and give them the healer's row for this outage. The check said: %s",
			known, h.Since.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), said)
	}
	// A restart-only incident refuses a hand restart at every page, whatever
	// this firing's sample and over saved link wording: the journals never
	// showed why the Gateway is out (docs/manual/server.md, "The Gateway is
	// logged out").
	if h.RestartOnly {
		a.Title = fmt.Sprintf("%s: IB Gateway: IBKR's servers treated as unreachable (login status unknown)", host)
		a.Body = fmt.Sprintf("Treat IBKR's servers as unreachable. The Gateway's start loop opened this incident alone, and the journals do not establish its cause or whether the Gateway is logged in. The Gateway outage has been observed since about %s (checked at %s). "+
			"Remedy: Do not restart the Gateway or start its adapters yourself. Read the healer journal (`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`) for diagnosis only, then stop and tell the developer, and give them the healer's row for this outage, if any. "+
			"The incident stays open after the start loop ends, until a completed login, or a restored or reconciled link, at or after its start. The check said: %s",
			h.Since.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), said)
	}
	if ev.resetWait {
		a = report.GatewayResetWaitAlert(host, now, said)
	}
	a = target.present(a)
	if saveErr != nil {
		// Pushover omits the body and selects its instructions from the
		// title after the host's colon (the Gateway title patterns that
		// report.WhatToDoAbout matches), so the warning must contain no colon.
		// The title's warning stays short, so the issue tracker's title limit
		// (maxIssueTitle) still keeps the incident's own words; the body says
		// the rest.
		a.Title = "State not saved. Acknowledge by hand. " + a.Title
		a.Body += " Gateway state could not be saved. A reminder may repeat or clocks may restart, and no all-clear may follow the login, so acknowledge this page by hand."
	}
	// After a reset wait the grace counts from its night's end, the announced
	// retry (docs/manual/server.md, "The retry is bounded").
	grace := sched.graceFrom(*h.Since, now)
	if ev.resetEnd.After(grace) {
		grace = ev.resetEnd
	}
	// A new or corrected start that cannot be saved restarts at every
	// firing. A moved delivery can also prove logout grace passed before
	// the clock stepped back. During reset night the same key can mean
	// an immediate reset notice, so its timestamp alone cannot prove that
	// (server.md, "After a clock step"; ADR 0019, "Alerting").
	if recorded || h.Resolving {
		movedDeliveries = nil
	}
	pagedAfterGrace := slices.ContainsFunc(movedDeliveries, func(k string) bool {
		return resetNightEnd(h.Sent[k].In(sched.loc)).IsZero()
	})
	// A failed send or a stop after the hand-over's save cannot withhold its
	// page: the saved observed clock, older than the moved start, keeps the
	// waiver at later firings. It waives only the grace and delay counted
	// from the moved start: once a reset night's end or a restart window's
	// end moves the grace past it, or a scheduled IBKR window's end moves
	// the escalation clock past it, that wait applies as for any other
	// outage (docs/manual/server.md, "The Gateway is logged out";
	// alerts-and-dashboard.md, "Paging invariant").
	if first := sent[channelKey("observed", key)]; !first.IsZero() && first.Before(*h.Since) && !grace.After(*h.Since) {
		handedOver = true
	}
	// The escalation clock as the paging policy will read it: a scheduled
	// window that closed since the saved clock moves it to the window's end.
	escalatesFrom := sent[escalationKey]
	if policy != nil {
		if end := policy.schedule.ClosedSince(escalatesFrom, now); end.After(escalatesFrom) {
			escalatesFrom = end
		}
	}
	delayWaived := handedOver && !escalatesFrom.After(*h.Since)
	waitForGrace := !handedOver && savedStart && !pagedAfterGrace && now.Sub(grace) < gatewayPagesAfter
	if !ev.resetWait && (sched.inWindow(now) || waitForGrace) {
		if policy != nil {
			_, _, _, policyErr := policy.routeAndCancel(senders, a, seen, sent, now, gatewayRemindEvery)
			retErr = errors.Join(retErr, policyErr)
		}
		return errors.Join(retErr, record())
	}
	// It pages. The hold is forgotten only now, immediately before the page,
	// and only if one exists; the bookkeeping is bounded in time and its faults
	// are reported with the firing's errors, but never delay or stop the page.
	retErr = errors.Join(retErr, closeGatewayHold(unitState, scope, false, now, note))
	h.Held = nil
	if h.Resolving {
		// The new outage is due its page while an earlier recovery's resolution
		// is still pending: the channel that never took that resolution holds a
		// delivery record for the old incident and would stay silent. Reset that
		// suppression; pending receipt cancellations remain scoped to the old page.
		// Until here a recovery still retries the pending resolution. A channel
		// set aside that can close what it opened keeps its record, the only
		// trace of the incident still open there, which now stands for this
		// outage and is closed after it; its delivery time goes, so the channel
		// is told of this outage in the first firing in which it works.
		keep := awaitingResolve(setAside)
		for channel := range keep {
			delete(sent, channelKey(channel, key))
		}
		keep["observed"], keep["escalation"] = true, true
		forgetAlert(key, keep, seen, sent, repeats)
		h.Resolving = false
	}
	every := gatewayRemindEvery
	delayPassed := delayWaived || !savedStart || slices.Contains(movedDeliveries, channelKey("pushover", key))
	if delayPassed && policy != nil && policy.after > 0 {
		// Waive only the initial delay. Preserve the reminder interval,
		// quiet windows and other incidents' routing (alerts-and-dashboard.md,
		// "Paging invariant").
		every = max(every, policy.after)
		immediate := *policy
		immediate.after = 0
		policy = &immediate
	}
	err = deliver(senders, a, seen, sent, repeats, now, every, record, policy, movedDeliveries...)
	return errors.Join(retErr, err, record())
}

// gatewayBookkeepingWait bounds the Gateway's wait for the shared record's
// lock, so a stalled holder never delays its page.
const gatewayBookkeepingWait = 10 * time.Second

// holdGateway records, in the unit-failure record the units' held failures are
// in, that the window ending at until held the Gateway's outage, so the close
// handles it as it handles a unit: paged if it is still out, otherwise marked
// held and recovered with one output line.
func holdGateway(path, host string, until, at time.Time) error {
	if path == "" {
		return nil
	}
	return withUnitStateWait(path, at, gatewayBookkeepingWait, func(u *unitState) error {
		holdAlert(u.sent, until, at, gatewayHeldKey(host))
		return u.record()
	})
}

// gatewayHeld reports whether the shared record holds the Gateway's outage. It
// reads the record without its lock (writes replace the file whole), so a
// Gateway that was never held waits on nothing, and reads it as
// loadUnitRecord does, so a FIFO in its place is refused rather than waited
// on. A record it cannot read is an error the caller reports with the
// firing's errors; the outage page still goes.
func gatewayHeld(path, host string) (bool, error) {
	if path == "" {
		return false, nil
	}
	_, sent, _, _, err := loadUnitRecord(path)
	if err != nil {
		return false, err
	}
	return len(gatewayHolds(sent, host)) > 0, nil
}

// closeGatewayHold forgets the Gateway's held record, if the shared record has
// one; when the Gateway recovered, the line saying it was held and recovered
// is given to note. With no hold nothing is locked or written.
func closeGatewayHold(path, host string, recovered bool, at time.Time, note func(string), names ...string) error {
	name := gatewayName
	if len(names) > 0 {
		name = names[0]
	}
	if held, err := gatewayHeld(path, host); err != nil || !held {
		return err
	}
	return withUnitStateWait(path, at, gatewayBookkeepingWait, func(u *unitState) error {
		taken := gatewayHolds(u.sent, host)
		for _, h := range taken {
			delete(u.sent, heldKey(h.until, h.alertKey))
		}
		if len(taken) == 0 {
			return nil
		}
		if recovered && note != nil {
			for _, h := range taken {
				note(recoveredLine(name, h.until))
			}
		}
		return u.record()
	})
}

// advanceRestartRule applies the restart rule to a good sample of the Gateway
// unit and says whether a failing start is open, and whether it has just closed.
//
// The rule (docs/manual/server.md, "The Gateway is logged out"; ADR 0019,
// "Alerting": fail closed on a unit that does not stay up): the reporter keeps
// a quiet baseline, the unit's NRestarts when it was last seen quiet (active,
// with NRestarts unchanged from the previous good sample) at two firings in a
// row. A failing start is detected when NRestarts minus that baseline is at
// least gatewayRestartsPage, for any loop that restarts at least every ten
// minutes (gateway-start bounds a cycle under six minutes, whatever its
// settings): a 30 s loop makes about ten a firing,
// a ten-minute one a restart every other firing, which never lets the baseline
// move. A fall in NRestarts (a manual start, reset-failed) re-bases and counts
// as neither a rise nor a quiet firing. An open failing start closes after
// gatewayQuietToClose consecutive good quiet firings.
func (h *hostGateway) advanceRestartRule(unit gatewayUnitSample) (open, closed bool, detail string) {
	cur := unit.restarts
	if h.Restarts == nil || h.Baseline == nil {
		// The first sample, or a record written before the baseline existed: the
		// baseline starts here. An open failing start stays open (and closes
		// after two quiet firings from here).
		h.Restarts, h.Baseline, h.Quiet = &cur, &cur, 0
		return h.StartFailing, false, restartDetail(h.StartFailing, 0)
	}
	if *h.Baseline < 0 || *h.Restarts < 0 || *h.Baseline > *h.Restarts {
		// A saved baseline that cannot be right is no baseline.
		h.Restarts, h.Baseline, h.Quiet = &cur, &cur, 0
		return h.StartFailing, false, restartDetail(h.StartFailing, 0) + " (the saved restart baseline was not valid and was reset)"
	}
	prev := *h.Restarts
	if cur < prev {
		h.Restarts, h.Baseline, h.Quiet = &cur, &cur, 0
		return h.StartFailing, false, restartDetail(h.StartFailing, 0)
	}
	quiet := unit.active && cur == prev
	if quiet {
		// A streak that is not a count (refusedCount), or that an open
		// failing start cannot have, since reaching gatewayQuietToClose
		// closes it, counts from zero: a damaged streak never closes a
		// failing start sooner than two quiet firings in a row
		// (alerts-and-dashboard.md, "The delivery rules").
		if refusedCount(h.Quiet) || (h.StartFailing && h.Quiet >= gatewayQuietToClose) {
			h.Quiet = 0
		}
		h.Quiet = nextCount(h.Quiet)
	} else {
		h.Quiet = 0
	}
	h.Restarts = &cur
	if quiet && h.Quiet >= gatewayQuietToClose {
		h.Baseline = &cur
	}
	rise := cur - *h.Baseline
	switch {
	case rise >= gatewayRestartsPage:
		h.StartFailing = true
		return true, false, restartDetail(true, rise)
	case h.StartFailing && h.Quiet >= gatewayQuietToClose:
		h.StartFailing = false
		return false, true, ""
	case h.StartFailing:
		return true, false, restartDetail(true, 0)
	}
	return false, false, ""
}

func restartDetail(failing bool, rise int) string {
	switch {
	case !failing:
		return ""
	case rise > 0:
		return fmt.Sprintf(" ti-gateway.service keeps failing to start: its restart count is %d above where it last stayed quiet.", rise)
	}
	return " ti-gateway.service keeps failing to start: it has not yet been quiet for two firings in a row."
}

// gatewayHolds matches the complete Gateway identity: the joint key is a
// prefix of instance keys and must not consume their maintenance holds
// (alerts-and-dashboard.md, "Maintenance windows").
func gatewayHolds(sent map[string]time.Time, host string) []held {
	key := gatewayHeldKey(host)
	var found []held
	for k, at := range sent {
		ch, alert, ok := strings.Cut(k, "|")
		if ok && strings.HasPrefix(ch, heldPrefix) && alert == key {
			until, _ := time.Parse(time.RFC3339, strings.TrimPrefix(ch, heldPrefix))
			found = append(found, held{alertKey: alert, at: at, until: until})
		}
	}
	return found
}
