package report_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const kindSnapshotUnreadable = report.Kind("snapshot-unreadable")

// fullSnapshot journals session n's full broker snapshot for account,
// listing unread as unreadable.
func (s *stream) fullSnapshot(account string, n int, unread ...string) {
	p := event.BrokerSnapshotPayload{AccountID: account, AsOf: day(n), NetLiquidation: 10000, ExcessLiquidity: 6000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: unread}
	for _, c := range unread {
		switch c {
		case event.BrokerComponentNetLiquidation:
			p.NetLiquidation = 0
		case event.BrokerComponentExcessLiquidity:
			p.ExcessLiquidity = 0
		case event.BrokerComponentPositions:
			p.Positions = nil
		case event.BrokerComponentOpenOrders:
			p.OpenOrders = nil
		}
	}
	s.add(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, fmt.Sprintf("broker:%d:%d", n, s.seq), day(n), p)
}

func unreadablePages(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	return ofKind(alertsOf(t, s), kindSnapshotUnreadable)
}

// TestAnUnreadableSnapshotComponentPages: open orders, net liquidation or
// Excess Liquidity listed as unreadable is one urgent capital-safety page
// that names what could not be read and the snapshot (ADR 0019, "Alerting"
// and "An unavailable balance is not zero").
func TestAnUnreadableSnapshotComponentPages(t *testing.T) {
	const saleLine, alarmLine = "broker-values-unreadable", "margin alarm gets no reading"
	for _, c := range []struct {
		unread      []string
		title       string
		sale, alarm bool
	}{
		{[]string{event.BrokerComponentOpenOrders}, "joint: broker snapshot could not read open orders", true, false},
		{[]string{event.BrokerComponentNetLiquidation}, "joint: broker snapshot could not read net liquidation", true, true},
		{[]string{event.BrokerComponentExcessLiquidity}, "joint: broker snapshot could not read Excess Liquidity", false, true},
		{[]string{event.BrokerComponentExcessLiquidity, event.BrokerComponentNetLiquidation, event.BrokerComponentOpenOrders},
			"joint: broker snapshot could not read Excess Liquidity, net liquidation, open orders", true, true},
	} {
		t.Run(c.title, func(t *testing.T) {
			s := newStream(t)
			s.fullSnapshot("joint", 0)
			s.fullSnapshot("joint", 1, c.unread...)
			got := unreadablePages(t, s)
			if len(got) != 1 {
				t.Fatalf("pages = %+v, want one", got)
			}
			a := got[0]
			if a.Title != c.title || a.Severity != report.Urgent || a.Class(false) != report.CapitalSafety || a.Repeat || a.History || !a.Standing || !a.At.Equal(day(1)) {
				t.Errorf("page = %+v, want the urgent capital-safety page %q, once, still standing", a, c.title)
			}
			if !strings.Contains(a.Body, "broker:1:2") || !strings.Contains(a.Body, day(1).Format(time.RFC3339)) {
				t.Errorf("the page does not name the snapshot: %s", a.Body)
			}
			if strings.Contains(a.Body, saleLine) != c.sale || strings.Contains(a.Body, alarmLine) != c.alarm {
				t.Errorf("sale line %v and alarm line %v wanted: %s", c.sale, c.alarm, a.Body)
			}
			if report.WhatToDo(a.Title) == report.WhatToDo("no such title") {
				t.Errorf("no short instruction for %q", a.Title)
			}
		})
	}
}

// TestUnreadablePositionsAloneAreTheReconciliationsPage: the reconciliation
// taken with the snapshot halts the account and pages for unreadable
// positions, so the snapshot raises no second page; nor does a whole one.
func TestUnreadablePositionsAloneAreTheReconciliationsPage(t *testing.T) {
	s := newStream(t)
	s.fullSnapshot("joint", 0)
	s.fullSnapshot("joint", 1, event.BrokerComponentPositions)
	if got := unreadablePages(t, s); len(got) != 0 {
		t.Errorf("pages = %+v, want none", got)
	}
}

