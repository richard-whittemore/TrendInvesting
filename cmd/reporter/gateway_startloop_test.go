package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The refusal a restart-only incident gives (docs/manual/server.md, "The
// Gateway is logged out").
const startLoopRefusal = "IBKR's servers treated as unreachable (login status unknown)"

// startLoop runs a standalone start loop (a silent journal since an old
// login): the rise is seen at 14:05 and pages at 14:16.
func startLoop(t *testing.T) (*relay, standInGateway, string) {
	t.Helper()
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(1, 0), ibcCompleted))
	dir := t.TempDir()
	g.unit(0, "active", "running")
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 0))
	for i, minute := range []int{5, 10, 16} {
		g.unit(10*(i+1), "activating", "start")
		_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, minute))
	}
	return r, g, dir
}

func gatewayMessages(r *relay) []string {
	var out []string
	for _, host := range []string{"ntfy.private.test", "incidents.test"} {
		for _, m := range r.to(host) {
			if !strings.Contains(m, `"event_action":"resolve"`) && strings.Contains(m, "IB Gateway") {
				out = append(out, m)
			}
		}
	}
	return out
}

func checkRefusals(t *testing.T, msgs []string) {
	t.Helper()
	if len(msgs) == 0 {
		t.Fatal("no Gateway page was sent")
	}
	for _, m := range msgs {
		if !strings.Contains(m, startLoopRefusal) || strings.Contains(m, "systemctl restart") || !strings.Contains(m, "ti-gateway-heal@ti-adapter-boost.service.service") {
			t.Errorf("a restart-only page does not refuse a hand restart: %s", m)
		}
	}
}

// Every first page of a standalone start loop refuses a hand restart.
func TestAStartLoopFirstPageRefusesAHandRestart(t *testing.T) {
	r, _, _ := startLoop(t)
	checkRefusals(t, gatewayMessages(r))
}

// A good sample after a refusal still refuses: a reminder after a firing that
// could not ask systemd never brings back the restart remedy.
func TestAGoodSampleAfterARefusalStillRefuses(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.ibc(stamp(tuesday(1, 0), ibcCompleted))
	dir := t.TempDir()
	g.unit(0, "active", "running")
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 0))
	g.unit(10, "activating", "start")
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 5))
	fail := filepath.Join(g.dir, "systemctl-fail")
	_ = os.WriteFile(fail, nil, 0o600)
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 16))
	_ = os.Remove(fail)
	before := len(gatewayMessages(r))
	g.unit(20, "activating", "start")
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(15, 20))
	msgs := gatewayMessages(r)
	if len(msgs) <= before {
		t.Fatal("no reminder after the good sample")
	}
	checkRefusals(t, msgs)
}

// Two quiet firings end the loop but never close the incident.
func TestTwoQuietFiringsLeaveARestartOnlyIncidentOpen(t *testing.T) {
	r, g, dir := startLoop(t)
	g.unit(30, "active", "running")
	for _, minute := range []int{20, 25, 30, 45} {
		_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, minute))
	}
	if resolvesOf(r) != 0 {
		t.Fatalf("%d resolves on quiet alone, want 0", resolvesOf(r))
	}
	before := len(gatewayMessages(r))
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(15, 20))
	msgs := gatewayMessages(r)
	if len(msgs) <= before {
		t.Fatal("no reminder after the loop went quiet")
	}
	checkRefusals(t, msgs)
	// A completed login at or after the start then resolves it.
	g.ibc(stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(15, 22), ibcCompleted))
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(15, 25))
	if resolvesOf(r) != 1 {
		t.Fatalf("%d resolves after a completed login newer than the start, want 1", resolvesOf(r))
	}
}

