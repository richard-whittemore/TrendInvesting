package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An IBKR-unreachable incident whose link is restored while the restart rule
// keeps it open reminds that the incident is still open and that the Gateway
// keeps failing to start. It keeps the guarded remedy in the full message and
// on the phone page and claims no unrestored loss (docs/manual/server.md,
// "The Gateway is logged out"; ADR 0019, "Alerting").
func TestGatewayRestoredLinkWithFailingStartKeepsIncidentOpenReminder(t *testing.T) {
	for name, restore := range map[string]string{"restoration": linkUp, "reconciliation": linkReconciled} {
		t.Run(name, func(t *testing.T) {
			start := tuesday(12, 0)
			g := newStandInGateway(t)
			g.ibc(stamp(start.Add(-5*time.Hour), ibcCompleted))
			lines := []string{stamp(start.Add(-4*time.Hour), adapterStart), stamp(start.Add(-3*time.Hour), linkLost)}
			g.adapter(lines...)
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
			fire(start.Add(10*time.Minute), 0)
			if len(p.alerts) != 1 || !strings.HasSuffix(p.alerts[0].Title, "IBKR's servers are unreachable") {
				t.Fatalf("setup: want one IBKR-unreachable page, got %+v", p.alerts)
			}
			if h, err := loadHostGateway(path); err != nil || h.Since == nil || !h.IBKRUnreachable {
				t.Fatalf("setup: the notice was not established: %+v %v", h, err)
			}
			// The link comes back while the unit keeps restarting.
			g.adapter(append(lines, stamp(start.Add(20*time.Minute), restore))...)
			fire(start.Add(30*time.Minute), 4)
			fire(start.Add(45*time.Minute), 4)
			fire(start.Add(70*time.Minute), 4)
			h, err := loadHostGateway(path)
			if err != nil || h.Since == nil || !h.StartFailing || !h.IBKRUnreachable {
				t.Fatalf("the failing start did not hold the incident open: %+v %v", h, err)
			}
			if len(p.alerts) != 2 || p.alerts[1].Key != p.alerts[0].Key {
				t.Fatalf("want one reminder of the same incident, got %+v", p.alerts)
			}
			a := p.alerts[1]
			if a.Title != p.alerts[0].Title {
				t.Errorf("the reminder lost the IBKR-unreachable title: %s", a.Title)
			}
			if !strings.Contains(a.Body, "The Gateway incident is still open.") || !strings.Contains(a.Body, "The Gateway keeps failing to start.") {
				t.Errorf("the reminder does not say the incident is open and the Gateway keeps failing to start: %s", a.Body)
			}
			for _, claim := range []string{"over three hours", "has not been restored", "An adapter reports", "are named in the check evidence"} {
				if strings.Contains(a.Body, claim) {
					t.Errorf("the reminder claims a loss (%q) that was restored: %s", claim, a.Body)
				}
			}
			for c, message := range map[string]string{"full message": a.Body, "Pushover page": pushoverMessage(a)} {
				refuse := strings.Index(message, "Do not restart the Gateway or start the")
				if refuse < 0 || !strings.Contains(message[refuse:], "tell the developer") {
					t.Errorf("%s does not refuse a hand restart: %s", c, message)
				}
				if m := affirmativeRestart(message); m != "" {
					t.Errorf("%s gives restart advice (%q): %s", c, m, message)
				}
			}
		})
	}
}
