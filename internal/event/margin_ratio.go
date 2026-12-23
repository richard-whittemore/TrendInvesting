package event

import "fmt"

// marginRatioError refuses a reading whose Excess Liquidity over a positive
// net liquidation is not finite: two individually finite amounts (net
// liquidation 1e-307, Excess Liquidity -100) can divide to an infinity, and
// the margin-cushion alarm has no level for it (ADR 0019, amended
// 2026-10-18: Excess Liquidity over IBKR's own net liquidation; an
// unavailable balance is not zero). A net liquidation of zero or less gives
// no ratio and is not refused here: the alarm reads it as urgent. The IBKR
// adapter marks such a pair's Excess Liquidity unreadable
// (snapshot.margin_balance_problems); this check holds whatever wrote the
// record, an old outbox or a hand-fed input (fail closed, AGENTS.md).
func marginRatioError(excess, netLiquidation float64) error {
	if !(netLiquidation > 0) || !isFinite(excess) || !isFinite(netLiquidation) {
		return nil
	}
	if ratio := excess / netLiquidation; !isFinite(ratio) {
		return fmt.Errorf("excess liquidity %v over net liquidation %v is not a finite ratio", excess, netLiquidation)
	}
	return nil
}

// ValidateMarginRatio refuses a snapshot whose readable Excess Liquidity
// over the net liquidation the margin-cushion alarm reads
// (AlarmNetLiquidation) is not a finite ratio (marginRatioError). A
// snapshot with either balance unreadable carries no ratio and passes. The
// risk gate calls it on every broker snapshot it reads, beside Validate.
func (p BrokerSnapshotPayload) ValidateMarginRatio() error {
	if !p.Readable(BrokerComponentExcessLiquidity) || !p.Readable(BrokerComponentNetLiquidation) {
		return nil
	}
	if err := marginRatioError(p.ExcessLiquidity, p.AlarmNetLiquidation()); err != nil {
		return fmt.Errorf("invalid broker snapshot payload: %w", err)
	}
	return nil
}
