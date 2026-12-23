package main

// Gateway invariant (docs/manual/server.md, "The Gateway is logged out" and
// "Gateway healer"; ADR 0019, "Alerting"):
// (a) IBC logout or refused login keeps today's logged-out alert regardless of adapters.
// (b) Link evidence with IBC logged in uses the same key with IBKR-unreachable wording.
// (c) An adapter stop never resolves an IBC-established outage.
// (d) An adapter start cannot turn a link outage into a logout reminder.
// (e) An adapter journal read failure never suppresses an IBC-established outage.
// (f) The existing state-file shape round-trips unchanged, with no new keys.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The unreachable remedy must not refer the owner to a restart procedure
// (docs/manual/alerts-and-dashboard.md, "Pushover details").
var restartProcedure = regexp.MustCompile(`(?i)server\.md|the Gateway is logged out|follow[^.]*(Gateway healer|server manual)`)

// affirmativeRestart finds a Gateway restart or adapter start the message
// gives once its own refusal is taken out, so a later sentence cannot undo
// the refusal (server.md, "The Gateway is logged out").
func affirmativeRestart(message string) string {
	message = strings.NewReplacer(
		"Do not restart the Gateway or start the adapters yourself.", "",
		"Do not restart the Gateway or start the affected adapters yourself.", "",
	).Replace(message)
	return regexp.MustCompile(`(?i)\b(re)?start (the |its |that |this )?(affected )?(Boost's |the Traditional IRA's |IRA's )?(IB )?(Gateway|adapters?|ti-adapter\S*|ti-gateway\S*)\b|\bsystemctl\b[^.;]*\b(re)?start\b`).FindString(message)
}

func TestAffirmativeRestartAfterRefusal(t *testing.T) {
	refusal := "Do not restart the Gateway or start the adapters yourself. Read the healer journal."
	if m := affirmativeRestart(refusal); m != "" {
		t.Fatalf("the refusal alone reads as restart advice: %q", m)
	}
	for _, advice := range []string{"Restart the Gateway by hand.", "Then start the adapter.", "Then restart its Gateway.", "Start its adapter.", "Restart this Gateway.", "Start Boost's adapter.", "Restart ti-gateway@trad-ira.", "sudo systemctl --job-mode=fail restart ti-gateway.service"} {
		if affirmativeRestart(refusal+" "+advice) == "" {
			t.Errorf("accepted %q after the refusal", advice)
		}
	}
}

func gatewayNoticeStep(t *testing.T, g standInGateway, path string, at time.Time, recorder *policyRecorder, adapters ...string) {
	t.Helper()
	if err := gatewayNoticeStepError(t, g, path, at, recorder, adapters...); err != nil {
		t.Fatal(err)
	}
}

func gatewayNoticeStepError(t *testing.T, g standInGateway, path string, at time.Time, recorder *policyRecorder, adapters ...string) error {
	t.Helper()
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	sample := gatewayUnitSampler(filepath.Join(g.dir, "systemctl"))
	return gatewayStep(path, gatewayJournalChecker(g.path(), adapters), sample, "synthetic", sched, nil, "", nil, []sender{recorder}, nil, func() time.Time { return at }, nil)
}

func TestGatewayIBCLogoutAlwaysKeepsLoggedOutAlert(t *testing.T) {
	start := tuesday(12, 0)
	for _, event := range []string{"host ibc[1]: LoginState is LOGGED_OUT", ibcRefused} {
		for name, lines := range map[string][]string{
			"silent":       nil,
			"lost":         {stamp(start.Add(-4*time.Hour), linkLost)},
			"restored":     {stamp(start, linkUp)},
			"reconciled":   {stamp(start, linkReconciled)},
			"read failure": nil,
		} {
			t.Run(event+"/"+name, func(t *testing.T) {
				g := newStandInGateway(t)
				g.ibc(stamp(start.Add(-5*time.Hour), ibcCompleted), stamp(start.Add(-time.Hour), event))
				g.adapter(lines...)
				g.flag("fail-ti-adapter-boost.service", name == "read failure")
				p := &policyRecorder{channel: "ntfy"}
				path := filepath.Join(t.TempDir(), "gateway.json")
				for _, at := range []time.Time{start, start.Add(10 * time.Minute)} {
					err := gatewayNoticeStepError(t, g, path, at, p, "ti-adapter-boost.service")
					if (err != nil) != (name == "read failure") {
						t.Fatalf("adapter read failure must fail the firing after deciding the outage: %v", err)
					}
				}
				if len(p.alerts) != 1 {
					t.Fatalf("delivered %d alerts, want one IBC-established outage", len(p.alerts))
				}
				a := p.alerts[0]
				prefix, evidence, ok := strings.Cut(a.Body, "The check said: ")
				if !ok || prefix == "" {
					t.Fatalf("missing logged-out check text: %s", a.Body)
				}
				evidence, _, ok = strings.Cut(evidence, " Remedy (")
				want := report.GatewayLoggedOutAlert("synthetic", start, start.Add(10*time.Minute), evidence)
				if !ok || !reflect.DeepEqual(a, want) || !strings.Contains(evidence, event) {
					t.Fatalf("IBC outage changed today's logged-out alert: %+v", a)
				}
			})
		}
	}
}

