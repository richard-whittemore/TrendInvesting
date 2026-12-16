package event_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestConfigurationGapBufferFollowsItsOrderType pins ADR 0005's amended
// configuration: a stop-limit's gap buffer is finite and at least zero, a
// stop-market order states none, and a record without an order type, which
// is what a schema-5 record decodes to, is rejected rather than read as
// either.
func TestConfigurationGapBufferFollowsItsOrderType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		orderType event.OrderType
		gapBuffer float64
		wantErr   string
	}{
		{"the Baseline's 1N stop-limit", event.OrderTypeStopLimit, 1, ""},
		{"a stop-limit capped at its own level", event.OrderTypeStopLimit, 0, ""},
		{"a 2N stop-limit", event.OrderTypeStopLimit, 2, ""},
		{"the uncapped Variant", event.OrderTypeStopMarket, 0, ""},
		{"a negative gap buffer", event.OrderTypeStopLimit, -0.5, "must not be negative"},
		{"a NaN gap buffer", event.OrderTypeStopLimit, math.NaN(), "must be finite"},
		{"an infinite gap buffer", event.OrderTypeStopLimit, math.Inf(1), "must be finite"},
		{"a stop-market order stating a buffer", event.OrderTypeStopMarket, 1, "must be zero for a stop-market order"},
		{"no order type, as a schema-5 record decodes", "", 0, "is not a recognised order type"},
		{"an unknown order type", "limit", 1, "is not a recognised order type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := validConfiguration()
			c.BuyOrderType = tt.orderType
			c.GapBufferN = tt.gapBuffer
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestConfigurationRecordedBeforeThePriceCapIsRejected decodes a schema-5
// record, which has neither field, and requires it to fail closed (ADR
// 0015).
func TestConfigurationRecordedBeforeThePriceCapIsRejected(t *testing.T) {
	t.Parallel()

	c := validConfiguration()
	encoded, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "buy_order_type")
	delete(fields, "gap_buffer_n")
	older, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var decoded event.ConfigurationPayload
	if err := json.Unmarshal(older, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := decoded.Validate(); err == nil || !strings.Contains(err.Error(), "buy order type") {
		t.Fatalf("a record without a buy order type validated as %v; want it rejected", err)
	}
}
