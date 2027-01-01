package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DividendEventType identifies one signed Flex cash posting (ADR 0019,
// amended 2026-12-31). The backtest uses market.corporate-action (ADR 0024).
const DividendEventType = "account.dividend"

// DividendSchemaVersion is the first version of DividendPayload (ADR 0019,
// "signed Flex dividend postings").
const DividendSchemaVersion uint32 = 1

// DividendPayload preserves the broker's symbol and signed amount for one
// dividend, payment in lieu or withholding row (ADR 0019). Symbol names the ticker
// and implies no position.
type DividendPayload struct {
	Posting       string    `json:"posting"`
	Symbol        string    `json:"symbol"`
	Amount        float64   `json:"amount"`
	Currency      string    `json:"currency"`
	AsOf          time.Time `json:"as_of"`
	TransactionID string    `json:"transaction_id"`
}

// ValidateSchema checks a first posting. Only ValidateRecord can establish
// that a zero is a reversal (ADR 0019).
func (p DividendPayload) ValidateSchema(version uint32) error {
	return p.validate(version, false)
}

// Validate checks a first posting at DividendSchemaVersion, including the
// nonzero amount required by ADR 0019, "signed Flex dividend postings".
func (p DividendPayload) Validate() error { return p.ValidateSchema(DividendSchemaVersion) }

func (p DividendPayload) validate(version uint32, restated bool) error {
	switch {
	case version != DividendSchemaVersion:
		return fmt.Errorf("dividend schema version %d is not %d", version, DividendSchemaVersion)
	case p.Posting != FlexDividendPosting && p.Posting != FlexWithholdingPosting:
		return fmt.Errorf("invalid dividend posting %q", p.Posting)
	case p.Symbol == "" || strings.TrimFunc(p.Symbol, flexStrips) != p.Symbol:
		return errors.New("dividend symbol is empty or padded")
	case !isFinite(p.Amount):
		return errors.New("dividend amount must be finite")
	case !flexCurrency.MatchString(p.Currency):
		return errors.New("dividend currency must be three capital letters")
	case p.AsOf.IsZero() || !writableTime(p.AsOf):
		return errors.New("dividend as_of must be a nonzero RFC 3339 time")
	}
	if err := validateDividendTransactionID(p.TransactionID); err != nil {
		return err
	}
	if !restated && p.Amount == 0 {
		return errors.New("a first dividend amount must be non-zero")
	}
	return nil
}

// ValidateRecord binds a posting to its Flex ID. The suffix permits a
// reversal without proving that an earlier record exists (ADR 0019).
func (p DividendPayload) ValidateRecord(id string) error {
	_, err := p.record(id, DividendSchemaVersion)
	return err
}

func (p DividendPayload) record(id string, version uint32) (int, error) {
	n, ok := flexRecordRevision(id, p.TransactionID)
	if err := validateDividendTransactionID(p.TransactionID); err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("dividend record ID %q does not match transaction_id %q", id, p.TransactionID)
	}
	if err := p.validate(version, n > 0); err != nil {
		return 0, err
	}
	return n, nil
}

// A dividendAmount retains the stated decimal through the float64 boundary
// (ADR 0019, "signed Flex dividend postings"). Both the dividends file and
// account.dividend refuse amount tokens longer than 64 bytes. A nonzero
// correction rounded to zero would reverse the row.
type dividendAmount float64

func (a *dividendAmount) UnmarshalJSON(raw []byte) error {
	if len(raw) > maxJSONDecimalLength {
		return fmt.Errorf("dividend amount %w", errDecimalLength)
	}
	var amount float64
	if err := json.Unmarshal(raw, &amount); err != nil {
		return fmt.Errorf("dividend amount: %w", err)
	}
	if err := checkJSONDecimal(raw, amount); err != nil {
		return fmt.Errorf("dividend amount %s %w", raw, err)
	}
	*a = dividendAmount(amount)
	return nil
}

var dividendFields = []string{"posting", "symbol", "amount", "currency", "as_of", "transaction_id"}

// DecodeDividendInput reads one account.dividend and its revision number
// (zero for the original). Check the spelling before Go can normalize the
// text, time or amount. No revision history is inferred (ADR 0019).
func DecodeDividendInput(in Envelope) (DividendPayload, int, error) {
	if in.Type != DividendEventType || in.Source != FlexSource {
		return DividendPayload{}, 0, fmt.Errorf("dividend requires type %q and source %q", DividendEventType, FlexSource)
	}
	if err := flexTextAsWritten(in.Payload); err != nil {
		return DividendPayload{}, 0, err
	}
	var fields map[string]json.RawMessage
	if _, err := decodeFlexObject(in.Payload, dividendFields, &fields); err != nil {
		return DividendPayload{}, 0, err
	}
	for _, name := range dividendFields {
		if raw := fields[name]; raw == nil || bytes.Equal(raw, []byte("null")) {
			return DividendPayload{}, 0, fmt.Errorf("dividend states no %s", name)
		}
	}
	if !stateTimestamp.Match(fields["as_of"]) {
		return DividendPayload{}, 0, errors.New("dividend as_of must be RFC 3339 with at most nanosecond precision")
	}
	var row struct {
		DividendPayload
		Amount dividendAmount `json:"amount"`
	}
	if err := DecodeStrict(in.Payload, &row); err != nil {
		return DividendPayload{}, 0, err
	}
	p := row.DividendPayload
	p.Amount = float64(row.Amount)
	n, err := p.record(in.ID, in.SchemaVersion)
	if err != nil {
		return DividendPayload{}, 0, err
	}
	if !in.EventTime.Equal(p.AsOf) {
		return DividendPayload{}, 0, errors.New("dividend event time does not equal as_of")
	}
	return p, n, nil
}

// DividendInputFromFlex maps a decoded row to its signed journal posting
// without netting, rounding or resolving an instrument (ADR 0019).
func DividendInputFromFlex(r FlexDividendRecord) (id string, p DividendPayload) {
	row := r.Row
	return r.ID, DividendPayload{
		Posting: row.Posting, Symbol: row.Symbol, Amount: row.CashAmount,
		Currency: row.Currency, AsOf: row.EffectiveAt, TransactionID: row.TransactionID,
	}
}
