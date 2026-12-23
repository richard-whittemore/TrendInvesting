package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// MarginReadingEventType identifies one reading of the margin account's
// cushion while the market is open: IBKR's Excess Liquidity and its own net
// liquidation from one download (plan.md section 5, "A margin-cushion
// alarm"; ADR 0026, point 6, note of 2026-12-15). It is an input only the
// margin-cushion alarm reads. It carries no holding, order or mark, so
// nothing is sized or checked from it, and it is never the account's latest
// broker snapshot (ADR 0019, amendment of 2026-10-17, reading 1).
const MarginReadingEventType = "account.margin.reading"

// MarginReadingSchemaVersion is the current schema version of MarginReadingPayload.
const MarginReadingSchemaVersion uint32 = 1

// MarginReadingCurrency is the one currency a margin reading is stated in: a
// value IBKR gives in another is no reading, and no record is made of it.
const MarginReadingCurrency = "USD"

// MarginReadingPayload is the two amounts the margin-cushion alarm compares,
// read together at AsOf, IBKR's server time after the download, a whole
// second. Every field is required: a value that could not be read means no
// record, since an unavailable balance is not zero (ADR 0019).
type MarginReadingPayload struct {
	AccountID string    `json:"account_id"`
	AsOf      time.Time `json:"as_of"`
	Currency  string    `json:"currency"`
	// NetLiquidation is recorded as IBKR reports it, zero or less included,
	// which the alarm treats as urgent.
	NetLiquidation  float64 `json:"net_liquidation"`
	ExcessLiquidity float64 `json:"excess_liquidity"`
}

// UnmarshalJSON decodes the reading and requires both amounts to be stated:
// one left out or null would read as zero, a value IBKR never gave (ADR
// 0019, "An unavailable balance is not zero").
func (p *MarginReadingPayload) UnmarshalJSON(raw []byte) error {
	type plain MarginReadingPayload
	var stated struct {
		plain
		NetLiquidation  *float64 `json:"net_liquidation"`
		ExcessLiquidity *float64 `json:"excess_liquidity"`
	}
	if err := json.Unmarshal(raw, &stated); err != nil {
		return err
	}
	if stated.NetLiquidation == nil || stated.ExcessLiquidity == nil {
		return errors.New("margin reading payload: net_liquidation and excess_liquidity must be stated")
	}
	*p = MarginReadingPayload(stated.plain)
	p.NetLiquidation, p.ExcessLiquidity = *stated.NetLiquidation, *stated.ExcessLiquidity
	return nil
}

// Validate checks the account, the read time, the currency, both amounts,
// and that their ratio over a positive net liquidation is finite
// (marginRatioError).
func (p MarginReadingPayload) Validate() error {
	var errs []error
	if p.AccountID == "" {
		errs = append(errs, errors.New("account id is required"))
	}
	errs = append(errs, wholeSecondTime("as of", p.AsOf)...)
	if p.Currency != MarginReadingCurrency {
		errs = append(errs, fmt.Errorf("currency %q is not %s", p.Currency, MarginReadingCurrency))
	}
	if !isFinite(p.NetLiquidation) {
		errs = append(errs, errors.New("net liquidation must be finite"))
	}
	if !isFinite(p.ExcessLiquidity) {
		errs = append(errs, errors.New("excess liquidity must be finite"))
	}
	errs = append(errs, marginRatioError(p.ExcessLiquidity, p.NetLiquidation))
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid margin reading payload: %w", err)
	}
	return nil
}
