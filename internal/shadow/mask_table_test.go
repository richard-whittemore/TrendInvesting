package shadow

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid/accountidtest"
)

// The service masks account numbers even inside words and withholds every
// character of a JSON account_id (docs/manual/operator.md, "Checking the switch").
func TestMaskServiceAccounts(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"aU000000003bDU0000004c", "a<account …03>b<account …04>c"},
		{`{"account_id":"DU0000001"} U0000002`, `{"account_id":"<account>"} <account …02>`},
	} {
		if got := MaskService(tc.text); got != tc.want {
			t.Errorf("service output for %q = %q, want %q", tc.text, got, tc.want)
		}
	}
}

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
