package report

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// TestEveryTitleTakesItsOwnWhatToDo: a title rendered from each format of
// the table, its values filled with words that could themselves read as
// another title's ("x withheld"), takes that format's own
// sentence, so a title two formats match takes the more specific one
// ("order X not acknowledged" is not "order X acknowledged").
func TestEveryTitleTakesItsOwnWhatToDo(t *testing.T) {
	formats := WhatToDoTitles()
	if len(formats) != len(whatToDo) || len(formats) < 30 {
		t.Fatalf("WhatToDoTitles gives %d formats of %d", len(formats), len(whatToDo))
	}
	for i, format := range formats {
		for _, fill := range []string{"joint", "x withheld", "98%"} {
			title := titleVerb.ReplaceAllStringFunc(format, func(v string) string {
				if v == "%%" {
					return "%"
				}
				return fill
			})
			if whatToDo[i].by != nil {
				if got := matchFormat(title); got != format {
					t.Errorf("%q (from %q) takes %q", title, format, got)
				}
				continue
			}
			if got := WhatToDo(title); got != whatToDo[i].do {
				t.Errorf("%q (from %q) takes %q, want %q", title, format, got, whatToDo[i].do)
			}
		}
	}
}

func TestAnUnknownTitlePointsToTheManualsIndexOfAlerts(t *testing.T) {
	got := WhatToDo("joint: a title no table knows")
	if got != whatToDoFallback || !strings.Contains(got, "Which chapter explains each alert") {
		t.Errorf("WhatToDo = %q", got)
	}
	if f := matchFormat("joint: a title no table knows"); f != "" {
		t.Errorf("an unknown title selects the format %q", f)
	}
}

// TestTheMarginCushionPageGivesItsLevelsOwnInstruction: the urgent level,
// the only one paged as an emergency, is not told the warning's same-day
// check, and a clear says nothing is to be done (states-and-kill-switch.md,
// the margin cushion row, one clause per level).
func TestTheMarginCushionPageGivesItsLevelsOwnInstruction(t *testing.T) {
	for level, prefix := range map[string]string{"warning": "Warning: ", "urgent": "Urgent: ", "clear": "Clear: "} {
		if got := WhatToDo("joint: margin cushion " + level); !strings.HasPrefix(got, prefix) {
			t.Errorf("level %s: %q", level, got)
		}
	}
	if got := WhatToDo("joint: margin cushion synthetic"); got != whatToDoFallback {
		t.Errorf("an unknown level takes %q, want the fallback", got)
	}
}

// TestTheUrgentMarginPageIsTrueWhateverTheSaleDid: the clause is chosen by
// the title alone, so it cannot know whether the sale back to 98% went at
// once, waits for a fresh account reading or is spent and left to the owner
// (ADR 0019, amendment of 2026-10-17, reading 1). It names all three, states
// none as fact, sends the owner to the texts that say which, and puts the
// guard before the hand sale (states-and-kill-switch.md, "Selling by hand
// safely", step 1).
func TestTheUrgentMarginPageIsTrueWhateverTheSaleDid(t *testing.T) {
	got := WhatToDo("joint: margin cushion urgent")
	for _, want := range []string{
		"the automatic sale may go at once, wait for a fresh account reading, or be left to you",
		"read this alert's full text and the sale's own alerts",
		"if they say it waits and it matters now, or that you must sell",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("urgent lacks %q: %q", want, got)
		}
	}
	if strings.Contains(got, "the automatic sale waits") {
		t.Errorf("urgent states as fact that the sale waits: %q", got)
	}
	guard, sell := strings.Index(got, "first stop the adapter, then the engine"), strings.Index(got, "sell back to 98%")
	if guard < 0 || sell < guard {
		t.Errorf("urgent does not put the guard before the hand sale: %q", got)
	}
}

// handSaleGuard is the step every hand sale waits for (states-and-kill-switch.md,
// "Selling by hand safely", step 1).
const handSaleGuard = "stop the adapter, then the engine"

// handSaleCitation is the manual section a guarded page cites, whose name
// says "by hand".
const handSaleCitation = "\"Selling by hand safely\""

// handSaleConditional is a sale stated as a condition whose first step is the
// guard ("if ... you must sell by hand, first stop the adapter, then the engine").
var handSaleConditional = regexp.MustCompile(`\bif [^.;()]*\bsell[^.;()]* by hand(?: now)?, first ` + handSaleGuard)