func TestGatewayIBKRUnreachableKeepsIncidentAndTiming(t *testing.T) {
	for _, code := range []string{"1100", "2110"} {
		t.Run(code, func(t *testing.T) {
			g := newStandInGateway(t)
			start := tuesday(12, 0)
			g.ibc(stamp(start.Add(-5*time.Hour), ibcCompleted))
			g.adapter(stamp(start.Add(-3*time.Hour), strings.ReplaceAll(linkLost, "2110", code)))
			p := &policyRecorder{channel: "ntfy"}
			path := filepath.Join(t.TempDir(), "gateway.json")
			for _, offset := range []time.Duration{-time.Second, 0, 9 * time.Minute} {
				gatewayNoticeStep(t, g, path, start.Add(offset), p, "ti-adapter-boost.service")
				if len(p.alerts) != 0 {
					t.Fatal("link evidence changed the three-hour or ten-minute grace")
				}
			}
			gatewayNoticeStep(t, g, path, start.Add(10*time.Minute), p, "ti-adapter-boost.service")
			if len(p.alerts) != 1 {
				t.Fatalf("delivered %d alerts, want one", len(p.alerts))
			}
			a := p.alerts[0]
			if a.Title != "synthetic: IB Gateway is logged in but IBKR's servers are unreachable" {
				t.Fatalf("wrong link-only title: %s", a.Title)
			}
			want := report.GatewayLoggedOutAlert("synthetic", start, start.Add(10*time.Minute), "")
			metadata := a
			metadata.Title, metadata.Body = want.Title, want.Body
			if !reflect.DeepEqual(metadata, want) {
				t.Fatalf("wording changed alert identity or routing: %+v", a)
			}
			for _, text := range []string{"Gateway healer", "only if an adapter exits", "inside a scheduled IBKR window, wait", "over three hours", "1100/2110", "give them the healer's row"} {
				if !strings.Contains(a.Body, text) {
					t.Errorf("missing %q in remedy: %s", text, a.Body)
				}
			}
			// The notice fails closed unconditionally: no check the owner can
			// run by hand yet shows that the healer is not on its way to its
			// own adapter start or that no adapter is handing an order over,
			// so every message and page refuses a hand restart before
			// anything else, reads the healer's journal for diagnosis only,
			// waits for the healer inside a window and otherwise stops for
			// the developer; a healer stand-down row is never a pointer to
			// a procedure with restart steps (server.md, "The Gateway is
			// logged out").
			instance := gatewayTarget{instance: "trad-ira"}.present(a)
			if !strings.Contains(a.Body, "(`journalctl -u ti-gateway-heal@ti-adapter-boost.service.service`)") {
				t.Errorf("joint message lacks the quoted healer journal command: %s", a.Body)
			}
			if !strings.Contains(instance.Body, "(`journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service`)") || strings.Contains(instance.Body, "heal@*") {
				t.Errorf("instance message lacks its own healer journal command: %s", instance.Body)
			}
			for _, c := range []struct{ name, message, journal string }{
				{"joint full message", a.Body, "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service"},
				{"joint Pushover page", pushoverMessage(a), "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service"},
				{"instance full message", instance.Body, "journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service"},
				{"instance Pushover page", pushoverMessage(instance), "journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service"},
			} {
				refuse := strings.Index(c.message, "Do not restart the Gateway or start the")
				if refuse < 0 || !strings.Contains(c.message[refuse:], "tell the developer") || !strings.Contains(c.message[refuse:], "give them the healer's row") {
					t.Fatalf("%s does not refuse a hand restart and stop for the developer: %s", c.name, c.message)
				}
				for _, later := range []string{c.journal, "inside a", "wait for the healer", "therwise", "tell the developer"} {
					if i := strings.Index(c.message, later); i < refuse {
						t.Errorf("%s gives %q before the refusal: %s", c.name, later, c.message)
					}
				}
				if m := affirmativeRestart(c.message); m != "" {
					t.Errorf("%s gives restart advice after the refusal (%q): %s", c.name, m, c.message)
				}
				if restartProcedure.MatchString(c.message) {
					t.Errorf("%s still points to the healer's procedure: %s", c.name, c.message)
				}
				if strings.Contains(c.message, "heal@*") || strings.Contains(c.message, "ti-gateway-heal@ti-adapter-boost.service.service") != (c.name[:5] == "joint") {
					t.Errorf("%s reads another Gateway's healer: %s", c.name, c.message)
				}
				for _, restart := range []string{"systemctl restart", "systemctl start", "restart by hand only after", "restart only after", "hand-over check showing", "reset-failed", "vetoed", "approve"} {
					if strings.Contains(c.message, restart) {
						t.Errorf("%s still gives a hand restart (%q): %s", c.name, restart, c.message)
					}
				}
				if n := utf8.RuneCountInString(c.message); strings.Contains(c.name, "Pushover") && n > pushoverMessageLimit {
					t.Errorf("%s is %d characters, over Pushover's %d", c.name, n, pushoverMessageLimit)
				}
			}
			for _, text := range []string{"check the paper login", "login-failures", "let the scheduled window finish", "restarts the Gateway automatically", "has been logged out"} {
				if strings.Contains(a.Body, text) {
					t.Errorf("link-only notice gives logout remedy %q", text)
				}
			}
			gatewayNoticeStep(t, g, path, start.Add(69*time.Minute), p, "ti-adapter-boost.service")
			if len(p.alerts) != 1 {
				t.Fatal("reminded before the existing hourly interval")
			}
			gatewayNoticeStep(t, g, path, start.Add(70*time.Minute), p, "ti-adapter-boost.service")
			if len(p.alerts) != 2 || p.alerts[1].Key != a.Key {
				t.Fatal("reminder changed incident")
			}
			g.adapter(stamp(start.Add(71*time.Minute), linkUp))
			gatewayNoticeStep(t, g, path, start.Add(75*time.Minute), p, "ti-adapter-boost.service")
			h, err := loadHostGateway(path)
			if err != nil || h.Since != nil || len(h.Keys) != 0 {
				t.Fatalf("restoration did not resolve the same incident: %+v %v", h, err)
			}
		})
	}
}

