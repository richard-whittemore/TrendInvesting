package risklimit_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// reading is a margin reading minutes after the fixture time, at excess of a
// net liquidation of 10,000.
func reading(minutes int, excess float64) event.MarginReadingPayload {
	return event.MarginReadingPayload{AccountID: "joint", AsOf: at.Add(time.Duration(minutes) * time.Minute), Currency: "USD",
		NetLiquidation: 10000, ExcessLiquidity: excess}
}

func observeReading(t *testing.T, g *risklimit.Gate, id string, p event.MarginReadingPayload) risklimit.Observation {
	t.Helper()
	obs, err := g.ObserveMarginReading(id, p)
	if err != nil {
		t.Fatal(err)
	}
	if obs.Alarm != nil {
		if err := obs.Alarm.Validate(); err != nil {
			t.Fatalf("invalid alarm: %v", err)
		}
	}
	return obs
}

// TestAReadingIsJudgedByTheSnapshotsThresholds: the same levels at the same
// ratios as a broker snapshot's (ADR 0026, point 6), one alarm per change.
func TestAReadingIsJudgedByTheSnapshotsThresholds(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", broker(14700))
	for i, c := range []struct {
		excess, netLiquidation float64
		level, cause           string // empty: the level stands
	}{
		{4000, 10000, "", ""},
		{3999, 10000, event.MarginAlarmWarning, event.MarginAlarmCauseRatio},
		{2000, 10000, "", ""},
		{1999, 10000, event.MarginAlarmUrgent, event.MarginAlarmCauseRatio},
		{1, 10000, "", ""},
		{4000, 10000, event.MarginAlarmClear, event.MarginAlarmCauseRatio},
		{100, 0, event.MarginAlarmUrgent, event.MarginAlarmCauseNonPositive},
	} {
		p := reading(i+1, c.excess)
		p.NetLiquidation = c.netLiquidation
		id := "margin:" + string(rune('a'+i))
		obs := observeReading(t, g, id, p)
		if c.level == "" {
			if obs.Alarm != nil || obs.Urgent {
				t.Errorf("reading %d: %+v, want the level to stand", i, obs)
			}
			continue
		}
		if obs.Alarm == nil || obs.Alarm.Level != c.level || obs.Alarm.Cause != c.cause || obs.Urgent != (c.level == event.MarginAlarmUrgent) {
			t.Fatalf("reading %d: %+v, want %s by %s", i, obs, c.level, c.cause)
		}
		if obs.AlarmID != "margin-alarm:joint:"+id || obs.Alarm.SnapshotID != id || !obs.Alarm.AsOf.Equal(p.AsOf) || !obs.Alarm.LastReadingAt.Equal(p.AsOf) || obs.RetryExit {
			t.Errorf("reading %d: %+v %+v", i, obs, obs.Alarm)
		}
	}
}

// TestAReadingLeavesTheSnapshotAndTheStaleEpisode: a reading never becomes
// the latest broker snapshot and never ends the account's stale episode
// (ADR 0019, amendment of 2026-10-17, readings 1 and 10), and once the sale
// is withheld as stale no later reading decides it again: the next broker
// snapshot does.
func TestAReadingLeavesTheSnapshotAndTheStaleEpisode(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", boosted())
	if obs := observeReading(t, g, "margin:60", reading(60, 1000)); !obs.Urgent {
		t.Fatalf("urgent: %+v", obs)
	}
	s, ok, err := g.Sale(event.SaleTriggerMarginUrgent, "SPY", at.Add(time.Hour), 0.98, 0.05)
	if err != nil || !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldStaleBrokerSnapshot || s.Withheld.SnapshotID != "broker:0" || !s.Withheld.Alert {
		t.Fatalf("sale: %+v %v %v, want it withheld as stale against the last broker snapshot", s.Withheld, ok, err)
	}
	if obs := observeReading(t, g, "margin:65", reading(65, 900)); obs.Alarm != nil || obs.Urgent || obs.RetryExit || len(obs.Lapsed) != 0 {
		t.Errorf("still urgent: %+v, want nothing decided from a reading", obs)
	}
	if !g.StaleEpisodeOpen() {
		t.Error("a reading ended the stale episode")
	}
	fresh := boosted()
	fresh.AsOf, fresh.ExcessLiquidity = at.Add(70*time.Minute), 1000
	if obs := observe(t, g, "broker:70", fresh); obs.Alarm != nil || !obs.Urgent {
		t.Fatalf("the next snapshot: %+v, want the sale decided again", obs)
	}
	if s, ok := requestSale(t, g, event.SaleTriggerMarginUrgent); !ok || s.Order == nil || s.Order.Sale.SnapshotID != "broker:70" || s.Order.Tag != "margin-alarm:joint:margin:60" {
		t.Errorf("sale: %+v, want the alarm's one sale sized from broker:70", s)
	}
}

