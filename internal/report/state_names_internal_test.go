package report

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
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
