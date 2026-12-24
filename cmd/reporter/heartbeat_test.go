package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The outside heartbeat seam: at the end of a healthy firing the
// reporter pings a Healthchecks-style endpoint off this server, whose own
// missed-ping alert pages the owner when the server, the timer or the
// reporter stops (ADR 0019, "Alerting": a heartbeat checked from outside the
// system). The endpoint here is a stand-in that records every request.

// standInEndpoint serves ntfy posts and heartbeat pings on one server, in the
// order they arrive.
type standInEndpoint struct {
	mu         sync.Mutex
	events     []string
	pingStatus int
	ntfyStatus int
	pings      []*http.Request
	pingBodies []string
}

func newStandInEndpoint(t *testing.T) (*standInEndpoint, *httptest.Server) {
	t.Helper()
	e := &standInEndpoint{pingStatus: http.StatusOK, ntfyStatus: http.StatusOK}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		defer e.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/ping/") {
			e.events = append(e.events, "ping")
			e.pings = append(e.pings, r.Clone(r.Context()))
			e.pingBodies = append(e.pingBodies, string(body))
			w.WriteHeader(e.pingStatus)
			return
		}
		e.events = append(e.events, "ntfy")
		w.WriteHeader(e.ntfyStatus)
	}))
	t.Cleanup(server.Close)
	return e, server
}

func (e *standInEndpoint) count(kind string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, k := range e.events {
		if k == kind {
			n++
		}
	}
	return n
}

const heartbeatPath = "/ping/9f1c2a3b-secret-uuid"

// writeRefusalJournal raises a one-shot alert without an open Halted incident
// (alerts-and-dashboard.md, "Maintenance windows").
func writeRefusalJournal(t *testing.T, dir string) string {
	t.Helper()
	return writeRun(t, dir, haltedEntries(t)[:4])
}

func heartbeatRun(t *testing.T, server *httptest.Server, dir string, extra map[string]string, out io.Writer) error {
	t.Helper()
	environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath}
	for k, v := range extra {
		environment[k] = v
	}
	args := []string{"-journal", writeRefusalJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy"}
	return run(args, env(environment), func() time.Time { return t0.Add(time.Hour) }, out, server.Client())
}

func TestOpenHaltWithholdsHeartbeatWithAndWithoutMaintenance(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	path := writeJournal(t, t.TempDir())
	at := t0.Add(time.Hour)
	for _, window := range []bool{false, true} {
		if window {
			at = at.Add(5 * time.Minute)
			openWindow(t, dir, at, at.Add(10*time.Minute))
		}
		pings, err := unitsStateFiring(t, r, dir, systemd, at, "", "-journal", path)
		if err != nil {
			t.Fatal(err)
		}
		if pings != 0 {
			t.Errorf("maintenance=%t: sent %d pings with an open halt", window, pings)
		}
	}
}

func TestHeartbeatWaitsForCurrentCapitalSafetyIncidentsToClear(t *testing.T) {
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	openWindow(t, dir, at, at.Add(15*time.Minute))
	order := filepath.Join(dir, "paper.log")
	writeEntriesLog(t, order, paperEntries(t, false))
	episode := filepath.Join(dir, "pending.json.incomplete-read")
	writeEpisode(t, episode, t0, "")
	stale := writeRun(t, t.TempDir(), haltedEntries(t)[:3])
	if err := os.Chtimes(stale, t0.AddDate(0, 0, -7), t0.AddDate(0, 0, -7)); err != nil {
		t.Fatal(err)
	}
	for name, flags := range map[string][]string{
		"standing reconciliation": {"-journal", writeRun(t, t.TempDir(), pendingCashEntries(t))},
		"lost journal heartbeat":  {"-journal", stale},
		"incomplete reading":      {"-incomplete-read", episode},
		"overdue order":           {"-journal", order, "-ack-within", "10m"},
	} {
		t.Run(name, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			state := t.TempDir()
			systemd := newStandInSystemd(t)
			for i := range 2 {
				pings, err := unitsStateFiring(t, r, state, systemd, at.Add(time.Duration(i)*5*time.Minute), "", flags...)
				if err != nil {
					t.Fatal(err)
				}
				if pings != 0 {
					t.Errorf("firing %d sent %d pings while the incident was open", i, pings)
				}
			}
			if pings, err := unitsStateFiring(t, r, state, systemd, at.Add(10*time.Minute), ""); err != nil || pings != 1 {
				t.Errorf("after recovery got %d pings, %v", pings, err)
			}
		})
	}
}

