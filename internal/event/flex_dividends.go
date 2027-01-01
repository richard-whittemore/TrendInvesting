package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The Flex reader's dividends-file record (adapter/ibkr/flex.py
// DIVIDEND_RECORD): its own shape and never an engine event, so neither is an
// Envelope's type or version (ADR 0019, amended 2026-12-12). The type has an
// event type's name because the record crosses from one program to another,
// so its wire form needs a fixture too (ADR 0015).
const (
	flexDividendEventType            = "ibkr-flex.dividend"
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

// flexEscape is one JSON escape: a surrogate pair, half a pair alone (its
// one group), or any other.
var flexEscape = regexp.MustCompile(`\\(?:u[dD][89abAB][[:xdigit:]]{2}\\u[dD][c-fC-F][[:xdigit:]]{2}|(u[dD][89a-fA-F][[:xdigit:]]{2})|.)`)

// flexStampLayout is a time as the reader writes it (adapter/ibkr/flex.py
// _stamp).
const flexStampLayout = "2006-01-02T15:04:05Z"

// flexDividendPayloadFields are the fields of a record's payload, spelled as
// the reader writes them (adapter/ibkr/flex.py DIVIDEND_PAYLOAD_FIELDS).
var flexDividendPayloadFields = []string{"kind", "posting", "symbol", "effective_at", "cash_amount", "currency", "transaction_id"}

// FlexDividendRow is one IBKR dividend or withholding-tax row as IBKR
// states it (ADR 0019, amended 2026-12-12). Symbol is the ticker IBKR names,
// not an instrument ID; CashAmount is the amount as IBKR states it, its sign
// not checked against Posting; a row IBKR dates by day alone has that day's
// New York midnight as its EffectiveAt.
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

// flexDividendLine is a record as the reader writes it, its time kept as
// text so that another spelling of the same time is refused.
type flexDividendLine struct {
	ID            string          `json:"id"`
	Type          string          `json:"type"`
	SchemaVersion uint32          `json:"schema_version"`
	EventTime     string          `json:"event_time"`
	Source        string          `json:"source"`
	Payload       json.RawMessage `json:"payload"`
	Note          string          `json:"note"`
}

// flexDividendLineRow is a record's payload as the reader writes it.
// CashAmount is a pointer so a missing amount is refused: read as 0, it
// would turn a restatement into a reversal.
type flexDividendLineRow struct {
	Kind          string          `json:"kind"`
	Posting       string          `json:"posting"`
	Symbol        string          `json:"symbol"`
	EffectiveAt   string          `json:"effective_at"`
	CashAmount    *dividendAmount `json:"cash_amount"`
	Currency      string          `json:"currency"`
	TransactionID string          `json:"transaction_id"`
}

// DecodeFlexDividends reads the Flex reader's dividends file, raw, one
// record a line in the file's order, each checked as the reader writes it
// (adapter/ibkr/flex.py read_dividends). Both readers refuse these lines: a
// field stated twice even when both agree, a time not in flexStampLayout,
// the first second of the year 1, Go's zero time, and an amount outside the
// length or exponent bounds of checkJSONDecimal (the reader's
// _ledger_number). Within those bounds the amount must equal the shortest
// round-trip decimal of the float64 it decodes to (dividendAmount,
// DecimalRat, ADR 0019). It reads 1.00 and refuses 0.1000000000000000055.
// A dividend and its withholding are two records, never netted here (ADR
// 0019, amended 2026-12-12). One difference stays: this reader also refuses
// a transaction ID with white space at either end (validateDividendTransactionID),
// which read_dividends' _own_transaction_id takes. The reader never writes
// one, since _cash_statement refuses such an ID when it parses the
// statement, so the stricter check here only fails closed.
// A row's first record is under its own ID, and each
// restatement after it is numbered in turn, so an ID written twice is refused
// whether or not its figure changed. The file is refused whole, naming the
// line, when one line is not so, and when it does not end with a whole line:
// a dividend the engine cannot read is never skipped (ADR 0019, "Explained
// means").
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

// flexTextAsWritten checks that line, one line of any of the Flex reader's
// three files, is text encoding/json reads as the file states it: it reads a
// byte that is not UTF-8, and half a surrogate pair escaped alone, as U+FFFD
// (adapter/ibkr/flex.py _ledger_record refuses the same lines).
func flexTextAsWritten(line []byte) error {
	if !utf8.Valid(line) {
		return errors.New("it is not UTF-8 text")
	}
	for _, escape := range flexEscape.FindAllSubmatch(line, -1) {
		if escape[1] != nil {
			return fmt.Errorf("it escapes half a surrogate pair alone, %s", escape[0])
		}
	}
	return nil
}

func decodeFlexDividendLine(line []byte) (FlexDividendRecord, error) {
	if err := flexTextAsWritten(line); err != nil {
		return FlexDividendRecord{}, err
	}
	var l flexDividendLine
	stated, err := decodeFlexObject(line, flexRecordFields, &l)
	if err != nil {
		return FlexDividendRecord{}, err
	}
	if l.Type != flexDividendEventType || l.SchemaVersion != flexDividendSchemaVersion || l.Source != FlexSource {
		return FlexDividendRecord{}, fmt.Errorf("it is %s version %d from %q, not %s version %d from %s", l.Type, l.SchemaVersion, l.Source, flexDividendEventType, flexDividendSchemaVersion, FlexSource)
	}
	var p flexDividendLineRow
	if _, err := decodeFlexObject(l.Payload, flexDividendPayloadFields, &p); err != nil {
		return FlexDividendRecord{}, fmt.Errorf("its payload: %w", err)
	}
	if err := validateDividendTransactionID(p.TransactionID); err != nil {
		return FlexDividendRecord{}, fmt.Errorf("its ID %q: %w", l.ID, err)
	}
	restatement, ok := flexRecordRevision(l.ID, p.TransactionID)
	if !ok {
		return FlexDividendRecord{}, fmt.Errorf("its ID %q is not %s and its transaction ID %q, or a restatement of it", l.ID, FlexLedgerIDPrefix, p.TransactionID)
	}
	if (restatement == 0 && stated["note"] != nil) || (restatement > 0 && !strings.HasPrefix(l.Note, FlexCostRestatedNote)) {
		return FlexDividendRecord{}, fmt.Errorf("note %q is not one the reader writes on record %s", l.Note, l.ID)
	}
	if err := p.validate(restatement > 0); err != nil {
		return FlexDividendRecord{}, err
	}
	effectiveAt, err := parseFlexStamp(p.EffectiveAt)
	if err != nil {
		return FlexDividendRecord{}, fmt.Errorf("effective at %w", err)
	}
	if l.EventTime != p.EffectiveAt {
		return FlexDividendRecord{}, fmt.Errorf("its event time %q is not its effective time %q", l.EventTime, p.EffectiveAt)
	}
	return FlexDividendRecord{ID: l.ID, Restatement: restatement, Row: FlexDividendRow{
		Kind: p.Kind, Posting: p.Posting, Symbol: p.Symbol, EffectiveAt: effectiveAt,
		CashAmount: float64(*p.CashAmount), Currency: p.Currency, TransactionID: p.TransactionID,
	}}, nil
}

// parseFlexStamp reads a time in exactly the form the reader writes
// (flexStampLayout). time.Parse alone also takes a part second and a short
// hour, so the time is written back and compared. Go's zero time, the first
// second of the year 1, is refused with the year 0 before it.
func parseFlexStamp(text string) (time.Time, error) {
	at, err := time.Parse(flexStampLayout, text)
	if err != nil || at.Format(flexStampLayout) != text || !at.After(time.Time{}) {
		return time.Time{}, fmt.Errorf("%q is not a whole second as the reader writes it, %s", text, flexStampLayout)
	}
	return at, nil
}

// flexStrips reports whether Python's str.strip removes r: Unicode's white
// space, and the four separators U+001C to U+001F that Go does not count.
func flexStrips(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// validateDividendTransactionID checks the identifier as stated in either
// dividend format (ADR 0019, "signed Flex dividend postings").
func validateDividendTransactionID(id string) error {
	if id == "" || strings.TrimFunc(id, flexStrips) != id || strings.Contains(id, FlexCostRestated) {
		return errors.New("dividend transaction_id is empty, padded or contains the restatement suffix")
	}
	return nil
}

// validate checks each field but the time is one the reader writes
// (adapter/ibkr/flex.py _dividend_as_written); only a restatement may state
// an amount of 0.
func (p flexDividendLineRow) validate(restated bool) error {
	var errs []error
	if p.Kind != flexDividendKind {
		errs = append(errs, fmt.Errorf("kind %q is not %s", p.Kind, flexDividendKind))
	}
	if p.Posting != FlexDividendPosting && p.Posting != FlexWithholdingPosting {
		errs = append(errs, fmt.Errorf("posting %q is not %s or %s", p.Posting, FlexDividendPosting, FlexWithholdingPosting))
	}
	if p.Symbol == "" || p.Symbol != strings.TrimFunc(p.Symbol, flexStrips) {
		errs = append(errs, fmt.Errorf("symbol %q is empty or has spaces round it", p.Symbol))
	}
	switch {
	case p.CashAmount == nil:
		errs = append(errs, errors.New("it states no cash amount"))
	case *p.CashAmount == 0 && !restated:
		errs = append(errs, fmt.Errorf("cash amount %v is 0 on a record that restates nothing", *p.CashAmount))
	}
	if !flexCurrency.MatchString(p.Currency) {
		errs = append(errs, fmt.Errorf("currency %q is not three capital letters", p.Currency))
	}
	return errors.Join(errs...)
}
