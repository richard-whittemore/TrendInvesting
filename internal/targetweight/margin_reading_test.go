package targetweight_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// marginReading is a reading at at with Excess Liquidity at share of a net
// liquidation of 4,000.
func marginReading(at time.Time, share float64) event.MarginReadingPayload {
	return event.MarginReadingPayload{AccountID: "joint", AsOf: at, Currency: "USD", NetLiquidation: 4000, ExcessLiquidity: share * 4000}
}

func (s *stream) marginReading(t *testing.T, id string, p event.MarginReadingPayload) event.Envelope {
	t.Helper()
	return s.envelope(t, event.MarginReadingEventType, event.MarginReadingSchemaVersion, id, p.AsOf, p)
}

// borrowing is IBKR's view at at of an account holding 60 SPY at 100 with
// 2,000 borrowed: net liquidation 4,000, so the sale back to 98% keeps 40
// and sells 20.
func borrowing(at time.Time) event.BrokerSnapshotPayload {
	return (&account{cash: -2000, held: 60}).broker(at, 100)
}

func (s *stream) broker(t *testing.T, id string, b event.BrokerSnapshotPayload) event.Envelope {
	t.Helper()
	version := event.BrokerSnapshotSchemaVersion
	if !b.ReadAt.IsZero() {
		version = event.BrokerSnapshotReadAtVersion
	}
	return s.envelope(t, event.BrokerSnapshotEventType, version, id, b.AsOf, b)
}

// sessionReadings is the intraday readings of session i, at 5-minute steps from its
// open, at shares.
func sessionReadings(i int, shares ...float64) []event.MarginReadingPayload {
	var out []event.MarginReadingPayload
	for k, share := range shares {
		out = append(out, marginReading(sessionEnd(i).Add(-390*time.Minute+time.Duration(5*k)*time.Minute), share))
	}
	return out
}

// TestAReadingMovesOnlyTheMarginAlarm: a run given intraday margin readings
// makes every decision, order and release the same run makes without them,
// but for the alarm's own records (ADR 0026, point 6, note of 2026-12-15).
func TestAReadingMovesOnlyTheMarginAlarm(t *testing.T) {
	readings := map[int][]event.MarginReadingPayload{}
	for i := 1; i < 28; i++ {
		readings[i] = sessionReadings(i, 0.6, 0.3, 0.5)
	}
	without := simulate(t, options{brokers: true})
	with := simulate(t, options{brokers: true, readings: readings})
	if n := len(ofType(with.decisions, event.MarginAlarmEventType)); n != 2*27 {
		t.Fatalf("%d alarm records, want a warning and a clear each session", n)
	}
	var rest []event.Envelope
	for _, e := range with.decisions {
		if e.Type != event.MarginAlarmEventType {
			rest = append(rest, e)
		}
	}
	if len(released(t, rest)) == 0 || len(rest) != len(without.decisions) {
		t.Fatalf("%d decisions beside the alarm, want %d", len(rest), len(without.decisions))
	}
	for i, want := range without.decisions {
		if got := rest[i]; got.ID != want.ID || got.Type != want.Type || !bytes.Equal(got.Payload, want.Payload) {
			t.Fatalf("decision %d differs:\n with    %s %s\n without %s %s", i, got.ID, got.Payload, want.ID, want.Payload)
		}
	}
}

// TestIntradayReadingsCrossEachThreshold: warning below 40%, urgent below
// 20% or at a net liquidation of zero or less, clear again at 40% (ADR 0026,
// point 6), each change recorded once, at the reading's time and naming it.
func TestIntradayReadingsCrossEachThreshold(t *testing.T) {
	h, s := configured(t)
	mustApply(t, h, s.broker(t, "k0", borrowing(sessionEnd(0))))
	at := sessionEnd(1).Add(-390 * time.Minute)
	zero := marginReading(at, 0.6)
	zero.NetLiquidation = 0
	for i, c := range []struct {
		p            event.MarginReadingPayload
		level, cause string // empty: no record
	}{
		{marginReading(at, 0.6), "", ""},
		{marginReading(at, 0.399), event.MarginAlarmWarning, event.MarginAlarmCauseRatio},
		{marginReading(at, 0.4), event.MarginAlarmClear, event.MarginAlarmCauseRatio},
		{marginReading(at, 0.2), event.MarginAlarmWarning, event.MarginAlarmCauseRatio},
		{marginReading(at, 0.199), event.MarginAlarmUrgent, event.MarginAlarmCauseRatio},
		{marginReading(at, -0.1), "", ""},
		{marginReading(at, 0.5), event.MarginAlarmClear, event.MarginAlarmCauseRatio},
		{zero, event.MarginAlarmUrgent, event.MarginAlarmCauseNonPositive},
	} {
		c.p.AsOf = at.Add(time.Duration(5*i) * time.Minute)
		id := fmt.Sprintf("margin:%d", i)
		alarms := ofType(mustApply(t, h, s.marginReading(t, id, c.p)), event.MarginAlarmEventType)
		if c.level == "" {
			if len(alarms) != 0 {
				t.Errorf("reading %d: %s, want the level to stand", i, alarms[0].Payload)
			}
			continue
		}
		if len(alarms) != 1 {
			t.Fatalf("reading %d: %d alarm records, want %s", i, len(alarms), c.level)
		}
		var p event.MarginAlarmPayload
		decode(t, alarms[0], &p)
		if p.Level != c.level || p.Cause != c.cause || p.SnapshotID != id || !p.AsOf.Equal(c.p.AsOf) ||
			alarms[0].ID != "margin-alarm:joint:"+id || !alarms[0].EventTime.Equal(c.p.AsOf) || alarms[0].SchemaVersion != event.MarginAlarmSchemaVersion {
			t.Errorf("reading %d: %s at %s %+v, want %s by %s", i, alarms[0].ID, alarms[0].EventTime, p, c.level, c.cause)
		}
	}
	mustRefuse(t, h, s.envelope(t, event.MarginReadingEventType, 2, "margin:v2", at.Add(time.Hour), marginReading(at.Add(time.Hour), 0.6)), "schema version 2")
	mustRefuse(t, h, s.marginReading(t, "margin:old", marginReading(at, 0.6)), "does not follow the last reading")
}

