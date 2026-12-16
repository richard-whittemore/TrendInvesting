package manualaudit

import (
	"errors"
	"fmt"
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

// bareCount is a count written as digits or, up to ten, as a word.
func bareCount(n int) string {
	if n >= 0 && n < len(numberWords) {
		return "(?:" + strconv.Itoa(n) + "|" + numberWords[n] + ")"
	}
	return strconv.Itoa(n)
}

// countForms is bareCount with a left boundary, so that "13" or "twenty-three"
// is not read as the count 3.
func countForms(n int) string {
	return `(?:^|[^0-9A-Za-z-])` + bareCount(n)
}

var ordinalWords = []string{"zeroth", "first", "second", "third", "fourth", "fifth", "sixth", "seventh", "eighth", "ninth", "tenth"}

// durationForm matches a whole-unit duration the way the manual writes it:
// "two hours", "10 minutes", or the hyphenated "10-minute".
func durationForm(t *testing.T, d time.Duration) string {
	t.Helper()
	switch {
	case d%time.Hour == 0:
		return countForms(int(d/time.Hour)) + `[ -]hours?\b`
	case d%time.Minute == 0:
		return countForms(int(d/time.Minute)) + `[ -]minutes?\b`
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

// requireEvery finds every place the section writes the shape, with {N} for
// the number slot, and fails unless there is at least one and every one of them
// carries a value matching want (a regexp for the whole slot). A wrong copy
// beside a right one therefore still fails.
func requireEvery(t *testing.T, section, sectionName, shape, want, what string) {
	t.Helper()
	re := regexp.MustCompile(`(?i)` + strings.Replace(shape, "{N}", `([A-Za-z0-9]+(?:-[A-Za-z]+)*?)`, 1))
	matches := re.FindAllStringSubmatch(section, -1)
	if len(matches) == 0 {
		t.Errorf("manual section %q never states %s (looked for %q)", sectionName, what, shape)
		return
	}
	ok := regexp.MustCompile(`(?i)^` + want + `$`)
	for _, m := range matches {
		if !ok.MatchString(m[1]) {
			t.Errorf("manual section %q states %s as %q in %q; the code says /%s/", sectionName, what, m[1], m[0], want)
		}
	}
}

// wholeUnits is d in whole units, failing the test unless d is an exact
// multiple of the unit, so a constant of 150 s is never read as two minutes.
func wholeUnits(t *testing.T, d, unit time.Duration) int {
	t.Helper()
	n, err := exactUnits(d, unit)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func exactUnits(d, unit time.Duration) (int, error) {
	if unit <= 0 || d%unit != 0 {
		return 0, fmt.Errorf("duration %v is not a whole number of %v", d, unit)
	}
	return int(d / unit), nil
}

// bare returns the value part of a countForms pattern, for an exact slot match.
func bare(n int) string { return bareCount(n) }

// goConst reads a constant's value from a Go source file that cannot be
// imported (package main, or unexported); it fails the test when the constant
// cannot be read (see parseConst).
func goConst(t *testing.T, file, name string) (int64, time.Duration) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), file))
	if err != nil {
		t.Fatal(err)
	}
	n, unit, err := parseConst(string(raw), name)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return n, unit
}

// parseConst reads one constant from Go source text: an integer literal, or an
// integer times a time unit (time.Second, time.Minute or time.Hour). The unit
// is 1 for a plain integer. It errors when the constant is absent, has no value
// of its own, or has any other shape.
func parseConst(src, name string) (int64, time.Duration, error) {
	f, err := parser.ParseFile(token.NewFileSet(), "src.go", src, 0)
	if err != nil {
		return 0, 0, err
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, id := range vs.Names {
				if id.Name != name {
					continue
				}
				if i >= len(vs.Values) {
					return 0, 0, fmt.Errorf("constant %s has no value of its own; expected an integer or integer * time unit", name)
				}
				n, unit, err := constShape(vs.Values[i])
				if err != nil {
					return 0, 0, fmt.Errorf("constant %s: %w", name, err)
				}
				return n, unit, nil
			}
		}
	}
	return 0, 0, fmt.Errorf("constant %s not found", name)
}

var timeUnits = map[string]time.Duration{"Second": time.Second, "Minute": time.Minute, "Hour": time.Hour}