func checkUnknownGatewayNotice(t *testing.T, a report.Alert) {
	t.Helper()
	if !strings.Contains(a.Body, "The journals do not establish the current cause") ||
		strings.Contains(a.Body, "from a logged-in Gateway") || strings.Contains(a.Body, "logged in") || strings.Contains(a.Body, "logged out") {
		t.Errorf("unsupported diagnosis: %s", a.Body)
	}
	checkGatewayRefusal(t, a, "synthetic: IB Gateway: IBKR's servers treated as unreachable (login status unknown)")
}

func checkGatewayRefusal(t *testing.T, a report.Alert, title string) {
	t.Helper()
	if strings.Contains(a.Body, "restarts the Gateway when the window ends") ||
		!strings.Contains(a.Body, "may restart") || !strings.Contains(a.Body, "only if an adapter exits") ||
		!strings.Contains(a.Body, "code 3 and the restart remedy") || !strings.Contains(a.Body, "safety gates pass") {
		t.Errorf("healer restart must depend on a qualifying adapter exit and the safety gates: %s", a.Body)
	}
	for name, message := range map[string]string{"full message": a.Title + "\n\n" + a.Body, "Pushover page": pushoverMessage(a)} {
		if !strings.HasPrefix(message, title+"\n\n") {
			t.Errorf("%s title = %q, want %q", name, strings.SplitN(message, "\n", 2)[0], title)
		}
		if !strings.Contains(message, "Do not restart the Gateway or start the") || !strings.Contains(message, "stop and tell the developer") {
			t.Errorf("%s lost the refusal or developer instruction: %s", name, message)
		}
		if advice := affirmativeRestart(message); advice != "" || restartProcedure.MatchString(message) {
			t.Errorf("%s gives restart advice (%q) or points to a restart procedure", name, advice)
		}
	}
}

func TestGatewayUnknownLoginNotice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refused bool
	}{
		{"silent IBC with link loss", false},
		{"refused login rotated away", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandInGateway(t)
			start := tuesday(12, 0)
			p := &policyRecorder{channel: "ntfy"}
			path := filepath.Join(t.TempDir(), "gateway.json")
			step := func(minutes int) {
				t.Helper()
				gatewayNoticeStep(t, g, path, start.Add(time.Duration(minutes)*time.Minute), p, "ti-adapter-boost.service")
			}
			if tc.refused {
				g.ibc(stamp(start.Add(-time.Hour), ibcRefused))
				g.adapter()
			} else {
				g.ibc()
				g.adapter(stamp(start.Add(-3*time.Hour), linkLost))
			}
			step(0)
			step(9)
			if len(p.alerts) != 0 {
				t.Fatal("paged before grace ended")
			}
			step(10)
			if len(p.alerts) != 1 || p.alerts[0].Key != report.GatewayKey("synthetic") {
				t.Fatalf("expected one Gateway incident, got %+v", p.alerts)
			}
			if tc.refused {
				if p.alerts[0].Title != "synthetic: IB Gateway is logged out" {
					t.Fatalf("expected a logged-out page, got %q", p.alerts[0].Title)
				}
				g.ibc()
			} else {
				checkUnknownGatewayNotice(t, p.alerts[0])
			}
			step(69)
			if len(p.alerts) != 1 {
				t.Fatal("reminded before the hourly deadline")
			}
			step(70)
			if len(p.alerts) != 2 || p.alerts[1].Key != p.alerts[0].Key {
				t.Fatalf("expected a reminder for the same incident, got %+v", p.alerts)
			}
			checkUnknownGatewayNotice(t, p.alerts[1])
		})
	}
}

