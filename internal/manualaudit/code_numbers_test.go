package manualaudit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// numberWords spells the small counts the manual writes out.
var numberWords = []string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten"}

// countForms is a count written as digits or, up to ten, as a word.
func countForms(n int) string {
	if n >= 0 && n < len(numberWords) {
		return "(?:" + strconv.Itoa(n) + "|" + numberWords[n] + ")"
	}
	return strconv.Itoa(n)
}

// durationForm matches a whole-unit duration the way the manual writes it:
// "two hours", "10 minutes", or the hyphenated "10-minute".
func durationForm(t *testing.T, d time.Duration) string {
	t.Helper()
	switch {
	case d%time.Hour == 0:
		return countForms(int(d/time.Hour)) + `[ -]hours?`
	case d%time.Minute == 0:
		return countForms(int(d/time.Minute)) + `[ -]minutes?`
	}
	t.Fatalf("duration %v is not a whole number of minutes or hours", d)
	return ""
}

// manualSection returns the text of the "## heading" section of a manual
// chapter, with whitespace collapsed, up to the next "## " heading.
func manualSection(t *testing.T, chapterFile, heading string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", chapterFile))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut("\n"+string(raw), "\n## "+heading+"\n")
	if !ok {
		t.Fatalf("%s has no %q section", chapterFile, "## "+heading)
	}
	if body, _, found := strings.Cut(rest, "\n## "); found {
		rest = body
	}
	return strings.Join(strings.Fields(rest), " ")
}

// requireIn fails unless the section matches the pattern, naming the section
// and the code value the manual must state.
func requireIn(t *testing.T, section, sectionName, pattern, what string) {
	t.Helper()
	if !regexp.MustCompile(`(?i)` + pattern).MatchString(section) {
		t.Errorf("manual section %q does not state %s (looked for /%s/)", sectionName, what, pattern)
	}
}

// goConst reads a constant's value from a Go source file that cannot be
// imported (package main, or unexported): an integer literal, or an integer
// times a time unit. It fails when the constant is absent or not that shape.
func goConst(t *testing.T, file, name string) (n int64, unit time.Duration) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(repoRoot(t), file), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, id := range vs.Names {
				if id.Name != name || i >= len(vs.Values) {
					continue
				}
				if n, unit, ok := constShape(vs.Values[i]); ok {
					return n, unit
				}
				t.Fatalf("%s: constant %s is not an integer or integer * time unit", file, name)
			}
		}
	}
	t.Fatalf("%s: constant %s not found", file, name)
	return 0, 0
}

func constShape(e ast.Expr) (int64, time.Duration, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		n, err := strconv.ParseInt(v.Value, 0, 64)
		return n, 1, err == nil && v.Kind == token.INT
	case *ast.BinaryExpr:
		lit, ok := v.X.(*ast.BasicLit)
		sel, ok2 := v.Y.(*ast.SelectorExpr)
		if v.Op != token.MUL || !ok || !ok2 || lit.Kind != token.INT {
			return 0, 0, false
		}
		n, err := strconv.ParseInt(lit.Value, 0, 64)
		units := map[string]time.Duration{"Second": time.Second, "Minute": time.Minute, "Hour": time.Hour}
		unit, known := units[sel.Sel.Name]
		return n, unit, err == nil && known
	}
	return 0, 0, false
}

func TestGoConstReadsIntegersAndDurations(t *testing.T) {
	if n, u := goConst(t, "cmd/gateway-start/reset.go", "maxResetWaits"); n != 4 || u != 1 {
		t.Errorf("maxResetWaits = %d,%v", n, u)
	}
	if n, u := goConst(t, "cmd/gateway-start/reset.go", "resetClockSkew"); n*int64(u) != int64(2*time.Minute) {
		t.Errorf("resetClockSkew = %d,%v", n, u)
	}
}
