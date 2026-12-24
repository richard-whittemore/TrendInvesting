package event

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// UniverseSnapshotEventType identifies one session's universe input for the
// momentum strategy (ADR 0026, point 1, "Universe"): every listed stock's
// listing type, that session's unadjusted close and volume, and its sector
// label with the label's source. The module ranks and filters; the producer
// only records (plan.md section 4, D8). It is a different input from Turtle's
// market.instrument-classification (ADR 0009), retired (ADR 0029, point 4).
const UniverseSnapshotEventType = "market.universe.snapshot"

// UniverseSnapshotSchemaVersion is the current schema version of UniverseSnapshotPayload.
const UniverseSnapshotSchemaVersion uint32 = 1

// UniverseSnapshotPayload is one session's universe rows, as Source recorded
// them.
type UniverseSnapshotPayload struct {
	// Session is the session whose close and volume the rows carry, as
	// YYYY-MM-DD: the last session before the rebalance (plan.md section 4,
	// D8 "rank").
	Session string `json:"session"`
	// Source names the universe data source, which the configuration names.
	Source string `json:"source"`
	// Rows is sorted strictly ascending by instrument.
	Rows []UniverseRow `json:"rows"`
}

// UniverseRow is one listed stock. Close and Volume are the unadjusted trade
// close and volume (plan.md section 4, D8: an adjusted close can move a stock
// across $5 or in and out of the top 500). Sector and SectorSource are both
// empty when no source labels the stock.
type UniverseRow struct {
	InstrumentID string  `json:"instrument_id"`
	Type         string  `json:"type"`
	Close        float64 `json:"close"`
	Volume       float64 `json:"volume"`
	Sector       string  `json:"sector"`
	SectorSource string  `json:"sector_source"`
}

// Validate checks the session, source and every row.
func (p UniverseSnapshotPayload) Validate() error {
	var errs []error
	if _, err := time.Parse(time.DateOnly, p.Session); err != nil {
		errs = append(errs, fmt.Errorf("session %q is not a YYYY-MM-DD date", p.Session))
	}
	if p.Source == "" {
		errs = append(errs, errors.New("source is required"))
	}
	ids := make([]string, len(p.Rows))
	for i, r := range p.Rows {
		ids[i] = r.InstrumentID
		if r.Type == "" {
			errs = append(errs, fmt.Errorf("row %d: type is required", i+1))
		}
		if !isFinite(r.Close) || r.Close < 0 || !isFinite(r.Volume) || r.Volume < 0 {
			errs = append(errs, fmt.Errorf("row %d: close and volume must be finite and not negative", i+1))
		}
		if (r.Sector == "") != (r.SectorSource == "") {
			errs = append(errs, fmt.Errorf("row %d: a sector label and its source come together", i+1))
		}
	}
	errs = append(errs, ascendingIDs("row instrument id", ids)...)
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid universe snapshot payload: %w", err)
	}
	return nil
}

// SessionCalendarEventType identifies a recorded trading calendar: every
// session expected from its first to its last (ADR 0026, point 1, "the
// session calendar"). Decision times come from it, never a clock.
const SessionCalendarEventType = "market.session.calendar"

// SessionCalendarSchemaVersion is the current schema version of SessionCalendarPayload.
const SessionCalendarSchemaVersion uint32 = 1

// SessionCalendarPayload lists the expected sessions as YYYY-MM-DD, strictly
// ascending; a date between two listed sessions is not a session.
type SessionCalendarPayload struct {
	Source   string   `json:"source"`
	Sessions []string `json:"sessions"`
}

