package shadow

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid/accountidtest"
)

// TestMaskFollowsTheSharedAccountTable: the replay's report masks every
// account number the alerts and the adapter mask, from the one shared table,
// and leaves the table's other words alone
// (docs/manual/shadow-replay.md, "What it never prints").
func TestMaskFollowsTheSharedAccountTable(t *testing.T) {
	cases, err := accountidtest.Cases()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got := Mask(c.In)
		for _, id := range c.IDs {
			if strings.Contains(got, id) {
				t.Errorf("Mask(%q) = %q still holds %s", c.In, got, id)
			}
		}
		if len(c.IDs) == 0 && got != c.In {
			t.Errorf("Mask(%q) = %q, want it unchanged", c.In, got)
		}
	}
}
