package coverageaudit

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// auditRoot creates a module with an internal package that go list can
// discover (docs/development.md, "The uncovered-branch audit").
func auditRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeAuditFixture(t, root, "go.mod", "module "+strings.TrimSuffix(modulePath, "/")+"\n")
	writeAuditFixture(t, root, "internal/sample/doc.go", "package sample\n")
	return root
}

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
	root := auditRoot(t)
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

// TestSuppliedProfileRejectsWrongStatementCounts requires Go's statement
// count for each range (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsWrongStatementCounts(t *testing.T) {
	t.Parallel()
	for _, count := range []string{"0", "999"} {
		t.Run("single_return_"+count, func(t *testing.T) {
			requireAuditFailure(t, "invalid-counts:"+count+" 1", "internal/sample/sample.go:2.12,2.20: statement count "+count+", want 1")
		})
	}
	t.Run("two statements", func(t *testing.T) {
		requireAuditFailure(t, "invalid-span:5.3,7.1 1 0:println(x) /* first\n second */ return true",
			"internal/sample/sample.go:5.3,7.1: statement count 1, want 2")
	})
}

// TestExecutionCountsFitUint32 accepts the uint32 maximum used by Go's
// internal/coverage/cformat and rejects overflow in count and atomic modes
// (docs/development.md, "The uncovered-branch audit").
func TestExecutionCountsFitUint32(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"count", "atomic"} {
		t.Run(mode, func(t *testing.T) {
			if got := sampleProfile(t, "mode: "+mode, "1 4294967295"); len(got) != 0 {
				t.Fatalf("uncovered blocks = %+v, want none at the uint32 maximum", got)
			}
			requireAuditFailure(t, "overflow:"+mode, "invalid execution count")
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

// profileSpan supplies the counter under test with the other counters
// covered (docs/development.md, "The uncovered-branch audit").
func profileSpan(t *testing.T, body, span, counts string, covered ...string) []block {
	t.Helper()
	fallback := 7 + strings.Count(body, "\n")
	lines := []string{span + " " + counts, fmt.Sprintf("%d.2,%d.14 1 1", fallback, fallback)}
	if span != "4.2,4.7" {
		lines = append(lines, "4.2,4.7 1 1")
	}
	return profileBlocks(t, body, append(lines, covered...)...)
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
	root := auditRoot(t)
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
		{"end in literal", `println("return false"); return true`, "5.3,5.22"},
		{"end in identifier", "return true", "5.3,5.13"},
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
			requireAuditFailure(t, "invalid-span:"+tt.span+" 1 0:"+tt.body, "internal/sample/sample.go:"+tt.span)
		})
	}
}

// Keep the end at Go's line cut so only the start can invalidate the span
// (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsMalformedStarts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body, valid, invalid, counts string
	}{
		{"start in comment", "/* return false */ return true", "5.22", "5.6", "1 0"},
		{"start in literal", `println("return false"); return true`, "5.3", "5.12", "2 0"},
		{"start in identifier", "return true", "5.3", "5.4", "1 0"},
		{"start in whitespace", "return true", "5.3", "5.2", "1 0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			profileSpan(t, tt.body, tt.valid+",6.1", tt.counts)
			span := tt.invalid + ",6.1"
			requireAuditFailure(t, "invalid-span:"+span+" "+tt.counts+":"+tt.body, "internal/sample/sample.go:"+span)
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

// cmd/cover's postFunc can put both init functions under b.go, where
// internal/coverage/cformat.AddUnit merges their matching counters.
func TestSuppliedProfileRejectsMergedInitCounters(t *testing.T) {
	t.Parallel()
	requireAuditFailure(t, "merged-init", "a.go:5: cmd/cover reports counters under b.go")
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
// (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsSkippedBodies(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ body, span string }{
		{"switch x {}", "5.13,5.13"},
		{"select {}", "5.11,5.11"},
	} {
		t.Run(tt.body, func(t *testing.T) {
			requireAuditFailure(t, "invalid-span:"+tt.span+" 0 0:"+tt.body, "internal/sample/sample.go:"+tt.span)
		})
	}
}

// TestSuppliedProfileRejectsGluedElseComment supplies every counter except
// the one starting inside the comment (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsGluedElseComment(t *testing.T) {
	t.Parallel()
	requireAuditFailure(t, "glued-else", "internal/sample/sample.go:5: empty else counter starts inside a comment")
}

