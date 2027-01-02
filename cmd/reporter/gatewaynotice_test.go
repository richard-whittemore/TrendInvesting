package main

// Gateway invariant (docs/manual/server.md, "The Gateway is logged out" and
// "Gateway healer"; ADR 0019, "Alerting"):
// (a) IBC logout or refused login keeps today's logged-out alert regardless of adapters.
// (b) Link evidence with IBC logged in uses the same key with IBKR-unreachable wording.
// (c) An adapter stop never resolves an IBC-established outage.
// (e) An adapter journal read failure never suppresses an IBC-established outage.
// (f) Older state files round-trip unchanged without the optional remedy flag.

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
	return gatewayStep(path, gatewayJournalChecker(g.path(), adapters), func() (gatewayUnitSample, error) {
		return gatewayUnitSample{active: true}, nil
	}, "synthetic", sched, nil, "", nil, []sender{recorder}, nil, func() time.Time { return at }, nil)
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
			for _, text := range []string{"Gateway healer", "only when an adapter stops at the end of a scheduled window", "inside a scheduled IBKR window, wait", "over three hours", "1100/2110", "give them the healer's row"} {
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
			if err != nil || h.Since != nil || h.IBKRUnreachable || len(h.Keys) != 0 {
				t.Fatalf("restoration did not resolve the same incident: %+v %v", h, err)
			}
		})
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

func TestGatewayLegacyStateRoundTripsWithoutUnreachableFlag(t *testing.T) {
	const raw = `{"keys":["ntfy:gateway-logged-out:synthetic"],"sent":{"ntfy:gateway-logged-out:synthetic":"2024-01-02T17:00:00Z"},"repeats":{"ntfy:gateway-logged-out:synthetic":2},"baselines":{"ntfy":"2024-01-02T16:00:00Z"},"logged_out_since":"2024-01-02T16:50:00Z","resolving":true,"restarts":7,"baseline":4,"quiet":1,"start_failing":true,"restart_only":true,"held_in_maintenance_until":"2024-01-02T18:00:00Z","session_notified_through":"2024-01-02T17:00:00Z","session_notices":[{"at":"2024-01-02T17:00:00Z","resolving":true}]}`
	path := filepath.Join(t.TempDir(), "gateway.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := loadHostGateway(path)
	if err != nil {
		t.Fatal(err)
	}
	if h.IBKRUnreachable {
		t.Fatal("legacy state inferred an unreachable notice without evidence")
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
			if key == "ibkr_unreachable" {
				continue
			}
			if _, ok := before[key]; !ok {
				t.Errorf("new state field %s (%q) absent from main's shape", field.Name, key)
			}
		}
	}
}

