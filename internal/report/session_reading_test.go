package report_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const (
	driftShown      = "Cash drift since the previous close"
	driftNotChecked = "Cash drift: not checked (the reading after this session's close could not stand for the close: "
	driftNotYet     = "Cash drift: not checked (no reading after this session's close is recorded yet"
)

// bothAccounts runs f over an empty log of each account.
func bothAccounts(t *testing.T, f func(*testing.T, *stream)) {
	t.Run("joint", func(t *testing.T) { f(t, newStream(t)) })
	t.Run("ira", func(t *testing.T) { f(t, newIRAStream(t)) })
}

// netOf restates the latest batch's two snapshots' net liquidation, so each
// session's reading is told apart; a good one states drift too.
func (s *stream) netOf(id string, net, drift float64) {
	s.t.Helper()
	for i, e := range s.out {
		switch e.ID {
		case id:
			var p event.BrokerSnapshotPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				s.t.Fatal(err)
			}
			p.NetLiquidation, p.ReadNetLiquidation = net, net
			if p.AsOfClose {
				p.CashDrift, p.UnexplainedCash = drift, drift
			}
			s.rewrite(i, p)
		case id + ":account.snapshot":
			var p event.AccountCashSnapshotPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				s.t.Fatal(err)
			}
			p.NetLiquidation = net
			s.rewrite(i, p)
		}
	}
}

// session journals session n's batch, its figures its own: net liquidation
// 10000+n and, when the reading stands for the close, a cash drift of n.25.
func (s *stream) session(n int, why string) {
	s.t.Helper()
	s.batch(n, why, "")
	s.netOf(fmt.Sprintf("broker:%d", n), 10000+float64(n), float64(n)+0.25)
}

func summaryOn(t *testing.T, s *stream, at time.Time) (summary report.Summary, text string) {
	t.Helper()
	got, err := report.Summarize(s.out, at.UTC().Format(time.DateOnly), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	return got, report.RenderText(got)
}

func wantText(t *testing.T, text string, has []string, lacks ...string) {
	t.Helper()
	for _, w := range has {
		if !strings.Contains(text, w) {
			t.Errorf("the summary lacks %q:\n%s", w, text)
		}
	}
	for _, w := range lacks {
		if strings.Contains(text, w) {
			t.Errorf("the summary holds %q:\n%s", w, text)
		}
	}
}

// TestASessionsSummaryShowsItsOwnReading: a reading taken the next morning
// belongs to the session whose close ends its batch, so that session's
// summary says its check failed and why, never the last good figures, and no
// other session's summary does (docs/manual/market-data.md, "When a failed
// reading pages you"). The days before are summarised the same once later
// ones are in the log.
func TestASessionsSummaryShowsItsOwnReading(t *testing.T) {
	const other = "IBKR's executions could not be read in full"
	for name, whys := range map[string][]string{
		"every reading good":                {"", "", ""},
		"one failed between good ones":      {"", openOrder, ""},
		"two failed in a row":               {"", openOrder, other, ""},
		"the run's first reading is failed": {openOrder, ""},
	} {
		t.Run(name, func(t *testing.T) {
			bothAccounts(t, func(t *testing.T, s *stream) {
				check := func(n int) {
					t.Helper()
					got, text := summaryOn(t, s, day(n))
					net := fmt.Sprintf("Net liquidation %d.00 as of ", 10000+n)
					if whys[n] == "" {
						wantText(t, text, []string{net + day(n).Format("2006-01-02 15:04Z"), fmt.Sprintf("%s %d.25;", driftShown, n)}, "not checked")
					} else {
						wantText(t, text, []string{net + day(n).Add(12*time.Hour).Format("2006-01-02 15:04Z"), driftNotChecked + whys[n]}, driftShown)
					}
					if got.RejectedInputs != 0 {
						t.Errorf("inputs not read: %d", got.RejectedInputs)
					}
				}
				for n, why := range whys {
					s.session(n, why)
					check(n)
				}
				for n := range whys {
					check(n)
				}
			})
		})
	}
}

// TestAFridaysFailedReadingIsFridays: the reading is tied by its batch, not
// by its date, so one taken after a weekend and a holiday, or the same
// evening, is its session's.
func TestAFridaysFailedReadingIsFridays(t *testing.T) {
	for name, after := range map[string]time.Duration{"the same evening": 70 * time.Minute, "after a long weekend": 88 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			bothAccounts(t, func(t *testing.T, s *stream) {
				s.session(2, "") // Thursday
				friday := day(3)
				s.failedAt("broker:3", openOrder, friday.Add(after))
				s.mark(friday)
				s.closed(friday, "")
				_, text := summaryOn(t, s, friday)
				wantText(t, text, []string{driftNotChecked + openOrder}, driftShown)
				s.session(7, "") // Tuesday
				_, text = summaryOn(t, s, day(7))
				wantText(t, text, []string{driftShown + " 7.25;"}, "not checked")
				_, text = summaryOn(t, s, friday)
				wantText(t, text, []string{driftNotChecked + openOrder}, driftShown)
				_, text = summaryOn(t, s, day(2))
				wantText(t, text, []string{driftShown + " 2.25;"}, "not checked")
			})
		})
	}
}

