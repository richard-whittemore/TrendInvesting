package journalquery

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestLinesThatDoNotMatchTheRecordsAreRefused: a record that cannot be
// matched to its line cannot be checked for a repeated key, so the file is
// refused rather than read (ADR 0015, fail closed).
func TestLinesThatDoNotMatchTheRecordsAreRefused(t *testing.T) {
	err := markAmbiguousLines([]byte("{}\n{}\n"), make([]journal.Record, 2))
	if err == nil || !strings.Contains(err.Error(), "do not match") {
		t.Errorf("got %v, want the mismatch refused", err)
	}
}

// TestRepeatedKeysMatchAsEqualFoldDoes: a key repeats an earlier one exactly
// when strings.EqualFold says the two are equal, the letter-case rule of the
// repeated-key check (ADR 0015, fail closed).
func TestRepeatedKeysMatchAsEqualFoldDoes(t *testing.T) {
	keys := []string{"k", "K", "\u212a", "s", "S", "\u017f", "\u03c3", "\u03c2", "\u03a3", "ss", "\u00df", "\u1e9e",
		"i", "I", "\u0130", "\u0131", "\u01c4", "\u01c5", "\u01c6", "ab", "aB", "a", "", string(utf8.RuneError)}
	for _, a := range keys {
		for _, b := range keys {
			if a == b {
				continue
			}
			err := refuseRepeatedKeys([]byte(`{"`+a+`":0,"`+b+`":1}`), "x")
			if got, want := err != nil, strings.EqualFold(a, b); got != want {
				t.Errorf("%q then %q: refused %v, EqualFold %v", a, b, got, want)
			}
		}
	}
}
