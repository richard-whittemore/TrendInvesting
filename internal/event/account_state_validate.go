package event

import (
	"errors"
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
			switch name {
			case "filled_at", "broker_read_at", "snapshot_as_of", "alarm_time":
				// Momentum's settlement window includes unknown fill times.
				// Later records omit unchanged cash rules, so the exemption
				// cannot depend on a budget or account replacement (ADR 0030 §2).
				if name == "filled_at" && at.IsZero() && writableTime(at) && p.StrategyID == TargetWeightStrategyMomentum {
					return nil
				}
				return errors.Join(wholeSecondTime(path, at)...)
			default:
				return errors.Join(requiredTime(path, at)...)
			}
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
		return p.checkStateRecord(v.Interface(), path)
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

// stateFillInputs binds each execution to one input in its run. Neither
// the input ID nor the sequence can count another fill (ADR 0030 §2).
type stateFillInputs struct {
	byID       map[string]string
	bySequence map[uint64]string
	byFill     map[string]stateFillInput
}

type stateFillInput struct {
	id       string
	sequence uint64
	path     string
}

func newStateFillInputs(n int) stateFillInputs {
	return stateFillInputs{
		byID:       make(map[string]string, n),
		bySequence: make(map[uint64]string, n),
		byFill:     make(map[string]stateFillInput, n),
	}
}

func (seen stateFillInputs) add(path, fillID, id string, sequence uint64) error {
	if first, ok := seen.byFill[fillID]; ok {
		if first.id != id {
			return fmt.Errorf("%s.input_id must match %s.input_id for the same fill_id", path, first.path)
		}
		if first.sequence != sequence {
			return fmt.Errorf("%s.input_sequence must match %s.input_sequence for the same fill_id", path, first.path)
		}
		return nil
	}
	if other, ok := seen.byID[id]; ok {
		return fmt.Errorf("%[1]s.input_id matches %[2]s.input_id but %[1]s.fill_id differs", path, seen.byFill[other].path)
	}
	if other, ok := seen.bySequence[sequence]; ok {
		return fmt.Errorf("%[1]s.input_sequence matches %[2]s.input_sequence but %[1]s.fill_id differs", path, seen.byFill[other].path)
	}
	seen.byID[id] = fillID
	seen.bySequence[sequence] = fillID
	seen.byFill[fillID] = stateFillInput{id: id, sequence: sequence, path: path}
	return nil
}

// An execution may appear once per history. All histories and book bases
// in the record must agree within each log. Earlier log IDs are nonblank,
// so the empty key identifies this run (ADR 0030 §2).
func (p *AccountStatePayload) checkStateFillHistory(refs []StateFillReference, path string, runs map[string]stateFillInputs) error {
	seen := make(map[[2]string]bool, len(refs))
	for i, ref := range refs {
		var logID string
		if ref.FollowApproval != nil {
			logID = ref.FollowApproval.EarlierGroup.LogID
		}
		key := [2]string{logID, ref.FillID}
		if seen[key] {
			return fmt.Errorf("%s[%d]: repeated execution reference", path, i)
		}
		seen[key] = true
		inputs, ok := runs[logID]
		if !ok {
			inputs = newStateFillInputs(0)
			runs[logID] = inputs
		}
		at := fmt.Sprintf("%s[%d]", path, i)
		// Only an applied fill in fills can first credit this input (ADR 0030 §2).
		if logID == "" && ref.InputID == p.InputID && inputs.byID[ref.InputID] != ref.FillID {
			return fmt.Errorf("%s.fill_id may credit this input only with its applied execution", at)
		}
		if err := inputs.add(at, ref.FillID, ref.InputID, ref.InputSequence); err != nil {
			return err
		}
	}
	return nil
}

// checkStateFillSequence bounds a counted execution by this input and
// matches its ID at the same sequence. Only compare within a run (ADR 0030 §2).
func (p *AccountStatePayload) checkStateFillSequence(id string, sequence uint64, path string) error {
	if sequence > p.InputSequence || (id == p.InputID && sequence != p.InputSequence) {
		return fmt.Errorf("%s.input_sequence contradicts the state input", path)
	}
	if sequence == p.InputSequence && id != p.InputID {
		return fmt.Errorf("%s.input_id must match the state input at its sequence", path)
	}
	return nil
}

// checkStateRecord checks local contradictions only (ADR 0030 §2).
func (p *AccountStatePayload) checkStateRecord(record any, path string) error {
	switch s := record.(type) {
	case AccountStatePayload:
		if (s.Start == nil) == (s.PreviousStateID == nil) {
			return fmt.Errorf("%s.start is required exactly without a previous_state_id", path)
		}
		momentum := s.StrategyID == TargetWeightStrategyMomentum
		if s.Start != nil {
			// The basis enum and strictly increasing keys make three
			// entries exactly cumulative, daily and gate (ADR 0030 §2).
			switch {
			case len(s.Standing) != 1:
				return fmt.Errorf("%s.standing must state the account at start", path)
			case !reflect.DeepEqual(s.Start.AcceptedApprovalID, s.Standing[0].AcceptedApprovalID):
				return fmt.Errorf("%s.standing[0].accepted_approval_id must agree with the start", path)
			case len(s.Book) != 3:
				return fmt.Errorf("%s.book must state all three bases at start", path)
			case momentum && len(s.CashAccount) != 1:
				return fmt.Errorf("%s.cash_account must state the account at start", path)
			}
		}
		report := s.InputType == FillEventType || s.InputType == OrderLifecycleEventType || s.InputType == OrderRetiredEventType || s.InputType == RebalanceClearedEventType
		if report != (s.Report != nil) {
			return fmt.Errorf("%s.report must match the input type", path)
		}
		// An applied fill counts one execution. A late fill may also replace
		// earlier booked cents under their original identities (ADR 0030 §§2–3).
		applied := s.InputType == FillEventType && s.Report.Outcome == "applied"
		counted := false
		inputs := newStateFillInputs(len(s.Fills))
		for i, f := range s.Fills {
			if err := inputs.add(fmt.Sprintf("%s.fills[%d]", path, i), f.FillID, f.InputID, f.InputSequence); err != nil {
				return err
			}
			if f.InputID != s.InputID {
				continue
			}
			if !applied {
				return fmt.Errorf("%s.fills[%d].input_id may name this input only for an applied fill", path, i)
			}
			if s.Report.ExecutionID != nil && f.FillID != *s.Report.ExecutionID {
				return fmt.Errorf("%s.fills[%d].fill_id must match report.execution_id", path, i)
			}
			counted = true
		}
		if applied && !counted {
			return fmt.Errorf("%s.fills must include the applied execution for this input", path)
		}
		runs := map[string]stateFillInputs{"": inputs}
		for i, book := range s.Book {
			base := fmt.Sprintf("%s.book[%d]", path, i)
			if err := p.checkStateFillHistory(book.FillsThroughBasis, base+".fills_through_basis", runs); err != nil {
				return err
			}
			if err := p.checkStateFillHistory(book.WindowFills, base+".window_fills", runs); err != nil {
				return err
			}
		}
		if (s.Strategy.Momentum != nil) != momentum || (s.Strategy.Boost != nil) == momentum {
			return fmt.Errorf("%s.strategy.%s must be the only strategy branch", path, s.StrategyID)
		}
		if (s.Releases != nil) != momentum {
			return fmt.Errorf("%s.releases must be present only for momentum", path)
		}
		if (s.CashAccount != nil) != momentum {
			return fmt.Errorf("%s.cash_account must be present only for momentum", path)
		}
		if len(s.CashAccount) == 1 {
			if budget := s.Strategy.Momentum.BuyBudget; budget != nil && budget.CashRule != s.CashAccount[0].CashRule {
				return fmt.Errorf("%s.strategy.momentum.buy_budget.cash_rule must match cash_account[0].cash_rule", path)
			}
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
		case s.FilledQuantity < 0 || s.FilledQuantity > s.Quantity:
			return fmt.Errorf("%s.filled_quantity must be between zero and quantity", path)
		case s.RemainingQuantity < 0 || s.RemainingQuantity > s.Quantity-s.FilledQuantity:
			return fmt.Errorf("%s.remaining_quantity must be between zero and the unfilled quantity", path)
		case s.End != nil && s.End.Status == "filled" && s.RemainingQuantity != 0:
			return fmt.Errorf("%s.remaining_quantity must be zero for a filled order", path)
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
		return p.checkStateFillSequence(s.InputID, s.InputSequence, path)
	case StateFillReference:
		if s.FollowApproval == nil {
			return p.checkStateFillSequence(s.InputID, s.InputSequence, path)
		}
	case StateStanding:
		if s.KillSwitchEngaged && s.EngagementID == nil {
			return fmt.Errorf("%s.engagement_id is required for an engaged kill switch", path)
		}
		if (s.BrokerSnapshotID == nil) != (s.BrokerReadAt == nil) {
			return fmt.Errorf("%[1]s.broker_snapshot_id and %[1]s.broker_read_at must be stated together", path)
		}
	case StateBoost:
		// A late verdict depends on release order (ADR 0030 §§2, 4,
		// ADR 0026 point 2, Boost). Check uniqueness without sorting.
		seen := make(map[string]bool, len(s.UndecidedOrderIDs))
		for i, id := range s.UndecidedOrderIDs {
			if seen[id] {
				return fmt.Errorf("%s.undecided_order_ids[%d]: repeated order", path, i)
			}
			seen[id] = true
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
		// A starting book can use approval time. A broker reading has
		// only whole-second precision (ADR 0030 §2, cash comparisons).
		if s.Cutoff != nil && (s.SnapshotID != nil || s.ReconciliationInputID != nil) && s.Cutoff.Nanosecond() != 0 {
			return fmt.Errorf("%s.cutoff must be a whole second for a reading", path)
		}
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
		if s.Cutoff.Nanosecond() != 0 {
			return fmt.Errorf("%s.cutoff must be a whole second for a snapshot", path)
		}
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
		if s.UnsettledProceedsCents != nil && *s.UnsettledProceedsCents < 0 {
			return fmt.Errorf("%s.unsettled_proceeds_cents cannot be negative", path)
		}
		if (s.UnsettledProceedsCents == nil) != (s.SnapshotAsOf == nil) {
			return fmt.Errorf("%[1]s.snapshot_as_of and %[1]s.unsettled_proceeds_cents must be stated together", path)
		}
		if s.WindowDays != int64(CashAccountSettlementWindow/(24*time.Hour)) {
			return fmt.Errorf("%s.window_days must match the cash-account settlement window", path)
		}
	}
	return nil
}
