package report_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const (
	kindCloseReadingFailed = report.Kind("close-reading-failed")
	// openOrder is a synthetic reason, as the adapter states one.
	openOrder = "IBKR shows 1 open order(s) for the account (working, pending or cancel-pending): 7"
)

// reading journals the IRA's reading after the close of the latest of
// closes, as the adapter's batch begins: the account snapshot and the broker
// snapshot, both as of that close when why is empty, else both stamped the
// next morning with why (delivery.py, _entries).
func (s *stream) reading(id, why string, end time.Time) {
	s.t.Helper()
	p := event.BrokerSnapshotPayload{AccountID: s.account, AsOf: end, ReadAt: end.Add(12 * time.Hour), NetLiquidation: 10000, ReadNetLiquidation: 10000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, AsOfClose: why == "", NotAsOfClose: why}
	if why != "" {
		p.AsOf = p.ReadAt
	}
	s.accountSnapshot(id+":account.snapshot", p.AsOf)
	s.add(event.BrokerSnapshotEventType, event.BrokerSnapshotReadAtVersion, id, p.AsOf, p)
}

func (s *stream) accountSnapshot(id string, asOf time.Time) {
	settled := 10000.0
	s.add(event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, id, asOf, event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: s.account, AsOf: asOf, Currency: "USD", NetLiquidation: 10000},
		TotalCash:                       10000, SettledCash: &settled})
}

// duringSession journals a full broker snapshot taken while the market was
// open, as the adapter's extra one for an urgent margin sale is: stamped at
// its read time with a reason, and with no account snapshot beside it
// (adapter/ibkr/urgent_snapshot.py).
func (s *stream) duringSession(id string, at time.Time) {
	s.add(event.BrokerSnapshotEventType, event.BrokerSnapshotReadAtVersion, id, at, event.BrokerSnapshotPayload{
		AccountID: s.account, AsOf: at, ReadAt: at, MarketOpen: true, NetLiquidation: 10000, ReadNetLiquidation: 10000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, NotAsOfClose: "read during the session"})
}

// mark journals the mark the adapter puts just before a batch's last close.
func (s *stream) mark(end time.Time) {
	s.add(event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, fmt.Sprintf("mark:%d", s.seq), end,
		event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: end, Price: 100, Source: "test"})
}

// closed journals a session's close, with the decision it caused when
// withheld names a reason.
func (s *stream) closed(end time.Time, withheld string) {
	id := "session:" + end.Format(time.DateOnly)
	s.add(event.SessionClosedEventType, event.SessionClosedSchemaVersion, id, end,
		event.SessionClosedPayload{PeriodEnd: end, InstrumentIDs: []string{"SPY"}})
	if withheld == "" {
		return
	}
	p := iraDecision(1)
	p.DecisionTime, p.SessionPeriodEnd = end, end
	p.Glide.RebalanceSession = end.AddDate(0, 0, 1).Format(time.DateOnly)
	p.Momentum.CloseSession = end.Format(time.DateOnly)
	p.Outcome, p.Targets, p.WithheldReason, p.Detail = event.TargetsOutcomeWithheld, nil, withheld, "detail for "+withheld
	s.add(event.TargetsDecidedEventType, p.SchemaVersion(), "targets:"+id, end, p)
	s.out[len(s.out)-1].CausationID = id
}

// batch journals one file's batch: the reading, the mark and the close.
func (s *stream) batch(n int, why, withheld string) {
	s.reading(fmt.Sprintf("broker:%d", n), why, day(n))
	s.mark(day(n))
	s.closed(day(n), withheld)
}

func closeReadingPages(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	return ofKind(alertsOf(t, s), kindCloseReadingFailed)
}

// onlyCloseReadingPage is the stream's one such page.
func onlyCloseReadingPage(t *testing.T, s *stream) report.Alert {
	t.Helper()
	got := closeReadingPages(t, s)
	if len(got) != 1 {
		t.Fatalf("pages = %+v, want one", got)
	}
	return got[0]
}

// rebalancePages are the withheld-rebalance alerts.
func rebalancePages(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	return ofKind(alertsOf(t, s), report.KindRebalanceWithheld)
}

