package restart

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// EndState is the state an approved log ends in that a fresh run cannot
// recompute from bars, read from the log's own records: what the owner's
// approval states, and what the operator is told before approving.
type EndState struct {
	// LatestSnapshotMissingCash reports that the latest account snapshot
	// has no paired reconciliation, its cash was unreadable, or the engine
	// refused it (version 1). A processing failure blocks approval. No
	// snapshot leaves the earlier approval chain in force (docs/manual/restart.md).
	LatestSnapshotMissingCash bool
	// Latched is Boost's latch in force (CheckApprovedLatch; ADR 0026,
	// point 5), false for a log that never decided and for a momentum log.
	Latched bool
	// Momentum is whether the log is a momentum run's (IsMomentumLog), and
	// Rebalance the rebalance it ends with in progress, nil when none
	// (RebalanceAtEnd; ADR 0026, point 5).
	Momentum  bool
	Rebalance *event.RebalanceInProgress
	// IncidentID, State and Scope are the incident the log ends in, its
	// engine state and, Degraded, the instruments it freezes, strictly
	// ascending (CheckIncidentInForce); all empty for a log that ended
	// Normal.
	IncidentID string
	State      string
	Scope      []string
	// ScopeCash is, Degraded, the cash components the incident freezes (a
	// reconciliation's unexplained cash, ADR 0019, amended 2026-09-24),
	// strictly ascending; empty otherwise.
	ScopeCash []string
	// ScopeOrders is, Degraded, the orders the incident's scope names, each
	// freezing its instrument (ADR 0019, amended 2026-09-24), strictly
	// ascending; empty otherwise.
	ScopeOrders []string
	// ScopeOrderInstruments is the instrument of each of those orders the log
	// states, and OrdersUnknown whether the incident may name orders no
	// record states (event.IncidentInForce): an order left out, and unknown
	// orders, freeze every instrument (risklimit.Gate).
	ScopeOrderInstruments []event.OrderInstrument
	OrdersUnknown         bool
	// SaleAttempted is whether that incident's one sale back to 98% was
	// attempted, and SaleClientOrderID the attempt's order when it was sent
	// (ADR 0019, amended 2026-10-15; saleAttemptAtEnd).
	SaleAttempted     bool
	SaleClientOrderID string
	// SaleRetiredAttempts is how many of that incident's sales were retired
	// as never sent, by a retirement the engine that recorded the log
	// applied, counting those an earlier approval carried
	// (saleAttemptAtEnd): each had a client order ID of its own, which the fresh run's next attempt must not reuse.
	SaleRetiredAttempts int
	// SaleSettlements are the adapter's settlements of the incident's sales
	// the log released and the adapter never sent that the engine's
	// retirement rule applies (saleAttemptAtEnd), each counted in
	// SaleRetiredAttempts: the evidence the approval carries.
	SaleSettlements []event.NeverSentSettlement
	// KillSwitchEngaged is whether the log's last operator.kill-switch the
	// gate accepted, one for the log's own account that validates and states
	// no time before the last accepted, engaged it; a kill switch for another
	// account, or backdated before one accepted, was refused and changed
	// nothing (risklimit.Gate.SetKillSwitch). A fresh run starts with it released,
	// so the operator engages it again.
	KillSwitchEngaged bool
	// PendingCash is every cash difference the log reported as a pending
	// cash read and never decided, in the order reported (pendingCashAtEnd).
	// A fresh run starts with none pending, so its approval must state the
	// starting book the owner checked in IBKR, which supersedes them (ADR
	// 0019, amended 2026-10-21).
	PendingCash []PendingCashRead
}

// PendingCashRead is one undecided pending cash difference: the
// reconciliation input that found it, its reconciliation, and the cash
// residual, in whole cents, in Currency.
type PendingCashRead struct {
	InputID          string
	ReconciliationID string
	Residual         int64
	Currency         string
}

// ReadEndState reads the state the approved log's entries, recorded for
// accountID, end in, with the adapter's settlements of the orders that log
// released and the adapter never sent (ReadSettlements): those of another
// log are left out, and each of logName's is applied after the log's last
// record, since its run had ended (saleAttemptAtEnd). A retirement marked
// refused leaves the sale attempted (ADR 0027, note of 2026-12-17, "a
// refused venue report is marked in the log"). A damaged mark beside or
// naming evidence for the incident's sales or a settlement,
// undecodable evidence or a settlement the log does not bear out refuses
// the reading, naming logName, even if the owner will clear the incident.
func ReadEndState(entries []journal.Entry, accountID, logName string, settlements ...event.NeverSentSettlement) (EndState, error) {
	var end EndState
	var err error
	if end.LatestSnapshotMissingCash, _, err = latestSnapshotMissingCash(entries, logName); err != nil {
		return EndState{}, err
	}
	if end.Momentum = IsMomentumLog(entries); end.Momentum {
		var account string
		end.Rebalance, account, err = rebalanceOfAccount(entries, logName)
		switch {
		case err != nil:
			return EndState{}, err
		case account != accountID:
			return EndState{}, fmt.Errorf("engine: %s is the run of %q, not of %q", logName, account, accountID)
		}
	} else if end.Latched, _, _, err = latchAtEnd(entries, logName); err != nil {
		return EndState{}, err
	}
	var scope incidentScope
	if end.IncidentID, end.State, scope, err = incidentAtEnd(entries, logName); err != nil {
		return EndState{}, err
	}
	end.Scope = slices.Sorted(slices.Values(scope.instruments))
	end.ScopeCash = slices.Sorted(slices.Values(scope.cash))
	end.ScopeOrders = slices.Sorted(slices.Values(scope.orders))
	end.ScopeOrderInstruments, end.OrdersUnknown = scope.orderInstruments(), scope.unknown
	var own []event.NeverSentSettlement
	for _, s := range settlements {
		if s.Log == logName {
			own = append(own, s)
		}
	}
	sale, err := saleAttemptAtEnd(entries, end.IncidentID, accountID, logName, own)
	if err != nil {
		return EndState{}, err
	}
	end.SaleAttempted, end.SaleClientOrderID, end.SaleRetiredAttempts, end.SaleSettlements = sale.attempted, sale.clientOrderID, sale.retired, sale.settled
	if end.PendingCash, err = pendingCashAtEnd(entries, logName); err != nil {
		return EndState{}, err
	}
	var lastKillAt time.Time
	for _, entry := range entries {
		env := entry.Envelope
		if entry.Kind != journal.KindInput || env.Type != event.KillSwitchEventType {
			continue
		}
		// The operator's inbox delivers only a version its build reads
		// (docs/manual/operator.md), so another is a later build's record.
		if err := checkVersion(env, []uint32{event.KillSwitchSchemaVersion}, logName); err != nil {
			return EndState{}, err
		}
		var p event.KillSwitchPayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			return EndState{}, fmt.Errorf("engine: decode %s in %s: %w", env.ID, logName, err)
		}
		// The gate refuses one stating a time before the last it applied
		// (risklimit.Gate.SetKillSwitch).
		if p.AccountID == accountID && p.Validate() == nil && !p.AsOf.Before(lastKillAt) {
			end.KillSwitchEngaged, lastKillAt = p.Engaged, p.AsOf
		}
	}
	return end, nil
}