// Each firing reloads the same incident from disk. A missing loss line is
// neither recovery nor IBC logout (server.md, "The Gateway is logged out").
func TestGatewayUnreachableRemindersAfterJournalChange(t *testing.T) {
	start := tuesday(12, 0)
	login := stamp(start.Add(-5*time.Hour), ibcCompleted)
	loss := stamp(start.Add(-4*time.Hour), linkLost)
	for name, c := range map[string]struct {
		ibc, adapter []string
		logout       bool
	}{
		"adapter_start": {ibc: []string{login}, adapter: []string{stamp(start.Add(20*time.Minute), adapterStart)}},
		"rotation":      {ibc: []string{login}},
		"silent":        {},
		"ibc_rotated":   {adapter: []string{loss}},
		"ibc_logout":    {ibc: []string{login, stamp(start.Add(20*time.Minute), "host ibc[1]: LoginState is LOGGED_OUT")}, adapter: []string{loss}, logout: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.ibc(login)
			g.adapter(loss)
			path := filepath.Join(t.TempDir(), "gateway.json")
			p := &policyRecorder{channel: "ntfy"}
			fire := func(minutes int) {
				t.Helper()
				gatewayNoticeStep(t, g, path, start.Add(time.Duration(minutes)*time.Minute), p, "ti-adapter-boost.service")
			}
			fire(0)
			fire(10)
			if len(p.alerts) != 1 || !strings.HasSuffix(p.alerts[0].Title, "IBKR's servers are unreachable") {
				t.Fatalf("want one link-only page, got %+v", p.alerts)
			}
			g.ibc(c.ibc...)
			g.adapter(c.adapter...)
			fire(30)
			// IBC's logout after the guarded page is paged at once, under the
			// same incident; reminders then count from that page
			// (server.md, "The Gateway is logged out").
			pages, reminders := 1, []int{70, 130}
			if c.logout {
				pages, reminders = 2, []int{90, 150}
			}
			if h, err := loadHostGateway(path); err != nil || h.Since == nil || !h.Since.Equal(start) || h.IBKRUnreachable == c.logout || len(p.alerts) != pages {
				t.Fatalf("incident changed before reminder: %+v %v", h, err)
			}
			for i, minutes := range reminders {
				fire(minutes)
				if len(p.alerts) != pages+i+1 || p.alerts[pages+i].Key != p.alerts[0].Key {
					t.Fatalf("want reminder of the same incident at +%dm, got %+v", minutes, p.alerts)
				}
				a := p.alerts[pages+i]
				for channel, msg := range map[string]string{"full message": a.Body, "phone page": pushoverMessage(a)} {
					if c.logout {
						if a.Title != "synthetic: IB Gateway is logged out" || !strings.Contains(msg, "sudo systemctl restart ti-gateway") {
							t.Errorf("%s lost the IBC logout remedy: %s", channel, msg)
						}
					} else if !strings.Contains(msg, "Do not restart the Gateway or start the") || !strings.Contains(msg, "wait for the healer") ||
						!strings.Contains(msg, "tell the developer") || affirmativeRestart(msg) != "" || a.Title != p.alerts[0].Title {
						t.Errorf("%s lost the guarded remedy at +%dm: %s: %s", channel, minutes, a.Title, msg)
					}
				}
				if !c.logout && !strings.Contains(a.Body, linkLost) &&
					(strings.Contains(a.Body, "over three hours") || strings.Contains(a.Body, "are named in the check evidence")) {
					t.Errorf("reminder claims missing loss evidence: %s", a.Body)
				}
				if !c.logout && !strings.Contains(a.Body, linkLost) &&
					(!strings.Contains(a.Body, "The Gateway incident is still open.") || strings.Contains(a.Body, "has not been restored")) {
					t.Errorf("reminder without loss evidence must say only that the incident is open: %s", a.Body)
				}
				// Neither remedy should change when the remaining lines rotate away.
				g.ibc()
				g.adapter()
			}
		})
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

// An adapter start is not recovery evidence and not IBC logout evidence: after
// an IBKR-unreachable page, a start with no restoration, reconciliation or
// newer completed login leaves the incident open, and every later reminder,
// from a reporter that reloads its state from disk, keeps the refusal of a
// hand restart. Any unrestored loss, however young, keeps it; the logged-out
// remedy needs IBC's own logout evidence (docs/manual/server.md, "The Gateway
// is logged out"; ADR 0019, "Alerting").
func TestGatewayAdapterStartKeepsUnreachableRefusal(t *testing.T) {
	start := tuesday(12, 0)
	for name, after := range map[string][]string{
		"start":                 {stamp(start.Add(20*time.Minute), adapterStart)},
		"start_conn":            {stamp(start.Add(20*time.Minute), adapterStart), stamp(start.Add(21*time.Minute), adapterConn)},
		"start_conn_young_loss": {stamp(start.Add(20*time.Minute), adapterStart), stamp(start.Add(21*time.Minute), adapterConn), stamp(start.Add(22*time.Minute), linkLost)},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.ibc(stamp(start.Add(-5*time.Hour), ibcCompleted))
			lines := []string{stamp(start.Add(-4*time.Hour), adapterStart), stamp(start.Add(-3*time.Hour), linkLost)}
			g.adapter(lines...)
			p := &policyRecorder{channel: "ntfy"}
			path := filepath.Join(t.TempDir(), "gateway.json")
			gatewayNoticeStep(t, g, path, start, p, "ti-adapter-boost.service")
			gatewayNoticeStep(t, g, path, start.Add(10*time.Minute), p, "ti-adapter-boost.service")
			if len(p.alerts) != 1 || !strings.HasSuffix(p.alerts[0].Title, "IBKR's servers are unreachable") {
				t.Fatalf("setup: want one IBKR-unreachable page, got %+v", p.alerts)
			}
			g.adapter(append(lines, after...)...)
			for _, at := range []time.Time{start.Add(30 * time.Minute), start.Add(69 * time.Minute)} {
				gatewayNoticeStep(t, g, path, at, p, "ti-adapter-boost.service")
			}
			gatewayNoticeStep(t, g, path, start.Add(70*time.Minute), p, "ti-adapter-boost.service")
			h, err := loadHostGateway(path)
			if err != nil || h.Since == nil || len(p.alerts) != 2 || p.alerts[1].Key != p.alerts[0].Key {
				t.Fatalf("an adapter start closed or reshaped the incident: %+v %+v %v", h, p.alerts, err)
			}
			a := p.alerts[1]
			if a.Title != "synthetic: IB Gateway is logged in but IBKR's servers are unreachable" {
				t.Errorf("the reminder after an adapter start lost the IBKR-unreachable wording: %s", a.Title)
			}
			// The first page had a qualifying three-hour loss; the reminder,
			// held open with none, says only what is known.
			if !strings.Contains(p.alerts[0].Body, "for over three hours") {
				t.Errorf("the first page lost the three-hour sentence: %s", p.alerts[0].Body)
			}
			if strings.Contains(a.Body, "over three hours") || !strings.Contains(a.Body, "An adapter reports a lost IBKR link that has not been restored.") {
				t.Errorf("the reminder with no qualifying three-hour loss does not say only what is known: %s", a.Body)
			}
			for c, message := range map[string]string{"full message": a.Body, "Pushover page": pushoverMessage(a)} {
				refuse := strings.Index(message, "Do not restart the Gateway or start the")
				if refuse < 0 || !strings.Contains(message[refuse:], "tell the developer") {
					t.Errorf("%s does not refuse a hand restart: %s", c, message)
				}
				if m := affirmativeRestart(message); m != "" {
					t.Errorf("%s gives restart advice (%q): %s", c, m, message)
				}
				if restartProcedure.MatchString(message) {
					t.Errorf("%s points to the logged-out procedure: %s", c, message)
				}
				for _, text := range []string{"check the paper login", "login-failures", "has been logged out", "systemctl"} {
					if strings.Contains(message, text) {
						t.Errorf("%s gives the logged-out remedy %q: %s", c, text, message)
					}
				}
			}
			// Restoration still ends the incident as before.
			g.adapter(append(append(lines, after...), stamp(start.Add(71*time.Minute), linkUp))...)
			gatewayNoticeStep(t, g, path, start.Add(75*time.Minute), p, "ti-adapter-boost.service")
			if h, err := loadHostGateway(path); err != nil || h.Since != nil || len(h.Keys) != 0 {
				t.Fatalf("restoration did not resolve the incident: %+v %v", h, err)
			}
		})
	}
}