// TestMalformedCoordinatesNameFileAndSpan checks that coordinate errors
// identify the file and span (docs/development.md, "The uncovered-branch audit").
func TestMalformedCoordinatesNameFileAndSpan(t *testing.T) {
	t.Parallel()
	for _, span := range []string{"5.x,6.1", "5.3", "5.3,6", "x.3,6.1"} {
		t.Run(span, func(t *testing.T) {
			requireAuditFailure(t, "invalid-span:"+span+" 1 0:return true", "internal/sample/sample.go:"+span)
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
	return profileBlocks(t, "return false /* why */ || true", "4.2,4.7 1 1", span+" 1 1", "7.2,7.14 1 0")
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
		covered                        []string
	}{
		{"if header", "return true", "4.2,4.7", "1 0", "if x", []string{"5.3,6.1 1 1"}},
		{"empty body", "// nothing", "4.8,4.8", "0 0", "", nil},
		{"empty case", "switch x {\ncase true:\n}", "6.11,6.11", "0 0", "", []string{"5.3,5.12 1 1"}},
		{"empty select clause", "select { default: }", "5.20,5.20", "0 0", "", []string{"5.3,5.10 1 1"}},
		{"empty else", "if x {} else {}", "5.16,5.16", "0 0", "", []string{"5.3,5.8 1 1", "5.9,5.9 0 1"}},
		{"empty else after comment", "if x {} else /*note*/{}", "5.16,5.16", "0 0", "", []string{"5.3,5.8 1 1", "5.9,5.9 0 1"}},
		{"else if header", "if x {} else /* else */ if !x {}", "5.27,5.33", "1 0", "if !x", []string{"5.3,5.8 1 1", "5.9,5.9 0 1", "5.34,5.34 0 1"}},
		{"leading nested block", "{ println(1) }", "4.7,4.7", "0 0", "", []string{"5.5,5.17 1 1"}},
		{"before label", "println(x)\nagain:\n\tif x { goto again }", "5.3,6.1", "1 0", "println(x)", []string{"7.2,7.7 1 1", "7.9,7.19 1 1"}},
		{"labeled loop", "println(x)\nagain:\n\tfor x { break again }", "5.3,7.8", "2 0", "println(x) again: for x", []string{"7.10,7.21 1 1"}},
		{"before loop brace", "for /* first\n second */ { break }", "5.3,6.1", "1 0", "for", []string{"6.14,6.19 1 1"}},
		{"literal in condition", "if func() bool { return x }() { return true }", "5.3,5.18", "1 0", "if func() bool", []string{"5.20,5.30 1 1", "5.35,5.48 1 1"}},
		{"condition after semicolon", "if y := x; /* first\nsecond\nthird */ y { return true }", "5.3,7.12", "1 0", "if y := x; y", []string{"7.14,7.27 1 1"}},
		{"assignment after brace", "s := []int{\n\t1,\n}; _ = s", "5.3,8.1", "2 0", "s := []int{ 1, }; _ = s", nil},
		{"return after commented brace", "var _ = []bool{\ntrue, /* first\n second */ }; return true", "5.3,8.1", "2 0", "var _ = []bool{ true, }; return true", nil},
		{"code after comment", "println(x) /* first\n second */ return true", "5.3,7.1", "2 0", "println(x) return true", nil},
		{"comment gap", "println(x) /* first\n second\n third */ return true", "5.3,6.1", "1 0", "println(x)", []string{"7.11,8.1 1 1"}},
		{"closing brace on its own line", "var _ = []bool{\ntrue,\n}", "5.3,7.1", "1 0", "var _ = []bool{ true,", nil},
		{"range header", "for range []bool{\ntrue,\n} { return true }", "5.3,7.1", "1 0", "for range []bool{ true,", []string{"7.5,7.18 1 1"}},
		{"multiline literal", "var _ = `a\r\nb`", "5.3,7.1", "1 0", "var _ = `a\r\nb`", nil},
		// cmd/cover's codeRanges counts the scanned literal without CRs.
		// Two missing bytes put its last code line before the closing quote.
		{"shortened raw literal", "var _ = `a\r\nb\r\n`", "5.3,7.1", "1 0", "var _ = `a\r\nb\r\n`", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := profileSpan(t, tt.body, tt.span, tt.counts, tt.covered...)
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
	root := auditRoot(t)
	const redirected = "package sample\n//line sample.go:3\nfunc init() { return }\n"
	writeAuditFixture(t, root, "internal/sample/other_test.go", redirected)
	writeAuditFixture(t, root, "internal/sample/ignored_test.go", "//go:build ignore\n\n"+redirected)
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

// TestSuppliedProfileRejectsBuildDependentSources keeps the inventory
// independent of build tags and cgo (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsBuildDependentSources(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, source, reason string }{
		{"go:build", "//go:build race || !race\n\npackage sample\n", "build constraint"},
		{"+build", "// +build race !race\n\npackage sample\n", "build constraint"},
		{"cgo", "package sample\nimport \"C\"\n", "cgo"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			requireAuditFailure(t, "build-source:"+tt.source, "internal/sample/sample.go: "+tt.reason)
		})
	}
}

// TestAuditSkipsNonPackageDirectories distinguishes trees outside the Go
// wildcard from build-dependent packages (docs/development.md, "The uncovered-branch audit").
func TestAuditSkipsNonPackageDirectories(t *testing.T) {
	setIgnoredSourceEnv(t)
	for _, dir := range []string{"testdata", "_skip", ".hidden", "nested", "vendor/example.org/p"} {
		t.Run(dir, func(t *testing.T) {
			root := auditRoot(t)
			base := "internal/x/" + dir + "/"
			if dir == "nested" {
				writeAuditFixture(t, root, base+"go.mod", "module example.com/nested\n")
			}
			writeAuditFixture(t, root, base+"golden.go", "package fixture\nfunc f() { return }\n")
			sources := auditedSources(t, root)
			if len(sources) != 1 || sources["internal/sample/doc.go"] == nil {
				t.Fatalf("audited sources = %v, want only internal/sample/doc.go", sources)
			}
		})
	}
}

// TestAuditChecksPackagesDirectlyInVendor keeps Go's terminal vendor
// exception: the wildcard still matches a package named vendor, and a
// checkout folder named vendor does not hide internal/
// (docs/development.md, "The uncovered-branch audit").
func TestAuditChecksPackagesDirectlyInVendor(t *testing.T) {
	t.Run("package in vendor", func(t *testing.T) {
		requireAuditFailure(t, "ignored-source:internal/x/vendor/only.go://go:build race\n\npackage vendor\n",
			"internal/x/vendor: omitted by go list")
	})
	t.Run("checkout named vendor", func(t *testing.T) {
		requireAuditFailure(t, "ignored-source:vendor-checkout/internal/raceonly/only.go://go:build race\n\npackage raceonly\n",
			"internal/raceonly: omitted by go list")
	})
}

// TestIgnoredSourceScenariosIgnoreUserSettings exercises both paths with a
// foreign workspace and flags in the format saved by go env -w
// (docs/development.md, "The uncovered-branch audit").
func TestIgnoredSourceScenariosIgnoreUserSettings(t *testing.T) {
	root := auditRoot(t)
	t.Setenv("GOENV", writeAuditFixture(t, root, "goenv", "GOFLAGS=-tags=race\n"))
	t.Setenv("GOFLAGS", "-tags=race")
	t.Setenv("GOWORK", writeAuditFixture(t, root, "go.work", "go 1.22\nuse .\n"))
	t.Run("environment", func(t *testing.T) {
		setIgnoredSourceEnv(t)
		for key, want := range map[string]string{"GOENV": "off", "GOWORK": "off", "GOFLAGS": "", "CGO_ENABLED": "0"} {
			if got := os.Getenv(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
	})
	t.Run("inherited workspace", func(t *testing.T) {
		requireAuditFailure(t, "ignored-source:internal/raceonly/only.go://go:build race\n\npackage raceonly\n",
			"internal/raceonly: omitted by go list")
	})
	t.Run("saved flags", func(t *testing.T) {
		t.Setenv("GOWORK", "off")
		requireAuditFailure(t, "race-merged-init", "internal/sample/a.go: ignored by go list")
	})
}

// TestSuppliedProfileRejectsIgnoredGoFiles rejects non-test sources that
// go list skips, even when it omits the entire package
// (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsIgnoredGoFiles(t *testing.T) {
	t.Parallel()
	t.Run("race-only package", func(t *testing.T) {
		requireAuditFailure(t, "ignored-source:internal/raceonly/only.go://go:build race\n\npackage raceonly\nfunc f() { return }\n",
			"internal/raceonly: omitted by go list")
	})
	t.Run("race merged init", func(t *testing.T) {
		requireAuditFailure(t, "race-merged-init", "internal/sample/a.go: ignored by go list")
	})
	excluded := "sample_windows.go"
	if runtime.GOOS == "windows" {
		excluded = "sample_linux.go"
	}
	for _, tt := range []struct{ file, source string }{
		{excluded, "package sample\n"},
		{"cgo.go", "package sample\nimport \"C\"\n"},
		{"ignored.go", "//go:build ignore\n\npackage sample\n"},
	} {
		t.Run(tt.file, func(t *testing.T) {
			requireAuditFailure(t, "ignored-source:internal/sample/"+tt.file+":"+tt.source, "internal/sample/"+tt.file+": ignored by go list")
		})
	}
}

// TestSuppliedProfileRejectsTestFile rejects records for test files because
// Go skips them during instrumentation (docs/development.md, "The uncovered-branch audit").
func TestSuppliedProfileRejectsTestFile(t *testing.T) {
	t.Parallel()
	requireAuditFailure(t, "test-file", "test file internal/sample/sample_test.go")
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

// TestGeneratedProfileRegistersCacheInputs checks the parent test's action
// log, since the nested go test's reads are invisible to the parent cache
// (docs/development.md, "The uncovered-branch audit").
func TestGeneratedProfileRegistersCacheInputs(t *testing.T) {
	const fixtureEnv = "COVERAGE_AUDIT_CACHE_FIXTURE"
	if root := os.Getenv(fixtureEnv); root != "" {
		profile(t, root)
		return
	}

	root := auditRoot(t)
	writeAuditFixture(t, root, "go.sum", "")
	writeAuditFixture(t, root, "cmd/sample/testdata/input.json", "{}")
	writeAuditFixture(t, root, "docs/manual/sample.md", "sample")
	// The checkout is reached through a symbolic link, as an opened worktree can be.
	link := filepath.Join(t.TempDir(), "checkout")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	root = link
	log := filepath.Join(t.TempDir(), "inputs.log")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestGeneratedProfileRegistersCacheInputs$", "-test.testlogfile="+log)
	// TI_GOLDEN_DIR must be absent, not empty, to show it is registered while unset.
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "TI_GOLDEN_DIR=") })
	env = append(env, fixtureEnv+"="+root, profileEnv+"=", "COVERAGE_AUDIT_CACHE_PROBE=1", "GOENV=off", "GOWORK=off", "GOFLAGS=-p=2")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate fixture profile: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go.mod", "go.sum", "cmd/sample/testdata/input.json", "docs/manual/sample.md"} {
		path := filepath.Join(root, name) + "\n"
		if !strings.Contains(string(raw), "stat "+path) && !strings.Contains(string(raw), "open "+path) {
			t.Errorf("parent test did not register %s with Go's test cache", name)
		}
	}
	// A directory listing is what makes an added or deleted file change the key.
	if dir := filepath.Join(root, "docs", "manual") + "\n"; !strings.Contains(string(raw), "open "+dir) {
		t.Errorf("parent test did not register the docs/manual listing with Go's test cache")
	}
	// The nested run inherits the environment, so each variable is part of the key.
	if !strings.Contains(string(raw), "getenv COVERAGE_AUDIT_CACHE_PROBE\n") {
		t.Errorf("parent test did not register the inherited environment with Go's test cache")
	}
	// An optional input the audited tests read must be registered while unset,
	// so setting it later changes the key.
	if !strings.Contains(string(raw), "getenv TI_GOLDEN_DIR\n") {
		t.Errorf("parent test did not register the unset TI_GOLDEN_DIR with Go's test cache")
	}
}