// pairedReconciliation returns the index of the latest account snapshot's
// paired reading (-1 if absent) and whether there was a snapshot at all.
// Only the final :account.snapshot suffix changes. As in the adapter, the
// latest snapshot counts whatever account it names (docs/manual/restart.md).
// A repeated reconciliation ID makes cash evidence ambiguous even without
// a snapshot because a later result can explain cash by input ID.
func pairedReconciliation(entries []journal.Entry, logName string) (index int, hasSnapshot bool, err error) {
	byID := make(map[string]int)
	var latest *event.Envelope
	for i, entry := range entries {
		if entry.Kind != journal.KindInput {
			continue
		}
		env := entry.Envelope
		if env.Type == event.ReconciliationEventType {
			if _, exists := byID[env.ID]; exists {
				return -1, false, quarantineReconciliation(logName, fmt.Errorf("repeated reconciliation input ID %s", env.ID))
			}
			byID[env.ID] = i
		}
		if env.Type == event.AccountSnapshotEventType {
			latest = &env
		}
	}
	if latest == nil {
		return -1, false, nil
	}
	if strings.HasSuffix(latest.ID, ":"+event.AccountSnapshotEventType) {
		paired := strings.TrimSuffix(latest.ID, event.AccountSnapshotEventType) + event.ReconciliationEventType
		if i, ok := byID[paired]; ok {
			return i, true, nil
		}
	}
	return -1, true, nil
}

// quarantineReconciliation gives the recovery procedure for ambiguous cash
// evidence or a processing failure (docs/manual/restart.md).
func quarantineReconciliation(logName string, err error) error {
	return fmt.Errorf("engine: %w in %s; move the log unchanged into quarantine (docs/runbooks/durable-log.md, \"An unrecoverable log\") and approve a fresh run in a new log with the book checked at IBKR", err, logName)
}

// checkReconciliationMark accepts only a single version 1 refusal beside
// the paired reading (docs/manual/restart.md). journal.Refusals checks the
// version, values, input identity and number of marks. Also check the
// stamped cause and exact fields, and marks in other groups.
func checkReconciliationMark(entries []journal.Entry, i int, mark journal.Refusal, logName string) error {
	id := entries[i].Envelope.ID
	damaged := func(err error) error {
		return quarantineReconciliation(logName, fmt.Errorf("damaged reconciliation mark for %s: %w", id, err))
	}
	if mark.Damaged != nil {
		return damaged(mark.Damaged)
	}
	misplaced, unreadable := misplacedRefusalMarks(entries)
	if err := errors.Join(misplaced[id], unreadable); err != nil {
		return damaged(err)
	}
	for _, entry := range entries[i+1:] {
		if entry.Kind == journal.KindInput {
			break
		}
		env := entry.Envelope
		if env.Type != event.InputRefusedEventType {
			continue
		}
		if env.CausationID != id {
			return damaged(errors.New("the mark does not name the reading as its cause"))
		}
		want := []string{"input_id", "input_type", "reason"}
		var keys map[string]json.RawMessage
		if json.Unmarshal(env.Payload, &keys) != nil || stated(keys, want, "") != nil ||
			statedOnce(json.NewDecoder(bytes.NewReader(env.Payload)), 0, nil) != nil {
			return damaged(errors.New("the mark must state exactly its version's fields, each once"))
		}
	}
	return nil
}

