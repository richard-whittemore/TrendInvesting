package event

import (
	"math/big"
	"time"
)

// CashAccountSettlementWindow is the stand-in settlement window of the
// cash-account rule (ADR 0026, amendment of 2026-12-25, "Settlement
// window"): a sale executed within the 7 calendar days before a snapshot's
// as-of, inclusive, counts as unsettled. It covers T+1 (SEC Rule 15c6-1 as
// amended) plus a weekend and holidays, so it excludes more cash than the
// broker would, never less, until a recorded settlement calendar replaces it.
const CashAccountSettlementWindow = 7 * 24 * time.Hour

// UnsettledSaleCredit is a sell fill's gross value rounded up to the cent,
// no commission netted: an upper bound on any credit the broker could post
// for it (ADR 0026, amendment of 2026-12-25, "Budget"), the opposite of
// SaleProceeds. Inputs must be validated and nonnegative.
func UnsettledSaleCredit(quantity, scale int64, price float64) float64 {
	value, _ := quantityCents(quantity, scale, price, true).Float64()
	return value
}

// UnsettledSaleProceeds is U, the sum of UnsettledSaleCredit over the sell
// fills that cannot be shown settled at asOf: those inside the settlement
// window, and any whose FilledAt is zero or after asOf (fail closed). It
// reads only journalled fills and the snapshot's as-of, never the wall
// clock, so a replay or resume derives the same figure (ADR 0026, point 5).
func UnsettledSaleProceeds(fills []TargetWeightFillPayload, asOf time.Time) float64 {
	total := new(big.Rat)
	start := asOf.Add(-CashAccountSettlementWindow)
	for _, f := range fills {
		if f.Side != OrderSideSell {
			continue
		}
		if f.FilledAt.IsZero() || !f.FilledAt.Before(start) {
			total.Add(total, quantityCents(f.Quantity, f.QuantityScale, f.Price, true))
		}
	}
	value, _ := total.Float64()
	return value
}
