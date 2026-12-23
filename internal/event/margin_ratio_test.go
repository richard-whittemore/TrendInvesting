package event_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestAMarginReadingWhoseRatioIsNotFiniteIsRefused: two individually finite
// amounts whose ratio overflows give no ratio the margin-cushion alarm can
// compare, so the reading is refused whatever wrote it (ADR 0019, amended
// 2026-10-18: an unavailable balance is not zero; fail closed, AGENTS.md).
func TestAMarginReadingWhoseRatioIsNotFiniteIsRefused(t *testing.T) {
	valid := event.MarginReadingPayload{AccountID: "joint", AsOf: time.Date(2025, 3, 5, 15, 0, 0, 0, time.UTC), Currency: "USD",
		NetLiquidation: 10000, ExcessLiquidity: 6000}
	for _, excess := range []float64{-100, 100} {
		expectInvalid(t, "overflowing ratio", valid, func(p *event.MarginReadingPayload) {
			p.NetLiquidation, p.ExcessLiquidity = 1e-307, excess
		}, "ratio")
	}
	// A net liquidation of zero or less gives no ratio and is the alarm's
	// urgent reading; a tiny finite ratio is a reading too.
	for _, nl := range []float64{0, -12.5, -1e-307, 1e-305} {
		p := valid
		p.NetLiquidation, p.ExcessLiquidity = nl, -100
		if err := p.Validate(); err != nil {
			t.Errorf("net liquidation %v: %v", nl, err)
		}
	}
}

// TestABrokerSnapshotWhoseMarginRatioIsNotFiniteIsRefused: a snapshot that
// states both balances readable while their ratio overflows (an old outbox,
// a hand-fed input) is refused; marked unreadable, as the adapter marks it,
// it is not. The ratio is taken over the net liquidation the alarm reads
// (AlarmNetLiquidation): IBKR's own at the read for a snapshot as of a close.
func TestABrokerSnapshotWhoseMarginRatioIsNotFiniteIsRefused(t *testing.T) {
	s := event.BrokerSnapshotPayload{AccountID: "joint", AsOf: time.Date(2025, 3, 5, 15, 0, 0, 0, time.UTC), MarketOpen: true,
		NetLiquidation: 1e-307, ExcessLiquidity: -100, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	if err := s.ValidateMarginRatio(); err == nil || !strings.Contains(err.Error(), "ratio") {
		t.Errorf("an overflowing ratio: %v, want refused", err)
	}
	s.ExcessLiquidity = 100
	if err := s.ValidateMarginRatio(); err == nil {
		t.Error("a positive overflowing ratio was accepted")
	}
	closed := s
	closed.AsOfClose, closed.NetLiquidation, closed.ReadNetLiquidation = true, 10000, 1e-307
	if err := closed.ValidateMarginRatio(); err == nil {
		t.Error("the ratio over IBKR's net liquidation at the read overflows, and was accepted")
	}
	closed.NetLiquidation, closed.ReadNetLiquidation = 1e-307, 10000
	if err := closed.ValidateMarginRatio(); err != nil {
		t.Errorf("as of a close, the alarm reads the net liquidation at the read: %v", err)
	}
	for name, mutate := range map[string]func(*event.BrokerSnapshotPayload){
		"excess unreadable": func(p *event.BrokerSnapshotPayload) {
			p.Unreadable, p.ExcessLiquidity = []string{event.BrokerComponentExcessLiquidity}, 0
		},
		"net unreadable": func(p *event.BrokerSnapshotPayload) {
			p.Unreadable, p.NetLiquidation = []string{event.BrokerComponentNetLiquidation}, 0
		},
		"net not positive": func(p *event.BrokerSnapshotPayload) { p.NetLiquidation = -1e-307 },
		"finite ratio":     func(p *event.BrokerSnapshotPayload) { p.NetLiquidation = 1e-305 },
	} {
		p := s
		mutate(&p)
		if err := p.ValidateMarginRatio(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestTheAdaptersUnusableMarginBalancesDecodeAndValidate reads the broker
// snapshot records the IBKR adapter's broker_snapshot_record builds
// (adapter/ibkr/snapshot.py) for a pair whose ratio overflows and for a
// positive net liquidation that underflows to 0.0; its
// test_margin_balance_fixtures.py asserts these checked-in files equal what
// it builds. The adapter never delivers such a record: it refuses the
// snapshot (docs/manual/ibkr-adapter.md, "The margin ratio"). Each decodes
// and validates at the version the adapter writes, the balance it cannot
// state marked unreadable and carrying no value.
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
		if err := s.ValidateMarginRatio(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(s.Unreadable) != 1 || s.Unreadable[0] != unreadable {
			t.Errorf("%s: unreadable %v, want only %s", name, s.Unreadable, unreadable)
		}
	}
}
