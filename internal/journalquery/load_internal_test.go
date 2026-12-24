package journalquery

import (
	"strings"
	"testing"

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
