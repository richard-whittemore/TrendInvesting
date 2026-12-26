package manualaudit

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const conditionalClassCell = "Class: operational; capital-safety for an engine, adapter or Gateway failure near a session"

// classAudit is the audit of a synthetic class index against the program's
// own alerts.
func classAudit(t *testing.T, rows ...string) []string {
	t.Helper()
	root := repoRoot(t)
	manual := "## Alert class index\n\n| Alert text | Paging class |\n| --- | --- |\n" + strings.Join(rows, "\n") + "\n\n## Next\n"
	var got []string
	for _, p := range classIndexProblems(manual, alertKinds(t, root)) {
		if !strings.HasPrefix(p, "alert title ") {
			got = append(got, p)
		}
	}
	return got
}

func TestAClassIndexClassThatDiffersFromTheCodeFails(t *testing.T) {
	const (
		capital     = "Class: capital-safety"
		operational = "Class: operational"
	)
	for _, row := range []struct{ title, right string }{
		{"`<account>: order refused (<reason>)`", capital},
		{"`<account>: engine <state> (<reason>)`", capital},
		{"`<account>: account changed`", operational},
		{"`<host>: IB Gateway is logged out`", operational},
		{"`<host>: IB Gateway reset wait`", operational},
		{"`<host>: IB Gateway session used by another login`", capital},
		{"`<host>: IB Gateway is logged in but IBKR's servers are unreachable`", operational},
		{"`<account>: state at reporter start: <state>`", capital},
		{"`<account>: the reporter cannot read the adapter's incomplete-read record`", operational},
		{"`<host>: <unit> failed`", conditionalClassCell},
		{"`<host>: <unit> still failing`", conditionalClassCell},
		{"`<account>: delivery <name> waits for a complete IBKR reading`, or `<account>: <n> deliveries wait for a complete IBKR reading`", capital},
	} {
		for _, cell := range []string{capital, operational, conditionalClassCell} {
			got := classAudit(t, "| "+row.title+" | "+cell+" |")
			if cell == row.right && len(got) != 0 {
				t.Errorf("%s with the code's class %q: %q", row.title, cell, got)
			}
			if cell != row.right && len(got) == 0 {
				t.Errorf("%s passed with %q; the code says %q", row.title, cell, row.right)
			}
		}
	}
}

func TestAClassIndexRowTheAuditCannotMapFails(t *testing.T) {
	for _, row := range []string{
		"| `<account>: an alert no code sends` | Class: capital-safety |",
		"| `<account>: order refused (<reason>)`, or `<account>: another` | Class: capital-safety |",
		"| an alert with no title | Class: capital-safety |",
		"|`<account>: order refused (<reason>)` | Class: operational |",
		"  | `<account>: order refused (<reason>)` | Class: operational |",
	} {
		if got := classAudit(t, row); len(got) == 0 {
			t.Errorf("passed: %s", row)
		}
	}
}

func TestTheClassIndexAgreesWithTheCode(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "docs", "manual", "alerts-and-dashboard.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range classIndexProblems(string(raw), alertKinds(t, root)) {
		t.Error(p)
	}
}

// rewrittenTitle is a title written onto an alert another function built.
// builders are the internal/report functions that build that alert, each
// with the only kind it writes, and sources are the only ways the retitled
// variable may be bound.
type rewrittenTitle struct {
	builders map[string]report.Kind
	sources  []string
}

// parameterSource is a variable the declaration does not build. Only
// stateRetitler may hold one, and rewrittenSourceProblems checks its callers.
const (
	parameterSource = "unread"
	stateRetitler   = "WithFailedUnits"
	stateTitle      = "%s: state at reporter start: %s"
)

var rewrittenTitleKinds = map[string]rewrittenTitle{
	stateTitle: {map[string]report.Kind{"StateAtStartAlert": report.KindStateAtStart}, []string{parameterSource}},
	"%s: IB Gateway is logged in but IBKR's servers are unreachable": {
		map[string]report.Kind{"GatewayLoggedOutAlert": report.KindGatewayLoggedOut, "GatewayResetWaitAlert": report.KindGatewayResetWait},
		[]string{
			"report.GatewayLoggedOutAlert(host, *h.Since, now, said)",
			"report.GatewayResetWaitAlert(host, now, said)",
			"target.present(a)",
		},
	},
	"%s: IB Gateway: IBKR's servers treated as unreachable (login status unknown)": {
		map[string]report.Kind{"GatewayLoggedOutAlert": report.KindGatewayLoggedOut, "GatewayResetWaitAlert": report.KindGatewayResetWait},
		[]string{
			"report.GatewayLoggedOutAlert(host, *h.Since, now, said)",
			"report.GatewayResetWaitAlert(host, now, said)",
			"target.present(a)",
		},
	},
}

// keptTitles are the only titles the audit need not read: each is another
// alert's own title, prefixed, renamed or redacted, or the phone's copy.
var keptTitles = map[string]bool{
	"report.StateAtStartTitle + a.Title":                 true,
	"report.StateNotSavedTitle + a.Title":                true,
	`"State not saved. Acknowledge by hand. " + a.Title`: true,
	"strings.Replace(a.Title, gatewayName, g.name(), 1)": true,
	"field(a.Title)":          true,
	"report.WhatToDoAbout(a)": true,
}

// rewrittenTitleProblems holds each rewrittenTitleKinds builder to its kind:
// every return is an Alert literal, empty or with that Kind. A bare return or
// a named result is refused.
func rewrittenTitleProblems(src source, consts constants) (problems []string) {
	for format, entry := range rewrittenTitleKinds {
		for builder, kind := range entry.builders {
			found := 0
			for _, f := range src.files {
				for _, decl := range f.Decls {
					fd, ok := decl.(*ast.FuncDecl)
					if !ok || fd.Name.Name != builder {
						continue
					}
					if r := fd.Type.Results; r != nil && len(r.List) > 0 && len(r.List[0].Names) > 0 {
						problems = append(problems, fmt.Sprintf("rewritten title %q: %s has named results, which the audit cannot read", format, builder))
					}
					ast.Inspect(fd, func(n ast.Node) bool {
						ret, ok := n.(*ast.ReturnStmt)
						if !ok {
							return true
						}
						if len(ret.Results) == 0 {
							problems = append(problems, fmt.Sprintf("rewritten title %q: %s has a bare return, whose kind the audit cannot read", format, builder))
							return true
						}
						lit, ok := ret.Results[0].(*ast.CompositeLit)
						if !ok {
							problems = append(problems, fmt.Sprintf("rewritten title %q: %s returns %s, whose kind the audit cannot read", format, builder, types.ExprString(ret.Results[0])))
							return true
						}
						if len(lit.Elts) == 0 {
							return true
						}
						var written ast.Expr
						for _, elt := range lit.Elts {
							if kv, ok := elt.(*ast.KeyValueExpr); ok && types.ExprString(kv.Key) == "Kind" {
								written = kv.Value
							}
						}
						if v, ok := constString(written, consts, 0); !ok || report.Kind(v) != kind {
							problems = append(problems, fmt.Sprintf("rewritten title %q: %s does not return kind %q", format, builder, kind))
						}
						found++
						return true
					})
				}
			}
			if found == 0 {
				problems = append(problems, fmt.Sprintf("rewritten title %q: no Kind found in %s; the entry is stale", format, builder))
			}
		}
	}
	return problems
}