func TestGatewayIBKRUnreachableReminderAfterAdapterStart(t *testing.T) {
	g := newStandInGateway(t)
	start := tuesday(12, 0)
	g.login(start.Add(-5 * time.Hour))
	loss := stamp(start.Add(-3*time.Hour), linkLost)
	g.adapter(loss)
	p := &policyRecorder{channel: "ntfy"}
	path := filepath.Join(t.TempDir(), "gateway.json")
	step := func(minutes int) {
		t.Helper()
		gatewayNoticeStep(t, g, path, start.Add(time.Duration(minutes)*time.Minute), p, "ti-adapter-boost.service")
	}
	step(0)
	step(10)
	if len(p.alerts) != 1 || !strings.Contains(p.alerts[0].Title, "IBKR's servers are unreachable") {
		t.Fatalf("expected one IBKR-unreachable page, got %+v", p.alerts)
	}

	g.adapter(loss, stamp(start.Add(11*time.Minute), adapterStart))
	step(15)
	if len(p.alerts) != 1 {
		t.Fatal("adapter start caused an early page")
	}
	for i, minute := range []int{70, 130} {
		if i == 1 {
			g.ibc() // Even the old login has rotated away.
			g.adapter()
		}
		step(minute)
		if len(p.alerts) != i+2 || p.alerts[i+1].Key != p.alerts[0].Key {
			t.Fatalf("expected a reminder for the same incident at minute %d, got %+v", minute, p.alerts)
		}
		checkUnknownGatewayNotice(t, p.alerts[i+1])
	}

	g.ibc(stamp(start.Add(131*time.Minute), ibcRefused))
	step(190)
	if len(p.alerts) != 4 || p.alerts[3].Key != p.alerts[0].Key || p.alerts[3].Title != "synthetic: IB Gateway is logged out" {
		t.Fatalf("a refused login must supersede the unreachable wording on the same incident: %+v", p.alerts)
	}
	a := p.alerts[3]
	chronology := "The Gateway outage was first observed at " + start.UTC().Format(time.RFC3339) + " (checked at " + start.Add(190*time.Minute).UTC().Format(time.RFC3339) + ")"
	if !strings.HasPrefix(a.Body, chronology) || strings.Contains(a.Body, "has been logged out") || !strings.Contains(a.Body, stamp(start.Add(131*time.Minute), ibcRefused)) {
		t.Errorf("reminder must distinguish the outage start from the later refusal: %s", a.Body)
	}
	for _, message := range []string{a.Body, pushoverMessage(a)} {
		if !strings.Contains(message, "sudo systemctl restart ti-gateway") {
			t.Errorf("IBC refusal lost the restart remedy: %s", message)
		}
	}
}

func TestGatewayReminderAfterFailingStartCloses(t *testing.T) {
	g := newStandInGateway(t)
	g.ibc()
	start := tuesday(12, 0)
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	step := func(minutes int) {
		t.Helper()
		gatewayNoticeStep(t, g, path, start.Add(time.Duration(minutes)*time.Minute), p)
	}
	step(-5) // Establish the restart baseline.
	g.unit(3, "activating", "start")
	step(0)
	step(10)
	if len(p.alerts) != 1 || !strings.Contains(p.alerts[0].Body, "keeps failing to start") {
		t.Fatalf("expected a failing-start page, got %+v", p.alerts)
	}
	step(70)
	if len(p.alerts) != 2 || p.alerts[1].Key != p.alerts[0].Key || p.alerts[1].Title != "synthetic: IB Gateway is logged out" {
		t.Fatalf("expected a standalone failing-start reminder, got %+v", p.alerts)
	}
	for _, message := range []string{p.alerts[1].Body, pushoverMessage(p.alerts[1])} {
		if !strings.Contains(message, "sudo systemctl restart ti-gateway") {
			t.Errorf("standalone failing-start reminder lost its restart remedy: %s", message)
		}
	}

	// Two quiet firings end the start loop, but a login ahead of the clock
	// cannot close the incident (server.md, "The Gateway is logged out").
	g.unit(3, "active", "running")
	g.login(start.Add(3 * time.Hour))
	step(125)
	step(130)
	if len(p.alerts) != 3 || p.alerts[2].Key != p.alerts[0].Key {
		t.Fatalf("expected a reminder for the same incident, got %+v", p.alerts)
	}
	checkUnknownGatewayNotice(t, p.alerts[2])
}

func TestGatewayFailingStartWithLossWithoutTrustedLogin(t *testing.T) {
	start := tuesday(12, 0)
	for name, lines := range map[string][]string{
		"silent IBC":         nil,
		"future-dated login": {stamp(start.Add(time.Hour), ibcCompleted)},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.ibc(lines...)
			loss := stamp(start.Add(-3*time.Hour), linkLost)
			g.adapter(loss)
			path := filepath.Join(t.TempDir(), "gateway.json")
			p := &policyRecorder{channel: "ntfy"}
			gatewayNoticeStep(t, g, path, start.Add(-5*time.Minute), p, "ti-adapter-boost.service")
			g.unit(3, "activating", "start")
			for _, at := range []time.Time{start, start.Add(10 * time.Minute)} {
				gatewayNoticeStep(t, g, path, at, p, "ti-adapter-boost.service")
			}
			if len(p.alerts) != 1 {
				t.Fatalf("expected one link outage page, got %+v", p.alerts)
			}
			a := p.alerts[0]
			checkUnknownGatewayNotice(t, a)
			for _, want := range []string{"keeps failing to start", "no trustworthy IBC login evidence", loss} {
				if !strings.Contains(a.Body, want) {
					t.Errorf("missing %q in check evidence: %s", want, a.Body)
				}
			}
		})
	}
}

