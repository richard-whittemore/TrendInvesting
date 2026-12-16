package orderplan_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// TestCommittedAgreesWithTheSharedCashFixture holds the engine's sum to the
// baskets the IBKR adapter's own cash check is held to
// (adapter/ibkr/tests/test_limits.py, CommittedCash): the two checks are
// separate code and must answer each buy alike (ADR 0026, point 3, "how the
// adapter's check is built"). Cash is the snapshot's plus the sells'
// proceeds. A fractional buy carries no rounding slack here: the engine adds
// it and the adapter does not (ADR 0026, "Per-execution rounding reserve").
// Every figure is synthetic.
func TestCommittedAgreesWithTheSharedCashFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/committed_cash.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name  string  `json:"name"`
		Cash  float64 `json:"cash"`
		Sells []struct {
			Quantity   int64   `json:"quantity"`
			Price      float64 `json:"price"`
			Commission float64 `json:"commission"`
		} `json:"sells"`
		MaxFees       float64 `json:"max_fees"`
		QuantityScale int64   `json:"quantity_scale"`
		Buys          []struct {
			Quantity   int64   `json:"quantity"`
			LimitPrice float64 `json:"limit_price"`
		} `json:"buys"`
		Fits []bool `json:"fits"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("the fixture holds no basket")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			if len(tc.Buys) == 0 || len(tc.Fits) != len(tc.Buys) {
				t.Fatalf("%d answers for %d buys", len(tc.Fits), len(tc.Buys))
			}
			budget := orderplan.NewBudget(tc.Cash)
			for _, s := range tc.Sells {
				budget.AddProceeds(event.SaleProceeds(s.Quantity, tc.QuantityScale, s.Price, s.Commission))
			}
			committed := orderplan.NewCommitted(budget.Remaining())
			for i, b := range tc.Buys {
				order := buy("AAA", b.Quantity, b.LimitPrice)
				order.QuantityScale = tc.QuantityScale
				cost := orderplan.BuyReservation(order, tc.MaxFees)
				if got := committed.Fits(cost); got != tc.Fits[i] {
					t.Errorf("buy %d of cost %v after %v against %v: fits %v, want %v", i+1, cost, committed.Total(), committed.Cash(), got, tc.Fits[i])
				}
				if tc.Fits[i] {
					committed.Add(cost)
				}
			}
		})
	}
}
