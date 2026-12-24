package event_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestTheAdaptersUnusableMarginBalancesDecodeAndValidate reads the broker
// snapshot records the IBKR adapter's broker_snapshot_record builds
// (adapter/ibkr/snapshot.py) for a pair whose ratio overflows and for a
// positive net liquidation that underflows to 0.0; its
// test_margin_balance_fixtures.py asserts these checked-in files equal what
// it builds. The adapter never delivers such a record: it refuses the
// snapshot (docs/manual/ibkr-adapter.md, "The margin ratio"). Each decodes
// and validates at the version the adapter writes, the balance it cannot
// state marked unreadable and carrying no value (ADR 0019, amended
// 2026-10-18: an unavailable balance is not zero).
func TestTheAdaptersUnusableMarginBalancesDecodeAndValidate(t *testing.T) {
	for name, unreadable := range map[string]string{
		"broker_snapshot_ratio_overflow.json": event.BrokerComponentExcessLiquidity,
		"broker_snapshot_net_underflow.json":  event.BrokerComponentNetLiquidation,
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "adapter", "ibkr", "tests", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		var s event.BrokerSnapshotPayload
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := s.ValidateSchema(event.BrokerSnapshotReadAtVersion); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(s.Unreadable) != 1 || s.Unreadable[0] != unreadable {
			t.Errorf("%s: unreadable %v, want only %s", name, s.Unreadable, unreadable)
		}
		if s.Readable(unreadable) {
			t.Errorf("%s: %s reads as readable", name, unreadable)
		}
	}
}
