package report_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// open is a moment of the session of 2024-01-02, 10:00 New York time, plus
// minutes.
func open(minutes int) time.Time {
	return time.Date(2024, time.January, 2, 15, minutes, 0, 0, time.UTC)
}

// reading records a broker snapshot at at; unread names the components IBKR
// could not read.
func (s *stream) reading(id string, at time.Time, unread ...string) {
	p := event.BrokerSnapshotPayload{AccountID: s.accountID(), AsOf: at, NetLiquidation: 10000, ExcessLiquidity: 6000, MarketOpen: true,
		Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}, Unreadable: unread}
	if len(unread) > 0 {
		p.NetLiquidation, p.ExcessLiquidity = 0, 0
	}
	s.add(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, id, at, p)
}

// earlyStream is newStream with its configuration recorded before the
// session of open.
func earlyStream(t *testing.T) *stream {
	s := &stream{t: t, account: "joint"}
	l := event.MarginLimits{MaxExposure: 1.5, MaxOrdersPerDecision: 1, MaxOrderFraction: 1, PriceBand: 0.05, ExcessLiquidityWarning: 0.4, ExcessLiquidityUrgent: 0.2, ExcessLiquidityStaleMinutes: 30}
	s.add(event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", open(-120),
		event.TargetWeightConfigurationPayload{StrategyID: event.TargetWeightStrategyBoost, AccountID: "joint", Mode: event.TradingModeDryRun, Adapter: event.AdapterIBKR, Boost: event.BoostConfiguration{InstrumentID: "SPY", InvestedFraction: 0.98, BoostSize: 1.5, RSIPeriod: 2, RSIEntry: 10, TrendDays: 200, ExitSMA: 5, WarmUpStart: "2024-01-02"},
			Limits: l, Execution: event.ExecutionConfiguration{MaxSnapshotAge: 30}})
	return s
}

// adapterRecord adds the record the IBKR adapter's own test data file name
// holds, for this stream's account, with the times in stamps in place of its
// own.
func (s *stream) adapterRecord(name, eventType string, version uint32, id string, at time.Time, stamps map[string]time.Time) {
	s.t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", name))
	if err != nil {
		s.t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		s.t.Fatal(err)
	}
	p["account_id"] = s.accountID()
	for field, stamp := range stamps {
		p[field] = stamp.Format(time.RFC3339)
	}
	s.add(eventType, version, id, at, p)
}

// closeSnapshot adds the one full broker snapshot the adapter sends for a
// session: stamped as of its close and read ten minutes after it.
func (s *stream) closeSnapshot(id string, closed time.Time) {
	read := closed.Add(10 * time.Minute)
	s.adapterRecord("broker_snapshot_close.json", event.BrokerSnapshotEventType, event.BrokerSnapshotReadAtVersion, id, read,
		map[string]time.Time{"as_of": closed, "read_at": read})
}

// marginReading adds the adapter's intraday reading taken at at.
func (s *stream) marginReading(at time.Time) {
	s.adapterRecord("margin_reading.json", event.MarginReadingEventType, event.MarginReadingSchemaVersion, "margin:"+at.Format(time.RFC3339), at,
		map[string]time.Time{"as_of": at})
}

