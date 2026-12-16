package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	hookUnitPath    = "../../deploy/systemd/ti-unit-failed@.service"
	engineUnitPath  = "../../deploy/systemd/ti-engine@.service"
	adapterUnitPath = "../../deploy/systemd/ti-adapter-boost.service"
)

// directive returns every value of key in section of a unit file.
func directive(t *testing.T, path, section, key string) []string {
	t.Helper()
	var values []string
	for _, d := range unitDirectives(t, path) {
		if d.section == section && d.key == key {
			values = append(values, d.value)
		}
	}
	return values
}

// TestEveryTradingUnitHandsItsFailureToTheHook: the engine, the adapter and
// the reporter are never restarted by systemd (the reporter is fired by its
// timer), so a failed one is paged by the hook with its own name.
func TestEveryTradingUnitHandsItsFailureToTheHook(t *testing.T) {
	for _, path := range []string{engineUnitPath, reporterUnitPath, "../../deploy/systemd/ti-data.service", "../../deploy/systemd/ti-data@.service", "../../deploy/systemd/ti-flex@.service", "../../deploy/systemd/ti-gateway-guard.service", "../../deploy/systemd/ti-cpu-steal.service", "../../deploy/systemd/ti-network-watchdog.service"} {
		if got := directive(t, path, "[Unit]", "OnFailure"); len(got) != 1 || got[0] != "ti-unit-failed@%n.service" {
			t.Errorf("%s: OnFailure = %v, want ti-unit-failed@%%n.service", path, got)
		}
	}
	// An adapter also hands its failure to the Gateway healer, which acts only
	// on the Gateway-restart remedy (docs/manual/server.md, "Gateway healer");
	// the page is never replaced by it.
	for _, path := range []string{adapterUnitPath, "../../deploy/systemd/ti-adapter@.service"} {
		got := strings.Join(directive(t, path, "[Unit]", "OnFailure"), " ")
		if got != "ti-unit-failed@%n.service ti-gateway-heal@%n.service" {
			t.Errorf("%s: OnFailure = %q, want the failed-unit hook then the Gateway healer", path, got)
		}
	}
	for _, path := range []string{engineUnitPath, adapterUnitPath} {
		if got := directive(t, path, "[Service]", "Restart"); len(got) != 1 || got[0] != "no" {
			t.Errorf("%s: Restart = %v; the page replaces no restart, it announces one the owner makes", path, got)
		}
	}
	if got := directive(t, hookUnitPath, "[Unit]", "OnFailure"); len(got) != 0 {
		t.Errorf("the hook names an OnFailure %v: a failing hook would page about itself without end", got)
	}
}

func TestTheHookUnitRunsTheReportersPageAsTheReporterUser(t *testing.T) {
	one := func(section, key string) string {
		t.Helper()
		got := directive(t, hookUnitPath, section, key)
		if len(got) != 1 {
			t.Fatalf("%s %s = %v, want one", section, key, got)
		}
		return got[0]
	}
	if one("[Service]", "Type") != "oneshot" || one("[Service]", "User") != "ti-trader" {
		t.Error("the hook is a oneshot run as ti-trader, the user the reporter's state belongs to")
	}
	if one("[Service]", "SupplementaryGroups") != "systemd-journal" {
		t.Error("the hook cannot read the failed unit's last line without the journal group")
	}
	if one("[Service]", "LoadCredential") != "secrets:"+reporterView {
		t.Error("the hook reads the same credential file as the reporter")
	}
	if one("[Service]", "ReadWritePaths") != "/var/lib/trend-investing/reports" {
		t.Error("the hook writes only the reports directory")
	}
	if !strings.Contains(one("[Service]", "InaccessiblePaths"), "-/var/lib/trend-investing/engines/boost/operator") {
		t.Error("the hook can reach the operator inbox")
	}
	if got := directive(t, hookUnitPath, "[Service]", "Restart"); len(got) != 0 {
		t.Errorf("Restart = %v: the reporter's next firing retries a page the hook could not deliver", got)
	}
}