// latestSnapshotMissingCash reports whether the previous close lacks cash
// evidence and whether a mark requires a checked book (docs/manual/restart.md).
// An input without decisions still counts. Decode it first so a mark cannot
// hide ambiguous evidence.
func latestSnapshotMissingCash(entries []journal.Entry, logName string) (missing, marked bool, err error) {
	i, snapshot, err := pairedReconciliation(entries, logName)
	if err != nil || i < 0 {
		return snapshot, false, err
	}
	reading := entries[i].Envelope
	if err := checkVersion(reading, event.ReconciliationVersions(), logName); err != nil {
		return false, false, err
	}
	var p event.ReconciliationPayload
	if err := json.Unmarshal(reading.Payload, &p); err != nil {
		return false, false, fmt.Errorf("engine: decode %s in %s: %w", reading.ID, logName, err)
	}
	mark, ok := journal.Refusals(entries)[i]
	if err := checkReconciliationMark(entries, i, mark, logName); err != nil {
		return false, false, err
	}
	if ok {
		return true, true, nil
	}
	return !p.Readable(event.ReconciliationComponentCash), false, nil
}

// withCashRefusal preserves quarantine instructions when the engine's sale
// or rebalance check fails before CheckPendingCash (docs/manual/restart.md).
func withCashRefusal(entries []journal.Entry, logName string, err error) error {
	if err == nil {
		return nil
	}
	_, _, cashErr := latestSnapshotMissingCash(entries, logName)
	return errors.Join(err, cashErr)
}

// saleAttempt is what saleAttemptAtEnd reads of an incident's one sale back
// to 98%: whether it was attempted, the attempt's client order ID when it
// was sent, how many of the incident's sales were retired, and the
// settlements of never-sent sales among those retirements.
type saleAttempt struct {
	attempted     bool
	clientOrderID string
	retired       int
	settled       []event.NeverSentSettlement
	// passed are the incident's sales whose recorded retirement the log
	// or this build refuses, not counted in retired (countPassed), and
	// counted those this log's records count there.
	passed, counted map[string]bool
	// spentBy is the first sale countPassed counted, empty when none: the
	// attempt is never again read as unspent.
	spentBy string
}