// Validate checks the source and that the sessions are dates in strictly
// ascending order.
func (p SessionCalendarPayload) Validate() error {
	var errs []error
	if p.Source == "" {
		errs = append(errs, errors.New("source is required"))
	}
	if len(p.Sessions) == 0 {
		errs = append(errs, errors.New("a calendar lists at least one session"))
	}
	for i, s := range p.Sessions {
		if _, err := time.Parse(time.DateOnly, s); err != nil {
			errs = append(errs, fmt.Errorf("session %d %q is not a YYYY-MM-DD date", i+1, s))
		} else if i > 0 && s <= p.Sessions[i-1] {
			errs = append(errs, fmt.Errorf("sessions must be strictly ascending; %s follows %s", s, p.Sessions[i-1]))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid session calendar payload: %w", err)
	}
	return nil
}

// AccountSnapshotCashVersion is version 4 of account.snapshot
// (AccountSnapshotEventType): version 3's positions and net liquidation, and
// the account's cash, which an IRA's buys are budgeted from (ADR 0026,
// point 2, "Budget").
//
//   - Version 4 adds SettledCash and TotalCash to version 3. Boost reads
//     version 3, or version 4 for the total cash a reconciliation compares
//     (ADR 0019), and the Turtle reducer version 2; each consumer refuses
//     the versions it does not name (ADR 0015).
const AccountSnapshotCashVersion uint32 = 4

// AccountCashSnapshotPayload holds account.snapshot versions 4, 6 and 7 (ADR 0015).
// Version 7 alone omits SettledCash; versions 4 and 6 require it. TotalCash
// includes unsettled sale proceeds; SettledCash does not. Either may be
// negative when the broker reports a debit, which in an IRA is a margin
// loan the risk gate refuses to add to.
type AccountCashSnapshotPayload struct {
	AccountPositionsSnapshotPayload
	SettledCash      *float64 `json:"settled_cash,omitempty"`
	TotalCash        float64  `json:"total_cash"`
	totalCashMissing bool
}

// UnmarshalJSON preserves a missing total-cash field as unreadable rather
// than zero (ADR 0019). Go-built payloads still explicitly marshal zero.
func (p *AccountCashSnapshotPayload) UnmarshalJSON(raw []byte) error {
	// Embedding AccountPositionsSnapshotPayload itself would promote its
	// UnmarshalJSON method and silently skip both cash fields (ADR 0019).
	type positions AccountPositionsSnapshotPayload
	var decoded struct {
		positions
		SettledCash *float64 `json:"settled_cash"`
		TotalCash   *float64 `json:"total_cash"`
	}
	if err := unmarshalUnique(raw, "account cash snapshot payload", &decoded); err != nil {
		return err
	}
	*p = AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: AccountPositionsSnapshotPayload(decoded.positions),
		SettledCash:                     decoded.SettledCash,
		totalCashMissing:                decoded.TotalCash == nil,
	}
	if decoded.TotalCash != nil {
		p.TotalCash = *decoded.TotalCash
	}
	return nil
}

