// The Gateway check after the clock steps backwards, with no future-dated
// journal line involved: the incident's stored start, the session notice
// cursor, and a reset wait written before the step, each ahead of the clock
// (docs/manual/server.md, "The Gateway is logged out" and "When another login
// takes the Gateway's session"; ADR 0019, "Alerting"). Synthetic journals
// only; the firing's clock is injected.
package main

import (
	"path/filepath"
	"strings"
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
		"synthetic-host", sched, func() time.Time { return time.Time{} }, "", note, senders, nil, func() time.Time { return at })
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
