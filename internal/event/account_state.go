package event

import "time"

// AccountStateEventType names the last decision of a completed input group
// after configuration (ADR 0030 §§1–3). It never authorises a send.
const AccountStateEventType = "strategy.account.state"

// AccountStateSchemaVersion fixes the field inventory in docs/account-state-v1.md
// (ADR 0030 §§2, 4). Any change of shape or meaning needs a new version.
const AccountStateSchemaVersion uint32 = 1

// AccountStatePayload states one account after one input (ADR 0030 §2).
// A start is complete. Later lists replace only the entries they name.
// Only foreign strategy fields are omitted. Every nullable field stays present.
type AccountStatePayload struct {
	AccountID       string             `json:"account_id"`
	StrategyID      string             `json:"strategy_id" enum:"boost momentum"`
	InputID         string             `json:"input_id"`
	InputType       string             `json:"input_type"`
	InputSequence   uint64             `json:"input_sequence"`
	PreviousStateID *string            `json:"previous_state_id"`
	Start           *StateStart        `json:"start"`
	Report          *StateReport       `json:"report"`
	Orders          []StateOrder       `json:"orders"`
	WorkingSells    []StateWorkingSell `json:"working_sells"`
	Fills           []StateFill        `json:"fills"`
	Standing        []StateStanding    `json:"standing"`
	Sales           []StateSale        `json:"sales"`
	Strategy        StateStrategy      `json:"strategy"`
	Releases        []StateRelease     `json:"releases,omitzero"`
	CashAccount     []StateCashAccount `json:"cash_account,omitzero"`
	Book            []StateBook        `json:"book"`
	PendingCash     []StatePendingCash `json:"pending_cash"`
}

// StateStart identifies the opening configuration and approval (ADR 0030 §2).
// Only an accepted approval has an ID. An unaccepted start is unusable.
type StateStart struct {
	ConfigurationInputID string  `json:"configuration_input_id"`
	ApprovalDisposition  string  `json:"approval_disposition" enum:"dry accepted required-approval-not-accepted"`
	AcceptedApprovalID   *string `json:"accepted_approval_id"`
}

// StateReport gives this input's disposition separately from orders the
// venue may have named. The original input remains in the group (ADR 0030 §§2–3).
type StateReport struct {
	Outcome               string   `json:"outcome" enum:"applied repeated refused"`
	ClientOrderIDs        []string `json:"client_order_ids"`
	ExecutionID           *string  `json:"execution_id"`
	OriginalInputID       *string  `json:"original_input_id"`
	RefusalDecisionID     *string  `json:"refusal_decision_id"`
	PossibleVenueOrderIDs []string `json:"possible_venue_order_ids"`
	AllEarlierReleases    bool     `json:"all_earlier_releases"`
}

// StateOrder keeps delivery, acknowledgement and end evidence independent
// (ADR 0030 §2). A nil end means open. Quantities share one raw scale.
type StateOrder struct {
	ClientOrderID          string                `json:"client_order_id"`
	ReleaseDecisionID      string                `json:"release_decision_id"`
	CausingInputID         string                `json:"causing_input_id"`
	Tag                    string                `json:"tag"`
	AccountID              string                `json:"account_id"`
	InstrumentID           string                `json:"instrument_id"`
	Side                   string                `json:"side" enum:"buy sell"`
	Quantity               int64                 `json:"quantity"`
	QuantityScale          int64                 `json:"quantity_scale"`
	LimitPrice             float64               `json:"limit_price"`
	Mode                   string                `json:"mode" enum:"dry-run paper live"`
	Send                   bool                  `json:"send"`
	FilledQuantity         int64                 `json:"filled_quantity"`
	RemainingQuantity      int64                 `json:"remaining_quantity"`
	End                    *StateOrderEnd        `json:"end"`
	Delivery               string                `json:"delivery" enum:"committed released"`
	ReleasingInputID       *string               `json:"releasing_input_id"`
	FirstAcknowledgement   *StateAcknowledgement `json:"first_acknowledgement"`
	VenueID                *string               `json:"venue_id"`
	PossibleNamingInputIDs []string              `json:"possible_naming_input_ids"`
	OwnerClearanceID       *string               `json:"owner_clearance_id"`
	RetirementInputID      *string               `json:"retirement_input_id"`
	SyntheticEndID         *string               `json:"synthetic_end_id"`
}

type StateOrderEnd struct {
	CauseID string    `json:"cause_id"`
	Status  string    `json:"status" enum:"filled canceled invalid retired cleared"`
	EndedAt time.Time `json:"ended_at"`
}

type StateAcknowledgement struct {
	InputID string    `json:"input_id"`
	At      time.Time `json:"at"`
}

// StateWorkingSell preserves a reservation of unknown size as a null
// quantity even when an order has ended (ADR 0030 §2).
type StateWorkingSell struct {
	InstrumentID   string   `json:"instrument_id"`
	Quantity       *int64   `json:"quantity"`
	QuantityScale  int64    `json:"quantity_scale"`
	ListingIDs     []string `json:"listing_ids"`
	ClientOrderIDs []string `json:"client_order_ids"`
	SnapshotID     *string  `json:"snapshot_id"`
}