// TestAFailedReadingPagesTheIRAOnADayWithNoDecision: the first reading after
// the close that cannot stand for it is one urgent page with the reason,
// though no decision was due (docs/manual/market-data.md, "When a failed
// reading pages you"). The public relay's text leaves the reason out, which
// can state cash.
func TestAFailedReadingPagesTheIRAOnADayWithNoDecision(t *testing.T) {
	s := newIRAStream(t)
	s.batch(0, "", "")
	if got := closeReadingPages(t, s); len(got) != 0 {
		t.Fatalf("a reading that stands for the close paged: %+v", got)
	}
	s.batch(1, openOrder, "")
	got := closeReadingPages(t, s)
	if len(got) != 1 {
		t.Fatalf("pages = %+v, want one", got)
	}
	a := got[0]
	if a.Title != iraInstance+": reading after the close could not stand for the close" || a.Severity != report.Urgent || a.Class(false) != report.CapitalSafety ||
		a.Repeat || a.History || a.Ended || !a.Standing || !a.At.Equal(day(1).Add(12*time.Hour)) {
		t.Errorf("page = %+v, want the urgent page, once, still standing", a)
	}
	for _, want := range []string{openOrder, "broker:1", "no reminder"} {
		if !strings.Contains(a.Body, want) {
			t.Errorf("the page lacks %q: %s", want, a.Body)
		}
	}
	if a.PublicBody == "" || strings.Contains(a.PublicBody, openOrder) {
		t.Errorf("the public text is %q, want one without the reason", a.PublicBody)
	}
	if report.WhatToDo(a.Title) == report.WhatToDo("no such title") {
		t.Errorf("no short instruction for %q", a.Title)
	}
}

// TestARunOfFailedReadingsIsOnePageUntilOneStands: failures in a row, for
// whatever reason, are one page that later failures leave as it was; a
// reading that stands for the close ends it, and the next failure is a new
// page.
func TestARunOfFailedReadingsIsOnePageUntilOneStands(t *testing.T) {
	s := newIRAStream(t)
	s.batch(0, openOrder, "")
	first := onlyCloseReadingPage(t, s)
	s.batch(1, "another reason", "")
	s.batch(2, openOrder, "")
	if got := closeReadingPages(t, s); len(got) != 1 || got[0] != first {
		t.Fatalf("a later failure changed the page: %+v", got)
	}
	s.batch(3, "", "")
	got := closeReadingPages(t, s)
	if len(got) != 1 || got[0].Key != first.Key || !got[0].History || !got[0].Ended || got[0].Standing || !strings.Contains(got[0].Body, "broker:3") {
		t.Fatalf("pages = %+v, want the one ended by broker:3", got)
	}
	s.batch(4, openOrder, "")
	if got = closeReadingPages(t, s); len(got) != 2 || !got[0].Ended || got[1].History || got[1].Ended || got[1].Key == first.Key {
		t.Errorf("pages = %+v, want one ended and a new one", got)
	}
}

// TestOnlyAnOpenRunOfFailedReadingsIsForAChannel: however many runs a log
// holds, the one page not marked ended is the run no later reading has ended,
// named by its first failure (docs/manual/market-data.md, "When a failed
// reading pages you").
func TestOnlyAnOpenRunOfFailedReadingsIsForAChannel(t *testing.T) {
	for _, c := range []struct {
		name     string
		readings string // one session each: f failed, s stood for the close
		want     string // the open run's broker snapshot, or "" for none
	}{
		{"one failure, then one that stands", "fs", ""},
		{"one failure, then several that stand", "sfssss", ""},
		{"two runs, both ended", "fsffs", ""},
		{"an ended run, then an open one", "fssff", "broker:3"},
		{"one run, still open", "sfff", "broker:1"},
		{"the last reading failed", "ssf", "broker:2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newIRAStream(t)
			for n, reading := range c.readings {
				why := ""
				if reading == 'f' {
					why = openOrder
				}
				s.batch(n, why, "")
			}
			var open []report.Alert
			for _, a := range closeReadingPages(t, s) {
				if !a.Ended {
					open = append(open, a)
				}
			}
			if c.want == "" && len(open) != 0 {
				t.Errorf("open pages = %+v, want none", open)
			}
			if c.want != "" && (len(open) != 1 || !open[0].Standing || open[0].History || !strings.Contains(open[0].Body, "broker snapshot "+c.want+",")) {
				t.Errorf("open pages = %+v, want %s's, still standing", open, c.want)
			}
		})
	}
}