// Validate checks positions and that each available cash figure is finite.
func (p AccountCashSnapshotPayload) Validate() error {
	var errs []error
	if p.totalCashMissing {
		errs = append(errs, errors.New("total cash is required"))
	}
	if err := p.AccountPositionsSnapshotPayload.Validate(); err != nil {
		errs = append(errs, err)
	}
	if (p.SettledCash != nil && !isFinite(*p.SettledCash)) || !isFinite(p.TotalCash) {
		errs = append(errs, errors.New("settled and total cash must be finite"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid account cash snapshot payload: %w", err)
	}
	return nil
}

// OrderLifecycleLimitVersion is version 2 of execution.order.lifecycle
// (OrderLifecycleEventType): a state change of one of a target-weight
// account's limit orders, joined to it by client order ID (ADR 0026,
// Consequences: StopPrice does not apply to a limit order).
//
//   - Version 2 is LimitOrderLifecyclePayload. Version 1 stays what the
//     Turtle reducer reads (OrderLifecycleSchemaVersion); each consumer
//     refuses the other's version.
//   - Version 3 (OrderLifecycleSyntheticVersion) is version 2 with
//     Synthetic set.
const OrderLifecycleLimitVersion uint32 = 2

// OrderLifecycleSyntheticVersion is version 3 of execution.order.lifecycle:
// a synthetic report, which a dry-run engine records itself for an order it
// never sent (ADR 0026, point 3, "Mode", amended 2026-10-17). It is a decision, never an input,
// and holds only a synthetic report: a venue's report stays version 2.
const OrderLifecycleSyntheticVersion uint32 = 3

// LimitOrderLifecycleVersions returns the versions a target-weight limit
// order's state change is recorded at: venue reports use whole-share version
// 2 or fractional version 4; dry-run synthetic reports use versions 3 or 5.
// Every reader that shows the log reads by this
// list, so none falls behind the version a writer records (ADR 0015). An
// engine reading venue inputs accepts only versions 2 and 4 (ADR 0026, D7-F). Each
// call returns a new slice.
func LimitOrderLifecycleVersions() []uint32 {
	return []uint32{OrderLifecycleLimitVersion, OrderLifecycleSyntheticVersion, OrderLifecycleFractionalVersion, OrderLifecycleFractionalSyntheticVersion}
}

// LimitOrderLifecyclePayload records one state change of one released limit
// order, as the venue reported it. Status is one of the OrderLifecycleStatus
// constants except updated: a planned order is never amended. An execution is
// a TargetWeightFillPayload, never a lifecycle change.
type LimitOrderLifecyclePayload struct {
	QuantityScale int64  `json:"quantity_scale,omitempty"`
	AccountID     string `json:"account_id"`
	ClientOrderID string `json:"client_order_id"`
	// OrderID is the venue's own identifier, which arrives only in lifecycle
	// reports and is never derived (ADR 0026, point 2, "Order identity").
	OrderID      string    `json:"order_id"`
	InstrumentID string    `json:"instrument_id"`
	Side         string    `json:"side"`
	Status       string    `json:"status"`
	Quantity     int64     `json:"quantity"`
	LimitPrice   float64   `json:"limit_price"`
	OccurredAt   time.Time `json:"occurred_at"`
	Message      string    `json:"message"`
	// Synthetic marks a report no venue sent: a dry-run engine's own end of
	// an order released with send false, so the rebalance it belongs to can
	// complete (ADR 0026, point 3, "Mode", amended 2026-10-17; point 2, "IRA
	// execution"). It is canceled, names no venue order ID, says why in
	// Message, and is never an execution: no fill, proceeds or commission
	// follows from it.
	Synthetic bool `json:"synthetic,omitempty"`
}

// LimitPriceTolerance is half the cent a limit price is rounded to
// (orderplan.LimitPrice; ADR 0026, point 2, "Order type and price"): two
// limit prices closer than this are the same price.
const LimitPriceTolerance = 0.005

// SameLimitPrice reports whether a and b are the same limit price: within
// LimitPriceTolerance of each other. Prices are never compared with ==
// (.greptile/rules.md, "Numbers and money"): the venue's echo of a limit,
// decoded from its own double, need not be bit-equal to the engine's.
func SameLimitPrice(a, b float64) bool {
	return math.Abs(a-b) < LimitPriceTolerance
}

// Describes reports whether p reports on the released order o as it was
// released: the same client order ID, account, instrument, side and quantity,
// and the same limit price (SameLimitPrice). The Boost reducer accepts a
// report only when it does, and the reporter acknowledges an order only on
// one, so the two read a report alike.
func (p LimitOrderLifecyclePayload) Describes(o OrderReleasedPayload) bool {
	return p.ClientOrderID == o.ClientOrderID && p.AccountID == o.AccountID && p.InstrumentID == o.InstrumentID &&
		p.Side == o.Side && p.QuantityScale == o.QuantityScale && p.Quantity == o.Quantity && SameLimitPrice(p.LimitPrice, o.LimitPrice)
}

// Terminal reports whether the order can no longer execute: canceled or invalid.
func (p LimitOrderLifecyclePayload) Terminal() bool {
	return p.Status == OrderLifecycleStatusCanceled || p.Status == OrderLifecycleStatusInvalid
}

// SchemaVersion returns the journal version for the quantity encoding:
// venue reports use 2/4 (whole/fractional), synthetic reports 3/5. Engine
// inputs accept only venue versions (ADR 0015; ADR 0026, D7-F).
func (p LimitOrderLifecyclePayload) SchemaVersion() uint32 {
	if p.QuantityScale != 0 {
		if p.Synthetic {
			return OrderLifecycleFractionalSyntheticVersion
		}
		return OrderLifecycleFractionalVersion
	}
	if p.Synthetic {
		return OrderLifecycleSyntheticVersion
	}
	return OrderLifecycleLimitVersion
}

// ValidateSchema checks that p is one schemaVersion holds, then validates
// it: version 2 is a venue's report and version 3 a synthetic one, so a
// synthetic report can never pass for a venue's (ADR 0015).
func (p LimitOrderLifecyclePayload) ValidateSchema(schemaVersion uint32) error {
	if schemaVersion < OrderLifecycleLimitVersion || schemaVersion > OrderLifecycleFractionalSyntheticVersion {
		return fmt.Errorf("lifecycle schema version %d is not recognised", schemaVersion)
	}
	if p.QuantityScale == 0 && schemaVersion >= OrderLifecycleFractionalVersion {
		return fmt.Errorf("lifecycle schema version %d is not recognised for legacy quantities", schemaVersion)
	}
	if p.QuantityScale != 0 && schemaVersion < OrderLifecycleFractionalVersion {
		return fmt.Errorf("fractional lifecycle requires version 4 or 5, got %d", schemaVersion)
	}
	if p.Synthetic && schemaVersion != p.SchemaVersion() {
		return fmt.Errorf("a synthetic lifecycle requires version %d", p.SchemaVersion())
	}
	if !p.Synthetic && (schemaVersion == OrderLifecycleSyntheticVersion || schemaVersion == OrderLifecycleFractionalSyntheticVersion) {
		return fmt.Errorf("lifecycle version %d holds only a synthetic report", schemaVersion)
	}
	return p.Validate()
}

// Validate checks identity, side, status, quantity, limit and time, and that
// a synthetic report is canceled, names no venue order and says why.
func (p LimitOrderLifecyclePayload) Validate() error {
	if err := quantityScaleError(p.QuantityScale); err != nil {
		return err
	}
	errs := orderIdentity(p.AccountID, p.ClientOrderID, p.InstrumentID, p.Side, p.Quantity, p.LimitPrice)
	switch {
	case p.Synthetic && p.OrderID != "":
		errs = append(errs, errors.New("a synthetic report names no venue order id: no venue saw the order"))
	case p.Synthetic && p.Status != OrderLifecycleStatusCanceled:
		errs = append(errs, fmt.Errorf("a synthetic report is %q, not %q", OrderLifecycleStatusCanceled, p.Status))
	case p.Synthetic && p.Message == "":
		errs = append(errs, errors.New("a synthetic report needs a message saying why"))
	case !p.Synthetic && p.OrderID == "":
		errs = append(errs, errors.New("order id is required"))
	}
	switch p.Status {
	case OrderLifecycleStatusSubmitted, OrderLifecycleStatusCancelPending, OrderLifecycleStatusCanceled, OrderLifecycleStatusInvalid:
	default:
		errs = append(errs, fmt.Errorf("status %q is not submitted, cancel-pending, canceled or invalid", p.Status))
	}
	errs = append(errs, requiredTime("occurred at", p.OccurredAt)...)
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid limit order lifecycle payload: %w", err)
	}
	return nil
}

// FillTargetWeightVersion is version 5 of execution.fill (FillEventType): one
// execution of a target-weight account's limit order, joined to it by client
// order ID. It has no Campaign, Unit or proposal (ADR 0026, Consequences).
//
//   - Version 5 is TargetWeightFillPayload. Version 4 stays what the Turtle
//     reducer reads (FillSchemaVersion); each consumer refuses the other's
//     version.
const FillTargetWeightVersion uint32 = 5

// TargetWeightFillPayload records one execution: Quantity integer units at
// QuantityScale (ADR 0026, D7-F), filled at
// Price, with the Commission charged for it. FillID is unique per execution.
type TargetWeightFillPayload struct {
	QuantityScale int64     `json:"quantity_scale,omitempty"`
	AccountID     string    `json:"account_id"`
	ClientOrderID string    `json:"client_order_id"`
	FillID        string    `json:"fill_id"`
	InstrumentID  string    `json:"instrument_id"`
	Side          string    `json:"side"`
	Quantity      int64     `json:"quantity"`
	Price         float64   `json:"price"`
	Commission    float64   `json:"commission"`
	FilledAt      time.Time `json:"filled_at"`
}

// SameExecution reports whether q restates the execution p records: every
// field equal, with one instant the same however its UTC offset is written.
// The reducer and the query tool share this rule, so a redelivery is judged
// alike wherever it is read.
func (p TargetWeightFillPayload) SameExecution(q TargetWeightFillPayload) bool {
	p.FilledAt, q.FilledAt = p.FilledAt.UTC(), q.FilledAt.UTC()
	return p == q
}

// Validate checks identity, side, quantity, price, commission and time.
func (p TargetWeightFillPayload) Validate() error {
	if err := quantityScaleError(p.QuantityScale); err != nil {
		return err
	}
	errs := orderIdentity(p.AccountID, p.ClientOrderID, p.InstrumentID, p.Side, p.Quantity, 1)
	if !isFinite(p.Price) || p.Price <= 0 {
		errs = append(errs, errors.New("price must be finite and positive"))
	}
	if p.FillID == "" {
		errs = append(errs, errors.New("fill id is required"))
	}
	if !isFinite(p.Commission) || p.Commission < 0 {
		errs = append(errs, errors.New("commission must be finite and not negative"))
	}
	errs = append(errs, wholeSecondTime("filled at", p.FilledAt)...)
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid target-weight fill payload: %w", err)
	}
	return nil
}

