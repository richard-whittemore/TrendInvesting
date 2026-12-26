// Which IBC journal lines are logout evidence, and how a logout page dates
// the outage. Rules: docs/manual/server.md, "The Gateway is logged out" and
// "After a clock step"; ADR 0019, "Alerting". Synthetic journals only.
package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const ibcLoggedOut = "host ibc[1]: LoginState is LOGGED_OUT"

// The start script's own lines, and a restarted IBC still waiting at its login
// screen, are not a logout: the outage still pages, but never under the
// logged-out title or its hand restart.
func TestStartLinesPageWithoutTheLogoutRemedy(t *testing.T) {
	cases := map[string][]string{
		"starting":         {stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(9, 0), ibcStarting)},
		"cannot start":     {stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(9, 0), "host gateway-start[1]: gateway-start: cannot start IBC: synthetic failure")},
		"waiting at login": {stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(9, 0), ibcStarting), stamp(tuesday(9, 1), ibcLoggedOut)},
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			g := newStandInGateway(t)
			g.ibc(lines...)
			dir := t.TempDir()
			for _, minute := range []int{0, 5, 10} {
				if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, minute)); err != nil {
					t.Fatal(err)
				}
			}
			if gatewayPages(r) != 2 {
				t.Fatalf("%d pages for a start that never logged in, want 1 per channel", gatewayPages(r))
			}
			for _, m := range gatewayMessages(r) {
				if strings.Contains(m, "IB Gateway is logged out") || strings.Contains(m, "systemctl restart ti-gateway") {
					t.Errorf("a start line read as an IBC logout: %s", m)
				}
				if !strings.Contains(m, "IB Gateway: IBKR's servers treated as unreachable (login status unknown)") || strings.Contains(m, "is logged in but") {
					t.Errorf("a start with no completed login is not titled login status unknown: %s", m)
				}
			}
		})
	}
}

// IBC's own logout after a completed login keeps the logged-out page.
func TestALogoutAfterACompletedLoginKeepsTheLogoutRemedy(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(9, 0), ibcStarting), stamp(tuesday(9, 2), ibcCompleted), stamp(tuesday(9, 30), ibcLoggedOut))
	dir := t.TempDir()
	for _, minute := range []int{0, 5, 10} {
		if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, minute)); err != nil {
			t.Fatal(err)
		}
	}
	msgs := gatewayMessages(r)
	if len(msgs) != 2 {
		t.Fatalf("%d pages, want 1 per channel", len(msgs))
	}
	for _, m := range msgs {
		if !strings.Contains(m, "IB Gateway is logged out") {
			t.Errorf("IBC's logout lost the logged-out title: %s", m)
		}
	}
}

// A refusal arriving during the detection grace of an incident the adapter
// opened earlier is newer than the incident's start: the page must not date
// the logout from that start.
func TestARefusalDuringTheGraceIsNotDatedFromTheIncidentStart(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(1, 0), ibcCompleted))
	g.adapter(stamp(tuesday(10, 0), linkLost))
	dir := t.TempDir()
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(13, 5)); err != nil {
		t.Fatal(err)
	}
	g.ibc(stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(13, 13), ibcRefused))
	for _, minute := range []int{13, 15} {
		if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(13, minute)); err != nil {
			t.Fatal(err)
		}
	}
	msgs := gatewayMessages(r)
	if len(msgs) == 0 {
		t.Fatal("no Gateway page was sent")
	}
	since := tuesday(13, 5).UTC().Format(time.RFC3339)
	for _, m := range msgs {
		if !strings.Contains(m, "IB Gateway is logged out") {
			t.Errorf("a refusal during the grace lost the logged-out title: %s", m)
		}
		if !strings.Contains(m, "observed since about "+since) {
			t.Errorf("the page does not give the first-observed time: %s", m)
		}
	}
}

