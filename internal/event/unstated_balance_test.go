package event_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// ADR 0019, "An unavailable balance is not zero": a balance in a
// reconciliation or a broker snapshot is used only when the payload states it
// as a number. Left out or null, it decodes as that component's unreadable
// reading, exactly as if the producer had listed it, and the rest of the
// payload is kept. A payload that states any top-level key twice, compared
// as encoding/json matches keys (case-insensitively, with Unicode folding),
// is refused: the decoder would otherwise keep whichever copy came last.

// withKey re-encodes p with key set to value, or removed when remove is set.
func withKey(t *testing.T, p any, key string, value any, remove bool) []byte {
	t.Helper()
	if remove {
		return edited(t, p, nil, key)
	}
	return edited(t, p, map[string]any{key: value})
}

// edited re-encodes p with each key in set given its value and each key in
// remove left out.
func edited(t *testing.T, p any, set map[string]any, remove ...string) []byte {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(mustMarshal(t, p), &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range remove {
		delete(fields, key)
	}
	for key, value := range set {
		fields[key] = value
	}
	return mustMarshal(t, fields)
}

// withLeadingKey puts the raw member `"key":value` first in p's encoding, so
// p's own copy of key, if any, comes after it.
func withLeadingKey(t *testing.T, p any, key, value string) []byte {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(`{"`+key+`":`+value+`,`), raw[1:]...)
}

func TestAnUnstatedTotalCashDecodesAsUnreadable(t *testing.T) {
	positionsListed := validReconciliation()
	positionsListed.Unreadable, positionsListed.Positions = []string{event.ReconciliationComponentPositions}, nil
	for name, c := range map[string]struct {
		raw  []byte
		want []string
	}{
		"omitted":                     {withKey(t, validReconciliation(), "total_cash", nil, true), []string{"total-cash"}},
		"null":                        {withKey(t, validReconciliation(), "total_cash", nil, false), []string{"total-cash"}},
		"omitted, no currency":        {edited(t, validReconciliation(), map[string]any{"currency": ""}, "total_cash"), []string{"total-cash"}},
		"omitted beside positions":    {withKey(t, positionsListed, "total_cash", nil, true), []string{"positions", "total-cash"}},
		"already listed and omitted":  {withKey(t, unreadableCash(), "total_cash", nil, true), []string{"total-cash"}},
		"already listed and null":     {withKey(t, unreadableCash(), "total_cash", nil, false), []string{"total-cash"}},
		"already listed, stated zero": {mustMarshal(t, unreadableCash()), []string{"total-cash"}},
	} {
		var p event.ReconciliationPayload
		if err := json.Unmarshal(c.raw, &p); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !slices.Equal(p.Unreadable, c.want) || p.TotalCash != 0 || p.Currency != "" {
			t.Errorf("%s: unreadable %v, cash %v %q; want %v, no cash and no currency", name, p.Unreadable, p.TotalCash, p.Currency, c.want)
		}
		for _, v := range event.ReconciliationVersions() {
			q := p
			if v == event.ReconciliationFractionalVersion {
				q.QuantityScale = event.FractionalQuantityScale
				q.Positions = scaled(q.Positions)
			}
			if err := q.ValidateSchema(v); err != nil {
				t.Errorf("%s at version %d: %v", name, v, err)
			}
		}
		again := roundTripReconciliation(t, p)
		if !slices.Equal(again.Unreadable, c.want) {
			t.Errorf("%s: a re-encoded payload reads unreadable %v, want %v", name, again.Unreadable, c.want)
		}
	}
	var stated event.ReconciliationPayload
	if err := json.Unmarshal(withKey(t, validReconciliation(), "total_cash", 0, false), &stated); err != nil {
		t.Fatal(err)
	}
	if !stated.Readable(event.ReconciliationComponentCash) || stated.Currency != "USD" {
		t.Errorf("a stated zero total cash reads unreadable %v, currency %q; IBKR's own zero is evidence", stated.Unreadable, stated.Currency)
	}
}

