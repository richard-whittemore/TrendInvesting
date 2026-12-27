package event

import "time"

// StateOrigin identifies the approval link and the actual earlier group
// (ADR 0030 §2). The final hash alone cannot identify that group.
type StateOrigin struct {
	ApprovalLink StateApprovalLink `json:"approval_link"`
	EarlierGroup StateGroup        `json:"earlier_group"`
}

type StateApprovalLink struct {
	PreviousLog          string `json:"previous_log"`
	PreviousLogFinalHash string `json:"previous_log_final_hash"`
}

type StateGroup struct {
	LogID          string `json:"log_id"`
	CommitSequence uint64 `json:"commit_sequence"`
	RecordHash     string `json:"record_hash"`
}

// StateBook keeps the gate's book distinct from the two comparison bases
// (ADR 0030 §2). Both histories retain application order.
type StateBook struct {
	Basis                          string               `json:"basis" enum:"gate daily cumulative"`
	SourceID                       *string              `json:"source_id"`
	SourceSequence                 *uint64              `json:"source_sequence"`
	Cutoff                         *time.Time           `json:"cutoff"`
	Currency                       *string              `json:"currency"`
	Positions                      []StatePosition      `json:"positions"`
	SnapshotID                     *string              `json:"snapshot_id"`
	ReconciliationInputID          *string              `json:"reconciliation_input_id"`
	TotalCashRead                  bool                 `json:"total_cash_read"`
	TotalCash                      *float64             `json:"total_cash"`
	SettledCash                    *float64             `json:"settled_cash"`
	FollowApproval                 *StateOrigin         `json:"follow_approval"`
	UsesDailyBasis                 bool                 `json:"uses_daily_basis"`
	InterveningCashlessSnapshotIDs []string             `json:"intervening_cashless_snapshot_ids" order:"recorded"`
	FillsThroughBasis              []StateFillReference `json:"fills_through_basis"`
	WindowFills                    []StateFillReference `json:"window_fills"`
}

type StatePosition struct {
	InstrumentID  string `json:"instrument_id"`
	Quantity      int64  `json:"quantity"`
	QuantityScale int64  `json:"quantity_scale"`
}

type StateFillReference struct {
	AccountID      string       `json:"account_id"`
	FillID         string       `json:"fill_id"`
	InputID        string       `json:"input_id"`
	InputSequence  uint64       `json:"input_sequence"`
	FollowApproval *StateOrigin `json:"follow_approval"`
}

// StatePendingCash identifies the residual separately from the input
// that keys its replacement and eventual settlement (ADR 0030 §2).
type StatePendingCash struct {
	ReconciliationInputID string  `json:"reconciliation_input_id"`
	ReconciliationID      string  `json:"reconciliation_id"`
	OriginalSequence      uint64  `json:"original_sequence"`
	Currency              string  `json:"currency"`
	ResidualCents         int64   `json:"residual_cents"`
	Closed                bool    `json:"closed"`
	SettlementResultID    *string `json:"settlement_result_id"`
}

// StateCashAccount records Momentum's configured rule and the inputs to
// unsettled proceeds only under cash-account (ADR 0030 §2).
type StateCashAccount struct {
	AccountID   string           `json:"account_id"`
	AccountType *string          `json:"account_type" enum:"cash margin"`
	CashRule    string           `json:"cash_rule" enum:"cash-account settled-cash total-cash"`
	Settlement  *StateSettlement `json:"settlement"`
}

type StateSettlement struct {
	UnsettledProceedsCents *int64     `json:"unsettled_proceeds_cents"`
	SnapshotAsOf           *time.Time `json:"snapshot_as_of"`
	WindowDays             int64      `json:"window_days"`
	FillIDs                []string   `json:"fill_ids"`
}

// StateBuyBudget preserves the planner's figures in dollars, independently
// of the book's rounded cents (ADR 0030 §2, ADR 0026 points 2–3).
type StateBuyBudget struct {
	DecisionID         string              `json:"decision_id"`
	SnapshotID         string              `json:"snapshot_id"`
	SnapshotSequence   uint64              `json:"snapshot_sequence"`
	Cutoff             time.Time           `json:"cutoff"`
	Currency           string              `json:"currency"`
	CashRule           string              `json:"cash_rule" enum:"cash-account settled-cash total-cash"`
	TotalCash          *float64            `json:"total_cash"`
	SettledCash        *float64            `json:"settled_cash"`
	Settlement         *StateSettlement    `json:"settlement"`
	TotalLessUnsettled *float64            `json:"total_less_unsettled"`
	SmallerCash        *float64            `json:"smaller_cash"`
	StartingCash       float64             `json:"starting_cash"`
	SkipReason         *string             `json:"skip_reason" enum:"negative-cash cash-account-sold"`
	BeforeFirstBuy     *StateBudgetFigures `json:"before_first_buy"`
	Result             StateBudgetFigures  `json:"result"`
}

type StateBudgetFigures struct {
	HoldingsAfterSales []StatePosition   `json:"holdings_after_sales"`
	ProceedsCredited   float64           `json:"proceeds_credited"`
	Removed            float64           `json:"removed"`
	CashBuffer         float64           `json:"cash_buffer"`
	Commitments        []StateCommitment `json:"commitments"`
	Balance            float64           `json:"balance"`
}

type StateCommitment struct {
	ClientOrderID string  `json:"client_order_id"`
	WorstCost     float64 `json:"worst_cost"`
	Spent         float64 `json:"spent"`
	Terminal      bool    `json:"terminal"`
}
