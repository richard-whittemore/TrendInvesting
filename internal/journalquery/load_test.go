package journalquery

import (
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// VerifyRecords currently checks sequence order before the hash (ADR 0017).
// Exercise the diagnostic directly with positions it cannot verify.
func TestChainBreakLocationRequiresAMatchingRecordLine(t *testing.T) {
	records := []journal.Record{{Sequence: 1}, {Sequence: 3}}
	lines := []int{3, 4}
	for _, c := range []struct {
		sequence uint64
		want     string
	}{
		{0, "record 0"},
		{1, "record 1 (line 3)"},
		{2, "record 2"},
		{3, "record 3"},
	} {
		if got := chainBreakLocation(c.sequence, records, lines); got != c.want {
			t.Errorf("location = %q, want %q", got, c.want)
		}
	}
}