// TestAHealthyDayOfTheAdapterNeverPages: with the journal as the IBKR
// adapter writes it, the last close's full snapshot, a margin reading every
// 5 minutes from the open up to and not including the close, and the next
// full snapshot after it (ADR 0026, note of 2026-12-15), no firing of the
// reporter pages, on a full day or an early close.
func TestAHealthyDayOfTheAdapterNeverPages(t *testing.T) {
	for _, day := range []struct {
		name                      string
		lastClose, opened, closed time.Time
	}{
		{"full day", open(360), open(-30).AddDate(0, 0, 1), open(360).AddDate(0, 0, 1)},
		{"early close", time.Date(2024, time.July, 2, 20, 0, 0, 0, time.UTC), time.Date(2024, time.July, 3, 13, 30, 0, 0, time.UTC), time.Date(2024, time.July, 3, 17, 0, 0, 0, time.UTC)},
	} {
		t.Run(day.name, func(t *testing.T) {
			s := earlyStream(t)
			s.closeSnapshot("broker:1", day.lastClose)
			for at := day.opened.Add(-time.Hour); at.Before(day.closed.Add(2 * time.Hour)); at = at.Add(time.Minute) {
				if !at.Before(day.opened) && at.Before(day.closed) && at.Sub(day.opened)%(5*time.Minute) == 0 {
					s.marginReading(at)
				}
				if at.Equal(day.closed.Add(10 * time.Minute)) {
					s.closeSnapshot("broker:2", day.closed)
				}
				if a, stale, err := report.MarginReadingStaleAlert(s.out, "boost", at); err != nil || stale {
					t.Fatalf("at %s: stale=%v err=%v %s", at, stale, err, a.Body)
				}
			}
		})
	}
}

// TestMarginReadingsThatStopPage: the stale period counts from the last
// margin reading, and one this build cannot read does not count.
func TestMarginReadingsThatStopPage(t *testing.T) {
	s := earlyStream(t)
	s.closeSnapshot("broker:1", open(360).AddDate(0, 0, -4))
	s.marginReading(open(0))
	s.marginReading(open(5))
	s.marginReading(open(10))
	s.out[len(s.out)-1].SchemaVersion = 9999
	if _, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(34)); err != nil || stale {
		t.Fatalf("29 minutes after the last reading: stale=%v err=%v", stale, err)
	}
	a, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(35))
	if err != nil || !stale {
		t.Fatalf("30 minutes after the last reading: stale=%v err=%v, want a page", stale, err)
	}
	for _, want := range []string{"2024-01-02T15:05:00Z", "margin reading"} {
		if !strings.Contains(a.Body, want) {
			t.Errorf("the page lacks %q: %q", want, a.Body)
		}
	}
}

// TestAReadingStampedAfterNowIsNotCounted: fail closed. A reading of either
// type stamped later than the reporter's clock is no evidence of a live
// feed, so it neither silences the page nor hides the last reading before
// it.
func TestAReadingStampedAfterNowIsNotCounted(t *testing.T) {
	for name, add := range map[string]func(*stream){
		"broker snapshot": func(s *stream) { s.reading("broker:ahead", open(24*60)) },
		"margin reading":  func(s *stream) { s.marginReading(open(24 * 60)) },
	} {
		t.Run(name, func(t *testing.T) {
			s := earlyStream(t)
			s.marginReading(open(0))
			add(s)
			if _, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(29)); err != nil || stale {
				t.Fatalf("29 minutes after the last reading: stale=%v err=%v", stale, err)
			}
			a, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(30))
			if err != nil || !stale || !strings.Contains(a.Body, "2024-01-02T15:00:00Z") {
				t.Fatalf("30 minutes after the last reading: stale=%v err=%v body=%q, want a page", stale, err, a.Body)
			}
		})
	}
}