// rewrittenSourceProblems holds the other sources to the only forms the audit
// reads, and refuses every other. stateRetitler and present are only called,
// each on a plain variable. The variable given to stateRetitler is a local
// whose name nothing declares at package level, bound once from the first
// result of StateAtStartAlert at the top level of the calling function, before
// the call. It is otherwise bound only by stateRetitler, and is not written
// into, address-taken or a method receiver. present returns its
// one parameter, and only sets that parameter's fields other than Kind. Every
// call is checked, and internal/report is imported under its own name: a dot or
// renamed import spells its names in ways this audit cannot follow.
func rewrittenSourceProblems(src source) (problems []string) {
	declared := packageNames(src)
	for _, f := range src.files {
		for _, spec := range f.Imports {
			if spec.Name != nil && spec.Name.Name != "report" && spec.Path.Value == `"github.com/richard-whittemore/TrendInvesting/internal/report"` {
				problems = append(problems, fmt.Sprintf("%s: a dot import or renamed import of the report package, whose names this audit cannot follow", src.fset.Position(spec.Pos())))
			}
		}
		for _, decl := range f.Decls {
			fd, _ := decl.(*ast.FuncDecl)
			name := "package-level declaration"
			if fd != nil {
				name = fd.Name.Name
			}
			refuse := func(n ast.Node, why string) {
				problems = append(problems, fmt.Sprintf("%s: %s: %s", src.fset.Position(n.Pos()), name, why))
			}
			called := map[*ast.Ident]bool{}
			retitled := map[string][]ast.Node{}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					var callee *ast.Ident
					switch fun := n.Fun.(type) {
					case *ast.Ident:
						callee = fun
					case *ast.SelectorExpr:
						callee = fun.Sel
					}
					if callee == nil || (callee.Name != stateRetitler && callee.Name != "present") {
						return true
					}
					called[callee] = true
					var arg *ast.Ident
					if len(n.Args) > 0 {
						arg, _ = n.Args[0].(*ast.Ident)
					}
					switch {
					case arg == nil:
						refuse(n, callee.Name+" is not given a plain variable")
					case callee.Name == stateRetitler:
						retitled[arg.Name] = append(retitled[arg.Name], n)
					}
				case *ast.SelectorExpr:
					if n.Sel.Name == "present" && !called[n.Sel] {
						refuse(n, "present is used other than by calling it")
					}
				case *ast.Ident:
					if n.Name == stateRetitler && !called[n] && (fd == nil || n != fd.Name) {
						refuse(n, stateRetitler+" is used other than by calling it")
					}
				}
				return true
			})
			for variable, calls := range retitled {
				starts := 0
				ast.Inspect(decl, func(n ast.Node) bool {
					for _, target := range writtenBy(n) {
						if id := rootName(target); id == nil || id.Name != variable {
							continue
						}
						if a, ok := n.(*ast.AssignStmt); ok && len(a.Rhs) == 1 && target == a.Lhs[0] {
							if _, plain := target.(*ast.Ident); plain {
								if c, ok := a.Rhs[0].(*ast.CallExpr); ok {
									switch types.ExprString(c.Fun) {
									case "report.StateAtStartAlert":
										starts++
										continue
									case "report." + stateRetitler:
										continue
									}
								}
							}
						}
						refuse(n, variable+", given to "+stateRetitler+", is bound, written into or lent in a form the audit cannot read")
					}
					return true
				})
				for _, call := range calls {
					if starts != 1 || declared[variable] || fd == nil || !startsAtTop(fd, variable, call.Pos()) {
						refuse(call, stateRetitler+" is given an alert not from StateAtStartAlert")
					}
				}
			}
			if fd != nil && fd.Recv != nil && fd.Name.Name == "present" && fd.Body != nil {
				presentShape(fd, refuse)
			}
		}
	}
	return problems
}

// packageNames are the names src declares at package level.
func packageNames(src source) map[string]bool {
	names := map[string]bool{}
	for _, f := range src.files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					names[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch spec := spec.(type) {
					case *ast.ValueSpec:
						for _, name := range spec.Names {
							names[name.Name] = true
						}
					case *ast.TypeSpec:
						names[spec.Name.Name] = true
					}
				}
			}
		}
	}
	return names
}

// startsAtTop reports whether a statement in fd's outermost block, before
// call, declares variable as the first result of StateAtStartAlert.
func startsAtTop(fd *ast.FuncDecl, variable string, call token.Pos) bool {
	return fd.Body != nil && slices.ContainsFunc(fd.Body.List, func(stmt ast.Stmt) bool {
		a, ok := stmt.(*ast.AssignStmt)
		if !ok || a.Tok != token.DEFINE || a.End() > call || len(a.Rhs) != 1 {
			return false
		}
		id, ok := a.Lhs[0].(*ast.Ident)
		c, called := a.Rhs[0].(*ast.CallExpr)
		return ok && called && id.Name == variable && types.ExprString(c.Fun) == "report.StateAtStartAlert"
	})
}

// presentShape refuses any form of present that might return an alert other
// than its parameter, or with another Kind (see rewrittenSourceProblems).
func presentShape(fd *ast.FuncDecl, refuse func(ast.Node, string)) {
	params := fd.Type.Params.List
	if len(params) != 1 || len(params[0].Names) != 1 {
		refuse(fd, "present does not take one named alert")
		return
	}
	given := params[0].Names[0].Name
	if r := fd.Type.Results; r != nil && len(r.List) > 0 && len(r.List[0].Names) > 0 {
		refuse(fd, "present has named results")
	}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if ret, ok := n.(*ast.ReturnStmt); ok {
			var id *ast.Ident
			if len(ret.Results) == 1 {
				id, _ = ret.Results[0].(*ast.Ident)
			}
			if id == nil || id.Name != given {
				refuse(ret, "present returns an alert it was not given")
			}
		}
		for _, target := range writtenBy(n) {
			if id := rootName(target); id == nil || id.Name != given {
				continue
			}
			if a, ok := n.(*ast.AssignStmt); ok && a.Tok != token.DEFINE {
				if sel, ok := target.(*ast.SelectorExpr); ok && sel.Sel.Name != "Kind" {
					if _, direct := sel.X.(*ast.Ident); direct {
						continue
					}
				}
			}
			refuse(n, "present binds, writes into or lends its alert in a form the audit cannot read")
		}
		return true
	})
}

// writtenBy is what n binds, writes, takes the address of or calls a method
// on.
func writtenBy(n ast.Node) []ast.Expr {
	var out []ast.Expr
	switch n := n.(type) {
	case *ast.AssignStmt:
		return n.Lhs
	case *ast.IncDecStmt:
		out = append(out, n.X)
	case *ast.ValueSpec:
		for _, name := range n.Names {
			out = append(out, name)
		}
	case *ast.Field:
		for _, name := range n.Names {
			out = append(out, name)
		}
	case *ast.RangeStmt:
		out = append(out, n.Key, n.Value)
	case *ast.UnaryExpr:
		if n.Op == token.AND {
			out = append(out, n.X)
		}
	case *ast.CallExpr:
		if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
			out = append(out, sel.X)
		}
	}
	return out
}

// rootName is the name e is, or selects, indexes, slices or dereferences,
// through any parentheses; nil if there is none.
func rootName(e ast.Expr) *ast.Ident {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return x
		case *ast.ParenExpr:
			e = x.X
		case *ast.SelectorExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		default:
			return nil
		}
	}
}

// classRuleProblems holds Alert.Class to what classCellFor probes: it reads
// only the Kind and the Key, and the Key only by a unit prefix probed here.
func classRuleProblems(src source) (problems []string) {
	found := false
	for _, f := range src.files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Name.Name != "Class" || fd.Recv == nil || types.ExprString(fd.Recv.List[0].Type) != "Alert" {
				continue
			}
			found = true
			// kinds are the Kind constants compared with a.Kind.
			kinds := map[*ast.Ident]bool{}
			compared := func(exprs ...ast.Expr) {
				for _, e := range exprs {
					if id, ok := e.(*ast.Ident); ok && strings.HasPrefix(id.Name, "Kind") {
						kinds[id] = true
					}
				}
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SwitchStmt:
					if n.Tag == nil || types.ExprString(n.Tag) != "a.Kind" {
						return true
					}
					for _, clause := range n.Body.List {
						compared(clause.(*ast.CaseClause).List...)
					}
				case *ast.BinaryExpr:
					if types.ExprString(n.X) == "a.Kind" {
						compared(n.Y)
					}
				case *ast.Ident:
					if !kinds[n] && !slices.Contains([]string{"a", "near", "strings", "true", "false", "CapitalSafety", "Operational"}, n.Name) {
						problems = append(problems, "Alert.Class reads "+n.Name+", which the audit does not probe")
					}
				case *ast.SelectorExpr:
					if s := types.ExprString(n); s != "a.Kind" && s != "a.Key" && s != "strings.HasPrefix" {
						problems = append(problems, "Alert.Class reads "+s+", which the audit does not probe")
					}
					return false // the selected names are judged with it
				case *ast.CallExpr:
					if s := types.ExprString(n.Fun); s != "strings.HasPrefix" {
						problems = append(problems, "Alert.Class calls "+s+", which the audit does not probe")
					}
				case *ast.BasicLit:
					v, _ := strconv.Unquote(n.Value)
					probed := slices.ContainsFunc(probedUnits, func(unit string) bool { return strings.HasPrefix(report.UnitFailedKey(unit, "i"), v) })
					whole := strings.HasSuffix(v, "@") || strings.HasSuffix(v, ".") || v == "unit-failed:ti-adapter"
					if !probed || !whole {
						problems = append(problems, "Alert.Class reads "+n.Value+", which the audit does not probe")
					}
				}
				return true
			})
		}
	}
	if !found {
		problems = append(problems, "Alert.Class not found")
	}
	return problems
}

