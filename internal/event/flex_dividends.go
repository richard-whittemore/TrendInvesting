package event

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// The Flex reader's dividends-file record (adapter/ibkr/flex.py
// DIVIDEND_RECORD): its own shape and never an engine event, so neither is an
// Envelope's type or version (ADR 0019, amended 2026-12-12).
const (
	flexDividendType                 = "ibkr-flex.dividend"
	flexDividendSchemaVersion uint32 = 1
	flexDividendKind                 = "dividend"
)

// The postings a dividends-file record may be (adapter/ibkr/flex.py
// DIVIDEND_POSTINGS): the dividend, or the tax withheld from it.
const (
	FlexDividendPosting    = "dividend"
	FlexWithholdingPosting = "withholding-tax"
)

// flexCurrency is a currency as the reader writes it.
var flexCurrency = regexp.MustCompile(`^[A-Z]{3}$`)

// FlexDividendRow is one IBKR dividend or withholding-tax row as IBKR
// states it (ADR 0019, amended 2026-12-12). Symbol is the ticker IBKR names,
// not an instrument ID; CashAmount is money in positive and money out
// negative, so a withholding is negative; a row IBKR dates by day alone has
// that day's New York midnight as its EffectiveAt.
type FlexDividendRow struct {
	Kind          string
	Posting       string
	Symbol        string
	EffectiveAt   time.Time
	CashAmount    float64
	Currency      string
	TransactionID string
}

// FlexDividendRecord is one line of the Flex reader's dividends file
// (adapter/ibkr/flex.py DIVIDENDS_NAME) under the ID the reader gave it.
// Restatement is 0 for the row's first record and n for its nth restatement,
// whose value replaces the earlier one; a restatement to 0 reverses it.
//
// It is not a journalled dividend: a market.corporate-action refuses a
// negative amount and one of 0 (CorporateActionPayload), both of which a
// record may state.
type FlexDividendRecord struct {
	ID          string
	Row         FlexDividendRow
	Restatement int
}

// flexDividendLineRow is a record's payload as the reader writes it.
// CashAmount is a pointer so a missing amount is refused: read as 0, it
// would turn a restatement into a reversal.
type flexDividendLineRow struct {
	Kind          string    `json:"kind"`
	Posting       string    `json:"posting"`
	Symbol        string    `json:"symbol"`
	EffectiveAt   time.Time `json:"effective_at"`
	CashAmount    *float64  `json:"cash_amount"`
	Currency      string    `json:"currency"`
	TransactionID string    `json:"transaction_id"`
}

