package phonemask

import (
	"strings"
	"testing"
)

// A long df account can look like a service value. Only the inbox timestamp
// and labelled lower-case hex formats are exempt from the in-word mask
// (docs/manual/operator.md, "Checking the switch").
func TestServiceLiteral(t *testing.T) {
	hex := func(n int) string { return "df" + strings.Repeat("0", n-2) }
	for _, tc := range []struct {
		before, word string
		want         bool
	}{
		{"", "20260101T000000Z", true},
		{"", "20260101T000000", false},
		{"", "20260229T123456Z", false},
		{"", "20261017T240000Z", false},
		{"", "20280229T123456Z", true},
		{"build abc1234-dirty-", hex(12), true},
		{"abc-dirty-", hex(12), false},
		{"-dirty-", hex(12), false},
		{"rebuild abc1234-dirty-", hex(12), false},
		{"dirty-", hex(12), false},
		// scripts/build-stamp.sh prints git describe output: a bare commit,
		// a release tag, or a tag, a commit count and g before the commit.
		// The report prints it after "build ", an engine error quotes it.
		{"shadow replay of build v0.1.375-5-g58863d011-dirty-", hex(12), true},
		{`engine: the durable log was recorded by build "v0.1.375-5-g58863d011-dirty-`, hex(12), true},
		{"build v0.1.375-dirty-", hex(12), true},
		{`build "abc1234-dirty-`, hex(12), true},
		{"build v0.1-dirty-", hex(12), false},
		{"build v0.1.375-5-dirty-", hex(12), false},
		{"build v0.1.375-g58863d011-dirty-", hex(12), false},
		{"build xv0.1.375-dirty-", hex(12), false},
		{"tag v0.1.375-5-g58863d011-dirty-", hex(12), false},
		{"build v0.1.375-5-g58863d011-dirty-x-dirty-", hex(12), false},
		{`build 'abc1234-dirty-`, hex(12), false},
		{`build ""abc1234-dirty-`, hex(12), false},
		// The mask requires canonical, bounded numbers so a long tag
		// cannot push the window's cut onto "build".
		{"xrebuild v" + strings.Repeat("1", 110) + ".0.0-dirty-", hex(12), false},
		{"build v0.01.375-dirty-", hex(12), false},
		{"build v00.1.375-dirty-", hex(12), false},
		{"build v0.1.0375-dirty-", hex(12), false},
		{"build v0.1.375-0-g58863d011-dirty-", hex(12), false},
		{"build v0.1.375-05-g58863d011-dirty-", hex(12), false},
		{"build v0.0.0-dirty-", hex(12), true},
		{"build v999999999.999999999.999999999-999999999-g58863d011-dirty-", hex(12), true},
		{"incomplete-read:boost:2026-03-07T15:00:00Z:delivery:", hex(16), true},
		{"key=incomplete-read:trad-ira:2026-03-07T15:00:00.123456Z:delivery:", hex(16), true},
		// The key's time must be a real UTC time, not only its digit shape.
		{"incomplete-read:boost:2026-99-99T25:61:61Z:delivery:", hex(16), false},
		{"incomplete-read:boost:2026-13-07T15:00:00Z:delivery:", hex(16), false},
		{"incomplete-read:boost:2026-02-30T15:00:00Z:delivery:", hex(16), false},
		{"incomplete-read:boost:2026-03-07T24:00:00Z:delivery:", hex(16), false},
		{"incomplete-read:boost:2026-03-07T15:60:00Z:delivery:", hex(16), false},
		{"incomplete-read:boost:2026-03-07T15:00:60Z:delivery:", hex(16), false},
		{"incomplete-read:boost:2028-02-29T15:00:00.5Z:delivery:", hex(16), true},
		{"alert:delivery:", hex(16), false},
		{"logs:delivery:", hex(16), false},
		{"alert:", hex(16), false},
		{"tw-", hex(24), true},
		{"order:", hex(24), false},
		{"notw-", hex(24), false},
		{"(build ", hex(40), true},
		{"rebuild ", hex(40), false},
		{"sha256:", hex(64), true},
		{"sha256:", hex(63), false},
		{"sha256:", strings.ToUpper(hex(64)), false},
		{`\nsha256:`, hex(64), true},
		{`\u2028tw-`, hex(24), true},
		{`\u2028xtw-`, hex(24), false},
		{`\qtw-`, hex(24), false},
		{`\\ntw-`, hex(24), false},
		{`\\nbuild `, hex(40), false},
		{`\build `, "58863d011", false},
		{`\nbuild `, "58863d011", true},
		{`\x20build `, hex(40), true},
		{`\build `, hex(40), false},
		{`\build abc1234-dirty-`, hex(12), false},
		{`\boost/1.53.0+`, hex(40), false},
		{`\tw-`, hex(24), false},
		{`\\u2028sha256:`, hex(64), false},
	} {
		if got := serviceLiteral(tc.before, tc.word); got != tc.want {
			t.Errorf("serviceLiteral(%q, %q) = %t, want %t", tc.before, tc.word, got, tc.want)
		}
	}
}

