package manualaudit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/gatewayheal"
)

// The healer's numbers are owned by internal/gatewayheal; the manual must state
// them where the healer is explained (server.md, "The units and timers" for the
// one-line summary, "The Gateway is logged out" for the cases).
func TestGatewayHealerManualStatesCodeBounds(t *testing.T) {
	units := manualSection(t, "server.md", "The units and timers")
	logout := manualSection(t, "server.md", "The Gateway is logged out")
	restart := durationForm(t, gatewayheal.RestartInterval)
	const sec = "The Gateway is logged out"
	requireIn(t, units, "The units and timers", `no more than once in`+restart, "the healer's restart interval")
	requireIn(t, logout, sec, `one occurred in the last`+restart, "the healer's restart interval")
	hours := bare(wholeUnits(t, gatewayheal.RestartInterval, time.Hour))
	mins := bare(wholeUnits(t, gatewayheal.RecoveryBudget, time.Minute))
	margins := bare(wholeUnits(t, gatewayheal.ColdRestartMargin, time.Minute))
	requireEvery(t, logout, sec, `{N}-hour limit`, hours, "the restart interval")
	requireEvery(t, logout, sec, `even after {N} hours`, hours, "the restart interval")
	requireEvery(t, logout, sec, `wait at most {N} minutes for`, mins, "the login wait")
	requireEvery(t, logout, sec, `no login within {N} minutes`, mins, "the login timeout")
	for _, shape := range []string{`{N}-minute recovery deadline`, `{N}-minute bound`, `{N}-minute deadline`} {
		requireEvery(t, logout, sec, shape, mins, "the recovery deadline")
	}
	requireEvery(t, logout, sec, `with a {N}[ -]minute margin`, margins, "the Sunday cold-restart margin")
}

// The healer is root-owned and restarts the Gateway on a trading server. These
// pins guard the owner's consent to install it ("owner's yes", the
// provision.sh step) and the one-restart-per-incident rule, which keeps it from
// restarting the Gateway again unasked.
func TestGatewayHealerManualStatesGatesAndInstallConsent(t *testing.T) {
	text := manualSection(t, "server.md", "The Gateway is logged out")
	for _, want := range []string{"ti-gateway-heal@.service", "gateway-heal:", "pending.json.lock", "deploy/provision.sh services", "owner's yes", "last-restart.json", "once per incident"} {
		if !strings.Contains(text, want) {
			t.Errorf("manual section \"The Gateway is logged out\" lacks %q", want)
		}
	}
}

// These pins guard the instructions for when the healer stands down: the veto
// and refusal reasons, and the login contract, tell the owner when to leave the
// Gateway alone and what to do if IBKR asks for phone approval.
func TestGatewayHealerVetoRecoveryAndLoginContract(t *testing.T) {
	text := manualSection(t, "server.md", "The Gateway is logged out")
	for _, want := range []string{
		"contains the exact", "sudo systemctl reset-failed <adapter>", "owner-stopped", "another-healer", "evidence-error",
		"only its own adapter", "already-restarted", "same unattended login", "every nightly and Sunday restart", "phone approval", "existing page stands",
		"/etc/trend-investing/gateway.env", "/var/lib/ti-gateway-heal/last-restart.json", "provisional attempt", "before publishing",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("manual section \"The Gateway is logged out\" lacks %q", want)
		}
	}
	for _, path := range []string{"docs/manual/server.md", "deploy/systemd/ti-adapter-boost.service", "deploy/systemd/ti-adapter@.service"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "stop its healer") || strings.Contains(string(raw), "Alternatively stop the healer") {
			t.Errorf("%s documents stopping a healer as a veto", path)
		}
	}

	if strings.Contains(text, "every eligible failed adapter") {
		t.Error("manual still promises cross-account recovery")
	}
	if strings.Contains(text, "invocation journal ends with") {
		t.Error("manual still requires terminal remedy")
	}
}