// TestAnUrgentReadingWithholdsAStaleSaleAndSpendsNothing: during a session
// the latest broker snapshot is the previous close's, so an urgent reading
// is recorded, its sale is withheld as stale-broker-snapshot and its attempt
// stays unspent; no later reading plans or withholds it again, and the next
// broker snapshot decides it, sized from that snapshot alone (ADR 0019,
// amendment of 2026-10-17, reading 1).
func TestAnUrgentReadingWithholdsAStaleSaleAndSpendsNothing(t *testing.T) {
	h, s := configured(t)
	mustApply(t, h, s.broker(t, "k0", borrowing(sessionEnd(0))))
	at := sessionEnd(1).Add(-3 * time.Hour)
	out := mustApply(t, h, s.marginReading(t, "margin:0", marginReading(at, 0.1)))
	if len(out) != 2 || out[0].Type != event.MarginAlarmEventType || out[1].Type != event.SaleWithheldEventType {
		t.Fatalf("emitted %+v, want the alarm and the withheld sale", out)
	}
	var withheld event.SaleWithheldPayload
	decode(t, out[1], &withheld)
	if withheld.Reason != event.SaleWithheldStaleBrokerSnapshot || withheld.Attempted() || withheld.SnapshotID != "k0" || !withheld.Alert ||
		withheld.Tag != "margin-alarm:joint:margin:0" || out[1].ID != "sale-withheld:"+withheld.ClientOrderID+":margin:0" {
		t.Errorf("withheld %s: %+v", out[1].ID, withheld)
	}
	if out := mustApply(t, h, s.marginReading(t, "margin:1", marginReading(at.Add(5*time.Minute), 0.05))); len(out) != 0 {
		t.Errorf("a second urgent reading emitted %+v", out)
	}
	next := borrowing(sessionEnd(1))
	next.ExcessLiquidity = 400
	out = mustApply(t, h, s.broker(t, "k1", next))
	sold := sales(t, out)
	if len(sold) != 1 || len(released(t, out)) != 1 || len(ofType(out, event.MarginAlarmEventType)) != 0 {
		t.Fatalf("the next snapshot emitted %+v, want the one sale released", out)
	}
	if sold[0].Quantity != 20 || sold[0].Sale.SnapshotID != "k1" || sold[0].ClientOrderID != withheld.ClientOrderID || sold[0].ClientOrderID != orderplan.SaleAttemptClientOrderID(withheld.Tag, "SPY", 0) {
		t.Errorf("sale: %+v, want the first attempt, 20 shares from k1", sold[0])
	}
}

// TestAnUrgentReadingBesideAFreshSnapshotSells: with the latest broker
// snapshot still fresh, the sale goes at once, sized from that snapshot and
// never from the reading's own net liquidation.
func TestAnUrgentReadingBesideAFreshSnapshotSells(t *testing.T) {
	h, s := configured(t)
	mustApply(t, h, s.broker(t, "k0", borrowing(sessionEnd(0))))
	p := marginReading(sessionEnd(0).Add(10*time.Minute), 0.1)
	p.NetLiquidation, p.ExcessLiquidity = 1000, 100
	out := mustApply(t, h, s.marginReading(t, "margin:0", p))
	if sold := sales(t, out); len(sold) != 1 || sold[0].Quantity != 20 || sold[0].NetLiquidation != 4000 || sold[0].Sale.SnapshotID != "k0" {
		t.Fatalf("sales %+v, want 20 shares sized from k0", sold)
	}
}

