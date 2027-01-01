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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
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
		release := releaseCommand(t, chapter, engage)
		wrong := func(script string) string {
			return strings.Replace(script, `-account "$account"`, `-account "$instance"`, 1)
		}
		// A switch dated an hour back sets the gate up, so the one under
		// test never shares its ID.
		earlier := replaceOnce(t, engage, " -detail ", " -at "+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)+" -detail ")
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

				// The running gate, not only the journal, must hold the
				// switch: an engaged one refuses an otherwise eligible order
				// (states-and-kill-switch.md, "The kill switch").
				refused, released := m.decide(t, engine, comp, sequence+1)
				killed := slices.Contains(refused, event.RefusedKillSwitch)
				if killed != action.engaged || action.engaged && released != 0 || !action.engaged && released == 0 {
					t.Fatalf("after the switch the running gate refused %v and released %d orders, want kill-switch refusal %t and orders released %t", refused, released, action.engaged, !action.engaged)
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

// decide feeds the running engine, from input sequence next, the adapter's
// inputs for one decision that orders from cash: Boost's first session, or
// the IRA's synthetic month. It returns the refusal reasons and the number
// of orders released.
func (m manualInstance) decide(t *testing.T, engine *replay.Engine, comp composition, next uint64) (refused []string, released int) {
	t.Helper()
	var inputs []fixtureInput
	if comp.strategyID == "momentum" {
		inputs = readMonth(t, momentumMonthPath)
	} else {
		at, price := boostSession(0), boostClose(0)
		view := func(label string) event.PriceView {
			return event.PriceView{View: label, Open: price, High: price, Low: price, Close: price, Volume: 1e6}
		}
		add := func(kind string, version uint32, id string, payload any) {
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			inputs = append(inputs, fixtureInput{Type: kind, SchemaVersion: version, ID: id, EventTime: at, Payload: raw})
		}
		add(event.CompletedBarEventType, event.CompletedBarAdjustedVersion, "bar:0", event.CompletedBarAdjustedPayload{
			CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: at, SplitAdjusted: view(event.ViewSplitAdjusted), Raw: view(event.ViewRaw)},
			Adjusted:            view(event.ViewAdjusted), AdjustedBase: "2024-01-02",
		})
		add(event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, "snapshot:0",
			event.AccountPositionsSnapshotPayload{AccountID: fixtureAccount, AsOf: at, Currency: "USD", NetLiquidation: 4000})
		add(event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, "mark:0",
			event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: price, Source: event.AdapterIBKR})
		add(event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session:0",
			event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
	}
	for _, in := range inputs {
		raw := bytes.ReplaceAll(in.Payload, []byte(`"account_id":"`+fixtureAccount+`"`), []byte(`"account_id":"`+m.account+`"`))
		out, err := engine.Apply(t.Context(), event.Envelope{
			ID: in.ID, Type: in.Type, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: in.SchemaVersion,
			EventTime: in.EventTime, RecordedAt: in.EventTime, Sequence: next, Source: feedSource(t, in.Type),
			StrategyVersion: comp.strategyVersion, ConfigurationHash: comp.configurationHash, PayloadHash: event.HashPayload(raw), Payload: raw,
		})
		if err != nil {
			t.Fatalf("decide %s: %v", in.ID, err)
		}
		next++
		for _, d := range out {
			switch d.Type {
			case event.OrderReleasedEventType:
				released++
			case event.OrderRefusedEventType:
				var p event.OrderRefusedPayload
				if err := json.Unmarshal(d.Payload, &p); err != nil {
					t.Fatal(err)
				}
				refused = append(refused, p.Reason)
			}
		}
	}
	return refused, released
}

// engageCommand is the chapter's engagement for this instance. Operator's
// "The kill switch" gives only Boost's block and the IRA as a change to its
// first line, so the IRA's first line is the one that instruction states.
func (m manualInstance) engageCommand(t *testing.T, chapter string) string {
	t.Helper()
	if chapter != "operator" {
		return manualCommand(t, chapter, "## The kill switch", "instance="+m.name+"\n")
	}
	boost := manualCommand(t, chapter, "## The kill switch", "instance=boost\n")
	if m.name == "boost" {
		return boost
	}
	section := manualSection(t, chapter, "## The kill switch")
	line := manualProse(t, section, "For the Traditional IRA, change the first line to `{}` or copy "+
		"[the IRA command](states-and-kill-switch.md#the-kill-switch).")
	_, rest, _ := strings.Cut(boost, "\n")
	return line[1] + "\n" + rest
}

