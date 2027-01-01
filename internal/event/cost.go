package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CostEventType identifies a cost the account paid or received: a
// commission, a fee, or broker interest. The IBKR Flex reader
// (adapter/ibkr/flex.py) writes one per posting to the costs ledger beside
// its cash-movements ledger; the reporter and the dashboard total them
// (internal/report, Costs), and the engine delivers them to a target-weight
// run as inputs, which explain the cash they moved as a transfer does (ADR
// 0019, amended 2026-12-04; DecodeFlexCosts). None can place an order.
const CostEventType = "account.cost"

// CostSchemaVersion is version 1 of CostPayload.
const CostSchemaVersion uint32 = 1

// The kinds of cost (adapter/ibkr/flex.py, COST_KINDS).
const (
	CostCommission       = "commission"
	CostFee              = "fee"
	CostInterestPaid     = "interest-paid"
	CostInterestReceived = "interest-received"
)

// CostKinds returns the kinds ValidateSchema accepts, in the order a total
// states them.
func CostKinds() []string {
	return []string{CostCommission, CostFee, CostInterestPaid, CostInterestReceived}
}

// CostPayload is one posting the broker made to the account as a cost.
type CostPayload struct {
	// Kind is one of CostKinds.
	Kind string `json:"kind"`
	// Amount is as IBKR states the posting: negative is money out of the
	// account (a commission, a fee, interest paid), positive money in
	// (interest received, or a commission refunded). Finite and non-zero; the
	// costs ledger also holds a zero on a restatement line, which reverses the
	// earlier amount (internal/report, ParseCostLedger).
	Amount float64 `json:"amount"`
	// Currency is the currency Amount is stated in.
	Currency string `json:"currency"`
	// AsOf is when the broker dated the posting.
	AsOf time.Time `json:"as_of"`
	// TransactionID is IBKR's own ID for the posting, unique per account:
	// the reader's key, and the key a commission is matched to a journalled
	// fill by when the broker's ID is that fill's execution ID.
	TransactionID string `json:"transaction_id"`
}

// UnmarshalJSON decodes the cost and requires its amount to be stated as
// the exact decimal it decodes to (checkJSONDecimal): one left out, null or
// underflowing would read as 0, which on a restatement reverses the cost
// unsaid, and a rounded decimal to another amount (ADR 0019, "Quantities and
// unexplained cash residuals both have zero tolerance"). The costs ledger
// line and the recorded account.cost journalled from it are read by this one
// rule (ADR 0019, amended 2026-12-04, "the costs the Flex reader records
// explain cash").
func (p *CostPayload) UnmarshalJSON(raw []byte) error {
	type plain CostPayload
	var stated struct {
		plain
		Amount json.RawMessage `json:"amount"`
	}
	if err := json.Unmarshal(raw, &stated); err != nil {
		return err
	}
	if len(stated.Amount) == 0 || string(stated.Amount) == "null" {
		return errors.New("cost payload states no amount")
	}
	if len(stated.Amount) > maxJSONDecimalLength {
		return fmt.Errorf("cost amount %w", errDecimalLength)
	}
	var amount float64
	if err := json.Unmarshal(stated.Amount, &amount); err != nil {
		return fmt.Errorf("cost amount: %w", err)
	}
	if err := checkJSONDecimal(stated.Amount, amount); err != nil {
		return fmt.Errorf("cost amount %w (stated %s)", err, stated.Amount)
	}
	*p = CostPayload(stated.plain)
	p.Amount = amount
	return nil
}

