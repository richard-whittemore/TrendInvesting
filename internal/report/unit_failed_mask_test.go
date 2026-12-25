package report_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid/accountidtest"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestTheReasonMasksEveryNumberOfTheSharedAccountTable: a unit's last journal
// line reaches the channels with no account number the adapter, the replay
// and the alerts mask, from the one shared table
// (docs/live-trading/lessons-2026-10.md L12; ADR 0028).
func TestTheReasonMasksEveryNumberOfTheSharedAccountTable(t *testing.T) {
	cases, err := accountidtest.Cases()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got := report.UnitFailedReason(c.In, nil)
		for _, id := range c.IDs {
			if strings.Contains(got, id) {
				t.Errorf("UnitFailedReason(%q) = %q still holds %s", c.In, got, id)
			}
		}
	}
}

// TestTheReasonMasksAccountNumbersBetweenPunctuation: a number between
// underscores, a paper number with capitals after DU or DF and a short paper
// number are masked as the shared rule finds them, and the shapes the reason
// masked before (three capitals and six digits, one or two capitals and a
// long run of digits) still are, between underscores too
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func TestTheReasonMasksAccountNumbersBetweenPunctuation(t *testing.T) {
	for _, tc := range []struct{ line, id string }{
		{"refused x_U1234567_y", "U1234567"},
		{"paper DUX1234567 refused", "DUX1234567"},
		{"advisor DF12345A refused", "DF12345A"},
		{"paper DU12345 refused", "DU12345"},
		{"login U1234 refused", "U1234"},
		{"old ABC123456 refused", "ABC123456"},
		{"long U12345678901 refused", "U12345678901"},
		{"long AB1234567890 refused", "AB1234567890"},
		{"old x_ABC123456_y refused", "ABC123456"},
		{"long AB1234567890_tmp refused", "AB1234567890"},
	} {
		got := report.UnitFailedReason(tc.line, nil)
		if strings.Contains(got, tc.id) {
			t.Errorf("UnitFailedReason(%q) = %q still holds %s", tc.line, got, tc.id)
		}
		if !strings.Contains(got, "[account]") || !strings.Contains(got, "refused") {
			t.Errorf("UnitFailedReason(%q) = %q: want the number marked [account] and the words kept", tc.line, got)
		}
	}
}

// TestTheReasonMasksAccountNumbersInsideAWord: a number after a quoted escape
// (bad\nDU0000002) or inside a longer word such as a delivery ID
// (xDUX12345y) is masked with the whole word, as the phone copy masks them,
// so the alerts repository and the reporter's own log get no account number
// either (docs/manual/alerts-and-dashboard.md, "Account numbers on the
// phone"); a word of capitals alone stays readable.
func TestTheReasonMasksAccountNumbersInsideAWord(t *testing.T) {
	for _, tc := range []struct{ line, id string }{
		{`order "bad\nDU0000002" refused`, "DU0000002"},
		{"delivery xDUX12345y refused", "DUX12345"},
		{"delivery idU1234567z refused", "U1234567"},
		{`order "a\u2028U12345678" refused`, "U12345678"},
	} {
		got := report.UnitFailedReason(tc.line, nil)
		if strings.Contains(got, tc.id) {
			t.Errorf("UnitFailedReason(%q) = %q still holds %s", tc.line, got, tc.id)
		}
		if !strings.Contains(got, "[account]") || !strings.Contains(got, "refused") {
			t.Errorf("UnitFailedReason(%q) = %q: want the number marked [account] and the words kept", tc.line, got)
		}
	}
	if got := report.UnitFailedReason("DUPLICATE status=1/FAILURE", nil); got != "DUPLICATE status=1/FAILURE" {
		t.Errorf("UnitFailedReason = %q, want a word of capitals alone kept", got)
	}
}