func TestHeartbeatStopsOnlyWhileClockIncidentIsOpen(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	check := newStandInCheck(t)
	check.fail(clockFailure)
	openWindow(t, dir, tuesday(15, 30), tuesday(15, 55))
	for i, want := range []int{1, 0, 0, 1} {
		if i == 3 {
			check.pass()
		}
		pings, err := unitsStateFiring(t, r, dir, systemd, tuesday(15, 30+5*i), "", "-clock-check", check.path())
		if err != nil {
			t.Fatal(err)
		}
		if pings != want {
			t.Errorf("clock check %d sent %d pings, want %d", i, pings, want)
		}
	}
}

func TestAHealthyFiringPingsTheOutsideEndpointOnceAfterTheAlertsAreSent(t *testing.T) {
	e, server := newStandInEndpoint(t)
	if err := heartbeatRun(t, server, t.TempDir(), nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if e.count("ping") != 1 {
		t.Fatalf("pings = %d, want 1 (events %v)", e.count("ping"), e.events)
	}
	if e.count("ntfy") == 0 || e.events[len(e.events)-1] != "ping" {
		t.Errorf("the ping must come last, after the alerts: %v", e.events)
	}
}

func TestAFiringWithNoURLConfiguredPingsNothingAndFailsNothing(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	var out bytes.Buffer
	args := []string{"-journal", writeRefusalJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy"}
	if err := run(args, env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://ntfy.test"}), func() time.Time { return t0.Add(time.Hour) }, &out, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	if len(r.sent) != 1 || len(r.to("ntfy.test")) == 0 {
		t.Errorf("unexpected destinations: %v", r.sent)
	}
	if strings.Contains(out.String(), "heartbeat: not this instance") {
		t.Errorf("missing URL must not imply instance opt-out: %s", out.String())
	}
}

func TestAFiringThatFailsSendsNoPing(t *testing.T) {
	t.Run("a channel failed", func(t *testing.T) {
		e, server := newStandInEndpoint(t)
		e.ntfyStatus = http.StatusInternalServerError
		if err := heartbeatRun(t, server, t.TempDir(), nil, &bytes.Buffer{}); err == nil {
			t.Fatal("the run should fail when a channel fails")
		}
		if e.count("ping") != 0 {
			t.Errorf("an unhealthy firing pinged: %v", e.events)
		}
	})
	t.Run("the journal cannot be read", func(t *testing.T) {
		e, server := newStandInEndpoint(t)
		args := []string{"-journal", filepath.Join(t.TempDir(), "missing.log"), "-state", filepath.Join(t.TempDir(), "s.json"), "-channel", "ntfy"}
		environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath})
		if err := run(args, environment, func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, server.Client()); err == nil {
			t.Fatal("an unreadable journal should fail the run")
		}
		if e.count("ping") != 0 {
			t.Errorf("an unhealthy firing pinged: %v", e.events)
		}
	})
}