// After a veto the healer can still start the adapter. Check the five reads
// in order, with each result tied to its command (server.md, "Checking the
// adapter and its healer by hand").
func TestGatewayHealerHandCheckIsReadOnly(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", "server.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, logout, ok := strings.Cut(string(raw), "\n## The Gateway is logged out\n")
	if !ok {
		t.Fatal("missing Gateway logout section")
	}
	logout, _, _ = strings.Cut(logout, "\n## ")
	_, rest, ok := strings.Cut(logout, "\n### Checking the adapter and its healer by hand\n")
	if !ok {
		t.Fatal("missing hand check in the Gateway logout section")
	}
	body, after, ok := strings.Cut(rest, "\nThis is the end of the hand check.\n")
	if !ok || !strings.HasPrefix(after, "\n**What the checks cannot close.**") {
		t.Fatal("the hand check must end immediately before What the checks cannot close")
	}
	text := strings.ReplaceAll(body, "\n", " ")
	for _, forbidden := range []string{"sudo", "systemctl stop", "systemctl start", "systemctl reset-failed", "kill"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("hand check contains %q", forbidden)
		}
	}
	units := body
	for _, unit := range []string{
		"ti-adapter@trad-ira.service", "ti-gateway-heal@<adapter>.service",
		"ti-adapter-boost.service", "ti-gateway-heal@ti-adapter-boost.service.service",
	} {
		name := "`" + unit + "`"
		if !strings.Contains(units, name) {
			t.Errorf("hand check lacks full unit %s", name)
		}
		units = strings.ReplaceAll(units, name, "")
	}
	if strings.Contains(units, "ti-adapter") || strings.Contains(units, "ti-gateway-heal") {
		t.Error("hand check uses an unexpected or abbreviated unit name")
	}
	if strings.Count(body, "systemctl") != 5 {
		t.Error("the hand check must have exactly five systemctl commands")
	}
	// Each account's adapter is named with its own healer: swapped examples
	// would check one account's adapter beside the other's healer.
	prose := strings.Join(strings.Fields(body), " ")
	for _, want := range []string{
		"Replace `<adapter>` with the full unit name, such as `ti-adapter@trad-ira.service`. Replace `<healer>` with `ti-gateway-heal@<adapter>.service`, keeping the adapter's own suffix.",
		"For Boost, use `ti-adapter-boost.service` and `ti-gateway-heal@ti-adapter-boost.service.service`.",
	} {
		if !strings.Contains(prose, want) {
			t.Errorf("hand check lacks the unit pairing %q", want)
		}
	}
	for _, want := range []string{
		"Run each command once, in order.",
		"1. `SYSTEMD_COLORS=0 systemctl show -p LoadState --value <healer>` exits 0 and prints exactly `loaded`.",
		"2. `SYSTEMD_COLORS=0 systemctl show -p ActiveState --value <healer>` exits 0 and prints exactly `inactive`.",
		"3. `SYSTEMD_COLORS=0 systemctl list-jobs --no-pager <adapter> <healer>` exits 0 and prints exactly `No jobs running.` or `No jobs listed.`.",
		"4. `SYSTEMD_COLORS=0 systemctl show -p LoadState --value <adapter>` exits 0 and prints exactly `loaded`.",
		"5. `SYSTEMD_COLORS=0 systemctl show -p ActiveState --value <adapter>` exits 0 and prints exactly `inactive`.",
		"If any command exits non-zero or prints anything else, change nothing: do not run stop, reset-failed or start on either unit. Keep every file and ask a person.",
		"Only when all five pass, in this order, may you leave.",
	} {
		_, text, ok = strings.Cut(text, want)
		if !ok {
			t.Fatalf("hand check lacks %q in its place", want)
		}
	}
}

func TestGatewayHealerSandboxAndRehearsalContract(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), path))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	unit := read("deploy/systemd/ti-gateway-heal@.service")
	for _, want := range []string{"ReadWritePaths=/var/lib/ti-gateway-heal", "ReadOnlyPaths=/var/lib/trend-investing/adapters", "CapabilityBoundingSet=CAP_DAC_READ_SEARCH", "ProtectKernelModules=true", "ProtectKernelLogs=true", "RestrictNamespaces=true", "LockPersonality=true", "MemoryDenyWriteExecute=true", "SystemCallFilter=@system-service", "RestrictAddressFamilies=AF_UNIX"} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	provision := read("deploy/provision.sh")
	for _, want := range []string{"install -d -o root -g root -m 0700 /var/lib/ti-gateway-heal", "install_adapter_lock", "pending.json.lock"} {
		if !strings.Contains(provision, want) {
			t.Errorf("provision lacks %q", want)
		}
	}
	drill := read("deploy/rehearsal/gateway-heal.sh")
	for _, want := range []string{"row=rate-limit step=no-action", "adapter=ti-adapter-boost.service", "page_hook=ti-unit-failed@$adapter.service",
		"adapter=ti-adapter@$account.service", "gateway=ti-gateway@$account.service",
		"rehearse_gateway_heal_account boost", "rehearse_gateway_heal_account trad-ira",
		"IRA changed joint reservation", "IRA changed joint login counter", "IRA restarted joint Gateway", "heal-clock-offset-seconds", "provisional attempt", "CapabilityBoundingSet", "ReadOnlyPaths", "pending.json.lock"} {
		if !strings.Contains(drill, want) {
			t.Errorf("drill lacks %q", want)
		}
	}
	if strings.Contains(drill, "(rate-limit|same-incident)") {
		t.Error("drill accepts same-incident instead of rate-limit")
	}
}

func TestGatewayHealerRehearsalProvidesReadSearchCapability(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy", "rehearse.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "DAC_READ_SEARCH") {
		t.Fatal("rehearsal container cannot grant the healer CAP_DAC_READ_SEARCH")
	}
}