// TestAnUnreadableEpisodePagesOnceAndEndsWhenRead: snapshots in a row that
// miss the same component are one incident with a key that later records do
// not change; a snapshot that reads it ends the incident, and the next
// failure is another. A component first missed part-way pages for itself.
func TestAnUnreadableEpisodePagesOnceAndEndsWhenRead(t *testing.T) {
	const orders, net = event.BrokerComponentOpenOrders, event.BrokerComponentNetLiquidation
	s := newStream(t)
	s.fullSnapshot("joint", 0, orders)
	opening := unreadablePages(t, s)
	if len(opening) != 1 {
		t.Fatalf("pages = %+v, want one", opening)
	}
	first := opening[0]
	s.fullSnapshot("joint", 1, orders)
	if got := unreadablePages(t, s); len(got) != 1 || got[0] != first {
		t.Fatalf("a second snapshot missing the same component changed the page: %+v", got)
	}
	s.fullSnapshot("joint", 2, net, orders)
	got := unreadablePages(t, s)
	if len(got) != 2 || got[0] != first || got[1].Title != "joint: broker snapshot could not read net liquidation" {
		t.Fatalf("pages = %+v, want a second for net liquidation alone", got)
	}
	s.fullSnapshot("joint", 3, net)
	if got = unreadablePages(t, s); !got[0].History || got[0].Standing || got[0].Key != first.Key || got[1].History {
		t.Fatalf("pages = %+v, want only the open-orders one ended", got)
	}
	if !strings.Contains(got[0].Body, "broker:3:") {
		t.Errorf("the ended page does not name the snapshot that ended it: %s", got[0].Body)
	}
	s.fullSnapshot("joint", 4)
	s.fullSnapshot("joint", 5, orders)
	got = unreadablePages(t, s)
	if len(got) != 3 || !got[0].History || !got[1].History || got[2].History || got[2].Key == first.Key {
		t.Errorf("pages = %+v, want two ended and a new incident", got)
	}
}

// TestAPageNamingTwoComponentsStandsUntilBothAreRead: reading one of them
// does not end the page.
func TestAPageNamingTwoComponentsStandsUntilBothAreRead(t *testing.T) {
	s := newStream(t)
	s.fullSnapshot("joint", 0, event.BrokerComponentNetLiquidation, event.BrokerComponentOpenOrders)
	s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders)
	checkSnapshotIncident(t, unreadablePages(t, s), false)
	if got := unreadablePages(t, s); len(got) != 1 || got[0].History {
		t.Fatalf("pages = %+v, want one standing", got)
	}
	s.fullSnapshot("joint", 2)
	checkSnapshotIncident(t, unreadablePages(t, s), true)
	if got := unreadablePages(t, s); len(got) != 1 || !got[0].History {
		t.Errorf("pages = %+v, want it ended", got)
	}
}

// TestAnotherAccountsSnapshotNeitherPagesNorEndsAPage: the log keeps an input
// the engine refused for naming another account.
func TestAnotherAccountsSnapshotNeitherPagesNorEndsAPage(t *testing.T) {
	s := newStream(t)
	s.fullSnapshot("other", 0, event.BrokerComponentOpenOrders)
	if got := unreadablePages(t, s); len(got) != 0 {
		t.Fatalf("pages = %+v, want none", got)
	}
	s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders)
	s.fullSnapshot("other", 2)
	if got := unreadablePages(t, s); len(got) != 1 || got[0].History {
		t.Errorf("pages = %+v, want one standing", got)
	}
}

// TestASnapshotOutOfTimeOrderMayPageButNeverEndsAPage: the reporter cannot
// tell which of two snapshots the engine refused, so one no later than the
// last still pages for what it misses, and never ends a page (ADR 0019,
// "Alerting": fail toward telling a person).
func TestASnapshotOutOfTimeOrderMayPageButNeverEndsAPage(t *testing.T) {
	for _, n := range []int{1, 0} {
		s := newStream(t)
		s.fullSnapshot("joint", 1)
		s.fullSnapshot("joint", n, event.BrokerComponentOpenOrders)
		if got := unreadablePages(t, s); len(got) != 1 || got[0].History {
			t.Fatalf("session %d after 1: pages = %+v, want one standing", n, got)
		}
		s.fullSnapshot("joint", 1)
		if got := unreadablePages(t, s); len(got) != 1 || got[0].History {
			t.Errorf("a snapshot out of order ended the page: %+v", got)
		}
		s.fullSnapshot("joint", 2)
		if got := unreadablePages(t, s); len(got) != 1 || !got[0].History {
			t.Errorf("pages = %+v, want it ended by a later snapshot", got)
		}
	}
}