func TestGatewayFailingStartWithLinkLossWithoutReceipt(t *testing.T) {
	const title = "synthetic: IB Gateway is logged in but IBKR's servers are unreachable"
	for _, name := range []string{"first page", "lost receipt"} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			start := tuesday(12, 0)
			g.login(start.Add(-5 * time.Hour))
			g.adapter(stamp(start.Add(-3*time.Hour), linkLost))
			path := filepath.Join(t.TempDir(), "gateway.json")
			p := &policyRecorder{channel: "ntfy"}
			step := func(minutes int) {
				t.Helper()
				gatewayNoticeStep(t, g, path, start.Add(time.Duration(minutes)*time.Minute), p, "ti-adapter-boost.service")
			}
			step(-5)
			if name == "lost receipt" {
				step(0)
				step(10)
				if len(p.alerts) != 1 {
					t.Fatalf("expected one link outage page, got %+v", p.alerts)
				}
				checkGatewayRefusal(t, p.alerts[0], title)
				// Simulate a stop after ntfy accepted the page but before the
				// receipt was saved. Keep the outage and its clocks intact.
				h, err := loadHostGateway(path)
				key := channelKey(p.name(), p.alerts[0].Key)
				if err != nil || len(h.Keys) != 1 || h.Keys[0] != key || h.Sent[key].IsZero() {
					t.Fatalf("missing delivery receipt: %+v, %v", h, err)
				}
				h.Keys = nil
				delete(h.Sent, key)
				raw, err := json.Marshal(h)
				if err != nil {
					t.Fatal(err)
				}
				if err := writeAtomic(path, raw); err != nil {
					t.Fatal(err)
				}
			} else {
				g.unit(3, "activating", "start")
				step(0)
			}
			before := len(p.alerts)
			g.unit(3, "activating", "start")
			step(15)
			if len(p.alerts) != before+1 || !strings.Contains(p.alerts[before].Body, "keeps failing to start") {
				t.Fatalf("expected a page with current start evidence, got %+v", p.alerts)
			}
			checkGatewayRefusal(t, p.alerts[before], title)
		})
	}
}

func TestGatewayFailingStartDuringLinkOutage(t *testing.T) {
	g := newStandInGateway(t)
	start := tuesday(12, 0)
	g.login(start.Add(-5 * time.Hour))
	g.adapter(stamp(start.Add(-3*time.Hour), linkLost))
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	for _, at := range []time.Time{start, start.Add(10 * time.Minute)} {
		gatewayNoticeStep(t, g, path, at, p, "ti-adapter-boost.service")
	}
	if len(p.alerts) != 1 || p.alerts[0].Title != "synthetic: IB Gateway is logged in but IBKR's servers are unreachable" {
		t.Fatalf("expected a link outage, got %+v", p.alerts)
	}

	// Each firing reloads the same incident from disk. A start loop is
	// evidence, not an IBC logout (server.md, "The Gateway is logged out").
	g.unit(3, "activating", "start")
	gatewayNoticeStep(t, g, path, start.Add(65*time.Minute), p, "ti-adapter-boost.service")
	h, err := loadHostGateway(path)
	if err != nil || !h.StartFailing || h.RestartOnly || len(p.alerts) != 1 {
		t.Fatalf("expected a saved start failure on the link incident: %+v, %v", h, err)
	}
	for i, minute := range []int{70, 130} {
		if i == 1 {
			g.login(start.Add(129 * time.Minute)) // A newer login outdates the loss.
		}
		at := start.Add(time.Duration(minute) * time.Minute)
		gatewayNoticeStep(t, g, path, at, p, "ti-adapter-boost.service")
		if len(p.alerts) != i+2 || p.alerts[i+1].Key != p.alerts[0].Key {
			t.Fatalf("expected a reminder for the same incident at minute %d, got %+v", minute, p.alerts)
		}
		a := p.alerts[i+1]
		if i == 0 {
			checkGatewayRefusal(t, a, p.alerts[0].Title)
		} else {
			checkUnknownGatewayNotice(t, a)
		}
		chronology := "The Gateway outage has been observed since about " + start.UTC().Format(time.RFC3339) + " (checked at " + at.UTC().Format(time.RFC3339) + ")"
		if !strings.Contains(a.Body, chronology) || strings.Contains(a.Body, "has been logged out") {
			t.Errorf("reminder must date the shared outage: %s", a.Body)
		}
		_, evidence, ok := strings.Cut(a.Body, "The check said: ")
		if !ok || !strings.Contains(evidence, "keeps failing to start") || strings.Contains(evidence, "logged in") || strings.Contains(evidence, linkLost) != (i == 0) {
			t.Errorf("wrong start or link evidence at minute %d: %s", minute, evidence)
		}
	}
}

