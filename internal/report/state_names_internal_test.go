package report

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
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