// The fractional versions change quantity units, preserving all legacy readers
// and their original encoding (ADR 0015; ADR 0026, D7-F).
const (
	AccountSnapshotFractionalCashVersion     uint32 = 6
	FillTargetWeightFractionalVersion        uint32 = 6
	OrderLifecycleFractionalVersion          uint32 = 4
	OrderLifecycleFractionalSyntheticVersion uint32 = 5
)

// AccountSnapshotFractionalUnavailableSettledCashVersion records fixed-point quantities
// with no settled-cash figure (ADR 0015; ADR 0026, Budget). Absence is never zero.
const AccountSnapshotFractionalUnavailableSettledCashVersion uint32 = 7

// SchemaVersion declares the cash snapshot's quantity encoding and cash availability (ADR 0015).
func (p AccountCashSnapshotPayload) SchemaVersion() uint32 {
	if p.QuantityScale != 0 {
		if p.SettledCash == nil {
			return AccountSnapshotFractionalUnavailableSettledCashVersion
		}
		return AccountSnapshotFractionalCashVersion
	}
	return AccountSnapshotCashVersion
}

// ValidateSchema checks cash snapshot quantity units (ADR 0015).
func (p AccountCashSnapshotPayload) ValidateSchema(v uint32) error {
	if v != AccountSnapshotCashVersion && v != AccountSnapshotFractionalCashVersion && v != AccountSnapshotFractionalUnavailableSettledCashVersion {
		return fmt.Errorf("unsupported cash snapshot version %d", v)
	}
	if (v == AccountSnapshotFractionalUnavailableSettledCashVersion) != (p.SettledCash == nil) {
		return errors.New("settled cash must be absent only in version 7")
	}
	quantityVersion := v
	if v == AccountSnapshotFractionalUnavailableSettledCashVersion {
		quantityVersion = AccountSnapshotFractionalCashVersion
	}
	if err := quantitySchema(p.QuantityScale, quantityVersion, AccountSnapshotFractionalCashVersion); err != nil {
		return err
	}
	return p.Validate()
}

