package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The saved IBKR-unreachable remedy can come from a start line as well as from
// an adapter's lost link. A reminder that rests on it alone must not say IBKR
// reported its servers unreachable when the incident began with a start that
// never logged in (docs/manual/server.md, "The Gateway is logged out").
func TestASavedStartOriginRemedyDoesNotClaimAReportedLoss(t *testing.T) {
	start := tuesday(12, 0)
	g := newStandInGateway(t)
	g.ibc(stamp(start.Add(-2*time.Hour), ibcCompleted), stamp(start.Add(-time.Hour), "host gateway-start[1]: gateway-start: cannot start IBC: synthetic failure"))
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	p := &policyRecorder{channel: "ntfy"}
	path := filepath.Join(t.TempDir(), "gateway.json")
	restarts := 0
	fire := func(at time.Time, rise int) {
		t.Helper()
		restarts += rise
		if err := gatewayStep(path, gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"}), func() (gatewayUnitSample, error) {
			return gatewayUnitSample{active: true, restarts: restarts}, nil
		}, "synthetic", sched, nil, "", nil, []sender{p}, nil, func() time.Time { return at }, nil); err != nil {
			t.Fatal(err)
		}
	}
	fire(start, 0)
	fire(start.Add(10*time.Minute), 4)
	if len(p.alerts) != 1 || !strings.Contains(p.alerts[0].Title, "login status unknown") {
		t.Fatalf("setup: want one login-status-unknown page, got %+v", p.alerts)
	}
	// IBC logs in while the unit keeps restarting.
	g.ibc(stamp(start.Add(-2*time.Hour), ibcCompleted), stamp(start.Add(-time.Hour), "host gateway-start[1]: gateway-start: cannot start IBC: synthetic failure"), stamp(start.Add(20*time.Minute), ibcCompleted))
	fire(start.Add(30*time.Minute), 4)
	fire(start.Add(45*time.Minute), 4)
	fire(start.Add(75*time.Minute), 4)
	h, err := loadHostGateway(path)
	if err != nil || h.Since == nil || !h.StartFailing || !h.IBKRUnreachable {
		t.Fatalf("setup: the failing start did not hold the incident open: %+v %v", h, err)
	}
	if len(p.alerts) != 2 {
		t.Fatalf("setup: want one reminder, got %+v", p.alerts)
	}
	a := p.alerts[1]
	if strings.Contains(a.Body, "were reported unreachable earlier in it,") {
		t.Errorf("the reminder says IBKR reported its servers unreachable, which nothing in this incident did: %s", a.Body)
	}
	if !strings.Contains(a.Body, "treated as unreachable while the Gateway was starting") {
		t.Errorf("the reminder does not give the start-line origin of its remedy: %s", a.Body)
	}
}
