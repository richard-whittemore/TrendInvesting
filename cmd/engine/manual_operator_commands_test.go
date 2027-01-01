package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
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
			m.checkFailedLookups(t)
		})
	}
}

type manualInstance struct {
	name, account, binary, config string
}

func (m manualInstance) checkSwitches(t *testing.T) {
	for _, chapter := range []string{"states-and-kill-switch", "operator"} {
		engage := m.engageCommand(t, chapter)
		release := strings.NewReplacer("-state engaged", "-state released", "emergency stop", "checks complete").Replace(engage)
		wrong := func(script string) string {
			return strings.Replace(script, `-account "$account"`, `-account "$instance"`, 1)
		}
		// A switch dated an hour back sets the gate up, so the one under
		// test never shares its ID.
		earlier := strings.Replace(engage, "-detail", "-at "+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)+" -detail", 1)
		for _, action := range []struct {
			name, before, script string
			engaged, refused     bool
		}{
			{"engage", "", engage, true, false},
			{"release", earlier, release, false, false},
			{"wrong-account", "", wrong(engage), false, true},
			{"wrong-account-release", earlier, wrong(release), true, true},
		} {
			t.Run(chapter+"/"+action.name, func(t *testing.T) {
				comp, err := compose(m.config, "test-build", boostSession(0))
				if err != nil {
					t.Fatal(err)
				}
				buffer := &memoryLog{}
				log, err := journal.CreateLog(buffer, logHeader(comp))
				if err != nil {
					t.Fatal(err)
				}
				engine, err := replay.New(journal.NewDurableRecorder(comp.handler, log, journal.DefaultMaxRecords))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := engine.Apply(t.Context(), comp.configEnvelope); err != nil {
					t.Fatal(err)
				}
				sequence := uint64(2)
				if action.before != "" {
					if _, err := engine.Apply(t.Context(), m.switchRecord(t, action.before).Envelope(sequence, comp.strategyVersion, comp.configurationHash)); err != nil {
						t.Fatal(err)
					}
					sequence++
				}

				r := m.switchRecord(t, action.script)
				var p event.KillSwitchPayload
				if err := json.Unmarshal(r.Payload, &p); err != nil || r.Type != event.KillSwitchEventType || p.Engaged != strings.Contains(action.script, "-state engaged") {
					t.Fatalf("unexpected switch %s: %s (%v)", r.Type, r.Payload, err)
				}
				_, err = engine.Apply(t.Context(), r.Envelope(sequence, comp.strategyVersion, comp.configurationHash))
				if action.refused {
					want := fmt.Sprintf("kill switch for account %q; this gate is %q", m.name, m.account)
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("want %s, got %v", want, err)
					}
				} else if err != nil || r.AccountID != m.account {
					t.Fatalf("switch for %q, want %q accepted: %v", r.AccountID, m.account, err)
				}

				recovered, err := journal.RecoverLog(bytes.NewReader(buffer.Bytes()))
				if err != nil {
					t.Fatal(err)
				}
				end, err := restart.ReadEndState(recovered.Entries, m.account, "run.log")
				if err != nil || end.KillSwitchEngaged != action.engaged {
					t.Fatalf("switch engaged %t (%v), want %t", end.KillSwitchEngaged, err, action.engaged)
				}
			})
		}
	}
}