// A failing start with an adapter's unrestored loss refuses a hand restart in
// the full message and on the phone. A young loss leaves the incident
// restart-only, whose refusal wins over the link wording; a qualifying
// three-hour loss opens it from the journal, with the IBKR-unreachable title
// and its three-hour sentence (docs/manual/server.md, "The Gateway is logged
// out").
func TestGatewayRestartRuleOutageWithUnrestoredLossKeepsRefusal(t *testing.T) {
	const threeHours = "IBKR's servers have been unreachable from a logged-in Gateway for over three hours"
	for name, c := range map[string]struct {
		lossAge            time.Duration
		title, want, never string
	}{
		"young_loss":      {20 * time.Minute, "synthetic: IB Gateway: IBKR's servers treated as unreachable (login status unknown)", "Treat IBKR's servers as unreachable.", "over three hours"},
		"qualifying_loss": {4 * time.Hour, "synthetic: IB Gateway is logged in but IBKR's servers are unreachable", threeHours, "an adapter reports a lost IBKR link"},
	} {
		t.Run(name, func(t *testing.T) {
			start := tuesday(12, 0)
			g := newStandInGateway(t)
			g.ibc(stamp(start.Add(-5*time.Hour), ibcCompleted))
			g.adapter(stamp(start.Add(-5*time.Hour), adapterStart), stamp(start.Add(-c.lossAge), linkLost))
			sched, err := gatewayScheduleFrom(func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			p := &policyRecorder{channel: "ntfy"}
			path := filepath.Join(t.TempDir(), "gateway.json")
			restarts := 0
			for _, at := range []time.Time{start, start.Add(5 * time.Minute), start.Add(10 * time.Minute), start.Add(20 * time.Minute)} {
				if err := gatewayStep(path, gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"}), func() (gatewayUnitSample, error) {
					restarts += 4
					return gatewayUnitSample{restarts: restarts}, nil
				}, "synthetic", sched, nil, "", nil, []sender{p}, nil, func() time.Time { return at }, nil); err != nil {
					t.Fatal(err)
				}
			}
			if len(p.alerts) != 1 {
				t.Fatalf("want one page, got %+v", p.alerts)
			}
			a := p.alerts[0]
			if a.Title != c.title {
				t.Fatalf("a failing start with an unrestored loss lost the refusal title: %s", a.Title)
			}
			if !strings.Contains(a.Body, c.want) || strings.Contains(a.Body, c.never) {
				t.Fatalf("body wants %q and never %q: %s", c.want, c.never, a.Body)
			}
			for m, message := range map[string]string{"full message": a.Body, "Pushover page": pushoverMessage(a)} {
				if !strings.Contains(message, "Do not restart the Gateway or start") {
					t.Errorf("%s does not refuse a hand restart: %s", m, message)
				}
				if strings.Contains(message, "sudo systemctl restart") {
					t.Errorf("%s gives the logged-out restart: %s", m, message)
				}
			}
			if strings.Contains(pushoverMessage(a), "over three hours") {
				t.Errorf("the Pushover page claims three hours: %s", pushoverMessage(a))
			}
		})
	}
}

