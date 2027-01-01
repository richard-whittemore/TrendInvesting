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

// TestFlexCostIDBindsTheWholeTransaction checks that a mark crossing the
// prefix or suffix does not split the transaction ID (ADR 0019, "signed
// Flex dividend postings").
func TestFlexCostIDBindsTheWholeTransaction(t *testing.T) {
	for _, tx := range []string{"restated:7", "T:restated"} {
		p := validCost()
		p.TransactionID = tx
		base := "ibkr-flex:" + tx
		for _, id := range []string{base, base + ":restated:1"} {
			if err := p.ValidateRecord(id); err != nil {
				t.Errorf("cost record %q: %v", id, err)
			}
		}
		raw := strings.ReplaceAll(costLine+"\n"+restatedLine("1", "10.0")+"\n", "C1", tx)
		records, err := event.DecodeFlexCosts([]byte(raw))
		if err != nil || len(records) != 2 || records[0].ID != base || records[0].Restatement != 0 ||
			records[1].ID != base+":restated:1" || records[1].Restatement != 1 || records[1].Payload.Amount != 10 {
			t.Errorf("%q: got %+v, %v, want the cost and its first correction to 10", tx, records, err)
		}
	}
}

func TestFlexCostIDRefusesInvalidTransactionsAndRestatements(t *testing.T) {
	p := validCost()
	for _, tx := range []string{"", "restated:7 ", " T:restated", "C1:restated:1"} {
		p.TransactionID = tx
		for _, suffix := range []string{"", ":restated:1"} {
			id := "ibkr-flex:" + tx + suffix
			if p.ValidateRecord(id) == nil {
				t.Errorf("accepted %q for invalid transaction %q", id, tx)
			}
		}
		raw := strings.ReplaceAll(costLine+"\n"+restatedLine("1", "0")+"\n", "C1", tx)
		if records, err := event.DecodeFlexCosts([]byte(raw)); records != nil || err == nil {
			t.Errorf("%q: got %+v, %v, want the costs ledger refused", tx, records, err)
		}
	}
	p.TransactionID = "C1"
	for _, id := range []string{
		"C1", "ibkr-flex:", "ibkr-flex::restated:1", "ibkr-flex:restated:7",
		"ibkr-flex:C1:restated:1:restated:2", "ibkr-flex:C1:restated:restated:restated:1",
		"ibkr-flex:C1:restated:01", "ibkr-flex:C1:restated:0", "ibkr-flex:C1:restated:-1",
		"ibkr-flex:C1:restated:+1", "ibkr-flex:C1:restated:9223372036854775808",
	} {
		if p.ValidateRecord(id) == nil {
			t.Errorf("accepted invalid cost ID %s", id)
		}
	}
}
