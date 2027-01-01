package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// A new outage that is due its page while an earlier outage's resolution is
// still pending waits the full escalation delay, counted from its own start,
// before Pushover is paged off-session: resolution clears the incident's
// escalation clock, so the earlier outage's clock cannot escalate the new one
// at once (alerts-and-dashboard.md, "Paging invariant"; docs/manual/server.md,
// "The Gateway is logged out").
func TestGatewayOutageDuringAPendingResolutionWaitsItsOwnEscalationDelay(t *testing.T) {
	g, path, start := pagingGatewayFixture(t)
	g.ibc(stamp(start.Add(-time.Hour), ibcCompleted), stamp(start, ibcRefused))
	incidents := &gatewayIntentSender{policyRecorder: policyRecorder{channel: "incidents"}, fail: true}
	pushover := &policyRecorder{channel: "pushover"}
	step := func(minute int) {
		t.Helper()
		// A failed resolve fails its firing; every other firing must succeed.
		if err := pagingGatewayStep(t, g, path, start.Add(time.Duration(minute)*time.Minute), incidents, pushover); err != nil && minute != 40 {
			t.Fatalf("firing at +%d min: %v", minute, err)
		}
	}
	for minute := 0; minute <= 35; minute += 5 {
		step(minute)
	}
	if len(pushover.alerts) != 1 {
		t.Fatalf("first outage: %d Pushover pages, want 1 after its escalation delay", len(pushover.alerts))
	}
	// The Gateway logs in; the incidents channel refuses the resolution, so it
	// stays pending.
	g.ibc(stamp(start.Add(-time.Hour), ibcCompleted), stamp(start, ibcRefused), stamp(start.Add(37*time.Minute), ibcCompleted))
	step(40)
	if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), `"resolving":true`) {
		t.Fatalf("resolution not pending after the failed resolve: %s (%v)", raw, err)
	}
	// A new outage, first seen at +45: its grace ends at +55, and its
	// escalation delay of 30 minutes at +75.
	g.ibc(stamp(start.Add(-time.Hour), ibcCompleted), stamp(start, ibcRefused), stamp(start.Add(37*time.Minute), ibcCompleted), stamp(start.Add(42*time.Minute), ibcRefused))
	before := len(incidents.alerts)
	for minute := 45; minute <= 70; minute += 5 {
		step(minute)
		if len(pushover.alerts) != 1 {
			t.Fatalf("new outage paged Pushover at +%d min, before its own escalation delay (the earlier outage's clock escalated it)", minute)
		}
	}
	if len(incidents.alerts) == before {
		t.Fatal("the new outage was never paged on the incidents channel after its grace")
	}
	step(75)
	if len(pushover.alerts) != 2 {
		t.Fatalf("new outage: %d Pushover pages at its escalation delay, want 2 (a page is never withheld past due)", len(pushover.alerts))
	}
}

// The same holds when the resolution is pending because the channel that can
// close the incident is set aside: that channel keeps its record of the
// recovered outage, which then stands for the new one, but the new outage's
// escalation clock is its own start, so Pushover waits its full delay
// off-session (alerts-and-dashboard.md, "Paging invariant": a recovery clears
// the clock; "How an issue closes").
func TestGatewayOutageWhileAResolvingChannelIsSetAsideWaitsItsOwnEscalationDelay(t *testing.T) {
	g, path, start := pagingGatewayFixture(t)
	g.ibc(stamp(start.Add(-time.Hour), ibcCompleted), stamp(start, ibcRefused))
	issues := &gatewayIntentSender{policyRecorder: policyRecorder{channel: issuesChannel}}
	pushover := &policyRecorder{channel: "pushover"}
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	aside := []channelFault{{channel: issuesChannel}}
	step := func(minute int, setAside bool) {
		t.Helper()
		senders, faults := []sender{issues, pushover}, []channelFault(nil)
		if setAside {
			senders, faults = []sender{pushover}, aside
		}
		at := start.Add(time.Duration(minute) * time.Minute)
		if err := gatewayStep(path, gatewayJournalChecker(g.path(), nil), func() (gatewayUnitSample, error) { return gatewayUnitSample{active: true}, nil }, "synthetic", sched, nil, "", nil, senders, faults, func() time.Time { return at }, &pagingPolicy{after: 30 * time.Minute}); err != nil {
			t.Fatalf("firing at +%d min: %v", minute, err)
		}
	}
	for minute := 0; minute <= 35; minute += 5 {
		step(minute, false)
	}
	if len(issues.alerts) == 0 || len(pushover.alerts) != 1 {
		t.Fatalf("first outage: %d issue pages and %d Pushover pages, want at least 1 and exactly 1", len(issues.alerts), len(pushover.alerts))
	}
	// The Gateway logs in while the issue tracker is set aside, so its close
	// stays pending.
	g.ibc(stamp(start.Add(-time.Hour), ibcCompleted), stamp(start, ibcRefused), stamp(start.Add(37*time.Minute), ibcCompleted))
	step(40, true)
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), `"resolving":true`) {
		t.Fatalf("resolution not pending with the issue tracker set aside: %s (%v)", raw, err)
	}
	if strings.Contains(string(raw), `escalation|`) {
		t.Fatalf("the recovered outage's escalation clock survived its resolution: %s", raw)
	}
	// A new outage, first seen at +45: its grace ends at +55, and its
	// escalation delay of 30 minutes at +75.
	g.ibc(stamp(start.Add(-time.Hour), ibcCompleted), stamp(start, ibcRefused), stamp(start.Add(37*time.Minute), ibcCompleted), stamp(start.Add(42*time.Minute), ibcRefused))
	for minute := 45; minute <= 70; minute += 5 {
		step(minute, true)
		if len(pushover.alerts) != 1 {
			t.Fatalf("new outage paged Pushover at +%d min, before its own escalation delay (the recovered outage's clock escalated it)", minute)
		}
	}
	if len(issues.resolutions) != 0 {
		t.Fatalf("the set-aside issue tracker was asked to resolve: %v", issues.resolutions)
	}
	step(75, true)
	if len(pushover.alerts) != 2 {
		t.Fatalf("new outage: %d Pushover pages at its escalation delay, want 2 (a page is never withheld past due)", len(pushover.alerts))
	}
}
