package manualaudit

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// mdLink is a Markdown link, whose text alone is kept on a phone.
var mdLink = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)

// plainText is a manual cell as a phone shows it: a link's text without its
// target, and no backticks or bold marks.
func plainText(cell string) string {
	cell = mdLink.ReplaceAllString(cell, "$1")
	return strings.NewReplacer("`", "", "**", "").Replace(cell)
}

// firstSentence is a cell's text up to its first full stop followed by a
// space, ending in a full stop.
func firstSentence(cell string) string {
	text := plainText(cell)
	if i := strings.Index(text, ". "); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSuffix(strings.TrimSpace(text), ".") + "."
}

// placeholderTitle fills a title format's every value with a synthetic word,
// as the reporter fills them in.
func placeholderTitle(format string) string {
	return verb.ReplaceAllStringFunc(format, func(v string) string {
		if v == "%%" {
			return "%"
		}
		return "synthetic"
	})
}

// TestEveryAlertsWhatToDoIsItsManualRowsFirstSentence: Pushover's page leads
// with what to do now, the first sentence of the alert's "What you do" cell
// in the manual (docs/manual/alerts-and-dashboard.md,
// "Pushover details"). So every
// alert title internal/report sends has that sentence, word for word as a
// phone shows the manual's cell, and an edit of the row that changes its
// first sentence fails here until the page follows.
func TestEveryAlertsWhatToDoIsItsManualRowsFirstSentence(t *testing.T) {
	root := repoRoot(t)
	titles := alertTitles(t, root)
	if len(titles) < 15 {
		t.Fatalf("found %d alert titles in internal/report; the reader of its titles is broken", len(titles))
	}
	chapters := readManual(t, root)
	for _, title := range titles {
		rows := matchedRows(chapters, titleCell(title))
		if len(rows) != 1 {
			continue // TestEveryAlertTitleIsExplainedInExactlyOneRow reports it
		}
		cs := cells(rows[0].row)
		cell := cs[len(cs)-1]
		if k, ok := keyedCells[title]; ok {
			for _, value := range k.values {
				want := clause(cell, k.label(value))
				if k.prefixed {
					want = firstSentence(cell) + " " + want
				}
				filled := placeholderTitle(title)
				filled = filled[:strings.LastIndex(filled, "synthetic")] + value + filled[strings.LastIndex(filled, "synthetic")+len("synthetic"):]
				if got := report.WhatToDo(filled); got != want {
					t.Errorf("alert %q at %s: Pushover's what to do is %q; its clause in its row in %s is %q",
						title, value, got, rows[0].chapter, want)
				}
			}
			continue
		}
		want := firstSentence(cell)
		if got := report.WhatToDo(placeholderTitle(title)); got != want {
			t.Errorf("alert %q: Pushover's what to do is %q; the first sentence of its row in %s is %q",
				title, got, rows[0].chapter, want)
		}
	}
}

// keyedCell is a "What you do" cell that gives one clause per value of the
// title's last value, each opening "<label>: ", after the cell's first
// sentence when prefixed.
type keyedCell struct {
	values   []string
	prefixed bool
	capital  bool
}

func (k keyedCell) label(value string) string {
	if k.capital {
		return strings.ToUpper(value[:1]) + value[1:]
	}
	return value
}

// keyedCells are the titles whose row gives one clause per level or reason
// (states-and-kill-switch.md, the margin cushion and the withheld sale to
// make by hand).
var keyedCells = map[string]keyedCell{
	"%s: margin cushion %s": {values: []string{"warning", "urgent", "clear"}, capital: true},
	"%s: sale of %s withheld, sell by hand (%s)": {
		values:   []string{"broker-values-unreadable", "non-positive-broker-values"},
		prefixed: true,
	},
	"%s: sale of %s withheld, check IBKR before any sale (%s)": {
		values:   []string{"unknown-working-sell"},
		prefixed: true,
	},
	"%s: sale of %s withheld, check IBKR by orderRef first (%s)": {
		values:   []string{"broker-values-unreadable", "unknown-working-sell", "non-positive-broker-values"},
		prefixed: true,
	},
}

// clause is a cell's clause that opens "<label>: ", up to its full stop.
func clause(cell, label string) string {
	text := plainText(cell)
	i := strings.Index(text, label+": ")
	if i < 0 {
		return ""
	}
	text = text[i:]
	if j := strings.Index(text, ". "); j >= 0 {
		text = text[:j]
	}
	return strings.TrimSuffix(strings.TrimSpace(text), ".") + "."
}