// engageCommand is the chapter's engagement for this instance. Operator's
// "The kill switch" gives the IRA as a change to the first line.
func (m manualInstance) engageCommand(t *testing.T, chapter string) string {
	t.Helper()
	if chapter == "operator" {
		return strings.Replace(manualCommand(t, chapter, "instance=boost\n"), "instance=boost", "instance="+m.name, 1)
	}
	return manualCommand(t, chapter, "instance="+m.name+"\n")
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
	lookup, first, fresh := m.approvalCommands(t)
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
				// "An approval": nothing is written for a refused one.
				if _, err := os.Stat(opts.approvalPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refused approval left %s: %v", opts.approvalPath, err)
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

// approvalCommands returns operator.md's account lookup and its first-run
// and fresh-run approvals for this instance. The IRA's are Boost's changed
// as the chapter's prose says ("An approval", "An account's first run"), so
// a wrong IRA instruction there fails the rehearsal.
func (m manualInstance) approvalCommands(t *testing.T) (lookup, first, fresh string) {
	t.Helper()
	lookup = manualCommand(t, "operator", "engine_account()")
	first = manualCommand(t, "operator", "sudo -u ti-trader operator approve -first-run")
	fresh = manualCommand(t, "operator", "sudo -u ti-trader operator approve -log")
	if m.name == "boost" {
		return lookup, first, fresh
	}
	chapter := string(readFile(t, "../../docs/manual/operator.md"))
	throughout := manualProse(t, chapter, "For the Traditional IRA replace `([^`]+)` with `([^`]+)` throughout")
	fresh = strings.ReplaceAll(fresh, throughout[1], throughout[2])
	ira := manualProse(t, chapter, "For an IRA, add\\s+`([^`]+)`[^.]*?leave out\\s+`([^`]+)`[\\s\\S]*?use\\s+`([^`]+)`\\s+and put the same instance in\\s+`-out`\\s+\\(`engines/([^/`]+)/")
	first = regexp.MustCompile(`\s`+regexp.QuoteMeta(ira[2])+` \S+`).ReplaceAllString(first, "")
	first = strings.Replace(first, "-first-run", "-first-run "+ira[1], 1)
	first = regexp.MustCompile(`-account "[^"]*"`).ReplaceAllLiteralString(first, ira[3])
	first = regexp.MustCompile(`(-out \S*/engines/)[^/]+/`).ReplaceAllString(first, "${1}"+ira[4]+"/")
	return lookup, first, fresh
}

// A failed account lookup stops the manual's command before anything is
// written, never falling back to the instance name (operator.md, "Reading
// the account"; states-and-kill-switch.md, "The kill switch").
func (m manualInstance) checkFailedLookups(t *testing.T) {
	var raw map[string]any
	if err := json.Unmarshal(readFile(t, m.config), &raw); err != nil {
		t.Fatal(err)
	}
	noAccount := func(edit func(map[string]any)) string {
		c := map[string]any{}
		for k, v := range raw {
			c[k] = v
		}
		edit(c)
		return writeJSON(t, m.name+".config", c)
	}
	lookup, first, fresh := m.approvalCommands(t)
	for name, config := range map[string]string{
		"missing-config":   filepath.Join(t.TempDir(), m.name+".config"),
		"empty-account":    noAccount(func(c map[string]any) { c["account_id"] = "" }),
		"no-account-field": noAccount(func(c map[string]any) { delete(c, "account_id") }),
	} {
		t.Run("lookup-fails/"+name, func(t *testing.T) {
			broken := m
			broken.config = config
			for _, chapter := range []string{"states-and-kill-switch", "operator"} {
				dir := manualStateDir(t, m.name)
				inbox := filepath.Join(dir, "operator")
				if err := os.Mkdir(inbox, 0o750); err != nil {
					t.Fatal(err)
				}
				err := broken.run(t, dir, m.engageCommand(t, chapter))
				if files, _ := os.ReadDir(inbox); err == nil || len(files) != 0 {
					t.Fatalf("%s: switch with a failed lookup wrote %v (%v)", chapter, files, err)
				}
			}

			// The fresh run's previous log is written with the good
			// configuration, so only the lookup can refuse.
			dir := manualStateDir(t, m.name)
			opts := options{
				configPath: m.config, mode: modePaper, build: "test-build", asOf: boostAsOf,
				approvalPath: filepath.Join(dir, "first-run-approval.json"),
			}
			if err := m.run(t, dir, lookup+first); err != nil {
				t.Fatal(err)
			}
			previous, err := readApproval(opts.approvalPath)
			if err != nil {
				t.Fatal(err)
			}
			recordedApprovalLog(t, filepath.Join(dir, "previous.log"), opts, previous, func(*event.Envelope) {})
			if err := os.Remove(opts.approvalPath); err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct{ script, out string }{
				{first, opts.approvalPath},
				{fresh, filepath.Join(dir, "approval-next.json")},
			} {
				err := broken.run(t, dir, lookup+c.script)
				if _, statErr := os.Stat(c.out); err == nil || !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("approval with a failed lookup: %v, %s: %v", err, c.out, statErr)
				}
			}
		})
	}
}

// manualProse returns the submatches of pattern in the chapter's text.
func manualProse(t *testing.T, chapter, pattern string) []string {
	t.Helper()
	match := regexp.MustCompile(pattern).FindStringSubmatch(chapter)
	if match == nil {
		t.Fatalf("the manual has no instruction matching %q", pattern)
	}
	return match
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
	// Outside both instance roots, so a relative path in the manual misses.
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=", "python=" + python, "operator=" + m.binary, "configs=" + filepath.Dir(m.config), "states=" + filepath.Dir(dir)}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("manual command: %w\n%s", err, out)
	}
	return nil
}
