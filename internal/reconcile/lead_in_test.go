package reconcile_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestAnUnexplainedDetailOpensWithItsClass: the detail is journalled, so its
// wording is replayed. The gate states a pending cash read (ADR 0019, amended
// 2026-10-21) from Outcome.Differences, which leaves this lead-in out.
func TestAnUnexplainedDetailOpensWithItsClass(t *testing.T) {
	r := classify(t, iraBook(), nil, observed(512.3, held("SPY", 140), held("TLT", 20)))
	if want := "unexplained: SPY: book 147, "; r.Classification != event.ReconciliationUnexplained || !strings.HasPrefix(r.Detail, want) {
		t.Errorf("got %s: %q, want it to open %q", r.Classification, r.Detail, want)
	}
}

// TestAnUnexplainedCloseSnapshotDetailOpensWithItsClassAndCauses: the close
// snapshot's detail opens with the same class, then the causes, then the
// differences. It is journalled too, so it is replayed.
func TestAnUnexplainedCloseSnapshotDetailOpensWithItsClassAndCauses(t *testing.T) {
	r := holdings(t, iraBook(), nil, nextBook(512.3, held("SPY", 150), held("TLT", 20)))
	want := "unexplained: holdings no journalled fill explains (a trade the engine did not place, a fill it was not given, or a journalled fill IBKR does not show): SPY: book 147, "
	if r.Classification != event.ReconciliationUnexplained || !strings.HasPrefix(r.Detail, want) {
		t.Errorf("got %s: %q, want it to open %q", r.Classification, r.Detail, want)
	}
}