// saleAttemptAtEnd reports whether incident's one sale back to 98% was
// attempted in the approved log, recorded for accountID: planned under the
// incident's tag, withheld under it for a person
// (event.SaleWithheldPayload.Attempted), or carried in force as attempted by
// the log's own approval (ADR 0019, amended 2026-10-15: one attempt per
// incident, never retried automatically). A sale retired as never sent
// after it was planned is no attempt, since nothing was sent (ADR 0019,
// amended 2026-10-17, reading 4, as the owner's decision of 2026-10-22
// reads it), but only by a retirement the engine applies (retirements):
// a refusal leaves the attempt spent even if the log plans and retires a
// later sale (countPassed).
//
// A retirement marked refused retired nothing (ADR 0027, note of 2026-12-17,
// "a refused venue report is marked in the log"). Rules 1.43.0 could also
// mark a report the engine counted (ADR 0027, note of 2026-12-17, "a report
// counted before the engine failed is not a refusal"). To fail closed,
// neither a later retirement nor an adapter settlement of that order can
// free the attempt. A marked fill or lifecycle report still names its order
// (ADR 0026, point 2, "Boost"). A damaged mark, including a processing
// failure (journal.Refusals), refuses the reading and names logName if it
// stands beside or names a retirement or venue report that may identify
// an incident sale or an order being settled, or the input a settlement
// names. A mark with no readable input ID could name any input, so it
// refuses the reading for any planned sale of the incident or any
// settlement (AGENTS.md).
//
// Each settlement (event.NeverSentSettlement) is checked after the last
// record by the same retirement rule and must name the input whose committed
// reply released the order. A settlement the log does not bear out refuses
// the reading by name. The owner's statement is never silently dropped.
//
// The result includes the attempt's client order ID when sent, the settlements
// that retired incident sales and the retirement count. This counts retirements
// carried by the log's approval and those under earlier rules (countPassed)
// so the next attempt never reuses a retired ID (ADR 0026, point 2, "Order
// identity"). A Normal log has no incident or attempt. Its settlements are
// still checked.
func saleAttemptAtEnd(entries []journal.Entry, incident, accountID, logName string, settlements []event.NeverSentSettlement) (saleAttempt, error) {
	approval, err := approvalIndex(entries, logName)
	if err != nil {
		return saleAttempt{}, err
	}
	if incident == "" && len(settlements) == 0 {
		// Approval still needs unambiguous listings (docs/manual/restart.md).
		for _, entry := range entries {
			if entry.Kind == journal.KindInput && entry.Envelope.Type == event.BrokerSnapshotEventType {
				if err := checkListingKeys(entry.Envelope, logName); err != nil {
					return saleAttempt{}, err
				}
			}
		}
		return saleAttempt{}, nil
	}
	// decode reads an input, which the log keeps even when the engine
	// refused it: one that is no JSON of its type refuses the reading, and
	// whether one that does not validate counts is each case's own. The
	// engine's own decisions are read by readDecision.
	decode := func(env event.Envelope, v any) error {
		if err := json.Unmarshal(env.Payload, v); err != nil {
			return fmt.Errorf("engine: decode %s in %s: %w", env.ID, logName, err)
		}
		return nil
	}
	a := saleAttempt{passed: map[string]bool{}, counted: map[string]bool{}}
	sales := map[string]bool{} // the incident's planned sales, by client order ID
	settling, settlementInputs := map[string]bool{}, map[string]bool{}
	for _, s := range settlements {
		settling[s.Retirement.ClientOrderID] = true
		settlementInputs[s.InputID] = true
	}
	markedRetirements := map[string]bool{}
	input := "" // the input whose decisions the entry is among
	r := newRetirements(accountID)
	refusals := journal.Refusals(entries)
	misplaced, unreadableID := MisplacedRefusalMarks(entries)
	for i, entry := range entries {
		env := entry.Envelope
		refusal, marked := refusals[i]
		damage := refusal.Damaged
		if entry.Kind == journal.KindInput {
			input = env.ID
			if damage == nil {
				damage = misplaced[input]
			}
			if damage != nil && (settlementInputs[input] || r.reportNamesSale(env, sales, settling)) {
				return saleAttempt{}, fmt.Errorf("engine: the sale attempt in %s cannot be read back: %w", logName, damage)
			}
		}
		switch {
		case i == approval:
			inherited, err := event.DecodeRecordedOperatorRunApproved(env.Payload, env.SchemaVersion)
			if err != nil {
				return saleAttempt{}, fmt.Errorf("engine: %s in %s: %w", env.ID, logName, err)
			}
			if in := inherited.IncidentInForce; in != nil && incident != "" && in.IncidentID == incident {
				a.attempted, a.clientOrderID, a.retired = *in.SaleAttempted, in.SaleClientOrderID, in.SaleRetiredAttempts
			}
		case entry.Kind == journal.KindDecision && env.Type == event.OrderPlannedEventType:
			p, err := readDecision[event.OrderPlannedPayload](env, event.OrderPlannedVersions(), logName)
			if err != nil {
				return saleAttempt{}, err
			}
			if p.Sale != (event.SaleFigures{}) && incident != "" && p.Tag == incident {
				a.countPassed(p.ClientOrderID)
				a.attempted, a.clientOrderID = true, p.ClientOrderID
				sales[p.ClientOrderID] = true
			}
		case entry.Kind == journal.KindDecision && env.Type == event.SaleWithheldEventType:
			p, err := readDecision[event.SaleWithheldPayload](env, []uint32{event.SaleWithheldSchemaVersion}, logName)
			if err != nil {
				return saleAttempt{}, err
			}
			if incident != "" && p.Tag == incident && p.Attempted() {
				a.attempted = true
			}
		case entry.Kind == journal.KindInput && env.Type == event.OrderRetiredEventType:
			var p event.OrderRetiredPayload
			if err := decode(env, &p); err != nil {
				return saleAttempt{}, err
			}
			id := p.ClientOrderID
			if damage != nil && (sales[id] || settling[id]) {
				return saleAttempt{}, fmt.Errorf("engine: the sale attempt in %s cannot be read back: %w", logName, damage)
			}
			// Keep the refusal even at a schema this build cannot apply.
			// A later retirement or settlement cannot undo the mark
			// (ADR 0027, note of 2026-12-17, "a refused venue report
			// is marked in the log"; journal.Refusals).
			if marked {
				markedRetirements[id] = true
			}
			if markedRetirements[id] {
				if sales[id] {
					a.refuse(id)
				}
				continue
			}
			// The engine refuses a retirement it cannot read (ADR 0015), so
			// it retired nothing and the attempt stays spent. Boost's engine
			// reads version 1 only; version 2 holds fractional quantities
			// (ADR 0026, D7-F), so it never describes a sale back to 98%,
			// released in whole shares, and retire refuses it.
			if !slices.Contains(event.OrderRetiredVersions(), env.SchemaVersion) || p.ValidateSchema(env.SchemaVersion) != nil {
				continue
			}
			err := r.retire(env.ID, p)
			switch {
			case !sales[id]:
			case err != nil:
				a.refuse(id)
			default:
				a.retireSale(id)
			}
		default:
			if err := r.observe(entry, input, logName, decode); err != nil {
				return saleAttempt{}, err
			}
		}
	}
	if unreadableID != nil && (len(sales) != 0 || len(settlements) != 0) {
		return saleAttempt{}, fmt.Errorf("engine: the sale attempt in %s cannot be read back: %w", logName, unreadableID)
	}
	run, named := runIdentity(entries)
	for _, s := range settlements {
		id := s.Retirement.ClientOrderID
		if err := s.Validate(); err != nil {
			return saleAttempt{}, fmt.Errorf("restart: the adapter's settlement for %s is refused: %w", logName, err)
		}
		switch {
		case !named:
			return saleAttempt{}, fmt.Errorf("restart: the adapter's settlement of order %s as never sent names run %s, but %s begins with no committed input, so it names no run: the settlement is not of its release", id, s.Run, logName)
		case s.Run != run:
			return saleAttempt{}, fmt.Errorf("restart: the adapter's settlement of order %s as never sent names run %s, but %s is the log of run %s: the settlement is not of that run's release", id, s.Run, logName, run)
		}
		if markedRetirements[id] {
			return saleAttempt{}, fmt.Errorf("restart: the adapter's settlement of order %s as never sent is refused: %s marks its retirement as refused", id, logName)
		}
		if err := r.retire("never-sent:"+s.InputID+":"+id, s.Retirement); err != nil {
			return saleAttempt{}, fmt.Errorf("restart: the adapter's settlement of order %s as never sent is refused: %s does not bear it out: %w", id, logName, err)
		}
		if r.releasedBy[id] != s.InputID {
			return saleAttempt{}, fmt.Errorf("restart: the adapter's settlement of order %s as never sent names input %s, but in %s input %s released it: the settlement is not of that release", id, s.InputID, logName, r.releasedBy[id])
		}
		if sales[id] {
			a.retireSale(id)
			a.settled = append(a.settled, s)
		}
	}
	return a, nil
}

