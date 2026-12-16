// The Gateway check after the clock steps backwards, with no future-dated
// journal line involved: the incident's stored start, the session notice
// cursor, and a reset wait written before the step, each ahead of the clock
// (docs/manual/server.md, "The Gateway is logged out" and "When another login
// takes the Gateway's session"; ADR 0019, "Alerting"). Synthetic journals
// only; the firing's clock is injected.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// clockStepFiring is futureFiring with the reporter's notes collected.
func clockStepFiring(t *testing.T, g standInGateway, path string, at time.Time, notes *[]string, senders ...sender) hostGateway {
	t.Helper()
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	note := func(s string) { *notes = append(*notes, s) }
	err = gatewayStep(path, gatewayJournalChecker(g.path(), nil), func() (gatewayUnitSample, error) { return gatewayUnitSample{active: true}, nil },
		"synthetic-host", sched, func() time.Time { return time.Time{} }, "", note, senders, nil, func() time.Time { return at }, nil)
	if err != nil {
		t.Fatal(err)
	}
	h, err := loadHostGateway(path)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func loggedOutPages(r *policyRecorder) int {
	n := 0
	for _, a := range r.alerts {
		if a.Kind == report.KindGatewayLoggedOut {
			n++
		}
	}
	return n
}

// Refused at 09:00, the incident opened at 12:00, then the clock steps back 55
// minutes. The stored start is ahead of the clock: it is moved to the clock,
// with a note, so the page comes ten minutes after it on the stepped clock,
// not when the clock catches up with the old start.
func TestGatewayIncidentStartAheadOfTheClockPagesOnTime(t *testing.T) {
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(9, 0), ibcRefused))
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	r := &policyRecorder{channel: "ntfy"}
	var notes []string
	if h := clockStepFiring(t, g, path, tuesday(12, 0), &notes, r); h.Since == nil || loggedOutPages(r) != 0 {
		t.Fatalf("the 12:00 firing: incident %v, pages %d; want opened, unpaged", h.Since, loggedOutPages(r))
	}
	key := channelKey("escalation", report.GatewayKey("synthetic-host"))
	var first time.Time
	for at := tuesday(11, 5); !at.After(tuesday(12, 15)); at = at.Add(5 * time.Minute) {
		h := clockStepFiring(t, g, path, at, &notes, r)
		if h.Since == nil || h.Since.After(at) {
			t.Fatalf("at %s: the incident's start %v is not open at or before the clock", at.Format("15:04"), h.Since)
		}
		if e := h.Sent[key]; e.After(at) {
			t.Fatalf("at %s: the escalation receipt %s is ahead of the clock", at.Format("15:04"), e.Format("15:04"))
		}
		if first.IsZero() && loggedOutPages(r) > 0 {
			first = at
		}
	}
	if !first.Equal(tuesday(11, 15)) {
		t.Errorf("first page at %s, want 11:15: ten minutes after the start moved to 11:05", first.Format("15:04"))
	}
	said := strings.Join(notes, "\n")
	if !strings.Contains(said, "ahead of the clock") {
		t.Errorf("no note that the incident's start was moved to the clock: %q", said)
	}
}

// After the same step, a real login on the stepped clock resolves the incident:
// it is newer than the start moved to the clock.
func TestGatewayLoginAfterABackwardStepResolvesTheIncident(t *testing.T) {
	g := newStandInGateway(t)
	lines := []string{stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(9, 0), ibcRefused)}
	g.ibc(lines...)
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	var notes []string
	clockStepFiring(t, g, path, tuesday(12, 0), &notes)
	clockStepFiring(t, g, path, tuesday(11, 5), &notes)
	g.ibc(append(lines, stamp(tuesday(11, 8), ibcCompleted))...)
	if h := clockStepFiring(t, g, path, tuesday(11, 10), &notes); h.Since != nil {
		t.Fatalf("a login at 11:08 left the incident open since %s", h.Since.Format("15:04"))
	}
}

// A dialog noticed at 12:00 leaves the cursor at its time; the clock steps
// back 55 minutes and a real dialog is written at 11:10. The cursor is
// lowered to the clock, so it is noticed; the old dialog may be noticed once
// more when the clock reaches it, the fail-closed side.
func TestGatewaySessionCursorAheadOfTheClockIsLowered(t *testing.T) {
	g := newStandInGateway(t)
	lines := []string{stamp(tuesday(5, 0), ibcCompleted), stamp(tuesday(11, 59), sessionDialog)}
	g.ibc(lines...)
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	r := &policyRecorder{channel: "ntfy"}
	notices := func() int {
		n := 0
		for _, a := range r.alerts {
			if a.Kind == "gateway-session" {
				n++
			}
		}
		return n
	}
	var notes []string
	clockStepFiring(t, g, path, tuesday(12, 0), &notes, r)
	if notices() != 1 {
		t.Fatalf("the 12:00 firing gave %d notices, want 1", notices())
	}
	h := clockStepFiring(t, g, path, tuesday(11, 5), &notes, r)
	if h.SessionNotifiedThrough == nil || h.SessionNotifiedThrough.After(tuesday(11, 5)) {
		t.Fatalf("the cursor %v stayed ahead of the clock 11:05", h.SessionNotifiedThrough)
	}
	g.ibc(append(lines, stamp(tuesday(11, 10), sessionDialog))...)
	clockStepFiring(t, g, path, tuesday(11, 15), &notes, r)
	if notices() != 2 {
		t.Fatalf("the dialog at 11:10 was not noticed: %d notices, want 2", notices())
	}
}