// TestALateMissAfterThePageEndedIsANewPage: a snapshot that misses a value
// whose page has ended pages anew under its own key, even when it is no later
// than the reading that ended it, so a channel that took the first page is
// told again. Another late miss while the value is open adds nothing.
func TestALateMissAfterThePageEndedIsANewPage(t *testing.T) {
	const net, orders = event.BrokerComponentNetLiquidation, event.BrokerComponentOpenOrders
	for _, c := range []struct {
		name        string
		first, late []string
		title       string
	}{
		{"one value", []string{orders}, []string{orders}, "joint: broker snapshot could not read open orders"},
		{"one of two values", []string{net, orders}, []string{net}, "joint: broker snapshot could not read net liquidation"},
		{"both values", []string{net, orders}, []string{net, orders}, "joint: broker snapshot could not read net liquidation, open orders"},
	} {
		for _, late := range []int{1, 2, 3} {
			t.Run(fmt.Sprintf("%s, late session %d", c.name, late), func(t *testing.T) {
				s := newStream(t)
				s.fullSnapshot("joint", 1, c.first...)
				s.fullSnapshot("joint", 3)
				ended := unreadablePages(t, s)
				s.fullSnapshot("joint", late, c.late...)
				got := unreadablePages(t, s)
				if len(got) != 2 || got[0] != ended[0] || !got[0].History || got[1].History || !got[1].Standing || got[1].Key == got[0].Key || got[1].Title != c.title {
					t.Fatalf("pages = %+v, want the ended page unchanged and a new one standing", got)
				}
				s.fullSnapshot("joint", late, c.late...)
				if again := unreadablePages(t, s); !slices.Equal(again, got) {
					t.Errorf("a further late miss changed the pages: %+v", again)
				}
				s.fullSnapshot("joint", 4)
				if got = unreadablePages(t, s); len(got) != 2 || !got[1].History {
					t.Errorf("pages = %+v, want both ended", got)
				}
			})
		}
	}
}

// TestEverySnapshotVersionPagesAndEnds: the versions the adapter writes, read
// as of the close or at the read time and with fractional quantities, page
// and end a page as version 1 does.
func TestEverySnapshotVersionPagesAndEnds(t *testing.T) {
	for _, c := range []struct {
		name    string
		version uint32
		scale   int64
		close   bool
	}{
		{"version 2 at its read time", event.BrokerSnapshotReadAtVersion, 0, false},
		{"version 2 as of the close", event.BrokerSnapshotReadAtVersion, 0, true},
		{"fractional at its read time", event.BrokerSnapshotFractionalVersion, event.FractionalQuantityScale, false},
		{"fractional as of the close", event.BrokerSnapshotFractionalVersion, event.FractionalQuantityScale, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStream(t)
			add := func(n int, net float64, unread ...string) {
				p := event.BrokerSnapshotPayload{QuantityScale: c.scale, AccountID: "joint", AsOf: day(n), ReadAt: day(n), NetLiquidation: net, ReadNetLiquidation: net,
					ExcessLiquidity: 6000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: unread}
				if c.close {
					p.AsOfClose, p.ReadAt = true, day(n).Add(time.Hour)
				} else {
					p.NotAsOfClose = "synthetic"
				}
				s.add(event.BrokerSnapshotEventType, c.version, fmt.Sprintf("broker:%d", n), p.ReadAt, p)
			}
			add(0, 0, event.BrokerComponentNetLiquidation)
			if got := unreadablePages(t, s); len(got) != 1 || got[0].History {
				t.Fatalf("pages = %+v, want one standing", got)
			}
			add(1, 10000)
			if got := unreadablePages(t, s); len(got) != 1 || !got[0].History {
				t.Errorf("pages = %+v, want it ended", got)
			}
		})
	}
}

