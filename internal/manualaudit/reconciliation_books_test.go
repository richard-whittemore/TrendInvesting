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
// reading with the book the approval states, or else the chain's latest
// account snapshot (adjusted by the fills since), which the old run may have
// committed after the difference arose: a reading matching neither is
// withheld, but one matching a post-difference snapshot is silently the book.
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
		"Explaining a difference does not make it the book",
		"takes them as the book without any halt",
		"never rely on the halt as a check",
		"its time is the book's cutoff",
		"leave out `-at`",
		"`-positions ''` when none are held",
		"don't round it: stop and raise it",
		"Do not state a book to get past a difference you cannot explain",
		"the Flex reader recorded",
		"check for an undecided pending cash difference",
		"a later result for the same input decides it; one for another input does not",
		"pending.pop(p[\"input_id\"], None)",
		"Only the line `nothing pending`, with exit status 0, means nothing is pending",
		"skips only an incomplete last line",
		"Copy the script from the rendered page",
		"the closing `PY` must start its line",
		"the only way forward is a book you check at IBKR",
		"write down what you found (step 1)",
		"never halts, with or without a later snapshot",
		"keep the engine running until the Flex reader",
		"the account is Halted on it, which is the safe outcome",
		"takes a posting within the adapter's drift bound as drift",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("runbook lacks %q", want)
		}
	}
}
