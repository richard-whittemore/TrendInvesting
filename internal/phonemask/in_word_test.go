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
		// Each tag part is a canonical number git describe can print, and
		// bounded, so a long tag cannot push the window's cut onto "build".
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
