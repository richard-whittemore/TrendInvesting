package targetweight

import (
	"errors"
	"reflect"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

// Isolate the alarm level, the alarm ID, a margin reading and a
// non-normal state, including combinations a Momentum gate cannot
// produce, so none of them passes at opening (ADR 0030 §§2, 4).
func TestMomentumOpeningStandingAlarm(t *testing.T) {
	h, _ := momentumOpening(t, momentumOpeningConfig(), true)
	want := event.StateStanding{AccountID: h.cfg.AccountID, State: event.EngineStateNormal,
		MarginLevel: event.MarginAlarmClear, ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{},
		ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{}}
	clean := risklimit.StandingSnapshot{
		AccountID: h.cfg.AccountID, State: event.EngineStateNormal, AlarmLevel: event.MarginAlarmClear,
		ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{},
		ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{},
	}
	if !reflect.DeepEqual(clean, h.gate.StandingSnapshot()) {
		t.Fatal("fixture differs from the opening gate")
	}
	for _, tc := range []struct {
		name, level, id, state   string
		reading, refuse, earlier bool
	}{
		{"clean", event.MarginAlarmClear, "", event.EngineStateNormal, false, false, false},
		{"warning_only", event.MarginAlarmWarning, "", event.EngineStateNormal, false, true, false},
		{"urgent_only", event.MarginAlarmUrgent, "", event.EngineStateNormal, false, true, false},
		{"id_only", event.MarginAlarmClear, "alarm", event.EngineStateNormal, false, true, false},
		{"margin_reading_only", event.MarginAlarmClear, "", event.EngineStateNormal, true, true, false},
		{"degraded_no_incident", event.MarginAlarmClear, "", event.EngineStateDegraded, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := clean
			g.AlarmLevel, g.AlarmID, g.State = tc.level, tc.id, tc.state
			got, err := projectMomentumOpeningStanding(g, tc.reading, false, nil)
			if tc.earlier {
				if err == nil || !errors.Is(err, errEarlierGroupUndecided) {
					t.Fatalf("want incident or carried rebalance refusal, got %v", err)
				}
				return
			}
			if tc.refuse {
				if err == nil || err.Error() != "a Momentum opening cannot state switch or reading evidence" || errors.Is(err, errEarlierGroupUndecided) {
					t.Fatalf("want switch or reading evidence refusal, got %v", err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("want opening standing %+v, got %+v, %v", want, got, err)
			}
		})
	}
}