func TestAnUnstatedTotalCashKeepsAProducerListThatIsRefused(t *testing.T) {
	for name, list := range map[string][]string{
		"unsorted":     {"positions", "positions"},
		"unrecognised": {"cash"},
	} {
		p := validReconciliation()
		p.Unreadable, p.Positions = list, nil
		var got event.ReconciliationPayload
		if err := json.Unmarshal(withKey(t, p, "total_cash", nil, true), &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := got.Validate(); err == nil {
			t.Errorf("%s: unreadable %v validates; the producer's list must still be refused", name, got.Unreadable)
		}
	}
}

func TestAnUnstatedBrokerBalanceDecodesAsUnreadable(t *testing.T) {
	v1 := validBrokerSnapshot()
	readTime := readTimeSnapshot()
	readTime.NetLiquidation, readTime.ReadNetLiquidation = 0, 0
	closeNoFigure := postCloseSnapshot()
	closeNoFigure.ReadNetLiquidation = 0
	for name, c := range map[string]struct {
		raw     []byte
		version uint32
		want    []string
	}{
		"v1, net liquidation omitted":                  {withKey(t, v1, "net_liquidation", nil, true), event.BrokerSnapshotSchemaVersion, []string{"net-liquidation"}},
		"v1, net liquidation null":                     {withKey(t, v1, "net_liquidation", nil, false), event.BrokerSnapshotSchemaVersion, []string{"net-liquidation"}},
		"v1, excess liquidity omitted":                 {withKey(t, v1, "excess_liquidity", nil, true), event.BrokerSnapshotSchemaVersion, []string{"excess-liquidity"}},
		"v1, excess liquidity null":                    {withKey(t, v1, "excess_liquidity", nil, false), event.BrokerSnapshotSchemaVersion, []string{"excess-liquidity"}},
		"v2 at the read, net liquidation omitted":      {withKey(t, readTime, "net_liquidation", nil, true), event.BrokerSnapshotReadAtVersion, []string{"net-liquidation"}},
		"v2 as of the close, no figure at the read":    {withKey(t, closeNoFigure, "net_liquidation", nil, true), event.BrokerSnapshotReadAtVersion, []string{"net-liquidation"}},
		"v2 as of the close, excess liquidity omitted": {withKey(t, postCloseSnapshot(), "excess_liquidity", nil, true), event.BrokerSnapshotReadAtVersion, []string{"excess-liquidity"}},
		"both omitted":                                 {edited(t, v1, nil, "net_liquidation", "excess_liquidity"), event.BrokerSnapshotSchemaVersion, []string{"excess-liquidity", "net-liquidation"}},
		"listed and omitted":                           {withKey(t, unreadableNL(), "net_liquidation", nil, true), event.BrokerSnapshotSchemaVersion, []string{"net-liquidation"}},
		"omitted beside listed open orders":            {withKey(t, unreadableOrders(), "net_liquidation", nil, true), event.BrokerSnapshotSchemaVersion, []string{"net-liquidation", "open-orders"}},
	} {
		var p event.BrokerSnapshotPayload
		if err := json.Unmarshal(c.raw, &p); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !slices.Equal(p.Unreadable, c.want) {
			t.Errorf("%s: unreadable %v, want %v", name, p.Unreadable, c.want)
		}
		if !p.Readable(event.BrokerComponentNetLiquidation) && p.NetLiquidation != 0 || !p.Readable(event.BrokerComponentExcessLiquidity) && p.ExcessLiquidity != 0 {
			t.Errorf("%s: an unreadable balance carries a value: net %v, excess %v", name, p.NetLiquidation, p.ExcessLiquidity)
		}
		if len(p.Positions) != 1 {
			t.Errorf("%s: positions %v, want the snapshot's own kept", name, p.Positions)
		}
		if err := p.ValidateSchema(c.version); err != nil {
			t.Errorf("%s at version %d: %v", name, c.version, err)
		}
		if again := roundTripBroker(t, p); !slices.Equal(again.Unreadable, c.want) {
			t.Errorf("%s: a re-encoded payload reads unreadable %v, want %v", name, again.Unreadable, c.want)
		}
	}
	var stated event.BrokerSnapshotPayload
	if err := json.Unmarshal(edited(t, v1, map[string]any{"net_liquidation": 0, "excess_liquidity": 0}), &stated); err != nil {
		t.Fatal(err)
	}
	if len(stated.Unreadable) != 0 {
		t.Errorf("stated zero balances read unreadable %v; IBKR's own zero is evidence", stated.Unreadable)
	}
}

// An as-of-close snapshot that leaves net liquidation out but states IBKR's
// figure at the read is refused, as one whose producer listed net
// liquidation unreadable beside that figure is: nothing is rewritten. So is
// one stamped at its read time with the figure stated.
func TestAnUnstatedNetLiquidationBesideAFigureAtTheReadIsRefused(t *testing.T) {
	readTime := readTimeSnapshot()
	for name, raw := range map[string][]byte{
		"as of the close, omitted":  withKey(t, postCloseSnapshot(), "net_liquidation", nil, true),
		"as of the close, null":     withKey(t, postCloseSnapshot(), "net_liquidation", nil, false),
		"at the read time, omitted": withKey(t, readTime, "net_liquidation", nil, true),
	} {
		var p event.BrokerSnapshotPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			continue
		}
		if err := p.ValidateSchema(event.BrokerSnapshotReadAtVersion); err == nil {
			t.Errorf("%s: accepted with net liquidation %v and %v at the read; want it refused", name, p.NetLiquidation, p.ReadNetLiquidation)
		}
	}
	// A figure at the read stated as zero is stated too.
	for name, raw := range map[string][]byte{
		"as of the close, omitted, zero at the read": edited(t, postCloseSnapshot(), map[string]any{"read_net_liquidation": 0}, "net_liquidation"),
		"as of the close, null, zero at the read":    edited(t, postCloseSnapshot(), map[string]any{"read_net_liquidation": 0, "net_liquidation": nil}),
	} {
		var p event.BrokerSnapshotPayload
		if err := json.Unmarshal(raw, &p); err == nil && p.ValidateSchema(event.BrokerSnapshotReadAtVersion) == nil {
			t.Errorf("%s: accepted; want it refused", name)
		}
	}
	v1 := validBrokerSnapshot()
	v1.ReadNetLiquidation = 8530
	var p event.BrokerSnapshotPayload
	if err := json.Unmarshal(withKey(t, v1, "net_liquidation", nil, true), &p); err == nil && p.ValidateSchema(event.BrokerSnapshotSchemaVersion) == nil {
		t.Error("a version-1 snapshot with a figure at the read was accepted")
	}
}