// TestNoExcessLiquidityReadingForTheStalePeriodPages: with every reading
// stopped, the reporter's timer pages once the journal's last Excess
// Liquidity reading is ExcessLiquidityStaleMinutes old while the NYSE market
// is open (ADR 0026, point 6: no reading for 30 minutes while the market is
// open is urgent). A snapshot that carries no reading does not reset the
// clock; outside market hours nothing pages; a fresh reading ends the
// episode, and the next is a new incident under a new key.
func TestNoExcessLiquidityReadingForTheStalePeriodPages(t *testing.T) {
	s := earlyStream(t)
	s.reading("broker:1", open(0))
	s.reading("broker:2", open(20), event.BrokerComponentExcessLiquidity)

	if _, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(29)); err != nil || stale {
		t.Fatalf("29 minutes after the reading: stale=%v err=%v, want no page", stale, err)
	}
	a, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(30))
	if err != nil || !stale {
		t.Fatalf("30 minutes after the reading: stale=%v err=%v, want a page", stale, err)
	}
	if a.Kind != report.KindMarginReadingStale || a.Severity != report.Urgent || a.AccountID != "boost" || a.Class(true) != report.CapitalSafety {
		t.Fatalf("page = %+v", a)
	}
	for _, want := range []string{"2024-01-02T15:00:00Z", "30 minutes", "broker snapshot"} {
		if !strings.Contains(a.Body, want) {
			t.Errorf("the page lacks %q: %q", want, a.Body)
		}
	}
	later, _, _ := report.MarginReadingStaleAlert(s.out, "boost", open(90))
	if later.Key != a.Key {
		t.Fatalf("one stale episode is one incident: keys %q and %q", a.Key, later.Key)
	}

	// After the close (16:00 New York) and on a weekend nothing pages.
	for _, at := range []time.Time{open(360), time.Date(2024, time.January, 6, 15, 0, 0, 0, time.UTC)} {
		if _, stale, err := report.MarginReadingStaleAlert(s.out, "boost", at); err != nil || stale {
			t.Fatalf("at %s, market closed: stale=%v err=%v", at, stale, err)
		}
	}

	// Yesterday's last reading counts from today's open, not overnight.
	nextDay := func(minutes int) time.Time { return open(minutes).AddDate(0, 0, 1) }
	if _, stale, _ := report.MarginReadingStaleAlert(s.out, "boost", nextDay(-16)); stale {
		t.Fatal("15 minutes into the next session must not page")
	}
	if _, stale, _ := report.MarginReadingStaleAlert(s.out, "boost", nextDay(0)); !stale {
		t.Fatal("30 minutes into the next session with no reading must page")
	}

	s.reading("broker:3", open(100))
	if _, stale, _ := report.MarginReadingStaleAlert(s.out, "boost", open(110)); stale {
		t.Fatal("a fresh reading must end the episode")
	}
	next, stale, _ := report.MarginReadingStaleAlert(s.out, "boost", open(130))
	if !stale || next.Key == a.Key {
		t.Fatalf("the next episode must be a new incident: stale=%v key %q (first %q)", stale, next.Key, a.Key)
	}
}

// TestNoBrokerSnapshotAtAllPages: fail closed. A run with no broker
// snapshot in its journal has given no reading at all, so the stale period
// counts from the session's open (9:30 New York), as it does after an
// overnight gap: the market was not open before it.
func TestNoBrokerSnapshotAtAllPages(t *testing.T) {
	s := earlyStream(t)
	if _, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(-1)); err != nil || stale {
		t.Fatalf("29 minutes into the session: stale=%v err=%v", stale, err)
	}
	a, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(0))
	if err != nil || !stale || !strings.Contains(a.Body, "no Excess Liquidity reading") {
		t.Fatalf("no snapshot at all during market hours: %+v stale=%v err=%v", a, stale, err)
	}
}

// TestAnAccountWithoutAMarginCushionNeverPages: an IRA has no margin alarm
// (ADR 0026, point 6), so a stopped feed raises no such page.
func TestAnAccountWithoutAMarginCushionNeverPages(t *testing.T) {
	s := newIRAStream(t)
	if _, stale, err := report.MarginReadingStaleAlert(s.out, "ira", open(200)); err != nil || stale {
		t.Fatalf("stale=%v err=%v", stale, err)
	}
}

