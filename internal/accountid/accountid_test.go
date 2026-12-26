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

// TestBoundedAgreesWithIs: Bounded reports, for each boundary end, the
// longest account-shaped span between two boundaries, so the union of its
// spans is the union of every span between two boundaries that Is accepts,
// over every short string of the characters the account shapes turn on and
// every set of boundaries in it (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone"; ADR 0028).
func TestBoundedAgreesWithIs(t *testing.T) {
	check := func(s string, boundary []bool) {
		t.Helper()
		got := make([]bool, len(s))
		accountid.Bounded(s, boundary, func(start, end int) {
			if !boundary[start] || !boundary[end] || !accountid.Is(s[start:end]) {
				t.Fatalf("Bounded(%q, %v) reported %d..%d, not an account between boundaries", s, boundary, start, end)
			}
			for i := start; i < end; i++ {
				got[i] = true
			}
		})
		want := make([]bool, len(s))
		for start := 0; start <= len(s); start++ {
			for end := start + 1; end <= len(s); end++ {
				if boundary[start] && boundary[end] && accountid.Is(s[start:end]) {
					for i := start; i < end; i++ {
						want[i] = true
					}
				}
			}
		}
		for i := range s {
			if got[i] != want[i] {
				t.Fatalf("Bounded(%q, %v) covers byte %d: %v, want %v", s, boundary, i, got[i], want[i])
			}
		}
	}
	alphabet := []byte("DUFA0x")
	var walk func(prefix []byte)
	walk = func(prefix []byte) {
		s := string(prefix)
		boundary := make([]bool, len(s)+1)
		boundary[0], boundary[len(s)] = true, true
		// Every inner boundary set for short strings, three samples beyond.
		inner := len(s) - 1
		sets := 1 << max(inner, 0)
		if inner > 4 {
			sets = 3
		}
		for set := range sets {
			for i := 1; i < len(s); i++ {
				boundary[i] = inner <= 4 && set>>(i-1)&1 == 1 || inner > 4 && (i+set)%3 == 0
			}
			check(s, boundary)
		}
		if len(prefix) == 7 {
			return
		}
		for _, c := range alphabet {
			walk(append(prefix, c))
		}
	}
	walk(nil)
	for _, tc := range []struct {
		s     string
		cuts  []int
		spans string
	}{
		{"AB123456789", []int{0, 11}, "AB123456789"},
		{"xAB12345678AB12345", []int{1, 8, 11, 18}, "AB12345,AB12345678,AB12345"},
		{"DUX12345DUY", []int{0, 8}, "DUX12345"},
		{"aDU0000003", []int{2, 10}, "U0000003"},
		{"U1234567890123", []int{0, 14}, "U1234567890123"},
		// At and just past the nine-digit maximum of one or two capitals and
		// digits; U and DU take any number of four or more digits.
		{"AB123456789", []int{0, 11}, "AB123456789"},
		{"AB1234567890", []int{0, 12}, ""},
		{"Q123456789", []int{0, 10}, "Q123456789"},
		{"Q1234567890", []int{0, 11}, ""},
		{"xAB1234567890", []int{1, 3, 13}, ""},
		{"xAB123456789", []int{1, 3, 12}, "AB123456789"},
		{"ZZU12345678901", []int{0, 2, 14}, "U12345678901"},
		{"DU123456789012", []int{0, 14}, "DU123456789012"},
		{"DFXXXXX1", []int{0, 8}, "DFXXXXX1"},
		{"DFXXXX1", []int{0, 7}, "DFXXXX1"},
		{"DFXXX1", []int{0, 6}, ""},
	} {
		boundary := make([]bool, len(tc.s)+1)
		for _, c := range tc.cuts {
			boundary[c] = true
		}
		check(tc.s, boundary)
		var spans []string
		accountid.Bounded(tc.s, boundary, func(start, end int) { spans = append(spans, tc.s[start:end]) })
		if strings.Join(spans, ",") != tc.spans {
			t.Errorf("Bounded(%q, cuts %v) = %q, want %q", tc.s, tc.cuts, spans, tc.spans)
		}
	}
}
