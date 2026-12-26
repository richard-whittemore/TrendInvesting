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
	wantOpener          = "Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it"
	wantFallback        = "Find this alert's title in the manual, \"Which chapter explains each alert\" (docs/manual/alerts-and-dashboard.md), and do what its row says; until then read the full alert on the reporter's other channels, place no order, start no fresh run and never resume a stopped run."
	wantBlockedWithheld = "Approval from this history is blocked: place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (docs/manual/restart.md)."
	wantNoResume        = "never resume the stopped run; the full alert says how to start again"
	blockedRefusedTitle = "joint: sale back to 98% refused, check IBKR by orderRef first (SPY)"
)

// checkedPart is a phone line with the Opener and the fallback cut out: what
// it says once the owner has read the full alert and it is not blocked.
func checkedPart(line string) string {
	return strings.NewReplacer(wantOpener, "", wantFallback, "").Replace(line)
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
