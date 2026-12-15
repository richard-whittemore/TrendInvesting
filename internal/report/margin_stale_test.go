package report_test

import (
	"errors"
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

// TestNoExcessLiquidityReadingForTheStalePeriodPages: with broker snapshots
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