// After the clock steps back across a scheduled IBKR window, a firing whose
// systemd sample failed and that has no reminder due keeps the outage open,
// and it keeps reminding until a completed login newer than its start
// (docs/manual/server.md, "After a clock step"; ADR 0019, "Alerting").
func TestAClockStepAcrossAWindowWithAFailedSampleKeepsTheOutageOpen(t *testing.T) {
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(9, 0), ibcRefused))
	path := filepath.Join(t.TempDir(), "host-gateway.json")
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	windows, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["Tue"],"start":"11:10","end":"11:30","zone":"America/New_York"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	policy := &pagingPolicy{schedule: windows, after: 0}
	n := &policyRecorder{channel: "ntfy"}
	fire := func(at time.Time, sampleErr error) hostGateway {
		t.Helper()
		err := gatewayStep(path, gatewayJournalChecker(g.path(), nil), func() (gatewayUnitSample, error) { return gatewayUnitSample{active: true}, sampleErr },
			"synthetic-host", sched, func() time.Time { return time.Time{} }, "", nil, []sender{n}, nil, func() time.Time { return at }, policy)
		if sampleErr == nil && err != nil {
			t.Fatal(err)
		}
		h, err := loadHostGateway(path)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	fire(tuesday(12, 0), nil)
	fire(tuesday(12, 10), nil)
	if loggedOutPages(n) != 1 {
		t.Fatalf("%d pages before the step, want 1", loggedOutPages(n))
	}
	failed := errors.New("synthetic systemctl failure")
	// The clock steps back to 11:00, before the window; the next firing has no
	// reminder due and its sample fails.
	for at := tuesday(11, 0); !at.After(tuesday(12, 20)); at = at.Add(5 * time.Minute) {
		if h := fire(at, failed); h.Since == nil {
			t.Fatalf("at %s: the outage closed with no completed login", at.Format("15:04"))
		}
	}
	if loggedOutPages(n) < 2 {
		t.Fatalf("%d pages, want reminders to continue after the step", loggedOutPages(n))
	}
	g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(9, 0), ibcRefused), stamp(tuesday(12, 21), ibcCompleted))
	if h := fire(tuesday(12, 25), nil); h.Since != nil {
		t.Fatalf("a completed login newer than the start did not close the outage: %v", h.Since)
	}
}

// A refused login inside a start cycle is IBC's own logout evidence: a later
// login screen of the same cycle keeps the logged-out page.
func TestARefusalInsideAStartCycleKeepsTheLogoutRemedy(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(9, 0), ibcStarting), stamp(tuesday(9, 1), ibcLoggedOut), stamp(tuesday(9, 2), ibcRefused), stamp(tuesday(9, 3), ibcLoggedOut))
	dir := t.TempDir()
	for _, minute := range []int{0, 5, 10} {
		if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, minute)); err != nil {
			t.Fatal(err)
		}
	}
	msgs := gatewayMessages(r)
	if len(msgs) != 2 {
		t.Fatalf("%d pages, want 1 per channel", len(msgs))
	}
	for _, m := range msgs {
		if !strings.Contains(m, "IB Gateway is logged out") {
			t.Errorf("a refusal in this start cycle lost the logged-out title: %s", m)
		}
	}
}

// A start line as IBC's newest event is an outage: an unreadable adapter
// journal must not suppress its page, and the firing still fails
// (docs/manual/server.md, "The Gateway is logged out").
func TestGatewayAdapterReadFailureDoesNotSuppressAStartOutage(t *testing.T) {
	for _, newest := range []string{ibcStarting, "host gateway-start[1]: gateway-start: cannot start IBC: synthetic failure"} {
		for _, failure := range []string{"fail", "malformed"} {
			t.Run(failure, func(t *testing.T) {
				g := newStandInGateway(t)
				start := tuesday(12, 0)
				g.ibc(stamp(start.Add(-2*time.Hour), ibcCompleted), stamp(start.Add(-time.Hour), newest))
				if failure == "malformed" {
					g.adapter("not-a-time " + linkLost)
				} else {
					g.flag(failure+"-ti-adapter-boost.service", true)
				}
				p := &policyRecorder{channel: "ntfy"}
				path := filepath.Join(t.TempDir(), "gateway.json")
				for _, offset := range []time.Duration{0, 10 * time.Minute} {
					err := gatewayNoticeStepError(t, g, path, start.Add(offset), p, "ti-adapter-boost.service")
					if err == nil || !strings.Contains(err.Error(), "could not read") {
						t.Errorf("adapter read fault must fail the firing after deciding the outage: %v", err)
					}
				}
				if len(p.alerts) != 1 {
					t.Fatalf("start outage suppressed by an adapter read fault: %+v", p.alerts)
				}
			})
		}
	}
}