// probedUnits are the trading units classCellFor asks Alert.Class about.
var probedUnits = []string{"ti-engine@x.service", "ti-adapter@x.service", "ti-adapter-boost.service", "ti-gateway.service", "ti-gateway@x.service"}

// titleNames are the titles whose manual form writes out a value the program
// fills in: the Gateway's instance name, which the index gives as the plain
// Gateway.
var titleNames = map[string]string{
	"%s: %s session used by another login": "%s: IB Gateway session used by another login",
}

// alertKinds maps every alert title internal/report and cmd/reporter write to
// the kinds it is sent with. The empty kind marks a title whose kind the
// audit cannot read, which no index row can agree with.
func alertKinds(t *testing.T, root string) map[string]map[report.Kind]bool {
	t.Helper()
	events := parseDir(t, filepath.Join(root, "internal", "report"))
	out := map[string]map[report.Kind]bool{}
	for _, p := range append(rewrittenTitleProblems(events, events.consts()), classRuleProblems(events)...) {
		t.Error(p)
	}
	reporter := parseDir(t, filepath.Join(root, "cmd", "reporter"))
	for _, p := range typeErrorProblems(events, reporter) {
		t.Error(p)
	}
	for _, p := range append(rewrittenSourceProblems(events), rewrittenSourceProblems(reporter)...) {
		t.Error(p)
	}
	for _, src := range []source{events, reporter} {
		for _, p := range addTitleKinds(out, src, events.consts()) {
			t.Error(p)
		}
	}
	return out
}

// addTitleKinds adds src's titles and their kinds to out. reportConsts
// resolves a kind written as report.Name. A title is paired with the Kind in
// its own literal, or, when assigned later, with the Kind of the literal the
// same function assigned to that variable.
//
// The one pointer to an alert literal it reads is &Alert{...} returned as it
// stands by a declared function. Every other address of an alert literal, or of
// a name alertNames finds, is refused; a plain local name that only takes a
// call's alert, bound once where it is declared (boundOnceLocally), may be
// returned by address. Every other address of a value whose
// type holds an alert (holdsAlertType) is refused too, returned or not: a
// field, an element, a parameter or a type parameter, whatever call it came
// from. So is a pointer method selected on such a value, which takes its
// address without writing &. A name alone does not show that a call returns an
// alert, or that a struct field set in another function holds one. So are a
// type declared from Alert, and the type *Alert anywhere but as the whole type
// of a parameter, result, receiver, struct field or variable, since a literal
// of such a type takes an address without writing &.
func addTitleKinds(out map[string]map[report.Kind]bool, src source, reportConsts constants) (problems []string) {
	consts := src.consts()
	var resolve func(e ast.Expr, consts constants, depth int) (string, bool)
	resolve = func(e ast.Expr, consts constants, depth int) (string, bool) {
		if depth > 16 {
			return "", false
		}
		switch x := e.(type) {
		case *ast.SelectorExpr:
			if pkg, ok := x.X.(*ast.Ident); ok && pkg.Name == "report" {
				return resolve(reportConsts.values[x.Sel.Name], reportConsts, depth+1)
			}
			return "", false
		case *ast.Ident:
			return resolve(consts.values[x.Name], consts, depth+1)
		}
		return constString(e, consts, 0)
	}
	formats := titleFormats(src)
	typed, _ := typeCheck(src)
	var packageVars []ast.Node
	for _, f := range src.files {
		for _, decl := range f.Decls {
			if gd, ok := decl.(*ast.GenDecl); ok && gd.Tok == token.VAR {
				packageVars = append(packageVars, gd)
			}
		}
	}
	// written are the names that hold an alert literal or an Alert type;
	// held adds those that take the alert a call returns.
	packageWritten := alertNames(packageVars, nil, false)
	packageHeld := alertNames(packageVars, nil, true)
	for _, f := range src.files {
		for _, decl := range f.Decls {
			written := alertNames([]ast.Node{decl}, packageWritten, false)
			held := alertNames([]ast.Node{decl}, packageHeld, true)
			// locals are the values the declaration binds to each name; nil
			// is a value the audit cannot read.
			locals := map[string][]ast.Expr{}
			bind := func(name ast.Expr, value ast.Expr) {
				if id, ok := ast.Unparen(name).(*ast.Ident); ok {
					locals[id.Name] = append(locals[id.Name], value)
				}
			}
			cannot := func(n ast.Node, why string) {
				problems = append(problems, fmt.Sprintf("%s: %s, which this audit cannot follow", src.fset.Position(n.Pos()), why))
			}
			var addressed []*ast.Ident
			returned := returnedByDecl(decl)
			// wholeTypes are the *Alert types that stand alone.
			wholeTypes := map[ast.Expr]bool{}
			ast.Inspect(decl, func(n ast.Node) bool {
				// A parenthesised target is refused whatever it writes.
				switch n.(type) {
				case *ast.AssignStmt, *ast.RangeStmt:
					for _, target := range writtenBy(n) {
						if _, ok := target.(*ast.ParenExpr); ok {
							cannot(n, "a parenthesised write target")
						}
					}
				}
				switch n := n.(type) {
				case *ast.TypeSpec:
					if isAlertType(n.Type) {
						cannot(n, "a type declared from Alert")
					}
				case *ast.Field:
					wholeTypes[n.Type] = true
				case *ast.StarExpr:
					if t := types.ExprString(n.X); (t == "Alert" || t == "report.Alert") && !wholeTypes[n] {
						cannot(n, "a type holding pointers to alerts")
					}
				case *ast.AssignStmt:
					paired := len(n.Lhs) == len(n.Rhs)
					for _, lhs := range n.Lhs {
						if _, pointer := lhs.(*ast.StarExpr); pointer {
							cannot(n, "a write through a pointer")
						}
					}
					for i, lhs := range n.Lhs {
						if paired {
							bind(lhs, n.Rhs[i])
						} else {
							bind(lhs, nil)
						}
						if sel, ok := lhs.(*ast.SelectorExpr); ok {
							if sel.Sel.Name == "Kind" {
								cannot(n, "an alert Kind set after its literal")
							}
							if sel.Sel.Name == "Title" && (!paired || n.Tok != token.ASSIGN) {
								cannot(n, "an alert Title set with others or appended to")
							}
						}
					}
				case *ast.ValueSpec:
					wholeTypes[n.Type] = true
					for i, name := range n.Names {
						if len(n.Values) == len(n.Names) {
							bind(name, n.Values[i])
						} else {
							bind(name, nil)
						}
					}
				case *ast.FuncDecl:
					if n.Recv != nil {
						for _, field := range n.Recv.List {
							for _, name := range field.Names {
								bind(name, nil)
							}
						}
					}
				case *ast.FuncType:
					for _, list := range []*ast.FieldList{n.Params, n.Results} {
						if list != nil {
							for _, field := range list.List {
								for _, name := range field.Names {
									bind(name, nil)
								}
							}
						}
					}
				case *ast.RangeStmt:
					for _, target := range writtenBy(n) {
						switch t := target.(type) {
						case *ast.StarExpr:
							cannot(n, "a write through a pointer")
						case *ast.SelectorExpr:
							if t.Sel.Name == "Kind" || t.Sel.Name == "Title" {
								cannot(n, "an alert Kind or Title set by a range")
							}
						}
					}
					bind(n.Key, nil)
					bind(n.Value, nil)
				case *ast.UnaryExpr:
					if n.Op != token.AND {
						return true
					}
					if holdsAlert(n.X) && !returned[n] {
						cannot(n, "a pointer to an alert literal")
					}
					// Returned as it stands, the address of an alert literal or
					// of a plain local that only takes a call's alert is a fresh
					// alert's; any other returned address lends a held one.
					_, literal := n.X.(*ast.CompositeLit)
					local, plain := n.X.(*ast.Ident)
					freshReturn := returned[n] && (literal || plain && held[local.Name] && !written[local.Name] && boundOnceLocally(typed, decl, local))
					if tv, typed := typed.Types[n.X]; typed && holdsAlertType(tv.Type, map[types.Type]bool{}) && !freshReturn {
						cannot(n, "the address of a value holding an alert")
					}
					if id := rootName(n.X); id != nil {
						addressed = append(addressed, id)
						if written[id.Name] || held[id.Name] && !returned[n] {
							cannot(id, "the address of an alert")
						}
					}
				case *ast.SelectorExpr:
					if implicitAlertAddress(typed, n) {
						cannot(n, "a pointer method on a value holding an alert, which takes its address")
					}
				case *ast.CompositeLit:
					if positionalAlert(n) {
						cannot(n, "an Alert listing its fields by position")
					}
				}
				return true
			})
			for _, id := range addressed {
				bind(id, nil)
			}
			kindsOf := func(e ast.Expr) []report.Kind {
				if e == nil {
					return []report.Kind{""}
				}
				id, isName := e.(*ast.Ident)
				if !isName || len(locals[id.Name]) == 0 {
					v, _ := resolve(e, consts, 0)
					return []report.Kind{report.Kind(v)}
				}
				var kinds []report.Kind
				for _, value := range locals[id.Name] {
					v, _ := resolve(value, consts, 0) // nil reads as the unread kind
					kinds = append(kinds, report.Kind(v))
				}
				return kinds
			}
			field := func(e ast.Expr, name string) ast.Expr {
				if u, ok := e.(*ast.UnaryExpr); ok {
					e = u.X
				}
				if lit, ok := e.(*ast.CompositeLit); ok {
					for _, elt := range lit.Elts {
						if kv, ok := elt.(*ast.KeyValueExpr); ok {
							if id, ok := kv.Key.(*ast.Ident); ok && id.Name == name {
								return kv.Value
							}
						}
					}
				}
				return nil
			}
			// add records title under kinds; sources are the retitled
			// variable's other bindings, nil for a literal's own title.
			add := func(title ast.Expr, kinds []report.Kind, sources []string) {
				titles, ok := formats(title, 0)
				// A name followed by constant words, as in account + ": x".
				if sum, isSum := title.(*ast.BinaryExpr); !ok && isSum && sum.Op == token.ADD {
					if _, isName := sum.X.(*ast.Ident); isName {
						if words, constant := constString(sum.Y, consts, 0); constant {
							titles, ok = []string{"%s" + words}, true
						}
					}
				}
				if !ok {
					if !keptTitles[types.ExprString(title)] {
						cannot(title, "an alert Title "+types.ExprString(title))
					}
					return
				}
				for _, format := range titles {
					if named, ok := titleNames[format]; ok {
						format = named
					}
					own := kinds
					if len(sources) > 0 {
						entry, declared := rewrittenTitleKinds[format]
						allowed := declared && !slices.ContainsFunc(sources, func(s string) bool { return !slices.Contains(entry.sources, s) })
						if fd, ok := decl.(*ast.FuncDecl); slices.Contains(sources, parameterSource) && (!ok || fd.Name.Name != stateRetitler) {
							allowed = false
						}
						if allowed {
							own = slices.AppendSeq(slices.Clip(own), maps.Values(entry.builders))
						} else {
							own = append(slices.Clip(own), "")
						}
					}
					if len(own) == 0 {
						own = []report.Kind{""}
					}
					if out[format] == nil {
						out[format] = map[report.Kind]bool{}
					}
					for _, k := range own {
						out[format][k] = true
					}
				}
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CompositeLit:
					if title := field(n, "Title"); title != nil {
						add(title, kindsOf(field(n, "Kind")), nil)
					}
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "Title" || len(n.Lhs) != len(n.Rhs) {
							continue
						}
						var kinds []report.Kind
						var sources []string
						v, isName := sel.X.(*ast.Ident)
						if !isName || len(locals[v.Name]) == 0 {
							sources = []string{types.ExprString(sel.X)}
						} else {
							for _, value := range locals[v.Name] {
								switch kind := field(value, "Kind"); {
								case kind != nil:
									kinds = append(kinds, kindsOf(kind)...)
								case value == nil:
									sources = append(sources, parameterSource)
								default:
									sources = append(sources, types.ExprString(value))
								}
							}
						}
						add(n.Rhs[i], kinds, sources)
					}
				}
				return true
			})
		}
	}
	return problems
}

