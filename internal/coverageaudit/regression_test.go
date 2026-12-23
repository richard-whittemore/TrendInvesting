package coverageaudit

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeAuditFixture(t *testing.T, root, name, contents string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sampleProfile(t *testing.T, header, counts string) []block {
	t.Helper()
	root := t.TempDir()
	writeAuditFixture(t, root, "internal/sample/sample.go", "package sample\nfunc f() { return }\n")
	path := writeAuditFixture(t, root, "coverage.out", header+"\n"+modulePath+"internal/sample/sample.go:2.12,2.20 "+counts+"\n")
	return uncoveredBlocks(t, root, path)
}

func TestSuppliedProfileAcceptsGoModes(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"set", "count", "atomic"} {
		t.Run(mode, func(t *testing.T) {
			got := sampleProfile(t, "mode: "+mode, "1 0")
			if len(got) != 1 || got[0].Statement != "return" {
				t.Fatalf("uncovered blocks = %+v, want a single return", got)
			}
		})
	}
}

func TestSuppliedProfileRejectsInvalidModes(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"mode: bogus", "mode:", "mode: set extra"} {
		t.Run(header, func(t *testing.T) {
			requireAuditFailure(t, "invalid-mode:"+header, "invalid coverage mode")
		})
	}
}

func TestSuppliedProfileRejectsInvalidCounts(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"x", "-1", "1.5", "+1", "9223372036854775808"} {
		t.Run("statements_"+value, func(t *testing.T) {
			requireAuditFailure(t, "invalid-counts:"+value+" 1", "invalid statement count")
		})
		t.Run("executions_"+value, func(t *testing.T) {
			requireAuditFailure(t, "invalid-counts:1 "+value, "invalid execution count")
		})
	}
}

// TestASetModeProfileCountsOnlyZeroOrOne: a set-mode counter records only
// whether a block ran, so a count above one is a damaged profile and is
// refused, while one is accepted; count and atomic modes accept a count above
// one.
func TestASetModeProfileCountsOnlyZeroOrOne(t *testing.T) {
	t.Parallel()
	requireAuditFailure(t, "set-mode-count", "set mode")
	if got := sampleProfile(t, "mode: set", "1 1"); len(got) != 0 {
		t.Fatalf("uncovered blocks = %+v, want none: a set-mode count of 1 means the block ran", got)
	}
	for _, mode := range []string{"count", "atomic"} {
		t.Run(mode, func(t *testing.T) {
			if got := sampleProfile(t, "mode: "+mode, "1 2"); len(got) != 0 {
				t.Fatalf("uncovered blocks = %+v, want none: a count of 2 means the block ran", got)
			}
		})
	}
}

// profileSpan runs the audit on one synthetic block under a supplied
// profile line (docs/development.md, "The uncovered-branch audit").
func profileSpan(t *testing.T, body, span, counts string) []block {
	t.Helper()
	return profileBlocks(t, body, span+" "+counts)
}

// profileBlocks audits supplied counters for a guard body followed by
// a fallback return (docs/development.md, "The uncovered-branch audit").
func profileBlocks(t *testing.T, body string, lines ...string) []block {
	t.Helper()
	return profileSource(t, "package sample\n\nfunc F(x bool) bool {\n\tif x {\n\t\t"+body+"\n\t}\n\treturn false\n}\n", lines...)
}

// profileSource audits supplied counter records against a complete Go file
// (docs/development.md, "The uncovered-branch audit").
func profileSource(t *testing.T, source string, lines ...string) []block {
	t.Helper()
	root := t.TempDir()
	const file = "internal/sample/sample.go"
	writeAuditFixture(t, root, file, source)
	profile := "mode: count\n"
	for _, line := range lines {
		profile += modulePath + file + ":" + line + "\n"
	}
	path := writeAuditFixture(t, root, "coverage.out", profile)
	return uncoveredBlocks(t, root, path)
}