// An IBC refusal on a quiet-ended start loop hands the incident to the
// logout's handling and its page goes at once, not at the old incident's
// reminder time.
func TestAnIBCRefusalOnAQuietEndedLoopPagesAtOnce(t *testing.T) {
	r, g, dir := startLoop(t)
	g.unit(30, "active", "running")
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 20))
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 25))
	g.ibc(stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(14, 28), ibcRefused))
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 30))
	msgs := gatewayMessages(r)
	logout := 0
	for _, m := range msgs {
		if strings.Contains(m, "IB Gateway is logged out") && strings.Contains(m, "systemctl restart ti-gateway") {
			logout++
		}
	}
	if logout != 2 {
		t.Fatalf("%d logout pages at the refusal's first firing, want one per channel: %q", logout, msgs)
	}
}

// Recovery evidence older than the logout observation that took over a
// quiet-ended loop cannot resolve it once the logout's lines rotate away.
func TestRecoveryBeforeAHandedOverLogoutDoesNotResolveIt(t *testing.T) {
	r, g, dir := startLoop(t)
	g.unit(30, "active", "running")
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 20))
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 25))
	g.adapter(stamp(tuesday(14, 27), linkReconciled))
	g.ibc(stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(14, 28), ibcRefused))
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 30))
	g.ibc() // the refusal rotates away; the reconciliation at 14:27 remains
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 35))
	if resolvesOf(r) != 0 {
		t.Fatalf("%d resolves from a reconciliation older than the logout, want 0", resolvesOf(r))
	}
}

// The replay of a standalone start loop with real samples: every page and
// reminder refuses, two quiet firings and a login dated ahead of the clock
// leave it open, and a renewed rise reminds the same incident, from its first
// start, on a channel that never took it.
func TestAStartLoopReminderAfterQuietStaysARefusal(t *testing.T) {
	g := newStandInGateway(t)
	g.ibc()
	start := tuesday(12, 0)
	path := filepath.Join(t.TempDir(), "gateway.json")
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	unit := gatewayUnitSample{active: true}
	p := &policyRecorder{channel: "ntfy"}
	senders := []sender{p}
	step := func(minutes int) {
		t.Helper()
		at := start.Add(time.Duration(minutes) * time.Minute)
		if err := gatewayStep(path, gatewayJournalChecker(g.path(), nil), func() (gatewayUnitSample, error) { return unit, nil },
			"synthetic", sched, nil, "", nil, senders, nil, func() time.Time { return at }, nil); err != nil {
			t.Fatal(err)
		}
	}
	refuses := func(a report.Alert) {
		t.Helper()
		if a.Title != "synthetic: IB Gateway: "+startLoopRefusal {
			t.Fatalf("title %q, want the refusal", a.Title)
		}
		for _, message := range []string{a.Body, pushoverMessage(a)} {
			if strings.Contains(message, "systemctl restart") || !strings.Contains(message, "Do not restart the Gateway") {
				t.Errorf("a restart-only page does not refuse a hand restart: %s", message)
			}
		}
	}
	step(-5) // the restart baseline
	unit = gatewayUnitSample{restarts: 3}
	step(0)
	step(10)
	step(70)
	if len(p.alerts) != 2 {
		t.Fatalf("want a page and a reminder, got %+v", p.alerts)
	}
	refuses(p.alerts[0])
	refuses(p.alerts[1])
	unit = gatewayUnitSample{restarts: 3, active: true}
	g.login(start.Add(3 * time.Hour))
	step(125)
	step(130)
	if len(p.alerts) != 3 || p.alerts[2].Key != p.alerts[0].Key {
		t.Fatalf("want a reminder of the same incident, got %+v", p.alerts)
	}
	refuses(p.alerts[2])
	fresh := &policyRecorder{channel: "github"}
	senders = append(senders, fresh)
	unit = gatewayUnitSample{restarts: 6}
	step(135)
	if len(fresh.alerts) != 1 || fresh.alerts[0].Key != p.alerts[0].Key {
		t.Fatalf("want the same incident on the fresh channel, got %+v", fresh.alerts)
	}
	refuses(fresh.alerts[0])
	if !strings.Contains(fresh.alerts[0].Body, "since about "+start.UTC().Format(time.RFC3339)) {
		t.Errorf("the renewed rise moved the incident's start: %s", fresh.alerts[0].Body)
	}
}

