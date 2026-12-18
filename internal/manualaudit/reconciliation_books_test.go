package manualaudit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReconciliationRunbookSeparatesUnchangedAndChangedBooks keeps the
// recovery runbook from implying that a fresh run adopts IBKR's first reading
// once the owner has explained a difference. The adapter compares that
// reading with the previous close (adjusted by the fills since) or with a book
// the approval states, and withholds a reading that matches neither.
func TestReconciliationRunbookSeparatesUnchangedAndChangedBooks(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "runbooks", "reconciliation.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.Join(strings.Fields(string(raw)), " ")
	for _, unsafe := range []string{
		"A fresh run's book starts from the first account snapshot it reads",
		"a difference you have explained is not seen again",
	} {
		if strings.Contains(doc, unsafe) {
			t.Errorf("runbook still says %q: a fresh run never adopts IBKR's first reading because the owner explained it", unsafe)
		}
	}
	for _, want := range []string{
		"unchanged-book approval",
		"changed-book approval",
		"-positions",
		"-cash",
		"-currency USD",
		"withholds",
		"Halted",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("runbook lacks %q", want)
		}
	}
}
