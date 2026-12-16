package report_test

import (
	"fmt"
	"slices"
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

// TestTheSummaryIgnoresASnapshotThatChangesWhetherTheRunsBookStatesCash: the
// engine refuses such a snapshot and keeps the book in force, and its log
// keeps the refused input, so the summary counts it as not read and shows
// the book the engine holds (internal/targetweight, applySnapshot).
func TestTheSummaryIgnoresASnapshotThatChangesWhetherTheRunsBookStatesCash(t *testing.T) {
	positions := func(n int, net float64) event.AccountPositionsSnapshotPayload {
		return event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: day(n), Currency: "USD", NetLiquidation: net,
			Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: int64(60 + n)}}}
	}
	add := func(s *stream, n int, version uint32) {
		var p any = positions(n, float64(4000+n))
		if version == event.AccountSnapshotCashVersion {
			p = event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: positions(n, float64(4000+n)), SettledCash: new(-5.0), TotalCash: -5}
		}
		s.add(event.AccountSnapshotEventType, version, fmt.Sprintf("snapshot:%d", n), day(n), p)
	}
	v3, v4 := event.AccountSnapshotPositionsVersion, event.AccountSnapshotCashVersion
	for name, versions := range map[string][2]uint32{"gains cash": {v3, v4}, "loses cash": {v4, v3}} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			add(s, 1, versions[0])
			add(s, 2, versions[1])
			got, err := report.Summarize(s.out, day(2).Format("2006-01-02"), "SPY")
			if err != nil {
				t.Fatal(err)
			}
			if got.RejectedInputs != 1 || got.NetLiquidation != 4001 || got.Holdings[0].Quantity != 61 || got.HaveCash != (versions[0] == v4) {
				t.Errorf("the book in force is shown: %+v", got)
			}
		})
	}
}

// TestTheComparisonReadsEachRunsSnapshotsByThatRunsBook: an earlier run's
// refused change of version is no account point, and the next run may state
// cash from its first snapshot on.
func TestTheComparisonReadsEachRunsSnapshotsByThatRunsBook(t *testing.T) {
	cashBook := func(s *stream, n int) {
		s.bar(n, "SPY", 100+float64(n))
		s.add(event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, fmt.Sprintf("snapshot:%d", n), day(n), event.AccountCashSnapshotPayload{
			AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: "joint", AsOf: day(n), Currency: "USD", NetLiquidation: 4000},
			SettledCash:                     new(float64(4000)), TotalCash: 4000,
		})
	}
	first, second, current := newStream(t), newStream(t), newStream(t)
	first.bar(1, "SPY", 101)
	first.snapshot(1, 4000, 0)
	cashBook(first, 2) // refused: the run's book states no cash
	cashBook(second, 3)
	cashBook(current, 4)
	got, err := report.SummarizeWithHistory(report.History{Earlier: append(first.out, second.out...)}, current.out, day(4).Format("2006-01-02"), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	var dates []string
	for _, p := range got.Equity.Points {
		dates = append(dates, p.Date)
	}
	if want := []string{day(1).Format("2006-01-02"), day(3).Format("2006-01-02"), day(4).Format("2006-01-02")}; !slices.Equal(dates, want) {
		t.Errorf("account points %v, want %v", dates, want)
	}
}