func TestGatewaySavedFailingStartWithoutSystemctl(t *testing.T) {
	g := newStandInGateway(t)
	start := tuesday(12, 0)
	g.login(start.Add(-5 * time.Hour))
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	step := func(minutes int) {
		t.Helper()
		gatewayNoticeStep(t, g, path, start.Add(time.Duration(minutes)*time.Minute), p, "ti-adapter-boost.service")
	}
	step(-5)
	g.unit(3, "activating", "start")
	step(0)
	step(10)
	if len(p.alerts) != 1 || !strings.Contains(p.alerts[0].Body, "sudo systemctl restart ti-gateway") || !strings.Contains(pushoverMessage(p.alerts[0]), "sudo systemctl restart ti-gateway") {
		t.Fatalf("standalone start failure lost its restart remedy: %+v", p.alerts)
	}
	// A link loss joins the open start loop; from then on the journals'
	// evidence keeps the refusal (server.md, "The Gateway is logged out").
	g.adapter(stamp(start.Add(-3*time.Hour), linkLost))
	g.flag("systemctl-fail", true)
	err := gatewayNoticeStepError(t, g, path, start.Add(70*time.Minute), p, "ti-adapter-boost.service")
	if err == nil || !strings.Contains(err.Error(), "could not ask systemd") {
		t.Fatalf("expected systemd sample failure, got %v", err)
	}
	if len(p.alerts) != 2 || p.alerts[1].Key != p.alerts[0].Key || !strings.Contains(p.alerts[1].Body, "systemd could not be asked at this firing") {
		t.Fatalf("expected a reminder with the sample failure: %+v", p.alerts)
	}
	g.flag("systemctl-fail", false)
	step(130)
	if len(p.alerts) != 3 || p.alerts[2].Key != p.alerts[0].Key {
		t.Fatalf("expected the same incident after systemd returned: %+v", p.alerts)
	}
	for _, a := range p.alerts[1:] {
		checkGatewayRefusal(t, a, "synthetic: IB Gateway is logged in but IBKR's servers are unreachable")
	}
	g.unit(3, "active", "running")
	step(135)
	step(140)
	h, err := loadHostGateway(path)
	if err != nil || h.Since == nil || !h.Since.Equal(start) || h.StartFailing {
		t.Fatalf("quiet alone cannot resolve an unreachable outage: %+v, %v", h, err)
	}
	g.login(start.Add(141 * time.Minute))
	step(145)
	if h, err := loadHostGateway(path); err != nil || h.Since != nil {
		t.Fatalf("new login did not resolve the outage: %+v, %v", h, err)
	}
}

func TestGatewayAdapterStopPreservesIBCOutage(t *testing.T) {
	TestPagingLogoutCannotResolveWhenAdapterStops(t)
}

func TestGatewayAdapterReadFailureDoesNotSuppressIBCOutage(t *testing.T) {
	for _, failure := range []string{"fail", "noaccess", "malformed"} {
		t.Run(failure, func(t *testing.T) {
			g := newStandInGateway(t)
			start := tuesday(12, 0)
			g.ibc(stamp(start.Add(-time.Hour), ibcRefused))
			if failure == "malformed" {
				g.adapter("not-a-time " + linkLost)
			} else {
				g.flag(failure+"-ti-adapter-boost.service", true)
			}
			g.write("ti-adapter@synthetic.service", stamp(start, linkUp))
			p := &policyRecorder{channel: "ntfy"}
			path := filepath.Join(t.TempDir(), "gateway.json")
			for _, offset := range []time.Duration{0, 10 * time.Minute} {
				err := gatewayNoticeStepError(t, g, path, start.Add(offset), p, "ti-adapter-boost.service", "ti-adapter@synthetic.service")
				if err == nil || !strings.Contains(err.Error(), "could not read") {
					t.Errorf("adapter read fault must fail the firing after deciding the outage: %v", err)
				}
			}
			if len(p.alerts) != 1 || p.alerts[0].Title != "synthetic: IB Gateway is logged out" {
				t.Fatalf("IBC outage suppressed: %+v", p.alerts)
			}
			if !strings.Contains(p.alerts[0].Body, "could not read") || !strings.Contains(p.alerts[0].Body, "ti-adapter-boost.service") {
				t.Fatalf("adapter read failure missing from alert: %s", p.alerts[0].Body)
			}
			calls, err := os.ReadFile(filepath.Join(g.dir, "argv"))
			if err != nil || !strings.Contains(string(calls), "-u ti-adapter@synthetic.service") {
				t.Fatalf("failed adapter prevented reading the next: %s %v", calls, err)
			}
			g.ibc(stamp(start.Add(-time.Hour), ibcCompleted))
			if _, err := gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"})(start); err == nil {
				t.Fatal("without IBC outage, unreadable adapter must still fail closed")
			}
		})
	}
}