// AccountCashSnapshotVersions lists legacy, fixed-point and unavailable-settled-cash snapshots (ADR 0015).
func AccountCashSnapshotVersions() []uint32 {
	return []uint32{AccountSnapshotCashVersion, AccountSnapshotFractionalCashVersion, AccountSnapshotFractionalUnavailableSettledCashVersion}
}

// SchemaVersion declares a fill's quantity encoding (ADR 0015).
func (p TargetWeightFillPayload) SchemaVersion() uint32 {
	if p.QuantityScale != 0 {
		return FillTargetWeightFractionalVersion
	}
	return FillTargetWeightVersion
}

// ValidateSchema checks a fill's quantity units (ADR 0015).
func (p TargetWeightFillPayload) ValidateSchema(v uint32) error {
	if v != FillTargetWeightVersion && v != FillTargetWeightFractionalVersion {
		return fmt.Errorf("unsupported target-weight fill version %d", v)
	}
	if err := quantitySchema(p.QuantityScale, v, FillTargetWeightFractionalVersion); err != nil {
		return err
	}
	return p.Validate()
}

// TargetWeightFillVersions lists legacy and fixed-point fills (ADR 0015).
func TargetWeightFillVersions() []uint32 {
	return []uint32{FillTargetWeightVersion, FillTargetWeightFractionalVersion}
}

// LimitOrderLifecycleInputVersions excludes synthetic reports from venue inputs (ADR 0015).
func LimitOrderLifecycleInputVersions() []uint32 {
	return []uint32{OrderLifecycleLimitVersion, OrderLifecycleFractionalVersion}
}