// DecodeFlexDividends reads the Flex reader's dividends file, raw, one
// record a line in the file's order, each checked as the reader writes it
// (adapter/ibkr/flex.py read_dividends). A dividend and its withholding are
// two records, never netted here (ADR 0019, amended 2026-12-12). A row's
// first record is under its own ID, and each restatement after it is
// numbered in turn, so an ID written twice is refused whether or not its
// figure changed. The file is refused whole, naming the line, when one line
// is not so, and when it does not end with a whole line: a dividend the
// engine cannot read is never skipped (ADR 0019, "Explained means").
func DecodeFlexDividends(raw []byte) ([]FlexDividendRecord, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[len(raw)-1] != '\n' {
		return nil, errors.New("the dividends file does not end with a whole line")
	}
	lines := bytes.Split(raw[:len(raw)-1], []byte("\n"))
	records := make([]FlexDividendRecord, 0, len(lines))
	restatements := map[string]int{}
	for n, line := range lines {
		r, err := decodeFlexDividendLine(line)
		base := FlexLedgerIDPrefix + r.Row.TransactionID
		if err == nil {
			seen, ok := restatements[base]
			switch {
			case !ok && r.Restatement != 0:
				err = fmt.Errorf("%s restates a dividend the file has not recorded", r.ID)
			case ok && r.Restatement != seen+1:
				err = fmt.Errorf("%s is not %s's next record, restatement %d", r.ID, base, seen+1)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("the dividends file line %d is not a dividend as the reader writes it: %w", n+1, err)
		}
		restatements[base] = r.Restatement
		records = append(records, r)
	}
	return records, nil
}

func decodeFlexDividendLine(line []byte) (FlexDividendRecord, error) {
	var l flexLedgerLine
	if err := DecodeStrict(line, &l); err != nil {
		return FlexDividendRecord{}, err
	}
	if l.Type != flexDividendType || l.SchemaVersion != flexDividendSchemaVersion || l.Source != FlexSource {
		return FlexDividendRecord{}, fmt.Errorf("it is %s version %d from %q, not %s version %d from %s", l.Type, l.SchemaVersion, l.Source, flexDividendType, flexDividendSchemaVersion, FlexSource)
	}
	var p flexDividendLineRow
	if err := DecodeStrict(l.Payload, &p); err != nil {
		return FlexDividendRecord{}, fmt.Errorf("its payload: %w", err)
	}
	base, restatement, ok := FlexCostID(l.ID)
	if !ok || base != FlexLedgerIDPrefix+p.TransactionID {
		return FlexDividendRecord{}, fmt.Errorf("its ID %q is not %s and its transaction ID %q, or a restatement of it", l.ID, FlexLedgerIDPrefix, p.TransactionID)
	}
	if (restatement == 0) != (l.Note == "") || (restatement > 0 && !strings.HasPrefix(l.Note, FlexCostRestatedNote)) {
		return FlexDividendRecord{}, fmt.Errorf("note %q is not one the reader writes on record %s", l.Note, l.ID)
	}
	if err := p.validate(restatement > 0); err != nil {
		return FlexDividendRecord{}, err
	}
	if !l.EventTime.Equal(p.EffectiveAt) {
		return FlexDividendRecord{}, fmt.Errorf("its event time %s is not its effective time %s", l.EventTime.UTC().Format(time.RFC3339), p.EffectiveAt.UTC().Format(time.RFC3339))
	}
	return FlexDividendRecord{ID: l.ID, Restatement: restatement, Row: FlexDividendRow{
		Kind: p.Kind, Posting: p.Posting, Symbol: p.Symbol, EffectiveAt: p.EffectiveAt,
		CashAmount: *p.CashAmount, Currency: p.Currency, TransactionID: p.TransactionID,
	}}, nil
}

// validate checks each field is one the reader writes (adapter/ibkr/flex.py
// _dividend_as_written); only a restatement may state an amount of 0.
func (p flexDividendLineRow) validate(restated bool) error {
	var errs []error
	if p.Kind != flexDividendKind {
		errs = append(errs, fmt.Errorf("kind %q is not %s", p.Kind, flexDividendKind))
	}
	if p.Posting != FlexDividendPosting && p.Posting != FlexWithholdingPosting {
		errs = append(errs, fmt.Errorf("posting %q is not %s or %s", p.Posting, FlexDividendPosting, FlexWithholdingPosting))
	}
	if p.Symbol == "" || p.Symbol != strings.TrimSpace(p.Symbol) {
		errs = append(errs, fmt.Errorf("symbol %q is empty or has spaces round it", p.Symbol))
	}
	errs = append(errs, wholeSecondTime("effective at", p.EffectiveAt)...)
	switch {
	case p.CashAmount == nil:
		errs = append(errs, errors.New("it states no cash amount"))
	case !isFinite(*p.CashAmount) || (*p.CashAmount == 0 && !restated):
		errs = append(errs, fmt.Errorf("cash amount %v is not finite, or is 0 on a record that restates nothing", *p.CashAmount))
	}
	if !flexCurrency.MatchString(p.Currency) {
		errs = append(errs, fmt.Errorf("currency %q is not three capital letters", p.Currency))
	}
	return errors.Join(errs...)
}
