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
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// EndState is the state an approved log ends in that a fresh run cannot
// recompute from bars, read from the log's own records: what the owner's
// approval states, and what the operator is told before approving.
type EndState struct {
	// LatestSnapshotMissingCash reports that the account's latest snapshot
	// input has no paired reconciliation with total cash read. No snapshot
	// leaves the earlier approval chain in force (docs/manual/restart.md).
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
// undecodable evidence, a settlement the log does not bear out, or an
// open-order listing after the release of an incident sale or a settled
// order that does not identify every row refuses the reading, naming
// logName, even if the owner will clear the incident (ADR 0019, amended
// 2026-10-17, reading 4). A Boost log is also refused by CheckBoostListings,
// with no incident or settlement needed: for a listing of an order it retired
// as never sent, or for a release, recovered decision or broker snapshot's
// rows that do not decode (ADR 0026, note of 2026-12-26 and its
// clarification of 2026-12-26).
func ReadEndState(entries []journal.Entry, accountID, logName string, settlements ...event.NeverSentSettlement) (EndState, error) {
	var end EndState
	var err error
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
	if end.PendingCash, err = pendingCashAtEnd(entries, accountID, logName); err != nil {
		return EndState{}, err
	}
	if end.LatestSnapshotMissingCash, err = latestSnapshotMissingCash(entries, logName); err != nil {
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
	// A Boost log is read back for its listings too, after every other
	// refusal: one that lists an order it retired as never sent, unmarked
	// because the run stopped before the mark was written, is refused as
	// the engine refuses it, so no fresh run is approved from it (ADR 0026,
	// note of 2026-12-26; fail closed, AGENTS.md).
	if !end.Momentum {
		if err := CheckBoostListings(entries, logName); err != nil {
			return EndState{}, err
		}
	}
	return end, nil
}

// latestSnapshotMissingCash reads the previous close's paired cash evidence
// (docs/manual/reconciliation.md; ADR 0019 and ADR 0027). Pairing replaces
// only the final :account.snapshot suffix with :account.reconciliation;
// inputs count even without decisions, and only total-cash unread blocks it;
// a paired input of another type refuses.
// The latest snapshot is taken whatever account it names, as the adapter's
// book basis takes it: a log is one account's.
func latestSnapshotMissingCash(entries []journal.Entry, logName string) (bool, error) {
	byID := make(map[string]event.Envelope)
	var latest *event.Envelope
	for _, entry := range entries {
		if entry.Kind != journal.KindInput {
			continue
		}
		env := entry.Envelope
		byID[env.ID] = env
		if env.Type == event.AccountSnapshotEventType {
			latest = &env
		}
	}
	if latest == nil {
		return false, nil
	}
	if !strings.HasSuffix(latest.ID, ":"+event.AccountSnapshotEventType) {
		return true, nil
	}
	paired := strings.TrimSuffix(latest.ID, event.AccountSnapshotEventType) + event.ReconciliationEventType
	reading, ok := byID[paired]
	if !ok {
		return true, nil
	}
	// An input of another type under the paired ID is a log whose IDs and
	// types disagree; it is never read as cash evidence (ADR 0019, note of
	// 2026-12-25). Invariant: only an account.reconciliation reaches the
	// cash reader.
	if reading.Type != event.ReconciliationEventType {
		return false, brokenGroup(logName, reading.ID, fmt.Sprintf("the latest snapshot %s pairs with it, and it is a %s input, not %s", latest.ID, reading.Type, event.ReconciliationEventType))
	}
	if err := checkVersion(reading, event.ReconciliationVersions(), logName); err != nil {
		return false, err
	}
	var p event.ReconciliationPayload
	if err := json.Unmarshal(reading.Payload, &p); err != nil {
		return false, fmt.Errorf("engine: decode %s in %s: %w", reading.ID, logName, err)
	}
	return !p.Readable(event.ReconciliationComponentCash), nil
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
// An open-order listing recorded after the release of an incident sale or a
// settled order that does not identify every row it lists could name that
// order, so it refuses the reading by name, whatever follows it (ADR 0019,
// amended 2026-10-17, reading 4; fail closed, AGENTS.md).
//
// The result includes the attempt's client order ID when sent, the settlements
// that retired incident sales and the retirement count. This counts retirements
// carried by the log's approval and those under earlier rules (countPassed)
// so the next attempt never reuses a retired ID (ADR 0026, point 2, "Order
// identity"). A Normal log has no incident or attempt. Its settlements are
// still checked.
func saleAttemptAtEnd(entries []journal.Entry, incident, accountID, logName string, settlements []event.NeverSentSettlement) (saleAttempt, error) {
	approval, inherited, err := approvalIndex(entries, logName)
	if err != nil {
		return saleAttempt{}, err
	}
	if incident == "" && len(settlements) == 0 {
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
			err := r.observe(entry, input, logName, decode)
			if ambiguous := (*ambiguousListing)(nil); errors.As(err, &ambiguous) {
				// Only a listing after a release of the incident's sale, or
				// of an order being settled, refuses the reading. It may
				// name either, so neither is retired as never sent from
				// this log (ADR 0019, amended 2026-10-17, reading 4).
				var could []string
				for id := range r.released {
					if sales[id] || settling[id] {
						could = append(could, id)
					}
				}
				if len(could) == 0 {
					// The log is still refused over a listing that does
					// not decode.
					if ambiguous.undecodable != nil {
						return saleAttempt{}, ambiguous.undecodable
					}
					continue
				}
				slices.Sort(could)
				return saleAttempt{}, fmt.Errorf("engine: the sale attempt in %s cannot be read back: broker snapshot %s may list order(s) %s, released before it, but %w, so no approval can state them never sent; keep the adapter and engine stopped and check IBKR's open orders and executions by orderRef (ADR 0019, amended 2026-10-17, reading 4; docs/manual/restart.md, \"A listing that could name the sale\")",
					logName, env.ID, strings.Join(could, ", "), ambiguous)
			}
			if err != nil {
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
// type counts as a mismatch. A mark stating input_id or input_type more than
// once, in any case, has no readable identity: encoding/json matches keys
// case-insensitively and keeps the last copy, so which input it names would
// depend on the reader. It is misplaced for every input ID any copy names,
// its own group's included, and never matches its group's input. It has
// no readable input ID when no copy of input_id reads, none stated included,
// or any copy does not read as a non-empty string, though it stays
// misplaced for every copy that does read (ADR 0015, fail closed;
// docs/manual/engine.md, "A venue report the engine refuses").
// A later misplaced mark for the same ID replaces the earlier one. The
// second result names the last mark whose input ID cannot be read, if any.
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
		if ids, unreadable, repeated := statedIdentity(mark.Payload); repeated {
			for _, id := range ids {
				misplaced[id] = fmt.Errorf("%s %s states its input ID or type more than once, so which input it names is unknown (one copy names %s)", mark.Type, mark.ID, id)
			}
			if unreadable {
				unreadableID = fmt.Errorf("%s %s has no readable input ID", mark.Type, mark.ID)
			}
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

// statedIdentity reads payload, a mark's, as one JSON object and returns the
// value of every key matching input_id case-insensitively (strings.EqualFold,
// as encoding/json matches a field), whether any of those values is not a
// non-empty string, and whether input_id or input_type is stated more than
// once in any case. A repeated payload with no readable input_id copy, none
// stated included, is unreadable, so a repeated input_type alone never
// leaves a mark with no ID unflagged (ADR 0015, fail closed). A payload that
// is not one valid object is not repeated: MisplacedRefusalMarks reads it as
// it reads any other mark.
func statedIdentity(payload json.RawMessage) (ids []string, unreadable, repeated bool) {
	if !json.Valid(payload) {
		return nil, false, false
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false, false
	}
	var idKeys, typeKeys int
	for dec.More() {
		// payload is one valid object, so each member reads as a string key
		// and a value; this guard only fails closed should that ever not hold.
		tok, err := dec.Token()
		key, isKey := tok.(string)
		var raw json.RawMessage
		if err != nil || !isKey || dec.Decode(&raw) != nil {
			return ids, true, true
		}
		switch {
		case strings.EqualFold(key, "input_type"):
			typeKeys++
		case strings.EqualFold(key, "input_id"):
			idKeys++
			var id string
			if json.Unmarshal(raw, &id) != nil || id == "" {
				unreadable = true
				continue
			}
			ids = append(ids, id)
		}
	}
	repeated = idKeys > 1 || typeKeys > 1
	return ids, unreadable || (repeated && len(ids) == 0), repeated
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
// venue report (targetweight.BoostRulesVersion). Even if a mark contradicts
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

// observe records what entry says of an order a retirement may name, as the
// engine reads it: a venue's lifecycle report or execution, whether the
// engine read it or refused it, names its order, or every order released
// before it when it names none of them (event.VenueReportNames); and a broker
// snapshot of its account names each order it lists under its instrument,
// and every order released before it when its listing does not identify
// each row (listingAmbiguity), which observe returns as an ambiguousListing.
// A snapshot that does not decode, or is at a version the engine does not
// know, is returned as an ambiguousListing too, carrying the decode error.
// Any other record that cannot be decoded refuses, through decode, and so
// does a release that does not read at its schema version (readDecision).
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
		var p struct {
			AccountID  string `json:"account_id"`
			OpenOrders []struct {
				ClientOrderID string `json:"client_order_id"`
				InstrumentID  string `json:"instrument_id"`
			} `json:"open_orders"`
		}
		err := decode(env, &p)
		var reason string
		switch {
		case err != nil:
			reason = "does not decode: " + err.Error()
		case !slices.Contains(event.BrokerSnapshotVersions(), env.SchemaVersion):
			// A schema this build does not read cannot show an order
			// absent (ADR 0019, amended 2026-10-17, reading 4; fail
			// closed, AGENTS.md).
			reason = fmt.Sprintf("is at snapshot version %d, which this engine does not read", env.SchemaVersion)
		default:
			reason = listingAmbiguity(env.Payload)
		}
		if reason != "" {
			// A listing not read in full may list any order released
			// before it.
			for id := range r.released {
				r.named[id] = true
			}
			return &ambiguousListing{reason: reason, undecodable: err}
		}
		for _, l := range p.OpenOrders {
			if o, ok := r.released[l.ClientOrderID]; ok && p.AccountID == r.account && l.ClientOrderID != "" && o.InstrumentID == l.InstrumentID {
				r.named[l.ClientOrderID] = true
			}
		}
	}
	return nil
}

// ambiguousListing is a broker snapshot whose open-order listing could name
// an order released before it without identifying every row it lists,
// including one that does not decode or is at an unknown version.
// undecodable, when set, is the decode error that refuses the listing
// even where it could name no relevant order.
type ambiguousListing struct {
	reason      string
	undecodable error
}

func (a *ambiguousListing) Error() string { return "the open-order listing " + a.reason }

// listingAmbiguity says why the open-order listing of broker snapshot
// payload raw, which decodes, could list an order without identifying it,
// or returns "" when every row is identified. An order is identified by the
// snapshot's account and the row's client order ID and instrument, each
// stated once as a nonempty, unpadded string that decodes losslessly. The
// listing must be stated as a list and not declared unreadable, under a
// declaration of recognised components in strictly ascending order, each
// row must decode as a broker order, and no field the reading relies on may
// be stated in another case. Anything less may hide the order
// it lists (ADR 0019, amended 2026-10-17, reading 4; fail closed,
// AGENTS.md).
//
// Invariant: an identity is never trimmed or repaired to match.
func listingAmbiguity(raw json.RawMessage) string {
	if err := event.RefuseDuplicateKeys(raw, "the snapshot"); err != nil {
		return "is ambiguous: " + err.Error()
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return "is in no snapshot object"
	}
	if reason := aliasedKey("the snapshot", top, "account_id", "unreadable", "open_orders"); reason != "" {
		return "is ambiguous: " + reason
	}
	if reason := identityAmbiguity("the snapshot's account_id", top["account_id"]); reason != "" {
		return "has no identified account: " + reason
	}
	if declared := bytes.TrimSpace(top["unreadable"]); declared != nil && string(declared) != "null" {
		var components []json.RawMessage
		if json.Unmarshal(declared, &components) != nil {
			return "is under an unreadable declaration that is not a list"
		}
		previous := ""
		for i, c := range components {
			var name string
			if c = bytes.TrimSpace(c); len(c) == 0 || c[0] != '"' || json.Unmarshal(c, &name) != nil {
				return fmt.Sprintf("is under an unreadable declaration whose component %d is not a name", i+1)
			}
			switch name {
			case event.BrokerComponentExcessLiquidity, event.BrokerComponentNetLiquidation, event.BrokerComponentOpenOrders, event.BrokerComponentPositions:
			default:
				return fmt.Sprintf("is under an unreadable declaration naming unrecognised component %q", name)
			}
			if i > 0 && name <= previous {
				return "is under an unreadable declaration not in strictly ascending order"
			}
			if name == event.BrokerComponentOpenOrders {
				return "is declared unreadable"
			}
			previous = name
		}
	}
	list := bytes.TrimSpace(top["open_orders"])
	var rows []json.RawMessage
	if list == nil || string(list) == "null" || json.Unmarshal(list, &rows) != nil {
		return "is not stated as a list"
	}
	for i, row := range rows {
		if err := event.RefuseDuplicateKeys(row, fmt.Sprintf("row %d", i+1)); err != nil {
			return "is ambiguous: " + err.Error()
		}
		var fields map[string]json.RawMessage
		var order event.BrokerOrder
		switch {
		case json.Unmarshal(row, &fields) != nil || fields == nil:
			return fmt.Sprintf("has a row %d that is no object", i+1)
		case json.Unmarshal(row, &order) != nil:
			return fmt.Sprintf("has a row %d that does not decode as a broker order", i+1)
		}
		if reason := aliasedKey(fmt.Sprintf("row %d", i+1), fields, "client_order_id", "instrument_id"); reason != "" {
			return "is ambiguous: " + reason
		}
		for _, field := range []string{"client_order_id", "instrument_id"} {
			if reason := identityAmbiguity(field, fields[field]); reason != "" {
				return fmt.Sprintf("has a row %d with no identified order: %s", i+1, reason)
			}
		}
	}
	return ""
}

// aliasedKey says why object, named where, states one of names under
// another case, or returns "" when it states none. encoding/json matches a
// field name case-insensitively, so the engine reads such a key as the
// field while an exact lookup misses it; an unreadable declaration missed
// this way would leave the listing read as clear (ADR 0019, amended
// 2026-10-17, reading 4; fail closed, AGENTS.md).
func aliasedKey(where string, object map[string]json.RawMessage, names ...string) string {
	keys := slices.Sorted(maps.Keys(object))
	for _, key := range keys {
		for _, name := range names {
			if key != name && strings.EqualFold(key, name) {
				return fmt.Sprintf("%s: key %q states %s in another case", where, key, name)
			}
		}
	}
	return ""
}

// identityAmbiguity says why raw, the value of identity field name, does not
// identify, or returns "" when it is a nonempty, unpadded string that
// decodes losslessly. encoding/json replaces invalid UTF-8 and an unpaired
// surrogate escape with U+FFFD without an error, so a value holding U+FFFD
// is refused, even one stated as such (fail closed, AGENTS.md).
func identityAmbiguity(name string, raw json.RawMessage) string {
	var v string
	switch {
	case raw == nil:
		return name + " is missing"
	case json.Unmarshal(raw, &v) != nil || v == "":
		return name + " is not a nonempty string"
	case strings.TrimSpace(v) != v:
		return name + " is blank or padded"
	case !utf8.Valid(raw) || strings.ContainsRune(v, utf8.RuneError):
		return name + " does not decode losslessly"
	}
	return ""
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
// (retirements.observe). A listing that does not decode, is at a snapshot
// version this build does not read, or could name an order without
// identifying it, may name every order released before it,
// so none of their retirements is applied (ADR 0019, amended 2026-10-17,
// reading 4); the approval's own reading refuses the log over it.
//
// For such a listing Observe returns the client order IDs released before
// it, which it may name, in lexical order, and nil for any other record. It
// keeps nothing new: the approval's reading refuses the log when one of them
// is a sale of the incident it reads (saleAttemptAtEnd), so a caller giving
// advice from the same log treats that history as blocked from that record
// on (docs/manual/restart.md, "A listing that could name the sale").
func (s SaleRetirements) Observe(env event.Envelope) []string {
	kind := journal.KindInput
	if env.Type == event.OrderReleasedEventType {
		kind = journal.KindDecision
	}
	err := s.r.observe(journal.Entry{Kind: kind, Envelope: env}, "", "", func(e event.Envelope, v any) error { return json.Unmarshal(e.Payload, v) })
	if ambiguous := (*ambiguousListing)(nil); !errors.As(err, &ambiguous) {
		return nil
	}
	var could []string
	for id := range s.r.released {
		could = append(could, id)
	}
	slices.Sort(could)
	return could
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
// note of 2026-12-17, "a refused venue report is marked in the log"), and
// no open-order listing after the release of an incident sale or a settled
// order may leave a row unidentified (ADR 0019, amended 2026-10-17,
// reading 4).
// logName names the approved log in a refusal.
func CheckSaleAttempt(entries []journal.Entry, approval event.OperatorRunApprovedPayload, logName string) error {
	in := approval.IncidentInForce
	if in == nil {
		_, err := saleAttemptAtEnd(entries, approval.IncidentID, approval.AccountID, logName, nil)
		return err
	}
	sale, err := saleAttemptAtEnd(entries, in.IncidentID, approval.AccountID, logName, in.SaleSettlements)
	if err != nil {
		return err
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
// logName (readDecision), and so does a result outside its group (inGroup),
// a settlement of a pending difference
// classified other than explained or unexplained, or naming no pending
// difference still open earlier in the log, or standing out of order
// (settlementInOrder), or breaking its repeat family (familyInOrder,
// opensInFamily), and so does a reconciliation input with no result of its
// own or more than one (ADR 0019, note of 2026-12-25), and so does a snapshot
// group's result outside the two shapes such a group holds
// (inSnapshotShape). accountID is the account the approval names, which
// every result names; a result naming another refuses (otherAccountResult).
func pendingCashAtEnd(entries []journal.Entry, accountID, logName string) ([]PendingCashRead, error) {
	// A committed reconciliation input has its own result after it, not only
	// settlements; checked before any settlement applies (ADR 0019, note of
	// 2026-12-25).
	own := map[string]bool{}
	for _, entry := range entries {
		env := entry.Envelope
		if entry.Kind == journal.KindDecision && env.Type == event.ReconciliationResultEventType && !strings.Contains(env.ID, pendingCashSettlementMark) {
			own[env.CausationID] = true
		}
	}
	for _, entry := range entries {
		env := entry.Envelope
		if entry.Kind != journal.KindInput || env.Type != event.ReconciliationEventType || own[env.ID] {
			continue
		}
		// Read at its recorded version before it is named a group with no
		// result of its own (ADR 0015).
		if err := checkVersion(env, event.ReconciliationVersions(), logName); err != nil {
			return nil, err
		}
		var r event.ReconciliationPayload
		if err := json.Unmarshal(env.Payload, &r); err != nil {
			return nil, fmt.Errorf("engine: decode %s in %s: %w", env.ID, logName, err)
		}
		return nil, brokenGroup(logName, env.ID, "the reconciliation input has no result of its own")
	}
	inputs := map[string]event.Envelope{}
	for _, entry := range entries {
		if entry.Kind == journal.KindInput {
			inputs[entry.Envelope.ID] = entry.Envelope
		}
	}
	// shapes holds, by group, the snapshot shapes its own results name
	// (snapshot-cash: or close-snapshot:), read before any of them applies.
	shapes := map[string]map[string]bool{}
	for _, entry := range entries {
		env := entry.Envelope
		if entry.Kind != journal.KindDecision || env.Type != event.ReconciliationResultEventType || strings.Contains(env.ID, pendingCashSettlementMark) {
			continue
		}
		var p struct {
			ReconciliationID string `json:"reconciliation_id"`
		}
		if json.Unmarshal(env.Payload, &p) != nil {
			// readDecision refuses it in log order.
			continue
		}
		for _, prefix := range []string{snapshotCashPrefix, reconcile.CloseSnapshotPrefix} {
			if strings.HasPrefix(p.ReconciliationID, prefix) {
				if shapes[env.CausationID] == nil {
					shapes[env.CausationID] = map[string]bool{}
				}
				shapes[env.CausationID][prefix] = true
			}
		}
	}
	var pending []PendingCashRead
	// open holds, by pending input, the group each open pending difference
	// stands in and its family original's reading time; ownSeen the groups
	// whose own result has been read; ownInput the inputs given one.
	open, ownSeen, ownInput := map[string]openPending{}, map[string]bool{}, map[string]bool{}
	// expect holds the settlements of a family's repeats still owed, at once
	// and in the same group, after its original's settlement.
	var expect []repeatSettlement
	for _, entry := range entries {
		env := entry.Envelope
		if entry.Kind != journal.KindDecision || env.Type != event.ReconciliationResultEventType {
			continue
		}
		p, err := readDecision[event.ReconciliationResultPayload](env, event.ReconciliationResultVersions(), logName)
		if err != nil {
			return nil, err
		}
		settles := strings.Contains(env.ID, pendingCashSettlementMark)
		if err := inGroup(env, p, settles, inputs, accountID, logName); err != nil {
			return nil, err
		}
		if err := inSnapshotShape(env, p, settles, inputs[env.CausationID], shapes[env.CausationID], logName); err != nil {
			return nil, err
		}
		// One result of its own per reconciliation input, whatever its group:
		// a second would leave the reader to pick first or last (ADR 0019,
		// note of 2026-12-25).
		if !settles && ownInput[p.InputID] {
			return nil, brokenGroup(logName, env.ID, fmt.Sprintf("input %s has more than one result of its own", p.InputID))
		}
		if !settles {
			ownInput[p.InputID] = true
		}
		if strings.Contains(env.ID, pendingCashSettlementMark) && p.Classification != event.ReconciliationExplained && p.Classification != event.ReconciliationUnexplained {
			return nil, brokenGroup(logName, env.ID, fmt.Sprintf("it settles a pending cash difference only explained or unexplained, and it is %s", p.Classification))
		}
		if strings.Contains(env.ID, pendingCashSettlementMark) && !slices.ContainsFunc(pending, func(pc PendingCashRead) bool { return pc.InputID == p.InputID }) {
			return nil, brokenGroup(logName, env.ID, fmt.Sprintf("it settles no open pending cash difference earlier in this log (input %s)", p.InputID))
		}
		if settles {
			if err := settlementInOrder(env, open[p.InputID], ownSeen, inputs, logName); err != nil {
				return nil, err
			}
		}
		if expect, err = familyInOrder(env, p, settles, expect, open, pending, logName); err != nil {
			return nil, err
		}
		if !settles {
			ownSeen[env.CausationID] = true
		}
		if p.Classification != event.ReconciliationPendingCashRead {
			pending = slices.DeleteFunc(pending, func(pc PendingCashRead) bool { return pc.InputID == p.InputID })
			delete(open, p.InputID)
			continue
		}
		if err := opensInFamily(env, p, open, logName); err != nil {
			return nil, err
		}
		o := openPending{group: env.CausationID}
		if in, ok := inputs[env.CausationID]; ok {
			if o.asOf, err = inputAsOf(in, logName); err != nil {
				return nil, err
			}
			o.known = true
		}
		// A repeat leaves its family original's reading time as it is
		// (risklimit's gate compares a settlement with the original's).
		for _, orig := range open {
			if p.RepeatOf != "" && orig.reconciliationID == p.RepeatOf && orig.repeatOf == "" {
				o.asOf, o.known = orig.asOf, orig.known
			}
		}
		o.reconciliationID, o.repeatOf = p.ReconciliationID, p.RepeatOf
		open[p.InputID] = o
		pc := PendingCashRead{InputID: p.InputID, ReconciliationID: p.ReconciliationID, Currency: p.Currency}
		for _, c := range p.Components {
			if c.Component == event.ReconciliationComponentCash {
				pc.Residual = c.Residual
			}
		}
		pending = append(pending, pc)
	}
	if len(expect) > 0 {
		return nil, brokenGroup(logName, expect[0].original, fmt.Sprintf("repeat %s of its family is not settled with its original", expect[0].inputID))
	}
	return pending, nil
}

// inGroup refuses a reconciliation result env (payload p) that names no
// causing input, or one not in the log, or one neither an
// account.reconciliation nor an account.snapshot, or that names another
// account than the log's, accountID, or carries another ID than risklimit
// gives it in its group (reconciliation-result:<account>:<input>, and for a
// settlement that ID, ":pending-cash:" and the pending input) or, as the
// group's own result, names another input or, in a reconciliation's group,
// another reconciliation ID than the input's (ADR 0019, note of 2026-12-25).
func inGroup(env event.Envelope, p event.ReconciliationResultPayload, settles bool, inputs map[string]event.Envelope, accountID, logName string) error {
	if env.CausationID == "" {
		return brokenGroup(logName, env.ID, "it names no reconciliation input that caused it")
	}
	in, ok := inputs[env.CausationID]
	if !ok {
		return brokenGroup(logName, env.ID, fmt.Sprintf("its group's input %s is not in this log", env.CausationID))
	}
	if in.Type != event.ReconciliationEventType && in.Type != event.AccountSnapshotEventType {
		return brokenGroup(logName, env.ID, fmt.Sprintf("a reconciliation result stands in the group of a %s input", in.Type))
	}
	if p.AccountID != accountID {
		return otherAccountResult(logName, env.ID, p.AccountID, accountID)
	}
	want := "reconciliation-result:" + p.AccountID + ":" + in.ID
	if settles {
		want += pendingCashSettlementMark + p.InputID
	}
	if env.ID != want {
		return brokenGroup(logName, env.ID, fmt.Sprintf("its ID is not %s", want))
	}
	if !settles && p.InputID != in.ID {
		return brokenGroup(logName, env.ID, fmt.Sprintf("it names input %s, not its group's %s", p.InputID, in.ID))
	}
	if settles || in.Type != event.ReconciliationEventType {
		return nil
	}
	// A reconciliation's own result carries the reading's reconciliation ID
	// (reconcile.Reconcile copies it); the input is read at its recorded
	// version first (ADR 0015).
	if err := checkVersion(in, event.ReconciliationVersions(), logName); err != nil {
		return err
	}
	var r event.ReconciliationPayload
	if err := json.Unmarshal(in.Payload, &r); err != nil {
		return fmt.Errorf("engine: decode %s in %s: %w", in.ID, logName, err)
	}
	if p.ReconciliationID != r.ReconciliationID {
		return brokenGroup(logName, env.ID, fmt.Sprintf("its reconciliation ID %s is not its input's %s", p.ReconciliationID, r.ReconciliationID))
	}
	return nil
}

// snapshotCashPrefix begins the reconciliation ID of targetweight's reading
// of a Momentum settled-cash snapshot stating no settled cash, followed by
// the snapshot's ID.
const snapshotCashPrefix = "snapshot-cash:"

// inSnapshotShape refuses a reconciliation result env (payload p) in the
// group of the account.snapshot in, whose own results name shapes, unless it
// stands in one of the two shapes a snapshot group holds: a snapshot-cash:
// reading of a cash snapshot stating no settled cash, never pending, with
// settlements allowed before it; or a close-snapshot: holdings check, never
// pending and with no settlement; never both in one group (ADR 0019, note
// of 2026-12-25).
func inSnapshotShape(env event.Envelope, p event.ReconciliationResultPayload, settles bool, in event.Envelope, shapes map[string]bool, logName string) error {
	if in.Type != event.AccountSnapshotEventType {
		return nil
	}
	if shapes[snapshotCashPrefix] && shapes[reconcile.CloseSnapshotPrefix] {
		return brokenGroup(logName, env.ID, "its snapshot group holds both a snapshot-cash: and a close-snapshot: result")
	}
	if settles {
		if shapes[reconcile.CloseSnapshotPrefix] {
			return brokenGroup(logName, env.ID, "it settles a pending cash difference in a close-snapshot: group, which settles none")
		}
		return nil
	}
	cash, check := snapshotCashPrefix+in.ID, reconcile.CloseSnapshotPrefix+in.ID
	if p.ReconciliationID != cash && p.ReconciliationID != check {
		return brokenGroup(logName, env.ID, fmt.Sprintf("its reconciliation ID %s is neither %s nor %s", p.ReconciliationID, cash, check))
	}
	if p.Classification == event.ReconciliationPendingCashRead {
		return brokenGroup(logName, env.ID, "a snapshot-cash: or close-snapshot: result is never pending-cash-read")
	}
	if p.ReconciliationID == check {
		return nil
	}
	if !slices.Contains(event.AccountCashSnapshotVersions(), in.SchemaVersion) {
		return brokenGroup(logName, env.ID, fmt.Sprintf("its snapshot is not a cash snapshot (account.snapshot version %d)", in.SchemaVersion))
	}
	r, err := readDecision[event.AccountCashSnapshotPayload](in, event.AccountCashSnapshotVersions(), logName)
	if err != nil {
		return err
	}
	if r.SettledCash != nil {
		return brokenGroup(logName, env.ID, "its snapshot states settled cash, which a snapshot-cash: result is never read from")
	}
	return nil
}

// repeatSettlement is a settlement a family's original settlement owes next:
// of the repeat inputID, in group, classified as the original's settlement,
// naming the original's reconciliation ID as repeat_of.
type repeatSettlement struct {
	original, group, inputID, classification, repeatOf string
}

// familyInOrder checks the result env (payload p) against the repeat
// settlements still owed, expect, and returns those owed after it: a family
// is settled as one, the original's settlement (with no repeat_of) followed
// at once, in its group, by one settlement of each repeat in pending order,
// classified the same and naming the original (risklimit settles the
// repeats with their original; ADR 0019, note of 2026-12-25).
func familyInOrder(env event.Envelope, p event.ReconciliationResultPayload, settles bool, expect []repeatSettlement, open map[string]openPending, pending []PendingCashRead, logName string) ([]repeatSettlement, error) {
	if len(expect) > 0 {
		e := expect[0]
		if !settles || env.CausationID != e.group || p.InputID != e.inputID || p.Classification != e.classification || p.RepeatOf != e.repeatOf {
			return nil, brokenGroup(logName, e.original, fmt.Sprintf("repeat %s of its family is not settled with its original", e.inputID))
		}
		return expect[1:], nil
	}
	if !settles {
		return nil, nil
	}
	o := open[p.InputID]
	if o.repeatOf != "" {
		return nil, brokenGroup(logName, env.ID, "it settles a repeat apart from its original")
	}
	if p.RepeatOf != "" {
		return nil, brokenGroup(logName, env.ID, fmt.Sprintf("it settles an original pending difference and names a repeat_of (%s)", p.RepeatOf))
	}
	var owed []repeatSettlement
	for _, pc := range pending {
		if r := open[pc.InputID]; r.repeatOf != "" && r.repeatOf == o.reconciliationID {
			owed = append(owed, repeatSettlement{original: env.ID, group: env.CausationID, inputID: pc.InputID, classification: p.Classification, repeatOf: o.reconciliationID})
		}
	}
	return owed, nil
}

// opensInFamily refuses a pending difference env (payload p) whose
// repeat_of names no open original pending difference earlier in the log
// (a pending with no repeat_of: risklimit records repeats one deep), or
// whose reconciliation ID an open pending difference already holds, which
// would make its family ambiguous (ADR 0019, note of 2026-12-25).
func opensInFamily(env event.Envelope, p event.ReconciliationResultPayload, open map[string]openPending, logName string) error {
	if p.RepeatOf != "" && !slices.ContainsFunc(slices.Collect(maps.Values(open)), func(o openPending) bool { return o.repeatOf == "" && o.reconciliationID == p.RepeatOf }) {
		return brokenGroup(logName, env.ID, fmt.Sprintf("its repeat_of %s names no open original pending difference earlier in this log", p.RepeatOf))
	}
	if slices.ContainsFunc(slices.Collect(maps.Values(open)), func(o openPending) bool { return o.reconciliationID == p.ReconciliationID }) {
		return brokenGroup(logName, env.ID, fmt.Sprintf("an open pending difference already holds reconciliation ID %s", p.ReconciliationID))
	}
	return nil
}

// openPending is what a fresh run's reading keeps of an open pending cash
// difference to check a settlement's order: the group (causing input) it
// stands in, its reconciliation ID and repeat_of, and its family original's
// reading time, known when that group's input is in the log.
type openPending struct {
	group, reconciliationID, repeatOf string
	asOf                              time.Time
	known                             bool
}

// settlementInOrder refuses a settlement env of the pending difference o
// that stands in o's own group, after its group's own result, or in a group
// whose input, read at its recorded version, is not
// read after the family original's pending reading (ADR 0019, note of 2026-12-25; ADR 0015).
func settlementInOrder(env event.Envelope, o openPending, ownSeen map[string]bool, inputs map[string]event.Envelope, logName string) error {
	if env.CausationID == o.group {
		return brokenGroup(logName, env.ID, "it stands in the group of the pending difference it settles")
	}
	if ownSeen[env.CausationID] {
		return brokenGroup(logName, env.ID, "it stands after its group's own result")
	}
	// inGroup has found the group's input in the log.
	asOf, err := inputAsOf(inputs[env.CausationID], logName)
	if err != nil {
		return err
	}
	if o.known && !asOf.After(o.asOf) {
		return brokenGroup(logName, env.ID, fmt.Sprintf("its group's input is not read after the pending reading (%s, pending %s)", asOf.Format(time.RFC3339), o.asOf.Format(time.RFC3339)))
	}
	return nil
}

// inputAsOf reads the reading time of a reconciliation group's causing input,
// an account.reconciliation or an account.snapshot, at its recorded
// version (ADR 0015), a snapshot also validated at it as the engine reads
// it; any other input type has none and refuses.
func inputAsOf(in event.Envelope, logName string) (time.Time, error) {
	switch in.Type {
	case event.ReconciliationEventType:
		if err := checkVersion(in, event.ReconciliationVersions(), logName); err != nil {
			return time.Time{}, err
		}
		var r event.ReconciliationPayload
		if err := json.Unmarshal(in.Payload, &r); err != nil {
			return time.Time{}, fmt.Errorf("engine: decode %s in %s: %w", in.ID, logName, err)
		}
		return r.AsOf, nil
	case event.AccountSnapshotEventType:
		// A Momentum settled-cash snapshot with no settled cash is
		// reconciled as a reading (targetweight's snapshot-cash: result).
		r, err := readDecision[event.AccountCashSnapshotPayload](in, event.AccountCashSnapshotVersions(), logName)
		if err != nil {
			return time.Time{}, err
		}
		return r.AsOf, nil
	}
	return time.Time{}, brokenGroup(logName, in.ID, fmt.Sprintf("a reconciliation result stands in the group of a %s input", in.Type))
}

// pendingCashSettlementMark is the part of a reconciliation result's ID that
// names it a settlement of an earlier pending cash difference: risklimit
// names it the triggering result's ID, this mark and the pending input's ID.
const pendingCashSettlementMark = ":pending-cash:"

// brokenGroup refuses a fresh run's approval past a reconciliation group in
// logName that does not validate whole, or past an input of another type
// under the latest snapshot's paired ID, naming id (the result's or the
// input's) and the check it failed. A book stated beside it does not make it
// safe (ADR 0019, note of 2026-12-25).
func brokenGroup(logName, id, failed string) error {
	return fmt.Errorf("restart: %s holds a reconciliation group that does not read whole: %s: %s; stating the starting book does not get round it: stop for a person; keep the log and the adapter's pending input unchanged (ADR 0019, note of 2026-12-25)", logName, id, failed)
}

// otherAccountResult refuses a fresh run's approval past reconciliation
// result id in logName whose account_id is not accountID, the account the
// approval names: for a log other than a Momentum one that is the caller's
// stated account, so a mistyped -account is checked before the log is taken
// as broken (ADR 0019, note of 2026-12-25).
func otherAccountResult(logName, id, resultAccount, accountID string) error {
	return fmt.Errorf("restart: %s holds reconciliation result %s: its account_id %s is not the account %s the approval names: check the -account value first; if it names this log's account, the log's group is broken and stating the starting book does not get round it: stop for a person; keep the log and the adapter's pending input unchanged (ADR 0019, note of 2026-12-25)", logName, id, resultAccount, accountID)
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

// CheckPendingCash refuses an approval that states no starting book when the
// approved log leaves a pending cash difference undecided: a fresh run starts
// with none pending, so the difference would be forgotten; the starting book
// the owner checked in IBKR supersedes it (ADR 0019, amended 2026-10-21).
// Before any cash reading, and whether or not a starting book is stated,
// the log's own approval must be identifiable and readable at its recorded
// schema (ADR 0027, ADR 0015). A starting book supersedes a pending
// difference except that a broken reconciliation group, or an input of
// another type under the latest snapshot's paired ID, refuses whether or
// not a book is stated (ADR 0019, note of 2026-12-25): the engine's start
// refuses what the operator tool's reading (ReadEndState) refuses there.
// logName names the approved log in a refusal.
func CheckPendingCash(entries []journal.Entry, approval event.OperatorRunApprovedPayload, logName string) error {
	if _, _, err := approvalIndex(entries, logName); err != nil {
		return err
	}
	pending, err := pendingCashAtEnd(entries, approval.AccountID, logName)
	if err != nil {
		return err
	}
	// Only the refusal is taken here: whether the latest snapshot's cash
	// reading is missing is the operator tool's question before approving
	// (docs/manual/restart.md).
	if _, err := latestSnapshotMissingCash(entries, logName); err != nil {
		return err
	}
	if len(pending) == 0 || approval.StartingBook != nil {
		return nil
	}
	return pendingRefusal(logName, pending)
}