// TestTheStaleCheckRefusesWhatItCannotRead: a journal with no configuration
// and a time the calendar does not cover are errors, never silence.
func TestTheStaleCheckRefusesWhatItCannotRead(t *testing.T) {
	if _, _, err := report.MarginReadingStaleAlert(nil, "boost", open(0)); err == nil {
		t.Fatal("no configuration: want an error")
	}
	s := earlyStream(t)
	if _, _, err := report.MarginReadingStaleAlert(s.out, "boost", time.Date(2040, time.January, 3, 15, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("outside the calendar: want an error")
	}
}

// TestAnUncheckedStaleReadingPages: the notice that the check could not run
// is urgent, so a fault never silences the page.
func TestAnUncheckedStaleReadingPages(t *testing.T) {
	a := report.MarginReadingUncheckedAlert("boost", errors.New("outside the calendar"), open(0))
	if a.Severity != report.Urgent || a.Class(false) != report.CapitalSafety || !strings.Contains(a.Body, "outside the calendar") {
		t.Fatalf("notice = %+v", a)
	}
	// The check fails on the calendar or on the configuration, so the
	// instruction names both and sends the reader to the reason.
	do := report.WhatToDo(a.Title)
	for _, want := range []string{"Read the reason", "calendar", "configuration"} {
		if !strings.Contains(do, want) {
			t.Errorf("the what-to-do lacks %q: %q", want, do)
		}
	}
}

// TestTheFirstConfigurationSetsTheStalePeriod: the journal's first
// configuration names the account and its limits, as AccountOf reads it, so
// a later configuration record does not change the stale period.
func TestTheFirstConfigurationSetsTheStalePeriod(t *testing.T) {
	s := earlyStream(t)
	l := event.MarginLimits{MaxExposure: 1.5, MaxOrdersPerDecision: 1, MaxOrderFraction: 1, PriceBand: 0.05, ExcessLiquidityWarning: 0.4, ExcessLiquidityUrgent: 0.2, ExcessLiquidityStaleMinutes: 5}
	s.add(event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration:2", open(-60),
		event.TargetWeightConfigurationPayload{StrategyID: event.TargetWeightStrategyBoost, AccountID: "joint", Mode: event.TradingModeDryRun, Adapter: event.AdapterIBKR, Boost: event.BoostConfiguration{InstrumentID: "SPY", InvestedFraction: 0.98, BoostSize: 1.5, RSIPeriod: 2, RSIEntry: 10, TrendDays: 200, ExitSMA: 5, WarmUpStart: "2024-01-02"},
			Limits: l, Execution: event.ExecutionConfiguration{MaxSnapshotAge: 30}})
	s.reading("broker:1", open(0))
	if _, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(10)); err != nil || stale {
		t.Fatalf("10 minutes after the reading under the first configuration's 30: stale=%v err=%v", stale, err)
	}
	a, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(30))
	if err != nil || !stale || !strings.Contains(a.Title, "30 minutes") {
		t.Fatalf("30 minutes after the reading: %+v stale=%v err=%v", a, stale, err)
	}
}

// TestAnUnreadableConfigurationIsAnError: fail closed. A configuration at a
// schema version this build does not read is refused (ADR 0015), never taken
// as an account with no margin alarm.
func TestAnUnreadableConfigurationIsAnError(t *testing.T) {
	s := earlyStream(t)
	s.out[0].SchemaVersion = 9999
	if _, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(0)); err == nil || stale {
		t.Fatalf("unreadable configuration: stale=%v err=%v, want an error", stale, err)
	}
}

// TestAnUnreadableSnapshotIsNoReading: a broker snapshot this build cannot
// read is passed over, as Alerts passes it over, so it does not reset the
// stale clock and the page still fires.
func TestAnUnreadableSnapshotIsNoReading(t *testing.T) {
	s := earlyStream(t)
	s.reading("broker:1", open(0))
	s.reading("broker:2", open(20))
	s.out[len(s.out)-1].SchemaVersion = 9999
	a, stale, err := report.MarginReadingStaleAlert(s.out, "boost", open(30))
	if err != nil || !stale || !strings.Contains(a.Body, "2024-01-02T15:00:00Z") {
		t.Fatalf("an unreadable snapshot must not count as a reading: %+v stale=%v err=%v", a, stale, err)
	}
}