// TestTheHookAsItsUnitRunsItPagesOnceThroughTheChannels: run with the unit's
// own command line, expanded as systemd does for the engine's failure, with
// stand-in channels and journal.
func TestTheHookAsItsUnitRunsItPagesOnceThroughTheChannels(t *testing.T) {
	execStart := directive(t, hookUnitPath, "[Service]", "ExecStart")
	if len(execStart) != 1 {
		t.Fatalf("ExecStart = %v", execStart)
	}
	reports, credentials := t.TempDir(), t.TempDir()
	line := strings.ReplaceAll(execStart[0], "/var/lib/trend-investing/reports", reports)
	args := expandExecStart(line, map[string]string{"%i": "ti-engine@boost.service", "%d": credentials}, nil)
	if len(args) == 0 || args[0] != "/opt/trend-investing/bin/ti-reporter" || args[1] != "notify-unit-failed" {
		t.Fatalf("ExecStart runs %v", args)
	}
	if args[len(args)-1] != "ti-engine@boost.service" {
		t.Errorf("the failed unit must be the last argument: %v", args)
	}
	var ntfy, pager countingServer
	ntfyServer := ntfy.serve(t, http.StatusOK, "")
	pagerServer := pager.serve(t, http.StatusOK, `{"status":1}`)
	gh := &fakeGitHub{}
	secrets := "TI_NTFY_TOPIC=topic\nTI_NTFY_SERVER=" + ntfyServer.URL + "\nTI_PUSHOVER_APP_TOKEN=token\nTI_PUSHOVER_USER_KEY=user\nTI_PUSHOVER_URL=" + pagerServer.URL + "\n" + githubSecrets(fakeGitHubServer(t, gh))
	if err := os.WriteFile(filepath.Join(credentials, "secrets"), []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}
	// The server's journalctl is not on this machine: a stand-in.
	systemd := newStandInSystemd(t)
	args = append([]string{args[1]}, append([]string{"-journalctl", systemd.journalctl()}, args[2:]...)...)
	// systemd hands the hook the failed unit and its invocation.
	monitor := env(map[string]string{"MONITOR_UNIT": "ti-engine@boost.service", "MONITOR_INVOCATION_ID": firstRun})
	for i := 0; i < 2; i++ {
		if err := run(args, monitor, func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, http.DefaultClient); err != nil {
			t.Fatalf("the hook as the unit runs it: %v", err)
		}
	}
	if ntfy.count() != 1 || pager.count() != 1 {
		t.Errorf("ntfy took %d and Pushover %d pages for one failure, want 1 each", ntfy.count(), pager.count())
	}
	if issues := gh.snapshot(); len(issues) != 1 {
		t.Errorf("the alerts repository took %d issues for one failure, want 1", len(issues))
	}
	if _, err := os.Stat(filepath.Join(reports, "unit-failures.json")); err != nil {
		t.Errorf("no record beside the reporters' state: %v", err)
	}
}

// TestTheSecretsExampleNamesTheHeartbeatURL: the owner fills TI_HEARTBEAT_URL
// in on the server, and the example no longer says there is no such line.
func TestTheSecretsExampleNamesTheHeartbeatURL(t *testing.T) {
	values := readAssignments(t, secretsExample)
	if v, ok := values["TI_HEARTBEAT_URL"]; !ok || v != "" {
		t.Errorf("TI_HEARTBEAT_URL = %q (present %v), want a named, empty line", v, ok)
	}
	raw, err := os.ReadFile(secretsExample)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "is not built") {
		t.Error("the secrets example still says the outside heartbeat is not built")
	}
}

