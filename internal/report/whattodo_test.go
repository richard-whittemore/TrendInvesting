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
	if got := WhatToDo("joint: sale of SPY withheld, sell by hand (unknown-working-sell)"); !strings.Contains(got, "CONTAINMENT REQUIRED") {
		t.Errorf("unknown-working-sell does not say CONTAINMENT REQUIRED: %q", got)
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
		{"host: IB Gateway (trad-ira) is logged in but IBKR's servers are unreachable", "sudo systemctl restart ti-gateway@trad-ira"},
	} {
		if got := WhatToDo(c.title); !strings.Contains(got, c.want) {
			t.Errorf("%q: %q lacks %q", c.title, got, c.want)
		}
	}
}

// TestTheUnreachablePageChecksTheHealerBeforeAnyRestart: four of the
// healer's stand-down rows forbid a restart by hand, so the page sends the
// owner to the healer's journal and states all four before it gives the
// restart command; since the healer may not have run for the outage, it also
// puts the adapters' hand-over check before any restart by hand, for the
// joint Gateway and an instance's alike (server.md, "Gateway healer";
// ibkr-adapter.md, the RelayCloseTimeout row).
func TestTheUnreachablePageChecksTheHealerBeforeAnyRestart(t *testing.T) {
	for _, c := range []struct{ title, journal, unit string }{
		{"host: IB Gateway is logged in but IBKR's servers are unreachable", "journalctl -u ti-gateway-heal@ti-adapter-boost.service.service", "ti-gateway"},
		{"host: IB Gateway (trad-ira) is logged in but IBKR's servers are unreachable", "journalctl -u ti-gateway-heal@ti-adapter@trad-ira.service.service", "ti-gateway@trad-ira"},
	} {
		got := WhatToDo(c.title)
		restart := strings.Index(got, "sudo systemctl restart "+c.unit+",")
		if restart < 0 {
			t.Fatalf("%q: %q lacks the restart of %s", c.title, got, c.unit)
		}
		for _, first := range []string{c.journal, "newest row for this outage", "order-busy", "guard-unreadable", "login-problem", "owner-stopped", "do not restart", "whatever the hand-over check shows", "with any other row or no row for this outage", "no row for this outage", "kept stopped", "the healer inactive or failed", "hand-over check", "nothing outstanding", "RelayCloseTimeout", "if any cannot be established, do not restart", "check IBKR's system status"} {
			if i := strings.Index(got, first); i < 0 || i > restart {
				t.Errorf("%q: %q does not give %q before the restart command", c.title, got, first)
			}
		}
		// The absence of a stand-down row authorizes nothing: the healer may
		// not have run, so outside a window the hand-over check comes first.
		if strings.Contains(got, "with or without a healer row") || strings.Contains(got, "heal@*") {
			t.Errorf("%q: %q lets a stand-down row reach the restart or reads every Gateway's healer", c.title, got)
		}
		stopped, healer, reread, check := strings.Index(got, "kept stopped"), strings.Index(got, "the healer inactive or failed"), strings.Index(got, "its newest row re-read"), strings.Index(got, "hand-over check showing")
		if stopped < 0 || healer < stopped || reread < healer || check < reread {
			t.Errorf("%q: %q does not order adapters stopped, healer finished, its row re-read, hand-over check", c.title, got)
		}
		if status := strings.Index(got, "check IBKR's system status"); status < check {
			t.Errorf("%q: %q does not check IBKR's system status after the hand-over check and before the restart", c.title, got)
		}
		if outside, check := strings.Index(got, "Outside one"), strings.Index(got, "hand-over check showing"); outside < 0 || check < outside {
			t.Errorf("%q: %q does not put the hand-over check on the restart path outside a window", c.title, got)
		}
	}
}

// TestTheUnreachablePageRefusesARestartAroundTheHealer: the page never has
// the owner veto a running healer (a reset after its last check cannot cancel
// its adapter start, and the reset itself makes it write owner-stopped), so it
// fails closed instead: no restart while the healer runs, and none once it has
// finished if its newest row, read again, is a stand-down row or its adapter
// start, or if any adapter is no longer stopped (server.md, "Gateway healer").
func TestTheUnreachablePageRefusesARestartAroundTheHealer(t *testing.T) {
	for _, title := range []string{
		"host: IB Gateway is logged in but IBKR's servers are unreachable",
		"host: IB Gateway (trad-ira) is logged in but IBKR's servers are unreachable",
	} {
		got := WhatToDo(title)
		restart := strings.Index(got, "Then check IBKR's system status")
		for _, c := range []struct{ refused, says string }{
			{"the healer still running", "not while it runs"},
			{"the healer having started an adapter", "no adapter-start step"},
			{"a stand-down row written after the first read", "no stand-down row"},
			{"an adapter no longer stopped", "every adapter still stopped"},
		} {
			if i := strings.Index(got, c.says); i < 0 || restart < 0 || i > restart {
				t.Errorf("%q: %q does not refuse a restart on %s (%q) before the restart", title, got, c.refused, c.says)
			}
		}
		for _, veto := range []string{"vetoed", "reset-failed"} {
			if strings.Contains(got, veto) {
				t.Errorf("%q: %q still has the owner veto a running healer (%q)", title, got, veto)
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