// reportPath is internal/report's import path, whose Alert holdsAlertType finds.
const reportPath = "github.com/richard-whittemore/TrendInvesting/internal/report"

var (
	// typeChecks keeps each source's type information, keyed by its first
	// file, and sourceImporter the packages it imported; the source importer is
	// not safe for concurrent use, so typeCheckMu guards both.
	typeCheckMu    sync.Mutex
	typeChecks     = map[*ast.File]typeCheckResult{}
	sourceImporter = sync.OnceValue(func() types.Importer { return importer.ForCompiler(token.NewFileSet(), "source", nil) })
)

type typeCheckResult struct {
	info *types.Info
	errs []error
}

// typeCheck is src's type information, read with go/types and importing every
// package from source, so the address check knows an alert by its type and not
// by its name. A source whose package is named report is checked as
// internal/report itself. errs are the checker's complaints.
//
// Invariant: alertKinds fails the audit when internal/report or cmd/reporter
// reports any type error (typeErrorProblems), so no program expression goes
// untyped. Only the audit's own snippets, which call helpers they never
// declare, may leave an expression untyped; it is then judged by the syntax
// checks alone.
func typeCheck(src source) (*types.Info, []error) {
	typeCheckMu.Lock()
	defer typeCheckMu.Unlock()
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
	}
	if len(src.files) == 0 {
		return info, nil
	}
	if r, ok := typeChecks[src.files[0]]; ok {
		return r.info, r.errs
	}
	var errs []error
	conf := types.Config{Importer: sourceImporter(), Error: func(err error) { errs = append(errs, err) }}
	path := "manualaudit.invalid/" + src.files[0].Name.Name
	if src.files[0].Name.Name == "report" {
		path = reportPath
	}
	_, _ = conf.Check(path, src.fset, src.files, info) // every error is in errs
	typeChecks[src.files[0]] = typeCheckResult{info, errs}
	return info, errs
}

// typeErrorProblems is one problem for each program package in srcs that
// reports a type error, since the address check cannot read its types.
func typeErrorProblems(srcs ...source) (problems []string) {
	for _, src := range srcs {
		if _, errs := typeCheck(src); len(errs) != 0 {
			problems = append(problems, fmt.Sprintf("%s does not type-check, so the address check cannot read its types: %v", src.fset.Position(src.files[0].Pos()), errs))
		}
	}
	return problems
}