// TestEveryUnitThatLoadsASecretRefusesToStartWhileTheSecretsAreLocked: the
// secret files rest on disk only encrypted, and ti-unlock decrypts them after
// each boot into a root-only tmpfs (ADR 0028). Every unit
// that loads a secret loads it from that tmpfs, never from /etc, and asserts
// the decrypted file exists, so until the owner unlocks, systemd refuses to
// start it ("Assertion failed"; AssertPathExists=; a refused timer
// firing leaves the timer running, so the next firing after the unlock
// runs). The reporter therefore cannot run while locked: its heartbeat pings
// stop and the outside check pages the owner.
func TestEveryUnitThatLoadsASecretRefusesToStartWhileTheSecretsAreLocked(t *testing.T) {
	units, err := filepath.Glob("../../deploy/systemd/*.service")
	if err != nil || len(units) == 0 {
		t.Fatalf("no units found: %v", err)
	}
	loaders := 0
	for _, path := range units {
		asserted := map[string]bool{}
		for _, a := range directive(t, path, "[Unit]", "AssertPathExists") {
			asserted[a] = true
		}
		if filepath.Base(path) == "ti-gateway.service" && !asserted[unlockedSecrets] {
			t.Error("the Gateway must assert secrets are unlocked before staging its selected login")
		}
		for _, load := range directive(t, path, "[Service]", "LoadCredential") {
			loaders++
			_, source, _ := strings.Cut(load, ":")
			assertion := source
			if !strings.HasPrefix(source, unlockedDir) {
				t.Errorf("%s: LoadCredential=%s loads from outside %s, where ti-unlock decrypts the secrets", path, load, unlockedDir)
			}
			if !asserted[assertion] {
				t.Errorf("%s: LoadCredential=%s but no AssertPathExists=%s: the unit would start, or fail at credential setup (Failed to set up credentials), which does not say the secrets are locked", path, load, assertion)
			}
		}
		for _, d := range unitDirectives(t, path) {
			if strings.Contains(d.value, "/etc/trend-investing/secrets.env") || strings.Contains(d.value, "/etc/trend-investing/ibkr-login-") ||
				strings.Contains(d.value, "/etc/trend-investing/accounts/") {
				t.Errorf("%s: %s=%s names a secret file on disk; only its encrypted copy rests there", path, d.key, d.value)
			}
		}
	}
	// The Boost adapter, the IRAs' adapter template, the data job and its
	// IRA instances, the reporter, the failed-unit page and the Flex reader
	// (secrets and account). The engines read no secret and load none.
	if loaders != 8 {
		t.Errorf("%d LoadCredential= lines across the units, want 8", loaders)
	}
}

// The guard's OnFailure command pages through the same channels as the engine
// (docs/manual/server.md, "The server's own guard on the Gateway's ports").
func TestTheGatewayGuardHookAsItsUnitRunsItPagesOnceThroughTheChannels(t *testing.T) {
	execStart := directive(t, hookUnitPath, "[Service]", "ExecStart")
	if len(execStart) != 1 {
		t.Fatalf("ExecStart = %v", execStart)
	}
	reports, credentials := t.TempDir(), t.TempDir()
	line := strings.ReplaceAll(strings.ReplaceAll(execStart[0], "-channel ntfy,pushover,github-issues", "-channel ntfy,incidents"), "/var/lib/trend-investing/reports", reports)
	args := expandExecStart(line, map[string]string{"%i": "ti-gateway-guard.service", "%d": credentials}, nil)
	if len(args) == 0 || args[0] != "/opt/trend-investing/bin/ti-reporter" || args[1] != "notify-unit-failed" {
		t.Fatalf("ExecStart runs %v", args)
	}
	if args[len(args)-1] != "ti-gateway-guard.service" {
		t.Errorf("the failed unit must be the last argument: %v", args)
	}
	r := &relay{sent: map[string][]string{}}
	secrets := "TI_NTFY_TOPIC=t\nTI_NTFY_SERVER=https://ntfy.private.test\nTEST_INCIDENTS_KEY=k\nTEST_INCIDENTS_URL=https://incidents.test\n"
	if err := os.WriteFile(filepath.Join(credentials, "secrets"), []byte(secrets), 0o600); err != nil {
		t.Fatal(err)
	}
	// The server's journalctl is not on this machine: a stand-in.
	systemd := newStandInSystemd(t)
	args = append([]string{args[1]}, append([]string{"-journalctl", systemd.journalctl()}, args[2:]...)...)
	// systemd hands the hook the failed unit and its invocation.
	monitor := env(map[string]string{"MONITOR_UNIT": "ti-gateway-guard.service", "MONITOR_INVOCATION_ID": firstRun})
	for i := 0; i < 2; i++ {
		if err := run(args, monitor, func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatalf("the hook as the unit runs it: %v", err)
		}
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, "ti-gateway-guard.service"); n != 1 {
			t.Errorf("%s pages=%d, want 1", host, n)
		}
	}
	if text := strings.Join(r.to(pdHost), "\n"); !strings.Contains(text, `"severity":"critical"`) {
		t.Errorf("guard failure was not urgent: %s", text)
	}
	if _, err := os.Stat(filepath.Join(reports, "unit-failures.json")); err != nil {
		t.Errorf("no record beside the reporters' state: %v", err)
	}
}
