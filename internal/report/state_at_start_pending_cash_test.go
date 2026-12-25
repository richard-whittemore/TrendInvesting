package report_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestStateAtStartPendingCash keeps each reading until its own input's
// decision, including when another reading has the same reconciliation
// name (ADR 0019, amended 2026-10-21).
func TestStateAtStartPendingCash(t *testing.T) {
	type result = event.ReconciliationResultPayload
	pendingA := result{
		AccountID: "joint", InputID: "A", ReconciliationID: "close:A",
		Classification: event.ReconciliationPendingCashRead, Action: event.ReconciliationActionAlert,
		CashCompared: true, Currency: "USD", Detail: "pending cash difference of 500.00 USD",
		Components: []event.ReconciliationComponent{
			{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 50000, Residual: -50000},
		},
	}
	pendingB := pendingA
	pendingB.InputID, pendingB.ReconciliationID = "B", "close:B"
	again := pendingA
	again.ReconciliationID = "again:A"
	explained := result{
		AccountID: "joint", InputID: "A", ReconciliationID: "close:A",
		Classification: event.ReconciliationExplained, Action: event.ReconciliationActionContinue,
		CashCompared: true, Currency: "USD", Detail: "explained by a withdrawal",
		Components: []event.ReconciliationComponent{
			{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 50000, Observed: 50000, Explained: true, Explanations: []string{"cash-movement:x"}},
		},
	}
	other := explained
	other.InputID = "B"
	unexplained := pendingA
	unexplained.Classification, unexplained.Action = event.ReconciliationUnexplained, event.ReconciliationActionDegrade
	unexplained.ScopeCashComponents = []string{event.ReconciliationComponentCash}
	unexplained.Detail = "unexplained cash difference"
	unknownRead, unknownDecision := pendingA, explained
	unknownRead.InputID, unknownDecision.InputID = "", ""

	for _, tc := range []struct {
		name    string
		results []result
		want    []string
		wantErr string
	}{
		{"other input", []result{pendingA, other}, []string{"close:A"}, ""},
		{"own explanation", []result{pendingA, explained}, nil, ""},
		{"only A decided", []result{pendingA, pendingB, unexplained}, []string{"close:B"}, ""},
		{"pending without input", []result{unknownRead}, nil, "input id is required"},
		{"decision without input", []result{pendingA, unknownDecision}, nil, "input id is required"},
		{"same input twice", []result{pendingA, again}, []string{"close:A", "again:A"}, ""},
		{"log order", []result{pendingB, pendingA}, []string{"close:B", "close:A"}, ""},
		{"both decided", []result{pendingA, again, explained}, nil, ""},
		{"later read", []result{explained, pendingA}, []string{"close:A"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStream(t)
			for i, p := range tc.results {
				s.add(event.ReconciliationResultEventType, p.SchemaVersion(), fmt.Sprintf("result:%d", i), day(i+1), p)
			}
			a, ok, err := report.StateAtStartAlert(s.out, nil)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || ok {
					t.Fatalf("standing = %v, error = %v, want refusal containing %q", ok, err, tc.wantErr)
				}
				return
			}
			if err != nil || ok != (len(tc.want) > 0) {
				t.Fatalf("standing = %v, error = %v, want pending %v", ok, err, tc.want)
			}
			for _, body := range []string{a.Body, a.PublicBody} {
				var got []string
				for line := range strings.SplitSeq(body, "\n") {
					if _, rest, found := strings.Cut(line, "A pending cash read: reconciliation "); found {
						id, _, _ := strings.Cut(rest, " ")
						got = append(got, id)
					}
				}
				if !slices.Equal(got, tc.want) || strings.Count(body, "A pending cash read") != len(tc.want) {
					t.Errorf("pending lines = %v, want %v in log order:\n%s", got, tc.want, body)
				}
			}
			if strings.Contains(a.PublicBody, "500.00") || strings.Contains(a.PublicBody, "50000") {
				t.Errorf("public standing contains a cash figure: %s", a.PublicBody)
			}
		})
	}

	t.Run("explanation recorded as an input", func(t *testing.T) {
		s := newStream(t)
		s.add(event.ReconciliationResultEventType, pendingA.SchemaVersion(), "pending:A", day(1), pendingA)
		s.add(event.ReconciliationResultEventType, explained.SchemaVersion(), "explained:A", day(2), explained)
		entries := entriesOf(s)
		if _, _, err := report.JournalAlerts(s.out, entries, "boost"); err != nil {
			t.Fatalf("explanation recorded as a decision was refused: %v", err)
		}
		entries[len(entries)-1].Kind = journal.KindInput
		alerts, orders, err := report.JournalAlerts(s.out, entries, "boost")
		if err == nil || !strings.Contains(err.Error(), "explained:A") || alerts != nil || orders != nil {
			t.Errorf("got %d alerts, %d orders, error = %v, want refusal naming explained:A", len(alerts), len(orders), err)
		}
	})

	t.Run("unreadable result", func(t *testing.T) {
		s := newStream(t)
		s.pendingRead(1, "A", -50000, "")
		s.add(event.ReconciliationResultEventType, 99, "unreadable", day(2), explained)
		if _, ok, err := report.StateAtStartAlert(s.out, nil); err == nil || ok || !strings.Contains(err.Error(), "unreadable") {
			t.Errorf("standing = %v, error = %v, want refusal naming the unreadable result", ok, err)
		}
	})
}