// TestAnUrgentReadingBesideAnUnreadableSnapshotIsAnAttempt: the sale an
// urgent reading fires follows the one snapshot rule: with the latest
// snapshot unreadable, or none recorded yet, the attempt is consumed and the
// owner acts by hand (ADR 0019, amendment of 2026-10-17, reading 1,
// "Unreadable").
func TestAnUrgentReadingBesideAnUnreadableSnapshotIsAnAttempt(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		h, s := configured(t)
		if recorded {
			b := borrowing(sessionEnd(0))
			b.Unreadable, b.OpenOrders = []string{event.BrokerComponentOpenOrders}, nil
			mustApply(t, h, s.broker(t, "k0", b))
		}
		out := ofType(mustApply(t, h, s.marginReading(t, "margin:0", marginReading(sessionEnd(0).Add(time.Hour), 0.1))), event.SaleWithheldEventType)
		if len(out) != 1 {
			t.Fatalf("snapshot recorded %v: %d withheld, want 1", recorded, len(out))
		}
		var p event.SaleWithheldPayload
		decode(t, out[0], &p)
		if p.Reason != event.SaleWithheldUnreadable || !p.Attempted() {
			t.Errorf("snapshot recorded %v: %+v, want broker-values-unreadable", recorded, p)
		}
	}
}

// TestAnOlderSnapshotDoesNotMoveTheAlarmBack: a broker snapshot stamped at
// the last close and read before the latest reading is delivered after it:
// the alarm that reading turned urgent stands, and the sale withheld as stale
// waits for a snapshot read at or after it (ADR 0019, amended 2026-12-15).
// One read after the reading moves the alarm, whatever its stamp.
func TestAnOlderSnapshotDoesNotMoveTheAlarmBack(t *testing.T) {
	for _, c := range []struct {
		name   string
		lag    time.Duration // the snapshot's read after the reading
		alarms int
	}{{"read before the reading", -time.Minute, 0}, {"read after the reading", time.Minute, 1}} {
		t.Run(c.name, func(t *testing.T) {
			h, s := configured(t)
			mustApply(t, h, s.broker(t, "k0", borrowing(sessionEnd(0))))
			at := sessionEnd(2).Add(-5 * time.Hour)
			mustApply(t, h, s.marginReading(t, "margin:0", marginReading(at, 0.1)))
			b := borrowing(sessionEnd(1))
			b.ReadAt, b.AsOfClose, b.ReadNetLiquidation = at.Add(c.lag), true, b.NetLiquidation
			out := mustApply(t, h, s.broker(t, "k1", b))
			if alarms, sold := ofType(out, event.MarginAlarmEventType), sales(t, out); len(alarms) != c.alarms || len(sold) != 0 {
				t.Fatalf("%d alarm records and %d sales, want %d and none: %+v", len(alarms), len(sold), c.alarms, out)
			}
			if n := len(ofType(out, event.SaleWithheldEventType)); n != c.alarms {
				t.Errorf("%d withheld records, want a lapse only when the alarm clears", n)
			}
		})
	}
}

// TestAReadingNeverFiresAnUnstatedIncidentSale: before the recovered
// decision or the owner's approval states an earlier run's incident's
// attempts, a reading that would fire that incident's sale is refused as a
// broker snapshot is, changing nothing, so a later reading still fires it
// (ADR 0019, amended 2026-10-15: one attempt; fail closed, AGENTS.md).
func TestAReadingNeverFiresAnUnstatedIncidentSale(t *testing.T) {
	full := simulate(t, options{brokers: true})
	recovery := ofType(full.decisions, event.TargetsDecidedEventType)[17]
	var p event.TargetsDecidedPayload
	decode(t, recovery, &p)
	state := haltedState(t)
	p.Boost.RestoredSale = &event.BoostRestoredSale{IncidentID: state.ID}
	h, s := configured(t)
	mustApply(t, h, state)
	at := sessionEnd(0)
	mustApply(t, h, s.broker(t, "k0", borrowing(at)))
	mustApply(t, h, s.marginReading(t, "margin:0", marginReading(at.Add(time.Minute), 0.3)))
	mustRefuse(t, h, s.marginReading(t, "margin:1", marginReading(at.Add(2*time.Minute), 0.1)), "before the recovered decision")
	mustRefuse(t, h, s.marginReading(t, "margin:0b", marginReading(at, 0.1)), "does not follow the last reading")
	mustApply(t, h, s.envelope(t, recovery.Type, recovery.SchemaVersion, recovery.ID, recovery.EventTime, p))
	out := mustApply(t, h, s.marginReading(t, "margin:2", marginReading(at.Add(3*time.Minute), 0.1)))
	if alarms, sold := ofType(out, event.MarginAlarmEventType), sales(t, out); len(alarms) != 1 || len(sold) != 1 || sold[0].Tag != state.ID {
		t.Fatalf("after the recovery: alarms %+v, sales %+v, want the alarm and the incident's one sale", alarms, sold)
	}
}