// TestAReadingThatClearsTheAlarmLapsesItsWithheldSale: what fired the sale
// is over, so it lapses with its attempt unspent (ADR 0019, amendment of
// 2026-10-17, reading 1, "Lapse"), naming the margin reading.
func TestAReadingThatClearsTheAlarmLapsesItsWithheldSale(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	observe(t, g, "broker:0", boosted())
	observeReading(t, g, "margin:60", reading(60, 1000))
	if s, _, err := g.Sale(event.SaleTriggerMarginUrgent, "SPY", at.Add(time.Hour), 0.98, 0.05); err != nil || s.Withheld == nil {
		t.Fatalf("setup: %+v %v", s, err)
	}
	obs := observeReading(t, g, "margin:65", reading(65, 5000))
	if len(obs.Lapsed) != 1 || obs.Lapsed[0].Reason != event.SaleWithheldLapsed || !strings.Contains(obs.Lapsed[0].Detail, "margin reading margin:65 finds the margin alarm clear") {
		t.Fatalf("lapsed: %+v", obs.Lapsed)
	}
}

// TestASnapshotReadBeforeTheLastReadingLeavesTheLevel: a broker snapshot
// is compared with the last margin reading by when it was read, not by its
// stamp, so one read earlier leaves the level and one read later, though
// stamped at an earlier close, moves it.
func TestASnapshotReadBeforeTheLastReadingLeavesTheLevel(t *testing.T) {
	asOfClose := func(asOf, readAt int, excess float64) event.BrokerSnapshotPayload {
		s := broker(14700)
		s.AsOf, s.ReadAt, s.AsOfClose = at.Add(time.Duration(asOf)*time.Minute), at.Add(time.Duration(readAt)*time.Minute), true
		s.ReadNetLiquidation, s.ExcessLiquidity = s.NetLiquidation, excess
		return s
	}
	for _, c := range []struct {
		name         string
		asOf, readAt int
		clears       bool
	}{{"read before the reading", 10, 59, false}, {"read in the reading's second", 10, 60, true}, {"read after the reading", 10, 61, true}} {
		g := gate(t, limits(), event.TradingModeDryRun)
		observe(t, g, "broker:0", broker(14700))
		observeReading(t, g, "margin:60", reading(60, 1000))
		s := asOfClose(c.asOf, c.readAt, 6000)
		if urgent, exit, err := g.BrokerFires("broker:10", s); err != nil || urgent || exit {
			t.Errorf("%s: BrokerFires %v %v %v", c.name, urgent, exit, err)
		}
		if obs := observe(t, g, "broker:10", s); (obs.Alarm != nil) != c.clears {
			t.Errorf("%s: %+v, want cleared %v", c.name, obs.Alarm, c.clears)
		}
		// The snapshot is the latest either way.
		if _, err := g.ObserveBroker("broker:5", asOfClose(5, 62, 6000)); err == nil || !strings.Contains(err.Error(), "does not follow") {
			t.Errorf("%s: an earlier snapshot after it: %v", c.name, err)
		}
	}
}

