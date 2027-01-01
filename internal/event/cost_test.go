package event_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func validCost() event.CostPayload {
	return event.CostPayload{
		Kind: event.CostCommission, Amount: -1, Currency: "USD",
		AsOf: time.Date(2027, 1, 13, 5, 0, 0, 0, time.UTC), TransactionID: "900000106",
	}
}

func TestCostValidation(t *testing.T) {
	if err := validCost().ValidateSchema(event.CostSchemaVersion); err != nil {
		t.Fatalf("a valid cost: %v", err)
	}
	for _, kind := range event.CostKinds() {
		c := validCost()
		c.Kind = kind
		if err := c.ValidateSchema(event.CostSchemaVersion); err != nil {
			t.Errorf("kind %q: %v", kind, err)
		}
	}
	tests := []struct {
		name   string
		mutate func(*event.CostPayload)
		want   string
	}{
		{"unknown kind", func(c *event.CostPayload) { c.Kind = "dividend" }, "kind"},
		{"no amount", func(c *event.CostPayload) { c.Amount = 0 }, "non-zero"},
		{"nan amount", func(c *event.CostPayload) { c.Amount = math.NaN() }, "finite"},
		{"no currency", func(c *event.CostPayload) { c.Currency = "" }, "currency"},
		{"no time", func(c *event.CostPayload) { c.AsOf = time.Time{} }, "as of"},
		{"no transaction id", func(c *event.CostPayload) { c.TransactionID = "" }, "transaction id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validCost()
			tt.mutate(&c)
			err := c.ValidateSchema(event.CostSchemaVersion)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want one naming %q", err, tt.want)
			}
		})
	}
	if err := validCost().ValidateSchema(2); err == nil {
		t.Error("a version this build does not know validated")
	}
}

// TestFlexCostIDKeepsItsAcceptedSet checks that a costs ledger ID whose
// transaction overlaps the prefix or the restatement mark is refused as
// before: account.cost is live, so a build under the same rules version must
// decide each recorded cost the same way (ADR 0016). An original whose
// transaction ends in ":restated" is still read. FlexCostID no longer splits
// an empty transaction's restatement, which ValidateRecord refused already.
func TestFlexCostIDKeepsItsAcceptedSet(t *testing.T) {
	for _, tc := range []struct {
		tx             string
		acceptOriginal bool
	}{{"restated:7", false}, {"restated:7 ", false}, {"T:restated", true}, {" T:restated", true}} {
		tx, base := tc.tx, "ibkr-flex:"+tc.tx
		for _, suffix := range []string{"", ":restated:1"} {
			p := validCost()
			p.TransactionID = tx
			want := suffix == "" && tc.acceptOriginal
			if err := p.ValidateRecord(base + suffix); (err == nil) != want {
				t.Errorf("cost record %q of transaction %q: got %v, want accepted=%t", base+suffix, tx, err, want)
			}
		}
		raw := strings.ReplaceAll(costLine+"\n"+restatedLine("1", "0")+"\n", "C1", tx)
		if records, err := event.DecodeFlexCosts([]byte(raw)); records != nil || err == nil {
			t.Errorf("%q: got %+v, %v, want the costs ledger refused", tx, records, err)
		}
	}
	for _, id := range []string{
		"C1", "ibkr-flex:", "ibkr-flex::restated:1", "ibkr-flex:restated:7",
		"ibkr-flex:C1:restated:1:restated:2", "ibkr-flex:C1:restated:restated:restated:1",
		"ibkr-flex:C1:restated:01", "ibkr-flex:C1:restated:-1",
	} {
		if _, _, ok := event.FlexCostID(id); ok {
			t.Errorf("accepted invalid cost ID %s", id)
		}
	}
	p := validCost()
	p.TransactionID = ""
	if p.ValidateRecord("ibkr-flex::restated:1") == nil {
		t.Error("accepted a restatement of an empty transaction")
	}
	for id, want := range map[string]int{"ibkr-flex:C1": 0, "ibkr-flex:C1:restated:2": 2} {
		if base, n, ok := event.FlexCostID(id); !ok || base != "ibkr-flex:C1" || n != want {
			t.Errorf("FlexCostID(%q) = %q, %d, %t", id, base, n, ok)
		}
	}
}