// A span that cuts a token or drops part of a counter range fails the
// audit naming the file and span (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsPartialTokens(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body, span string
	}{
		{"inside comment", "return false /* why */ || true", "5.3,5.19"},
		{"start in comment", "/* return false */ return true", "5.6,5.33"},
		{"start in literal", `println("return false"); return true`, "5.12,5.39"},
		{"end in literal", `println("return false"); return true`, "5.3,5.22"},
		{"start in identifier", "return true", "5.4,5.14"},
		{"end in identifier", "return true", "5.3,5.13"},
		{"start in whitespace", "return true", "5.2,5.14"},
		{"end in whitespace", "return   true", "5.3,5.10"},
		{"later comment newline", "return true /* first\nsecond\nthird */", "5.3,7.1"},
		{"omitted return", "println(x) /* first\n second */ return true", "5.3,6.1"},
		{"unfinished expression", "return false || /* first\n second\n */ true", "5.3,6.1"},
		{"raw string newline", "println(`first\nsecond`); return true", "5.3,6.1"},
		{"unfinished call after CRs", "println(`a\r\nb\r\nc\r\nd\r\n\n`)", "5.3,9.1"},
		{"assignment after brace", "s := []int{\n\t1,\n}; _ = s", "5.3,7.1"},
		{"return after commented brace", "var _ = []bool{\ntrue, /* first\n second */ }; return true", "5.3,7.1"},
		{"condition after semicolon", "if y := x; /* first\nsecond\nthird */ y { return true }", "5.3,6.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requireAuditFailure(t, "invalid-span:"+tt.span+":"+tt.body, "internal/sample/sample.go:"+tt.span)
		})
	}
}

// cmd/cover's postFunc takes the adjusted basename but keeps physical
// coordinates (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsRedirectedCounters(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, function, span string }{
		{"declaration", "func f() { return }", "3.12,3.20"},
		{"outermost literal", "var f = func() { return }", "3.18,3.26"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := profileSource(t, "package sample\n//line sample.go:1\n"+tt.function+"\n", tt.span+" 1 0")
			if len(got) != 1 || got[0].Statement != "return" {
				t.Fatalf("uncovered blocks = %+v, want a single return", got)
			}
			requireAuditFailure(t, "redirected:"+tt.span+":"+tt.function, "sample.go:3: cmd/cover reports counters under other.go")
		})
	}
}

const signatureSource = `package sample
func F(x [len([1]func(){func(){ return }})]int) { return }
var G = func(x [len([1]func(){func(){ return }})]int) { return }
func H() {
 _ = func(x [len([1]func(){func(){ return }})]int) { return }
}
`

// TestSignatureCountersCannotShiftOccurrence checks that only nested
// literals contribute signature counters to the enclosing function
// (docs/development.md, "The uncovered-branch audit").
func TestSignatureCountersCannotShiftOccurrence(t *testing.T) {
	t.Parallel()
	// Go 1.27.5 profile with only H called.
	got := profileSource(t, signatureSource, "2.51,2.59 1 0", "3.57,3.65 1 0",
		"5.2,5.52 1 1", "5.36,5.44 1 0", "5.54,5.62 1 0")
	want := []struct {
		function   string
		occurrence int
	}{{"F", 1}, {"(file scope)", 1}, {"H", 1}, {"H", 2}}
	if len(got) != len(want) {
		t.Fatalf("uncovered blocks = %+v, want %d returns", got, len(want))
	}
	for i, w := range want {
		if got[i].Function != w.function || got[i].Statement != "return" || got[i].Occurrence != w.occurrence {
			t.Errorf("block = %+v, want return in %s, occurrence %d", got[i], w.function, w.occurrence)
		}
	}
	for _, span := range []string{"2.33,2.41", "3.39,3.47"} {
		t.Run(span, func(t *testing.T) {
			requireAuditFailure(t, "signature-span:"+span, "internal/sample/sample.go:"+span)
		})
	}
}

// Reject invented zero-width counters in empty switch and select bodies
// and in a comment glued to else (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsSkippedBodies(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ body, span string }{
		{"switch x {}", "5.13,5.13"},
		{"select {}", "5.11,5.11"},
		{"if x {} else/*note*/{}", "5.16,5.16"},
	} {
		t.Run(tt.body, func(t *testing.T) {
			requireAuditFailure(t, "empty-span:"+tt.span+":"+tt.body, "internal/sample/sample.go:"+tt.span)
		})
	}
}

// TestMalformedCoordinatesNameFileAndSpan checks that coordinate errors
// identify the file and span (docs/development.md, "The uncovered-branch audit").
func TestMalformedCoordinatesNameFileAndSpan(t *testing.T) {
	t.Parallel()
	for _, span := range []string{"5.x,6.1", "5.3", "5.3,6", "x.3,6.1"} {
		t.Run(span, func(t *testing.T) {
			requireAuditFailure(t, "invalid-span:"+span+":return true", "internal/sample/sample.go:"+span)
		})
	}
}