// runIdentity is the identity of the run whose log entries holds, as the
// adapter names it in a never-sent settlement (adapter/ibkr/relay.py
// run_identity, by adapter/marketdata/engine_log.py identity): the ID of the
// log's first input that is a run approval, which every fresh run records
// and a crash resume copies (ADR 0027, section 6), else its first committed
// input's ID and recorded time, as the log writes it (RFC 3339 with
// nanoseconds). A log that does not begin with an input names no run, and
// no settlement is read as its (fail closed, AGENTS.md). The identity is
// not unique to a run: a fresh run's approval ID derives from the log it
// follows, so two fresh runs approved after one log share it, in the
// adapter's rendering as in this one (docs/manual/engine.md, "A settlement also names
// the run").
func runIdentity(entries []journal.Entry) (string, bool) {
	for _, entry := range entries {
		if entry.Kind == journal.KindInput && entry.Envelope.Type == event.OperatorRunApprovedEventType {
			return entry.Envelope.ID, true
		}
	}
	if len(entries) == 0 || entries[0].Kind != journal.KindInput {
		return "", false
	}
	first := entries[0].Envelope
	return first.ID + "@" + first.RecordedAt.Format(time.RFC3339Nano), true
}

// MisplacedRefusalMarks maps each input ID named by a misplaced mark to
// the error that refuses the reading (ADR 0027, note of 2026-12-17,
// "a refused venue report is marked in the log"). A mark is misplaced
// before any input or in another input's group, where the ID or type it
// names differs from that of the input it follows. An unreadable or missing
// type counts as a mismatch. A later misplaced mark for the same ID
// replaces the earlier one. The second result names the last mark whose
// input ID cannot be read, if any.
func MisplacedRefusalMarks(entries []journal.Entry) (map[string]error, error) {
	misplaced := map[string]error{}
	var unreadableID error
	var input event.Envelope
	for _, entry := range entries {
		if entry.Kind == journal.KindInput {
			input = entry.Envelope
			continue
		}
		mark := entry.Envelope
		if mark.Type != event.InputRefusedEventType {
			continue
		}
		var fields map[string]json.RawMessage
		var id, inputType string
		if json.Unmarshal(mark.Payload, &fields) != nil || json.Unmarshal(fields["input_id"], &id) != nil || id == "" {
			unreadableID = fmt.Errorf("%s %s has no readable input ID", mark.Type, mark.ID)
			continue
		}
		unreadableType := json.Unmarshal(fields["input_type"], &inputType) != nil || inputType == ""
		if unreadableType {
			inputType = "unreadable type"
		}
		if id != input.ID {
			misplaced[id] = fmt.Errorf("%s %s names input %s %s but is outside that input's group", mark.Type, mark.ID, inputType, id)
		} else if unreadableType || inputType != input.Type {
			misplaced[id] = fmt.Errorf("%s %s names input %s %s, but its recorded type is %s", mark.Type, mark.ID, inputType, id, input.Type)
		}
	}
	return misplaced, unreadableID
}

// refuse records that the log or this build refuses a retirement of the
// incident's sale id, unless the sale is counted in retired already.
func (a *saleAttempt) refuse(id string) {
	if !a.counted[id] {
		a.passed[id] = true
	}
}

// countPassed counts, when the log plans the incident's sale next, each
// earlier sale whose recorded retirement the log or this build refuses.
// The next attempt requires a retirement (ADR 0019, amended 2026-10-17,
// reading 4). Rules 1.41.0 and earlier could apply one after a refused
// venue report (targetweight.RulesVersion). Even if a mark contradicts
// the later plan, reserve the earlier client order ID against reuse
// (ADR 0026, point 2, "Order identity").
//
// Invariant: the sale may have reached the venue, so it spends the
// incident's one attempt for the rest of the reading, whatever becomes of a
// later sale (ADR 0019, amended 2026-10-15; fail closed, AGENTS.md).
func (a *saleAttempt) countPassed(next string) {
	for _, id := range slices.Sorted(maps.Keys(a.passed)) {
		if id == next {
			continue
		}
		a.count(id)
		if a.spentBy == "" {
			a.spentBy = id
		}
	}
}

// retireSale counts the incident's sale id retired as never sent: it spent
// nothing, so it was not an attempt (ADR 0019, amended 2026-10-17, reading
// 4, as the owner's decision of 2026-10-22 reads it). The attempt an earlier
// sale spent (countPassed) stays spent, by that sale.
func (a *saleAttempt) retireSale(id string) {
	a.count(id)
	if a.attempted && id == a.clientOrderID {
		a.attempted, a.clientOrderID = a.spentBy != "", a.spentBy
	}
}

// count counts the incident's sale id in retired, once.
func (a *saleAttempt) count(id string) {
	delete(a.passed, id)
	if !a.counted[id] {
		a.counted[id] = true
		a.retired++
	}
}

// retirements reads a log's retirements of the incident's sales back to 98%
// by the engine's own rule (targetweight.RetirementVerdict), against what
// the log records of each sale as the engine reads it: its first release,
// the retirements applied, the broker listings naming it that the engine
// reads, and the venue's reports and executions naming it (ADR 0026, point 2, "Boost",
// amended 2026-10-22, and point 5: recovered, never recomputed). No
// clearance the engine applies names a sale: it clears only an order its
// Boost count holds as awaiting a decided session's verdict
// (targetweight.BoostVerdicts.ClearNeverSent), which a sale never is, so
// neither a clearance nor the count is read.
type retirements struct {
	account  string
	released map[string]event.OrderReleasedPayload
	// releasedBy names the input among whose decisions each order's first
	// release is recorded.
	releasedBy map[string]string
	retired    map[string]bool // retirements applied
	named      map[string]bool // named by a venue, in a record read or refused: it was sent or may have been
}

func newRetirements(account string) *retirements {
	return &retirements{account: account, released: map[string]event.OrderReleasedPayload{}, releasedBy: map[string]string{}, retired: map[string]bool{}, named: map[string]bool{}}
}