// releaseCommand is the chapter's release of the switch engage sets, made
// as the chapter's "The kill switch" prose says, with the reason it asks
// for in place of the engagement's.
func releaseCommand(t *testing.T, chapter, engage string) string {
	t.Helper()
	section := manualSection(t, chapter, "## The kill switch")
	var release string
	if chapter == "operator" {
		change := manualProse(t, section, "To turn the switch off, change `{}` to `{}` and give the reason.")
		release = replaceOnce(t, engage, change[1], change[2])
	} else {
		state := manualProse(t, section, "To release the switch, run that account's block with `{}` and give the reason.")
		release = replaceOnce(t, engage, regexp.MustCompile(`-state \S+`).FindString(engage), state[1])
	}
	return replaceOnce(t, release, regexp.MustCompile(`-detail "[^"]*"`).FindString(release), `-detail "checks complete"`)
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
				// Service output masks account IDs (docs/manual/operator.md,
				// "Checking the switch"), so the refusal names the log's account in
				// its masked form only.
				logAccount := fmt.Sprintf("names account %q", shadow.MaskService(m.account))
				if err == nil || !strings.Contains(err.Error(), request) || !strings.Contains(err.Error(), logAccount) {
					t.Fatalf("want previous account mismatch, got %v", err)
				}
				if strings.Contains(err.Error(), m.account) {
					t.Fatalf("refusal prints the raw account ID: %v", err)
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
	lookup = manualCommand(t, "operator", "## Reading the account", "engine_account()")
	first = manualCommand(t, "operator", "### An account's first run", "sudo -u ti-trader operator approve -first-run")
	fresh = manualCommand(t, "operator", "## An approval", "sudo -u ti-trader operator approve -log")
	if m.name == "boost" {
		return lookup, first, fresh
	}
	throughout := manualProse(t, manualSection(t, "operator", "## An approval"),
		"For the Traditional IRA replace `{}` with `{}` throughout:")
	fresh = strings.ReplaceAll(fresh, throughout[1], throughout[2])
	ira := manualProse(t, manualSection(t, "operator", "### An account's first run"),
		"For an IRA, add `{}` (the default is `boost`), leave out `{}` (it is refused with `-strategy momentum`), "+
			"use `{}` and put the same instance in `-out` (`engines/{i}/...`).")
	first = replaceOnce(t, first, "-first-run ", "-first-run "+ira[1]+" ")
	first = replaceOnce(t, first, regexp.MustCompile(` `+regexp.QuoteMeta(ira[2])+` \S+`).FindString(first), "")
	first = replaceOnce(t, first, regexp.MustCompile(`-account "[^"]*"`).FindString(first), ira[3])
	first = replaceOnce(t, first, "/engines/boost/first-run-approval.json", "/engines/"+ira[4]+"/first-run-approval.json")
	return lookup, first, fresh
}

// replaceOnce replaces old with replacement in s, which must hold old
// exactly once, so a manual command that changed shape fails rather than
// passing unchanged.
func replaceOnce(t *testing.T, s, old, replacement string) string {
	t.Helper()
	if old == "" || strings.Count(s, old) != 1 {
		t.Fatalf("want %q exactly once in the manual's command:\n%s", old, s)
	}
	return strings.Replace(s, old, replacement, 1)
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
				calls, err := broken.runCalls(t, dir, m.engageCommand(t, chapter))
				files, readErr := os.ReadDir(inbox)
				if readErr != nil {
					t.Fatalf("%s: read the inbox: %v", chapter, readErr)
				}
				if err == nil || len(files) != 0 {
					t.Fatalf("%s: switch with a failed lookup wrote %v (%v)", chapter, files, err)
				}
				// The && after the read stops the block: no operator call.
				if len(calls) != 0 {
					t.Fatalf("%s: switch with a failed lookup ran operator %d times, want 0: %q", chapter, len(calls), calls)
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
				calls, err := broken.runCalls(t, dir, lookup+c.script)
				if _, statErr := os.Stat(c.out); err == nil || !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("approval with a failed lookup: %v, %s: %v", err, c.out, statErr)
				}
				// "Reading the account": the failed read passes an empty
				// -account to this instance's one approval, which operator
				// refuses, never a fallback account or instance.
				if len(calls) != 1 {
					t.Fatalf("approval with a failed lookup ran operator %d times, want 1: %q", len(calls), calls)
				}
				if account, out := flagValue(t, calls[0], "-account"), flagValue(t, calls[0], "-out"); account != "" || out != c.out {
					t.Fatalf("approval with a failed lookup ran operator %q, want -account \"\" and -out %s", calls[0], c.out)
				}
			}
		})
	}
}

