package accountid_test

import (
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