// TestAnIRAIsNotPagedForExcessLiquidity: an IRA has no margin alarm (ADR
// 0026, point 6), so Excess Liquidity alone pages nothing for it; its open
// orders and net liquidation page, with no word of the margin account's sale
// or alarm.
func TestAnIRAIsNotPagedForExcessLiquidity(t *testing.T) {
	s := newIRAStream(t)
	s.fullSnapshot(iraInstance, 60, event.BrokerComponentExcessLiquidity)
	if got := unreadablePages(t, s); len(got) != 0 {
		t.Fatalf("pages = %+v, want none", got)
	}
	s.fullSnapshot(iraInstance, 61, event.BrokerComponentExcessLiquidity, event.BrokerComponentNetLiquidation, event.BrokerComponentOpenOrders)
	got := unreadablePages(t, s)
	if len(got) != 1 || got[0].Title != iraInstance+": broker snapshot could not read net liquidation, open orders" {
		t.Fatalf("pages = %+v, want one for net liquidation and open orders", got)
	}
	for _, word := range []string{"98%", "margin", "boost"} {
		if strings.Contains(strings.ToLower(got[0].Body), word) {
			t.Errorf("the IRA's page says %q: %s", word, got[0].Body)
		}
	}
}

// TestAnUnreadableSnapshotPageIsNamedNeverHeld: no maintenance window holds
// it, and no later edit to the held list can.
func TestAnUnreadableSnapshotPageIsNamedNeverHeld(t *testing.T) {
	if !slices.Contains(report.NeverHeld, kindSnapshotUnreadable) {
		t.Errorf("%s is not in NeverHeld", kindSnapshotUnreadable)
	}
}

// snapshotMarks are the engine's marks a broker snapshot can carry from
// target-weight rules 1.46.0 (event.RecordsRefusal): a refusal, a processing
// failure, and one at a version this build does not read (damaged).
var snapshotMarks = []string{"input-refused", "processing-failed", "damaged"}

// markSnapshot journals the engine's mark how beside the latest record, a
// broker snapshot (journal.Refusals).
func (s *stream) markSnapshot(how string) {
	s.t.Helper()
	in := s.out[len(s.out)-1]
	var payload any = event.InputRefusedPayload{InputID: in.ID, InputType: event.BrokerSnapshotEventType, Reason: "synthetic refusal"}
	version := event.InputRefusedSchemaVersion
	switch how {
	case "processing-failed":
		version = event.InputProcessingFailedVersion
		payload = event.InputProcessingFailedPayload{InputID: in.ID, InputType: event.BrokerSnapshotEventType, Outcome: event.OutcomeProcessingFailed, Reason: "failed after"}
	case "damaged":
		version = event.InputRefusedSchemaVersion + 7
	}
	s.add(event.InputRefusedEventType, version, "input-refused:"+in.ID, in.EventTime, payload)
}

// pagesOnEveryPath are the stream's alerts of kind from the envelope-only
// reader, the reporter and the dashboard, by path. The reporter may refuse a
// journal with a damaged mark, which withdraws no page (fail closed).
func pagesOnEveryPath(t *testing.T, s *stream, kind report.Kind) map[string][]report.Alert {
	t.Helper()
	instance := "boost"
	if _, strategy, err := report.AccountOf(s.out); err != nil {
		t.Fatal(err)
	} else if strategy == event.TargetWeightStrategyMomentum {
		instance = iraInstance
	}
	out := map[string][]report.Alert{}
	envelopes, err := report.Alerts(s.out, instance)
	if err != nil {
		t.Fatal(err)
	}
	out["envelopes"] = ofKind(envelopes, kind)
	if reporter, _, err := report.JournalAlerts(s.out, entriesOf(s), instance); err == nil {
		out["reporter"] = ofKind(reporter, kind)
	}
	dashboard, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), instance)
	if err != nil {
		t.Fatal(err)
	}
	out["dashboard"] = ofKind(dashboard, kind)
	return out
}