func constShape(e ast.Expr) (int64, time.Duration, error) {
	shape := errors.New("not an integer or integer * time unit")
	switch v := e.(type) {
	case *ast.BasicLit:
		n, err := strconv.ParseInt(v.Value, 0, 64)
		if err != nil || v.Kind != token.INT {
			return 0, 0, shape
		}
		return n, 1, nil
	case *ast.SelectorExpr:
		// A bare unit, such as time.Hour, is one of that unit.
		pkg, ok := v.X.(*ast.Ident)
		unit, known := timeUnits[v.Sel.Name]
		if !ok || pkg.Name != "time" || !known {
			return 0, 0, shape
		}
		return 1, unit, nil
	case *ast.BinaryExpr:
		lit, ok := v.X.(*ast.BasicLit)
		sel, ok2 := v.Y.(*ast.SelectorExpr)
		if v.Op != token.MUL || !ok || !ok2 || lit.Kind != token.INT {
			return 0, 0, shape
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "time" {
			return 0, 0, shape
		}
		n, err := strconv.ParseInt(lit.Value, 0, 64)
		if err != nil {
			return 0, 0, shape
		}
		unit, known := timeUnits[sel.Sel.Name]
		if !known {
			return 0, 0, fmt.Errorf("unknown time unit %q (want Second, Minute or Hour)", sel.Sel.Name)
		}
		return n, unit, nil
	}
	return 0, 0, shape
}

func TestParseConst(t *testing.T) {
	const src = `package p
import "time"
const plain = 7
const wait = 3 * time.Minute
const hourly = time.Hour
const odd = time.Now
const (
	a = 1
	b
	c, d = 2, 4 * time.Hour
)
const strange = 2 * time.Millisecond
const foreign = 2 * clock.Minute
const text = "x"
`
	for _, tc := range []struct {
		name string
		n    int64
		unit time.Duration
		err  string
	}{
		{"plain", 7, 1, ""},
		{"wait", 3, time.Minute, ""},
		{"hourly", 1, time.Hour, ""},
		{"odd", 0, 0, "not an integer or integer * time unit"},
		{"d", 4, time.Hour, ""},
		{"missing", 0, 0, "not found"},
		{"b", 0, 0, "no value of its own"},
		{"strange", 0, 0, "unknown time unit"},
		{"foreign", 0, 0, "not an integer or integer * time unit"},
		{"text", 0, 0, "not an integer or integer * time unit"},
	} {
		n, unit, err := parseConst(src, tc.name)
		switch {
		case tc.err == "" && (err != nil || n != tc.n || unit != tc.unit):
			t.Errorf("%s = %d,%v,%v; want %d,%v", tc.name, n, unit, err, tc.n, tc.unit)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("%s: error %v; want one containing %q", tc.name, err, tc.err)
		}
	}
}

func TestCountFormsHasALeftBoundary(t *testing.T) {
	re := regexp.MustCompile(countForms(3) + ` counted refusals`)
	for text, want := range map[string]bool{
		"the three counted refusals": true, "then 3 counted refusals": true, "3 counted refusals": true,
		"13 counted refusals": false, "twenty-three counted refusals": false, "23 counted refusals": false,
	} {
		if re.MatchString(text) != want {
			t.Errorf("%q matched = %v, want %v", text, !want, want)
		}
	}
	two := regexp.MustCompile(durationForm(t, 2*time.Minute) + ` ahead`)
	if two.MatchString("12 minutes ahead") || !two.MatchString("up to two minutes ahead") {
		t.Error("duration form lacks its left boundary")
	}
}

// ordinal is the word the manual uses for the nth thing, such as "fifth".
func ordinal(n int) string {
	if n >= 0 && n < len(ordinalWords) {
		return ordinalWords[n]
	}
	return strconv.Itoa(n) + "th"
}

func TestExactUnitsRefusesATruncatedDuration(t *testing.T) {
	if n, err := exactUnits(2*time.Minute, time.Minute); err != nil || n != 2 {
		t.Errorf("2m = %d,%v", n, err)
	}
	if n, err := exactUnits(120*time.Second, time.Minute); err != nil || n != 2 {
		t.Errorf("120s = %d,%v", n, err)
	}
	for _, d := range []time.Duration{150 * time.Second, 119 * time.Second, 2*time.Hour + time.Second} {
		unit := time.Minute
		if d > time.Hour {
			unit = time.Hour
		}
		if n, err := exactUnits(d, unit); err == nil {
			t.Errorf("%v read as %d %v", d, n, unit)
		}
	}
}
