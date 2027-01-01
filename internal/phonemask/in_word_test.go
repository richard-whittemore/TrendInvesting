package phonemask

import "testing"

// The service mask needs the complete account match to keep its last two
// characters (docs/manual/operator.md, "Checking the switch").
func TestReplaceInWords(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"", ""},
		{"DUPLICATE DURATION xDFABCy xDU12y xU000001y", "DUPLICATE DURATION xDFABCy xDU12y x[U000001]y"},
		{"aAB12345bX123456789c", "a[AB12345]b[X123456789]c"},
		{"dU12345a678", "[dU12345a678]"},
		{`\u2028du0000001`, `\u2028[du0000001]`},
		{`\x1DF0000001end`, `\x1D[F0000001]end`},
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