// unrestoredLoss reads through starts; only a restoration or reconciliation
// not dated ahead of the clock ends a loss (docs/manual/server.md, "The
// Gateway is logged out").
func TestUnrestoredLoss(t *testing.T) {
	now := tuesday(12, 0)
	loss, later := stamp(now.Add(-3*time.Hour), linkLost), stamp(now.Add(-time.Hour), linkLost)
	for name, c := range map[string]struct {
		lines []string
		want  string
	}{
		"start":            {[]string{loss, stamp(now.Add(-2*time.Hour), adapterStart)}, loss},
		"reconciled":       {[]string{loss, stamp(now.Add(-2*time.Hour), linkReconciled)}, ""},
		"reconciled_loss":  {[]string{loss, stamp(now.Add(-2*time.Hour), linkReconciled), later}, later},
		"restored":         {[]string{loss, stamp(now.Add(-2*time.Hour), linkUp)}, ""},
		"restored_ahead":   {[]string{loss, stamp(now.Add(gatewayLineAllowance+time.Minute), linkUp)}, loss},
		"reconciled_ahead": {[]string{loss, stamp(now.Add(gatewayLineAllowance+time.Minute), linkReconciled)}, loss},
	} {
		if got := unrestoredLoss(c.lines, now); got != c.want {
			t.Errorf("%s: unrestoredLoss = %q, want %q", name, got, c.want)
		}
	}
}