func TestAPingThatFailsNeverFailsTheRunAndIsLoggedOnceWithoutTheURL(t *testing.T) {
	for name, status := range map[string]int{"server error": http.StatusInternalServerError, "not found": http.StatusNotFound} {
		t.Run(name, func(t *testing.T) {
			e, server := newStandInEndpoint(t)
			e.pingStatus = status
			var out bytes.Buffer
			if err := heartbeatRun(t, server, t.TempDir(), nil, &out); err != nil {
				t.Fatalf("a failed ping failed the run: %v", err)
			}
			if strings.Count(out.String(), "heartbeat") != 1 {
				t.Errorf("want exactly one log line about the ping, got:\n%s", out.String())
			}
			if strings.Contains(out.String(), "secret-uuid") || strings.Contains(out.String(), server.URL) {
				t.Errorf("the log shows the URL:\n%s", out.String())
			}
		})
	}
	t.Run("endpoint unreachable", func(t *testing.T) {
		_, server := newStandInEndpoint(t)
		var out bytes.Buffer
		dead := httptest.NewServer(http.NotFoundHandler())
		deadURL := dead.URL + heartbeatPath
		dead.Close()
		if err := heartbeatRun(t, server, t.TempDir(), map[string]string{"TI_HEARTBEAT_URL": deadURL}, &out); err != nil {
			t.Fatalf("an unreachable endpoint failed the run: %v", err)
		}
		if strings.Count(out.String(), "heartbeat") != 1 || strings.Contains(out.String(), "secret-uuid") || strings.Contains(out.String(), "127.0.0.1") {
			t.Errorf("want one log line without the URL, got:\n%s", out.String())
		}
	})
	t.Run("a URL that is not absolute", func(t *testing.T) {
		_, server := newStandInEndpoint(t)
		var out bytes.Buffer
		if err := heartbeatRun(t, server, t.TempDir(), map[string]string{"TI_HEARTBEAT_URL": "not a url ?key=hunter2"}, &out); err != nil {
			t.Fatalf("a bad URL failed the run: %v", err)
		}
		if strings.Count(out.String(), "heartbeat") != 1 || strings.Contains(out.String(), "hunter2") {
			t.Errorf("want one log line without the URL, got:\n%s", out.String())
		}
	})
}

func TestAHungEndpointIsStoppedAtTheSendTimeoutAndNeverFailsTheRun(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/ping/") {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(func() { close(release); server.Close() })
	dir := t.TempDir()
	args := []string{"-journal", writeRefusalJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-send-timeout", "200ms"}
	environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath})
	start := time.Now()
	if err := run(args, environment, func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, server.Client()); err != nil {
		t.Fatalf("a hung ping failed the run: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("the ping held the run for %s", time.Since(start))
	}
}