// TestADecisionSessionSendsOnlyTheWithheldRebalance: when the batch's
// failure also withheld a rebalance, that page states the reason and is the
// run's one page, wherever in the batch the month's last session is and
// whatever withheld it. However much of the batch a firing reads, it never
// sends both.
func TestADecisionSessionSendsOnlyTheWithheldRebalance(t *testing.T) {
	const stale, labels = event.WithheldStaleAccountSnapshot, event.WithheldLabelsMissing
	for _, c := range []struct {
		name     string
		withheld []string // each session of the batch, in order
	}{
		{"its only session", []string{stale}},
		{"its last session", []string{"", stale}},
		{"an earlier session", []string{stale, ""}},
		{"withheld for another reason", []string{labels}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newIRAStream(t)
			last := len(c.withheld) - 1
			s.reading("broker:batch", openOrder, day(last))
			for n, withheld := range c.withheld {
				if n == last {
					s.mark(day(n))
				}
				s.closed(day(n), withheld)
			}
			s.batch(last+1, openOrder, "")
			whole := s.out
			for n := 1; n <= len(whole); n++ {
				if n < len(whole) && whole[n].CausationID != "" {
					continue // an input and its decisions are committed together
				}
				s.out = whole[:n]
				if got := closeReadingPages(t, s); len(got) != 0 {
					t.Fatalf("after %s: pages = %+v, want none", whole[n-1].ID, got)
				}
			}
			got := rebalancePages(t, s)
			if len(got) != 1 || !strings.Contains(got[0].Body, openOrder) || !strings.Contains(got[0].Body, "broker:batch") || !strings.Contains(got[0].Body, "acknowledge with alert key: "+got[0].Key) {
				t.Fatalf("rebalance pages = %+v, want one that states the reading's reason", got)
			}
			if p := got[0].PublicBody; strings.Contains(p, openOrder) || !strings.Contains(p, "could not stand for the close") || !strings.Contains(p, "acknowledge with alert key: "+got[0].Key) {
				t.Errorf("the public text is %q, want one without the reading's reason", got[0].PublicBody)
			}
			s.batch(last+2, "", "")
			s.batch(last+3, openOrder, "")
			if got := closeReadingPages(t, s); len(got) != 1 {
				t.Errorf("pages after the run ended and another began = %+v, want one", got)
			}
		})
	}
}

// TestAWithheldRebalanceDuringARunLeavesItsPage: a run already paged stays
// as it was when the month's last session then fails too; that session's own
// page is the withheld rebalance.
func TestAWithheldRebalanceDuringARunLeavesItsPage(t *testing.T) {
	s := newIRAStream(t)
	s.batch(0, openOrder, "")
	first := onlyCloseReadingPage(t, s)
	s.batch(1, openOrder, event.WithheldStaleAccountSnapshot)
	s.batch(2, openOrder, "")
	if got := closeReadingPages(t, s); len(got) != 1 || got[0] != first {
		t.Errorf("pages = %+v, want the first unchanged", got)
	}
	if got := rebalancePages(t, s); len(got) != 1 {
		t.Errorf("rebalance pages = %+v, want one", got)
	}
}

// TestASnapshotDuringTheSessionIsNoCheckOfTheClose: a full snapshot taken
// during the session neither pages as a failed reading, nor begins or ends a
// run.
func TestASnapshotDuringTheSessionIsNoCheckOfTheClose(t *testing.T) {
	s := newIRAStream(t)
	s.batch(0, "", "")
	s.duringSession("broker:extra:1", day(1).Add(-time.Hour))
	s.batch(1, "", "")
	if got := closeReadingPages(t, s); len(got) != 0 {
		t.Fatalf("pages = %+v, want none", got)
	}
	s.batch(2, openOrder, "")
	first := onlyCloseReadingPage(t, s)
	s.duringSession("broker:extra:2", day(3).Add(-time.Hour))
	s.batch(3, openOrder, "")
	if got := closeReadingPages(t, s); len(got) != 1 || got[0] != first {
		t.Errorf("pages = %+v, want the first unchanged", got)
	}
}

