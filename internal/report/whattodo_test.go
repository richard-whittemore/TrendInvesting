package report

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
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
// guard: "you must sell" or "if you sell", then ", first stop the adapter, then
// the engine" with no comma between. Only those words are covered, so any
// other sale before the guard is still found.
var handSaleConditional = regexp.MustCompile(`(?i)\b(?:you must sell|if you sell)\b[^.;(),]*, first ` + handSaleGuard)

// handSaleWords finds the words of a sale: the word sell or sale in any
// case and form, "by hand" and "hand sale".
var handSaleWords = regexp.MustCompile(`(?i)\b(?:sell|sells|selling|sale|sales|sold)\b|\bby hand\b|\bhand sale\b`)

// beforeAnyHandSale is the guard's own pointer ("Before any hand sale, stop
// ..."), which names a sale it forbids until the guard is done.
var beforeAnyHandSale = regexp.MustCompile(`(?i)\bbefore any hand sale\b`)

// masked returns s with the citation, each phrase and each span blanked to
// spaces of the same length, so positions in it are positions in s.
func masked(s string, phrases []string, spans [][]int) string {
	b := []byte(s)
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			b[i] = ' '
		}
	}
	for _, ph := range append([]string{handSaleCitation}, phrases...) {
		for from := 0; ph != ""; {
			j := strings.Index(string(b[from:]), ph)
			if j < 0 {
				break
			}
			blank(from+j, from+j+len(ph))
			from += j + len(ph)
		}
	}
	for _, sp := range spans {
		blank(sp[0], sp[1])
	}
	return string(b)
}

