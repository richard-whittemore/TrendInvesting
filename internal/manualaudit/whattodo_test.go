package manualaudit

import (
	"os"
	"path/filepath"
	"regexp"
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
// in the manual (ADR 0019, "Alerting": the size-capped channel gets a shorter
// text; docs/manual/alerts-and-dashboard.md, "Where alerts go"). So every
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
		want := firstSentence(cs[len(cs)-1])
		if got := report.WhatToDo(placeholderTitle(title)); got != want {
			t.Errorf("alert %q: Pushover's what to do is %q; the first sentence of its row in %s is %q",
				title, got, rows[0].chapter, want)
		}
	}
}

// reporterTitles are the alert titles cmd/reporter sets itself, outside
// internal/report, whose what-to-do sentences are read from the manual too.
var reporterTitles = []string{
	"%s: account changed",
	"%s: the daily summary has no channel: name your own ntfy server",
	"%s: %s session used by another login",
	"%s: IB Gateway is logged in but IBKR's servers are unreachable",
}

// TestTheReportersOwnTitlesWhatToDoIsInTheManual: each of the reporter's own
// titles has its own sentence, found word for word, as a phone shows it, in
// a row of the manual.
func TestTheReportersOwnTitlesWhatToDoIsInTheManual(t *testing.T) {
	root := repoRoot(t)
	dir := filepath.Join(root, "docs", "manual")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var manual strings.Builder
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".md") {
			text, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(text), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "|") {
					for _, c := range cells(line) {
						manual.WriteString(plainText(c) + "\n")
					}
				}
			}
		}
	}
	fallback := report.WhatToDo("synthetic: a title no table knows")
	for _, title := range reporterTitles {
		do := report.WhatToDo(placeholderTitle(title))
		if do == fallback || !strings.Contains(manual.String(), strings.TrimSuffix(do, ".")) {
			t.Errorf("alert %q: what to do %q is not a manual row's sentence", title, do)
		}
	}
}