// failedAt journals a failed reading taken at readAt.
func (s *stream) failedAt(id, why string, readAt time.Time) {
	s.accountSnapshot(id+":account.snapshot", readAt)
	s.add(event.BrokerSnapshotEventType, event.BrokerSnapshotReadAtVersion, id, readAt, event.BrokerSnapshotPayload{
		AccountID: s.account, AsOf: readAt, ReadAt: readAt, NetLiquidation: 10000, ReadNetLiquidation: 10000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, NotAsOfClose: why})
}

// TestASessionWithNoReadingSaysSo: a batch of several files is read once, for
// its last session, so an earlier one has no reading; and a day whose close
// is not in the log has none yet. Neither is shown another session's check.
func TestASessionWithNoReadingSaysSo(t *testing.T) {
	for _, why := range []string{"", openOrder} {
		t.Run("reading "+why, func(t *testing.T) {
			bothAccounts(t, func(t *testing.T, s *stream) {
				s.session(0, "")
				s.reading("broker:2", why, day(2))
				_, text := summaryOn(t, s, day(1))
				wantText(t, text, []string{driftNotYet}, driftShown, openOrder)
				s.closed(day(1), "")
				s.mark(day(2))
				s.closed(day(2), "")
				_, text = summaryOn(t, s, day(1))
				wantText(t, text, []string{driftNotYet, "Net liquidation 10000.00 as of " + day(0).Format("2006-01-02 15:04Z")}, driftShown, openOrder)
				_, text = summaryOn(t, s, day(2))
				if why == "" {
					wantText(t, text, []string{driftShown}, "not checked")
				} else {
					wantText(t, text, []string{driftNotChecked + why}, driftShown)
				}
			})
		})
	}
}

// TestAReadingDuringTheSessionIsNoSessionsCheck: the adapter's extra snapshot
// while the market is open has no account snapshot beside it and is no
// reading after the close, so it neither hides the session's check nor makes
// one for it.
func TestAReadingDuringTheSessionIsNoSessionsCheck(t *testing.T) {
	bothAccounts(t, func(t *testing.T, s *stream) {
		s.session(0, "")
		s.duringSession("urgent:1", day(1).Add(-time.Hour))
		_, text := summaryOn(t, s, day(1))
		wantText(t, text, []string{driftNotYet}, "read during the session", driftShown)
		s.session(1, "")
		s.duringSession("urgent:1b", day(1).Add(time.Minute))
		_, text = summaryOn(t, s, day(1))
		wantText(t, text, []string{driftShown + " 1.25;"}, "not checked")
	})
}

// TestAReadingTheEngineRefusedIsNoSessionsCheck: one no later than the last
// is refused by the engine though the log keeps it (risklimit.Gate.
// ObserveBroker), so it does not clear the session's failure.
func TestAReadingTheEngineRefusedIsNoSessionsCheck(t *testing.T) {
	bothAccounts(t, func(t *testing.T, s *stream) {
		s.session(0, openOrder)
		s.reading("broker:late", "", day(0))
		_, text := summaryOn(t, s, day(0))
		wantText(t, text, []string{driftNotChecked + openOrder}, driftShown)
	})
}

// TestAFailedReadingMovesNoFigureOfTheDay: the failed reading's own account
// figures are shown at their read time, but that time is after the day, so
// they are no account point and no part of the day's average net
// liquidation (manual, "Reading the figures").
func TestAFailedReadingMovesNoFigureOfTheDay(t *testing.T) {
	bothAccounts(t, func(t *testing.T, s *stream) {
		s.bar(0, "SPY", 100)
		s.session(0, "")
		before, _ := summaryOn(t, s, day(1))
		s.session(1, openOrder)
		s.netOf("broker:1", 50000, 0)
		after, text := summaryOn(t, s, day(1))
		wantText(t, text, []string{"Net liquidation 50000.00"})
		if after.Costs != before.Costs || len(after.Equity.Points) != len(before.Equity.Points) {
			t.Errorf("the reading moved the day's figures: %+v, were %+v", after, before)
		}
	})
}
