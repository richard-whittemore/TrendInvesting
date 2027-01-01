package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
)

// The instance selects the configuration and inbox. Only its installed
// account can operate the switch or approve a run (docs/manual/operator.md,
// "Reading the account" and "An approval", and states-and-kill-switch.md,
// "The kill switch").
func TestManualOperatorCommands(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "operator")
	if out, err := exec.Command("go", "build", "-o", binary, "../operator").CombinedOutput(); err != nil {
		t.Fatalf("build operator: %v\n%s", err, out)
	}
	for _, c := range []struct{ instance, account, config string }{
		{"boost", "DU0000001", boostConfigPath},
		{"trad-ira", "DU0000002", momentumConfigPath},
	} {
		t.Run(c.instance, func(t *testing.T) {
			cfg := boostConfiguration(t, c.config)
			cfg.Mode, cfg.AccountID = modePaper, c.account
			m := manualInstance{
				name: c.instance, account: c.account, binary: binary,
				config: writeJSON(t, c.instance+".config", cfg),
			}
			m.checkSwitches(t)
			m.checkApprovals(t)
		})
	}
}

type manualInstance struct {
	name, account, binary, config string
}

func (m manualInstance) checkSwitches(t *testing.T) {
	for _, chapter := range []string{"states-and-kill-switch", "operator"} {
		var engage string
		if chapter == "operator" {
			// "The kill switch" gives the IRA as a change to the first line.
			engage = strings.Replace(manualCommand(t, chapter, "instance=boost\n"), "instance=boost", "instance="+m.name, 1)
		} else {
			engage = manualCommand(t, chapter, "instance="+m.name+"\n")
		}
		release := strings.NewReplacer("-state engaged", "-state released", "emergency stop", "checks complete").Replace(engage)
		wrong := strings.Replace(engage, `-account "$account"`, `-account "$instance"`, 1)
		for _, action := range []struct {
			name, script     string
			engaged, refused bool
		}{
			{"engage", engage, true, false},
			{"release", release, false, false},
			{"wrong-account", wrong, true, true},
		} {
			t.Run(chapter+"/"+action.name, func(t *testing.T) {
				r := m.switchRecord(t, action.script)
				var p event.KillSwitchPayload
				if err := json.Unmarshal(r.Payload, &p); err != nil || r.Type != event.KillSwitchEventType || p.Engaged != action.engaged {
					t.Fatalf("unexpected switch %s: %s (%v)", r.Type, r.Payload, err)
				}

				comp, err := compose(m.config, "test-build", boostSession(0))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := comp.handler.Apply(t.Context(), comp.configEnvelope); err != nil {
					t.Fatal(err)
				}
				_, err = comp.handler.Apply(t.Context(), r.Envelope(2, comp.strategyVersion, comp.configurationHash))
				if action.refused {
					want := fmt.Sprintf("kill switch for account %q; this gate is %q", m.name, m.account)
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("want %s, got %v", want, err)
					}
				} else if err != nil || r.AccountID != m.account {
					t.Fatalf("switch for %q, want %q accepted: %v", r.AccountID, m.account, err)
				}
			})
		}
	}
}