// boundOnceLocally reports that id names a variable declared inside a
// function, not at package level, and that decl, function literals included,
// binds or writes it exactly once, where it is declared, and takes its address
// exactly once, by & or by a pointer method selected on it. A returned address
// of such a name is a fresh copy no other code can change.
func boundOnceLocally(info *types.Info, decl ast.Decl, id *ast.Ident) bool {
	v, ok := info.Uses[id].(*types.Var)
	if !ok || v.IsField() || v.Pkg() == nil || v.Parent() == nil || v.Parent() == v.Pkg().Scope() {
		return false
	}
	is := func(e ast.Expr) bool {
		root := rootName(e)
		return root != nil && (info.Uses[root] == v || info.Defs[root] == v)
	}
	bindings, declared, addresses := 0, false, 0
	ast.Inspect(decl, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.UnaryExpr:
			if n.Op == token.AND && is(n.X) {
				addresses++
			}
			return true
		case *ast.SelectorExpr:
			if implicitAlertAddress(info, n) && is(n.X) {
				addresses++
			}
		case *ast.CallExpr:
			return true // a method called is not a binding
		}
		for _, target := range writtenBy(n) {
			root := rootName(target)
			if root == nil {
				continue
			}
			if info.Defs[root] == v {
				bindings, declared = bindings+1, true
			} else if info.Uses[root] == v {
				bindings++
			}
		}
		return true
	})
	return bindings == 1 && declared && addresses == 1
}

// implicitAlertAddress reports a pointer-receiver method selected on a value,
// not a pointer, whose type holds an alert: Go takes that value's address
// without an &.
func implicitAlertAddress(info *types.Info, sel *ast.SelectorExpr) bool {
	s, ok := info.Selections[sel]
	if !ok || s.Kind() != types.MethodVal || s.Indirect() {
		return false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok {
		return false
	}
	recv := fn.Signature().Recv()
	if recv == nil {
		return false
	}
	if _, pointer := recv.Type().(*types.Pointer); !pointer {
		return false
	}
	if _, pointer := s.Recv().Underlying().(*types.Pointer); pointer {
		return false
	}
	return holdsAlertType(s.Recv(), map[types.Type]bool{})
}

// holdsAlertType reports a type that is internal/report's Alert or holds one:
// through a pointer, slice, array, map key or value, channel, or struct field,
// at any depth. A type parameter counts as holding one, since any type,
// an alert among them, may stand for it.
func holdsAlertType(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	if _, ok := t.(*types.TypeParam); ok {
		return true
	}
	if n, ok := t.(*types.Named); ok {
		if o := n.Obj(); o.Name() == "Alert" && o.Pkg() != nil && o.Pkg().Path() == reportPath {
			return true
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return holdsAlertType(u.Elem(), seen)
	case *types.Slice:
		return holdsAlertType(u.Elem(), seen)
	case *types.Array:
		return holdsAlertType(u.Elem(), seen)
	case *types.Map:
		return holdsAlertType(u.Key(), seen) || holdsAlertType(u.Elem(), seen)
	case *types.Chan:
		return holdsAlertType(u.Elem(), seen)
	case *types.Struct:
		for i := range u.NumFields() {
			if holdsAlertType(u.Field(i).Type(), seen) {
				return true
			}
		}
	}
	return false
}

// alertLiteral reports a literal of type Alert, or one with a Kind or Title.
func alertLiteral(lit *ast.CompositeLit) bool {
	if lit.Type != nil {
		if s := types.ExprString(lit.Type); s == "Alert" || s == "report.Alert" {
			return true
		}
	}
	return slices.ContainsFunc(lit.Elts, func(e ast.Expr) bool {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			return false
		}
		key := types.ExprString(kv.Key)
		return key == "Kind" || key == "Title"
	})
}

// alertNames are known and the names nodes declare or write with an Alert type,
// an alert literal or another such name, and, when calls is set, with the result
// of a call to a function named ...Alert or ...Alerts. It reads syntax, so it
// takes every name in such an expression as holding an alert.
func alertNames(nodes []ast.Node, known map[string]bool, calls bool) map[string]bool {
	names := maps.Clone(known)
	if names == nil {
		names = map[string]bool{}
	}
	involves := func(e ast.Expr) bool {
		if e == nil {
			return false
		}
		found := holdsAlert(e)
		ast.Inspect(e, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				found = found || n.Name == "Alert" || names[n.Name]
			case *ast.CallExpr:
				fun := types.ExprString(n.Fun)
				found = found || calls && (strings.HasSuffix(fun, "Alert") || strings.HasSuffix(fun, "Alerts"))
			}
			return !found
		})
		return found
	}
	for grew := true; grew; {
		grew = false
		mark := func(target ast.Expr, from ...ast.Expr) {
			if target == nil {
				return
			}
			if id := rootName(target); id != nil && id.Name != "_" && !names[id.Name] && slices.ContainsFunc(from, involves) {
				names[id.Name], grew = true, true
			}
		}
		for _, node := range nodes {
			ast.Inspect(node, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						if len(n.Lhs) == len(n.Rhs) {
							mark(lhs, n.Rhs[i])
						} else {
							mark(lhs, n.Rhs...)
						}
					}
				case *ast.ValueSpec:
					for _, name := range n.Names {
						mark(name, append([]ast.Expr{n.Type}, n.Values...)...)
					}
				case *ast.Field:
					for _, name := range n.Names {
						mark(name, n.Type)
					}
				case *ast.RangeStmt:
					mark(n.Key, n.X)
					mark(n.Value, n.X)
				}
				return true
			})
		}
	}
	return names
}

// isAlertType reports Alert or report.Alert, or a pointer, slice, array, map or
// channel of one.
func isAlertType(e ast.Expr) bool {
	switch t := e.(type) {
	case *ast.ParenExpr:
		return isAlertType(t.X)
	case *ast.StarExpr:
		return isAlertType(t.X)
	case *ast.ArrayType:
		return isAlertType(t.Elt)
	case *ast.MapType:
		return isAlertType(t.Value)
	case *ast.ChanType:
		return isAlertType(t.Value)
	case *ast.Ident:
		return t.Name == "Alert"
	case *ast.SelectorExpr:
		return types.ExprString(t) == "report.Alert"
	}
	return false
}

// holdsAlert reports an expression that is, or holds, an Alert literal or a
// slice, array or map literal of alerts.
func holdsAlert(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if lit, ok := n.(*ast.CompositeLit); ok && alertLiteral(lit) {
			found = true
		}
		return !found
	})
	return found
}

// returnedByDecl are the expressions decl's own return statements hand over as
// they stand; a function literal's returns are not the declaration's.
func returnedByDecl(decl ast.Decl) map[ast.Expr]bool {
	returned := map[ast.Expr]bool{}
	ast.Inspect(decl, func(n ast.Node) bool {
		if ret, ok := n.(*ast.ReturnStmt); ok {
			for _, result := range ret.Results {
				returned[result] = true
			}
		}
		_, literal := n.(*ast.FuncLit)
		return !literal
	})
	return returned
}

// positionalAlert reports an Alert literal, or a slice, array or map of them
// holding one, that lists fields by position.
func positionalAlert(lit *ast.CompositeLit) bool {
	isAlert := func(e ast.Expr) bool {
		if e == nil {
			return false
		}
		s := strings.TrimPrefix(types.ExprString(e), "*")
		return s == "Alert" || s == "report.Alert"
	}
	unkeyed := func(e ast.Expr) bool {
		lit, ok := e.(*ast.CompositeLit)
		if !ok || len(lit.Elts) == 0 {
			return false
		}
		_, keyed := lit.Elts[0].(*ast.KeyValueExpr)
		return !keyed
	}
	var elem ast.Expr
	switch typ := lit.Type.(type) {
	case *ast.ArrayType:
		elem = typ.Elt
	case *ast.MapType:
		elem = typ.Value
	default:
		return isAlert(typ) && unkeyed(lit)
	}
	return isAlert(elem) && slices.ContainsFunc(lit.Elts, func(e ast.Expr) bool {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			e = kv.Value
		}
		return unkeyed(e)
	})
}

