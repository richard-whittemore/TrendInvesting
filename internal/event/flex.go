package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

// FlexSource is the Source of every input the engine reads from the IBKR
// Flex reader's files (adapter/ibkr/flex.py SOURCE): the ledger's cash
// movements, the costs ledger's costs and the reader's status.
const FlexSource = "ibkr-flex"

// FlexLedgerIDPrefix begins a ledger record's ID; the rest is IBKR's
// transaction ID (adapter/ibkr/flex.py ID_PREFIX).
const FlexLedgerIDPrefix = "ibkr-flex:"

// FlexLedgerRecord is one line of the Flex reader's ledger: a deposit or
// withdrawal, account.cash-movement version 2 (CashMovementTransferVersion),
// under the ID the reader gave it.
type FlexLedgerRecord struct {
	ID      string
	Payload CashMovementPayload
}

// flexLedgerLine is a ledger line as the reader writes it (_record).
type flexLedgerLine struct {
	ID            string          `json:"id"`
	Type          string          `json:"type"`
	SchemaVersion uint32          `json:"schema_version"`
	EventTime     time.Time       `json:"event_time"`
	Source        string          `json:"source"`
	Payload       json.RawMessage `json:"payload"`
	Note          string          `json:"note,omitempty"`
}

// The notes the reader writes on a record that reached IBKR's report out of
// order (adapter/ibkr/flex.py NOTES).
var flexLedgerNotes = map[string]bool{
	"": true,
	"a later transfer in the same interval was written first; its equity_before omits this one and is not revised":    true,
	"an earlier transfer in the same interval was written first; its equity_before omits this one and is not revised": true,
}

// DecodeFlexLedger reads the Flex reader's ledger, raw, one record a line,
// each checked as the reader writes it (adapter/ibkr/flex.py read_ledger;
// DecodeFlexLedgerLine), and no ID twice. The ledger is refused whole, naming
// the line, when one line is not so, and when it does not end with a whole
// line: a cash movement the engine cannot read is never skipped (ADR 0019,
// "Explained means").
func DecodeFlexLedger(raw []byte) ([]FlexLedgerRecord, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[len(raw)-1] != '\n' {
		return nil, errors.New("the Flex ledger does not end with a whole line")
	}
	lines := bytes.Split(raw[:len(raw)-1], []byte("\n"))
	records := make([]FlexLedgerRecord, 0, len(lines))
	seen := map[string]bool{}
	for n, line := range lines {
		r, err := DecodeFlexLedgerLine(line)
		if err == nil && seen[r.ID] {
			err = fmt.Errorf("%s is written twice", r.ID)
		}
		if err != nil {
			return nil, fmt.Errorf("the Flex ledger line %d is not a cash movement as the reader writes it: %w", n+1, err)
		}
		seen[r.ID] = true
		records = append(records, r)
	}
	return records, nil
}