// reportNamesSale reports whether a fill or lifecycle report may name a
// sale of the incident or an order being settled. As in observe, an
// unrecognised ID may name any earlier release (ADR 0026, point 2, "Boost").
func (r *retirements) reportNamesSale(env event.Envelope, sales, settling map[string]bool) bool {
	names, ok := event.VenueReportNames(env, func(id string) bool { _, ok := r.released[id]; return ok })
	if ok {
		for id := range r.released {
			if (sales[id] || settling[id]) && names(id) {
				return true
			}
		}
	}
	return false
}

// checkListingKeys keeps a later open_orders from hiding an earlier listing
// of a released order (ADR 0019, docs/manual/restart.md).
func checkListingKeys(env event.Envelope, logName string) error {
	if err := event.CheckBrokerSnapshotKeys(env.Payload); err != nil {
		return fmt.Errorf("engine: decode %s in %s: %w", env.ID, logName, err)
	}
	return nil
}

// observe records what entry says of an order a retirement may name, as the
// engine reads it: a venue's lifecycle report or execution, whether the
// engine read it or refused it, names its order, or every order released
// before it when it names none of them (event.VenueReportNames); and a broker
// snapshot of its account names each order it lists under its instrument. A
// record that cannot be decoded refuses, through decode, and so does a
// release that does not read at its schema version (readDecision).
//
// Invariant: none of the three is validated beyond the above. One that does
// not validate, at any version, still names its order: it is evidence that
// the order may have been sent, and passing it over could apply a retirement
// the engine refused and attempt the incident's one sale twice (ADR 0015;
// ADR 0019, amended 2026-10-15; fail closed, AGENTS.md).
//
// input is the input whose decisions entry is among, recorded with an
// order's first release.
func (r *retirements) observe(entry journal.Entry, input, logName string, decode func(event.Envelope, any) error) error {
	env := entry.Envelope
	switch {
	case entry.Kind == journal.KindDecision && env.Type == event.OrderReleasedEventType:
		p, err := readDecision[event.OrderReleasedPayload](env, event.OrderReleasedVersions(), logName)
		if err != nil {
			return err
		}
		if _, ok := r.released[p.ClientOrderID]; !ok {
			r.released[p.ClientOrderID], r.releasedBy[p.ClientOrderID] = p, input
		}
	case entry.Kind != journal.KindInput:
	case env.Type == event.OrderLifecycleEventType, env.Type == event.FillEventType:
		// Read or refused, it names its order (event.VenueReportNames).
		names, _ := event.VenueReportNames(env, func(id string) bool { _, ok := r.released[id]; return ok })
		for id := range r.released {
			if names(id) {
				r.named[id] = true
			}
		}
		// The log is still refused over a report that does not decode.
		if env.Type == event.FillEventType {
			return decode(env, &event.TargetWeightFillPayload{})
		}
		return decode(env, &event.LimitOrderLifecyclePayload{})
	case env.Type == event.BrokerSnapshotEventType:
		if err := checkListingKeys(env, logName); err != nil {
			return err
		}
		var p struct {
			AccountID  string `json:"account_id"`
			OpenOrders []struct {
				ClientOrderID string `json:"client_order_id"`
				InstrumentID  string `json:"instrument_id"`
			} `json:"open_orders"`
		}
		if err := decode(env, &p); err != nil {
			return err
		}
		for _, l := range p.OpenOrders {
			if o, ok := r.released[l.ClientOrderID]; ok && p.AccountID == r.account && l.ClientOrderID != "" && o.InstrumentID == l.InstrumentID {
				r.named[l.ClientOrderID] = true
			}
		}
	}
	return nil
}

// retire applies retirement p, journalled as input inputID, when the engine
// applies it by its own rule (targetweight.RetirementVerdict), recording it,
// and otherwise returns the engine's refusal. A retirement the engine may
// have refused is never taken as applied (fail closed, AGENTS.md).
func (r *retirements) retire(inputID string, p event.OrderRetiredPayload) error {
	_, err := targetweight.RetirementVerdict(targetweight.RetirementState{
		AccountID: r.account,
		Released:  func(id string) (event.OrderReleasedPayload, bool) { o, ok := r.released[id]; return o, ok },
		Retired:   func(id string) bool { return r.retired[id] },
		Named:     func(id string) bool { return r.named[id] },
	}, inputID, p)
	if err != nil {
		return err
	}
	r.retired[p.ClientOrderID] = true
	return nil
}

// SaleRetirements applies a log's retirements of sales back to 98% record
// by record (ADR 0019, amended 2026-10-17, reading 4). It applies no
// refusal marks. Callers must reproduce saleAttemptAtEnd's handling of marks,
// including refusing marks that name an input from another group and keeping
// a marked order refused for later retirements.
type SaleRetirements struct{ r *retirements }

// NewSaleRetirements reads the retirements of account's log.
func NewSaleRetirements(account string) SaleRetirements {
	return SaleRetirements{newRetirements(account)}
}

// Observe records what env says of an order a retirement may name
// (retirements.observe). One that does not decode says nothing here; the
// approval's own reading refuses the log over it.
func (s SaleRetirements) Observe(env event.Envelope) {
	kind := journal.KindInput
	if env.Type == event.OrderReleasedEventType {
		kind = journal.KindDecision
	}
	_ = s.r.observe(journal.Entry{Kind: kind, Envelope: env}, "", "", func(e event.Envelope, v any) error { return json.Unmarshal(e.Payload, v) })
}