// handSaleProblems checks a table's hand-sale pages and returns what is wrong
// with them, and how many clauses it held to the guard. A page marked byHand
// carries the guard steps before any hand sale in each of its clauses, unless
// the clause is exempt with a reason; a page not marked says nothing of a
// hand sale, so one that does is reported as needing its mark. textOf gives
// the page text of an entry for one clause: a key of its by map, "synthetic"
// for a value the table does not know, or "x" for an entry without clauses.
func handSaleProblems(table []whatToDoEntry, textOf func(w whatToDoEntry, value string) string) (problems []string, held int) {
	for _, w := range table {
		values := []string{"x"}
		if w.by != nil {
			values = []string{"synthetic"}
			for v := range w.by {
				values = append(values, v)
			}
		}
		if w.byHand != nil {
			for key, reason := range w.byHand.exempt {
				if strings.TrimSpace(reason) == "" {
					problems = append(problems, fmt.Sprintf("%q: the exemption of clause %q gives no reason", w.format, key))
				}
			}
		}
		for _, value := range values {
			got := textOf(w, value)
			bare := strings.ReplaceAll(got, handSaleCitation, "")
			speaks := strings.Contains(bare, "by hand") || strings.Contains(bare, "hand sale")
			key := ""
			if _, ok := w.by[value]; ok {
				key = value
			}
			if w.byHand == nil {
				if speaks {
					problems = append(problems, fmt.Sprintf("%q: %q speaks of a hand sale but the page is not marked byHand", w.format, got))
				}
				continue
			}
			if _, exempt := w.byHand.exempt[key]; exempt {
				continue
			}
			held++
			if w.by != nil && value == "synthetic" && !strings.Contains(got, whatToDoFallback) {
				problems = append(problems, fmt.Sprintf("%q: an unknown value does not point to the manual: %q", w.format, got))
			}
			if w.by != nil && value != "synthetic" && !strings.Contains(strings.ToLower(got), value+": ") {
				problems = append(problems, fmt.Sprintf("%q: %q has no clause of its own for %q", w.format, got, value))
			}
			if !strings.Contains(got, handSaleGuard) || strings.Contains(got, "the page gives") {
				problems = append(problems, fmt.Sprintf("%q: %q does not carry the guard steps itself", w.format, got))
				continue
			}
			at := strings.Index(got, handSaleGuard)
			excused := handSaleConditional.FindAllStringIndex(got, -1)
			for _, sale := range []string{"sell back to 98%", "by hand", "hand sale"} {
				for from := 0; ; {
					j := strings.Index(got[from:], sale)
					if j < 0 {
						break
					}
					i := from + j
					from = i + len(sale)
					if i >= at || inCitation(got, i, handSaleCitation) || inSpan(excused, i) {
						continue
					}
					if sale == "hand sale" && (strings.HasSuffix(got[:i], "before any ") || strings.HasSuffix(got[:i], "Before any ")) {
						continue
					}
					problems = append(problems, fmt.Sprintf("%q: %q puts the hand sale (%q at %d) before the guard steps", w.format, got, sale, i))
				}
			}
		}
	}
	return problems, held
}

// TestEverySellByHandPageCarriesTheGuardSteps: every page of the table marked
// byHand says, before any hand sale, to stop the adapter, then the engine
// (states-and-kill-switch.md, "Selling by hand safely", step 1), so a hand
// sale cannot go out beside the program's; each reason has its own clause, and
// an unknown reason keeps the guard and points to the manual. The pages are
// rendered through WhatToDo from the table, each keyed clause and an unknown
// value, so a page added later is held to the guard too.
func TestEverySellByHandPageCarriesTheGuardSteps(t *testing.T) {
	problems, held := handSaleProblems(whatToDo, func(w whatToDoEntry, value string) string {
		n, verbs := 0, 0
		for _, v := range titleVerb.FindAllString(w.format, -1) {
			if v != "%%" {
				verbs++
			}
		}
		title := titleVerb.ReplaceAllStringFunc(w.format, func(v string) string {
			if v == "%%" {
				return "%"
			}
			n++
			if n == 1 {
				return "joint"
			}
			if n == verbs {
				return value
			}
			return "SPY"
		})
		if f := matchFormat(title); f != w.format {
			t.Fatalf("%q (from %q) selects %q", title, w.format, f)
		}
		return WhatToDo(title)
	})
	for _, p := range problems {
		t.Error(p)
	}
	if held < 6 {
		t.Fatalf("only %d sell-by-hand clauses held to the guard: the test checks too little", held)
	}
	if got := WhatToDo("joint: sale of SPY withheld, sell by hand (unknown-working-sell)"); !strings.Contains(got, "CONTAINMENT REQUIRED") {
		t.Errorf("unknown-working-sell does not say CONTAINMENT REQUIRED: %q", got)
	}
}