// flagValue is the value of flag in one operator call, which must name it
// exactly once, as its own argument followed by a value. The other spellings
// Go's flag parser accepts count as naming it.
func flagValue(t *testing.T, call []string, flag string) string {
	t.Helper()
	value, ok := soleFlagValue(call, flag)
	if !ok {
		t.Fatalf("operator call %q does not name %s exactly once with a value", call, flag)
	}
	return value
}

func soleFlagValue(call []string, flag string) (string, bool) {
	named := func(arg string) bool {
		if strings.HasPrefix(arg, "--") {
			arg = arg[1:]
		}
		name, _, _ := strings.Cut(arg, "=")
		return name == flag
	}
	i := slices.IndexFunc(call, named)
	if i < 0 || call[i] != flag || i+1 >= len(call) || slices.IndexFunc(call[i+1:], named) >= 0 {
		return "", false
	}
	return call[i+1], true
}

// manualProse returns the submatches of the one instruction in text that
// reads as sentence, word for word but for line breaks and spacing. Each {}
// in sentence captures a code span's text; {i} captures an instance name.
// Text in a fenced code block is not an instruction.
// No match, or more than one, fails: the rehearsal runs only what the
// manual says, never a guess at it.
func manualProse(t *testing.T, text, sentence string) []string {
	t.Helper()
	matches := proseMatches(text, sentence)
	if len(matches) != 1 {
		t.Fatalf("want exactly one instruction reading %q, the manual has %d", sentence, len(matches))
	}
	return matches[0]
}

func proseMatches(text, sentence string) [][]string {
	words := strings.Fields(sentence)
	for i, w := range words {
		w = regexp.QuoteMeta(w)
		w = strings.ReplaceAll(w, `\{i\}`, "([^/`\\s]+)")
		words[i] = strings.ReplaceAll(w, `\{\}`, "([^`]+)")
	}
	var prose strings.Builder
	fenced := false
	for _, line := range strings.SplitAfter(text, "\n") {
		switch {
		case isFence(line):
			fenced = !fenced
			// No sentence reads across a code block.
			prose.WriteString("\x00\n")
		case !fenced:
			prose.WriteString(line)
		}
	}
	return regexp.MustCompile(strings.Join(words, `\s+`)).FindAllStringSubmatch(prose.String(), -1)
}

func isFence(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " "), "```")
}

// shownToReader is markdown without its HTML comments. A comment marker in a
// code block or code span is text the reader sees. An unclosed comment hides
// everything after it.
func shownToReader(markdown string) string {
	var shown strings.Builder
	fenced, commented := false, false
	for _, line := range strings.SplitAfter(markdown, "\n") {
		if !commented && (fenced || isFence(line)) {
			if isFence(line) {
				fenced = !fenced
			}
			shown.WriteString(line)
			continue
		}
		var kept strings.Builder
		for rest := line; rest != ""; {
			if commented {
				_, after, closed := strings.Cut(rest, "-->")
				if !closed {
					if strings.HasSuffix(rest, "\n") {
						kept.WriteString("\n")
					}
					break
				}
				rest, commented = after, false
				continue
			}
			switch {
			case strings.HasPrefix(rest, "<!--"):
				// The opening dashes may also close it: <!-->.
				rest, commented = rest[2:], true
			case rest[0] == '`':
				ticks := rest[:len(rest)-len(strings.TrimLeft(rest, "`"))]
				n := len(ticks)
				if end := strings.Index(rest[n:], ticks); end >= 0 {
					n += end + len(ticks)
				}
				kept.WriteString(rest[:n])
				rest = rest[n:]
			default:
				kept.WriteByte(rest[0])
				rest = rest[1:]
			}
		}
		if isFence(kept.String()) {
			fenced = !fenced
		}
		shown.WriteString(kept.String())
	}
	return shown.String()
}