// ValidateSchema checks the cost at the version it arrived at.
func (p CostPayload) ValidateSchema(version uint32) error {
	var errs []error
	if version != CostSchemaVersion {
		errs = append(errs, fmt.Errorf("schema version %d is not %d", version, CostSchemaVersion))
	}
	known := false
	for _, k := range CostKinds() {
		known = known || p.Kind == k
	}
	if !known {
		errs = append(errs, fmt.Errorf("kind %q is not one of %v", p.Kind, CostKinds()))
	}
	switch {
	case !isFinite(p.Amount):
		errs = append(errs, errors.New("amount must be finite"))
	case p.Amount == 0:
		errs = append(errs, errors.New("amount must be non-zero"))
	}
	if p.Currency == "" {
		errs = append(errs, errors.New("currency is required"))
	}
	switch {
	case p.AsOf.IsZero():
		errs = append(errs, errors.New("as of is required"))
	case !writableTime(p.AsOf):
		errs = append(errs, errors.New("as of cannot be written as RFC 3339"))
	}
	if p.TransactionID == "" {
		errs = append(errs, errors.New("transaction id is required"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid cost payload: %w", err)
	}
	return nil
}

// Validate is ValidateSchema at CostSchemaVersion.
func (p CostPayload) Validate() error { return p.ValidateSchema(CostSchemaVersion) }

// FlexCostRestated and FlexCostRestatedNote mark a cost IBKR restated, as
// the Flex reader records it (adapter/ibkr/flex.py, RESTATED and
// RESTATED_NOTE): the cost's ledger ID with FlexCostRestated and the
// restatement's number (1, 2, ...) appended, and a note beginning
// FlexCostRestatedNote. The latest record of a cost is its value; a
// restatement of amount 0 reverses it.
const (
	FlexCostRestated     = ":restated:"
	FlexCostRestatedNote = "restated: was "
)

// flexRecordRevision binds a cost or dividend record to the whole transaction
// ID before reading its optional restatement: a cost record's ID as ADR 0019,
// amended 2026-12-04 ("the costs the Flex reader records explain cash"),
// states it, and a dividend record's as the amendment of 2026-12-31 ("signed
// Flex dividend postings") does. Only a mark entirely inside the transaction
// ID is reserved, so the ID may start with "restated:" or end in ":restated".
func flexRecordRevision(id, transactionID string) (int, bool) {
	if transactionID == "" || strings.TrimFunc(transactionID, flexStrips) != transactionID || strings.Contains(transactionID, FlexCostRestated) {
		return 0, false
	}
	suffix, ok := strings.CutPrefix(id, FlexLedgerIDPrefix+transactionID)
	if !ok {
		return 0, false
	}
	if suffix == "" {
		return 0, true
	}
	digits, ok := strings.CutPrefix(suffix, FlexCostRestated)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n < 1 || strconv.Itoa(n) != digits {
		return 0, false
	}
	return n, true
}

// ValidateRecord checks the cost and its ledger ID under the same rules
// as FlexCostID (ADR 0019).
func (p CostPayload) ValidateRecord(id string) error {
	_, _, err := FlexCostID(id, p)
	return err
}

// FlexCostID validates a costs ledger record and returns its base ID and
// restatement number, 0 for the original. A restatement appends
// FlexCostRestated and a positive decimal integer that fits in an int, with
// no sign or leading zeros. Only a restatement may reverse the cost with
// amount 0 (ADR 0019, amended 2026-12-04). Binding the whole transaction ID
// accepts a transaction ID that starts with "restated:" or ends in
// ":restated", which reading from the first mark refused; a change to the
// recorded costs a build accepts takes effect with the next rules-version
// change (ADR 0016).
func FlexCostID(id string, p CostPayload) (base string, restatement int, err error) {
	restatement, ok := flexRecordRevision(id, p.TransactionID)
	if !ok {
		return "", 0, fmt.Errorf("invalid cost payload: record ID %q is not %s and transaction ID %q, or a restatement of it", id, FlexLedgerIDPrefix, p.TransactionID)
	}
	if restatement > 0 && p.Amount == 0 {
		p.Amount = 1
	}
	if err := p.ValidateSchema(CostSchemaVersion); err != nil {
		return "", 0, err
	}
	return FlexLedgerIDPrefix + p.TransactionID, restatement, nil
}
