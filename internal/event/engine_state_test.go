package event_test

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func validEngineState() event.EngineStatePayload {
	return event.EngineStatePayload{
		State:  event.EngineStateHalted,
		Reason: event.EngineStateReasonCampaignWithoutProtectiveStop,
		Detail: "campaign \"campaign:AAPL:x\" has protective stop -1 against entry price 100",
	}
}

func TestEngineStatePayloadValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*event.EngineStatePayload)
		wantErr string
	}{
		{name: "valid engine state"},
		{
			name:    "missing state",
			mutate:  func(p *event.EngineStatePayload) { p.State = "" },
			wantErr: "state",
		},
		{
			name:    "unrecognised state",
			mutate:  func(p *event.EngineStatePayload) { p.State = "running" },
			wantErr: "state",
		},
		{
			name:    "missing reason",
			mutate:  func(p *event.EngineStatePayload) { p.Reason = "" },
			wantErr: "reason",
		},
		{
			name:    "unrecognised reason",
			mutate:  func(p *event.EngineStatePayload) { p.Reason = "something-else" },
			wantErr: "reason",
		},
		{
			name:    "missing detail",
			mutate:  func(p *event.EngineStatePayload) { p.Detail = "" },
			wantErr: "detail",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			payload := validEngineState()
			if tt.mutate != nil {
				tt.mutate(&payload)
			}

			err := payload.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestEngineStatePayloadValidateAggregatesEveryField(t *testing.T) {
	t.Parallel()

	var payload event.EngineStatePayload

	err := payload.Validate()
	if err == nil {
		t.Fatal("Validate() error = nil, want aggregated error")
	}
	for _, want := range []string{"state", "reason", "detail"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate() error = %v, want substring %q", err, want)
		}
	}
}

func TestEngineStateEventConstants(t *testing.T) {
	t.Parallel()

	if event.EngineStateEventType != "strategy.engine.state" {
		t.Errorf("EngineStateEventType = %q, want %q", event.EngineStateEventType, "strategy.engine.state")
	}
	if event.EngineStateSchemaVersion != 1 {
		t.Errorf("EngineStateSchemaVersion = %d, want 1", event.EngineStateSchemaVersion)
	}
	if event.EngineStateHalted != "halted" {
		t.Errorf("EngineStateHalted = %q, want %q", event.EngineStateHalted, "halted")
	}
	if event.EngineStateReasonCampaignWithoutProtectiveStop != "campaign-without-protective-stop" {
		t.Errorf("EngineStateReasonCampaignWithoutProtectiveStop = %q", event.EngineStateReasonCampaignWithoutProtectiveStop)
	}
}

func TestEngineStatePayloadRoundTrip(t *testing.T) {
	t.Parallel()

	original := validEngineState()

	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	var decoded event.EngineStatePayload
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if err := decoded.Validate(); err != nil {
		t.Fatalf("decoded.Validate() error = %v", err)
	}

	reEncoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("re-Marshal() error = %v", err)
	}
	if !bytes.Equal(encoded, reEncoded) {
		t.Fatalf("round trip not stable:\n  first:  %s\n  second: %s", encoded, reEncoded)
	}
}

func TestEngineStatePayloadJSONTags(t *testing.T) {
	t.Parallel()

	encoded, err := json.Marshal(validEngineState())
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	var asMap map[string]any
	if err := json.Unmarshal(encoded, &asMap); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}

	for _, key := range []string{"state", "reason", "detail"} {
		if _, ok := asMap[key]; !ok {
			t.Errorf("encoded payload missing expected key %q: %s", key, encoded)
		}
	}
}