// manualSection is the chapter's one section under heading, up to the
// next heading of the same or a higher level, without HTML comments.
// Lines inside code blocks, indented fences included, are never headings.
// A missing or repeated heading fails.
func manualSection(t *testing.T, chapter, heading string) string {
	t.Helper()
	section, found := sectionsIn(string(readFile(t, "../../docs/manual/"+chapter+".md")), heading)
	if found != 1 {
		t.Fatalf("%s.md has %d sections %q, want exactly one", chapter, found, heading)
	}
	return section
}

// sectionsIn returns markdown's last section under heading and how many
// sections carry that heading.
func sectionsIn(markdown, heading string) (section string, found int) {
	lines := strings.SplitAfter(shownToReader(markdown), "\n")
	level := strings.Index(heading, " ")
	start, end, fenced := 0, len(lines), false
	for i, line := range lines {
		if isFence(line) {
			fenced = !fenced
		}
		hashes := len(line) - len(strings.TrimLeft(line, "#"))
		if fenced || hashes == 0 || !strings.HasPrefix(line[hashes:], " ") {
			continue
		}
		if strings.TrimSuffix(line, "\n") == heading {
			found++
			start, end = i+1, len(lines)
		} else if found > 0 && end == len(lines) && hashes <= level {
			end = i
		}
	}
	return strings.Join(lines[start:end], ""), found
}

// manualCommand is the one code block in the chapter's section under
// heading whose body starts with start. None, or more than one, fails:
// the rehearsal never runs a block from another section or a guess
// between two.
func manualCommand(t *testing.T, chapter, heading, start string) string {
	t.Helper()
	found := commandsIn(manualSection(t, chapter, heading), start)
	if len(found) != 1 {
		t.Fatalf("%s.md %q has %d commands starting with %q, want exactly one", chapter, heading, len(found), start)
	}
	return found[0]
}

func commandsIn(section, start string) []string {
	blocks := strings.Split(section, "```")
	var found []string
	for i := 1; i < len(blocks)-1; i += 2 {
		_, body, _ := strings.Cut(blocks[i], "\n")
		if strings.HasPrefix(body, start) {
			found = append(found, body)
		}
	}
	return found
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
	_, err := m.runCalls(t, dir, script)
	return err
}

// runCalls is run, also returning the arguments of each operator call.
func (m manualInstance) runCalls(t *testing.T, dir, script string) ([][]string, error) {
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
    "-u ti-operator operator kill-switch"|"-u ti-trader operator approve") shift 3; printf '%s\n' "$#" "$@" >>"$calls"; "$operator" "$@" ;;
    *) return 97 ;;
  esac
}
`
	cmd := exec.Command("/bin/sh", "-c", sudo+script)
	// Outside both instance roots, so a relative path in the manual misses.
	cmd.Dir = t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	cmd.Env = []string{"PATH=", "python=" + python, "operator=" + m.binary, "configs=" + filepath.Dir(m.config), "states=" + filepath.Dir(dir), "calls=" + calls}
	var runErr error
	if out, err := cmd.CombinedOutput(); err != nil {
		runErr = fmt.Errorf("manual command: %w\n%s", err, out)
	}
	raw, err := os.ReadFile(calls)
	if errors.Is(err, os.ErrNotExist) {
		return nil, runErr
	} else if err != nil {
		t.Fatal(err)
	}
	// Each call is its argument count, then one argument per line.
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	var out [][]string
	for len(lines) > 0 {
		n, err := strconv.Atoi(lines[0])
		if err != nil || n < 0 || n >= len(lines) {
			t.Fatalf("unreadable operator calls %q", raw)
		}
		out, lines = append(out, lines[1:n+1]), lines[n+1:]
	}
	return out, runErr
}