// handOverTransport stands in for the channels at the hand-over firing: with
// down set every send fails, and with snapshot set the Gateway state as saved
// before the first logout page is copied there (what a stop before delivery
// leaves).
type handOverTransport struct {
	*relay
	down     bool
	state    string
	snapshot string
}

func (h *handOverTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	if h.snapshot != "" && strings.Contains(fmt.Sprint(req.Header)+string(body), "IB Gateway is logged out") {
		if _, err := os.Stat(h.snapshot); os.IsNotExist(err) {
			if raw, err := os.ReadFile(h.state); err == nil {
				_ = os.WriteFile(h.snapshot, raw, 0o600)
			}
		}
	}
	if h.down {
		return &http.Response{StatusCode: http.StatusBadGateway, Status: "502 Bad Gateway", Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
	}
	return h.relay.RoundTrip(req)
}

// handOver runs a quiet-ended start loop to the IBC refusal at 14:30 through
// tr, then the next firing at 14:35 through a working relay, and returns the
// logout pages that firing sent.
func handOver(t *testing.T, tr func(r *relay, dir string) *handOverTransport, after func(dir string)) int {
	t.Helper()
	r, g, dir := startLoop(t)
	g.unit(30, "active", "running")
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 20))
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 25))
	g.ibc(stamp(tuesday(1, 0), ibcCompleted), stamp(tuesday(14, 28), ibcRefused))
	_ = gatewayRun(t, tr(r, dir), dir, g.path(), "boost", tuesday(14, 30))
	after(dir)
	before := logoutPages(r)
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 35))
	return logoutPages(r) - before
}

func logoutPages(r *relay) int {
	n := 0
	for _, m := range gatewayMessages(r) {
		if strings.Contains(m, "IB Gateway is logged out") && strings.Contains(m, "systemctl restart ti-gateway") {
			n++
		}
	}
	return n
}

// A hand-over whose every send fails pages at the next firing: the waived
// grace and escalation delay are not lost with the failed firing.
func TestAHandOverWhoseSendsFailPagesAtTheNextFiring(t *testing.T) {
	got := handOver(t, func(r *relay, _ string) *handOverTransport {
		return &handOverTransport{relay: r, down: true}
	}, func(string) {})
	if got != 2 {
		t.Fatalf("%d logout pages at the firing after a failed hand-over, want one per channel", got)
	}
}