func TestGatewayProvisionedRelayLockPreservesInodeAndBytes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy", "provision.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(raw), "install_adapter_lock() {")
	if !ok {
		t.Fatal("missing lock provisioner")
	}
	body, _, ok := strings.Cut(rest, "\n}\n")
	if !ok {
		t.Fatal("missing function end")
	}

	// Run the actual embedded Python as the current unprivileged test user.
	// The runuser stand-in checks the requested identity; root metadata tools
	// only record forbidden calls (server.md, Gateway healer).
	script := `install_adapter_lock() {` + body + `
}
record=$2
runuser() { printf 'runuser %s\n' "$*" >>"$record"; test "$1 $2 $3" = '-u ti-trader --' || return 1; shift 3; "$@"; }
python3() { printf 'python3\n' >>"$record"; command python3 "$@"; }
chown() { printf 'FORBIDDEN chown\n' >>"$record"; return 1; }
chmod() { printf 'FORBIDDEN chmod\n' >>"$record"; return 1; }
install() { printf 'FORBIDDEN install\n' >>"$record"; return 1; }
log() { :; }
install_adapter_lock "$1"
`
	dir := t.TempDir()
	path := filepath.Join(dir, "pending.json.lock")
	record := filepath.Join(dir, "calls")
	run := func() error { return exec.Command("bash", "-c", script, "lock-test", path, record).Run() }

	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("synthetic retained evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !os.SameFile(before, after) || string(got) != "synthetic retained evidence" || after.Mode().Perm() != 0o600 {
		t.Fatalf("provision replaced/truncated lock: %q %v", got, err)
	}

	calls, err := os.ReadFile(record)
	if err != nil || strings.Contains(string(calls), "FORBIDDEN") || strings.Count(string(calls), "runuser -u ti-trader -- python3") != 2 || strings.Count(string(calls), "\npython3\n") != 2 {
		t.Fatalf("unsafe creation calls: %q %v", calls, err)
	}
	// Concurrent provisioners must observe the same existing inode and bytes.
	commands := make([]*exec.Cmd, 8)
	for i := range commands {
		commands[i] = exec.Command("bash", "-c", script, "lock-test", path, record)
		if err := commands[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	after, err = os.Stat(path)
	got, readErr := os.ReadFile(path)
	if err != nil || readErr != nil || !os.SameFile(before, after) || string(got) != "synthetic retained evidence" {
		t.Fatal("concurrent provisioning replaced the lock")
	}

	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil {
		t.Fatal("provision repaired or accepted unsafe lock permissions")
	}
	after, err = os.Lstat(path)
	if err != nil || after.Mode().Perm() != 0o640 || !os.SameFile(before, after) {
		t.Fatal("refusal mutated lock", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), path); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil {
		t.Fatal("provision accepted a symlink lock")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "protected")
	if err := os.WriteFile(target, []byte("retained target"), 0o400); err != nil {
		t.Fatal(err)
	}
	targetBefore, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil {
		t.Fatal("provision accepted a link to an existing file")
	}
	targetAfter, err := os.Lstat(target)
	if err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(target)
	if err != nil || !os.SameFile(targetBefore, targetAfter) || targetAfter.Mode() != targetBefore.Mode() || string(got) != "retained target" {
		t.Fatal("symlink target changed", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil {
		t.Fatal("provision accepted a directory lock")
	}

}

func TestGatewayHealerCaseTableNamesNonemptyCounter(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "internal", "gatewayheal", "heal_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "nonzero login-failures counter") || !strings.Contains(text, "any nonempty login-failures counter file") || !strings.Contains(text, "including retained reset metadata") {
		t.Fatal("case table must say any nonempty login-failures counter file, including retained reset metadata")
	}
}

// The healer stands down for good on an unreadable guard, so the manual gives
// the owner's recovery: a lost hand-over record ends in a stop, since an order
// without its mark could be sent twice, and a surviving one is settled, with
// every adapter stopped, before the restart and the login before the adapter's
// start (server.md, "Gateway healer": no restart between order hand-over and
// its journal record).
func TestGatewayHealerUnreadableGuardRecoverySettlesHandOversBeforeTheRestart(t *testing.T) {
	const sec = "The Gateway is logged out"
	text := manualSection(t, "server.md", sec)
	requireIn(t, text, sec, "`guard-unreadable`: nothing;[^|]*\"After `guard-unreadable`\", below", "where the row's recovery is")
	_, steps, found := strings.Cut(text, "**After `guard-unreadable`.**")
	if !found {
		t.Fatal("server.md has no recovery after guard-unreadable")
	}
	steps, _, _ = strings.Cut(steps, "The invariant is no login attempt")
	at := 0
	for _, want := range []string{
		"folder or its `pending.json.handover` file was lost, or you cannot tell", "leave the adapter stopped", "do not restart the Gateway", "check IBKR's order history", "tell the developer",
		"Only when the record survived", "Fix the named fault", "every adapter that uses this Gateway stopped", "settle every order it still marks `handing-over`",
		"only when none is left unsettled", "sudo systemctl restart ti-gateway`", "wait for \"Login has completed\"", "sudo systemctl start ti-adapter-boost`",
	} {
		n := strings.Index(steps[at:], want)
		if n < 0 {
			t.Fatalf("the recovery after guard-unreadable lacks %q in its place: %s", want, steps)
		}
		at += n + len(want)
	}
}