// Retire reports whether the engine applies retirement p, journalled as input
// inputID and valid at its schema version, recording it when it does.
func (s SaleRetirements) Retire(inputID string, p event.OrderRetiredPayload) bool {
	return s.r.retire(inputID, p) == nil
}

// CheckSaleAttempt refuses an approval that carries the approved log's
// incident in force with its one sale back to 98% stated not attempted when
// the log records an attempt: a fresh run learns of an earlier attempt only
// from the approval, and would otherwise attempt the sale twice (ADR 0019,
// amended 2026-10-15), and one stating fewer of the incident's sales
// retired as never sent than the log records, since the next attempt would
// reuse a retired order's client order ID (ADR 0026, point 2, "Order
// identity"). The adapter's settlements of never-sent sales the approval
// carries are read as ReadEndState reads them, by the engine's own rule:
// one the log does not bear out, or that is of no sale of the incident,
// refuses the approval (fail closed, AGENTS.md). The owner may state a hand
// sale the log does not record. Even then, or when clearing the incident,
// the attempt must be readable, including its refusal marks (ADR 0027,
// note of 2026-12-17, "a refused venue report is marked in the log").
// logName names the approved log in a refusal.
func CheckSaleAttempt(entries []journal.Entry, approval event.OperatorRunApprovedPayload, logName string) error {
	in := approval.IncidentInForce
	if in == nil {
		_, err := saleAttemptAtEnd(entries, approval.IncidentID, approval.AccountID, logName, nil)
		return withCashRefusal(entries, logName, err)
	}
	sale, err := saleAttemptAtEnd(entries, in.IncidentID, approval.AccountID, logName, in.SaleSettlements)
	if err != nil {
		return withCashRefusal(entries, logName, err)
	}
	if len(sale.settled) != len(in.SaleSettlements) {
		var named []string
		for _, s := range in.SaleSettlements {
			if !slices.ContainsFunc(sale.settled, func(t event.NeverSentSettlement) bool {
				return t.Retirement.ClientOrderID == s.Retirement.ClientOrderID
			}) {
				named = append(named, s.Retirement.ClientOrderID)
			}
		}
		return fmt.Errorf("engine: the approval carries the settlement of order(s) %s as never sent, which %s does not record as a sale of incident %s: an approval carries only the incident's own sales (ADR 0019, amended 2026-10-15)",
			strings.Join(named, ", "), logName, in.IncidentID)
	}
	switch {
	case *in.SaleAttempted:
		return nil
	case !sale.attempted && in.SaleRetiredAttempts < sale.retired:
		return fmt.Errorf("engine: %s records %d of incident %s's sales back to 98%% retired as never sent, but the approval states %d: each had a client order ID of its own, which the next attempt must not reuse (ADR 0026, point 2, \"Order identity\")",
			logName, sale.retired, in.IncidentID, in.SaleRetiredAttempts)
	case !sale.attempted:
		return nil
	}
	return fmt.Errorf("engine: %s records an attempt of incident %s's one sale back to 98%% (sale client order %q), but the approval states it not attempted: it is attempted once per incident and never retried automatically (ADR 0019, amended 2026-10-15)",
		logName, in.IncidentID, sale.clientOrderID)
}

// ApprovalRequest is what the owner supplies for an approval: which log,
// who approves and when, to clear the incident the log ended in under
// ADR 0019's recovery procedure, that incident's ID, or, for a sale made by
// hand that the log does not record, SaleAttempted.
type ApprovalRequest struct {
	AccountID            string
	PreviousLog          string
	PreviousLogFinalHash string
	ApprovedBy           string
	ApprovedAt           time.Time
	ClearIncident        string
	// SaleAttempted states the incident held in force as having had its one
	// sale back to 98% attempted, for a sale the owner made by hand that the
	// log does not record.
	SaleAttempted bool
	// StartingBook is whether the approval states the starting book the
	// owner checked in IBKR (-positions, -cash, -currency), which supersedes
	// a pending cash difference the log leaves undecided.
	StartingBook bool
}