// classCellFor is the index cell Alert.Class gives a kind (alerts-and-dashboard.md,
// "Paging invariant"), asked for a data job and for each trading unit, near a
// session and not. ok is false for the unread kind and for any other pattern.
func classCellFor(kind report.Kind) (cell string, ok bool) {
	class := func(unit string, near bool) report.Class {
		return report.Alert{Kind: kind, Key: report.UnitFailedKey(unit, "i")}.Class(near)
	}
	const other = "ti-data.service"
	quiet := map[report.Class]bool{class(other, false): true, class(other, true): true}
	near := map[report.Class]bool{}
	for _, unit := range probedUnits {
		quiet[class(unit, false)] = true
		near[class(unit, true)] = true
	}
	if kind == "" || len(quiet) != 1 || len(near) != 1 {
		return "", false
	}
	switch {
	case quiet[report.CapitalSafety] && near[report.CapitalSafety]:
		return "Class: capital-safety", true
	case quiet[report.Operational] && near[report.Operational]:
		return "Class: operational", true
	case quiet[report.Operational] && near[report.CapitalSafety]:
		return conditionalClassCell, true
	}
	return "", false
}

var codeSpan = regexp.MustCompile("`[^`]*`")

// classIndexProblems is classIndexOf's problems, and one for every row whose
// class differs from the code's for any title it names, or that names a title
// the audit cannot map to a kind; and one for every title the program writes
// that does not have exactly one row.
func classIndexProblems(manual string, kinds map[string]map[report.Kind]bool) []string {
	index, problems := classIndexOf(manual)
	patterns := map[string]*regexp.Regexp{}
	for format := range kinds {
		patterns[format] = titlePattern(format)
	}
	for format, pattern := range patterns {
		rows := 0
		for _, row := range index.rows {
			if slices.Contains(codeSpan.FindAllString(firstCell(row), -1), pattern.FindString(firstCell(row))) {
				rows++
			}
		}
		if rows != 1 {
			problems = append(problems, fmt.Sprintf("alert title %q has %d class-index rows; want exactly one", format, rows))
		}
	}
	for _, row := range index.rows {
		c := cells(row)
		if len(c) != 2 || !alertRowHasClass(row) {
			continue // classIndexOf reports it
		}
		stated := c[1]
		if stated != conditionalClassCell {
			stated = pagingClassStated.FindString(stated)
		}
		titles := codeSpan.FindAllString(c[0], -1)
		if len(titles) == 0 {
			problems = append(problems, "alert row naming no title: "+row)
		}
		for _, title := range titles {
			mapped := false
			for format, pattern := range patterns {
				if pattern.FindString(title) != title {
					continue
				}
				mapped = true
				for kind := range kinds[format] {
					want, ok := classCellFor(kind)
					if !ok {
						problems = append(problems, fmt.Sprintf("alert %s: the audit cannot tell the class of kind %q", title, kind))
					} else if stated != want {
						problems = append(problems, fmt.Sprintf("alert %s (kind %q) says %q; the code says %q", title, kind, stated, want))
					}
				}
			}
			if !mapped {
				problems = append(problems, "alert "+title+" matches no title the program writes")
			}
		}
	}
	return problems
}

var pagingClassStated = regexp.MustCompile(`^Class: (?:capital-safety|operational)`)

func TestATitleWhoseKindCannotBeReadIsNotPassed(t *testing.T) {
	const head = `package main

import "github.com/richard-whittemore/TrendInvesting/internal/report"

`
	for name, body := range map[string]string{
		"var declaration": `func f(x bool) report.Alert {
	var kind report.Kind
	if x {
		kind = report.KindRefusal
	}
	return report.Alert{Kind: kind, Title: "t"}
}`,
		"parameter": `func f(kind report.Kind) report.Alert {
	if kind == "" {
		kind = report.KindRefusal
	}
	return report.Alert{Kind: kind, Title: "t"}
}`,
		"tuple": `func f() report.Alert {
	kind, err := g()
	if err != nil {
		kind = report.KindRefusal
	}
	return report.Alert{Kind: kind, Title: "t"}
}`,
		"range": `func f(all []report.Kind) {
	for _, kind := range all {
		kind = report.KindRefusal
		_ = report.Alert{Kind: kind, Title: "t"}
	}
}`,
		"call then retitled": `func f(c bool) {
	a := report.Alert{Kind: report.KindRefusal}
	if c {
		a = other()
	}
	a.Title = "t"
}`,
		"kind set by tuple": `func f() {
	a := report.Alert{Kind: report.KindRefusal, Title: "t"}
	a.Kind, _ = g()
}`,
		"positional": `func f() report.Alert { return report.Alert{"k", report.KindRefusal, "t"} }`,
		"title by tuple": `func f() {
	a := report.Alert{Kind: report.KindRefusal}
	a.Title, _ = g()
}`,
		"address of another name": `func f() report.Alert {
	k := report.KindRefusal
	set(&k)
	return report.Alert{Kind: k, Title: "t"}
}`,
		"parenthesised address": `func f() report.Alert {
	k := report.KindRefusal
	set(&(k))
	return report.Alert{Kind: k, Title: "t"}
}`,
		"pointer literal": `func f() {
	a := &report.Alert{Kind: report.KindRefusal, Title: "t"}
	mutate(a)
}`,
		"pointer literal passed on": `func f() {
	a := &report.Alert{Kind: report.KindRefusal, Title: "t"}
	b := a
	g(b)
}`,
		"elided pointer literal": `func f() {
	all := []*report.Alert{{Kind: report.KindRefusal, Title: "t"}}
	mutate(all[0])
}`,
		"named pointer slice type": `type ptrs []*report.Alert

func f() {
	all := ptrs{{Kind: report.KindRefusal, Title: "t"}}
	mutate(all[0])
}`,
		"nested pointer slices": `func f() {
	all := [][]*report.Alert{{{Kind: report.KindRefusal, Title: "t"}}}
	mutate(all[0][0])
}`,
		"address of an indexed literal": `func f() {
	mutate(&[]report.Alert{{Kind: report.KindRefusal, Title: "t"}}[0])
}`,
		"address of an element": `func f() {
	all := []report.Alert{{Kind: report.KindRefusal, Title: "t"}}
	mutate(&all[0])
}`,
		"pointer from a function literal": `func f() {
	a := func() *report.Alert {
		return &report.Alert{Kind: report.KindRefusal, Title: "t"}
	}()
	mutate(a)
}`,
		"address of a copy": `func f() {
	a := report.Alert{Kind: report.KindRefusal, Title: "t"}
	b := a
	mutate(&b)
}`,
		"address of a range value": `func f() {
	for _, a := range []report.Alert{{Kind: report.KindRefusal, Title: "t"}} {
		mutate(&a)
	}
}`,
		"address of a package variable": `var tmpl = report.Alert{Kind: report.KindRefusal, Title: "t"}

func f() {
	mutate(&tmpl)
}`,
		"address in a package slice": `var all = []report.Alert{{Kind: report.KindRefusal, Title: "t"}}

func f() {
	mutate(&all[0])
}`,
		"address of a built alert": `func f() {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	a := report.HistoryUnavailableAlert()
	mutate(&a)
}`,
		"pointers to an alias": `type A = report.Alert

func f() {
	all := []*A{{Kind: report.KindRefusal, Title: "t"}}
	mutate(all[0])
}`,
		"pointers to a defined type": `type A report.Alert

func f() {
	all := []*A{{Kind: report.KindRefusal, Title: "t"}}
	mutate(all[0])
}`,
		"address of the alert": `func f() {
	a := report.Alert{Kind: report.KindRefusal, Title: "t"}
	mutate(&a)
}`,
		"pointer write": `func f(p *report.Alert) {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	*p = other()
}`,
		"receiver": `func (kind myKind) alert() report.Alert {
	if kind == "" {
		kind = report.KindRefusal
	}
	return report.Alert{Kind: kind, Title: "t"}
}`,
		"parameter retitled as the state": `func f(a report.Alert) {
	_ = "t"
	a.Title = "%s: state at reporter start: %s"
}`,
		"parenthesised Kind write": `func f(p *report.Alert) {
	a := report.Alert{Kind: report.KindRefusal, Title: "t"}
	(a.Kind) = report.KindGatewayLoggedOut
}`,
		"parenthesised Title write": `func f(p *report.Alert) {
	a := report.Alert{Kind: report.KindRefusal, Title: "t"}
	(a.Title) = "u"
}`,
		"parenthesised pointer write": `func f(p *report.Alert) {
	a := report.Alert{Kind: report.KindRefusal, Title: "t"}
	(*p) = other()
}`,
		"range into Kind": `func f(p *report.Alert) {
	a := report.Alert{Kind: report.KindRefusal, Title: "t"}
	for _, a.Kind = range kinds {
	}
}`,
		"range into Title": `func f(p *report.Alert) {
	a := report.Alert{Kind: report.KindRefusal, Title: "t"}
	for _, a.Title = range titles {
	}
}`,
		"parenthesised name write": `func f() report.Alert {
	k := report.KindRefusal
	(k) = other()
	return report.Alert{Kind: k, Title: "t"}
}`,
		"unreadable title": `func f() report.Alert { return report.Alert{Kind: report.KindRefusal, Title: g()} }`,
		"address of a method's first result": `type sales struct{}

func (sales) refused(e int) (report.Alert, bool) { return report.Alert{}, false }

func f(s sales) {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	a, ok := s.refused(1)
	_ = ok
	mutate(&a)
}`,
		"address of a method's alert": `type snapshots struct{}

func (u *snapshots) alert(e int) report.Alert { return report.Alert{} }

func f(u *snapshots) {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	a := u.alert(1)
	mutate(&a)
}`,
		"address in a slice a function builds": `func f() {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	all := report.Fresh(nil, nil)
	mutate(&all[0])
}`,
		"address of a struct's alert field": `type box struct{ a report.Alert }

func f() {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	var b box
	mutate(&b.a)
}`,
		"address of a struct holding an alert": `type box struct{ a []report.Alert }

func f() {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	b := box{}
	mutate(&b)
}`,
		"returned address of a package variable from a call": `var tmpl = report.HistoryUnavailableAlert()

func f() *report.Alert {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	return &tmpl
}`,
		"returned address of a local a closure reassigns": `func f() (*report.Alert, func()) {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	a := report.HistoryUnavailableAlert()
	return &a, func() { a = report.HistoryUnavailableAlert() }
}`,
		"returned address taken twice": `func f() (*report.Alert, *report.Alert) {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	a := report.HistoryUnavailableAlert()
	return &a, &a
}`,
		"returned address of a field": `type server struct{ pending report.Alert }

func (s *server) set() { s.pending = report.Alert{Kind: report.KindRefusal, Title: "t"} }

func (s *server) lend() *report.Alert { return &s.pending }`,
		"returned address of a struct's alert field": `type box struct{ a report.Alert }

func f(b box) *report.Alert {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	return &b.a
}`,
		"returned address of a type parameter": `func addr[T any](v T) *T { return &v }

func f() {
	a := addr(report.Alert{Kind: report.KindRefusal, Title: "t"})
	mutate(a)
}`,
		"address of a type parameter": `func g[T any](v T) { mutate(&v) }

func f() { g(report.Alert{Kind: report.KindRefusal, Title: "t"}) }`,
		"pointer method on a struct holding an alert": `type box struct{ a report.Alert }

func (b *box) lend() {}

func f() {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	var b box
	b.lend()
}`,
		"pointer method value on a struct holding an alert": `type box struct{ a report.Alert }

func (b *box) set() {}

func f() {
	_ = report.Alert{Kind: report.KindRefusal, Title: "t"}
	var b box
	g := b.set
	g()
}`,
		"address of a field another method sets": `type server struct{ pending report.Alert }

func (s *server) set() { s.pending = report.Alert{Kind: report.KindRefusal, Title: "t"} }

func (s *server) lend() { mutate(&s.pending) }`,
	} {
		out := map[string]map[report.Kind]bool{}
		events := parseDir(t, filepath.Join(repoRoot(t), "internal", "report"))
		problems := addTitleKinds(out, parseSource(t, head+body), events.consts())
		if len(problems) == 0 && !out["t"][""] && !out["%s: state at reporter start: %s"][""] {
			t.Errorf("%s: passed with kinds %v", name, out["t"])
		}
	}
}

