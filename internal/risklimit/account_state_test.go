package risklimit_test

import (
	"reflect"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

func TestStandingSnapshot(t *testing.T) {
	fresh := risklimit.StandingSnapshot{
		AccountID: "joint", State: risklimit.StateNormal, AlarmLevel: event.MarginAlarmClear,
		ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{}, ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{},
	}
	check := func(t *testing.T, g *risklimit.Gate, want risklimit.StandingSnapshot) {
		t.Helper()
		if got := g.StandingSnapshot(); !reflect.DeepEqual(got, want) {
			t.Fatalf("standing = %+v, want %+v", got, want)
		}
	}
	t.Run("fresh", func(t *testing.T) { check(t, gate(t, limits(), "dry-run"), fresh) })
	t.Run("clear_margin_reading", func(t *testing.T) {
		g := gate(t, limits(), "paper")
		if g.HasMarginReading() {
			t.Fatal("fresh gate reports a margin reading")
		}
		_, err := g.ObserveMarginReading("reading", event.MarginReadingPayload{
			AccountID: "joint", AsOf: at, Currency: "USD", NetLiquidation: 10000, ExcessLiquidity: 9000,
		})
		if err != nil || !g.HasMarginReading() {
			t.Fatalf("gate lost the clear margin reading: %v", err)
		}
		check(t, g, fresh)
	})
	t.Run("restored_scope", func(t *testing.T) {
		g := gate(t, limits(), "paper")
		in := event.IncidentInForce{IncidentID: "incident", State: event.EngineStateDegraded,
			ScopeInstrumentIDs: []string{"ABC", "XYZ"}, ScopeCashComponents: []string{"USD"},
			ScopeOrderIDs:         []string{"a", "b", "c"},
			ScopeOrderInstruments: []event.OrderInstrument{{OrderID: "a", InstrumentID: "ABC"}, {OrderID: "c", InstrumentID: "XYZ"}}, OrdersUnknown: true}
		if err := g.RestoreIncident(in); err != nil {
			t.Fatal(err)
		}
		want := fresh
		want.State, want.IncidentID = in.State, in.IncidentID
		want.ScopeInstrumentIDs, want.ScopeCashComponents = in.ScopeInstrumentIDs, in.ScopeCashComponents
		want.ScopeOrderIDs, want.ScopeOrderInstruments, want.OrdersUnknown = in.ScopeOrderIDs, in.ScopeOrderInstruments, true
		check(t, g, want)
		got := g.StandingSnapshot()
		got.ScopeInstrumentIDs[0], got.ScopeCashComponents[0], got.ScopeOrderIDs[0] = "changed", "changed", "changed"
		got.ScopeOrderInstruments[0].InstrumentID = "changed"
		check(t, g, want)
	})
	t.Run("switch", func(t *testing.T) {
		g := gate(t, limits(), "paper")
		want := fresh
		for _, id := range []string{"on", "still-on", "off"} {
			engaged := id != "off"
			if err := g.SetKillSwitch(id, event.KillSwitchPayload{AccountID: "joint", AsOf: at, Engaged: engaged, Operator: "owner", Detail: "test"}); err != nil {
				t.Fatal(err)
			}
			want.LastKill, want.LastKillAt, want.LastKillSet = id, at, true
			want.KillEngaged, want.KillID = engaged, "on"
			if !engaged {
				want.KillID = ""
			}
			check(t, g, want)
		}
	})
	t.Run("broker_and_alarm", func(t *testing.T) {
		g := gate(t, limits(), "paper")
		s := broker(100, event.BrokerOrder{BrokerOrderID: "venue", InstrumentID: "SPY", Side: "sell", Status: "working", RemainingQuantity: 2})
		s.ExcessLiquidity = 100
		if _, err := g.ObserveBroker("reading", s); err != nil {
			t.Fatal(err)
		}
		want := fresh
		want.Broker, want.BrokerID = &s, "reading"
		want.AlarmLevel, want.AlarmID = event.MarginAlarmUrgent, "margin-alarm:joint:reading"
		check(t, g, want)
		got := g.StandingSnapshot()
		got.Broker.Positions[0].Quantity = 1
		got.Broker.OpenOrders[0].InstrumentID = "changed"
		got.Broker.AccountID = "changed"
		if s.Positions[0].Quantity != 100 || s.OpenOrders[0].InstrumentID != "SPY" {
			t.Fatal("snapshot aliases broker lists")
		}
		check(t, g, want)
	})
}