// DecodeFlexLedgerLine reads one line of the Flex reader's ledger as the
// reader writes it: text (flexTextAsWritten), exactly its fields, each
// spelled as written and stated once (decodeFlexObject),
// account.cash-movement at version 2 from ibkr-flex, a note the reader writes or none, a payload valid at that
// version with a named basis or none stated, its amount and equity before
// exact as written (ADR 0019), its currency and both times as
// written (flexValuesAsWritten), its ID the prefix and the payload's transaction ID, and its event
// time the payload's as of. A transaction ID holding FlexCostRestated is
// refused: its record could share an ID with a cost's restatement, and the
// engine journals both ledgers by record ID (docs/manual/reconciliation.md,
// "The costs ledger"). It cannot see the lines before this one, so the
// caller must check that the ID is not repeated (DecodeFlexLedger). The
// engine and the reports (internal/report, ParseCashLedger) read the ledger
// by this one rule.
func DecodeFlexLedgerLine(line []byte) (FlexLedgerRecord, error) {
	if err := flexTextAsWritten(line); err != nil {
		return FlexLedgerRecord{}, err
	}
	var l flexLedgerLine
	recordStates, err := decodeFlexObject(line, flexRecordFields, &l)
	if err != nil {
		return FlexLedgerRecord{}, err
	}
	if l.Type != CashMovementEventType || l.SchemaVersion != CashMovementTransferVersion || l.Source != FlexSource {
		return FlexLedgerRecord{}, fmt.Errorf("it is %s version %d from %q, not %s version %d from %s", l.Type, l.SchemaVersion, l.Source, CashMovementEventType, CashMovementTransferVersion, FlexSource)
	}
	if !flexLedgerNotes[l.Note] || (recordStates["note"] != nil) != (l.Note != "") {
		return FlexLedgerRecord{}, fmt.Errorf("note %q is not one the reader writes", l.Note)
	}
	var p CashMovementPayload
	payloadStates, err := decodeFlexObject(l.Payload, flexCashPayloadFields, &p)
	if err != nil {
		return FlexLedgerRecord{}, fmt.Errorf("its payload: %w", err)
	}
	if err := flexValuesAsWritten(line, l.Payload); err != nil {
		return FlexLedgerRecord{}, err
	}
	if payloadStates["equity_before_basis"] != nil && p.EquityBeforeBasis == "" {
		return FlexLedgerRecord{}, errors.New("its equity before basis is stated with no value")
	}
	// A stated number is checked before its value is: 1e-401 decodes to 0,
	// and its refusal must name the bound, not the nonzero amount (ADR 0019,
	// "Quantities and unexplained cash residuals both have zero tolerance").
	// A missing or null field is left to ValidateSchema's reason.
	for _, field := range []struct {
		name  string
		value float64
	}{{"amount", p.Amount}, {"equity_before", p.EquityBefore}} {
		if raw := payloadStates[field.name]; raw != nil && !bytes.Equal(raw, []byte("null")) {
			if err := checkJSONDecimal(raw, field.value); err != nil {
				return FlexLedgerRecord{}, fmt.Errorf("its %s %w", field.name, err)
			}
		}
	}
	if err := p.ValidateSchema(CashMovementTransferVersion); err != nil {
		return FlexLedgerRecord{}, err
	}
	if strings.Contains(p.TransactionID, FlexCostRestated) {
		return FlexLedgerRecord{}, fmt.Errorf("its transaction ID %q holds %q, which marks a restatement's record", p.TransactionID, FlexCostRestated)
	}
	if l.ID != FlexLedgerIDPrefix+p.TransactionID {
		return FlexLedgerRecord{}, fmt.Errorf("its ID %q is not %s and its transaction ID %q", l.ID, FlexLedgerIDPrefix, p.TransactionID)
	}
	if !l.EventTime.Equal(p.AsOf) {
		return FlexLedgerRecord{}, fmt.Errorf("its event time %s is not its as of %s", l.EventTime.UTC().Format(time.RFC3339), p.AsOf.UTC().Format(time.RFC3339))
	}
	return FlexLedgerRecord{ID: l.ID, Payload: p}, nil
}