// The service mask needs the complete account match to keep its last two
// characters (docs/manual/operator.md, "Checking the switch").
func TestReplaceInWords(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"", ""},
		{"xrebuild v" + strings.Repeat("1", 110) + ".0.0-dirty-df0000000000", "xrebuild v" + strings.Repeat("1", 110) + ".0.0-dirty-[df0000000000]"},
		{"DUPLICATE DURATION xDFABCy xDU12y xU000001y", "DUPLICATE DURATION xDFABCy xDU12y x[U000001]y"},
		{"aAB12345bX123456789c", "a[AB12345]b[X123456789]c"},
		{"dU12345a678", "[dU12345a678]"},
		{"dfABC1234 dUaBcD7 dfabc12", "[dfABC1234] [dUaBcD7] [dfabc12]"},
		{"due DuTy DUPLICATE dUpLiCaTe US up u2 58863d011ab", "due DuTy DUPLICATE dUpLiCaTe US up u2 58863d011ab"},
		{"\\ndfABC1234", "\\n[dfABC1234]"},
		{"\\qdfABC1234", "\\[qdfABC1234]"},
		{`\u2028du0000001`, `\u2028[du0000001]`},
		{`\x1DF0000001end`, `\x1[DF0000001]end`},
		{`\xDF1234567`, `\x[DF1234567]`},
		{`\uAB12345`, `\u[AB12345]`},
		{`\ude00u1234567copy`, `\[ude00u1234567copy]`},
		{`\qu1234567copy`, `\[qu1234567copy]`},
		{`\DU0000001end`, `\[DU0000001]end`},
		{`\\x1DF0000000end`, `\\x1[DF0000000]end`},
		{`\u1234567.log`, `\[u1234567].log`},
		{`\\u0000000.log`, `\\[u0000000].log`},
		{`\\u2028du0000000`, `\\u2028[du0000000]`},
		{`\U0000001copy.log`, `\[U0000001]copy.log`},
		{`\u1234567U0000001`, `\[u1234567][U0000001]`},
		{`\qdu12345a678`, `\[qdu12345a678]`},
		{"DU0000001end", "[DU0000001]end"},
		{"startDFX0000002", "start[DFX0000002]"},
		{"aU000000003bDU0000004c", "a[U000000003]b[DU0000004]c"},
	} {
		got := ReplaceInWords(tc.text, func(id string) string { return "[" + id + "]" })
		if got != tc.want {
			t.Errorf("replacing accounts in %q = %q, want %q", tc.text, got, tc.want)
		}
	}
}

// Each service literal must survive beside an account of the same shape
// (docs/manual/operator.md, "Checking the switch").
func checkServiceMask(t *testing.T, text, want string) {
	t.Helper()
	if got := ReplaceInWords(text, func(string) string { return "<account>" }); got != want {
		t.Errorf("ReplaceInWords(%q) = %q, want %q", text, got, want)
	}
}

