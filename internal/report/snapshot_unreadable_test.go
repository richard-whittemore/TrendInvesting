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
	if got := unreadablePages(t, s); len(got) != 1 || got[0].History {
		t.Fatalf("pages = %+v, want one standing", got)
	}
	s.fullSnapshot("joint", 2)
	if got := unreadablePages(t, s); len(got) != 1 || !got[0].History {
		t.Errorf("pages = %+v, want it ended", got)
	}
}

// TestASnapshotTheEngineRefusesNeitherPagesNorEndsAPage: the log keeps an
// input the engine refused, and one for another account or no later than the
// last snapshot is never the account's latest.
func TestASnapshotTheEngineRefusesNeitherPagesNorEndsAPage(t *testing.T) {
	s := newStream(t)
	s.fullSnapshot("other", 0, event.BrokerComponentOpenOrders)
	s.fullSnapshot("joint", 1)
	s.fullSnapshot("joint", 1, event.BrokerComponentOpenOrders)
	if got := unreadablePages(t, s); len(got) != 0 {
		t.Fatalf("pages = %+v, want none", got)
	}
	s.fullSnapshot("joint", 3, event.BrokerComponentOpenOrders)
	s.fullSnapshot("other", 4)
	s.fullSnapshot("joint", 2)
	if got := unreadablePages(t, s); len(got) != 1 || got[0].History {
		t.Errorf("pages = %+v, want one standing", got)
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
