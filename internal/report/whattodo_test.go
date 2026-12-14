package report

import (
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

// TestEverySellByHandPageCarriesTheGuardSteps: a page that tells the owner
// to sell by hand says, before any hand sale, to stop the adapter, then the engine
// (states-and-kill-switch.md, "Selling by hand safely", step 1), so a hand
// sale cannot go out beside the program's; each reason has its own clause,
// and an unknown reason keeps the guard and points to the manual.
func TestEverySellByHandPageCarriesTheGuardSteps(t *testing.T) {
	const guard = "stop the adapter, then the engine"
	titles := []string{
		"joint: sale back to 98% refused, sell by hand (SPY)",
		"joint: sale back to 98% released, not sent (dry-run)",
		"joint: sale back to 98% failed (canceled, SPY)",
		"joint: sale of SPY withheld (stale-broker-snapshot)",
	}
	for _, reason := range []string{"broker-values-unreadable", "unknown-working-sell", "non-positive-broker-values", "synthetic"} {
		title := "joint: sale of SPY withheld, sell by hand (" + reason + ")"
		titles = append(titles, title)
		got := WhatToDo(title)
		if reason != "synthetic" && !strings.Contains(got, reason+": ") {
			t.Errorf("%s: no clause of its own: %q", reason, got)
		}
		if reason == "synthetic" && !strings.Contains(got, whatToDoFallback) {
			t.Errorf("an unknown reason does not point to the manual: %q", got)
		}
	}
	if got := WhatToDo("joint: sale of SPY withheld, sell by hand (unknown-working-sell)"); !strings.Contains(got, "CONTAINMENT REQUIRED") {
		t.Errorf("unknown-working-sell does not say CONTAINMENT REQUIRED: %q", got)
	}
	for _, title := range titles {
		got := WhatToDo(title)
		if !strings.Contains(got, guard) || strings.Contains(got, "the page gives") {
			t.Errorf("%q: %q does not carry the guard steps itself", title, got)
			continue
		}
		at := strings.Index(got, guard)
		for _, sale := range []string{"sell back to 98%", "by hand"} {
			// "if you must sell by hand, first stop ..." states a condition, not an instruction to sell.
			if i := strings.Index(got, sale); i >= 0 && i < at && !strings.HasSuffix(got[:i], "you must sell ") {
				t.Errorf("%q: %q puts the hand sale (%q) before the guard steps", title, got, sale)
			}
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
