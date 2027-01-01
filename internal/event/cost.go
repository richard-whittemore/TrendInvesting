package event

import (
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

// FlexCostID splits a costs ledger record's ID into the cost's own ID
// (FlexLedgerIDPrefix and IBKR's nonempty transaction ID) and its
// restatement's number, 0 for the cost's first record. The first mark in id
// starts the restatement. ok is false when id has no prefix or nothing after
// it, when that mark starts at or before the prefix's end (an empty
// transaction's restatement, "ibkr-flex::restated:1", or a mark overlapping
// the prefix's colon, "ibkr-flex:restated:1"), or when the restatement is not
// a positive number without padding. ValidateRecord would refuse each such
// ID even if it were split at the mark: "ibkr-flex" is not the prefix and a
// transaction ID, and "ibkr-flex:" matches only an empty transaction ID,
// which the schema refuses. So the IDs a costs ledger record is accepted
// under are unchanged: account.cost is live, and a build under the same
// rules version must read each recorded cost as the last did (ADR 0016).
func FlexCostID(id string) (base string, restatement int, ok bool) {
	if !strings.HasPrefix(id, FlexLedgerIDPrefix) || len(id) == len(FlexLedgerIDPrefix) {
		return "", 0, false
	}
	i := strings.Index(id, FlexCostRestated)
	if i < 0 {
		return id, 0, true
	}
	if i <= len(FlexLedgerIDPrefix) {
		return "", 0, false
	}
	n, err := strconv.Atoi(id[i+len(FlexCostRestated):])
	if err != nil || n < 1 || strconv.Itoa(n) != id[i+len(FlexCostRestated):] {
		return "", 0, false
	}
	return id[:i], n, true
}

// flexRecordRevision returns a dividend record's revision: 0 when id is
// FlexLedgerIDPrefix and the whole transaction ID, n when it is that and
// FlexCostRestated with n, a positive integer without padding. ok is false
// for an empty or padded transaction, one holding the mark, or any other
// suffix. Binding the whole transaction lets it start with "restated:" or
// end in ":restated" (ADR 0019, "signed Flex dividend postings"); costs keep
// FlexCostID's reading (ADR 0016).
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

// ValidateRecord checks the cost as the costs ledger record id holds it:
// id is the posting's own ledger ID, or a restatement of it (FlexCostID),
// and the payload is valid at CostSchemaVersion, except that a restatement
// may state an amount of 0, a reversal of the earlier amount.
func (p CostPayload) ValidateRecord(id string) error {
	base, restatement, ok := FlexCostID(id)
	if !ok || base != FlexLedgerIDPrefix+p.TransactionID {
		return fmt.Errorf("invalid cost payload: record ID %q is not %s and transaction ID %q, or a restatement of it", id, FlexLedgerIDPrefix, p.TransactionID)
	}
	checked := p
	if restatement > 0 && checked.Amount == 0 {
		checked.Amount = 1
	}
	return checked.ValidateSchema(CostSchemaVersion)
}
