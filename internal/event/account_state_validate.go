package event

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Validate checks a Go-built state before encoding, including every nested
// enum, set and evidence reference (ADR 0030 §§2, 4). Matching those facts to
// actual records, positions and balances requires the writer or a history.
func (p AccountStatePayload) Validate() error {
	return p.validateStateValue(reflect.ValueOf(p), "account state", "", "")
}

// validateStateValue follows the same closed fields as the decoder. All
// strings are identifiers, enums or nonblank references. The enum tag pins
// v1's exact vocabulary even if another schema adds a value (ADR 0030 §4).
func (p *AccountStatePayload) validateStateValue(v reflect.Value, path, name string, tag reflect.StructTag) error {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		if at, ok := v.Interface().(time.Time); ok {
			if !writableTime(at) {
				return fmt.Errorf("%s: unwritable timestamp", path)
			}
			return nil
		}
		for i := range v.NumField() {
			field := v.Type().Field(i)
			key, _, conditional := strings.Cut(field.Tag.Get("json"), ",")
			if conditional && v.Field(i).IsNil() {
				continue
			}
			if err := p.validateStateValue(v.Field(i), path+"."+key, key, field.Tag); err != nil {
				return err
			}
		}
		return checkStateRecord(v.Interface(), path)
	case reflect.Slice:
		if v.IsNil() {
			return fmt.Errorf("%s must be a list", path)
		}
		var previous [2]string
		for i := range v.Len() {
			item := v.Index(i)
			at := fmt.Sprintf("%s[%d]", path, i)
			if err := p.validateStateValue(item, at, "", ""); err != nil {
				return err
			}
			if tag.Get("order") == "recorded" {
				continue
			}
			if key, ok := stateReplacementKey(item.Interface()); ok {
				if i > 0 && slices.Compare(previous[:], key[:]) >= 0 {
					return fmt.Errorf("%s: keys must be strictly increasing", at)
				}
				previous = key
			}
		}
	case reflect.String:
		s := v.String()
		if !utf8.ValidString(s) || blank(s) {
			return fmt.Errorf("%s must be nonblank UTF-8", path)
		}
		if name == "account_id" && s != p.AccountID {
			return fmt.Errorf("%s must match the state account", path)
		}
		if enum := tag.Get("enum"); enum != "" && !slices.Contains(strings.Fields(enum), s) {
			return fmt.Errorf("%s: expected one of %s", path, enum)
		}
	case reflect.Uint64:
		if strings.HasSuffix(name, "_sequence") && v.Uint() == 0 {
			return fmt.Errorf("%s must be positive", path)
		}
	case reflect.Int64:
		if name == "quantity_scale" {
			if err := quantityScaleError(v.Int()); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
	case reflect.Float64:
		if !isFinite(v.Float()) {
			return fmt.Errorf("%s must be finite", path)
		}
	}
	return nil
}

// stateReplacementKey returns the components in comparison order (ADR 0030
// §§2, 4). Separate components avoid collisions even with a separator in an
// ID. Evidence histories and planner steps retain recorded order.
func stateReplacementKey(item any) ([2]string, bool) {
	switch s := item.(type) {
	case string:
		return [2]string{s}, true
	case StateOrder:
		return [2]string{s.ClientOrderID}, true
	case StateWorkingSell:
		return [2]string{s.InstrumentID}, true
	case StateFill:
		return [2]string{s.AccountID, s.FillID}, true
	case StateStanding:
		return [2]string{s.AccountID}, true
	case OrderInstrument:
		return [2]string{s.OrderID}, true
	case StateSale:
		return [2]string{s.TagID, s.InstrumentID}, true
	case StateRelease:
		return [2]string{s.ClientOrderID}, true
	case StateCashAccount:
		return [2]string{s.AccountID}, true
	case StateBook:
		return [2]string{s.Basis}, true
	case StatePendingCash:
		return [2]string{s.ReconciliationInputID}, true
	case StateRebalanceOutcome:
		return [2]string{s.DecisionID}, true
	case StatePosition:
		return [2]string{s.InstrumentID}, true
	}
	return [2]string{}, false
}