// Each example has its own inbox and gate since two switch records in
// one second share an ID (docs/manual/operator.md, "The operator inbox").
func (m manualInstance) switchRecord(t *testing.T, script string) operator.Record {
	t.Helper()
	dir := manualStateDir(t, m.name)
	inbox := filepath.Join(dir, "operator")
	if err := os.Mkdir(inbox, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := m.run(t, dir, script); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(inbox)
	if err != nil || len(files) != 1 {
		t.Fatalf("want one operator record, got %v (%v)", files, err)
	}
	r, err := operator.Decode(readFile(t, filepath.Join(inbox, files[0].Name())))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (m manualInstance) checkApprovals(t *testing.T) {
	lookup := manualCommand(t, "operator", "engine_account()")
	first := manualCommand(t, "operator", "sudo -u ti-trader operator approve -first-run")
	fresh := manualCommand(t, "operator", "sudo -u ti-trader operator approve -log")
	// "An account's first run" gives the IRA substitutions in prose.
	if m.name == "trad-ira" {
		first = strings.Replace(first, "-state-dir /var/lib/trend-investing/engines/boost", "-strategy momentum", 1)
		first = strings.ReplaceAll(first, "boost", m.name)
		fresh = strings.ReplaceAll(fresh, "boost", m.name)
	}
	wrong := func(script string) string {
		return strings.Replace(script, `"$(engine_account `+m.name+`)"`, m.name, 1)
	}
	for _, a := range []struct {
		name, script   string
		fresh, refused bool
	}{
		{"first", first, false, false},
		{"first-wrong-account", wrong(first), false, true},
		{"fresh", fresh, true, false},
		{"fresh-wrong-account", wrong(fresh), true, true},
	} {
		t.Run(a.name, func(t *testing.T) {
			dir := manualStateDir(t, m.name)
			opts := options{
				configPath: m.config, mode: modePaper, build: "test-build", asOf: boostAsOf,
				logPath: filepath.Join(dir, "next.log"), approvalPath: filepath.Join(dir, "first-run-approval.json"),
			}
			if a.fresh {
				if err := m.run(t, dir, lookup+first); err != nil {
					t.Fatal(err)
				}
				previous, err := readApproval(opts.approvalPath)
				if err != nil {
					t.Fatal(err)
				}
				recordedApprovalLog(t, filepath.Join(dir, "previous.log"), opts, previous, func(*event.Envelope) {})
				opts.approvalPath = filepath.Join(dir, "approval-next.json")
			}

			// A previous log lets operator itself refuse the mismatch. On
			// the first run only the engine has the configured account.
			err := m.run(t, dir, lookup+a.script)
			if a.refused && a.fresh {
				request := fmt.Sprintf("previous run of account %q", m.name)
				logAccount := fmt.Sprintf("names account %q", m.account)
				if err == nil || !strings.Contains(err.Error(), request) || !strings.Contains(err.Error(), logAccount) {
					t.Fatalf("want previous account mismatch, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			comp, err := compose(m.config, opts.build, boostSession(3))
			if err != nil {
				t.Fatal(err)
			}
			approved, err := freshRunApproval(opts, comp)
			if a.refused {
				want := fmt.Sprintf("is for account %q; this configuration decides %q", m.name, m.account)
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("want %s, got %v", want, err)
				}
			} else if err != nil || approved == nil || approved.AccountID != m.account {
				t.Fatalf("want approval for %q, got %+v (%v)", m.account, approved, err)
			}
		})
	}
}

func manualCommand(t *testing.T, chapter, start string) string {
	t.Helper()
	blocks := strings.Split(string(readFile(t, "../../docs/manual/"+chapter+".md")), "```")
	for i := 1; i < len(blocks)-1; i += 2 {
		_, body, _ := strings.Cut(blocks[i], "\n")
		if strings.HasPrefix(body, start) {
			return body
		}
	}
	t.Fatalf("%s.md has no command starting with %q", chapter, start)
	return ""
}

func manualStateDir(t *testing.T, instance string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, instance)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Run the manual's shell and Python with only the test binaries available
// through sudo. Redirect the two server roots and fill the printed blanks.
func (m manualInstance) run(t *testing.T, dir, script string) error {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script = strings.NewReplacer(
		"/etc/trend-investing/engines/", "$configs/",
		`"/var/lib/trend-investing/engines/`, `"$states/`,
		"/var/lib/trend-investing/engines/", `"$states"/`,
		"<latest run>", "previous", "<new run>", "next",
		"<shares>", "10", "<total cash>", "4000",
	).Replace(script)
	const sudo = `
sudo() {
  case "$1 $2 $3 $4" in
    "-u ti-trader python3 -I") shift 3; "$python" "$@" ;;
    "-u ti-operator operator kill-switch"|"-u ti-trader operator approve") shift 3; "$operator" "$@" ;;
    *) return 97 ;;
  esac
}
`
	cmd := exec.Command("/bin/sh", "-c", sudo+script)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=", "python=" + python, "operator=" + m.binary, "configs=" + filepath.Dir(m.config), "states=" + filepath.Dir(dir)}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("manual command: %w\n%s", err, out)
	}
	return nil
}