// TestRegisterProfileInputsToleratesDanglingLinks registers a symbolic link
// itself, so a broken link in a local environment cannot stop the audit
// (docs/development.md, "The uncovered-branch audit").
func TestRegisterProfileInputsToleratesDanglingLinks(t *testing.T) {
	root := auditRoot(t)
	if err := os.MkdirAll(filepath.Join(root, ".venv", "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, ".venv", "bin", "python")); err != nil {
		t.Fatal(err)
	}
	registerProfileInputs(t, root)
}

// TestNestedProfileRunBypassesTestCache keeps the nested run from replaying a
// cached package result whose inputs Go cannot see, such as a script a test
// runs through a shell (docs/development.md, "The uncovered-branch audit").
func TestNestedProfileRunBypassesTestCache(t *testing.T) {
	args := profileArgs("out")
	if !slices.Contains(args, "-count=1") {
		t.Fatalf("nested go test arguments %q lack -count=1", args)
	}
}

func TestSuppliedProfileRejectsNewerCoverageInputs(t *testing.T) {
	for _, name := range []string{"internal/sample/sample_test.go", "internal/sample/sample.go", "go.mod", "go.sum", "internal/sample/testdata/input.json"} {
		t.Run(name, func(t *testing.T) {
			requireAuditFailure(t, "stale-profile:"+name, "coverage profile is older than "+name+"; regenerate it")
		})
	}
	t.Run("symlinked-root", func(t *testing.T) {
		const name = "internal/sample/sample_test.go"
		requireAuditFailure(t, "stale-profile:symlink:"+name, "coverage profile is older than "+name+"; regenerate it")
	})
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
	source := "package sample\nfunc f(guard bool) error {\n" +
		strings.Repeat(" if guard { return nil }\n", len(counts)) + " return nil\n}\n"
	fallback := len(counts) + 3
	lines := []string{fmt.Sprintf("%d.2,%d.12 1 1", fallback, fallback)}
	// Reverse profile order to require source-order ordinals.
	for i := len(counts) - 1; i >= 0; i-- {
		line := i + 3
		lines = append(lines, fmt.Sprintf("%d.13,%d.25 1 %d", line, line, counts[i]), fmt.Sprintf("%d.2,%d.11 1 1", line, line))
	}
	return profileSource(t, source, lines...)
}

func TestIdenticalGuardsCannotExchangeCoverage(t *testing.T) {
	requireAuditFailure(t, "swapped-guards", "1 statement(s) in internal/ are executed by no test and are not in exclusions.json")
}

// Repeating the first covered guard would give the uncovered second guard
// the third guard's occurrence (docs/development.md, "The uncovered-branch audit").
func TestDuplicateCounterCannotShiftOccurrence(t *testing.T) {
	requireAuditFailure(t, "duplicate-counter", "duplicate coverage span internal/sample/sample.go:3.13,3.25")
}

// Dropping the first covered guard would give the uncovered third guard
// the second guard's exclusion (docs/development.md, "The uncovered-branch audit").
func TestMissingCounterCannotShiftOccurrence(t *testing.T) {
	requireAuditFailure(t, "missing-counter", "missing coverage span internal/sample/sample.go:3.13,3.25")
}

func TestEditsAboveExcludedGuardPreserveExclusion(t *testing.T) {
	const guard = " panic(\"unreachable\")\n}\n"
	listed := profileSource(t, "package sample\nfunc f() {\n"+guard, "3.2,3.22 1 0")
	listed[0].Category = "unreachable-by-invariant"
	listed[0].Reason = "synthetic guard invariant"
	t.Run("outside_function", func(t *testing.T) {
		checkExclusions(t, profileSource(t, "package sample\n// An unrelated comment.\n\nfunc other() { return }\nfunc f() {\n"+guard,
			"4.16,4.24 1 1", "6.2,6.22 1 0"), listed)
	})
	t.Run("inside_function", func(t *testing.T) {
		// A blank line keeps the added statement in a separate coverage range.
		checkExclusions(t, profileSource(t, "package sample\nfunc f() {\n// An unrelated comment.\n _ = 1\n\n"+guard,
			"4.2,5.1 1 1", "6.2,6.22 1 0"), listed)
	})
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

// setIgnoredSourceEnv keeps the fixture module independent of the caller's
// workspace and build tags. An empty GOFLAGS alone falls back to go env -w
// (docs/development.md, "The uncovered-branch audit").
func setIgnoredSourceEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GOENV", "off")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("CGO_ENABLED", "0")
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
	if scenario == "missing-counter" {
		uncovered := profileSource(t, "package sample\nfunc f(guard bool) error {\n"+
			strings.Repeat(" if guard { return nil }\n", 3)+" return nil\n}\n",
			"3.2,3.11 1 1", "4.2,4.11 1 1", "4.13,4.25 1 1",
			"5.2,5.11 1 1", "5.13,5.25 1 0", "6.2,6.12 1 1")
		checkExclusions(t, uncovered, []block{{
			File: "internal/sample/sample.go", Function: "f", Statement: "return nil", Occurrence: 2,
			Category: "unreachable-by-invariant", Reason: "synthetic second guard invariant",
		}})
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
	if mode, ok := strings.CutPrefix(scenario, "overflow:"); ok {
		sampleProfile(t, "mode: "+mode, "1 4294967296")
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
	if scenario == "glued-else" {
		profileSpan(t, "if x {} else/*note*/{}", "5.3,5.8", "1 1", "5.9,5.9 0 1")
		return
	}
	if source, ok := strings.CutPrefix(scenario, "build-source:"); ok {
		t.Setenv("CGO_ENABLED", "1")
		profileSource(t, source)
		return
	}
	if input, ok := strings.CutPrefix(scenario, "ignored-source:"); ok {
		setIgnoredSourceEnv(t)
		file, source, _ := strings.Cut(input, ":")
		root := auditRoot(t)
		if vendored, ok := strings.CutPrefix(file, "vendor-checkout/"); ok {
			file = vendored
			root = filepath.Join(root, "vendor")
			writeAuditFixture(t, root, "go.mod", "module "+strings.TrimSuffix(modulePath, "/")+"\n")
			writeAuditFixture(t, root, "internal/sample/doc.go", "package sample\n")
		}
		writeAuditFixture(t, root, file, source)
		uncoveredBlocks(t, root, writeAuditFixture(t, root, "coverage.out", "mode: count\n"))
		return
	}
	if scenario == "merged-init" || scenario == "race-merged-init" {
		root := auditRoot(t)
		tag := ""
		if scenario == "race-merged-init" {
			setIgnoredSourceEnv(t)
			tag = "//go:build race"
		}
		writeAuditFixture(t, root, "internal/sample/a.go", tag+"\n\npackage sample\n//line b.go:5\nfunc init() { if 1 == 2 { return } }\n")
		writeAuditFixture(t, root, "internal/sample/b.go", "\n\npackage sample\n\nfunc init() { if 1 == 1 { return } }\n")
		const file = modulePath + "internal/sample/b.go:"
		path := writeAuditFixture(t, root, "coverage.out", "mode: count\n"+file+"5.15,5.25 1 2\n"+file+"5.27,5.35 1 1\n")
		uncoveredBlocks(t, root, path)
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
	if input, ok := strings.CutPrefix(scenario, "invalid-span:"); ok {
		line, body, _ := strings.Cut(input, ":")
		span, counts, _ := strings.Cut(line, " ")
		profileSpan(t, body, span, counts)
		return
	}
	if counts, ok := strings.CutPrefix(scenario, "invalid-counts:"); ok {
		sampleProfile(t, "mode: count", counts)
		return
	}
	if name, ok := strings.CutPrefix(scenario, "stale-profile:"); ok {
		name, symlink := strings.CutPrefix(name, "symlink:")
		root, path := freshnessFixture(t, name, true)
		if symlink {
			link := filepath.Join(t.TempDir(), "checkout")
			if err := os.Symlink(root, link); err != nil {
				t.Fatal(err)
			}
			root = link
		}
		t.Setenv(profileEnv, path)
		profile(t, root)
		return
	}
	if scenario == "test-file" {
		root := auditRoot(t)
		const file = "internal/sample/sample_test.go"
		writeAuditFixture(t, root, file, "package sample\nfunc f() { return }\n")
		path := writeAuditFixture(t, root, "coverage.out", "mode: count\n"+modulePath+file+":2.12,2.20 1 1\n")
		uncoveredBlocks(t, root, path)
		return
	}
	if rel, ok := strings.CutPrefix(scenario, "noncanonical-profile:"); ok {
		root := auditRoot(t)
		path := writeAuditFixture(t, root, "coverage.out", "mode: atomic\n"+modulePath+rel+":1.1,1.2 1 0\n")
		uncoveredBlocks(t, root, path)
		return
	}
	if count, ok := strings.CutPrefix(scenario, "foreign-profile-"); ok {
		root := auditRoot(t)
		path := writeAuditFixture(t, root, "coverage.out", fmt.Sprintf("mode: count\nexample.com/foreign/internal/file.go:1.1,1.2 1 %s\n", count))
		uncoveredBlocks(t, root, path)
		return
	}
	t.Fatalf("unknown failure scenario %q", scenario)
}