// TestAMomentumRunRefusesAMarginReading: an IRA has no margin alarm (ADR
// 0026, point 6), so a momentum run reads no margin reading.
func TestAMomentumRunRefusesAMarginReading(t *testing.T) {
	cfg := momentumConfiguration()
	at := closeOf("2025-01-02")
	h, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: at})
	if err != nil {
		t.Fatal(err)
	}
	s := &stream{hash: h.ConfigurationHash()}
	mustApply(t, h, s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", at, cfg))
	p := marginReading(at, 0.1)
	p.AccountID = iraAccount
	mustRefuse(t, h, s.marginReading(t, "margin:0", p), `"account.margin.reading" is not one a momentum run reads`)
}

// TestReadingsReplayByteIdentically: a journal holding intraday readings
// that warn, turn urgent, withhold the sale and clear is written the same
// twice and replays to the same decisions (ADR 0017).
func TestReadingsReplayByteIdentically(t *testing.T) {
	opts := options{brokers: true, readings: map[int][]event.MarginReadingPayload{
		5: sessionReadings(5, 0.6, 0.3, 0.1, 0.05), 6: sessionReadings(6, 0.1, 0.5), 17: sessionReadings(17, 0.3, 0.1),
	}}
	r := simulate(t, opts)
	if len(ofType(r.decisions, event.SaleWithheldEventType)) == 0 {
		t.Fatal("setup: no sale was withheld")
	}
	first := writeJournal(t, r)
	if !bytes.Equal(first, writeJournal(t, simulate(t, opts))) {
		t.Fatal("two identical runs wrote different journals")
	}
	if _, err := journal.Verify(bytes.NewReader(first)); err != nil {
		t.Fatal(err)
	}
	_, records, err := journal.Read(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	inputs, decisions, err := journal.Split(records)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := targetweight.New(strategyVersion, testConfiguration(), targetweight.Options{DecideFrom: sessionEnd(0)})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := replay.New(handler)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := engine.Run(context.Background(), inputs)
	if err != nil {
		t.Fatal(err)
	}
	if d := replay.Equivalent(decisions, replayed); d != nil {
		t.Fatalf("replay diverged: %+v", d)
	}
}

// TestAWaitingMarginSaleSurvivesARestartAtEveryRecord: a run whose stale
// margin sale is held back by a snapshot read before the alarm's reading and
// released by one read at it, rebuilt from its recorded inputs after any one
// of them, emits from there what the uninterrupted run did (ADR 0019,
// amended 2026-12-15; ADR 0027, section 6).
func TestAWaitingMarginSaleSurvivesARestartAtEveryRecord(t *testing.T) {
	_, s := newHandler(t)
	alarm := sessionEnd(2).Add(-5 * time.Hour)
	readAt := func(session int, at time.Time) event.BrokerSnapshotPayload {
		b := borrowing(sessionEnd(session))
		b.ReadAt, b.AsOfClose, b.ReadNetLiquidation, b.ExcessLiquidity = at, true, b.NetLiquidation, 400
		return b
	}
	first := borrowing(sessionEnd(0))
	released := readAt(2, sessionEnd(2).Add(time.Minute))
	inputs := []event.Envelope{
		s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", sessionEnd(0), testConfiguration()),
		s.broker(t, "k0", first),
		s.marginReading(t, "margin:0", marginReading(alarm, 0.1)),
		s.broker(t, "k1", readAt(1, alarm.Add(-time.Second))),
		s.marginReading(t, "margin:1", marginReading(alarm.Add(5*time.Minute), 0.05)),
		s.broker(t, "k2", released),
	}
	run := func(h *targetweight.Handler, in []event.Envelope) [][]event.Envelope {
		var out [][]event.Envelope
		for _, e := range in {
			out = append(out, mustApply(t, h, e))
		}
		return out
	}
	h, _ := newHandler(t)
	full := run(h, inputs)
	for i, want := range []int{0, 0, 0, 0, 0, 1} {
		if n := len(sales(t, full[i])); n != want {
			t.Fatalf("%s planned %d sales, want %d: %+v", inputs[i].ID, n, want, full[i])
		}
	}
	for cut := 1; cut < len(inputs); cut++ {
		h, _ := newHandler(t)
		run(h, inputs[:cut])
		for i, out := range run(h, inputs[cut:]) {
			if d := replay.Equivalent(full[cut+i], out); d != nil {
				t.Errorf("restarted after %s, %s diverged: %+v", inputs[cut-1].ID, inputs[cut+i].ID, d)
			}
		}
	}
}