func TestARewrittenTitleEntryDoesNotSpreadToAnotherFormat(t *testing.T) {
	src := parseSource(t, `package report

func pick(x bool) string {
	if x {
		return "%s: state at reporter start: %s"
	}
	return "other"
}

func f(a Alert) { a.Title = pick(true) }
`)
	out := map[string]map[report.Kind]bool{}
	addTitleKinds(out, src, src.consts())
	if !out["other"][""] {
		t.Errorf("the other title took kinds %v; want the unread kind", out["other"])
	}
}

func TestARewrittenTitleEntryThatTheCodeContradictsFails(t *testing.T) {
	src := parseSource(t, `package report

func StateAtStartAlert() Alert { return Alert{Kind: "something-else"} }
`)
	if got := rewrittenTitleProblems(src, src.consts()); len(got) == 0 {
		t.Error("entries whose builders are gone or carry another kind passed")
	}
}

func TestACodeTitleWithNoIndexRowFails(t *testing.T) {
	kinds := map[string]map[report.Kind]bool{"%s: unlisted": {report.KindRefusal: true}}
	if got := classIndexProblems("## Alert class index\n", kinds); len(got) == 0 {
		t.Error("a title with no index row passed")
	}
}

func TestAHiddenClassIndexRowFails(t *testing.T) {
	const row = "| `<account>: order refused (<reason>)` | Class: capital-safety |"
	kinds := map[string]map[report.Kind]bool{"%s: order refused (%s)": {report.KindRefusal: true}}
	for _, manual := range []string{
		"## Alert class index\n\n<!--\n" + row + "\n-->\n",
		"<!--\n## Alert class index\n\n" + row + "\n-->\n",
		"## Alert class index\n\n```\n" + row + "\n```\n",
		"```\n## Alert class index\n\n" + row + "\n```\n",
		"## Alert class index\n\n<details>\n" + row + "\n",
		"## Alert class index\n\n    " + row + "\n",
		"A stray ` tick.\n\n<!-- ` hidden\n## Alert class index\n\n" + row + "\n-->\n",
		"~~~~~~\n## Alert class index\n\n" + row + "\n",
		"````\n```\n## Alert class index\n\n" + row + "\n",
		"<details>\n\n## Alert class index\n\n" + row + "\n",
		"### Alert class index\n\n" + row + "\n\n## Alert class index\n\n" + strings.Replace(row, "capital-safety", "operational", 1) + "\n",
		"Read on: <details>\n\n## Alert class index\n\n" + row + "\n",
		"Text <div hidden>\n\n## Alert class index\n\n" + row + "\n",
		"**Note** <details><summary>x</summary>\n\n## Alert class index\n\n" + row + "\n",
		"# Title <details>\n\n## Alert class index\n\n" + row + "\n",
		"| a | <details> |\n\n## Alert class index\n\n" + row + "\n",
		"See `<details>`.\n\n## Alert class index\n\n" + row + "\n",
		"## Alert class index\n\n" + row + "\n\n## Alert class index\n",
		"Text\r```\n## Alert class index\n\n" + row + "\n",
		"Text\r~~~~\n\n## Alert class index\n\n" + row + "\n",
		"## Alert class index\n\n" + row + "\nText\r```\n",
	} {
		if got := classIndexProblems(manual, kinds); len(got) == 0 {
			t.Errorf("passed: %q", manual)
		}
	}
}

func TestAClassRuleTheProbeDoesNotCoverFails(t *testing.T) {
	for _, body := range []string{
		`if a.Severity == 1 { return "x" }; return "y"`,
		`if strings.HasPrefix(a.Key, "unit-failed:ti-new") { return "x" }; return "y"`,
		`if isTrading(a.Key) { return "x" }; return "y"`,
		`if strings.HasPrefix(a.Key, newUnit) { return "x" }; return "y"`,
		`if a.Key == reporterKey { return "x" }; return "y"`,
		`for _, p := range units { if strings.HasPrefix(a.Key, p) { return "x" } }; return "y"`,
		`if strings.HasPrefix(a.Key, "unit-failed:ti-g") { return "x" }; return "y"`,
	} {
		src := parseSource(t, "package report\n\nfunc (a Alert) Class(near bool) Class { "+body+" }\n")
		if got := classRuleProblems(src); len(got) == 0 {
			t.Errorf("passed: %s", body)
		}
	}
	if got := classRuleProblems(parseDir(t, filepath.Join(repoRoot(t), "internal", "report"))); len(got) != 0 {
		t.Errorf("the program's own rule: %q", got)
	}
}