// ProposeApproval builds the approval of a fresh run after a log ending in
// end: Boost's latch in force, or for a momentum log the rebalance in
// progress or none, and either the incident end holds carried in
// force with its state, scope (instruments and cash components) and sale
// attempt, with the adapter's settlements of its never-sent sales as their
// evidence, or, when the owner clears it, that incident cleared by its ID and
// none in force (ADR 0027, amended 2026-10-17; ADR 0019, amended
// 2026-09-24, "The state survives a restart"). Clearing an incident other
// than the one end holds is refused. req.SaleAttempted states an unrecorded
// hand sale as the incident's one attempt, carried attempted with the
// recorded one; it is refused with ClearIncident, on a log ending Normal,
// and where end already records the attempt (ADR 0019, amended 2026-10-15).
// A log that leaves a pending cash difference undecided is refused unless
// req states the starting book (ADR 0019, amended 2026-10-21).
func ProposeApproval(end EndState, req ApprovalRequest) (event.OperatorRunApprovedPayload, error) {
	p := event.OperatorRunApprovedPayload{
		AccountID: req.AccountID, PreviousLog: req.PreviousLog, PreviousLogFinalHash: req.PreviousLogFinalHash,
		ApprovedBy: req.ApprovedBy, ApprovedAt: req.ApprovedAt, Boost: event.BoostStateInForce{Latched: new(end.Latched)},
	}
	if end.Momentum {
		// An IRA's state in force is its rebalance in progress, or none
		// (ADR 0026, point 5); it has no latch.
		p.Boost, p.Momentum = event.BoostStateInForce{}, &event.MomentumStateInForce{RebalanceInProgress: end.Rebalance}
	}
	switch {
	case req.SaleAttempted && req.ClearIncident != "":
		return event.OperatorRunApprovedPayload{}, errors.New("restart: -sale-attempted states the sale of an incident left in force, and -clear-incident leaves none in force: use one or the other")
	case req.SaleAttempted && end.IncidentID == "":
		return event.OperatorRunApprovedPayload{}, fmt.Errorf("restart: %s records no incident, so there is no sale to state as attempted: it ended normal", req.PreviousLog)
	case req.SaleAttempted && end.SaleAttempted:
		return event.OperatorRunApprovedPayload{}, fmt.Errorf("restart: %s already records an attempt of incident %s's one sale back to 98%%, so the approval carries it attempted without -sale-attempted", req.PreviousLog, end.IncidentID)
	case len(end.PendingCash) > 0 && !req.StartingBook:
		return event.OperatorRunApprovedPayload{}, pendingRefusal(req.PreviousLog, end.PendingCash)
	case req.ClearIncident != "" && end.IncidentID == "":
		return event.OperatorRunApprovedPayload{}, fmt.Errorf("restart: %s records no incident, so there is none to clear: it ended normal", req.PreviousLog)
	case req.ClearIncident != "" && req.ClearIncident != end.IncidentID:
		return event.OperatorRunApprovedPayload{}, fmt.Errorf("restart: %s ended %s in incident %s, so that is the incident to clear, not %s", req.PreviousLog, end.State, end.IncidentID, req.ClearIncident)
	case req.ClearIncident != "":
		p.IncidentID = req.ClearIncident
	case end.IncidentID != "":
		p.IncidentInForce = &event.IncidentInForce{
			IncidentID: end.IncidentID, State: end.State, ScopeInstrumentIDs: end.Scope, ScopeCashComponents: end.ScopeCash, ScopeOrderIDs: end.ScopeOrders,
			ScopeOrderInstruments: end.ScopeOrderInstruments, OrdersUnknown: end.OrdersUnknown,
			SaleAttempted: new(end.SaleAttempted || req.SaleAttempted), SaleClientOrderID: end.SaleClientOrderID,
			SaleRetiredAttempts: end.SaleRetiredAttempts, SaleSettlements: end.SaleSettlements,
		}
	}
	if err := p.Validate(); err != nil {
		return event.OperatorRunApprovedPayload{}, errors.Join(errors.New("restart: the approval is refused"), err)
	}
	return p, nil
}

// pendingCashAtEnd returns every cash difference the approved log reported
// as a pending cash read (a risk.reconciliation.result classified
// pending-cash-read) with no later result deciding it: one for the same
// reconciliation input, explained or unexplained (risklimit's settlement).
// A result that cannot be read at its schema version refuses, naming it in
// logName (readDecision).
func pendingCashAtEnd(entries []journal.Entry, logName string) ([]PendingCashRead, error) {
	var pending []PendingCashRead
	for _, entry := range entries {
		env := entry.Envelope
		if entry.Kind != journal.KindDecision || env.Type != event.ReconciliationResultEventType {
			continue
		}
		p, err := readDecision[event.ReconciliationResultPayload](env, event.ReconciliationResultVersions(), logName)
		if err != nil {
			return nil, err
		}
		if p.Classification != event.ReconciliationPendingCashRead {
			pending = slices.DeleteFunc(pending, func(pc PendingCashRead) bool { return pc.InputID == p.InputID })
			continue
		}
		pc := PendingCashRead{InputID: p.InputID, ReconciliationID: p.ReconciliationID, Currency: p.Currency}
		for _, c := range p.Components {
			if c.Component == event.ReconciliationComponentCash {
				pc.Residual = c.Residual
			}
		}
		pending = append(pending, pc)
	}
	return pending, nil
}

// pendingRefusal states why a fresh run's approval without a starting book
// is refused while pending names an undecided cash difference (ADR 0019,
// amended 2026-10-21).
func pendingRefusal(logName string, pending []PendingCashRead) error {
	named := make([]string, 0, len(pending))
	for _, pc := range pending {
		named = append(named, fmt.Sprintf("reconciliation %s (input %s) found %s %s", pc.ReconciliationID, pc.InputID, event.FormatCents(pc.Residual), pc.Currency))
	}
	return fmt.Errorf("restart: %s ends with a cash difference pending a reading of IBKR's statement and not yet decided: %s; a fresh run starts with none pending, so it would be forgotten: wait until the Flex reader's records explain it or it is decided, or state the book you checked in IBKR after the transfer with -positions, -cash and -currency, which supersedes it (ADR 0019, amended 2026-10-21)",
		logName, strings.Join(named, "; "))
}

// CheckPendingCash requires a checked starting book for a refused paired
// reconciliation or an undecided cash difference, which a fresh run would
// forget (ADR 0019, amended 2026-10-21). Even a stated book cannot bypass
// decoding the paired reading (docs/manual/restart.md).
// logName names the approved log in a refusal.
func CheckPendingCash(entries []journal.Entry, approval event.OperatorRunApprovedPayload, logName string) error {
	_, marked, err := latestSnapshotMissingCash(entries, logName)
	if err != nil {
		return err
	}
	if marked && approval.StartingBook == nil {
		return fmt.Errorf("restart: %s marks the reconciliation paired with the latest account snapshot as refused; investigate the stop and state the starting book you checked in IBKR (docs/manual/restart.md)", logName)
	}
	pending, err := pendingCashAtEnd(entries, logName)
	if err != nil || len(pending) == 0 || approval.StartingBook != nil {
		return err
	}
	return pendingRefusal(logName, pending)
}