// TestAReadingStartsTheNoReadingClock: an intraday reading is a reading, so
// the no-reading rule of a later snapshot counts from it (ADR 0026, point 6)
// and a snapshot stamped earlier never moves that clock back.
func TestAReadingStartsTheNoReadingClock(t *testing.T) {
	blind := func(minutes int) event.BrokerSnapshotPayload {
		s := broker(14700)
		s.AsOf, s.Unreadable, s.ExcessLiquidity = at.Add(time.Duration(minutes)*time.Minute), []string{event.BrokerComponentExcessLiquidity}, 0
		return s
	}
	g := gate(t, limits(), event.TradingModeDryRun)
	observeReading(t, g, "margin:0", reading(0, 6000)) // before the run's first snapshot
	if obs := observe(t, g, "broker:29", blind(29)); obs.Alarm != nil {
		t.Errorf("29 minutes after the reading: %+v", obs.Alarm)
	}
	observeReading(t, g, "margin:40", reading(40, 6000))
	late := broker(14700)
	late.AsOf, late.ReadAt, late.AsOfClose, late.ReadNetLiquidation = at.Add(35*time.Minute), at.Add(45*time.Minute), true, late.NetLiquidation
	observe(t, g, "broker:35", late)
	if obs := observe(t, g, "broker:69", blind(69)); obs.Alarm != nil {
		t.Errorf("29 minutes after the last reading: %+v", obs.Alarm)
	}
	if obs := observe(t, g, "broker:70", blind(70)); obs.Alarm == nil || obs.Alarm.Cause != event.MarginAlarmCauseNoReading || !obs.Alarm.LastReadingAt.Equal(at.Add(40*time.Minute)) {
		t.Errorf("30 minutes after it: %+v", obs.Alarm)
	}
	// With no snapshot yet, the first one's clock is the reading's.
	g = gate(t, limits(), event.TradingModeDryRun)
	observeReading(t, g, "margin:0", reading(0, 6000))
	if obs := observe(t, g, "broker:30", blind(30)); obs.Alarm == nil || !obs.Alarm.LastReadingSet {
		t.Errorf("30 minutes after the only reading: %+v", obs.Alarm)
	}
}

// TestAReadingTheGateRefusesChangesNothing: one that is invalid, unnamed,
// another account's, an IRA's or not later than the last reading, whichever
// record gave it, is refused, and the alarm stands.
func TestAReadingTheGateRefusesChangesNothing(t *testing.T) {
	g := gate(t, limits(), event.TradingModeDryRun)
	closeRead := broker(14700)
	closeRead.ReadAt, closeRead.AsOfClose, closeRead.ReadNetLiquidation = at.Add(10*time.Minute), true, closeRead.NetLiquidation
	observe(t, g, "broker:0", closeRead)
	other := reading(11, 1000)
	other.AccountID = "ira"
	invalid := reading(11, 1000)
	invalid.Currency = "EUR"
	for _, c := range []struct {
		name, id, want string
		p              event.MarginReadingPayload
	}{
		{"invalid", "margin:11", "currency", invalid},
		{"unnamed", "", "envelope ID", reading(11, 1000)},
		{"another account's", "margin:11", `"ira"`, other},
		{"not later than the snapshot's read", "margin:10", "does not follow the last reading", reading(10, 1000)},
	} {
		if _, err := g.ObserveMarginReading(c.id, c.p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want a refusal naming %q", c.name, err, c.want)
		}
		if _, err := g.MarginReadingFires(c.id, c.p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: MarginReadingFires %v, want the same refusal", c.name, err)
		}
	}
	observeReading(t, g, "margin:20", reading(20, 6000))
	if _, err := g.ObserveMarginReading("margin:20b", reading(20, 1000)); err == nil {
		t.Error("a second reading of the same time was read")
	}
	if urgent, err := g.MarginReadingFires("margin:21", reading(21, 1000)); err != nil || !urgent {
		t.Errorf("MarginReadingFires: %v %v, want the urgent sale", urgent, err)
	}
	if obs := observeReading(t, g, "margin:21", reading(21, 1000)); !obs.Urgent || obs.Alarm == nil {
		t.Errorf("after MarginReadingFires: %+v, want the alarm still to come", obs)
	}
	if urgent, err := g.MarginReadingFires("margin:22", reading(22, 1000)); err != nil || urgent {
		t.Errorf("the level stands: %v %v, want nothing fired", urgent, err)
	}
	if _, err := iraGate(t, 0).ObserveMarginReading("margin:1", reading(1, 6000)); err == nil || !strings.Contains(err.Error(), "no margin alarm") {
		t.Errorf("an IRA: %v, want it refused", err)
	}
}