func TestARewrittenSourceTheCodeDoesNotBearOutFails(t *testing.T) {
	const head = `package main

`
	const got = "a, _, _ := report.StateAtStartAlert(e, al)\n"
	const give = "\n_, _ = report.WithFailedUnits(a, false, nil)"
	caller := func(body string) string { return "func caller() {\n" + body + "\n}" }
	present := func(body string) string {
		return "func (g gatewayTarget) present(a report.Alert) report.Alert {\n" + body + "\n}"
	}
	understood := caller(got+"a, _ = report.WithFailedUnits(a, false, nil)\n_ = a.Key\n_ = target.present(a)") + "\n" +
		present("a.Key = \"k\"\na.Title = \"t\"\na.Body += \"b\"\nreturn a")
	if problems := rewrittenSourceProblems(parseSource(t, head+understood)); len(problems) != 0 {
		t.Errorf("the understood forms: %q", problems)
	}
	for name, c := range map[string]struct{ body, function string }{
		"package variable":         {"var a = report.Alert{}\n" + caller("if x {\na, _, _ := report.StateAtStartAlert(e, al)\n_ = a\n}"+give), "caller"},
		"package variable rebound": {"var a report.Alert\nfunc swap() { a = other() }\n" + caller("a, _, _ = report.StateAtStartAlert(e, al)\nswap()"+give), "caller"},
		"inner block binding":      {caller("if x {\n" + got + "_ = a\n}" + give), "caller"},
		"bound after the call":     {caller(give + "\n" + got), "caller"},
		"bound twice":              {caller(got + "if x {\n" + got + "_ = a\n}" + give), "caller"},
		"another source":           {caller("a := somethingElse()" + give), "caller"},
		"kind field write":         {caller(got + "a.Kind = report.KindRefusal" + give), "caller"},
		"title field write":        {caller(got + "a.Title = \"t\"" + give), "caller"},
		"package name shadowed":    {"var a report.Alert\n" + caller(got+give), "caller"},
		"one call before binding":  {caller(give + "\n" + got + give), "caller"},
		"parenthesised write":      {caller(got + "(a).Kind = report.KindRefusal" + give), "caller"},
		"reassigned":               {caller(got + "a = other()" + give), "caller"},
		"second of a tuple":        {caller(got + "_, a = other()" + give), "caller"},
		"var declaration":          {caller("var a = other()\nif x {\na, _, _ = report.StateAtStartAlert(e, al)\n}" + give), "caller"},
		"parameter":                {"func caller(a report.Alert) {\nif x {\na, _, _ = report.StateAtStartAlert(e, al)\n}" + give + "\n}", "caller"},
		"range":                    {caller(got + "for _, a = range all {\n}" + give), "caller"},
		"address taken":            {caller(got + "fill(&(a))" + give), "caller"},
		"method call":              {caller(got + "a.retitle()" + give), "caller"},
		"not a variable":           {caller(got + "_, _ = report.WithFailedUnits(other(), false, nil)"), "caller"},
		"function value":           {caller("w := report.WithFailedUnits\nw(other(), false, nil)"), "caller"},
		"parenthesised call":       {caller("(report.WithFailedUnits)(other(), false, nil)"), "caller"},
		"present of a call":        {caller("_ = target.present(other())"), "caller"},
		"present as a value":       {caller("w := target.present\n_ = w"), "caller"},
		"present returns":          {present("return other()"), "present"},
		"present reassigns":        {present("a = other()\nreturn a"), "present"},
		"present redeclares":       {present("{\na := other()\nreturn a\n}"), "present"},
		"present sets Kind":        {present("a.Kind = report.KindRefusal\nreturn a"), "present"},
		"present lends":            {present("fill(&a)\nreturn a"), "present"},
		"present other name": {
			"func (g gatewayTarget) present(b report.Alert) report.Alert {\na := other()\nreturn a\n}", "present"},
		"present bare return": {
			"func (g gatewayTarget) present(a report.Alert) (out report.Alert) {\nreturn\n}", "present"},
	} {
		problems := rewrittenSourceProblems(parseSource(t, head+c.body))
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, c.function+":") }) {
			t.Errorf("%s: problems %q; want one naming %s", name, problems, c.function)
		}
	}
}

func TestARewrittenTitleBuilderThatReturnsByNameFails(t *testing.T) {
	src := parseSource(t, `package report

func StateAtStartAlert() (a Alert, ok bool) {
	if x {
		return Alert{Kind: KindStateAtStart}, true
	}
	a = Alert{Kind: KindRefusal}
	return
}

const KindStateAtStart = "state-at-start"
`)
	problems := rewrittenTitleProblems(src, src.consts())
	for _, want := range []string{"StateAtStartAlert has named results", "StateAtStartAlert has a bare return"} {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Errorf("problems %q; want one saying %q", problems, want)
		}
	}
}

func TestADotImportOfTheReportPackageFails(t *testing.T) {
	src := parseSource(t, `package main

import . "github.com/richard-whittemore/TrendInvesting/internal/report"
`)
	problems := rewrittenSourceProblems(src)
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "dot import") }) {
		t.Errorf("problems %q; want one naming the dot import", problems)
	}
}

func TestARenamedImportOfTheReportPackageFails(t *testing.T) {
	src := parseSource(t, `package main

import r "github.com/richard-whittemore/TrendInvesting/internal/report"
`)
	problems := rewrittenSourceProblems(src)
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "renamed import") }) {
		t.Errorf("problems %q; want one naming the renamed import", problems)
	}
}

func TestADisplayMathLineBeforeOrInsideTheClassIndexFails(t *testing.T) {
	const row = "| `<account>: order refused (<reason>)` | Class: capital-safety |"
	for _, manual := range []string{
		"$$\n## Alert class index\n\n" + row + "\n",
		"  $$  \n\n## Alert class index\n\n" + row + "\n",
		"## Alert class index\n\n$$\n" + row + "\n",
	} {
		_, problems := classIndexOf(manual)
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "display-math") }) {
			t.Errorf("%q: problems %q; want one naming the display-math line", manual, problems)
		}
	}
	if _, problems := classIndexOf("## Alert class index\n\n" + row + "\n\n## Next\n\n$$\n"); len(problems) != 0 {
		t.Errorf("a display-math line after the index: %q", problems)
	}
}

func TestAnAngleBracketBeforeTheClassIndexSaysHowToWritePlaceholders(t *testing.T) {
	_, problems := classIndexOf("Read `<account>`.\n\n## Alert class index\n")
	const want = "placeholders before the index must avoid angle brackets; write them in capitals, as in gateway-INSTANCE.env"
	if len(problems) != 1 || !strings.Contains(problems[0], want) {
		t.Errorf("problems %q; want one saying %q", problems, want)
	}
}

func TestAFenceBeforeTheClassIndexGetsNoPlaceholderHint(t *testing.T) {
	_, problems := classIndexOf("```\n```\n## Alert class index\n")
	if len(problems) != 2 {
		t.Fatalf("problems %q; want one for each fence line", problems)
	}
	for _, p := range problems {
		if !strings.Contains(p, "holds a code fence: ```") || strings.Contains(p, "angle brackets") {
			t.Errorf("problem %q; want the fence named without the placeholder hint", p)
		}
	}
}

func TestAProgramPackageThatDoesNotTypeCheckFails(t *testing.T) {
	broken := parseSource(t, "package report\n\nvar n int = \"not a number\"\n")
	if got := typeErrorProblems(broken); len(got) == 0 {
		t.Error("a package with a type error passed")
	}
	clean := parseSource(t, "package report\n\nvar n = 1\n")
	if got := typeErrorProblems(clean); len(got) != 0 {
		t.Errorf("a package that type-checks: %q", got)
	}
}
