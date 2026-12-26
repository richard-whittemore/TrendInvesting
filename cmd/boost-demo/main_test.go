package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

const demoConfig = "../../deploy/etc/engines/boost.config"

func TestDemoSessionCloses(t *testing.T) {
	// Dates and New York hours from adapter/marketdata/tests/testdata/nyse_sessions.json.
	days, err := sessions(530)
	if err != nil {
		t.Fatal(err)
	}
	byDate := make(map[string]string)
	for _, at := range days {
		byDate[at.UTC().Format(time.DateOnly)] = at.UTC().Format(time.TimeOnly)
	}
	for _, tc := range []struct{ day, wantUTC string }{
		{"2025-01-02", "21:00:00"},
		{"2025-01-09", ""},
		{"2026-07-10", "20:00:00"},
		{"2026-12-18", "21:00:00"},
		{"2026-12-24", "18:00:00"},
		{"2026-12-25", ""},
		{"2026-12-28", "21:00:00"},
		{"2027-01-01", ""},
		{"2027-01-04", "21:00:00"},
	} {
		t.Run(tc.day, func(t *testing.T) {
			if got := byDate[tc.day]; got != tc.wantUTC {
				t.Errorf("UTC close = %q, want %q", got, tc.wantUTC)
			}
		})
	}
}

func TestDemoRefusesUnsupportedSessionsBeforeConnecting(t *testing.T) {
	args := []string{"-sessions", "3000", "-socket", "unused", "-log", "unused", "-config", demoConfig}
	if err := run(args, &bytes.Buffer{}); !errors.Is(err, nysecalendar.ErrOutOfRange) {
		t.Fatalf("want calendar error, got %v", err)
	}
}

// startEngine builds cmd/engine stamped, as the Makefile does, starts it in
// dry-run with a durable log, and returns the log's path and a stop function
// that sends SIGTERM and waits.
func startEngine(t *testing.T) (socket, log string, stop func()) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "ti-engine")
	build := exec.Command("go", "build", "-o", bin,
		"-ldflags", "-X github.com/richard-whittemore/TrendInvesting/internal/buildinfo.Version=demo-test", "../engine")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the engine: %v\n%s", err, out)
	}
	// The triage gate names its run's own socket folder (docs/development.md, "Ending processes").
	root, ok := os.LookupEnv("TI_TEST_SOCKET_DIR")
	if !ok || root == "" { // set but empty is unset
		root = "/tmp"
	}
	socketDir, err := os.MkdirTemp(root, "demo-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	dir := t.TempDir()
	socket, log = filepath.Join(socketDir, "engine.sock"), filepath.Join(dir, "run.log")
	engine := exec.Command(bin, "-mode", "dry-run", "-config", demoConfig, "-socket", socket,
		"-log", log, "-out", filepath.Join(dir, "run.journal"), "-as-of", "2025-01-02T21:00:00Z")
	stdout, err := engine.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || !strings.Contains(line, "listening on") {
		_ = engine.Process.Kill()
		t.Fatalf("the engine did not start: %q %v", line, err)
	}
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		_ = engine.Process.Signal(syscall.SIGTERM)
		if err := engine.Wait(); err != nil {
			t.Errorf("the engine did not stop cleanly: %v", err)
		}
	}
	t.Cleanup(stop)
	return socket, log, stop
}

// TestTheDemoDrivesTheRealEngineInDryRun: the demo plays the adapter for the
// one engine binary, over its socket, and prints the decision log from the
// engine's replies. The simulated account starts holding 14 SPY on margin
// at $400 (net liquidation $4,000, 140%), and a dry-run sends nothing, so
// nothing ever fills and it holds 14 throughout: the first session sells
// down to 98% (9.8 shares, so 4 to sell) with send false, and the synthetic
// series enters a boost (0.98 x 1.5 = 1.47) and exits it, each exit sized
// from the 14 held, never net of an earlier sell that was never sent. Every
// release is followed by the engine's synthetic cancel of it (ADR 0026,
// point 3, "Mode", amended 2026-10-17 and 2026-10-22).
func TestTheDemoDrivesTheRealEngineInDryRun(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the engine binary")
	}
	socket, log, stop := startEngine(t)
	var out bytes.Buffer
	if err := run([]string{"-socket", socket, "-log", log, "-config", demoConfig, "-sessions", "320"}, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	stop()
	text := out.String()
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if got := strings.Count(text, "decided"); got != 320 {
		t.Errorf("%d decided sessions, want 320", got)
	}
	if !strings.Contains(lines[0], "target 0.98") || !strings.Contains(lines[0], "sell 4 ") || !strings.Contains(lines[0], "released (send false) canceled (synthetic, never sent)") {
		t.Errorf("the first line should sell 4 SPY down to 98%%, released with send false and canceled as never sent: %q", lines[0])
	}
	if !strings.Contains(text, "target 1.47") {
		t.Error("the synthetic series should enter a boost")
	}
	if got, want := strings.Count(text, "canceled (synthetic, never sent)"), strings.Count(text, "released (send false)"); got != want || want == 0 {
		t.Errorf("%d synthetic cancels for %d releases; every unsent release must end canceled", got, want)
	}
	// Nothing fills, so every sale down to 98% is sized from the 14 held:
	// 14 less 0.98 x (14 x close - $1,600 borrowed) / close, toward zero. A
	// fill reaching the simulated account would change the holding, and so
	// the size of every later sale.
	sale := regexp.MustCompile(`close ([0-9.]+) .* target 0\.98 \| sell (\d+) @`)
	exits := 0
	for i, line := range lines {
		m := sale.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		closed, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			t.Fatal(err)
		}
		sold, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if want := int64(math.Trunc(14 - 0.98*(float64(14*closed)-1600)/closed)); sold != want {
			t.Errorf("line %d sells %d, want %d from the 14 held: %q", i, sold, want, line)
		}
		if i > 0 {
			exits++
		}
	}
	if exits < 2 {
		t.Errorf("%d boost exits sell, want every exit after the first to sell too, sized from the holding", exits)
	}
	if strings.Contains(text, "send true") {
		t.Error("a dry-run released an order to send")
	}
}