// TestAnEngineStateNamesEachOrdersInstrument: from schema version 3 a
// Degraded record states the instrument of each order its scope names, or
// that its orders are unknown, since "an affected order freezes its
// instrument" (ADR 0019, amended 2026-09-24). An order left without one is
// valid, its instrument not known; every entry is an order the scope names,
// once. An earlier version could state neither (ADR 0015).
func TestAnEngineStateNamesEachOrdersInstrument(t *testing.T) {
	t.Parallel()

	valid := func() event.EngineStatePayload {
		return event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained, Detail: "x",
			ScopeOrderIDs:         []string{"tw-1", "tw-2"},
			ScopeOrderInstruments: []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}}
	}
	if err := valid().ValidateSchema(3); err != nil {
		t.Errorf("version 3: %v", err)
	}
	unknown := valid()
	unknown.ScopeOrderInstruments, unknown.OrdersUnknown = nil, true
	if err := unknown.ValidateSchema(3); err != nil {
		t.Errorf("version 3, orders unknown: %v", err)
	}
	if err := valid().ValidateSchema(2); err == nil || !strings.Contains(err.Error(), "scope_order_instruments") {
		t.Errorf("version 2 naming an order's instrument: %v", err)
	}
	if err := unknown.ValidateSchema(2); err == nil || !strings.Contains(err.Error(), "orders_unknown") {
		t.Errorf("version 2 stating its orders unknown: %v", err)
	}
	if err := valid().ValidateSchema(4); err == nil {
		t.Error("version 4 was read")
	}
	for name, mutate := range map[string]func(*event.EngineStatePayload){
		"an order twice": func(p *event.EngineStatePayload) {
			p.ScopeOrderInstruments = []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "IEF"}, {OrderID: "tw-1", InstrumentID: "SPY"}}
		},
		"an order out of scope": func(p *event.EngineStatePayload) { p.ScopeOrderInstruments[0].OrderID = "tw-3" },
		"no instrument":         func(p *event.EngineStatePayload) { p.ScopeOrderInstruments[0].InstrumentID = "" },
		"unknown alone":         func(p *event.EngineStatePayload) { *p = unknown; p.ScopeOrderIDs = nil },
		"halted, unknown": func(p *event.EngineStatePayload) {
			*p = unknown
			p.State, p.ScopeOrderIDs = event.EngineStateHalted, nil
		},
	} {
		p := valid()
		mutate(&p)
		if err := p.ValidateSchema(3); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// A record is written at the version that first holds what it states, so
	// one naming no order is the version 2 record it always was.
	noOrders := valid()
	noOrders.ScopeOrderIDs, noOrders.ScopeOrderInstruments, noOrders.ScopeInstrumentIDs = nil, nil, []string{"SPY"}
	if got := noOrders.RecordVersion(); got != event.EngineStateScopedVersion {
		t.Errorf("a record naming no order is at version %d, want 2", got)
	}
	noOrders.OrdersUnknown = true
	if got := []uint32{valid().RecordVersion(), noOrders.RecordVersion()}; got[0] != 3 || got[1] != 3 {
		t.Errorf("records stating orders, or unknown ones, are at versions %v, want 3", got)
	}
}

// TestAnOrderScopeIsDescribedWithWhatItFreezes: each order freezes its
// instrument, or every one when an order's is not stated or the orders are
// unknown (ADR 0019, amended 2026-09-24; fail closed, AGENTS.md), and the
// text a person reads says which.
func TestAnOrderScopeIsDescribedWithWhatItFreezes(t *testing.T) {
	t.Parallel()

	if got := event.EngineStateVersions(); !slices.Equal(got, []uint32{1, 2, 3}) {
		t.Errorf("EngineStateVersions() = %v, want 1 to 3", got)
	}
	spy := []event.OrderInstrument{{OrderID: "tw-1", InstrumentID: "SPY"}}
	for _, c := range []struct {
		orders  []string
		unknown bool
		every   bool
		want    string
	}{
		{nil, false, false, ""},
		{[]string{"tw-1"}, false, false, "orders tw-1 (SPY) (each freezing its instrument)"},
		{[]string{"tw-1", "tw-2"}, false, true, "orders tw-1 (SPY);tw-2 (every instrument frozen while one is named)"},
		{nil, true, true, "orders no record states (every instrument frozen)"},
		{[]string{"tw-1"}, true, true, "orders tw-1 (SPY) (every instrument frozen while one is named), orders no record states (every instrument frozen)"},
	} {
		if got := event.EveryInstrumentFrozen(c.orders, spy, c.unknown); got != c.every {
			t.Errorf("EveryInstrumentFrozen(%v, unknown %v) = %v", c.orders, c.unknown, got)
		}
		if got := event.DescribeOrderScope(c.orders, spy, c.unknown, ";"); got != c.want {
			t.Errorf("DescribeOrderScope(%v, unknown %v) = %q, want %q", c.orders, c.unknown, got, c.want)
		}
	}
}