func TestGatewayMainStateShapeRoundTripsUnchanged(t *testing.T) {
	const raw = `{"keys":["ntfy:gateway-logged-out:synthetic"],"sent":{"ntfy:gateway-logged-out:synthetic":"2024-01-02T17:00:00Z"},"repeats":{"ntfy:gateway-logged-out:synthetic":2},"baselines":{"ntfy":"2024-01-02T16:00:00Z"},"logged_out_since":"2024-01-02T16:50:00Z","resolving":true,"restarts":7,"baseline":4,"quiet":1,"start_failing":true,"restart_only":true,"held_in_maintenance_until":"2024-01-02T18:00:00Z","session_notified_through":"2024-01-02T17:00:00Z","session_notices":[{"at":"2024-01-02T17:00:00Z","resolving":true}]}`
	path := filepath.Join(t.TempDir(), "gateway.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := loadHostGateway(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var before, after map[string]any
	if err := json.Unmarshal([]byte(raw), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(got, &after); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("main's state changed on round trip: %s", got)
	}
	for _, typ := range []reflect.Type{reflect.TypeFor[hostGateway](), reflect.TypeFor[delivered]()} {
		for field := range typ.Fields() {
			if field.Anonymous {
				continue
			}
			key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if _, ok := before[key]; !ok {
				t.Errorf("new state field %s (%q) absent from main's shape", field.Name, key)
			}
		}
	}
}

func TestGatewayLinkNoticeNamesOnlyAffectedAccounts(t *testing.T) {
	g := newStandInGateway(t)
	start := tuesday(12, 0)
	g.ibc(stamp(start.Add(-5*time.Hour), ibcCompleted))
	g.adapter(stamp(start.Add(-4*time.Hour), linkLost))
	g.write("ti-adapter@trad-ira.service", stamp(start, linkReconciled))
	p := &policyRecorder{channel: "ntfy"}
	path := filepath.Join(t.TempDir(), "gateway.json")
	gatewayNoticeStep(t, g, path, start, p, "ti-adapter-boost.service", "ti-adapter@trad-ira.service")
	gatewayNoticeStep(t, g, path, start.Add(10*time.Minute), p, "ti-adapter-boost.service", "ti-adapter@trad-ira.service")
	if len(p.alerts) != 1 {
		t.Fatalf("want one page, got %+v", p.alerts)
	}
	body := p.alerts[0].Body
	if !strings.Contains(body, "ti-adapter-boost.service") || !strings.Contains(body, "Other accounts' trading status is not established by this check") || strings.Contains(body, "every account") || strings.Contains(body, "Nothing reaches IBKR") {
		t.Fatalf("link-only notice overstates affected accounts: %s", body)
	}
}

func TestGatewayAdapterReadFaultFailsDuringMaintenance(t *testing.T) {
	g := newStandInGateway(t)
	start := tuesday(12, 0)
	g.ibc(stamp(start.Add(-time.Hour), ibcRefused))
	g.adapter("not-a-time " + linkLost)
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	p := &policyRecorder{channel: "ntfy"}
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.json")
	err = gatewayStep(path, gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"}), func() (gatewayUnitSample, error) {
		return gatewayUnitSample{active: true}, nil
	}, "synthetic", sched, func() time.Time { return start.Add(time.Hour) }, filepath.Join(dir, "units.json"), nil, []sender{p}, nil, func() time.Time { return start }, nil)
	if err == nil || !strings.Contains(err.Error(), "could not read") {
		t.Errorf("maintenance swallowed adapter read fault: %v", err)
	}
	h, loadErr := loadHostGateway(path)
	if loadErr != nil || h.Since == nil || len(p.alerts) != 0 {
		t.Errorf("maintenance must retain outage without delivery: %+v %+v %v", h, p.alerts, loadErr)
	}
}

// A completed login dated ahead of the clock is not trusted as recovery, so it
// cannot establish a login either: with sustained link loss the page takes the
// unknown-cause title, never "logged in" (server.md, "The Gateway is logged out").
func TestGatewayLoginDatedAheadIsUnknownLogin(t *testing.T) {
	g := newStandInGateway(t)
	start := tuesday(12, 0)
	g.ibc(stamp(start.Add(3*time.Hour), ibcCompleted))
	g.adapter(stamp(start.Add(-3*time.Hour), linkLost))
	p := &policyRecorder{channel: "ntfy"}
	path := filepath.Join(t.TempDir(), "gateway.json")
	for _, minutes := range []int{0, 10} {
		gatewayNoticeStep(t, g, path, start.Add(time.Duration(minutes)*time.Minute), p, "ti-adapter-boost.service")
	}
	if len(p.alerts) != 1 {
		t.Fatalf("expected one Gateway page, got %+v", p.alerts)
	}
	checkUnknownGatewayNotice(t, p.alerts[0])
}

