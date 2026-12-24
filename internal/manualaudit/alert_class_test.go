package manualaudit

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
// builder is the internal/report function whose literals give its kind, and
// sources are the only other ways the retitled variable may be bound.
type rewrittenTitle struct {
	kind    report.Kind
	builder string
	sources []string
}

// parameterSource is a variable bound by a signature, a range or a bare var.
const parameterSource = "unread"

var rewrittenTitleKinds = map[string]rewrittenTitle{
	"%s: state at reporter start: %s": {report.KindStateAtStart, "StateAtStartAlert", []string{parameterSource}},
	"%s: IB Gateway is logged in but IBKR's servers are unreachable": {report.KindGatewayLoggedOut, "GatewayLoggedOutAlert", []string{
		"report.GatewayLoggedOutAlert(host, *h.Since, now, said)",
		"report.GatewayResetWaitAlert(host, now, said)",
		"target.present(a)",
	}},
}

// keptTitles are the only titles the audit need not read: each is another
// alert's own title, prefixed, renamed or redacted, or the phone's copy.
var keptTitles = map[string]bool{
	"report.StateAtStartTitle + a.Title":                 true,
	`"State not saved. Acknowledge by hand. " + a.Title`: true,
	"strings.Replace(a.Title, gatewayName, g.name(), 1)": true,
	"field(a.Title)":          true,
	"report.WhatToDoAbout(a)": true,
}

// rewrittenTitleProblems holds each rewrittenTitleKinds entry to its builder:
// every Kind the builder writes is the entry's.
func rewrittenTitleProblems(src source, consts constants) (problems []string) {
	for format, entry := range rewrittenTitleKinds {
		found := 0
		for _, f := range src.files {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Name.Name != entry.builder {
					continue
				}
				ast.Inspect(fd, func(n ast.Node) bool {
					kv, ok := n.(*ast.KeyValueExpr)
					if !ok || types.ExprString(kv.Key) != "Kind" {
						return true
					}
					found++
					if v, ok := constString(kv.Value, consts, 0); !ok || report.Kind(v) != entry.kind {
						problems = append(problems, fmt.Sprintf("rewritten title %q says kind %q; %s writes %s", format, entry.kind, entry.builder, types.ExprString(kv.Value)))
					}
					return true
				})
			}
		}
		if found == 0 {
			problems = append(problems, fmt.Sprintf("rewritten title %q: no Kind found in %s; the entry is stale", format, entry.builder))
		}
	}
	return problems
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
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if s := types.ExprString(n); s != "a.Kind" && s != "a.Key" && s != "strings.HasPrefix" {
						problems = append(problems, "Alert.Class reads "+s+", which the audit does not probe")
					}
				case *ast.CallExpr:
					if s := types.ExprString(n.Fun); s != "strings.HasPrefix" {
						problems = append(problems, "Alert.Class calls "+s+", which the audit does not probe")
					}
				case *ast.BasicLit:
					v, _ := strconv.Unquote(n.Value)
					if !slices.ContainsFunc(probedUnits, func(unit string) bool { return strings.HasPrefix(report.UnitFailedKey(unit, "i"), v) }) || !strings.HasPrefix(v, "unit-failed:ti-") {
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
	for _, src := range []source{events, parseDir(t, filepath.Join(root, "cmd", "reporter"))} {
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
	for _, f := range src.files {
		for _, decl := range f.Decls {
			// locals are the values the declaration binds to each name; nil
			// is a value the audit cannot read.
			locals := map[string][]ast.Expr{}
			bind := func(name ast.Expr, value ast.Expr) {
				if id, ok := name.(*ast.Ident); ok {
					locals[id.Name] = append(locals[id.Name], value)
				}
			}
			cannot := func(n ast.Node, why string) {
				problems = append(problems, fmt.Sprintf("%s: %s, which this audit cannot follow", src.fset.Position(n.Pos()), why))
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					paired := len(n.Lhs) == len(n.Rhs)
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
					for i, name := range n.Names {
						if len(n.Values) == len(n.Names) {
							bind(name, n.Values[i])
						} else {
							bind(name, nil)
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
					bind(n.Key, nil)
					bind(n.Value, nil)
				case *ast.UnaryExpr:
					if n.Op == token.AND {
						if id, ok := n.X.(*ast.Ident); ok && id.Name == "kind" {
							bind(id, nil)
						}
					}
				case *ast.CompositeLit:
					if positionalAlert(n) {
						cannot(n, "an Alert listing its fields by position")
					}
				}
				return true
			})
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
						if allowed {
							own = append(slices.Clip(own), entry.kind)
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
		"unreadable title": `func f() report.Alert { return report.Alert{Kind: report.KindRefusal, Title: g()} }`,
	} {
		out := map[string]map[report.Kind]bool{}
		events := parseDir(t, filepath.Join(repoRoot(t), "internal", "report"))
		problems := addTitleKinds(out, parseSource(t, head+body), events.consts())
		if len(problems) == 0 && !out["t"][""] {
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