// TestThePingCarriesNothingButTheEndpoint: the request is the configured
// address and nothing else: no body, no query, no header of ours, so no
// balance, account number or secret can ride on it.
func TestThePingCarriesNothingButTheEndpoint(t *testing.T) {
	e, server := newStandInEndpoint(t)
	if err := heartbeatRun(t, server, t.TempDir(), nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if len(e.pings) != 1 {
		t.Fatalf("pings = %d", len(e.pings))
	}
	p := e.pings[0]
	if p.URL.Path != heartbeatPath || p.URL.RawQuery != "" || e.pingBodies[0] != "" {
		t.Errorf("ping %s ? %s body %q: want only the configured path", p.URL.Path, p.URL.RawQuery, e.pingBodies[0])
	}
	for name := range p.Header {
		switch name {
		case "User-Agent", "Accept-Encoding", "Content-Length":
		default:
			t.Errorf("the ping sends the header %s", name)
		}
	}
}

// An explicit instance switch suppresses even a shared credential URL (ADR 0019).
func TestHeartbeatOffOverridesSharedSecrets(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		r := &relay{sent: map[string][]string{}}
		dir := t.TempDir()
		secrets := filepath.Join(dir, "secrets")
		writeFileT(t, secrets, "TI_NTFY_TOPIC=t\nTI_NTFY_SERVER=https://ntfy.test\nTI_HEARTBEAT_URL=https://heartbeat.test/ping/secret\n")
		path := filepath.Join(dir, "waiting.log")
		if !waiting {
			path = writeRefusalJournal(t, dir)
		}
		args := []string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-secrets-file", secrets}
		if waiting {
			args = append(args, "-account", "trad-ira", "-run-env", filepath.Join(dir, "run.env"))
		}
		var out bytes.Buffer
		if err := run(args, env(map[string]string{"TI_HEARTBEAT": "off", "TI_HEARTBEAT_URL": "https://heartbeat.test/ping/environment-secret"}), func() time.Time { return t0.Add(time.Hour) }, &out, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		if len(r.to("heartbeat.test")) != 0 {
			t.Errorf("waiting %v: shared secret enabled peer heartbeat", waiting)
		}
		if strings.Count(out.String(), "heartbeat: not this instance") != 1 {
			t.Errorf("waiting %v: notice absent: %s", waiting, out.String())
		}
	}
}

func writeFileT(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAFiringThatFindsATradingUnitFailedSendsNoPing: a ping means the engine
// and the reporter are healthy, so a firing that finds the engine or the
// adapter failed pings nothing even when its page was delivered; the next
// firing that finds every unit well pings again (ADR 0019, "Alerting": the
// outside heartbeat).
func TestAFiringThatFindsATradingUnitFailedSendsNoPing(t *testing.T) {
	e, server := newStandInEndpoint(t)
	systemd := newStandInSystemd(t)
	systemd.fail("ti-engine@boost.service")
	dir := t.TempDir()
	environment := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath})
	args := []string{"-journal", writeRefusalJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy",
		"-units", "ti-engine@boost.service,ti-adapter-boost.service", "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
	if err := run(args, environment, func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, server.Client()); err != nil {
		t.Fatal(err)
	}
	if e.count("ntfy") == 0 {
		t.Fatalf("the failed engine was not paged: %v", e.events)
	}
	if e.count("ping") != 0 {
		t.Errorf("a firing that found the engine failed pinged: %v", e.events)
	}
	systemd.fail()
	if err := run(args, environment, func() time.Time { return t0.Add(time.Hour + 5*time.Minute) }, &bytes.Buffer{}, server.Client()); err != nil {
		t.Fatal(err)
	}
	if e.count("ping") != 1 {
		t.Errorf("the firing after the engine was well again did not ping: %v", e.events)
	}
}

// Every IRA reporter instance provisioning knows gets the opt-out; Boost alone pings.
func TestProvisioningAssignsOnlyBoostTheHeartbeatEnvironment(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/provision.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"trad-ira roth-ira", "ti-reporter@$instance.service.d/heartbeat.conf", "Environment=TI_HEARTBEAT=off", "A second pinger would mask the loss of Boost"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("provisioning lacks %q", want)
		}
	}
}

// Boost reads its URL from the credential without a drop-in; every non-Boost
// reporter instance gets the opt-out (docs/manual/alerts-and-dashboard.md, "Where alerts go").
func TestHeartbeatUsesCredentialWithoutBoostDropIn(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/systemd/ti-reporter@.service")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "EnvironmentFile=/run/trend-investing/secrets/secrets.env") {
		t.Error("reporter template must not load secrets into the environment")
	}
	raw, err = os.ReadFile("../../deploy/provision.sh")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "ti-reporter@boost.service.d") {
		t.Error("Boost must not need a heartbeat drop-in")
	}
}

func TestHeartbeatEnvironmentSelectsOnePinger(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	for _, account := range []string{"boost", "trad-ira"} {
		dir := t.TempDir()
		secrets := filepath.Join(dir, "secrets")
		writeFileT(t, secrets, "TI_NTFY_TOPIC=t\nTI_NTFY_SERVER=https://ntfy.test\nTI_HEARTBEAT_URL=https://heartbeat.test/ping/secret\n")
		environment := map[string]string{}
		if account == "trad-ira" {
			environment["TI_HEARTBEAT"] = "off"
		}
		args := []string{"-journal", filepath.Join(dir, "waiting.log"), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-secrets-file", secrets, "-account", account, "-run-env", filepath.Join(dir, "run.env")}
		if err := run(args, env(environment), func() time.Time { return t0 }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(r.to("heartbeat.test")); got != 1 {
		t.Errorf("two reporters sent %d pings, want only Boost's one", got)
	}
}