// The start script's start lines are start evidence, not logout evidence: a
// start loop during a link outage keeps the refusal on the first page and on
// every reminder (server.md, "The Gateway is logged out").
func TestGatewayStartLinesDuringLinkLossKeepRefusal(t *testing.T) {
	const cannotStart = "host gateway-start[1]: gateway-start: cannot start IBC: synthetic failure"
	start := tuesday(12, 0)
	for _, startLine := range []string{ibcStarting, cannotStart} {
		for _, name := range []string{"first page", "reminder"} {
			t.Run(startLine+"/"+name, func(t *testing.T) {
				g := newStandInGateway(t)
				g.login(start.Add(-5 * time.Hour))
				g.adapter(stamp(start.Add(-3*time.Hour), linkLost))
				path := filepath.Join(t.TempDir(), "gateway.json")
				p := &policyRecorder{channel: "ntfy"}
				step := func(minutes int) {
					t.Helper()
					gatewayNoticeStep(t, g, path, start.Add(time.Duration(minutes)*time.Minute), p, "ti-adapter-boost.service")
				}
				step(-5)
				if name == "first page" {
					g.ibc(stamp(start.Add(-5*time.Hour), ibcCompleted), stamp(start.Add(-time.Minute), startLine))
					g.unit(3, "activating", "start")
					step(0)
					step(10)
				} else {
					step(0)
					step(10)
					g.ibc(stamp(start.Add(-5*time.Hour), ibcCompleted), stamp(start.Add(60*time.Minute), startLine), stamp(start.Add(64*time.Minute), startLine))
					g.unit(3, "activating", "start")
					step(65)
					step(70)
				}
				if len(p.alerts) == 0 {
					t.Fatal("expected a page")
				}
				a := p.alerts[len(p.alerts)-1]
				if name == "reminder" && (len(p.alerts) != 2 || a.Key != p.alerts[0].Key) {
					t.Fatalf("expected a reminder for the same incident, got %+v", p.alerts)
				}
				checkUnknownGatewayNotice(t, a)
				if !strings.Contains(a.Body, startLine) || !strings.Contains(a.Body, linkLost) {
					t.Errorf("check evidence lost the start or link line: %s", a.Body)
				}
			})
		}
	}
}

// A refused login, a LOGGED_OUT state outside a start cycle, or stopped login
// retries are logout evidence, and keep the logged-out remedy during a start
// loop with link loss; LOGGED_OUT after a start is IBC's login screen
// (server.md, "The Gateway is logged out").
func TestGatewayLogoutEvidenceDuringStartLoop(t *testing.T) {
	const loggedOut = "host ibc[1]: LoginState is LOGGED_OUT"
	start := tuesday(12, 0)
	for name, tail := range map[string][]string{
		"refused":            {stamp(start.Add(-2*time.Minute), ibcStarting), stamp(start.Add(-time.Minute), ibcRefused)},
		"retries stopped":    {stamp(start.Add(-2*time.Minute), ibcStarting), stamp(start.Add(-time.Minute), ibcStopped)},
		"logged out":         {stamp(start.Add(-time.Minute), loggedOut)},
		"start-cycle logout": {stamp(start.Add(-2*time.Minute), ibcStarting), stamp(start.Add(-time.Minute), loggedOut)},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.login(start.Add(-5 * time.Hour))
			g.adapter(stamp(start.Add(-3*time.Hour), linkLost))
			path := filepath.Join(t.TempDir(), "gateway.json")
			p := &policyRecorder{channel: "ntfy"}
			gatewayNoticeStep(t, g, path, start.Add(-5*time.Minute), p, "ti-adapter-boost.service")
			g.ibc(append([]string{stamp(start.Add(-5*time.Hour), ibcCompleted)}, tail...)...)
			g.unit(3, "activating", "start")
			for _, at := range []time.Time{start, start.Add(10 * time.Minute)} {
				gatewayNoticeStep(t, g, path, at, p, "ti-adapter-boost.service")
			}
			if len(p.alerts) != 1 {
				t.Fatalf("expected one page, got %+v", p.alerts)
			}
			a := p.alerts[0]
			if name == "start-cycle logout" {
				checkUnknownGatewayNotice(t, a)
				return
			}
			if a.Title != "synthetic: IB Gateway is logged out" || !strings.Contains(a.Body, "sudo systemctl restart ti-gateway") {
				t.Errorf("logout evidence must keep the logged-out remedy: %+v", a)
			}
		})
	}
}

// Any unresolved adapter link loss, however young, keeps the refusal on a
// failing start: the loss may be IBKR's, not the Gateway's (server.md, "The
// Gateway is logged out").
func TestGatewayFailingStartWithYoungLinkLoss(t *testing.T) {
	start := tuesday(12, 0)
	for _, name := range []string{"first page", "reload"} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.login(start.Add(-5 * time.Hour))
			g.adapter(stamp(start.Add(-30*time.Minute), linkLost))
			path := filepath.Join(t.TempDir(), "gateway.json")
			p := &policyRecorder{channel: "ntfy"}
			gatewayNoticeStep(t, g, path, start.Add(-5*time.Minute), p, "ti-adapter-boost.service")
			g.unit(3, "activating", "start")
			gatewayNoticeStep(t, g, path, start, p, "ti-adapter-boost.service")
			if name == "reload" {
				if h, err := loadHostGateway(path); err != nil || !h.RestartOnly {
					t.Fatalf("expected an outage the restart rule opened alone: %+v, %v", h, err)
				}
				g.unit(3, "activating", "start")
			}
			gatewayNoticeStep(t, g, path, start.Add(10*time.Minute), p, "ti-adapter-boost.service")
			if len(p.alerts) != 1 {
				t.Fatalf("expected one page, got %+v", p.alerts)
			}
			checkUnknownGatewayNotice(t, p.alerts[0])
			if !strings.Contains(p.alerts[0].Body, linkLost) {
				t.Errorf("check evidence must name the unresolved loss: %s", p.alerts[0].Body)
			}
		})
	}
}
