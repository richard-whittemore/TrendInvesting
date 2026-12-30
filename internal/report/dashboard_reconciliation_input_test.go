package report_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestTheDashboardRefusesAReconciliationResultRecordedAsAnInput: only an
// engine decision can settle a pending cash read or raise a reconciliation
// alert (ADR 0019, "Alerting"), so the page's list refuses a log that holds a
// result as an input, as the reporter's does
// (docs/manual/alerts-and-dashboard.md, "Reading the page").
func TestTheDashboardRefusesAReconciliationResultRecordedAsAnInput(t *testing.T) {
	s := newStream(t)
	s.pendingRead(1, "A", -50000, "")
	entries := entriesOf(s)
	// The venue's observation is an input, as the durable log holds it
	// (ADR 0019); only its result is the engine's decision.
	observations := 0
	for i := range entries {
		if entries[i].Envelope.Type == event.ReconciliationEventType {
			entries[i].Kind = journal.KindInput
			observations++
		}
	}
	if observations != 1 {
		t.Fatalf("fixture holds %d reconciliation observations, want 1", observations)
	}
	if _, err := report.JournalAlertsForDashboard(s.out, entries, "boost"); err != nil {
		t.Fatalf("result recorded as a decision was refused: %v", err)
	}
	entries[len(entries)-1].Kind = journal.KindInput
	alerts, err := report.JournalAlertsForDashboard(s.out, entries, "boost")
	if err == nil || !strings.Contains(err.Error(), `"reconciliation-result:joint:A" is recorded as an input`) || alerts != nil {
		t.Errorf("got %d alerts, error = %v, want refusal naming reconciliation-result:joint:A", len(alerts), err)
	}
}