// A covered expression cut after false would move the real return false
// to occurrence two (docs/development.md, "The uncovered-branch audit").
func TestTruncatedExpressionCannotShiftOccurrence(t *testing.T) {
	t.Parallel()
	got := expressionAndGuard(t, "5.3,6.1")
	if len(got) != 1 || got[0].Statement != "return false" || got[0].Occurrence != 1 {
		t.Fatalf("uncovered blocks = %+v, want the first return false", got)
	}
	requireAuditFailure(t, "truncated-expression", "internal/sample/sample.go:5.3,5.15")
}

// expressionAndGuard pairs a covered expression at span with an uncovered
// return matching its prefix (docs/development.md, "The uncovered-branch audit").
func expressionAndGuard(t *testing.T, span string) []block {
	t.Helper()
	return profileBlocks(t, "return false /* why */ || true", span+" 1 1", "7.2,7.14 1 0")
}

// TestABlockGoEndsInsideATrailingCommentIsRead: Go's cover tool ends a block
// at the start of the line after its last statement, so a block whose last
// statement carries a comment running onto later lines ends inside that
// comment. The block is read, without the comment.
func TestABlockGoEndsInsideATrailingCommentIsRead(t *testing.T) {
	t.Parallel()
	got := profileSpan(t, "return true /* first\n\t\tsecond */", "5.3,6.1", "1 0")
	if len(got) != 1 || got[0].Statement != "return true" {
		t.Fatalf("uncovered blocks = %+v, want return true", got)
	}
}

// TestSuppliedProfileAcceptsGoBlockEnds: every boundary Go's cover tool
// itself writes (headers, empty bodies, line cuts, raw literals) is read
// (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileAcceptsGoBlockEnds(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body, span, counts, want string
	}{
		{"if header", "return true", "4.2,4.7", "1 0", "if x"},
		{"empty body", "// nothing", "4.8,4.8", "0 0", ""},
		{"empty case", "switch x {\ncase true:\n}", "6.11,6.11", "0 0", ""},
		{"empty select clause", "select { default: }", "5.20,5.20", "0 0", ""},
		{"empty else", "if x {} else {}", "5.16,5.16", "0 0", ""},
		{"empty else after comment", "if x {} else /*note*/{}", "5.16,5.16", "0 0", ""},
		{"else if header", "if x {} else /* else */ if !x {}", "5.27,5.33", "1 0", "if !x"},
		{"leading nested block", "{ println(1) }", "4.7,4.7", "0 0", ""},
		{"before label", "println(x)\nagain:\n\tif x { goto again }", "5.3,6.1", "1 0", "println(x)"},
		{"labeled loop", "println(x)\nagain:\n\tfor x { break again }", "5.3,7.8", "2 0", "println(x) again: for x"},
		{"before loop brace", "for /* first\n second */ { break }", "5.3,6.1", "1 0", "for"},
		{"literal in condition", "if func() bool { return x }() { return true }", "5.3,5.18", "1 0", "if func() bool"},
		{"condition after semicolon", "if y := x; /* first\nsecond\nthird */ y { return true }", "5.3,7.12", "1 0", "if y := x; y"},
		{"assignment after brace", "s := []int{\n\t1,\n}; _ = s", "5.3,8.1", "2 0", "s := []int{ 1, }; _ = s"},
		{"return after commented brace", "var _ = []bool{\ntrue, /* first\n second */ }; return true", "5.3,8.1", "2 0", "var _ = []bool{ true, }; return true"},
		{"code after comment", "println(x) /* first\n second */ return true", "5.3,7.1", "2 0", "println(x) return true"},
		{"comment gap", "println(x) /* first\n second\n third */ return true", "5.3,6.1", "1 0", "println(x)"},
		{"closing brace on its own line", "var _ = []bool{\ntrue,\n}", "5.3,7.1", "1 0", "var _ = []bool{ true,"},
		{"range header", "for range []bool{\ntrue,\n} { return true }", "5.3,7.1", "1 0", "for range []bool{ true,"},
		{"multiline literal", "var _ = `a\r\nb`", "5.3,7.1", "1 0", "var _ = `a\r\nb`"},
		// cmd/cover's codeRanges counts the scanned literal without CRs.
		// Two missing bytes put its last code line before the closing quote.
		{"shortened raw literal", "var _ = `a\r\nb\r\n`", "5.3,7.1", "1 0", "var _ = `a\r\nb\r\n`"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := profileSpan(t, tt.body, tt.span, tt.counts)
			if len(got) != 1 || got[0].Statement != tt.want {
				t.Fatalf("uncovered blocks = %+v, want %q", got, tt.want)
			}
		})
	}
}

