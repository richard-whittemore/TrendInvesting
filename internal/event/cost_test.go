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

func TestFlexCostIDPreservesTransactionBoundaries(t *testing.T) {
	for _, tx := range []string{"restated:7", "T:restated"} {
		base := "ibkr-flex:" + tx
		for n, suffix := range []string{"", ":restated:1"} {
			id := base + suffix
			got, revision, ok := event.FlexCostID(id)
			if !ok || got != base || revision != n {
				t.Errorf("FlexCostID(%q) = %q, %d, %t", id, got, revision, ok)
			}
		}
		raw := strings.ReplaceAll(costLine+"\n"+restatedLine("1", "0")+"\n", "C1", tx)
		records, err := event.DecodeFlexCosts([]byte(raw))
		if err != nil || len(records) != 2 || records[0].Restatement != 0 || records[1].Restatement != 1 {
			t.Errorf("%s: got %+v, %v", tx, records, err)
		}
	}
	for _, id := range []string{
		"C1", "ibkr-flex:", "ibkr-flex::restated:1",
		"ibkr-flex:C1:restated:1:restated:2", "ibkr-flex:C1:restated:restated:restated:1",
		"ibkr-flex:C1:restated:01", "ibkr-flex:C1:restated:-1",
	} {
		if _, _, ok := event.FlexCostID(id); ok {
			t.Errorf("accepted invalid cost ID %s", id)
		}
	}
	p := validCost()
	p.TransactionID = "C1:restated:1"
	if p.ValidateRecord("ibkr-flex:C1:restated:1:restated:2") == nil {
		t.Error("accepted a transaction containing the reserved delimiter")
	}
}
