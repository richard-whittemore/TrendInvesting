package accountid_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
	"github.com/richard-whittemore/TrendInvesting/internal/accountid/accountidtest"
)

// TestReplaceFollowsTheSharedTable: Replace masks every row of the shared
// account-number table, which the adapter's Python tests read too, so a row
// the two patterns treat differently fails one side
// (docs/live-trading/lessons-2026-10.md L12; ADR 0028).
func TestReplaceFollowsTheSharedTable(t *testing.T) {
	cases, err := accountidtest.Cases()
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("the shared table holds no case")
	}
	for _, c := range cases {
		got := accountid.Replace(c.In, func(string) string { return "<account>" })
		if got != c.Out {
			t.Errorf("Replace(%q) = %q, want %q", c.In, got, c.Out)
		}
	}
}

// TestReplaceHandsTheWholeNumberToTheCaller: a caller's replacement sees the
// account number it replaces, so the replay can keep its last two characters.
func TestReplaceHandsTheWholeNumberToTheCaller(t *testing.T) {
	var seen []string
	accountid.Replace("DF0000012 and U0000034", func(id string) string {
		seen = append(seen, id)
		return id[len(id)-2:]
	})
	if len(seen) != 2 || seen[0] != "DF0000012" || seen[1] != "U0000034" {
		t.Fatalf("the replacement saw %q", seen)
	}
}

// TestIndexAgreesWithReplace: Index gives the offsets of exactly the numbers
// Replace replaces, so a caller can mask by offset (ADR 0028).
func TestIndexAgreesWithReplace(t *testing.T) {
	cases, err := accountidtest.Cases()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		var built strings.Builder
		end := 0
		for _, loc := range accountid.Index(c.In) {
			built.WriteString(c.In[end:loc[0]] + "<account>")
			end = loc[1]
		}
		built.WriteString(c.In[end:])
		if got := built.String(); got != c.Out {
			t.Errorf("Index(%q) masks to %q, want %q", c.In, got, c.Out)
		}
	}
}

// firstSuffixNaive is the rule FirstSuffix must keep: the first position at
// or after from whose suffix Is accepts (ADR 0028).
func firstSuffixNaive(s string, from int) int {
	for i := from; i < len(s); i++ {
		if accountid.Is(s[i:]) {
			return i
		}
	}
	return -1
}

// TestFirstSuffixAgreesWithIs: FirstSuffix finds the same first
// account-shaped suffix as checking every suffix with Is, over every short
// string of the characters the account shapes turn on, so the one-pass scan
// masks exactly what the plain rule masks (ADR 0028).
func TestFirstSuffixAgreesWithIs(t *testing.T) {
	alphabet := []byte("DUFX0a")
	var walk func(prefix []byte)
	walk = func(prefix []byte) {
		s := string(prefix)
		for from := 0; from <= len(s); from++ {
			if got, want := accountid.FirstSuffix(s, from), firstSuffixNaive(s, from); got != want {
				t.Fatalf("FirstSuffix(%q, %d) = %d, want %d", s, from, got, want)
			}
		}
		if len(prefix) == 7 {
			return
		}
		for _, c := range alphabet {
			walk(append(prefix, c))
		}
	}
	walk(nil)
	if got := accountid.FirstSuffix("U1234", -1); got != 0 {
		t.Errorf("FirstSuffix(%q, -1) = %d, want 0: a negative start reads from the beginning", "U1234", got)
	}
	for _, s := range []string{
		"xxU1234567", "abDU0000002", "qDUX1234567", "eU0000003", "DUDUDUDU",
		"xU123", "xDU1234", "zAB123456789", "zAB1234567890", "q9DF00000",
		"aDUDUDUDU1", "DUDUDUDUDUDUDUDUDUx",
	} {
		for from := 0; from <= len(s); from++ {
			if got, want := accountid.FirstSuffix(s, from), firstSuffixNaive(s, from); got != want {
				t.Errorf("FirstSuffix(%q, %d) = %d, want %d", s, from, got, want)
			}
		}
	}
}
