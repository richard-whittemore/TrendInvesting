package manualaudit

import (
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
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
	return classIndexProblems(manual, alertKinds(t, root))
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

// rewrittenTitleKinds are the titles written onto an alert another function
// built, whose kind the source beside the title does not show.
var rewrittenTitleKinds = map[string]report.Kind{
	"%s: state at reporter start: %s":                                report.KindStateAtStart,
	"%s: IB Gateway is logged in but IBKR's servers are unreachable": report.KindGatewayLoggedOut,
}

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
			// locals are the values the declaration assigns to each name.
			locals := map[string][]ast.Expr{}
			ast.Inspect(decl, func(n ast.Node) bool {
				if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == len(a.Rhs) {
					for i, lhs := range a.Lhs {
						switch l := lhs.(type) {
						case *ast.Ident:
							locals[l.Name] = append(locals[l.Name], a.Rhs[i])
						case *ast.SelectorExpr:
							if l.Sel.Name == "Kind" {
								problems = append(problems, fmt.Sprintf("%s: an alert Kind set after its literal, which this audit cannot follow", src.fset.Position(a.Pos())))
							}
						}
					}
				}
				return true
			})
			kindsOf := func(e ast.Expr) []report.Kind {
				if e == nil {
					return []report.Kind{""}
				}
				if v, ok := resolve(e, consts, 0); ok {
					return []report.Kind{report.Kind(v)}
				}
				id, ok := e.(*ast.Ident)
				if !ok || len(locals[id.Name]) == 0 {
					return []report.Kind{""}
				}
				var kinds []report.Kind
				for _, value := range locals[id.Name] {
					v, _ := resolve(value, consts, 0)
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
			add := func(title ast.Expr, kinds []report.Kind) {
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
					return // TestEveryAlertTitleIsExplainedInExactlyOneRow reports it
				}
				for _, format := range titles {
					if named, ok := titleNames[format]; ok {
						format = named
					}
					if len(kinds) == 0 {
						kinds = []report.Kind{rewrittenTitleKinds[format]}
					}
					if out[format] == nil {
						out[format] = map[report.Kind]bool{}
					}
					for _, k := range kinds {
						out[format][k] = true
					}
				}
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CompositeLit:
					if title := field(n, "Title"); title != nil {
						add(title, kindsOf(field(n, "Kind")))
					}
				case *ast.AssignStmt:
					for i, lhs := range n.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "Title" || len(n.Lhs) != len(n.Rhs) {
							continue
						}
						var kinds []report.Kind
						if v, ok := sel.X.(*ast.Ident); ok {
							for _, value := range locals[v.Name] {
								if kind := field(value, "Kind"); kind != nil {
									kinds = append(kinds, kindsOf(kind)...)
								}
							}
						}
						add(n.Rhs[i], kinds)
					}
				}
				return true
			})
		}
	}
	return problems
}

// classCellFor is the index cell Alert.Class gives a kind (alerts-and-dashboard.md,
// "Paging invariant"), asked for a data job and for each trading unit, near a
// session and not. ok is false for the unread kind and for any other pattern.
func classCellFor(kind report.Kind) (cell string, ok bool) {
	class := func(unit string, near bool) report.Class {
		return report.Alert{Kind: kind, Key: report.UnitFailedKey(unit, "i")}.Class(near)
	}
	trading := []string{"ti-engine@x.service", "ti-adapter@x.service", "ti-adapter-boost.service", "ti-gateway.service", "ti-gateway@x.service"}
	const other = "ti-data.service"
	quiet := map[report.Class]bool{class(other, false): true, class(other, true): true}
	near := map[report.Class]bool{}
	for _, unit := range trading {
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
// the audit cannot map to a kind.
func classIndexProblems(manual string, kinds map[string]map[report.Kind]bool) []string {
	index, problems := classIndexOf(manual)
	patterns := map[string]*regexp.Regexp{}
	for format := range kinds {
		patterns[format] = titlePattern(format)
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