func TestDemoRefusesBadArguments(t *testing.T) {
	for _, args := range [][]string{
		{"-sessions", "0", "-socket", "s", "-log", "l", "-config", demoConfig},
		{"-nope"},
		{"-socket", "s", "-config", demoConfig},
		{"-socket", "s", "-log", filepath.Join(t.TempDir(), "missing.log"), "-config", demoConfig},
	} {
		if err := run(args, &bytes.Buffer{}); err == nil {
			t.Errorf("run(%v) succeeded", args)
		}
	}
}

// writeConfig writes a copy of the demo's Boost configuration with edit
// applied to its decoded fields, and returns its path.
func writeConfig(t *testing.T, edit func(map[string]any)) string {
	t.Helper()
	raw, err := os.ReadFile(demoConfig)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	edit(fields)
	out, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "edited.config")
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeHeader writes a durable log holding only a header naming the run
// identity the engine would compute for the configuration at configPath,
// its strategy version stamped "demo-test", after edit.
func writeHeader(t *testing.T, configPath string, edit func(*journal.LogHeader)) string {
	t.Helper()
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := targetweight.LoadConfiguration(configPath, raw)
	if err != nil {
		t.Fatal(err)
	}
	header := journal.NewLogHeader(event.TargetWeightConfigurationHash(cfg),
		event.ComposeStrategyVersion(cfg.StrategyID, targetweight.BoostRulesVersion, "demo-test"))
	edit(&header)
	line, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(path, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// countDials replaces the demo's dial with one that counts each call and
// fails it, so a demo that dials is seen doing so before run returns.
func countDials(t *testing.T) (connections func() int64) {
	t.Helper()
	var count atomic.Int64
	engineDial := dial
	dial = func(string) (*transport.Client, error) {
		count.Add(1)
		return nil, errors.New("the test engine refuses every connection")
	}
	t.Cleanup(func() { dial = engineDial })
	return count.Load
}

func keep(*journal.LogHeader) {}

// TestDemoRefusesAConfigurationThatIsNotTheLogsBoostDryRunBeforeConnecting:
// the demo forwards synthetic inputs under the adapter's source, so it runs
// only against a Boost dry-run, and only with the configuration whose
// identity the engine's durable log names (ADR 0026, point 6; ADR 0016).
// Each case is refused before anything dials the engine.
func TestDemoRefusesAConfigurationThatIsNotTheLogsBoostDryRunBeforeConnecting(t *testing.T) {
	paper := writeConfig(t, func(f map[string]any) { f["mode"] = "paper"; f["account_id"] = "DU0000000" })
	momentum := "../engine/testdata/momentum-dry-run.json"
	unknownField := writeConfig(t, func(f map[string]any) { f["not_a_field"] = true })
	for _, tc := range []struct {
		name, config, log, want string
	}{
		{"a paper configuration", paper, writeHeader(t, paper, keep), `mode "paper"`},
		{"a Momentum configuration", momentum, writeHeader(t, momentum, keep), `strategy "momentum"`},
		{"a configuration the log does not name", demoConfig,
			writeHeader(t, demoConfig, func(h *journal.LogHeader) { h.ConfigurationHash = "sha256:" + strings.Repeat("0", 64) }), "configuration hash"},
		{"a log of another strategy version", demoConfig,
			writeHeader(t, demoConfig, func(h *journal.LogHeader) {
				h.StrategyVersion = event.ComposeStrategyVersion("boost", "0.0.1", "demo-test")
			}), "strategy version"},
		{"a log of another strategy at this rules version", demoConfig,
			writeHeader(t, demoConfig, func(h *journal.LogHeader) {
				h.StrategyVersion = event.ComposeStrategyVersion("momentum", targetweight.BoostRulesVersion, "demo-test")
			}), "strategy version"},
		{"a configuration with a field this build does not know", unknownField, writeHeader(t, demoConfig, keep), "not_a_field"},
		{"a log header with no format version or chain algorithm", demoConfig,
			writeHeader(t, demoConfig, func(h *journal.LogHeader) { h.LogVersion, h.ChainAlgorithm = 0, "" }), "durable log"},
		{"a log header of an unsupported log version", demoConfig,
			writeHeader(t, demoConfig, func(h *journal.LogHeader) { h.LogVersion = journal.LogFormatVersion + 1 }), "durable log"},
		{"a log header of another chain algorithm", demoConfig,
			writeHeader(t, demoConfig, func(h *journal.LogHeader) { h.ChainAlgorithm = "md5" }), "chain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connections := countDials(t)
			err := run([]string{"-socket", "unused", "-log", tc.log, "-config", tc.config, "-sessions", "1"}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("run: %v, want a refusal naming %q", err, tc.want)
			}
			if n := connections(); n != 0 {
				t.Errorf("the demo dialed the engine %d times before refusing", n)
			}
		})
	}
}