func TestADuplicateTopLevelKeyIsRefused(t *testing.T) {
	cash := validReconciliation()
	for name, raw := range map[string][]byte{
		"total cash, then null":         withLeadingKey(t, unreadableCash(), "total_cash", "25"),
		"total cash null, then a value": withLeadingKey(t, cash, "total_cash", "null"),
		"total cash in capitals":        withLeadingKey(t, cash, "TOTAL_CASH", "7"),
		"total cash with a long s":      withLeadingKey(t, cash, "total_ca\u017fh", "7"),
		"unreadable twice":              withLeadingKey(t, validReconciliation(), "unreadable", `["total-cash"]`),
		"currency twice":                withLeadingKey(t, cash, "currency", `"EUR"`),
		"account id twice":              withLeadingKey(t, cash, "account_id", `"other"`),
	} {
		var p event.ReconciliationPayload
		if err := json.Unmarshal(raw, &p); err == nil || !strings.Contains(err.Error(), "more than once") {
			t.Errorf("reconciliation, %s: err = %v, want the duplicate key refused", name, err)
		}
	}
	snapshot := validBrokerSnapshot()
	for name, raw := range map[string][]byte{
		"net liquidation twice":             withLeadingKey(t, snapshot, "net_liquidation", "1"),
		"net liquidation in mixed case":     withLeadingKey(t, snapshot, "Net_Liquidation", "null"),
		"excess liquidity with a long s":    withLeadingKey(t, snapshot, "exce\u017fs_liquidity", "0"),
		"market open twice":                 withLeadingKey(t, snapshot, "market_open", "false"),
		"open orders twice":                 withLeadingKey(t, snapshot, "open_orders", "[]"),
		"unreadable twice":                  withLeadingKey(t, snapshot, "unreadable", `["net-liquidation"]`),
		"net liquidation at the read twice": withLeadingKey(t, postCloseSnapshot(), "read_net_liquidation", "1"),
	} {
		var p event.BrokerSnapshotPayload
		if err := json.Unmarshal(raw, &p); err == nil || !strings.Contains(err.Error(), "more than once") {
			t.Errorf("broker snapshot, %s: err = %v, want the duplicate key refused", name, err)
		}
	}
	// One key in another case, with no duplicate, is the field Go matches it
	// to; presence agrees with the value used.
	var single event.ReconciliationPayload
	if err := json.Unmarshal(edited(t, cash, map[string]any{"Total_Cash": 25}, "total_cash"), &single); err != nil {
		t.Fatal(err)
	}
	if !single.Readable(event.ReconciliationComponentCash) || single.TotalCash != 25 {
		t.Errorf("a single key in another case reads unreadable %v, cash %v; want 25 read", single.Unreadable, single.TotalCash)
	}
}

func mustMarshal(t *testing.T, p any) []byte {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func unreadableCash() event.ReconciliationPayload {
	p := validReconciliation()
	p.Unreadable, p.TotalCash, p.Currency = []string{event.ReconciliationComponentCash}, 0, ""
	return p
}

func unreadableOrders() event.BrokerSnapshotPayload {
	p := validBrokerSnapshot()
	p.Unreadable, p.OpenOrders = []string{event.BrokerComponentOpenOrders}, nil
	return p
}

func unreadableNL() event.BrokerSnapshotPayload {
	p := validBrokerSnapshot()
	p.Unreadable, p.NetLiquidation = []string{event.BrokerComponentNetLiquidation}, 0
	return p
}

func scaled(positions []event.AccountPosition) []event.AccountPosition {
	out := make([]event.AccountPosition, len(positions))
	for i, position := range positions {
		position.Quantity *= event.FractionalQuantityScale
		out[i] = position
	}
	return out
}

func roundTripReconciliation(t *testing.T, p event.ReconciliationPayload) event.ReconciliationPayload {
	t.Helper()
	var again event.ReconciliationPayload
	if err := json.Unmarshal(mustMarshal(t, p), &again); err != nil {
		t.Fatal(err)
	}
	return again
}

func roundTripBroker(t *testing.T, p event.BrokerSnapshotPayload) event.BrokerSnapshotPayload {
	t.Helper()
	var again event.BrokerSnapshotPayload
	if err := json.Unmarshal(mustMarshal(t, p), &again); err != nil {
		t.Fatal(err)
	}
	return again
}