func TestNormaliseStatementText(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, text, want string
	}{
		{"string", `panic("a  b")`, `panic("a  b")`},
		{"single space", `panic("a b")`, `panic("a b")`},
		{"raw string", "{ return `a  b\r\n  // c\n  d` }", "return `a  b\r\n  // c\n  d`"},
		{"rune", "return '\t'", "return '\t'"},
		{"quoted comments", `return "// /* keep */"`, `return "// /* keep */"`},
		{"line comment", "return x // why", "return x"},
		{"block comments", "/* before */ { return/* why */x } /* after */", "return x"},
		{"indentation", "{\n\t// why\n\treturn  nil,\t  fmt.Errorf(\"%w\", err)\n}", `return nil, fmt.Errorf("%w", err)`},
		{"explicit semicolon", "{ x++; /* why\n */ return x }", "x++; return x"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := []byte(tt.text)
			if got := normalise(text, scanTokens(text)); got != tt.want {
				t.Errorf("normalise(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}

func TestSuppliedProfileIgnoresPackagesOutsideAuditScope(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeAuditFixture(t, root, "internal/sample/sample.go", "package sample\nfunc f() {\n panic(\"unreachable\")\n}\n")
	path := writeAuditFixture(t, root, "coverage.out", "mode: atomic\n"+
		modulePath+"internal/sample/sample.go:3.2,3.22 1 0\n"+
		modulePath+"cmd/fabricated/main.go:1.1,1.2 1 0\n"+
		modulePath+"transport/fabricated.go:1.1,1.2 1 0\n"+
		modulePath+"internalish/fabricated.go:1.1,1.2 1 0\n")
	got := uncoveredBlocks(t, root, path)
	if len(got) != 1 || got[0].File != "internal/sample/sample.go" || got[0].Statement != `panic("unreachable")` {
		t.Fatalf("uncovered blocks = %+v, want only internal/sample/sample.go's panic", got)
	}
}

func TestSuppliedProfileRejectsPathsOutsideModule(t *testing.T) {
	t.Parallel()
	for _, count := range []string{"0", "1"} {
		t.Run("execution_count_"+count, func(t *testing.T) {
			t.Parallel()
			requireAuditFailure(t, "foreign-profile-"+count, "outside module github.com/richard-whittemore/TrendInvesting")
		})
	}
}

// TestSuppliedProfileRejectsNonCanonicalPaths pins that a supplied profile
// cannot reach outside internal/ through path traversal: a path that passes
// the internal/ prefix check but resolves elsewhere is refused, not read.
func TestSuppliedProfileRejectsNonCanonicalPaths(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"internal/../cmd/main.go", "internal/../../outside.go", "internal/./sample/sample.go", "internal//sample/sample.go"} {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			requireAuditFailure(t, "noncanonical-profile:"+p, "not a canonical module-relative path")
		})
	}
}

func TestSuppliedProfileRejectsNewerCoverageInputs(t *testing.T) {
	for _, name := range []string{"internal/sample/sample_test.go", "internal/sample/sample.go", "go.mod", "go.sum", "internal/sample/testdata/input.json"} {
		t.Run(name, func(t *testing.T) {
			requireAuditFailure(t, "stale-profile:"+name, "coverage profile is older than "+name+"; regenerate it")
		})
	}
}

func TestSuppliedProfileAcceptsFreshInputs(t *testing.T) {
	root, path := freshnessFixture(t, "internal/sample/sample_test.go", false)
	t.Setenv(profileEnv, path)
	if got := profile(t, root); got != path {
		t.Fatalf("profile = %q, want %q", got, path)
	}
}

func freshnessFixture(t *testing.T, name string, newer bool) (root, path string) {
	t.Helper()
	root = t.TempDir()
	path = writeAuditFixture(t, root, "coverage.out", "mode: count\n"+modulePath+"internal/sample/sample.go:3.2,3.12 1 0\n")
	input := writeAuditFixture(t, root, name, "package sample\nfunc TestNowCoversPreviouslyExcludedGuard() {}\n")
	old := time.Unix(1000, 0)
	recent := old.Add(time.Hour)
	inputTime, profileTime := old, recent
	if newer {
		inputTime, profileTime = recent, old
	}
	for file, stamp := range map[string]time.Time{input: inputTime, path: profileTime} {
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	return root, path
}

func identicalGuards(t *testing.T, counts ...int) []block {
	t.Helper()
	root := t.TempDir()
	source := "package sample\nfunc f(guard bool) error {\n"
	profile := "mode: count\n"
	for i, count := range counts {
		source += " if guard { return nil }\n"
		// Reverse profile order to require source-order ordinals.
		profile = strings.Replace(profile, "mode: count\n", fmt.Sprintf("mode: count\n%sinternal/sample/sample.go:%d.13,%d.25 1 %d\n", modulePath, i+3, i+3, count), 1)
	}
	source += " return nil\n}\n"
	writeAuditFixture(t, root, "internal/sample/sample.go", source)
	path := writeAuditFixture(t, root, "coverage.out", profile)
	return uncoveredBlocks(t, root, path)
}

func TestIdenticalGuardsCannotExchangeCoverage(t *testing.T) {
	requireAuditFailure(t, "swapped-guards", "1 statement(s) in internal/ are executed by no test and are not in exclusions.json")
}

// Repeating the first covered guard would give the uncovered second guard
// the third guard's occurrence (docs/development.md, "The uncovered-branch audit").
func TestDuplicateCounterCannotShiftOccurrence(t *testing.T) {
	requireAuditFailure(t, "duplicate-counter", "duplicate coverage span internal/sample/sample.go:3.13,3.25")
}

func TestEditsAboveExcludedGuardPreserveExclusion(t *testing.T) {
	for _, edit := range []struct {
		name, beforeFunction, beforeGuard string
	}{
		{name: "outside_function", beforeFunction: "// An unrelated comment.\n\nfunc other() { return }\n"},
		// A blank line keeps the added statement in a separate coverage range.
		{name: "inside_function", beforeGuard: "// An unrelated comment.\n _ = 1\n\n"},
	} {
		t.Run(edit.name, func(t *testing.T) {
			root := t.TempDir()
			blocks := func(beforeFunction, beforeGuard string) []block {
				source := "package sample\n" + beforeFunction + "func f() {\n" + beforeGuard + " panic(\"unreachable\")\n}\n"
				writeAuditFixture(t, root, "internal/sample/sample.go", source)
				line := 3 + strings.Count(beforeFunction+beforeGuard, "\n")
				path := writeAuditFixture(t, root, "coverage.out", fmt.Sprintf("mode: count\n%sinternal/sample/sample.go:%d.2,%d.22 1 0\n", modulePath, line, line))
				return uncoveredBlocks(t, root, path)
			}
			listed := blocks("", "")
			listed[0].Category = "unreachable-by-invariant"
			listed[0].Reason = "synthetic guard invariant"
			checkExclusions(t, blocks(edit.beforeFunction, edit.beforeGuard), listed)
		})
	}
}

func TestGroupedExclusionCountIsRejected(t *testing.T) {
	requireAuditFailure(t, "grouped-count", "count 2 groups blocks; list each occurrence separately")
}

func TestIdenticalGuardsDumpSeparately(t *testing.T) {
	blocks := identicalGuards(t, 0, 0)
	path := filepath.Join(t.TempDir(), "dump.json")
	writeDump(t, path, blocks)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var list exclusionList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Exclusions) != 2 || list.Exclusions[0].key() == list.Exclusions[1].key() {
		t.Fatalf("dump must name both guards separately; got %s", raw)
	}
	for _, e := range list.Exclusions {
		if e.count() != 1 {
			t.Fatalf("dump grouped guards: %+v", e)
		}
	}
}

func TestNegativeExclusionCountFailsWithoutPanic(t *testing.T) {
	requireAuditFailure(t, "negative-count", "internal/sample/sample.go:0 (f, occurrence 1): count -1 is negative")
}

func TestDefaultAndExplicitSingleCountsMatch(t *testing.T) {
	for _, count := range []int{0, 1} {
		t.Run(fmt.Sprintf("count_%d", count), func(t *testing.T) {
			b := block{File: "internal/sample/sample.go", Function: "f", Statement: "return nil", Occurrence: 1,
				Category: "unreachable-by-invariant", Reason: "synthetic first guard invariant", Count: count}
			checkExclusions(t, []block{b}, []block{b})
		})
	}
}

func TestDefaultAndExplicitFirstOccurrencesMatch(t *testing.T) {
	var listed block
	if err := json.Unmarshal([]byte(`{"file":"internal/sample/sample.go","function":"f","statement":"return nil","category":"unreachable-by-invariant","reason":"synthetic guard invariant"}`), &listed); err != nil {
		t.Fatal(err)
	}
	uncovered := listed
	uncovered.Occurrence = 1
	checkExclusions(t, []block{uncovered}, []block{listed})
	checkExclusions(t, []block{listed}, []block{uncovered})
}

func requireAuditFailure(t *testing.T, scenario, want string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestCoverageAuditFailure$", "-test.v")
	cmd.Env = append(os.Environ(), "COVERAGE_AUDIT_FAILURE="+scenario)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), want) || strings.Contains(string(out), "panic:") {
		t.Fatalf("audit failure = %v; want clean failure containing %q; output:\n%s", err, want, out)
	}
	t.Logf("expected audit failure:\n%s", out)
}

