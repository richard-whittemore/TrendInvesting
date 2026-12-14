package report_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid/accountidtest"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestRedactionFollowsTheSharedAccountTable: the alerts, the summary and the
// public issues mask every account number the adapter and the replay mask,
// the paper advisor accounts (DF…) among them, from the one shared table
// (docs/live-trading/lessons-2026-10.md L12; ADR 0028).
func TestRedactionFollowsTheSharedAccountTable(t *testing.T) {
	cases, err := accountidtest.Cases()
	if err != nil {
		t.Fatal(err)
	}
	r := report.NewRedactor(nil)
	for _, c := range cases {
		want := strings.ReplaceAll(c.Out, "<account>", report.Redacted)
		if got := r.Identifiers(c.In); got != want {
			t.Errorf("Identifiers(%q) = %q, want %q", c.In, got, want)
		}
		for _, id := range c.IDs {
			if strings.Contains(r.Text(c.In), id) {
				t.Errorf("Text(%q) still holds %s", c.In, id)
			}
		}
	}
}
