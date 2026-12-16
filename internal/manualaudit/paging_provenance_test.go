package manualaudit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestPagingRuleCommentsCiteADR(t *testing.T) {
	for _, c := range []struct {
		file  string
		names []string
	}{
		{"internal/report/paging.go", []string{"GatewayResetWaitAlert"}},
		{"cmd/reporter/gatewayjournal.go", []string{"resetNightEnd"}},
		{"cmd/reporter/receipts.go", []string{"keepReceipt", "queueReceiptCancellations", "retryReceiptCancellations", "discardUnscopedCancellations"}},
	} {
		file, names := c.file, c.names
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(repoRoot(t), file), nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if ok && fn.Name.Name == name && !strings.Contains(fn.Doc.Text(), "ADR 0019") {
					t.Errorf("%s: %s lacks rule provenance ADR 0019", file, name)
				}
			}
		}
	}
}

// escalateDefault is the escalation setting the reporter uses when
// TI_ESCALATE_AFTER is unset, read from the code that owns it
// (cmd/reporter/paging.go; ADR 0019).
func escalateDefault(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "cmd", "reporter", "paging.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`after := getenv\("TI_ESCALATE_AFTER"\)\s*if after == "" \{\s*after = "([a-z0-9]+)"`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("cmd/reporter/paging.go: cannot read the TI_ESCALATE_AFTER default")
	}
	return string(m[1])
}

// The manual states the escalation default the reporter and the shipped
// reporter.env both use, and the cancellation rules that keep a later incident's
// emergency out of an earlier request (ADR 0019; manual chapter
// alerts-and-dashboard.md, "Paging invariant"). Ordinary wording around them is
// not pinned.
func TestPagingManualSessionAndCancellationContract(t *testing.T) {
	const invariant = "Paging invariant"
	text := manualSection(t, "alerts-and-dashboard.md", invariant)
	def := escalateDefault(t)
	requireIn(t, text, invariant, regexp.QuoteMeta("`TI_ESCALATE_AFTER` at its default `"+def+"`"), "the escalation default the reporter uses")
	requireIn(t, text, invariant, `cancels only the receipts captured for that incident`, "that a retry cancels only that incident's receipts")
	requireIn(t, text, invariant, `retried when that incident's delivery or recovery processing runs and its channel is configured and available`, "that failed cancellations are retried only while the channel is configured and available")
	requireIn(t, text, invariant, `An explicit maintenance hold on the Gateway returns before its delivery routing`, "that a Gateway maintenance hold returns before delivery routing")
	requireIn(t, text, invariant, `a new incident's emergency is never added to an older request`, "that a new incident's emergency is never added to an older cancellation")
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy", "etc", "reporter.env.example"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "TI_ESCALATE_AFTER="+def+"\n") {
		t.Errorf("shipped paging default is not %s, the reporter's own default", def)
	}
}

// The server manual states the reporter's escalation default where it explains
// the Gateway logout page (cmd/reporter/paging.go; ADR 0019).
func TestPagingServerManualUsesSessionDefault(t *testing.T) {
	const logout = "The Gateway is logged out"
	text := manualSection(t, "server.md", logout)
	requireIn(t, text, logout, regexp.QuoteMeta("default `"+escalateDefault(t)+"`"), "the escalation default the reporter uses")
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", "server.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "default 30m") {
		t.Error("server manual still promises a duration default instead of the reporter's own")
	}
}

// The receipt cancellation and quiet-window rules sit in the "Paging invariant"
// section, and the class each alert row gives sits in the chapter's index of
// which chapter explains each alert (ADR 0019). A capital-safety receipt is never
// cancelled except on recovery, so that pin stays and is scoped to its section.
func TestPagingManualReceiptClassAndChapterIndex(t *testing.T) {
	const invariant, index = "Paging invariant", "Which chapter explains each alert"
	for _, c := range []struct {
		section string
		phrases []string
	}{
		{invariant, []string{
			"On entry to a quiet IBKR window, the reporter cancels only outstanding Pushover emergencies that were operational when sent; on recovery, it cancels all outstanding emergencies for that incident.",
			"The class is recorded with each receipt at send time; a capital-safety receipt is never cancelled except on recovery.",
			"Only a channel's first delivery inside a window carries the marking; a channel already told before the window opened gets no further message about the incident until the window closes, when its reminders resume.",
		}},
		{index, []string{
			"| `<host>: IB Gateway is logged out` (the server's name) | Class: operational. urgent, reminded under the paging policy (no more than hourly; per escalation period if longer) while eligible |",
			"| `<host>: IB Gateway is logged in but IBKR's servers are unreachable` | Class: operational; same Gateway incident, reminded under the paging policy (no more than hourly; per escalation period if longer) while eligible.",
			"| `<host>: <unit> failed` (the server's name and the failed unit's, such as `ti-adapter-boost.service`) | Class: operational; capital-safety for an engine, adapter or Gateway failure near a session. urgent |",
		}},
	} {
		text := manualSection(t, "alerts-and-dashboard.md", c.section)
		for _, phrase := range c.phrases {
			if !strings.Contains(text, phrase) {
				t.Errorf("manual section %q missing receipt/class contract: %s", c.section, phrase)
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", "alerts-and-dashboard.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(string(raw)), " ")
	for _, stale := range []string{"reminded hourly once escalated", "a refusal after 01:00 ET pages as a logout"} {
		if strings.Contains(text, stale) {
			t.Errorf("manual still says %q; reminders follow the paging policy and the reset-wait page follows the clock", stale)
		}
	}
}

// The reset evidence the reporter reads is the filtered set the manual lists in
// its Gateway logout section (cmd/reporter/gatewayjournal.go; ADR 0019).
func TestPagingServerManualDescribesFilteredResetEvidence(t *testing.T) {
	const logout = "The Gateway is logged out"
	text := manualSection(t, "server.md", logout)
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", "server.md"))
	if err != nil {
		t.Fatal(err)
	}
	whole := strings.Join(strings.Fields(string(raw)), " ")
	for _, obsolete := range []string{"The newest `gateway-start:` line being", "The newest gateway-start line records"} {
		if strings.Contains(whole, obsolete) {
			t.Errorf("manual still uses unfiltered reset evidence: %s", obsolete)
		}
	}
	for _, want := range []string{
		"Only matching login, reset-wait and start-state evidence participates",
		"Unrelated `gateway-start:` diagnostics do not change the state",
		"strictly newer than the newest completed-login timestamp",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("manual section %q missing filtered reset rule: %s", logout, want)
		}
	}
}