// TestAnAccountSnapshotThatReadsEndsTheDoubtOfOneThatDoesNot: the doubt an
// unread account snapshot leaves does not reach a broker snapshot taken during
// the session once a later account snapshot reads.
func TestAnAccountSnapshotThatReadsEndsTheDoubtOfOneThatDoesNot(t *testing.T) {
	s := newIRAStream(t)
	s.batch(0, "", "")
	s.accountSnapshot("account:unread", day(1))
	s.out[len(s.out)-1].SchemaVersion = 99
	s.accountSnapshot("account:read", day(1).Add(time.Hour))
	s.duringSession("broker:extra:1", day(2).Add(-time.Hour))
	s.batch(2, "", "")
	if got := closeReadingPages(t, s); len(got) != 0 {
		t.Fatalf("pages = %+v, want none", got)
	}
}

// TestBoostsFailedReadingPagesOnlyAsItsWithheldSession: the joint account
// decides at every session, so its withheld session is the page.
func TestBoostsFailedReadingPagesOnlyAsItsWithheldSession(t *testing.T) {
	s := newStream(t)
	s.broker(0, openOrder, false)
	s.withheld(0, event.WithheldStaleAccountSnapshot)
	s.broker(1, openOrder, false)
	s.sessionClosed(1)
	if got := alertsOf(t, s); len(got) != 1 || got[0].Kind != report.KindMissingData {
		t.Errorf("alerts = %+v, want the withheld session alone", got)
	}
}

// TestAReadingThatIsNotTheAccountsOrNotLaterEndsNoRun: the log keeps a
// snapshot the engine refused, so a reading of another account, or one no
// later than the last, never ends a page (it fails toward paging).
func TestAReadingThatIsNotTheAccountsOrNotLaterEndsNoRun(t *testing.T) {
	s := newIRAStream(t)
	s.batch(1, openOrder, "")
	first := onlyCloseReadingPage(t, s)
	s.reading("broker:late", "", day(0))
	s.account = "another"
	s.reading("broker:other", "", day(5))
	if got := closeReadingPages(t, s); len(got) != 1 || got[0] != first {
		t.Errorf("pages = %+v, want the first unchanged", got)
	}
}

// TestAnUnfinishedBatchsFailedReadingPagesOnlyIfTheNextFailsToo: the page
// waits for the batch's last close, to know whether a rebalance was
// withheld. For a batch that never reached it, a next reading that fails
// opens the page, which names the first failure; one that stands for the
// close leaves it ended, which no channel is sent.
func TestAnUnfinishedBatchsFailedReadingPagesOnlyIfTheNextFailsToo(t *testing.T) {
	s := newIRAStream(t)
	s.reading("broker:0", openOrder, day(0))
	if got := closeReadingPages(t, s); len(got) != 0 {
		t.Fatalf("paged before the batch's last close: %+v", got)
	}
	s.batch(1, openOrder, "")
	if got := onlyCloseReadingPage(t, s); got.Ended || !got.Standing || !strings.Contains(got.Body, "broker:0") {
		t.Errorf("page = %+v, want broker:0's, still standing", got)
	}
	s = newIRAStream(t)
	s.reading("broker:0", openOrder, day(0))
	s.batch(1, "", "")
	if got := closeReadingPages(t, s); len(got) != 1 || !got[0].Ended || !strings.Contains(got[0].Body, "broker:0") {
		t.Errorf("pages = %+v, want broker:0's, ended", got)
	}
}