// StateFill keeps execution facts alongside the book's rounded cents.
// A late execution can replace booked cents without moving this fill
// in application order (ADR 0030 §2).
type StateFill struct {
	AccountID             string    `json:"account_id"`
	FillID                string    `json:"fill_id"`
	InputID               string    `json:"input_id"`
	InputSequence         uint64    `json:"input_sequence"`
	ClientOrderID         string    `json:"client_order_id"`
	InstrumentID          string    `json:"instrument_id"`
	Side                  string    `json:"side" enum:"buy sell"`
	Quantity              int64     `json:"quantity"`
	QuantityScale         int64     `json:"quantity_scale"`
	Price                 float64   `json:"price"`
	Commission            float64   `json:"commission"`
	FilledAt              time.Time `json:"filled_at"`
	BookedValueCents      int64     `json:"booked_value_cents"`
	BookedCommissionCents int64     `json:"booked_commission_cents"`
}

// StateStanding records the effective restrictions and their sources (ADR 0030 §2).
type StateStanding struct {
	AccountID             string            `json:"account_id"`
	AcceptedApprovalID    *string           `json:"accepted_approval_id"`
	State                 string            `json:"state" enum:"normal degraded halted"`
	IncidentID            *string           `json:"incident_id"`
	StateRecordID         *string           `json:"state_record_id"`
	ScopeInstrumentIDs    []string          `json:"scope_instrument_ids"`
	ScopeCashComponents   []string          `json:"scope_cash_components"`
	ScopeOrderIDs         []string          `json:"scope_order_ids"`
	ScopeOrderInstruments []OrderInstrument `json:"scope_order_instruments"`
	OrdersUnknown         bool              `json:"orders_unknown"`
	KillSwitchEngaged     bool              `json:"kill_switch_engaged"`
	EngagementID          *string           `json:"engagement_id"`
	KillSwitchInputID     *string           `json:"kill_switch_input_id"`
	MarginLevel           string            `json:"margin_level" enum:"clear warning urgent"`
	AlarmID               *string           `json:"alarm_id"`
	MarginRecordID        *string           `json:"margin_record_id"`
	BrokerSnapshotID      *string           `json:"broker_snapshot_id"`
	BrokerReadAt          *time.Time        `json:"broker_read_at"`
}

// StateSale replaces one attempt by tag ID and instrument. Tag kind
// describes the source and never splits an attempt (ADR 0030 §2).
type StateSale struct {
	TagID         string              `json:"tag_id"`
	TagKind       string              `json:"tag_kind" enum:"incident switch-engagement alarm"`
	InstrumentID  string              `json:"instrument_id"`
	Trigger       string              `json:"trigger" enum:"exit margin-urgent"`
	Attempted     bool                `json:"attempted"`
	AttemptNumber uint64              `json:"attempt_number"`
	ClientOrderID *string             `json:"client_order_id"`
	RetiredCount  uint64              `json:"retired_count"`
	Evidence      []StateSaleEvidence `json:"evidence"`
	Waiting       *StateWaitingSale   `json:"waiting"`
}

type StateSaleEvidence struct {
	Kind     string `json:"kind" enum:"plan withhold lapse retirement approval"`
	RecordID string `json:"record_id"`
}

type StateWaitingSale struct {
	AlarmTime                 time.Time `json:"alarm_time"`
	QualifyingReadingFollowed bool      `json:"qualifying_reading_followed"`
}

// StateStrategy holds only the named strategy's result (ADR 0030 §§1–2).
type StateStrategy struct {
	Boost    *StateBoost    `json:"boost,omitzero"`
	Momentum *StateMomentum `json:"momentum,omitzero"`
}

type StateBoost struct {
	Latched           bool     `json:"latched"`
	WatchedOrderID    *string  `json:"watched_order_id"`
	UndecidedOrderIDs []string `json:"undecided_order_ids" order:"recorded"`
	RejectionCount    uint64   `json:"rejection_count"`
	RejectedOrderIDs  []string `json:"rejected_order_ids" order:"recorded"`
	BuyStop           bool     `json:"buy_stop"`
}

type StateMomentum struct {
	Rebalance *StateRebalance         `json:"rebalance"`
	Outcomes  []StateRebalanceOutcome `json:"outcomes"`
	BuyBudget *StateBuyBudget         `json:"buy_budget"`
}

type StateRebalance struct {
	DecisionID      string       `json:"decision_id"`
	DecisionTime    time.Time    `json:"decision_time"`
	Carried         bool         `json:"carried"`
	FollowApproval  *StateOrigin `json:"follow_approval"`
	Phase           string       `json:"phase" enum:"sells-working buys-working"`
	WorkingOrderIDs []string     `json:"working_order_ids"`
	NoBuys          *StateNoBuys `json:"no_buys"`
}

type StateRebalanceOutcome struct {
	DecisionID string       `json:"decision_id"`
	Outcome    string       `json:"outcome" enum:"completed cleared"`
	NoBuys     *StateNoBuys `json:"no_buys"`
}

type StateNoBuys struct {
	Reason      string            `json:"reason" enum:"cash-account-sold negative-cash sell-retired"`
	SkippedBuys []StateSkippedBuy `json:"skipped_buys"`
}

type StateSkippedBuy struct {
	ClientOrderID  string `json:"client_order_id"`
	SkipDecisionID string `json:"skip_decision_id"`
}

type StateRelease struct {
	ClientOrderID     string `json:"client_order_id"`
	ReleaseDecisionID string `json:"release_decision_id"`
}