func TestShortBuildCommit(t *testing.T) {
	const hash = "58863d011ab"
	for _, word := range []string{"df012", "df0123", hash[:6], hash + "0"} {
		if serviceLiteral("build ", word) {
			t.Errorf("build %s exempt outside 7–11 digits", word)
		}
	}
	for n := 7; n <= 11; n++ {
		commit := hash[:n]
		if !serviceLiteral("build ", commit) || serviceLiteral("rebuild ", commit) {
			t.Errorf("expected %s exempt only after build", commit)
		}
		checkServiceMask(t, "build "+commit, "build "+commit)
		checkServiceMask(t, "build df0"+strings.Repeat("a", n-3), "build <account>")
	}
	checkServiceMask(t, "build df1234567", "build <account>")
	checkServiceMask(t, "build dfabc12", "build <account>")
	checkServiceMask(t, "build ab12345", "build <account>")
	checkServiceMask(t, "build df0123456789", "build <account>")
	checkServiceMask(t, "build df0123A", "build <account>")
	checkServiceMask(t, `\\nbuild df01234`, `\\nbuild <account>`)
}

func TestStrategyVersionCommit(t *testing.T) {
	commit := "df0" + strings.Repeat("b", 37)
	for _, prefix := range []string{"boost/1.53.0+", "momentum/1.52.0+", "boost/999999999.999999999.999999999+"} {
		version := prefix + commit
		checkServiceMask(t, "version "+version+" +"+commit, "version "+version+" +<account>")
		checkServiceMask(t, prefix+commit[:39], prefix+"<account>")
		checkServiceMask(t, prefix+commit+"0", prefix+"<account>")
		checkServiceMask(t, prefix+strings.ToUpper(commit), prefix+"<account>")
	}
	// The 128-byte window would drop the leading x and expose a false
	// label boundary if version components were unbounded.
	cut := "xboost/" + strings.Repeat("1", 128-len("boost/.0.0+")) + ".0.0+"
	for _, prefix := range []string{
		"other/1.53.0+", "pre-boost/1.53.0+", "boost/1.53+", "boost/1.53.0:", "1.53.0+",
		"boost/1000000000.0.0+", "boost/1.1000000000.0+", "boost/1.0.1000000000+",
		"boost/01.53.0+", "boost/1.053.0+", "boost/1.53.00+", cut,
	} {
		checkServiceMask(t, prefix+commit, prefix+"<account>")
	}
}

// The first-run approval ID includes the UTC start and payload hash (ADR 0027).
func TestFirstRunApprovalHash(t *testing.T) {
	const label = "operator-run-approved:first-run:"
	const prefix = label + "2028-02-29T15:00:00Z:"
	hash := "df0" + strings.Repeat("c", 61)
	checkServiceMask(t, "approval "+prefix+hash+" "+hash, "approval "+prefix+hash+" <account>")
	checkServiceMask(t, prefix+hash[:63], prefix+"<account>")
	checkServiceMask(t, prefix+strings.ToUpper(hash), prefix+"<account>")
	for _, before := range []string{
		"x" + prefix,
		"first-run:2028-02-29T15:00:00Z:",
		"operator-run-approved:2028-02-29T15:00:00Z:",
		label + "2027-02-29T15:00:00Z:",
		label + "2028-02-29T15:00:00.1Z:",
		label + "2028-02-29T15:00:00+00:00:",
	} {
		checkServiceMask(t, before+hash, before+"<account>")
	}
}

func TestInboxTimeAfterBackslash(t *testing.T) {
	const suffix = "-operator.kill-switch.json"
	const name = "20261017T143005Z" + suffix
	for _, prefix := range []string{`inbox\`, `inbox\\`, `\n`, `\\n`, `\x20`} {
		file := prefix + name
		checkServiceMask(t, file+`\df01234`, file+`\<account>`)
		leapDay := prefix + "20280229T123456Z" + suffix
		checkServiceMask(t, leapDay, leapDay)
		checkServiceMask(t, prefix+"20260229T123456Z"+suffix, prefix+"20260229<account>Z"+suffix)
		checkServiceMask(t, prefix+"20261017T240000Z"+suffix, prefix+"20261017<account>Z"+suffix)
	}
	// Only the timestamp is exempt. An account can begin in the escape
	// itself (docs/manual/operator.md, "Checking the switch").
	checkServiceMask(t, `\xDF`+name, `\x<account>-operator.kill-switch.json`)
	checkServiceMask(t, `\20261017T143005`, `\20261017<account>`)
	checkServiceMask(t, `\20261017T143005ZDF01234`, `\20261017<account>Z<account>`)
}