// TestAFailedReadingPagesWhenItsAccountSnapshotDoesNotRead: an account
// snapshot this build cannot read is no proof that the broker snapshot
// beside it was taken during the session, so the failed reading pages (fail
// closed). It speaks for that one broker snapshot alone: one taken during a
// later session still neither pages nor ends a run.
func TestAFailedReadingPagesWhenItsAccountSnapshotDoesNotRead(t *testing.T) {
	for name, spoil := range map[string]func(*event.Envelope){
		"a version this build does not read": func(e *event.Envelope) { e.SchemaVersion = 99 },
		"a payload that does not validate":   func(e *event.Envelope) { e.Payload = []byte(`{}`) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newIRAStream(t)
			s.batch(0, "", "")
			beside := len(s.out)
			s.batch(1, openOrder, "")
			spoil(&s.out[beside])
			first := onlyCloseReadingPage(t, s)
			if !strings.Contains(first.Body, "broker:1") {
				t.Errorf("the page does not name the failed reading: %s", first.Body)
			}
			s.duringSession("broker:extra:1", day(2).Add(-time.Hour))
			if got := onlyCloseReadingPage(t, s); got != first {
				t.Errorf("a snapshot during the session changed the page: %+v", got)
			}
			beside = len(s.out)
			s.batch(2, "", "")
			spoil(&s.out[beside])
			if got := onlyCloseReadingPage(t, s); !got.Ended {
				t.Errorf("a reading that stands for the close did not end the run: %+v", got)
			}
			s.duringSession("broker:extra:2", day(3).Add(-time.Hour))
			s.batch(3, "", "")
			if got := closeReadingPages(t, s); len(got) != 1 {
				t.Errorf("pages = %+v, want none for the snapshot during the session", got)
			}
		})
	}
}

// TestAFailedCloseReadingEndsOnlyOnALaterUnrefusedReading: a paged failed
// reading ends at a later reading of the account that stands for the close
// and carries no mark of the engine's; one the engine marked (refused, failed
// in processing, or damaged), one no later than the last, or another
// account's leaves it open (ADR 0027; docs/manual/market-data.md, "When a
// failed reading pages you").
func TestAFailedCloseReadingEndsOnlyOnALaterUnrefusedReading(t *testing.T) {
	cases := map[string]struct {
		next func(*stream)
		ends bool
	}{
		"later, unmarked": {func(s *stream) { s.reading("broker:next", "", day(2)) }, true},
		"not later":       {func(s *stream) { s.reading("broker:next", "", day(0)) }, false},
		"another account": {func(s *stream) {
			s.account = "another"
			s.reading("broker:next", "", day(2))
		}, false},
	}
	for _, how := range snapshotMarks {
		cases["later, marked "+how] = struct {
			next func(*stream)
			ends bool
		}{func(s *stream) {
			s.reading("broker:next", "", day(2))
			s.markSnapshot(how)
		}, false}
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newIRAStream(t)
			s.batch(1, openOrder, "")
			c.next(s)
			for path, got := range pagesOnEveryPath(t, s, kindCloseReadingFailed) {
				if len(got) != 1 {
					t.Fatalf("%s: pages = %+v, want one", path, got)
				}
				checkSnapshotIncident(t, got, c.ends)
				ended := got[0].History && got[0].Ended && !got[0].Standing && strings.Contains(got[0].Body, "This has ended")
				open := !got[0].History && !got[0].Ended && got[0].Standing && !strings.Contains(got[0].Body, "This has ended")
				if c.ends && !ended || !c.ends && !open {
					t.Errorf("%s: page = %+v, want ended %v", path, got[0], c.ends)
				}
			}
		})
	}
}

// TestARefusedReadingEndsARunOpenedByAWithheldRebalance: a run whose only
// page is a withheld rebalance has no close-reading page to keep standing, so
// a later reading that stands for the close ends it even when the log marks
// it or a mark in the log does not read; the next failed reading on a day
// with no decision pages afresh, on every path (fail toward paging, ADR 0019
// "Alerting"; docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestARefusedReadingEndsARunOpenedByAWithheldRebalance(t *testing.T) {
	marks := map[string]func(*stream){"unreadable input ID": func(s *stream) { s.markOutside("") }}
	for _, how := range snapshotMarks {
		marks["marked "+how] = func(s *stream) { s.markSnapshot(how) }
	}
	for name, mark := range marks {
		t.Run(name, func(t *testing.T) {
			s := newIRAStream(t)
			s.batch(1, openOrder, event.WithheldStaleAccountSnapshot)
			s.reading("broker:next", "", day(2))
			mark(s)
			s.batch(3, openOrder, "")
			got := pagesOnEveryPath(t, s, kindCloseReadingFailed)
			if _, ok := got["dashboard"]; !ok {
				t.Fatal("no dashboard path")
			}
			for path, pages := range got {
				if len(pages) != 1 || pages[0].History || pages[0].Ended || !pages[0].Standing || !strings.Contains(pages[0].Body, "broker:3") {
					t.Errorf("%s: pages = %+v, want one standing for broker:3", path, pages)
				}
			}
		})
	}
}