// CheckFlexTransfer checks that a cash movement recovered from the journal
// carries the identity the engine gives a Flex ledger record when it
// journals one (DecodeFlexLedgerLine): source FlexSource; the envelope ID
// FlexLedgerIDPrefix and the transaction ID; event and recorded times both
// the payload's as of; no causation or correlation ID, which the ledger
// never supplies; and a payload whose text decodes as written
// (RefuseRewrittenText), so the transaction ID is the one recorded. It also
// refuses a transaction ID that is empty, holds FlexCostRestated, or is
// padded with white space Python's str.strip removes (flexStrips, the Flex
// reader's rule); DecodeFlexLedgerLine itself does not refuse a padded one,
// so only this check does. One Flex transaction then has one envelope ID,
// so no two IDs count it twice (ADR 0019, "Explained means").
func CheckFlexTransfer(in Envelope, p CashMovementPayload) error {
	if err := RefuseRewrittenText(in.Payload); err != nil {
		return err
	}
	switch id := p.TransactionID; {
	case in.CausationID != "" || in.CorrelationID != "":
		return fmt.Errorf("it states a provenance link the Flex ledger never supplies: causation %q, correlation %q", in.CausationID, in.CorrelationID)
	case id == "" || strings.TrimFunc(id, flexStrips) != id:
		return fmt.Errorf("its transaction ID %q is empty or padded with white space", id)
	case strings.Contains(id, FlexCostRestated):
		return fmt.Errorf("its transaction ID %q holds %q, which marks a restatement's record", id, FlexCostRestated)
	case in.Source != FlexSource:
		return fmt.Errorf("its source %q is not %s", in.Source, FlexSource)
	case in.ID != FlexLedgerIDPrefix+id:
		return fmt.Errorf("its ID %q is not %s and its transaction ID %q", in.ID, FlexLedgerIDPrefix, id)
	case !in.EventTime.Equal(p.AsOf) || !in.RecordedAt.Equal(p.AsOf):
		return fmt.Errorf("its event time %s or recorded time %s is not its as of %s", in.EventTime.UTC().Format(time.RFC3339Nano),
			in.RecordedAt.UTC().Format(time.RFC3339Nano), p.AsOf.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

// The fields of a cash, costs or dividends record, and of a cash movement's
// and a cost's payload, spelled as the reader writes them
// (adapter/ibkr/flex.py RECORD_FIELDS, OPTIONAL_RECORD_FIELDS,
// PAYLOAD_FIELDS, OPTIONAL_PAYLOAD_FIELDS and COST_PAYLOAD_FIELDS).
var (
	flexRecordFields      = []string{"id", "type", "schema_version", "event_time", "source", "payload", "note"}
	flexCashPayloadFields = []string{"as_of", "amount", "equity_before", "currency", "transaction_id", "equity_before_basis"}
	flexCostPayloadFields = []string{"kind", "amount", "currency", "as_of", "transaction_id"}
)

// decodeFlexObject decodes raw, one JSON object, into v (DecodeStrict) and
// returns each field's raw value so its stated decimal survives decoding,
// to be held exact as written (ADR 0019, "Quantities and unexplained cash
// residuals both have zero tolerance").
// encoding/json matches a name in any case and
// keeps the last of two, so one spelled other than in fields, or stated
// twice, is refused here, not in DecodeStrict, which also reads recorded
// logs. The names are read first and stop at the object's end; DecodeStrict
// then refuses an object cut short, anything after it, and a value of the
// wrong type.
func decodeFlexObject(raw []byte, fields []string, v any) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return nil, errors.New("it is not a JSON object")
	}
	stated := make(map[string]json.RawMessage, len(fields))
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		name, _ := token.(string)
		if !slices.Contains(fields, name) {
			return nil, fmt.Errorf("field %q is not one the reader writes", name)
		}
		if stated[name] != nil {
			return nil, fmt.Errorf("field %q is stated twice", name)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		stated[name] = value
	}
	if err := DecodeStrict(raw, v); err != nil {
		return nil, err
	}
	return stated, nil
}

// flexValuesAsWritten checks the values of a cash or costs record, line, and
// of its payload that their Go types read more loosely than the reader's own
// check (adapter/ibkr/flex.py _stamp_as_written): the event time and the as
// of in exactly the form the reader writes (parseFlexStamp), and the
// currency three capital letters. Both objects must have passed
// decodeFlexObject. The check is on the ledger's line, never on a recorded
// payload, which is read by its schema version (ADR 0015).
func flexValuesAsWritten(line, payload []byte) error {
	var record struct {
		EventTime string `json:"event_time"`
	}
	var stated struct {
		AsOf     string `json:"as_of"`
		Currency string `json:"currency"`
	}
	// A value that does not decode stays empty, which each check below refuses.
	_ = json.Unmarshal(line, &record)
	_ = json.Unmarshal(payload, &stated)
	if _, err := parseFlexStamp(record.EventTime); err != nil {
		return fmt.Errorf("its event time %w", err)
	}
	if _, err := parseFlexStamp(stated.AsOf); err != nil {
		return fmt.Errorf("its as of %w", err)
	}
	if !flexCurrency.MatchString(stated.Currency) {
		return fmt.Errorf("its currency %q is not three capital letters", stated.Currency)
	}
	return nil
}

// FlexCostRecord is one line of the Flex reader's costs ledger
// (adapter/ibkr/flex.py COSTS_NAME): a commission, fee or broker-interest
// posting, account.cost version 1, under the ID the reader gave it.
// Restatement is 0 for the posting's first record and n for its nth
// restatement (FlexCostID), whose amount replaces the earlier one.
type FlexCostRecord struct {
	ID          string
	Payload     CostPayload
	Restatement int
}

// DecodeFlexCosts reads the Flex reader's costs ledger, raw, one record a
// line, each checked as the reader writes it (adapter/ibkr/flex.py
// read_costs; DecodeFlexCostLine): a posting's first record under its own ID,
// and each restatement after it, numbered in turn.
// The ledger is refused whole, naming the line, when one line is not so, and
// when it does not end with a whole line: a cost the engine cannot read is
// never skipped (ADR 0019, "Explained means"; amended 2026-12-04).
func DecodeFlexCosts(raw []byte) ([]FlexCostRecord, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[len(raw)-1] != '\n' {
		return nil, errors.New("the costs ledger does not end with a whole line")
	}
	lines := bytes.Split(raw[:len(raw)-1], []byte("\n"))
	records := make([]FlexCostRecord, 0, len(lines))
	restatements := map[string]int{}
	for n, line := range lines {
		r, err := DecodeFlexCostLine(line)
		if err == nil {
			base := FlexLedgerIDPrefix + r.Payload.TransactionID
			seen, ok := restatements[base]
			switch {
			case !ok && r.Restatement != 0:
				err = fmt.Errorf("%s restates a cost the ledger has not recorded", r.ID)
			case ok && r.Restatement != seen+1:
				err = fmt.Errorf("%s is not %s's next record, restatement %d", r.ID, base, seen+1)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("the costs ledger line %d is not a cost as the reader writes it: %w", n+1, err)
		}
		restatements[FlexLedgerIDPrefix+r.Payload.TransactionID] = r.Restatement
		records = append(records, r)
	}
	return records, nil
}

// DecodeFlexCostLine reads one line of the Flex reader's costs ledger as the
// reader writes it: text (flexTextAsWritten), exactly its fields, each
// spelled as written and stated once (decodeFlexObject), account.cost at
// version 1 from ibkr-flex, its currency and both times as written (flexValuesAsWritten), a
// payload valid for its ID (CostPayload.ValidateRecord) with its amount
// stated and exact as written (a missing, null or underflowing amount is
// never read as 0, a restatement's reversal), its event time the payload's as of, and the reader's note on a
// restatement and no other record. It cannot see the lines before this one,
// so the caller must check that a restatement is its cost's next record, and
// that a cost's first record is not repeated (DecodeFlexCosts). The engine
// and the reports (internal/report, ParseCostLedger) read the ledger by this
// one rule.
func DecodeFlexCostLine(line []byte) (FlexCostRecord, error) {
	if err := flexTextAsWritten(line); err != nil {
		return FlexCostRecord{}, err
	}
	var l flexLedgerLine
	recordStates, err := decodeFlexObject(line, flexRecordFields, &l)
	if err != nil {
		return FlexCostRecord{}, err
	}
	if l.Type != CostEventType || l.SchemaVersion != CostSchemaVersion || l.Source != FlexSource {
		return FlexCostRecord{}, fmt.Errorf("it is %s version %d from %q, not %s version %d from %s", l.Type, l.SchemaVersion, l.Source, CostEventType, CostSchemaVersion, FlexSource)
	}
	var p CostPayload
	payloadStates, err := decodeFlexObject(l.Payload, flexCostPayloadFields, &p)
	if err != nil {
		return FlexCostRecord{}, fmt.Errorf("its payload: %w", err)
	}
	if err := flexValuesAsWritten(line, l.Payload); err != nil {
		return FlexCostRecord{}, err
	}
	// A missing or null amount decodes as 0, which on a restatement reverses the cost.
	var stated map[string]any
	if err := json.Unmarshal(l.Payload, &stated); err != nil || stated["amount"] == nil {
		return FlexCostRecord{}, errors.New("its payload states no amount")
	}
	// 1e-400 decodes to 0, a restatement's reversal, so the stated amount
	// must be the decimal decoded (ADR 0019, "Quantities and unexplained
	// cash residuals both have zero tolerance").
	if err := checkJSONDecimal(payloadStates["amount"], p.Amount); err != nil {
		return FlexCostRecord{}, fmt.Errorf("its amount %w", err)
	}
	if err := p.ValidateRecord(l.ID); err != nil {
		return FlexCostRecord{}, err
	}
	_, restatement, _ := FlexCostID(l.ID)
	if (restatement > 0) != (recordStates["note"] != nil) || (restatement > 0 && !strings.HasPrefix(l.Note, FlexCostRestatedNote)) {
		return FlexCostRecord{}, fmt.Errorf("note %q is not one the reader writes on record %s", l.Note, l.ID)
	}
	if !l.EventTime.Equal(p.AsOf) {
		return FlexCostRecord{}, fmt.Errorf("its event time %s is not its as of %s", l.EventTime.UTC().Format(time.RFC3339), p.AsOf.UTC().Format(time.RFC3339))
	}
	return FlexCostRecord{ID: l.ID, Payload: p, Restatement: restatement}, nil
}

// FlexStatusEventType identifies the Flex reader's latest status, as the
// engine read it from the status file beside the ledger
// (adapter/ibkr/flex.py STATUS_SUFFIX): whether the reader's last reading
// read IBKR's statement, and the last day every reading so far covered. The
// reconciliation reads it to tell a cash difference the reader has not yet
// had the chance to explain from one it has (ADR 0019, amended 2026-10-21,
// "a cash difference the reader has not yet read").
const FlexStatusEventType = "account.flex-status"

// FlexStatusSchemaVersion is the current schema version of FlexStatusPayload.
const FlexStatusSchemaVersion uint32 = 1

// The states the reader's status file names (docs/manual/reconciliation.md,
// "The status file").
const (
	FlexStateRunning           = "running"
	FlexStateRead              = "read"
	FlexStateSetAside          = "set-aside"
	FlexStateCoverageGap       = "coverage-gap"
	FlexStateAmbiguousTransfer = "ambiguous-transfer"
)

// FlexStatusPayload is the Flex reader's status for AccountID's ledger:
// State, the time its reading started (CheckedAt, a whole second) and, for
// a reading that read, CoveredTo, the last complete New York day every
// reading so far has covered, as yyyymmdd.
type FlexStatusPayload struct {
	AccountID string    `json:"account_id"`
	State     string    `json:"state"`
	CheckedAt time.Time `json:"checked_at"`
	CoveredTo string    `json:"covered_to,omitempty"`
}

// Validate checks the account, a state the reader writes, the time, and
// that CoveredTo is a yyyymmdd date exactly when the reading read.
func (p FlexStatusPayload) Validate() error {
	var errs []error
	if p.AccountID == "" {
		errs = append(errs, errors.New("account id is required"))
	}
	switch p.State {
	case FlexStateRead:
		if _, err := time.Parse("20060102", p.CoveredTo); err != nil {
			errs = append(errs, fmt.Errorf("a reading that read states the day it covered to as yyyymmdd, not %q", p.CoveredTo))
		}
	case FlexStateRunning, FlexStateSetAside, FlexStateCoverageGap, FlexStateAmbiguousTransfer:
		if p.CoveredTo != "" {
			errs = append(errs, fmt.Errorf("a %s status states no day covered", p.State))
		}
	default:
		errs = append(errs, fmt.Errorf("state %q is not one the Flex reader writes", p.State))
	}
	errs = append(errs, wholeSecondTime("checked at", p.CheckedAt)...)
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid Flex status payload: %w", err)
	}
	return nil
}

// Covers reports whether the reader has read IBKR's statement through the
// New York day of at: its last reading read, and covered that day.
func (p FlexStatusPayload) Covers(at time.Time) bool {
	return p.State == FlexStateRead && p.CoveredTo >= at.In(nysecalendar.NewYork).Format("20060102")
}

// DecodeFlexStatus reads the reader's status file, raw, as accountID's
// status: its state, its checked_at and, when it read, its covered_to. The
// other fields the reader writes (counts, the period, a reason) are for the
// owner and are not read.
func DecodeFlexStatus(raw []byte, accountID string) (FlexStatusPayload, error) {
	var f struct {
		State     string    `json:"state"`
		CheckedAt time.Time `json:"checked_at"`
		CoveredTo string    `json:"covered_to"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &f); err != nil {
		return FlexStatusPayload{}, fmt.Errorf("the Flex status is not as the reader writes it: %w", err)
	}
	p := FlexStatusPayload{AccountID: accountID, State: f.State, CheckedAt: f.CheckedAt, CoveredTo: strings.TrimSpace(f.CoveredTo)}
	if err := p.Validate(); err != nil {
		return FlexStatusPayload{}, err
	}
	return p, nil
}