// TestAHandSalePageNeedsItsMarkItsGuardOrAReasonedExemption: the check of the
// table catches a page added without the guard, whether or not its wording
// says "by hand": a page marked byHand without the guard fails, a page that
// speaks of a hand sale without the mark fails, and an exemption without a
// reason fails; a marked page with the guard and an exempt page with a reason
// pass (states-and-kill-switch.md, "Selling by hand safely", step 1).
func TestAHandSalePageNeedsItsMarkItsGuardOrAReasonedExemption(t *testing.T) {
	text := func(w whatToDoEntry, _ string) string { return w.do }
	guarded := "Before any hand sale, stop the adapter, then the engine (\"Selling by hand safely\", step 1)."
	for _, c := range []struct {
		name  string
		entry whatToDoEntry
		want  string // a substring of a problem; "" when none
	}{
		{"marked with the guard", whatToDoEntry{"%s: a", guarded, nil, &byHand{}}, ""},
		{"marked, no guard, no hand wording", whatToDoEntry{"%s: b", "Place a sell order at IBKR yourself.", nil, &byHand{}}, "does not carry the guard"},
		{"marked, sells before the guard", whatToDoEntry{"%s: c", "Sell by hand, then stop the adapter, then the engine.", nil, &byHand{}}, "before the guard"},
		{"unmarked, speaks of a hand sale", whatToDoEntry{"%s: d", "Sell it by hand.", nil, nil}, "not marked byHand"},
		{"unmarked, says nothing of a sale", whatToDoEntry{"%s: e", "Nothing.", nil, nil}, ""},
		{"exempt with a reason", whatToDoEntry{"%s: f", "Run the check by hand.", nil, &byHand{exempt: map[string]string{"": "a check, not an order"}}}, ""},
		{"exempt without a reason", whatToDoEntry{"%s: g", "Run the check by hand.", nil, &byHand{exempt: map[string]string{"": " "}}}, "gives no reason"},
	} {
		problems, _ := handSaleProblems([]whatToDoEntry{c.entry}, text)
		if c.want == "" && len(problems) != 0 {
			t.Errorf("%s: unexpected problems %q", c.name, problems)
		}
		if c.want != "" && !strings.Contains(strings.Join(problems, "\n"), c.want) {
			t.Errorf("%s: no problem containing %q in %q", c.name, c.want, problems)
		}
	}
}

// inCitation reports whether the text at i lies inside an occurrence of the
// cited section name.
func inCitation(s string, i int, citation string) bool {
	for from := 0; ; {
		j := strings.Index(s[from:], citation)
		if j < 0 {
			return false
		}
		if from+j <= i && i < from+j+len(citation) {
			return true
		}
		from += j + len(citation)
	}
}

// inSpan reports whether i lies inside one of the spans.
func inSpan(spans [][]int, i int) bool {
	for _, sp := range spans {
		if sp[0] <= i && i < sp[1] {
			return true
		}
	}
	return false
}

// TestAnInstanceGatewaysTitleTakesItsInstancesInstruction: the reporter names
// a per-instance Gateway "IB Gateway (<instance>)" in its titles
// (server.md, "The Traditional IRA's Gateway"); its page gives the joint
// Gateway's instruction with that instance's unit and login-failures file.
func TestAnInstanceGatewaysTitleTakesItsInstancesInstruction(t *testing.T) {
	for _, c := range []struct{ title, want string }{
		{"host: IB Gateway (trad-ira) is logged out", "sudo systemctl restart ti-gateway@trad-ira"},
		{"host: IB Gateway (trad-ira) is logged out", "/var/lib/ti-gateway-trad-ira/login-failures"},
		{"host: IB Gateway (trad-ira) reset wait", "Let the bounded reset wait finish."},
		{"host: IB Gateway (trad-ira) is logged in but IBKR's servers are unreachable", "sudo systemctl restart ti-gateway@trad-ira"},
	} {
		if got := WhatToDo(c.title); !strings.Contains(got, c.want) {
			t.Errorf("%q: %q lacks %q", c.title, got, c.want)
		}
	}
}

// TestNoSentenceRefersToWhatThePageLacks: a page carries the title, one
// instruction, where the full text is and the key, so no instruction points
// at a neighbouring manual row or at steps the page does not give.
func TestNoSentenceRefersToWhatThePageLacks(t *testing.T) {
	for _, w := range whatToDo {
		for _, s := range []string{w.do} {
			for _, bad := range []string{"the rows below", "row above", "next row", "the page names", "Read the page", "the page gives", "\", above", "In both cases", "in the page", "those ", "the alert names", "the named"} {
				if strings.Contains(s, bad) {
					t.Errorf("%q: %q refers to %q", w.format, s, bad)
				}
			}
		}
		for _, s := range w.by {
			if strings.Contains(s, "above") || strings.Contains(s, "below") {
				t.Errorf("%q: %q refers to a neighbouring row", w.format, s)
			}
		}
	}
}

