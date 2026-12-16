package event_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestATransactionIDHoldingTheRestatementMarkRefusesTheLedger: the costs and
// dividends readers split a record's ID at event.FlexCostRestated, so a
// posting whose own transaction ID holds that mark would read as another
// posting's restatement, and a transfer's record would share a cost
// restatement's record ID. The whole ledger is refused, and the Flex reader
// writes no such ID (docs/manual/reconciliation.md, "The costs ledger").
func TestATransactionIDHoldingTheRestatementMarkRefusesTheLedger(t *testing.T) {
	t.Parallel()

	for _, ledger := range []struct {
		name, line, id string
		decode         func([]byte) (int, error)
	}{
		{"cash", ledgerLine, "T1", func(raw []byte) (int, error) {
			records, err := event.DecodeFlexLedger(raw)
			return len(records), err
		}},
		{"costs", costLine, "C1", func(raw []byte) (int, error) {
			records, err := event.DecodeFlexCosts(raw)
			return len(records), err
		}},
		{"dividends", dividendLine, "D1", func(raw []byte) (int, error) {
			records, err := event.DecodeFlexDividends(raw)
			return len(records), err
		}},
	} {
		if n, err := ledger.decode([]byte(ledger.line + "\n")); err != nil || n != 1 {
			t.Fatalf("%s: the line as written gave %d records, %v", ledger.name, n, err)
		}
		for _, suffix := range []string{":restated:1", ":restated:x", ":restated:", ":restated:1:restated:1"} {
			t.Run(ledger.name+suffix, func(t *testing.T) {
				t.Parallel()
				// Both the record's ID and its payload's transaction ID.
				line := strings.ReplaceAll(ledger.line, ledger.id, ledger.id+suffix)
				for _, raw := range []string{line + "\n", ledger.line + "\n" + line + "\n"} {
					n, err := ledger.decode([]byte(raw))
					if err == nil || !strings.Contains(err.Error(), suffix) || n != 0 {
						t.Errorf("got %d records, %v; want the ledger refused, naming the ID", n, err)
					}
				}
			})
		}
	}
}