// A reset wait written at 12:00, the clock steps back 55 minutes, and a real
// login completes at 11:10, after the reset wait in the journal. The login
// supersedes it: once the clock passes 12:00 no outage opens.
func TestGatewayResetWaitBeforeABackwardStepIsSupersededByALaterLogin(t *testing.T) {
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(12, 0), ibcRefused), stamp(tuesday(12, 0), futureResetLine), stamp(tuesday(11, 10), ibcCompleted))
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	r := &policyRecorder{channel: "ntfy"}
	var notes []string
	for at := tuesday(11, 15); !at.After(tuesday(12, 30)); at = at.Add(5 * time.Minute) {
		if h := clockStepFiring(t, g, path, at, &notes, r); h.Since != nil {
			t.Fatalf("at %s: a false outage opened (since %s)", at.Format("15:04"), h.Since.Format("15:04"))
		}
	}
	if len(r.alerts) != 0 {
		t.Fatalf("alerts after a login superseded the reset wait: %+v", r.alerts)
	}
}

// An outage paged at 18:10 (ntfy and Pushover); the clock steps back from
// 18:20 to 17:25. The channels' delivery times ahead of the clock are moved
// to it, so the hourly reminder comes at most an hour after the step, not an
// hour after the page's old time on the stepped clock (19:10). Two cases:
// the incident's start ahead of the clock too, and only the delivery times.
func TestGatewayReminderAfterABackwardStepIsNotLate(t *testing.T) {
	for _, c := range []struct {
		name          string
		refused, from time.Time
	}{
		{"start and deliveries ahead", tuesday(17, 55), tuesday(18, 0)},
		{"only deliveries ahead", tuesday(16, 55), tuesday(17, 0)},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(c.refused, ibcRefused))
			path := filepath.Join(t.TempDir(), "host-gateway.json")
			ntfy, pushover := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
			var notes []string
			for at := c.from; !at.After(tuesday(18, 20)); at = at.Add(5 * time.Minute) {
				clockStepFiring(t, g, path, at, &notes, ntfy, pushover)
			}
			before := loggedOutPages(ntfy)
			if before == 0 || loggedOutPages(pushover) != before {
				t.Fatalf("before the step: ntfy %d, pushover %d pages; want paged on both", before, loggedOutPages(pushover))
			}
			for at := tuesday(17, 25); !at.After(tuesday(18, 25)); at = at.Add(5 * time.Minute) {
				clockStepFiring(t, g, path, at, &notes, ntfy, pushover)
			}
			if loggedOutPages(ntfy) <= before || loggedOutPages(pushover) <= before {
				t.Errorf("no reminder by 18:25 on the stepped clock: ntfy %d, pushover %d pages, %d before the step", loggedOutPages(ntfy), loggedOutPages(pushover), before)
			}
		})
	}
}

// With no clock step, an outage routed inside a scheduled IBKR window has its
// escalation clock set to the window's end, a time ahead of the clock by
// design (alerts-and-dashboard.md, "Paging invariant"). That is not a step:
// no firing says the clock stepped back.
func TestGatewayIBKRWindowIsNotReadAsAClockStep(t *testing.T) {
	windows, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["daily"],"start":"00:00","end":"23:00","zone":"America/New_York"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(16, 55), ibcRefused))
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	r := &policyRecorder{channel: "ntfy"}
	var notes []string
	note := func(s string) { notes = append(notes, s) }
	for at := tuesday(17, 0); !at.After(tuesday(18, 30)); at = at.Add(5 * time.Minute) {
		if err := gatewayStep(path, gatewayJournalChecker(g.path(), nil), func() (gatewayUnitSample, error) { return gatewayUnitSample{active: true}, nil },
			"synthetic-host", sched, func() time.Time { return time.Time{} }, "", note, []sender{r}, nil, func() time.Time { return at }, &pagingPolicy{after: 30 * time.Minute, schedule: windows}); err != nil {
			t.Fatal(err)
		}
	}
	if h, err := loadHostGateway(path); err != nil || h.Since == nil {
		t.Fatalf("the outage is not open (err %v)", err)
	}
	if said := strings.Join(notes, "\n"); strings.Contains(said, "stepped back") {
		t.Errorf("a firing inside an IBKR window said the clock stepped back: %q", said)
	}
}

// The note of a backward step says how far the stored times were ahead of
// the clock, so a sub-second correction reads as one.
func TestGatewayClockStepNoteSaysHowFar(t *testing.T) {
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(9, 0), ibcRefused))
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	var notes []string
	clockStepFiring(t, g, path, tuesday(12, 0), &notes)
	clockStepFiring(t, g, path, tuesday(12, 0).Add(-400*time.Millisecond), &notes)
	said := strings.Join(notes, "\n")
	if !strings.Contains(said, "stepped back by at least 400ms") {
		t.Errorf("the note does not say how far the clock moved: %q", said)
	}
}

// A check that finds the Gateway state's lock held (another reporter is
// checking with the same state file) is skipped, and says so.
func TestGatewayCheckSkippedOnAHeldLockSaysSo(t *testing.T) {
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(8, 0), ibcCompleted))
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	var notes []string
	clockStepFiring(t, g, path, tuesday(12, 0), &notes)
	if said := strings.Join(notes, "\n"); !strings.Contains(said, "skipped") {
		t.Errorf("a check skipped on a held lock said nothing: %q", said)
	}
}
