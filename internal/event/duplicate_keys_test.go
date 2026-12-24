package event_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// A repeated field makes the observation ambiguous even when the last
// quantity is valid (ADR 0015, docs/manual/reconciliation.md).
func TestObservationsRefuseNestedDuplicateKeys(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload any
		dst     any
	}{
		{"snapshot", validBrokerSnapshot(), new(event.BrokerSnapshotPayload)},
		{"reconciliation", validReconciliation(), new(event.ReconciliationPayload)},
	} {
		raw := string(mustMarshal(t, tc.payload))
		for name, fields := range map[string]string{
			"bad then good": `"quantity":0,"quantity":147`,
			"good then bad": `"quantity":147,"quantity":0`,
			"case alias":    `"QUANTITY":0,"quantity":147`,
			"escaped alias": `"quant\u0069ty":0,"quantity":147`,
		} {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				changed := strings.Replace(raw, `"quantity":147`, fields, 1)
				wantDuplicateKey(t, []byte(changed), tc.dst)
			})
		}
		t.Run(tc.name+"/nested arrays", func(t *testing.T) {
			wantDuplicateKey(t, withLeadingKey(t, tc.payload, "extra", `{"rows":[[{},{"status":1,"\u017ftatus":2}]]}`), tc.dst)
		})
	}
	t.Run("open order", func(t *testing.T) {
		raw := string(mustMarshal(t, validBrokerSnapshot()))
		raw = strings.Replace(raw, `"remaining_quantity":`, `"remaining_quantity":0,"remaining_quantity":`, 1)
		wantDuplicateKey(t, []byte(raw), new(event.BrokerSnapshotPayload))
	})
}

func TestObservationKeysAreLocalToEachRow(t *testing.T) {
	snapshot := validBrokerSnapshot()
	snapshot.Positions = append(snapshot.Positions, event.BrokerPosition{InstrumentID: "TLT", Quantity: 1})
	reconciliation := validReconciliation()
	reconciliation.Positions = append(reconciliation.Positions, event.AccountPosition{InstrumentID: "TLT", Quantity: 1})
	checkRoundTrip(t, snapshot)
	checkRoundTrip(t, reconciliation)
}

func checkRoundTrip[T validator](t *testing.T, payload T) {
	t.Helper()
	var got T
	raw := mustMarshal(t, payload)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%T: %v", payload, err)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("%T: %v", payload, err)
	}
	if encoded := mustMarshal(t, got); !bytes.Equal(encoded, raw) {
		t.Errorf("%T changed on round trip: got %s, want %s", payload, encoded, raw)
	}
}

func wantDuplicateKey(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err == nil || !strings.Contains(err.Error(), "is stated more than once") {
		t.Errorf("%T: decode error = %v, want duplicate key refused", dst, err)
	}
}

func TestMoneyInputsRefuseDuplicateKeys(t *testing.T) {
	for _, tc := range []struct {
		name       string
		payload    any
		key, value string
		dst        any
	}{
		{"margin", validMarginReading(), "EXCESS_LIQUIDITY", "0", new(event.MarginReadingPayload)},
		{"equity", validAccountSnapshot(), "available_cash", "0", new(event.AccountSnapshotPayload)},
		{"positions", validAccountPositionsSnapshot(), "NET_LIQUIDATION", "0", new(event.AccountPositionsSnapshotPayload)},
		{"cash", validAccountCashSnapshot(), "total_cash", "null", new(event.AccountCashSnapshotPayload)},
		{"fill", validTargetWeightFill(), "QUANTITY", "0", new(event.TargetWeightFillPayload)},
		{"legacy fill", validFill(), "price", "0", new(event.FillPayload)},
		{"lifecycle", validLimitOrderLifecycle(), "STATUS", `"canceled"`, new(event.LimitOrderLifecyclePayload)},
		{"legacy lifecycle", validOrderLifecycle(), "status", `"canceled"`, new(event.OrderLifecyclePayload)},
		{"kill switch", validKillSwitch(), "ENGAGED", "false", new(event.KillSwitchPayload)},
		{"clearance", validRebalanceCleared(), "client_order_ids", "[]", new(event.RebalanceClearedPayload)},
		{"acknowledgement", validAlertAcknowledged(), "alert_key", `"other"`, new(event.AlertAcknowledgedPayload)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantDuplicateKey(t, withLeadingKey(t, tc.payload, tc.key, tc.value), tc.dst)
			wantDuplicateKey(t, withLeadingKey(t, tc.payload, "extra", `{"rows":[{"x":1,"X":2}]}`), tc.dst)
		})
	}
}

func TestAccountSnapshotsRefuseRepeatedPositionQuantity(t *testing.T) {
	checkRoundTrip(t, validAccountCashSnapshot())
	raw := strings.Replace(string(mustMarshal(t, validAccountCashSnapshot())), `"quantity":`, `"QUANTITY":0,"quantity":`, 1)
	wantDuplicateKey(t, []byte(raw), new(event.AccountPositionsSnapshotPayload))
	wantDuplicateKey(t, []byte(raw), new(event.AccountCashSnapshotPayload))
}
