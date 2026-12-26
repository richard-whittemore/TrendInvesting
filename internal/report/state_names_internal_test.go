package report

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// The summary's engine states are the event package's names, not copies of
// their spellings, so the two cannot drift (see internal/event's
// EngineState constants).
func TestSummaryStatesAliasTheEventStates(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "summary.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"StateNormal":   "EngineStateNormal",
		"StateDegraded": "EngineStateDegraded",
		"StateHalted":   "EngineStateHalted",
	}
	found := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			target, tracked := want[name.Name]
			if !tracked {
				continue
			}
			found[name.Name] = true
			sel, ok := spec.Values[i].(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != target {
				t.Errorf("%s is not event.%s", name.Name, target)
				continue
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "event" {
				t.Errorf("%s is not event.%s", name.Name, target)
			}
		}
		return true
	})
	for name := range want {
		if !found[name] {
			t.Errorf("summary.go declares no %s", name)
		}
	}
}

// A Degraded state whose scope names nothing should not occur (name), and
// the gate's model fails closed on it to freezing every instrument
// (freezes), so what a pending cash read says it refuses never claims that
// sells of other instruments continue (AGENTS.md, fail closed on unknown).
func TestAScopelessDegradedStateFreezesEveryInstrumentInItsText(t *testing.T) {
	scopeless := gateState{state: event.EngineStateDegraded}
	if !scopeless.freezes("SPY") {
		t.Fatal("freezes no longer fails closed on a scope that names nothing")
	}
	for _, boost := range []bool{false, true} {
		got := refusedOutsideNormal(boost, scopeless, killOff, "")
		if !strings.Contains(got, "every instrument is to be treated as frozen, since its scope names none") || !strings.HasSuffix(got, "no other sell goes") ||
			strings.Contains(got, "continue") {
			t.Errorf("boost %v: %q; want every instrument treated as frozen and no other sell", boost, got)
		}
	}
}

// withoutBuyEffect keeps only words it knows to be the gate's: the detail less
// the gate's own effect text, or else the first clause of a detail in the
// gate's pending-cash-read form; any other detail is replaced by a fixed text,
// so an effect worded otherwise is never kept (AGENTS.md, fail closed on
// unknown).
func TestWithoutBuyEffectKeepsOnlyTheGatesWords(t *testing.T) {
	const fixed = "pending-cash-read (detail in the journal)"
	for _, c := range []struct{ name, detail, want string }{
		{"the gate's effect", "pending-cash-read: total cash: book 1.00, IBKR 2.00; a: " + risklimit.PendingCashIncreaseEffect + "; b", "pending-cash-read: total cash: book 1.00, IBKR 2.00; a; b"},
		{"another effect", "pending-cash-read: total cash: book 1.00, IBKR 2.00; a: buys continue; b", "pending-cash-read: total cash: book 1.00, IBKR 2.00"},
		{"no separator", "pending-cash-read: total cash: book 1.00, IBKR 2.00, buys continue", fixed},
		{"no lead-in", "total cash: book 1.00, IBKR 2.00; buys continue", fixed},
		{"empty", "", fixed},
	} {
		if got := withoutBuyEffect(c.detail); got != c.want {
			t.Errorf("%s: withoutBuyEffect(%q) = %q, want %q", c.name, c.detail, got, c.want)
		}
	}
}