// A stop after the hand-over is saved and before any delivery leaves a page
// the next firing sends at once.
func TestAStopAfterTheHandOverSavePagesAtTheNextFiring(t *testing.T) {
	var snapshot, state string
	got := handOver(t, func(r *relay, dir string) *handOverTransport {
		state, snapshot = filepath.Join(dir, "host-gateway.json"), filepath.Join(dir, "before-delivery.json")
		return &handOverTransport{relay: r, state: state, snapshot: snapshot}
	}, func(string) {
		raw, err := os.ReadFile(snapshot)
		if err != nil {
			t.Fatalf("no state was saved before the hand-over's delivery: %v", err)
		}
		if err := os.WriteFile(state, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if got != 2 {
		t.Fatalf("%d logout pages at the firing after a stop before delivery, want one per channel", got)
	}
}

// stepGateway runs gatewayStep at a firing of the given clock, with the
// unit sample, senders and paging policy the test sets, under the schedule
// sched. A firing in sendFaults must return its error (a failed send); any
// other firing's error fails the test.
type stepGateway struct {
	t       *testing.T
	g       standInGateway
	path    string
	sched   gatewaySchedule
	unit    gatewayUnitSample
	senders []sender
	policy  *pagingPolicy

	sendFaults []time.Time
}

func newStepGateway(t *testing.T, getenv func(string) string, senders ...sender) *stepGateway {
	t.Helper()
	sched, err := gatewayScheduleFrom(getenv)
	if err != nil {
		t.Fatal(err)
	}
	g := newStandInGateway(t)
	g.ibc()
	return &stepGateway{t: t, g: g, path: filepath.Join(t.TempDir(), "gateway.json"), sched: sched, senders: senders}
}

func (s *stepGateway) at(at time.Time) {
	s.t.Helper()
	unit := s.unit
	err := gatewayStep(s.path, gatewayJournalChecker(s.g.path(), nil), func() (gatewayUnitSample, error) { return unit, nil },
		"synthetic", s.sched, nil, "", nil, s.senders, nil, func() time.Time { return at }, s.policy)
	fault := slices.ContainsFunc(s.sendFaults, at.Equal)
	if err != nil && !fault {
		s.t.Fatalf("firing at %s: %v", at.Format("15:04"), err)
	}
	if err == nil && fault {
		s.t.Fatalf("firing at %s: want its failed send reported, got no error", at.Format("15:04"))
	}
}

// handOverAt runs a standalone start loop that ends quiet and is handed to
// the logout's handling by an IBC refusal two minutes before the firing at.
func (s *stepGateway) handOverAt(at time.Time) {
	s.t.Helper()
	start := at.Add(-25 * time.Minute)
	s.unit = gatewayUnitSample{active: true}
	s.at(start.Add(-5 * time.Minute)) // the restart baseline
	s.unit = gatewayUnitSample{restarts: 3}
	s.at(start)
	s.at(start.Add(10 * time.Minute))
	s.unit = gatewayUnitSample{restarts: 3, active: true}
	s.at(start.Add(15 * time.Minute))
	s.at(start.Add(20 * time.Minute))
	s.g.ibc(stamp(at.Add(-2*time.Minute), ibcRefused))
	s.at(at)
}

func logoutAlerts(p *policyRecorder) int {
	n := 0
	for _, a := range p.alerts {
		if strings.Contains(a.Title, "IB Gateway is logged out") {
			n++
		}
	}
	return n
}

// The hand-over waives only the grace counted from its own start: after a
// later restart window the page waits the ten minutes from the window's end
// again (docs/manual/server.md, "The Gateway is logged out").
func TestAHandOverDoesNotWaiveALaterRestartWindowsGrace(t *testing.T) {
	p := &policyRecorder{channel: "ntfy"}
	s := newStepGateway(t, func(string) string { return "" }, p)
	s.handOverAt(tuesday(22, 25))
	if logoutAlerts(p) != 1 {
		t.Fatalf("want the hand-over's page at once, got %+v", p.alerts)
	}
	// The nightly window runs 23:40 to 00:30; the reminder falls due inside it.
	for at := tuesday(22, 30); !at.After(tuesday(24, 45)); at = at.Add(5 * time.Minute) {
		before := logoutAlerts(p)
		s.at(at)
		if logoutAlerts(p) > before && at.After(tuesday(23, 30)) && at.Before(tuesday(24, 40)) {
			t.Fatalf("a logout page at %s, before the grace after the window's end (00:40)", at.Format("15:04"))
		}
	}
	if logoutAlerts(p) != 3 {
		t.Fatalf("want the page, a reminder before the window and one after its grace, got %+v", p.alerts)
	}
}

// After a reset wait that follows a hand-over the page waits the ten minutes
// from the reset night's end, the announced retry (docs/manual/server.md,
// "The retry is bounded").
func TestAHandOverDoesNotWaiveTheGraceAfterAResetNight(t *testing.T) {
	p := &policyRecorder{channel: "ntfy"}
	// The nightly restart is moved to the morning so no window touches the night.
	s := newStepGateway(t, func(name string) string {
		if name == "TI_GATEWAY_RESTART_TIME" {
			return "11:45 AM"
		}
		return ""
	}, p)
	s.handOverAt(tuesday(23, 3))
	if logoutAlerts(p) != 1 {
		t.Fatalf("want the hand-over's page at once, got %+v", p.alerts)
	}
	for at := tuesday(23, 8); !at.After(tuesday(25, 15)); at = at.Add(5 * time.Minute) {
		if at.Equal(tuesday(23, 53)) {
			s.g.ibc(stamp(tuesday(23, 1), ibcRefused), stamp(tuesday(23, 50), ibcRefused),
				stamp(tuesday(23, 50), "host gateway-start[1]: gateway-start: reset wait: login refused at 23:50 ET inside IBKR's nightly reset hour; waiting 15m until 00:05 ET"))
		}
		before := logoutAlerts(p)
		s.at(at)
		if logoutAlerts(p) > before && at.After(tuesday(23, 50)) && at.Before(tuesday(25, 10)) {
			t.Fatalf("a logout page at %s, before the grace after the reset night's end (01:10)", at.Format("15:04"))
		}
	}
	if logoutAlerts(p) < 2 {
		t.Fatalf("no logout page after the reset night's grace: %+v", p.alerts)
	}
}

// failingOnce stands in for a channel whose first send fails.
type failingOnce struct {
	policyRecorder
	failed bool
}

func (f *failingOnce) send(a report.Alert, repeat int) error {
	if !f.failed {
		f.failed = true
		return fmt.Errorf("synthetic %s outage", f.channel)
	}
	return f.policyRecorder.send(a, repeat)
}

// The hand-over's own first page skips the escalation delay, and so does
// its retry after a failed send: Pushover goes at once, not thirty minutes
// after the hand-over (docs/manual/server.md, "The Gateway is logged out";
// alerts-and-dashboard.md, "Paging invariant").
func TestAHandOverPageAndItsRetrySkipTheEscalationDelay(t *testing.T) {
	t.Run("first page", func(t *testing.T) {
		n, p := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
		s := newStepGateway(t, func(string) string { return "" }, n, p)
		s.policy = &pagingPolicy{after: 30 * time.Minute}
		s.handOverAt(tuesday(18, 0))
		if logoutAlerts(p) != 1 || logoutAlerts(n) != 1 {
			t.Fatalf("want the hand-over's page on both channels at once, got ntfy %+v pushover %+v", n.alerts, p.alerts)
		}
	})
	t.Run("retry", func(t *testing.T) {
		n := &policyRecorder{channel: "ntfy"}
		p := &failingOnce{policyRecorder: policyRecorder{channel: "pushover"}}
		s := newStepGateway(t, func(string) string { return "" }, n, p)
		s.policy, s.sendFaults = &pagingPolicy{after: 30 * time.Minute}, []time.Time{tuesday(18, 0)}
		// The start loop stays under the delay, so Pushover's first send is
		// the hand-over's page, and it fails.
		s.handOverAt(tuesday(18, 0))
		if !p.failed || logoutAlerts(&p.policyRecorder) != 0 {
			t.Fatalf("want the hand-over's Pushover send to fail, got %+v", p.alerts)
		}
		s.at(tuesday(18, 5))
		if logoutAlerts(&p.policyRecorder) != 1 {
			t.Fatalf("want the retry on Pushover at 18:05, without the delay, got %+v", p.alerts)
		}
	})
}

// scheduledWindow is a daily scheduled IBKR window from 19:00 to 20:00 ET.
func scheduledWindow(t *testing.T) report.IBKRSchedule {
	t.Helper()
	windows, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["daily"],"start":"19:00","end":"20:00","zone":"America/New_York"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	return windows
}

// pushoverAfterWindow runs s's firings every five minutes from from through
// 20:45, fails the test at any Pushover logout page between the window's
// start (19:00) and the end of the delay after it (20:30), and fails it if
// none goes at or after 20:30: the paging policy restarts the escalation
// clock at the window's end (alerts-and-dashboard.md, "Paging invariant").
func pushoverAfterWindow(t *testing.T, s *stepGateway, p *policyRecorder, from time.Time) {
	t.Helper()
	paged := false
	for at := from; !at.After(tuesday(20, 45)); at = at.Add(5 * time.Minute) {
		before := logoutAlerts(p)
		s.at(at)
		if logoutAlerts(p) == before {
			continue
		}
		if !at.Before(tuesday(19, 0)) && at.Before(tuesday(20, 30)) {
			t.Fatalf("a Pushover page at %s, before the delay after the window's end (20:30)", at.Format("15:04"))
		}
		if !at.Before(tuesday(20, 30)) {
			paged = true
		}
	}
	if !paged {
		t.Fatalf("no Pushover page at or after the window's end plus the delay (20:30): %+v", p.alerts)
	}
}

// A scheduled IBKR window that moves the escalation clock past the
// hand-over's start brings the escalation delay back: Pushover waits the
// delay from the window's end, as for any other outage, whether the window
// opens after the hand-over or the hand-over falls inside it. A Pushover
// already told at the hand-over is reminded only at the window's end plus
// the delay too (docs/manual/server.md, "The Gateway is logged out";
// alerts-and-dashboard.md, "Paging invariant").
func TestAHandOverDoesNotWaiveTheDelayAfterAScheduledWindow(t *testing.T) {
	for _, handOver := range []time.Time{tuesday(18, 0), tuesday(19, 30)} {
		t.Run(handOver.Format("15:04"), func(t *testing.T) {
			p := &policyRecorder{channel: "pushover"}
			s := newStepGateway(t, func(string) string { return "" }, &policyRecorder{channel: "ntfy"}, p)
			s.policy = &pagingPolicy{after: 30 * time.Minute, schedule: scheduledWindow(t)}
			s.handOverAt(handOver)
			pushoverAfterWindow(t, s, p, handOver.Add(5*time.Minute))
		})
	}
}

// A hand-over whose Pushover send fails just before a scheduled IBKR window
// keeps its waiver only until the window moves the escalation clock: the
// first Pushover then waits the delay from the window's end, not the
// window's end alone (docs/manual/server.md, "The Gateway is logged out";
// alerts-and-dashboard.md, "Paging invariant").
func TestAFailedHandOverSendThenAScheduledWindowWaitsTheDelay(t *testing.T) {
	n := &policyRecorder{channel: "ntfy"}
	p := &failingOnce{policyRecorder: policyRecorder{channel: "pushover"}}
	s := newStepGateway(t, func(string) string { return "" }, n, p)
	s.policy = &pagingPolicy{after: 30 * time.Minute, schedule: scheduledWindow(t)}
	s.sendFaults = []time.Time{tuesday(18, 55)}
	// The start loop stays under the delay, so Pushover's first send is the
	// hand-over's page at 18:55, and it fails; the next firing is inside the
	// window.
	s.handOverAt(tuesday(18, 55))
	if !p.failed || logoutAlerts(&p.policyRecorder) != 0 || logoutAlerts(n) != 1 {
		t.Fatalf("want the hand-over's page on ntfy and a failed Pushover send, got ntfy %+v pushover %+v", n.alerts, p.alerts)
	}
	pushoverAfterWindow(t, s, &p.policyRecorder, tuesday(19, 0))
	if logoutAlerts(&p.policyRecorder) != 1 {
		t.Fatalf("want one Pushover page after the window's delay, got %+v", p.alerts)
	}
}

// A login completed before the incident's start cannot close a start loop
// that ended within one firing interval: the refusal pages and reminds
// (docs/manual/server.md, "The Gateway is logged out").
func TestALoginBeforeTheStartCannotCloseAShortStartLoop(t *testing.T) {
	p := &policyRecorder{channel: "ntfy"}
	s := newStepGateway(t, func(string) string { return "" }, p)
	start := tuesday(12, 0)
	s.unit = gatewayUnitSample{active: true}
	s.at(start.Add(-5 * time.Minute))
	s.g.login(start.Add(-2 * time.Minute))
	s.unit = gatewayUnitSample{restarts: 3, active: true}
	for _, minutes := range []int{0, 5, 10, 15, 70} {
		s.at(start.Add(time.Duration(minutes) * time.Minute))
	}
	if len(p.alerts) != 2 {
		t.Fatalf("want the refusal page and its reminder, got %+v", p.alerts)
	}
	for _, a := range p.alerts {
		if a.Title != "synthetic: IB Gateway: "+startLoopRefusal {
			t.Fatalf("title %q, want the refusal", a.Title)
		}
	}
}
