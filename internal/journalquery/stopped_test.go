package journalquery_test

import (
	"fmt"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// TestACleanlyStoppedLogReadsAsComplete: the mark a clean stop leaves at the
// end of a durable log (ADR 0027, amended 2026-12-15) is no torn tail, so the
// log is not refused as cut short and its figures are those without it.
func TestACleanlyStoppedLogReadsAsComplete(t *testing.T) {
	plain := buildLog(t, false, reconcilable()...)
	committed := load(t, "run.log", plain)
	marked := load(t, "run.log", fmt.Appendf(plain, `{"stopped":{"sequence":%d,"record_hash":%q}}`,
		len(committed.Records), committed.Recovery.FinalRecordHash))
	if !marked.Recovery.Stopped || marked.Incomplete() != "" {
		t.Fatalf("Stopped = %t, Incomplete() = %q, want a complete log", marked.Recovery.Stopped, marked.Incomplete())
	}
	want, err := journalquery.Reconcile([]journalquery.Journal{committed}, journalquery.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := journalquery.Reconcile([]journalquery.Journal{marked}, journalquery.Filter{})
	if err != nil || fmt.Sprint(got.Rows) != fmt.Sprint(want.Rows) {
		t.Fatalf("reconcile of a marked log = %v, %v; want %v", got.Rows, err, want.Rows)
	}
}