// reporterTitles are the alert titles cmd/reporter sets itself, outside
// internal/report, that reach Pushover. Those set by fmt.Sprintf are read
// from its source too, so a new one fails here until it is listed; the daily
// summary never reaches Pushover.
var reporterTitles = []string{
	"%s: account changed",
	"%s: the daily summary has no channel: name your own ntfy server",
	"%s: %s session used by another login",
	"%s: IB Gateway is logged in but IBKR's servers are unreachable",
	"%s: IB Gateway: IBKR's servers treated as unreachable (login status unknown)",
	// Built by concatenation, so the source reader above cannot see it.
	"%s: a log in the engine's folder repeats a key",
}

// TestTheReportersOwnTitlesWhatToDoIsInTheirOwnRow: each of the reporter's
// own titles has its own sentence, found word for word, as a phone shows it,
// in the "What you do" cell of a row that names that title.
func TestTheReportersOwnTitlesWhatToDoIsInTheirOwnRow(t *testing.T) {
	root := repoRoot(t)
	read, _ := titlesIn(parseDir(t, filepath.Join(root, "cmd", "reporter")))
	for _, title := range read {
		if title != "%s: daily summary %s" && !slices.Contains(reporterTitles, title) {
			t.Errorf("cmd/reporter sets the title %q, which reporterTitles does not list", title)
		}
	}
	rows := manualRows(t, root)
	fallback := report.WhatToDo("synthetic: a title no table knows")
	for _, title := range reporterTitles {
		do := report.WhatToDo(placeholderTitle(title))
		if do == fallback {
			t.Errorf("alert %q: no what to do of its own", title)
			continue
		}
		named, found := 0, false
		for _, row := range rows {
			cs := cells(row)
			if len(cs) < 2 || !namesTitle(title).MatchString(cs[0]) {
				continue
			}
			named++
			if strings.Contains(plainText(cs[len(cs)-1]), strings.TrimSuffix(do, ".")) {
				found = true
			}
		}
		if !found {
			t.Errorf("alert %q: what to do %q is in the last cell of none of the %d rows that name it", title, do, named)
		}
	}
}

// manualRows are every table row of the manual.
func manualRows(t *testing.T, root string) []string {
	t.Helper()
	dir := filepath.Join(root, "docs", "manual")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		text, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(text), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "|") {
				out = append(out, line)
			}
		}
	}
	return out
}

// namesTitle matches a first cell that writes the title, each value as a
// placeholder in angle brackets, or the Gateway's name the reporter fills in.
func namesTitle(format string) *regexp.Regexp {
	var b strings.Builder
	last := 0
	for _, loc := range verb.FindAllStringIndex(format, -1) {
		b.WriteString(regexp.QuoteMeta(format[last:loc[0]]))
		if format[loc[0]:loc[1]] == "%%" {
			b.WriteString("%")
		} else {
			b.WriteString("(?:<[^<>|`\n]+>|IB Gateway)")
		}
		last = loc[1]
	}
	b.WriteString(regexp.QuoteMeta(format[last:]))
	return regexp.MustCompile(b.String())
}

// TestEveryKeyedClauseIsAudited: every level or reason whatToDo gives a
// clause of its own is one keyedCells checks against its row, and a title
// with no keyed row has none, so no clause is sent without manual text
// behind it.
func TestEveryKeyedClauseIsAudited(t *testing.T) {
	for _, format := range report.WhatToDoTitles() {
		got := report.WhatToDoValues(format)
		slices.Sort(got)
		want := slices.Clone(keyedCells[format].values)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%q: whatToDo has clauses for %q, the audit checks %q", format, got, want)
		}
	}
}

// TestSellingByHandSafelySaysOnlyPushoverLacksTheFullAlert: the manual says
// where the full alert is when the phone line sends the owner to it
// (states-and-kill-switch.md, "Selling by hand safely";
// alerts-and-dashboard.md, "Pushover details").
func TestSellingByHandSafelySaysOnlyPushoverLacksTheFullAlert(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", "states-and-kill-switch.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, "## Selling by hand safely")
	if start < 0 {
		t.Fatal("no \"Selling by hand safely\" section")
	}
	section, _, _ := strings.Cut(text[start+3:], "\n## ")
	const want = "Pushover shows only the title, one instruction, where the full text is and the alert key; your private ntfy server and the dashboard carry the full alert, so read it there before acting on a page whose instruction says to."
	if !strings.Contains(section, want) {
		t.Errorf("\"Selling by hand safely\" does not say %q", want)
	}
}
