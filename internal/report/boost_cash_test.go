package report_test

import (
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestTheSummaryShowsTheJointAccountsCash: Boost's account.snapshot version
// 4 states the account's cash, a margin loan as a negative figure, and the
// summary takes it as the latest snapshot and shows it (ADR 0019).
func TestTheSummaryShowsTheJointAccountsCash(t *testing.T) {
	s := newStream(t)
	s.add(event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, "snapshot:1", day(1), event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: day(1), Currency: "USD", NetLiquidation: 4000,
			Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 60}}},
		SettledCash: new(-1900.25), TotalCash: -2000.25,
	})
	got, err := report.Summarize(s.out, day(1).Format("2006-01-02"), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	if !got.HaveSnapshot || got.RejectedInputs != 0 || got.NetLiquidation != 4000 {
		t.Fatalf("the snapshot is read: %+v", got)
	}
	if text := report.RenderText(got); !strings.Contains(text, "Settled cash -1900.25; total cash -2000.25") {
		t.Errorf("the summary shows the cash:\n%s", text)
	}
}