// TestARefusedLaterSnapshotEndsNoSnapshotPage: a later broker snapshot that
// reads everything but carries the engine's mark (refused, failed in
// processing, or damaged) ends neither the unread-record page nor a
// component page: the engine has stopped on it (ADR 0027;
// docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestARefusedLaterSnapshotEndsNoSnapshotPage(t *testing.T) {
	whole := event.BrokerSnapshotPayload{AccountID: "joint", AsOf: day(1), NetLiquidation: 10000, ExcessLiquidity: 6000,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	for _, page := range []struct {
		name string
		kind report.Kind
		open func(*stream)
	}{
		{"unread record", kindSnapshotRecordUnread, func(s *stream) {
			s.add(event.BrokerSnapshotEventType, 99, "broker:synthetic", day(1), whole)
		}},
		{"component page", kindSnapshotUnreadable, func(s *stream) { s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders) }},
	} {
		for _, how := range snapshotMarks {
			t.Run(page.name+"/"+how, func(t *testing.T) {
				s := newStream(t)
				s.fullSnapshot("joint", 0)
				page.open(s)
				s.fullSnapshot("joint", 2)
				s.markSnapshot(how)
				for path, got := range pagesOnEveryPath(t, s, page.kind) {
					checkSnapshotIncident(t, got, false)
					if len(got) != 1 || got[0].History || !got[0].Standing || strings.Contains(got[0].Body, "This has ended") {
						t.Errorf("%s: pages = %+v, want one still standing", path, got)
					}
				}
			})
		}
	}
}

// markOutside journals the engine's refusal mark after the latest record, a
// broker snapshot recorded after the snapshot named, so the mark sits in a
// following input's group. With no name, its input_id does not read.
func (s *stream) markOutside(named string) {
	s.t.Helper()
	in := s.out[len(s.out)-1]
	var payload any = event.InputRefusedPayload{InputID: named, InputType: event.BrokerSnapshotEventType, Reason: "synthetic refusal"}
	if named == "" {
		payload = map[string]any{"input_id": 7, "input_type": event.BrokerSnapshotEventType, "reason": "synthetic refusal"}
	}
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:outside:"+in.ID, in.EventTime, payload)
}

// TestAMarkOutsideItsGroupEndsNoSnapshotPage: on every path, a later broker
// snapshot ends neither a snapshot page nor a failed close-reading page when
// the log marks it from outside its own group, or when a mark in the log has
// an input ID that does not read: then no snapshot's refusal can be ruled
// out, so the page repeats rather than ends (ADR 0015, fail closed;
// docs/manual/alerts-and-dashboard.md, "What triggers an alert").
func TestAMarkOutsideItsGroupEndsNoSnapshotPage(t *testing.T) {
	for _, page := range []struct {
		name string
		kind report.Kind
		run  func(t *testing.T, unreadableID bool) *stream
	}{
		{"component page", kindSnapshotUnreadable, func(t *testing.T, unreadableID bool) *stream {
			s := newStream(t)
			s.fullSnapshot("joint", 0)
			s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders)
			s.fullSnapshot("joint", 2)
			later := s.out[len(s.out)-1].ID
			s.fullSnapshot("joint", 0)
			if unreadableID {
				later = ""
			}
			s.markOutside(later)
			return s
		}},
		{"close reading", kindCloseReadingFailed, func(t *testing.T, unreadableID bool) *stream {
			s := newIRAStream(t)
			s.batch(1, openOrder, "")
			s.reading("broker:next", "", day(2))
			s.reading("broker:old", "", day(0))
			later := "broker:next"
			if unreadableID {
				later = ""
			}
			s.markOutside(later)
			return s
		}},
	} {
		for name, unreadableID := range map[string]bool{"named later snapshot": false, "unreadable input ID": true} {
			t.Run(page.name+"/"+name, func(t *testing.T) {
				s := page.run(t, unreadableID)
				got := pagesOnEveryPath(t, s, page.kind)
				if _, ok := got["dashboard"]; !ok {
					t.Fatal("no dashboard path")
				}
				for path, pages := range got {
					if len(pages) != 1 || pages[0].History || pages[0].Ended || !pages[0].Standing || strings.Contains(pages[0].Body, "This has ended") {
						t.Errorf("%s: pages = %+v, want one still standing", path, pages)
					}
				}
			})
		}
	}
}
