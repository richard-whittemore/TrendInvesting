package manualaudit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The gate matches the configured account ID exactly (risklimit.Gate.SetKillSwitch).
// A shipped dry-run placeholder or instance name cannot address a paper account.
func TestOperatorExamplesAvoidLiteralAccountNames(t *testing.T) {
	literal := regexp.MustCompile(`--?account(?:=|\s+)['"]?(?:joint|boost|trad-ira|roth-ira)\b`)
	// The reporter uses the instance as a fallback label (manual glossary).
	reporter := regexp.MustCompile(`(?m)^/opt/trend-investing/bin/ti-reporter[ \t]+.*$`)
	for _, dir := range []string{"manual", "runbooks"} {
		paths, err := filepath.Glob(filepath.Join(repoRoot(t), "docs", dir, "*.md"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("list %s chapters: %v", dir, err)
		}
		for _, path := range paths {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			body := strings.ReplaceAll(string(raw), "\\\n", " ")
			for _, flag := range literal.FindAllString(reporter.ReplaceAllString(body, ""), -1) {
				t.Errorf("%s: %q should use account_id from the installed configuration", path, flag)
			}
		}
	}
}

// The engine reports a refusal after journal delivery, and its note can
// fail to reach disk (cmd/engine/operator.go, apply and refuse).
func TestKillSwitchChecksIncludeRefusalAndEffectiveState(t *testing.T) {
	const heading = "The kill switch"
	section := manualSection(t, "operator.md", heading)
	requireIn(t, section, heading, "engine: refused operator record", "the engine's refusal message")
	requireIn(t, section, heading, `\.refused`, "the refusal note")
	requireIn(t, section, heading, "last accepted", "which switch is in force")
	requireIn(t, section, heading, `sed -n 2p .*account_id`, "the command that shows the account the run uses")
}

// The replay's case rule covers both whole and embedded IDs. Operators
// need to know which names to check before sharing a report
// (docs/manual/shadow-replay.md, "What it never prints").
func TestReplayMaskingExplainsCase(t *testing.T) {
	const heading = "What it never prints"
	section := manualSection(t, "shadow-replay.md", heading)
	requireIn(t, section, heading, `upper-case [^.]*whole words?[^.]*inside [^.]*words?`, "the upper-case rule for both whole and embedded IDs")
	requireIn(t, section, heading, `lower-[^.]*mixed-case[^.]*start`, "where lower- and mixed-case matches may start")
}

// A fill during cancellation or one the engine refused can make the page's
// count too high. Step 5 applies ADR 0019's "One price basis" after step 4
// and keeps Boost's unlevered target on exit (ADR 0026, point 2).
func TestHandSaleQuantityAfterCancellation(t *testing.T) {
	const heading = "Selling by hand safely"
	section := manualSection(t, "states-and-kill-switch.md", heading)
	_, after, ok := strings.Cut(section, "4. **Confirm nothing is working.")
	if !ok {
		t.Fatal("missing confirmation at step 4")
	}
	_, after, ok = strings.Cut(after, "5. **")
	if !ok {
		t.Fatal("missing step 5 after confirmation")
	}
	step, _, ok := strings.Cut(after, "6. **")
	if !ok {
		t.Fatal("missing step 6 after sizing")
	}
	if strings.Contains(step, "the number the alert gives") {
		t.Error("step 5 still tells the owner to sell the alert's number")
	}
	for _, want := range []string{
		"At IBKR, check this order's executions",
		"shares you hold now, net liquidation and the current price",
		"alert's number only as a cross-check",
		"a fill the engine refused",
		"a fill during cancellation",
		"Never sell more shares than IBKR shows you hold now",
		"Boost's exit also targets 98%",
		"at or below 98% of net liquidation, sell nothing",
		"(position value − 0.98 × net liquidation) ÷ price",
		"Round down to whole shares",
		"If that leaves zero, sell nothing",
		"For an IRA, skip the 98% calculation",
		"Do not sell if a figure is missing, or the price or net liquidation is zero or negative",
		"market value",
		"call IBKR",
		"A fresh run starts with the kill switch off",
		"makes an alarm's sale anew",
		"do not sell by hand while the fresh run is running",
	} {
		if !strings.Contains(step, want) {
			t.Errorf("%s step 5 lacks %q", heading, want)
		}
	}
}

// An IRA hand sale needs one quantity for an exit and for a trim, from IBKR's
// executions, and none when the order's size is unknown (ADR 0026, point 2).
func TestIRAHandSaleQuantity(t *testing.T) {
	section := manualSection(t, "states-and-kill-switch.md", "Selling by hand safely")
	_, ira, ok := strings.Cut(section, "**In the Traditional IRA**")
	if !ok {
		t.Fatal("missing the IRA instructions")
	}
	for _, want := range []string{
		"one rule for a full exit and for a trim",
		"not the held-back page",
		"by more than the executions explain",
		"the order's original size minus every share IBKR's executions show sold",
		"never more than IBKR shows you hold now",
		"If that is zero or less, sell nothing",
		"If you cannot find the original size, do not sell",
	} {
		if !strings.Contains(ira, want) {
			t.Errorf("the IRA instructions lack %q", want)
		}
	}
}

// Every IRA page and runbook step that can end in a hand sale leads to the
// execution check ("Selling by hand safely", step 5), never to a bare sale.
func TestIRAHandSaleStepsPointToStepFive(t *testing.T) {
	for _, c := range []struct{ file, start, end string }{
		{"docs/runbooks/missed-rebalance.md", "4. **Check the quantity again.**", "5. **"},
		{"docs/runbooks/missed-rebalance.md", "4. **To sell now**", "5. **"},
		{"docs/manual/alerts-and-dashboard.md", "| `<instance>: sell of <instrument> incomplete after the session ending <day> (<n> shares outstanding)`, urgent", "\n"},
		{"docs/manual/alerts-and-dashboard.md", "| `<instance>: sell of <instrument> ended <how>, <n> shares still held`, urgent", "\n"},
	} {
		_, after, ok := strings.Cut(readRepoFile(t, c.file), c.start)
		if !ok {
			t.Errorf("%s lacks %q", c.file, c.start)
			continue
		}
		step, _, _ := strings.Cut(after, c.end)
		for _, want := range []string{"IBKR's", "executions", "#selling-by-hand-safely", "step 5"} {
			if !strings.Contains(step, want) {
				t.Errorf("%s, %q lacks %q", c.file, c.start, want)
			}
		}
		if strings.Contains(step, "; sell by hand;") {
			t.Errorf("%s, %q gives a bare sale", c.file, c.start)
		}
	}
}

// The failed-sale instructions must lead back to the broker check in
// "Selling by hand safely" before the owner chooses a quantity (ADR 0019).
func TestFailedSaleInstructionsPointToStepFive(t *testing.T) {
	for file, start := range map[string]string{
		"docs/runbooks/margin-warning.md":       "sale back to 98% failed",
		"docs/manual/alerts-and-dashboard.md":   "IBKR canceled or refused a sale back to 98%",
		"docs/manual/states-and-kill-switch.md": "sale back to 98% failed (<status>",
	} {
		text := strings.ReplaceAll(readRepoFile(t, file), "\n   ", " ")
		_, after, ok := strings.Cut(text, start)
		if !ok {
			t.Fatalf("%s lacks %q", file, start)
		}
		row, _, _ := strings.Cut(after, "\n")
		if !strings.Contains(row, "step 5") || !strings.Contains(row, "#selling-by-hand-safely") {
			t.Errorf("%s: failed sale needs a link to step 5 of Selling by hand safely", file)
		}
	}
}

// An order the engine has released waits in the adapter, so the adapter is
// stopped before the engine (docs/manual/engine.md, "Your instructions while
// it runs"). The two stop procedures state that order, and no chapter or
// runbook gives a command, or a pair joined by "then" or "also", in the other.
func TestStopProceduresNameTheAdapterFirst(t *testing.T) {
	for file, heading := range map[string]string{
		"engine.md": "Your instructions while it runs",
		"server.md": "Reading the logs and the kill switch on the server",
	} {
		requireIn(t, manualSection(t, file, heading), file+": "+heading,
			`(?is)stop the adapter first.*?systemctl\s+stop\s+ti-adapter.*?systemctl\s+stop\s+ti-engine@`, "the adapter stopped before the engine")
	}
	engineFirst := regexp.MustCompile("(?is)stop\\s+ti-engine@[^\\s`]*[`)]*[.,;]?\\s*(?:&&|then|also|and)\\s+(?:then\\s+|also\\s+)?[`(]*(?:sudo\\s+systemctl\\s+)?stop\\s+(?:ti-adapter|the\\s+adapter)")
	for _, dir := range []string{"manual", "runbooks"} {
		paths, err := filepath.Glob(filepath.Join(repoRoot(t), "docs", dir, "*.md"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("list %s chapters: %v", dir, err)
		}
		for _, path := range paths {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if found := engineFirst.FindString(string(raw)); found != "" {
				t.Errorf("%s stops the engine before the adapter: %q", path, found)
			}
		}
	}
}