// checkStateRecord checks local contradictions only (ADR 0030 §2).
func checkStateRecord(record any, path string) error {
	switch s := record.(type) {
	case AccountStatePayload:
		if (s.Start == nil) == (s.PreviousStateID == nil) {
			return fmt.Errorf("%s.start is required exactly without a previous_state_id", path)
		}
		if s.Start != nil && len(s.Standing) > 0 && !reflect.DeepEqual(s.Start.AcceptedApprovalID, s.Standing[0].AcceptedApprovalID) {
			return fmt.Errorf("%s.standing[0].accepted_approval_id must agree with the start", path)
		}
		report := s.InputType == FillEventType || s.InputType == OrderLifecycleEventType || s.InputType == OrderRetiredEventType || s.InputType == RebalanceClearedEventType
		if report != (s.Report != nil) {
			return fmt.Errorf("%s.report must match the input type", path)
		}
		momentum := s.StrategyID == TargetWeightStrategyMomentum
		if (s.Strategy.Momentum != nil) != momentum || (s.Strategy.Boost != nil) == momentum {
			return fmt.Errorf("%s.strategy.%s must be the only strategy branch", path, s.StrategyID)
		}
		if (s.Releases != nil) != momentum {
			return fmt.Errorf("%s.releases must be present only for momentum", path)
		}
		if (s.CashAccount != nil) != momentum {
			return fmt.Errorf("%s.cash_account must be present only for momentum", path)
		}
	case StateStart:
		if (s.ApprovalDisposition == "accepted") != (s.AcceptedApprovalID != nil) {
			return fmt.Errorf("%s.accepted_approval_id must name exactly an accepted approval", path)
		}
	case StateReport:
		if (s.Outcome == "repeated") != (s.OriginalInputID != nil) {
			return fmt.Errorf("%s.original_input_id must identify a repeat", path)
		}
		if (s.Outcome == "refused") != (s.RefusalDecisionID != nil) {
			return fmt.Errorf("%s.refusal_decision_id must identify a refusal", path)
		}
	case StateOrder:
		switch {
		case s.Quantity <= 0:
			return fmt.Errorf("%s.quantity must be positive", path)
		case s.LimitPrice <= 0:
			return fmt.Errorf("%s.limit_price must be positive", path)
		case s.FilledQuantity < 0:
			return fmt.Errorf("%s.filled_quantity cannot be negative", path)
		case s.RemainingQuantity < 0:
			return fmt.Errorf("%s.remaining_quantity cannot be negative", path)
		case (s.Delivery == "released") != (s.ReleasingInputID != nil):
			return fmt.Errorf("%s.releasing_input_id must identify a release", path)
		}
	case StateWorkingSell:
		if s.Quantity != nil && *s.Quantity < 0 {
			return fmt.Errorf("%s.quantity cannot be negative", path)
		}
	case StateFill:
		if s.Quantity <= 0 {
			return fmt.Errorf("%s.quantity must be positive", path)
		}
		if s.Price <= 0 {
			return fmt.Errorf("%s.price must be positive", path)
		}
		if s.Commission < 0 {
			return fmt.Errorf("%s.commission cannot be negative", path)
		}
	case StateRebalance:
		if len(s.WorkingOrderIDs) == 0 {
			return fmt.Errorf("%s.working_order_ids must name the working orders", path)
		}
		if s.Carried != (s.FollowApproval != nil) {
			return fmt.Errorf("%s.follow_approval must identify a carried rebalance", path)
		}
	case StateApprovalLink:
		if s.PreviousLog == "." || s.PreviousLog == ".." || strings.ContainsAny(s.PreviousLog, `/\`) {
			return fmt.Errorf("%s.previous_log must be a basename", path)
		}
		if !recordHashPattern.MatchString(s.PreviousLogFinalHash) {
			return fmt.Errorf("%s.previous_log_final_hash must be a record hash", path)
		}
	case StateGroup:
		if !recordHashPattern.MatchString(s.RecordHash) {
			return fmt.Errorf("%s.record_hash must be a record hash", path)
		}
	case StateBook:
		if (s.SourceID == nil) != (s.SourceSequence == nil) {
			return fmt.Errorf("%[1]s.source_id and %[1]s.source_sequence must be stated together", path)
		}
		if s.TotalCashRead != (s.TotalCash != nil) {
			return fmt.Errorf("%s.total_cash must agree with total_cash_read", path)
		}
	case StatePendingCash:
		if s.Closed != (s.SettlementResultID != nil) {
			return fmt.Errorf("%s.settlement_result_id must identify a closed residual", path)
		}
	case StateCashAccount:
		if (s.CashRule == CashRuleCashAccount) != (s.Settlement != nil) {
			return fmt.Errorf("%s.settlement is required only for cash-account", path)
		}
	case StateBuyBudget:
		cash := s.CashRule == CashRuleCashAccount
		if cash != (s.Settlement != nil) {
			return fmt.Errorf("%s.settlement is required only for cash-account", path)
		}
		if cash != (s.TotalLessUnsettled != nil) {
			return fmt.Errorf("%s.total_less_unsettled is required only for cash-account", path)
		}
		if cash != (s.SmallerCash != nil) {
			return fmt.Errorf("%s.smaller_cash is required only for cash-account", path)
		}
		if !cash && s.SkipReason != nil {
			return fmt.Errorf("%s.skip_reason requires cash-account", path)
		}
	case StateSettlement:
		if (s.UnsettledProceedsCents == nil) != (s.SnapshotAsOf == nil) {
			return fmt.Errorf("%[1]s.snapshot_as_of and %[1]s.unsettled_proceeds_cents must be stated together", path)
		}
		if s.WindowDays != int64(CashAccountSettlementWindow/(24*time.Hour)) {
			return fmt.Errorf("%s.window_days must match the cash-account settlement window", path)
		}
	}
	return nil
}