// TestAValueCannotSelectAnotherFormat: a title takes its own format's
// instruction even when a value that ends the title (a level, the open alerts
// at start, a channel) holds another format's fixed text, whichever format
// it is. The account or host before the first colon never holds one, and a
// value with fixed text after it is one of the reporter's tokens (an
// instrument, an order ID, a reason, a unit).
func TestAValueCannotSelectAnotherFormat(t *testing.T) {
	for i, format := range WhatToDoTitles() {
		for _, other := range WhatToDoTitles() {
			fill := strings.TrimPrefix(titleVerb.ReplaceAllString(other, "x"), "x: ")
			n := 0
			title := titleVerb.ReplaceAllStringFunc(format, func(v string) string {
				if v == "%%" {
					return "%"
				}
				n++
				switch {
				case n == 1:
					return "joint"
				case n < len(titleVerb.FindAllString(format, -1)) || !strings.HasSuffix(format, "%s"):
					return "SPY"
				}
				return fill
			})
			if got := matchFormat(title); got != whatToDo[i].format {
				t.Errorf("%q (from %q, a value %q) selects %q", title, format, fill, got)
			}
		}
	}
}

// TestAStateAtStartTitleTakesItsAlertsOwnInstruction: an open alert re-sent
// to a channel at the reporter's start has its title begin
// StateAtStartTitle (alerts-and-dashboard.md, the state at reporter start
// row), and its page gives the same instruction as the alert's own, the
// guard and CONTAINMENT REQUIRED of a sale to make by hand included.
func TestAStateAtStartTitleTakesItsAlertsOwnInstruction(t *testing.T) {
	titles := []string{
		"joint: sale of SPY withheld, sell by hand (unknown-working-sell)",
		"joint: sale of SPY withheld, sell by hand (broker-values-unreadable)",
		"joint: sale back to 98% refused, sell by hand (SPY)",
		"joint: margin cushion urgent",
		"host: IB Gateway (trad-ira) is logged out",
	}
	for _, format := range WhatToDoTitles() {
		titles = append(titles, titleVerb.ReplaceAllStringFunc(format, func(v string) string {
			if v == "%%" {
				return "%"
			}
			return "joint"
		}))
	}
	for _, title := range titles {
		want := WhatToDo(title)
		if got := WhatToDo(StateAtStartTitle + title); got != want {
			t.Errorf("%q: %q, want its own %q", StateAtStartTitle+title, got, want)
		}
	}
	if got := WhatToDo(StateAtStartTitle + "joint: sale of SPY withheld, sell by hand (unknown-working-sell)"); !strings.Contains(got, "CONTAINMENT REQUIRED") || !strings.Contains(got, "stop the adapter, then the engine") {
		t.Errorf("the marked unknown-working-sell page lacks the guard: %q", got)
	}
}

// WhatToDoValues gives exactly the keys of each format's own clauses, so the
// manual audit holds every keyed clause to the manual; an unknown format has
// none.
func TestWhatToDoValuesAreEachFormatsOwnKeys(t *testing.T) {
	keyed := 0
	for _, w := range whatToDo {
		got := WhatToDoValues(w.format)
		if len(got) != len(w.by) {
			t.Fatalf("%q: WhatToDoValues gives %d values, the table has %d", w.format, len(got), len(w.by))
		}
		for _, v := range got {
			if _, ok := w.by[v]; !ok {
				t.Fatalf("%q: WhatToDoValues gives %q, which the table does not key", w.format, v)
			}
		}
		if len(w.by) > 0 {
			keyed++
		}
	}
	if keyed == 0 {
		t.Fatal("no format has keyed clauses: the test checks nothing")
	}
	if got := WhatToDoValues("not a format the table knows"); len(got) != 0 {
		t.Fatalf("an unknown format gives %v, want none", got)
	}
}

// TestSellEndedPageNamesTheInstancesUnitsNotTheMarginAccountsProcedure: the
// page for a sell that ended with shares held is raised for any instance, so
// it names that instance's adapter and engine units and does not send the
// owner to the margin account's hand-sale procedure, whose step 1 stops the
// margin account's own units.
func TestSellEndedPageNamesTheInstancesUnitsNotTheMarginAccountsProcedure(t *testing.T) {
	got := WhatToDo("trad-ira: sell of SPY ended part-filled, 3 shares still held")
	for _, want := range []string{"ti-adapter@<instance>", "ti-engine@<instance>", "stop the adapter, then the engine"} {
		if !strings.Contains(got, want) {
			t.Errorf("page lacks %q: %q", want, got)
		}
	}
	for _, bad := range []string{"Selling by hand safely", "ti-adapter-boost", "ti-engine@boost"} {
		if strings.Contains(got, bad) {
			t.Errorf("page cites the margin account's procedure (%q): %q", bad, got)
		}
	}
}