func TestCoverageAuditFailure(t *testing.T) {
	scenario := os.Getenv("COVERAGE_AUDIT_FAILURE")
	if scenario == "" {
		return
	}
	if scenario == "negative-count" {
		b := block{File: "internal/sample/sample.go", Function: "f", Statement: "return nil", Occurrence: 1,
			Category: "unreachable-by-invariant", Reason: "synthetic first guard invariant", Count: -1}
		checkExclusions(t, []block{b}, []block{b})
		return
	}
	if scenario == "grouped-count" {
		b := block{File: "internal/sample/sample.go", Function: "f", Statement: "return nil",
			Category: "unreachable-by-invariant", Reason: "synthetic guard invariant", Count: 2}
		checkExclusions(t, []block{b, b}, []block{b})
		return
	}
	if scenario == "swapped-guards" {
		listed := identicalGuards(t, 0, 0, 1)
		for i := range listed {
			listed[i].Category = "unreachable-by-invariant"
			listed[i].Reason = "synthetic guard invariant"
		}
		checkExclusions(t, identicalGuards(t, 0, 1, 0), listed)
		return
	}
	if scenario == "duplicate-counter" {
		profileSource(t, "package sample\nfunc f(guard bool) error {\n"+
			strings.Repeat(" if guard { return nil }\n", 3)+" return nil\n}\n",
			"3.13,3.25 1 1", "4.13,4.25 1 0", "5.13,5.25 1 1", "3.13,3.25 1 1")
		return
	}
	if header, ok := strings.CutPrefix(scenario, "invalid-mode:"); ok {
		sampleProfile(t, header, "1 0")
		return
	}
	if scenario == "set-mode-count" {
		sampleProfile(t, "mode: set", "1 2")
		return
	}
	if scenario == "truncated-expression" {
		expressionAndGuard(t, "5.3,5.15")
		return
	}
	if input, ok := strings.CutPrefix(scenario, "redirected:"); ok {
		span, function, _ := strings.Cut(input, ":")
		profileSource(t, "package sample\n//line other.go:1\n"+function+"\n", span+" 1 0")
		return
	}
	if span, ok := strings.CutPrefix(scenario, "signature-span:"); ok {
		profileSource(t, signatureSource, span+" 1 1", "2.51,2.59 1 0", "3.57,3.65 1 0")
		return
	}
	if input, ok := strings.CutPrefix(scenario, "empty-span:"); ok {
		span, body, _ := strings.Cut(input, ":")
		profileSpan(t, body, span, "0 0")
		return
	}
	if input, ok := strings.CutPrefix(scenario, "invalid-span:"); ok {
		span, body, _ := strings.Cut(input, ":")
		profileSpan(t, body, span, "1 0")
		return
	}
	if counts, ok := strings.CutPrefix(scenario, "invalid-counts:"); ok {
		sampleProfile(t, "mode: count", counts)
		return
	}
	if name, ok := strings.CutPrefix(scenario, "stale-profile:"); ok {
		root, path := freshnessFixture(t, name, true)
		t.Setenv(profileEnv, path)
		profile(t, root)
		return
	}
	if rel, ok := strings.CutPrefix(scenario, "noncanonical-profile:"); ok {
		root := t.TempDir()
		path := writeAuditFixture(t, root, "coverage.out", "mode: atomic\n"+modulePath+rel+":1.1,1.2 1 0\n")
		uncoveredBlocks(t, root, path)
		return
	}
	if count, ok := strings.CutPrefix(scenario, "foreign-profile-"); ok {
		root := t.TempDir()
		path := writeAuditFixture(t, root, "coverage.out", fmt.Sprintf("mode: count\nexample.com/foreign/internal/file.go:1.1,1.2 1 %s\n", count))
		uncoveredBlocks(t, root, path)
		return
	}
	t.Fatalf("unknown failure scenario %q", scenario)
}