// handSaleProblems checks a table's pages for a hand sale and returns what is
// wrong, and how many clauses it held to the guard. A page whose clause says
// sell, sale, "by hand" or "hand sale" (outside the cited section's name)
// must be marked byHand. A marked clause carries the guard steps, and no word
// of a sale comes before them, except the phrases its describes entry names
// with a reason (a clause that tells of a sale without ordering one). A
// clause the mark exempts carries no word of a sale but the phrases its
// exemption names with a reason, so a rewording that orders a sale fails.
// textOf gives the text of an entry for one clause: a key of its by map,
// "synthetic" for a value the table does not know, or "x" for an entry with
// no clauses.
func handSaleProblems(table []whatToDoEntry, textOf func(w whatToDoEntry, value string) string) (problems []string, held int) {
	add := func(format, f string, a ...any) {
		problems = append(problems, fmt.Sprintf("%q: ", format)+fmt.Sprintf(f, a...))
	}
	checkAllowance := func(w whatToDoEntry, what string, key string, a allowance) {
		if strings.TrimSpace(a.reason) == "" {
			add(w.format, "the %s of clause %q gives no reason", what, key)
		}
	}
	for _, w := range table {
		values := []string{"x"}
		if w.by != nil {
			values = []string{"synthetic"}
			for v := range w.by {
				values = append(values, v)
			}
		}
		if w.byHand != nil {
			for key, a := range w.byHand.exempt {
				checkAllowance(w, "exemption", key, a)
			}
			for key, a := range w.byHand.describes {
				checkAllowance(w, "describes entry", key, a)
				if len(a.phrases) == 0 {
					add(w.format, "the describes entry of clause %q names no phrase", key)
				}
			}
		}
		for _, value := range values {
			got := textOf(w, value)
			key := ""
			if _, ok := w.by[value]; ok {
				key = value
			}
			if w.byHand == nil {
				if m := handSaleWords.FindString(masked(got, nil, nil)); m != "" {
					add(w.format, "%q says %q but the page is not marked byHand", got, m)
				}
				continue
			}
			for _, ph := range append(append([]string{}, w.byHand.exempt[key].phrases...), w.byHand.describes[key].phrases...) {
				if !strings.Contains(got, ph) {
					add(w.format, "clause %q no longer says %q, which its allowance names", key, ph)
				}
			}
			if ex, exempt := w.byHand.exempt[key]; exempt {
				if m := handSaleWords.FindString(masked(got, ex.phrases, nil)); m != "" {
					add(w.format, "the exempt clause %q says %q beyond what its exemption names: %q", key, m, got)
				}
				continue
			}
			held++
			if w.by != nil && value == "synthetic" && !strings.Contains(got, whatToDoFallback) {
				add(w.format, "an unknown value does not point to the manual: %q", got)
			}
			if w.by != nil && value != "synthetic" && !strings.Contains(strings.ToLower(got), value+": ") {
				add(w.format, "%q has no clause of its own for %q", got, value)
			}
			if !strings.Contains(got, handSaleGuard) || strings.Contains(got, "the page gives") {
				add(w.format, "%q does not carry the guard steps itself", got)
				continue
			}
			at := strings.Index(got, handSaleGuard)
			spans := append(handSaleConditional.FindAllStringIndex(got, -1), beforeAnyHandSale.FindAllStringIndex(got, -1)...)
			before := masked(got, w.byHand.describes[key].phrases, spans)[:at]
			if m := handSaleWords.FindString(before); m != "" {
				add(w.format, "%q puts a sale (%q) before the guard steps", got, m)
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
		return WhatToDo(phoneTitle(t, w.format, value))
	})
	for _, p := range problems {
		t.Error(p)
	}
	if held < 6 {
		t.Fatalf("only %d sell-by-hand clauses held to the guard: the test checks too little", held)
	}
	if got := WhatToDo("joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)"); !strings.Contains(got, "CONTAINMENT REQUIRED") {
		t.Errorf("unknown-working-sell does not say CONTAINMENT REQUIRED: %q", got)
	}
	// The unreadable sale's attempt is spent (ADR 0019, amended 2026-10-17:
	// a withheld sale that was attempted is the owner's to make), so its page
	// says so, which tells it apart from the not-positive page whose title is
	// the same and whose sale the program may still make.
	if got := WhatToDo("joint: sale of SPY withheld, sell by hand (broker-values-unreadable)"); !strings.Contains(got, "broker-values-unreadable: no retry; ") {
		t.Errorf("broker-values-unreadable does not say the program will not retry: %q", got)
	}
}

// phoneTitle renders a title of format with "joint" for the account, value
// for the last value and "SPY" for any other, and fails the test unless the
// title selects format.
func phoneTitle(t *testing.T, format, value string) string {
	t.Helper()
	n, verbs := 0, 0
	for _, v := range titleVerb.FindAllString(format, -1) {
		if v != "%%" {
			verbs++
		}
	}
	title := titleVerb.ReplaceAllStringFunc(format, func(v string) string {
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
	if f := matchFormat(title); f != format {
		t.Fatalf("%q (from %q) selects %q", title, format, f)
	}
	return title
}

// TestAHandSalePageNeedsItsMarkItsGuardOrAReasonedExemption: the check of the
// table fails closed on a page added without the guard, whatever its wording:
// a marked page without the guard, with the guard after the sale or with no
// reason on its exemption fails, a page that says sell or sale without the
// mark fails, and an exempt clause reworded to order a sale fails; a marked
// page with the guard and an exemption or description with a reason pass
// (states-and-kill-switch.md, "Selling by hand safely", step 1).
func TestAHandSalePageNeedsItsMarkItsGuardOrAReasonedExemption(t *testing.T) {
	text := func(w whatToDoEntry, value string) string {
		if c, ok := w.by[value]; ok {
			return strings.TrimSpace(w.do + " " + c)
		}
		return w.do
	}
	guarded := "Before any hand sale, stop the adapter, then the engine (\"Selling by hand safely\", step 1)."
	exempt := func(reason string, phrases ...string) *byHand {
		return &byHand{exempt: map[string]allowance{"": {reason, phrases}}}
	}
	for _, c := range []struct {
		name  string
		entry whatToDoEntry
		want  string // a substring of a problem; "" when none
	}{
		{"marked with the guard", whatToDoEntry{"%s: a", guarded, nil, &byHand{}}, ""},
		{"marked, no guard, no hand wording", whatToDoEntry{"%s: b", "Place an order at IBKR yourself.", nil, &byHand{}}, "does not carry the guard"},
		{"marked, sells before the guard", whatToDoEntry{"%s: c", "Sell by hand, then stop the adapter, then the engine.", nil, &byHand{}}, "before the guard"},
		{"marked, an earlier condition's sale before the guard", whatToDoEntry{"%s: c7", "If the account is above 98%, sell back to 98% at IBKR now, and if you must sell more, first stop the adapter, then the engine.", nil, &byHand{}}, "before the guard"},
		{"marked, the same with no commas", whatToDoEntry{"%s: c8", "If the account is above 98% sell back to 98% at IBKR now and if you must sell more, first stop the adapter, then the engine.", nil, &byHand{}}, "before the guard"},
		{"marked, sell with no hand wording, guard after", whatToDoEntry{"%s: c2", "Sell the shares at IBKR, then stop the adapter, then the engine.", nil, &byHand{}}, "before the guard"},
		{"marked, a condition names the guard first", whatToDoEntry{"%s: c3", "If you must sell, first stop the adapter, then the engine.", nil, &byHand{}}, ""},
		{"marked, describes a sale before the guard with a reason", whatToDoEntry{"%s: c4", "The sale may wait; if you must sell, first stop the adapter, then the engine.", nil,
			&byHand{describes: map[string]allowance{"": {"it tells of the program's sale", []string{"The sale may wait"}}}}}, ""},
		{"describes entry without a reason", whatToDoEntry{"%s: c5", "The sale may wait; if you must sell, first stop the adapter, then the engine.", nil,
			&byHand{describes: map[string]allowance{"": {"", []string{"The sale may wait"}}}}}, "gives no reason"},
		{"describes entry for words the text lost", whatToDoEntry{"%s: c6", guarded, nil,
			&byHand{describes: map[string]allowance{"": {"a reason", []string{"The sale may wait"}}}}}, "no longer says"},
		{"unmarked, says sell with no hand wording", whatToDoEntry{"%s: d", "Sell the shares at IBKR.", nil, nil}, "not marked byHand"},
		{"unmarked, says sell back to 98%", whatToDoEntry{"%s: d2", "Sell back to 98% at IBKR now.", nil, nil}, "not marked byHand"},
		{"unmarked, says by hand", whatToDoEntry{"%s: d3", "Do it by hand.", nil, nil}, "not marked byHand"},
		{"unmarked, says nothing of a sale", whatToDoEntry{"%s: e", "Nothing.", nil, nil}, ""},
		{"unmarked, cites the section by name only", whatToDoEntry{"%s: e2", "Read \"Selling by hand safely\".", nil, nil}, ""},
		{"exempt with a reason", whatToDoEntry{"%s: f", "Run the check by hand.", nil, exempt("a check, not an order", "by hand")}, ""},
		{"exempt without a reason", whatToDoEntry{"%s: g", "Run the check by hand.", nil, exempt(" ", "by hand")}, "gives no reason"},
		{"exempt clause reworded to order a hand sale", whatToDoEntry{"%s: h", "Warning: sell back to 98% by hand.", map[string]string{}, exempt("no sale to make")}, "beyond what its exemption names"},
		{"exempt text reworded past its named phrase", whatToDoEntry{"%s: i", "Run the check by hand, then sell the shares.", nil, exempt("a check", "by hand")}, "beyond what its exemption names"},
		{"exempt phrase the text lost", whatToDoEntry{"%s: j", "Nothing.", nil, exempt("a check", "by hand")}, "no longer says"},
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

// TestAnInstanceGatewaysTitleTakesItsInstancesInstruction: the reporter names
// a per-instance Gateway "IB Gateway (<instance>)" in its titles
// (server.md, "The Traditional IRA's Gateway"); its page gives the joint
// Gateway's instruction with that instance's unit and login-failures file.
func TestAnInstanceGatewaysTitleTakesItsInstancesInstruction(t *testing.T) {
	for _, c := range []struct{ title, want string }{
		{"host: IB Gateway (trad-ira) is logged out", "sudo systemctl restart ti-gateway@trad-ira"},
		{"host: IB Gateway (trad-ira) is logged out", "/var/lib/ti-gateway-trad-ira/login-failures"},
		{"host: IB Gateway (trad-ira) reset wait", "Let the bounded reset wait finish."},
		{"host: IB Gateway (trad-ira) is logged in but IBKR's servers are unreachable", "journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service"},
	} {
		if got := WhatToDo(c.title); !strings.Contains(got, c.want) {
			t.Errorf("%q: %q lacks %q", c.title, got, c.want)
		}
	}
}

// TestTheUnreachablePageRefusesAHandRestartFirst: no check the owner can run
// by hand yet shows that the healer is not on its way to its own adapter
// start or that no adapter is handing an order over (queued starts, earlier
// rows, a lost hand-over record), so the page fails closed unconditionally:
// it opens with the refusal, then reads this Gateway's own healer journal
// for diagnosis, waits for the healer inside a window and otherwise stops for
// the developer, for the joint Gateway and an instance's alike. A healer
// stand-down row is never a pointer to a procedure with restart steps
// (server.md, "The Gateway is logged out").
func TestTheUnreachablePageRefusesAHandRestartFirst(t *testing.T) {
	const refusal = "Do not restart the Gateway or start the adapters yourself."
	for _, c := range []struct{ title, journal string }{
		{"host: IB Gateway is logged in but IBKR's servers are unreachable", "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service"},
		{"host: IB Gateway (trad-ira) is logged in but IBKR's servers are unreachable", "journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service"},
	} {
		got := WhatToDo(c.title)
		if !strings.HasPrefix(got, refusal) {
			t.Errorf("%q: %q does not open with the refusal", c.title, got)
		}
		last := 0
		for _, next := range []string{c.journal, "inside a window wait for the healer", "otherwise stop and tell the developer", "give them the healer's row"} {
			i := strings.Index(got, next)
			if i < last {
				t.Errorf("%q: %q lacks %q after the refusal, in order", c.title, got, next)
			}
			last = max(last, i)
		}
		if strings.Contains(got, "heal@*") {
			t.Errorf("%q: %q reads every Gateway's healer", c.title, got)
		}
		if regexp.MustCompile(`(?i)server\.md|the Gateway is logged out|follow[^.]*(Gateway healer|server manual)`).MatchString(got) {
			t.Errorf("%q: %q points to the healer's procedure", c.title, got)
		}
		for _, restart := range []string{"systemctl restart", "systemctl start", "restart only after", "hand-over check showing", "reset-failed", "vetoed", "approve any phone prompt"} {
			if strings.Contains(got, restart) {
				t.Errorf("%q: %q still gives a hand restart (%q)", c.title, got, restart)
			}
		}
	}
}

// TestTheLoggedOutPageClearsTheLoginCountOnlyWhenRetriesStopped: the
// login-failures file is the bound on login attempts that keeps IBKR from
// locking the login, so the page orders its deletion only under the journal's
// "login retries stopped", for the joint Gateway and an instance's alike, and
// the restart stays unconditional (server.md, "The Gateway is logged out",
// step 3).
func TestTheLoggedOutPageClearsTheLoginCountOnlyWhenRetriesStopped(t *testing.T) {
	for _, c := range []struct{ title, file, unit string }{
		{"host: IB Gateway is logged out", "/var/lib/ti-gateway/login-failures", "ti-gateway"},
		{"host: IB Gateway (trad-ira) is logged out", "/var/lib/ti-gateway-trad-ira/login-failures", "ti-gateway@trad-ira"},
	} {
		want := "; only if the Gateway's journal says login retries stopped, delete " + c.file + "; then run sudo systemctl restart " + c.unit + " ("
		if got := WhatToDo(c.title); !strings.Contains(got, want) || strings.Count(got, "login-failures") != 1 {
			t.Errorf("%q: %q lacks the conditional deletion %q", c.title, got, want)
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
		"joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)",
		"joint: sale of SPY withheld, sell by hand (broker-values-unreadable)",
		"joint: sale back to 98% refused, sell by hand (SPY)",
		blockedRefusedTitle,
		"joint: sale of SPY withheld, check IBKR by orderRef first (unknown-working-sell)",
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
	if got := WhatToDo(StateAtStartTitle + "joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)"); !strings.Contains(got, "CONTAINMENT REQUIRED") || !strings.Contains(got, "stop the adapter, then the engine") {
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

// TestPhoneAcknowledgementOnlyChangesHiddenKeys checks the ntfy instruction
// even when more text follows it (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneAcknowledgementOnlyChangesHiddenKeys(t *testing.T) {
	const extra = " The adapter's reading after the close could not stand for the close either."
	body := "Rebalance withheld." + acknowledgeLine(Redacted) + extra
	got := WithPhoneAcknowledgement(body)
	if !strings.Contains(got, "Find the full key on the server") || !strings.HasSuffix(got, "Alert key: [redacted]"+extra) {
		t.Errorf("masked instruction = %q", got)
	}
	for _, line := range []string{acknowledgeLine("pick-withheld:2026-12:AAA@joint"), informationLine(Redacted)} {
		if got := WithPhoneAcknowledgement(line); got != line {
			t.Errorf("changed %q to %q", line, got)
		}
	}
}

// TestARetiredOrdersPhoneInstructionChecksIBKRFirst: the retirement title is
// shared by Boost, Momentum and every IRA, Pushover sends only this sentence
// (never the notice's body), and a retired order may have reached IBKR (a
// broker listing the notice does not read may have named it). So the phone
// never says there is nothing to do and never makes the check conditional on
// the notice: it opens with the IBKR check of open orders and executions by
// orderRef, says never to approve a fresh run from this notice alone, tells
// the owner to heed any page saying approval from this history is blocked,
// and asks why the order could not go out only when its session was over,
// since owner retirements share the title (fail closed, AGENTS.md;
// docs/manual/order-lifecycle.md).
func TestARetiredOrdersPhoneInstructionChecksIBKRFirst(t *testing.T) {
	for _, title := range []string{"joint: order tw-1 retired (session over)", "joint: order tw-1 retired (owner retired)", "trad-ira: order tw-2 retired (session over)"} {
		got := WhatToDo(title)
		if strings.HasPrefix(got, "Nothing") || strings.Contains(got, "operator approve") {
			t.Errorf("%s: %q, want no all-clear and no fresh-start step", title, got)
		}
		if !strings.HasPrefix(got, "Before acting, check IBKR open orders and executions by orderRef") {
			t.Errorf("%s: %q, want it to open with the IBKR check by orderRef", title, got)
		}
		if strings.Contains(got, "unless the notice") {
			t.Errorf("%s: %q, want the IBKR check unconditional: the phone does not show the notice", title, got)
		}
		if !strings.Contains(got, "never approve a fresh run from this notice alone") {
			t.Errorf("%s: %q, want it to forbid approving a fresh run from this notice alone", title, got)
		}
		if !strings.Contains(got, "approval from this history is blocked") {
			t.Errorf("%s: %q, want it to say to heed a blocked-history page", title, got)
		}
		if !strings.Contains(got, "if it was retired because its session was over, find out why") {
			t.Errorf("%s: %q, want the why-it-could-not-go-out step limited to a session-over retirement", title, got)
		}
	}
}

// The phone texts of a blocked history, restated so a change to them is seen
// here (docs/manual/states-and-kill-switch.md, "Selling by hand safely").
const (
	wantOpener           = "Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it"
	wantEveryAlertOpener = "Read this alert and every other alert first: if any says approval from this history is blocked or \"check IBKR by orderRef first\", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it"
	wantFallback         = "Find this alert's title in the manual, \"Which chapter explains each alert\" (docs/manual/alerts-and-dashboard.md), and do what its row says; until then read the full alert on the reporter's other channels, place no order, start no fresh run and never resume a stopped run."
	wantBlockedWithheld  = "Approval from this history is blocked: place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (docs/manual/restart.md)."
	wantNoResume         = "never resume the stopped run; the full alert says how to start again"
	blockedRefusedTitle  = "joint: sale back to 98% refused, check IBKR by orderRef first (SPY)"
)

// checkedPart is a phone line with either opener and the fallback cut out:
// what it says once the owner has read the alerts and none is blocked.
func checkedPart(line string) string {
	return strings.NewReplacer(wantOpener, "", wantEveryAlertOpener, "", wantFallback, "").Replace(line)
}

// TestABlockedTitleTakesItsOwnFormat: a blocked history's sale titles take
// their own formats, not the "sell by hand" ones nor the stale withheld one,
// so the phone gives the blocked line (ADR 0019, amended 2026-10-17,
// reading 4).
func TestABlockedTitleTakesItsOwnFormat(t *testing.T) {
	for title, want := range map[string]string{
		blockedRefusedTitle: "%s: sale back to 98%% refused, check IBKR by orderRef first (%s)",
		"joint: sale of SPY withheld, check IBKR by orderRef first (broker-values-unreadable)": "%s: sale of %s withheld, check IBKR by orderRef first (%s)",
	} {
		if got := matchFormat(title); got != want {
			t.Errorf("%q selects %q, want %q", title, got, want)
		}
	}
}

// TestAStateAtStartBlockedTitleTakesTheBlockedLine: a blocked page re-sent
// at the reporter's start keeps the blocked line (alerts-and-dashboard.md,
// the state at reporter start row).
func TestAStateAtStartBlockedTitleTakesTheBlockedLine(t *testing.T) {
	for _, title := range []string{blockedRefusedTitle, "joint: sale of SPY withheld, check IBKR by orderRef first (unknown-working-sell)"} {
		got := WhatToDo(StateAtStartTitle + title)
		if !strings.HasPrefix(got, "Approval from this history is blocked: ") || got != WhatToDo(title) {
			t.Errorf("%q: %q", title, got)
		}
	}
}

// TestAHandSalePhoneLineKeepsBothStoppedWhenIBKRCannotBeChecked: where the
// owner cannot check IBKR's executions and holding after the cancel, the
// line keeps both stopped and has them raise it, with no fresh run
// (states-and-kill-switch.md, "Selling by hand safely", steps 5 and 6; fail
// closed, AGENTS.md).
func TestAHandSalePhoneLineKeepsBothStoppedWhenIBKRCannotBeChecked(t *testing.T) {
	for _, title := range []string{"joint: sale back to 98% refused, sell by hand (SPY)", "joint: sale of SPY withheld, sell by hand (broker-values-unreadable)"} {
		got := checkedPart(WhatToDo(title))
		if !strings.Contains(got, "if you cannot check them, keep both stopped and raise it") || strings.Contains(got, "fresh run") {
			t.Errorf("%q: %q", title, got)
		}
	}
}

// TestTheUnknownWorkingSellPhoneClauseRechecksAfterTheCancel: every
// listed sell, which may be the program's own, is cancelled, never left to
// fill, until none is open, then the fills and holding are checked and the sale
// recalculated before any sale (ADR 0019, note of 2026-12-25, rule 2;
// states-and-kill-switch.md, "Selling by hand safely", step 5).
func TestTheUnknownWorkingSellPhoneClauseRechecksAfterTheCancel(t *testing.T) {
	got := WhatToDo("joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)")
	if !strings.Contains(got, "cancel each until none is open, check fills and holding, recalculate") {
		t.Errorf("%q", got)
	}
}

// TestACheckedHandSalePhoneLineNeverResumesTheStoppedRun: once IBKR is
// checked the hand-sale lines end with the no-resume tail and name no fresh
// run or approval; the full alert keeps the approval command
// (states-and-kill-switch.md, "Selling by hand safely", step 6).
func TestACheckedHandSalePhoneLineNeverResumesTheStoppedRun(t *testing.T) {
	for _, title := range []string{
		"joint: sale back to 98% refused, sell by hand (SPY)",
		"joint: sale of SPY withheld, sell by hand (broker-values-unreadable)",
		"joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)",
	} {
		got := checkedPart(WhatToDo(title))
		for _, bad := range []string{"fresh run", "operator approve", "approval states"} {
			if strings.Contains(got, bad) {
				t.Errorf("%q says %q: %q", title, bad, got)
			}
		}
		if !strings.Contains(got, wantNoResume) {
			t.Errorf("%q lacks the no-resume tail: %q", title, got)
		}
	}
}

// TestTheStoppedRejectionPhoneLineGivesNoApprovalStep: the rejection while
// Boost's buys are stopped sends the owner to the full alert for how to
// start again, never to an approval (docs/manual/boost.md).
func TestTheStoppedRejectionPhoneLineGivesNoApprovalStep(t *testing.T) {
	got := checkedPart(WhatToDo("joint: order tw-8 rejected: another rejection while Boost's buys are stopped (1 since the stop)"))
	if strings.Contains(got, "approve") || strings.Contains(got, "fresh run") || !strings.HasSuffix(got, "then read the full alert for how to start again.") {
		t.Errorf("%q", got)
	}
}

// TestAnUnknownTitlesLineSendsToNoOrderOrFreshRun: the fallback reads the
// full alert and places no order, starts no fresh run and resumes nothing,
// with no stop command (fail closed, AGENTS.md).
func TestAnUnknownTitlesLineSendsToNoOrderOrFreshRun(t *testing.T) {
	if got := WhatToDo("joint: a title no table knows"); got != wantFallback {
		t.Errorf("WhatToDo = %q, want %q", got, wantFallback)
	}
}

// TestABlockedWithheldTitlesUnknownReasonKeepsTheFallback: a reason the
// table does not know takes the blocked sentence and the fallback, which
// gives no stop: the line sends to the full alert and resumes nothing.
func TestABlockedWithheldTitlesUnknownReasonKeepsTheFallback(t *testing.T) {
	got := WhatToDo("joint: sale of SPY withheld, check IBKR by orderRef first (a-new-reason)")
	if got != wantBlockedWithheld+" "+wantFallback || strings.Contains(got, handSaleGuard) {
		t.Errorf("%q", got)
	}
}

// phoneActWords finds the words of an act a blocked history forbids, or of a
// place that leads to one: a fresh run or approval, a cancel, an engine or
// adapter start (by name or by command), a resume, a runbook, a clearance, a
// restart, a settle, an order placed or named, a buy, and a deferral to a manual row, chapter or table, whose
// steps the phone cannot show (alerts-and-dashboard.md, "Pushover details").
var phoneActWords = regexp.MustCompile(`(?i)\bfresh run\b|\bapprov|\bcancel|\bstart(?:ing)? (?:the|its) (?:engine|adapter)|\bstart(?:s|ed|ing)?\b|\bbuy(?:s|ing)?\b|\bbought\b|\border(?:s|ed)?\b|\bresum|runbook|\bclearance\b|\brestart|\bsettle\b|\bplac(?:e|ing)\b|\brow\b|\bchapter\b|\btable\b`)

// phoneLineWords is the sorted set of distinct act and sale words in a
// phone line, lowercased, with only the fallback and the cited hand-sale
// section's name blanked: no exemption phrase is ever blanked.
func phoneLineWords(line string) string {
	text := masked(line, []string{wantFallback}, nil)
	seen := map[string]bool{}
	for _, re := range []*regexp.Regexp{handSaleWords, phoneActWords} {
		for _, m := range re.FindAllString(text, -1) {
			seen[strings.ToLower(m)] = true
		}
	}
	out := make([]string, 0, len(seen))
	for m := range seen {
		out = append(out, m)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// phoneLines renders every phone line of the table through WhatToDo, keyed by
// format, or by format and value for an entry with clauses ("synthetic" for a
// value the table does not know).
func phoneLines(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, w := range whatToDo {
		if w.by == nil {
			out[w.format] = WhatToDo(phoneTitle(t, w.format, "x"))
			continue
		}
		for _, v := range append(WhatToDoValues(w.format), "synthetic") {
			out[w.format+"|"+v] = WhatToDo(phoneTitle(t, w.format, v))
		}
	}
	return out
}

// everyAlertOpenerLines are the lines whose page cannot say approval from
// this history is blocked (its body is not built from the history's advice)
// and which name an order, a cancel, a fresh run, a resume, an engine or
// adapter start, a hand sale, or a runbook, manual row or table that leads to
// one: each opens with the every-alert opener, since only another alert can
// tell the owner the history is blocked (ADR 0019, amended 2026-10-17,
// reading 4; fail closed, AGENTS.md).
var everyAlertOpenerLines = []string{
	"%s: reconciliation %s (%s)",
	"%s: order refused (%s)",
	"%s: no recorded mark for %s",
	"%s: engine %s (%s)",
	"%s: decision withheld (%s)",
	"%s: the run's settings file is missing",
	"%s: a restored log looks newer than the current run",
	"%s: rebalance withheld (%s)",
	"%s: IB Gateway is logged out",
	"%s: broker snapshot record could not be read",
	"%s: sale back to 98%% released, not sent (%s)",
	"%s: sell of %s ended %s, %s shares still held",
	"%s: sell of %s ended %s, %s shares unsold at its end; a later rebalance has since been decided",
	"%s: sell of %s ended %s, %s shares unsold at its end; a later decision's session cannot be told",
	"%s: sell of %s held back, %s of its %s shares counted as already being sold",
	"%s: %s failed and recovered",
	"%s: %s failed",
	"%s: %s still failing",
	"%s: waiting for a complete IBKR reading since %s",
	"%s: delivery %s waits for a complete IBKR reading",
	"%s: %d deliveries wait for a complete IBKR reading",
	"%s: the history of earlier runs is unavailable",
}

// fullAlertOpenerLines are the lines whose page's body is built from the
// history's advice, so it says itself when approval is blocked: each opens
// with the full-alert opener (ADR 0019, amended 2026-10-17, reading 4).
var fullAlertOpenerLines = []string{
	"%s: sale of %s withheld (%s)",
	"%s: order %s rejected, two orders in a row; Boost buys stopped",
	"%s: order %s rejected: another rejection while Boost's buys are stopped (%s since the stop)",
	"%s: the orders in the journal cannot be read",
	"%s: venue report %s not read",
	"%s: sale back to 98%% failed (%s, %s)",
	"%s: sale back to 98%% refused, sell by hand (%s)",
	"%s: sale of %s withheld, sell by hand (%s)|broker-values-unreadable",
	"%s: sale of %s withheld, sell by hand (%s)|non-positive-broker-values",
	"%s: sale of %s withheld, sell by hand (%s)|synthetic",
	"%s: sale of %s withheld, check IBKR before any sale (%s)|unknown-working-sell",
	"%s: sale of %s withheld, check IBKR before any sale (%s)|synthetic",
}

// urgentOpenerLines open "Urgent: " and the full-alert opener, its first
// letter lowercased (states-and-kill-switch.md, the margin cushion row).
var urgentOpenerLines = []string{"%s: margin cushion %s|urgent"}

// blockedLines are the blocked pages' own lines, which open by saying approval
// from this history is blocked (docs/manual/restart.md).
var blockedLines = []string{
	"%s: sale back to 98%% refused, check IBKR by orderRef first (%s)",
	"%s: sale of %s withheld, check IBKR by orderRef first (%s)|broker-values-unreadable",
	"%s: sale of %s withheld, check IBKR by orderRef first (%s)|unknown-working-sell",
	"%s: sale of %s withheld, check IBKR by orderRef first (%s)|non-positive-broker-values",
	"%s: sale of %s withheld, check IBKR by orderRef first (%s)|synthetic",
	"%s: approval from this history is blocked, check IBKR by orderRef first",
	"%s: state at reporter start (approval from this history is blocked): %s",
}

// fallbackLines are the lines that are the fallback alone, which places no
// order, starts no fresh run and resumes nothing.
var fallbackLines = []string{"%s: margin cushion %s|synthetic"}

// namedActLine is a line that names an act or a deferral and keeps no
// opener: words is the exact set phoneLineWords finds in it, so a line that
// gains a word fails until its reason is read again.
type namedActLine struct{ words, reason string }

var namedActLines = map[string]namedActLine{
	"%s: no Flex reading began on the last trading morning (ti-flex@%s.service)": {"start",
		"it starts the Flex reader, which reads IBKR's statement, never a run or an order"},
	"%s: order %s retired (%s)": {"approv,fresh run,order,orders",
		"it opens with the IBKR check by orderRef and names the fresh run only to forbid it"},
	"%s: order %s not acknowledged": {"by hand,order,placing",
		"it opens with the look in IBKR by orderRef before anything is placed by hand"},
	"%s: the server's clock failed its check": {"by hand",
		"a clock check run by hand, not an order"},
	"%s: operator clearance %s refused": {"clearance,order",
		"it opens with reading the order IDs the clearance names and checking at IBKR which were never received, before any corrected clearance"},
	"%s: operator clearance %s not read": {"clearance,order",
		"it opens with reading the order IDs the clearance names and checking at IBKR which were never received, before any corrected clearance"},
	"%s: sale back to 98%% complete after IBKR reported %s (%s)": {"order,place",
		"it forbids another order"},
	"%s: IB Gateway is logged in but IBKR's servers are unreachable": {"restart,row,start the adapter",
		"it forbids the restart and the adapter start, and the row is the healer's, given to the developer"},
	"%s: IB Gateway: IBKR's servers treated as unreachable (login status unknown)": {"restart,row,start its adapter",
		"it forbids the restart and the adapter start, and the row is the healer's, given to the developer"},
	"%s: a log in the engine's folder repeats a key": {"resum,runbook",
		"it forbids a resume and stops for a person; its runbook section keeps the log and stops"},
	"%s: margin cushion %s|clear": {"runbook",
		"the cushion is back, so there is nothing to do; the runbook is cited for the level"},
	"%s: sale back to 98%% filled %s of %s (%s)": {"order",
		"it names the order only to check it and its executions at IBKR"},
	"%s: sale back to 98%% released for sending (%s)": {"order",
		"it names the order only to find its ID and check IBKR for it"},
}

// noActLines are the lines that name no act and no deferral, with why they
// need no opener.
var noActLines = map[string]string{
	"%s: order %s acknowledged":                                                             "nothing to do",
	"%s: account changed":                                                                   "nothing to do",
	"%s: no engine heartbeat":                                                               "read-only status and journal checks",
	"%s: the reporter cannot read the journal":                                              "a read-only check of the file; never edit it",
	"%s: the reporter cannot read the adapter's incomplete-read record":                     "a read-only journal check; never edit the record",
	"%s: the reporter cannot check the heartbeat":                                           "a build to install, no order and no start",
	"%s: the reporter cannot deliver to %s":                                                 "a channel to fix",
	"%s: the reporter's -channel names %s more than once":                                   "a channel to fix",
	"%s: the daily summary has no channel: name your own ntfy server":                       "a channel to set up",
	"%s: %s session used by another login":                                                  "a login to stop using",
	"%s: IB Gateway reset wait":                                                             "a wait",
	"%s: Flex token expiry date %s":                                                         "the Flex token, never an order",
	"%s: Flex token %s on %s":                                                               "the Flex token, never an order",
	"%s: %s withheld this month (missing mark: %s — %s)":                                    "acknowledge only",
	"%s: reading after the close could not stand for the close":                             "read the reason and fix its cause; the page is momentum only and orders nothing",
	"%s: sell of %s incomplete after the session ending %s (%s shares outstanding)":         "a stop only, on a momentum page, where a stop strands no protective sale",
	"%s: sell of %s released for sending, state unverified (latest session read ending %s)": "a stop only, on a momentum page, where a stop strands no protective sale",
	"%s: broker snapshot could not read %s":                                                 "IBKR and journal checks only",
	"%s: margin cushion %s|warning":                                                         "a look at the account the same day",
	"%s: state at reporter start: %s":                                                       "it defers to each listed alert's own line, which this test holds, and each re-sent alert keeps its own line, opener included, so it is not a deferral to a row the phone cannot see",
	"WhatToDoAbout: reconciliation for information":                                         "nothing now, or a look at IBKR's activity",
	"WhatToDoAbout: Flex token expired":                                                     "a new Flex token, never an order",
	"WhatToDoAbout: channel records refused":                                                "a state file kept for correction, never an order",
}

// TestPhoneActWordsFindAStartABuyAndAnOrder: a line reworded to start a
// unit by command, to buy, or to name an order yields act words, so it cannot
// pass as naming no act (alerts-and-dashboard.md, "Pushover details"; fail
// closed, AGENTS.md).
func TestPhoneActWordsFindAStartABuyAndAnOrder(t *testing.T) {
	for _, line := range []string{
		"Check the journal, then run sudo systemctl start ti-engine@boost.",
		"Check the journal, then sudo systemctl start ti-adapter-boost.",
		"Buy the shares back at IBKR.",
		"The order is acknowledged; confirm it at IBKR.",
		"Once it starts, check the journal.",
		"After the engine started, check the journal.",
		"Before starting anything, check the journal.",
		"Stop buying at IBKR.",
		"If it buys again, check the journal.",
		"The shares were bought at IBKR.",
		"Check what was ordered at IBKR.",
		"Check the orders at IBKR.",
	} {
		if got := phoneLineWords(line); got == "" {
			t.Errorf("phoneLineWords(%q) found no act word", line)
		}
	}
}

// TestEveryPhoneLineNamingAnActOpensWithAnOpenerOrIsClassified: every phone
// line the reporter can send is exactly one of: a line opening with one of
// the openers, each opener's lines pinned by name; the fallback alone; a line
// listed with its reason and the exact act words it names; or a line listed
// with its reason that names no act word. So a new or reworded line that
// names an order, a cancel, a fresh run, a resume, a start, a hand sale, a
// runbook or a manual row fails until it takes the every-alert opener or a
// reasoned place (alerts-and-dashboard.md, "Pushover details"; fail closed,
// AGENTS.md). Lines with an opener pass by their opening, never by their
// words.
func TestEveryPhoneLineNamingAnActOpensWithAnOpenerOrIsClassified(t *testing.T) {
	lines := phoneLines(t)
	lines["WhatToDoAbout: reconciliation for information"] = WhatToDoAbout(Alert{Kind: KindReconciliation, NoAction: true, Title: "joint: reconciliation pending-cash-read (close:reconciliation:1)"})
	lines["WhatToDoAbout: Flex token expired"] = WhatToDoAbout(Alert{Kind: KindUnitFailed, Key: "unit-failed:ti-flex@joint.service:run", Title: "host: ti-flex@joint.service failed",
		Body: "ti-flex@joint.service failed." + unitFailedReasonLabel + "flex: error 1012: token expired: generate a new one with that account's paper login\n"})
	lines["WhatToDoAbout: channel records refused"] = WhatToDoAbout(ChannelRecordsRefusedAlert("joint", "github-issues", errors.New("synthetic"), time.Time{}))
	if lines["WhatToDoAbout: channel records refused"] != recordsRefusedDo {
		t.Fatalf("the records set-aside line was not rendered: %q", lines["WhatToDoAbout: channel records refused"])
	}
	if strings.HasPrefix(lines["WhatToDoAbout: reconciliation for information"], "Follow") || !strings.HasPrefix(lines["WhatToDoAbout: Flex token expired"], "Flex error 1012") {
		t.Fatalf("the WhatToDoAbout lines were not rendered: %q", lines)
	}
	urgent := "Urgent: " + strings.ToLower(wantOpener[:1]) + wantOpener[1:]
	openers := []struct {
		name, text string
		want       []string
	}{
		{"the every-alert opener", wantEveryAlertOpener, everyAlertOpenerLines},
		{"the full-alert opener", wantOpener, fullAlertOpenerLines},
		{"the urgent full-alert opener", urgent, urgentOpenerLines},
		{"the blocked opening", "Approval from this history is blocked: ", blockedLines},
	}
	for _, o := range openers {
		var got []string
		for key, line := range lines {
			if strings.HasPrefix(line, o.text) {
				got = append(got, key)
			}
		}
		sort.Strings(got)
		want := append([]string{}, o.want...)
		sort.Strings(want)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("the lines opening with %s are\n%s\nwant\n%s", o.name, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	opens := func(line string) bool {
		for _, o := range openers {
			if strings.HasPrefix(line, o.text) {
				return true
			}
		}
		return false
	}
	isFallback := map[string]bool{}
	for _, key := range fallbackLines {
		isFallback[key] = true
	}
	for key, line := range lines {
		named, inB := namedActLines[key]
		reason, inC := noActLines[key]
		words := phoneLineWords(line)
		switch {
		case opens(line):
			if inB || inC || isFallback[key] {
				t.Errorf("%q opens with an opener but is also listed", key)
			}
		case line == wantFallback:
			if !isFallback[key] {
				t.Errorf("%q is the fallback alone but is not listed as such", key)
			}
		case inB:
			if strings.TrimSpace(named.reason) == "" {
				t.Errorf("%q names an act with no reason given", key)
			}
			if words != named.words {
				t.Errorf("%q names %q, its listing names %q: give it the every-alert opener or list its words with a reason: %q", key, words, named.words, line)
			}
		case inC:
			if strings.TrimSpace(reason) == "" {
				t.Errorf("%q is listed as naming no act with no reason given", key)
			}
			if words != "" {
				t.Errorf("%q is listed as naming no act but names %q: %q", key, words, line)
			}
		default:
			t.Errorf("%q opens with no opener and is in no list (it names %q): %q", key, words, line)
		}
	}
	for _, list := range []map[string]bool{keysOf(namedActLines), keysOf(noActLines), isFallback} {
		for key := range list {
			if _, ok := lines[key]; !ok {
				t.Errorf("%q is listed but is no phone line", key)
			}
		}
	}
}

func keysOf[V any](m map[string]V) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}

// lowerFirst is s with its first letter lowercased, as a line reads after
// "; otherwise ".
func lowerFirst(s string) string { return strings.ToLower(s[:1]) + s[1:] }

// TestAPhoneLineThatCannotSeeABlockedHistoryOpensWithTheEveryAlertOpener:
// each page whose body cannot say approval from this history is blocked, and
// whose line names an act or a place that leads to one, sends first to every
// alert, then today's line after "; otherwise ", the same behind
// StateAtStartTitle (ADR 0019, amended 2026-10-17, reading 4;
// alerts-and-dashboard.md, "Pushover details").
func TestAPhoneLineThatCannotSeeABlockedHistoryOpensWithTheEveryAlertOpener(t *testing.T) {
	const ack = `Run operator acknowledge with the full key, looking it up on the server if the phone shows [redacted] (alerts and dashboard, "Account numbers on the phone")`
	const gatewayRunbook = "Check IB Gateway is logged in and reaches IBKR's servers (gateway login runbook); "
	const sellEndedGuard = "first stop the adapter, then the engine (sudo systemctl stop ti-adapter@<instance>, then sudo systemctl stop ti-engine@<instance>), and only then sell as docs/runbooks/missed-rebalance.md, \"A sell that ended without filling in full\", says."
	for title, today := range map[string]string{
		"trad-ira: sell of AAA held back, 2 of its 10 shares counted as already being sold":                            "If the engine is Halted, or Degraded on it, clear that incident first (docs/runbooks/halted-account.md), or a fresh run leaves the sell refused; then check IBKR for an open sell of it from any client: let one you placed yourself fill, or cancel it; if none is open and the sell ended, start a fresh run to release it, as docs/runbooks/missed-rebalance.md, \"A sell held back\", says.",
		"joint: broker snapshot record could not be read":                                                              "Look at the account in IBKR's own app and read the adapter's journal (journalctl -u ti-adapter-boost, or ti-adapter@<instance> for an IRA); if the adapter has stopped, settle it by the IBKR adapter chapter, \"Every stop, and the command that settles it\", the row \"the engine refused the input\", then, after an approved fresh run of the engine, the row \"awaits its reply from an earlier engine run\".",
		"joint: sale back to 98% released, not sent (dry-run)":                                                         "If the account really is borrowed and needs it, stop the adapter, then the engine (\"Selling by hand safely\", step 1, with its guard), and only then sell back to 98% by hand at IBKR.",
		"trad-ira: sell of AAA ended cancelled, 3 shares still held":                                                   "Either leave the shares (the next month-end decides afresh from IBKR's holdings) or, if you sell them by hand now, " + sellEndedGuard,
		"trad-ira: sell of AAA ended cancelled, 3 shares unsold at its end; a later rebalance has since been decided":  "Check the account's actual position at IBKR first: a later rebalance has since been decided from IBKR's holdings and may already have sold the shares; if shares you do not want remain, " + sellEndedGuard,
		"trad-ira: sell of AAA ended cancelled, 3 shares unsold at its end; a later decision's session cannot be told": "Check the account's actual position at IBKR first: a later decision may already have sold the shares; if shares you do not want remain, " + sellEndedGuard,
		"joint: engine halted (risk-limit-breached)":                                                                   ack + ", then follow the halted-account runbook.",
		"trad-ira: reconciliation unexplained (morning:r)":                                                             "Follow docs/runbooks/reconciliation.md, \"First, in every case\".",
		"host: ti-engine@boost.service failed and recovered":                                                           "Check the unit's current state and read journalctl -u <unit> for the failed run.",
		"host: ti-engine@boost.service failed":                                                                         "Read the unit's row in its chapter (the engine's or the adapter's; for the data job, server, \"The data job fails\"), journalctl -u <unit> for the whole reason, then start the engine or the adapter as that row says.",
		"host: ti-engine@boost.service still failing":                                                                  "Act on the first page's manual row; for the reporter, the row of its error (journalctl -u ti-reporter@boost), such as starting the engine once or fixing a channel.",
		"joint: no recorded mark for SPY":                                                                              "Check the adapter is receiving prices (journalctl -u ti-adapter-boost, or ti-adapter@<instance> for an IRA); then the runbook.",
		"joint: order refused (sale-attempted)":                                                                        "Look the reason up in \"Which chapter explains each alert\" in the alerts chapter; that chapter's table says what to do.",
		"joint: decision withheld (missing-bars)":                                                                      "Look the reason up in \"Why a decision was withheld\" in the alerts chapter; that chapter says what to do.",
		"trad-ira: rebalance withheld (missing-bars)":                                                                  "Read the reason in the title and the row of that reason in the chapter that explains it.",
		"joint: the run's settings file is missing":                                                                    "Write run.env back as docs/runbooks/durable-log.md, \"Restarting an engine\", says; the next firing follows the log.",
		"joint: a restored log looks newer than the current run":                                                       "Before any restart, restore the log again from its backup with sudo rsync -a --chown=ti-trader:ti-trader (or sudo cp -p then sudo chown ti-trader:ti-trader), or set its time back with sudo touch -d '<a time before the current log's>' <restored log>, and check with ls -l --time-style=full-iso that it is older than the current log (alerts and dashboard, \"The history across restarts\").",
		"host: IB Gateway is logged out":                                                                               "Check the selected login on IBKR's website, log out of any other session with the paper username; only if the Gateway's journal says login retries stopped, delete /var/lib/ti-gateway/login-failures; then run sudo systemctl restart ti-gateway (server, \"The Gateway is logged out\").",
		"boost: waiting for a complete IBKR reading since 2026-12-26T14:30Z":                                           gatewayRunbook + "the adapter reads again on its own and sends nothing that waits for it until a reading is complete.",
		"boost: delivery d-1 waits for a complete IBKR reading":                                                        gatewayRunbook + "the delivery goes to the engine on its own once a reading is complete.",
		"boost: 2 deliveries wait for a complete IBKR reading":                                                         gatewayRunbook + "the delivery goes to the engine on its own once a reading is complete.",
		"trad-ira: the history of earlier runs is unavailable":                                                         "If the reason says the earlier log repeats a key, leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it (docs/runbooks/durable-log.md, \"A log that repeats a key\"); if the full text names no earlier log, keep the log it names unchanged and stop for a person, unless the full text says otherwise; otherwise restore the earlier log as the full text says, before any restart.",
	} {
		if matchFormat(title) == "" {
			t.Fatalf("%q selects no format", title)
		}
		want := wantEveryAlertOpener + "; otherwise " + lowerFirst(today)
		for _, sent := range []string{title, StateAtStartTitle + title} {
			if got := WhatToDo(sent); got != want {
				t.Errorf("%q:\n got %q\nwant %q", sent, got, want)
			}
		}
	}
}

// TestTheHistoryUnavailableLineNamesNoRestartBeforeTheOrderRefCheck: the
// history-unavailable line cannot see whether the history is blocked, so
// before the opener's IBKR check by orderRef it names an act only inside one
// of the opener's own conditions or prohibitions, and its restore and its
// restart come only after that check; the line is one sentence, so the
// manual's first sentence carries it whole (ADR 0019, amended 2026-10-17,
// reading 4; alerts-and-dashboard.md, "The history across restarts"; fail
// closed, AGENTS.md).
func TestTheHistoryUnavailableLineNamesNoRestartBeforeTheOrderRefCheck(t *testing.T) {
	line := WhatToDo("trad-ira: the history of earlier runs is unavailable")
	at := strings.Index(line, "check IBKR by orderRef as that alert says")
	if at < 0 {
		t.Fatalf("the line has no IBKR check by orderRef: %q", line)
	}
	for _, act := range []string{"restart", "restore the earlier log"} {
		if i := strings.Index(line, act); i < at {
			t.Errorf("%q first comes at %d, before the orderRef check at %d: %q", act, i, at, line)
		}
	}
	before := line[:at]
	var spans [][2]int
	for _, phrase := range []string{
		"approval from this history is blocked",
		"check IBKR by orderRef first",
		"place no order",
		"cancel nothing",
		"start no fresh run",
		"never resume a stopped run or start the engine or the adapter",
	} {
		i := strings.Index(before, phrase)
		if i < 0 {
			t.Errorf("the line before the orderRef check lacks %q: %q", phrase, before)
			continue
		}
		spans = append(spans, [2]int{i, i + len(phrase)})
	}
	for _, re := range []*regexp.Regexp{phoneActWords, handSaleWords} {
		for _, m := range re.FindAllStringIndex(before, -1) {
			inside := false
			for _, s := range spans {
				if m[0] >= s[0] && m[1] <= s[1] {
					inside = true
				}
			}
			if !inside {
				t.Errorf("%q at %d comes before the orderRef check outside the opener's prohibitions: %q", before[m[0]:m[1]], m[0], line)
			}
		}
	}
	if strings.Contains(line, ". ") {
		t.Errorf("the line is more than one sentence: %q", line)
	}
}

// TestTheEveryAlertOpenerIsOneSentenceWithNoSaleAndFailsClosed: the opener
// is one sentence, so the manual's first sentence carries it whole; it names
// no sale, so no hand-sale guard is owed before it; and it holds the owner
// from every act a blocked history forbids, also when not every alert can
// be read, until the IBKR check by orderRef (ADR 0019, amended 2026-10-17,
// reading 4; fail closed, AGENTS.md).
func TestTheEveryAlertOpenerIsOneSentenceWithNoSaleAndFailsClosed(t *testing.T) {
	got := WhatToDo("joint: engine halted (risk-limit-breached)")
	opener, _, found := strings.Cut(got, "; otherwise ")
	if !found || opener != wantEveryAlertOpener {
		t.Fatalf("the engine page opens %q, want %q then \"; otherwise \"", opener, wantEveryAlertOpener)
	}
	if strings.Contains(opener, ". ") {
		t.Errorf("the opener is more than one sentence: %q", opener)
	}
	if m := handSaleWords.FindString(opener); m != "" {
		t.Errorf("the opener names a sale (%q): %q", m, opener)
	}
	for _, want := range []string{"or you cannot read them all", "place no order", "cancel nothing", "start no fresh run", "never resume a stopped run", "or start the engine or the adapter", "by orderRef", "\"check IBKR by orderRef first\""} {
		if !strings.Contains(opener, want) {
			t.Errorf("the opener lacks %q: %q", want, opener)
		}
	}
}

// TestTheBlockedHistoryPagesPhoneLineIsTheBlockedLine: the page a listing
// that blocks the history raises, and the state at reporter start that names
// such a block, take the blocked line alone, with no stop: a running engine
// is unchanged by the block and a stop would strand its own protective sale
// (ADR 0019, amended 2026-10-17, reading 4; docs/manual/restart.md, "A
// listing that could name the sale"). Behind StateAtStartTitle the same holds.
func TestTheBlockedHistoryPagesPhoneLineIsTheBlockedLine(t *testing.T) {
	const want = "Approval from this history is blocked: place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (docs/manual/restart.md)."
	cases := map[string]string{
		"joint: approval from this history is blocked, check IBKR by orderRef first":       "%s: approval from this history is blocked, check IBKR by orderRef first",
		"joint: state at reporter start (approval from this history is blocked): Degraded": "%s: state at reporter start (approval from this history is blocked): %s",
	}
	for title, format := range cases {
		for _, shown := range []string{title, StateAtStartTitle + title} {
			if got := matchFormat(strings.TrimPrefix(shown, StateAtStartTitle)); got != format {
				t.Errorf("%q matches %q, want %q", shown, got, format)
			}
			if got := WhatToDo(shown); got != want {
				t.Errorf("%q: phone line\n%s\nwant\n%s", shown, got, want)
			}
		}
	}
}

// TestTheStateNotSavedPrefixKeepsTheInstruction: a page delivered after the
// reporter's state could not be saved starts with StateNotSavedTitle,
// outside any StateAtStartTitle, and still takes its own row's instruction
// (alerts-and-dashboard.md, the "Reporter state not saved." row). For the
// form without StateAtStartTitle, a format that starts with the account or
// host already takes the colon-free prefix into its lead (whatToDoMatchers);
// the marked form is the one the trim is for.
func TestTheStateNotSavedPrefixKeepsTheInstruction(t *testing.T) {
	for _, format := range WhatToDoTitles() {
		for _, fill := range []string{"joint", "x withheld", "98%"} {
			title := titleVerb.ReplaceAllStringFunc(format, func(v string) string {
				if v == "%%" {
					return "%"
				}
				return fill
			})
			want := WhatToDo(title)
			for _, prefixed := range []string{StateNotSavedTitle + title, StateNotSavedTitle + StateAtStartTitle + title} {
				if got := WhatToDo(prefixed); got != want {
					t.Errorf("%q takes %q, want %q", prefixed, got, want)
				}
			}
		}
	}
}
