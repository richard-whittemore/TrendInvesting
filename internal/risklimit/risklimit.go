// Package risklimit is the hard-limit gate outside the strategy (ADR 0026,
// point 3): every strategy.order.planned gets risk.order.released or
// risk.order.refused, and a breach moves the account to Degraded or Halted
// through strategy.engine.state. It holds the account's engine state and its
// scope, the kill switch, the latest broker snapshot and the margin-cushion
// alarm, and decides when ADR 0019's one sale back to 98% goes (ADR 0026,
// point 4). It checks the joint margin account's limits and an IRA's. It is
// pure: everything it checks arrives as an argument.
package risklimit

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

// The gate's states (ADR 0019, amended 2026-09-24; ADR 0026, point 4), the
// engine-state names of internal/event under shorter names, so a gate state
// and a journalled engine state can never spell the same state differently.
// Leaving Degraded or Halted is never automatic.
const (
	StateNormal   = event.EngineStateNormal
	StateDegraded = event.EngineStateDegraded
	StateHalted   = event.EngineStateHalted
)

// Order is one planned order with the ID of the envelope that carried it and
// the latest recorded mark for its instrument (MarkSet false when none).
type Order struct {
	PlanID  string
	Planned event.OrderPlannedPayload
	Mark    float64
	MarkSet bool
	// MarkSource names the price Mark is (event.MarkSourceBrokerLast or
	// event.MarkSourceOfficialClose), recorded on the figures; empty for a
	// mark that does not say.
	MarkSource string
}

// Outcome is the gate's answer for one order: exactly one of Released and
// Refused, and State when the order moved the account's engine state, at
// StateSchemaVersion, to be journalled under StateID.
type Outcome struct {
	Released           *event.OrderReleasedPayload
	Refused            *event.OrderRefusedPayload
	State              *event.EngineStatePayload
	StateSchemaVersion uint32
	StateID            string
}

// Book is the account as the plan is checked against it: the broker-reported
// holdings and each holding's reference price (the raw previous close, ADR
// 0026 point 2, "Valuation basis"), the shares already in working or pending
// sells, cancel-pending ones included, that Holdings still counts, the
// orders already planned at this decision time in an earlier phase and how
// many of those are not risk-reducing, and, for an IRA, the cash its buys may
// still commit under D5, net of the buys already committed. Holdings and
// working sells use QuantityScale, which must match the account and every
// order (ADR 0026 D7-F).
//
// WorkingSells is read (PendingSells) before this decision time releases a
// sell: Check takes each sell it releases from Holdings, so counting it here
// too would net it twice. The IRA's rebalance sets it. Boost leaves it unset:
// its planner has netted PendingSells already, and the broker-holding check
// nets the gate's own count at the latest broker snapshot.
type Book struct {
	QuantityScale int64
	Holdings      map[string]int64
	Prices        map[string]float64
	WorkingSells  map[string]int64
	PriorOrders   int
	PriorCounted  int
	CashAvailable float64
	// committed is the running sum each buy is checked with, against the
	// CashAvailable the check started from (orderplan.Committed). Check sets
	// it; CashAvailable is counted down beside it only to be recorded.
	committed orderplan.Committed
	// At is when the check's trigger was journalled: the session's close, or
	// the broker snapshot that fired a sale. A margin account's sells are
	// never checked against a broker snapshot older than the configured
	// MaxSnapshotAge at that time.
	At time.Time
}

// Gate checks one account's planned orders against its limits and holds the
// account's engine state between decisions. ADR 0019's one sale back to 98%
// and the margin-cushion alarm belong to a margin account only; an IRA never
// borrows (plan.md section 5).
type Gate struct {
	quantityScale int64
	accountID     string
	ira           bool
	maxFees       float64
	roundingSlack float64
	limits        event.MarginLimits
	mode          string
	decided       map[string]bool
	state         string
	scope         []string
	// cashScope names the cash components a Degraded account's scope holds:
	// a cash-only discrepancy names no instrument, so it blocks buys and
	// freezes nothing (ADR 0019, amended 2026-09-24).
	cashScope []string
	// orderScope names the orders a Degraded account's scope holds, and
	// orderInstruments the instrument each is stated to be on, "" when a
	// record states none or two state different ones: "an affected order freezes its
	// instrument" (ADR 0019, amended 2026-09-24). ordersUnknown is set when
	// the incident may name orders no record states. An order on no known
	// instrument, and unknown orders, freeze every instrument (frozen; fail
	// closed, AGENTS.md).
	orderScope       []string
	orderInstruments map[string]string
	ordersUnknown    bool
	// incident is the engine-state record that took the account out of
	// Normal; it tags the incident's one sale back to 98%.
	incident string

	killEngaged bool
	killID      string
	// killAlerted is set once the engagement's first kill-switch refusal
	// has carried its one alert (ADR 0026, point 3, kill switch: "alert
	// once"); a new engagement clears it.
	killAlerted bool
	// lastKill is the kill switch last applied, by envelope ID, and the time
	// it states; lastKillSet whether there is one (SetKillSwitch).
	lastKill    string
	lastKillAt  time.Time
	lastKillSet bool

	broker   *event.BrokerSnapshotPayload
	brokerID string
	// firstBroker is when the run's first broker snapshot was taken.
	firstBroker time.Time
	// maxSnapshotAge is the oldest the latest broker snapshot may be at a
	// trigger or a sell's planned time; staleOpen is set while the account's
	// stale episode, whose first stale refusal or withhold raised the urgent
	// alert, is open. urgentRetry and exitRetry (the exit's instrument) are
	// set while a sale the urgent alarm or Boost's exit fired is withheld
	// from a snapshot that could not size it, urgentWithheld and
	// exitWithheld holding that withhold for its lapse.
	maxSnapshotAge   time.Duration
	staleOpen        bool
	urgentRetry      bool
	urgentInstrument string
	urgentWithheld   *event.SaleWithheldPayload
	exitRetry        string
	exitWithheld     *event.SaleWithheldPayload

	// alarmReadAt is when the record that turned the alarm urgent was read:
	// a margin reading's time, or a broker snapshot's read time (ADR 0019,
	// amended 2026-12-15).
	alarmLevel  string
	alarmID     string
	alarmReadAt time.Time
	// lastReading is the latest time an Excess Liquidity reading is stamped
	// and lastReadAt the latest time one was read, from a broker snapshot or
	// a margin reading; marginReadAt is the latest margin reading's time,
	// zero before one (ObserveMarginReading).
	lastReading    time.Time
	lastReadAt     time.Time
	lastReadingSet bool
	marginReadAt   time.Time

	// released holds every client order ID the journal released, so a
	// working broker order is recognised by it. saleTags holds the tags a
	// sale back to 98% may carry; attempts, per tag, the one record of which
	// sales were attempted, never planned again; pending the sale client IDs
	// planned and not yet checked.
	released map[string]bool
	saleTags map[string]bool
	attempts map[string]*saleAttempt
	pending  map[string]bool
	// retiredSales counts, per tag and instrument (saleKey), the attempts of
	// a sale back to 98% retired as never sent (RetireSale): each spent
	// nothing, and the next attempt has a client order ID of its own.
	retiredSales map[string]int
	// restored is the incident whose sale attempt RestoreSaleAttempt
	// restored, "" when none was.
	restored string
	// ledger holds every fact the pending rule reads: the released sells,
	// their reports and the snapshots. account is the view of the latest
	// account snapshot, the snapshot a planner sizes from, which PendingSells
	// nets for; brokerView is the latest broker snapshot's. orders holds
	// every released order, so a fill or lifecycle report is checked against
	// the order it names, and fills every execution reported, by fill ID.
	ledger              sellLedger
	account, brokerView view
	orders              map[string]*releasedOrder
	fills               map[string]event.TargetWeightFillPayload
	// book is the journal's book a reconciliation starts from, and changes
	// every fill and corporate action journalled in the run, in journal
	// order; the classifier applies those inside its window (reconcile).
	book    *reconcile.Book
	changes []reconcile.Change
	// classified is the positions of the latest-read reconciliation classified
	// against book, when its positions were read (a reading taken before it,
	// delivered later, does not replace it); nil when none has been
	// since book was set or a fill or corporate action was recorded
	// (CheckBook).
	classified map[string]int64
	// classifiedAsOf is the reading time of the reconciliation whose
	// positions classified holds: it applied only the changes dated before
	// it (CheckBook). Only a reading at or after it replaces classified.
	classifiedAsOf time.Time
	// latestReadAsOf is the reading time of the latest reconciliation whose
	// positions were classified against book. A recorded fill or corporate
	// action clears classified but not this, so a reading taken before it
	// never becomes the verdict afterwards; zero once book is set.
	latestReadAsOf time.Time
	// reported is the residual of each instrument a journalled result found
	// unexplained against book, so the same difference is not reported
	// twice (CheckBook); nil once book is set.
	reported map[string]int64
	// reportedAsOf is the reading time of the latest reconciliation that
	// reported, resolved or omitted each instrument (a compared reading that
	// no longer names it forgets its residual), kept after a resolution or
	// omission clears the residual from reported: only a reading at or after
	// it changes what is recorded (report).
	reportedAsOf map[string]time.Time
	// haltedOn is every reason a journalled Halt result gave for being
	// unverifiable, so a snapshot that finds only those reasons again is not
	// halted a second time while the account stays Halted (CheckBook). A
	// change is a fact of the journal, so it outlives each book.
	haltedOn map[string]bool
	// corporateActions is every corporate action recorded as a change, by
	// envelope ID, so a redelivery is recognised and never counted twice.
	corporateActions map[string]event.CorporateActionPayload
	// cashMovements is every deposit and withdrawal the Flex reader
	// journalled, recorded as a change, by envelope ID, so one is never
	// counted twice.
	cashMovements map[string]event.CashMovementPayload
	// costs is every cost the Flex reader journalled, by its ledger ID
	// without a restatement's suffix: its latest record, the number of
	// that record's restatement, and where its change is in changes, which
	// a restatement updates in place (ObserveCost).
	costs map[string]recordedCost
	// flex is the Flex reader's latest status the journal holds, nil before
	// any: without it no cash difference is pending (ADR 0019, amended
	// 2026-10-21).
	flex *event.FlexStatusPayload
	// pendingCash is every cash difference reported as a pending cash read
	// and not yet decided, in the order reported.
	pendingCash []pendingCash
}

// saleAttempt is one tag's record of its sale back to 98%, attempted once
// and never retried automatically (ADR 0019, amended 2026-10-15). earlier is
// whether the owner's approval of a fresh run records the incident's sale as
// attempted in an earlier run (RestoreSaleAttempt), which spends it for
// every instrument; instruments holds those whose sale this run planned or
// withheld for a person (Sale). retired is how many of the incident's
// sales the approval records as retired as never sent in earlier runs, each
// under a client order ID of its own, so this run's next attempt follows
// them (orderplan.SaleAttemptClientOrderID).
type saleAttempt struct {
	earlier     bool
	retired     int
	instruments map[string]bool
}

// NewGate returns a Normal gate for the joint margin account accountID under
// limits and mode. Its limits set the margin-cushion alarm's thresholds (ADR
// 0026, point 6), and maxSnapshotAge, the configured execution
// MaxSnapshotAge, is the oldest the latest broker snapshot may be at a
// trigger for the sale back to 98%, or at a sell's planned time for the
// broker-holding check, to be read (ADR 0019).
func NewGate(accountID string, limits event.MarginLimits, mode string, maxSnapshotAge time.Duration) (*Gate, error) {
	if !limits.HasCushion() {
		return nil, errors.New("risklimit: a margin account's limits set the excess liquidity thresholds")
	}
	return newGate(accountID, limits, mode, maxSnapshotAge)
}

// NewIRAGate returns a Normal gate for an IRA: its exposure limit is at most
// 1, since an IRA never uses margin, its limits set no margin cushion, and
// every buy's worst-case cost, its quantity at its limit plus maxFees and
// D7-F's rounding slack, must fit the cash available (ADR 0026, point 3 and
// "Per-execution rounding reserve"). maxSnapshotAge bounds the
// broker snapshot its broker-holding check reads, as for the margin account.
func NewIRAGate(accountID string, limits event.MarginLimits, mode string, maxFees float64, maxSnapshotAge time.Duration) (*Gate, error) {
	if limits.MaxExposure > 1 {
		return nil, fmt.Errorf("risklimit: an IRA's max exposure %v exceeds 1: it never uses margin", limits.MaxExposure)
	}
	if limits.HasCushion() {
		return nil, errors.New("risklimit: an IRA's limits set no excess liquidity thresholds: it has no margin cushion")
	}
	if !(maxFees >= 0) || math.IsInf(maxFees, 0) {
		return nil, errors.New("risklimit: the fee allowance must be finite and not negative")
	}
	g, err := newGate(accountID, limits, mode, maxSnapshotAge)
	if err != nil {
		return nil, err
	}
	g.ira, g.maxFees = true, maxFees
	g.roundingSlack = event.DefaultRoundingSlack
	return g, nil
}

// SetRoundingSlackPerOrder configures D7-F's independent cash check from the
// execution rule (ADR 0026, "Per-execution rounding reserve"). Configure it
// before checking orders; whole-share orders do not consume this allowance.
func (g *Gate) SetRoundingSlackPerOrder(slack float64) error {
	if !g.ira || !event.ValidRoundingSlack(slack) {
		return errors.New("risklimit: IRA rounding slack must be in [0.01, 1.00] dollars")
	}
	g.roundingSlack = slack
	return nil
}

func newGate(accountID string, limits event.MarginLimits, mode string, maxSnapshotAge time.Duration) (*Gate, error) {
	if accountID == "" {
		return nil, errors.New("risklimit: account id is required")
	}
	if maxSnapshotAge <= 0 {
		return nil, errors.New("risklimit: the maximum broker snapshot age must be positive: no permissive default")
	}
	if err := limits.Validate(); err != nil {
		return nil, fmt.Errorf("risklimit: %w", err)
	}
	if !event.ValidTradingMode(mode) {
		return nil, fmt.Errorf("risklimit: mode %q is not dry-run, paper or live", mode)
	}
	return &Gate{
		accountID: accountID, limits: limits, mode: mode, decided: make(map[string]bool),
		state: StateNormal, alarmLevel: event.MarginAlarmClear, maxSnapshotAge: maxSnapshotAge,
		released: make(map[string]bool), saleTags: make(map[string]bool),
		attempts: make(map[string]*saleAttempt), pending: make(map[string]bool), retiredSales: make(map[string]int),
		ledger: newSellLedger(), orders: make(map[string]*releasedOrder),
		fills:            make(map[string]event.TargetWeightFillPayload),
		corporateActions: make(map[string]event.CorporateActionPayload),
		cashMovements:    make(map[string]event.CashMovementPayload),
		costs:            make(map[string]recordedCost),
	}, nil
}

// SetQuantityScale declares the account's quantity units before any holdings or
// orders arrive (ADR 0026 D7-F). Only an IRA may use four-place ticks; the
// scale cannot change once capital state exists.
func (g *Gate) SetQuantityScale(scale int64) error {
	if scale != 0 && scale != event.FractionalQuantityScale {
		return fmt.Errorf("risklimit: unsupported quantity scale %d", scale)
	}
	if scale != 0 && !g.ira {
		return errors.New("risklimit: fractional quantities require an IRA")
	}
	if g.book != nil || g.broker != nil || len(g.orders) != 0 || g.ledger.snapshots != 0 || len(g.changes) != 0 {
		return errors.New("risklimit: quantity scale is fixed before capital state arrives")
	}
	g.quantityScale = scale
	return nil
}

func (g *Gate) checkQuantityScale(scale int64) error {
	if scale != g.quantityScale {
		return fmt.Errorf("risklimit: quantity scale %d differs from account scale %d", scale, g.quantityScale)
	}
	return nil
}

// StageIRADecision isolates the writes of RecordDecision, Check and synthetic
// cancellations of the orders just released (ADR 0026, points 2 and 3).
// Earlier orders, sells and snapshots are read-only during that decision.
// Discard one gate before applying any other input (ADR 0017).
func (g *Gate) StageIRADecision() *Gate {
	next := *g
	next.decided = maps.Clone(g.decided)
	next.released = maps.Clone(g.released)
	next.orders = maps.Clone(g.orders)
	next.saleTags = maps.Clone(g.saleTags)         // entering a new incident
	next.pendingCash = slices.Clone(g.pendingCash) // first refusal sets alerted
	next.ledger.sells = maps.Clone(g.ledger.sells)
	next.ledger.byInstrument = maps.Clone(g.ledger.byInstrument)
	for id, sells := range next.ledger.byInstrument {
		// A release appends to this index, even for a name sold before.
		next.ledger.byInstrument[id] = slices.Clip(sells)
	}
	return &next
}

// RecordDecision records the ID of a journalled strategy.targets.decided
// envelope, which an order's tag must name to be released.
func (g *Gate) RecordDecision(id string) { g.decided[id] = true }

// State returns the gate's engine state.
func (g *Gate) State() string { return g.state }

// Incident returns the ID of the engine-state record that took the account
// out of Normal, or "" while Normal.
func (g *Gate) Incident() string { return g.incident }

// RestoreSaleAttempt records, before any order is checked, whether an
// earlier run attempted incidentID's one sale back to 98%: ADR 0019 (amended
// 2026-10-15) allows one attempt per incident, never retried automatically,
// and a fresh run learns of an earlier attempt only from the owner's
// approval, since it does not replay the earlier run's log. retired is how
// many of the incident's sales earlier runs retired as never sent, each
// under a client order ID of its own, so the next attempt has the next one
// and never a retired order's (ADR 0026, point 2, "Order identity"). It
// writes the incident's one attempt record, the record Sale consults and
// adds to, so an incident is restored once, and never after this run
// attempted its sale.
func (g *Gate) RestoreSaleAttempt(incidentID string, attempted bool, retired int) error {
	return g.RestoreRecovery(Recovery{SaleAttempt: &RestoredSaleAttempt{IncidentID: incidentID, Attempted: attempted, Retired: retired}})
}

// RestoredSaleAttempt is the incident's sale attempt as this run now holds
// it for instrumentID: the one RestoreSaleAttempt restored, or, with none
// restored, that of the incident in force that tags instrumentID's sale
// (Halted, or Degraded on it), whether this run attempted it or not. It
// gives the incident, whether its sale was attempted, by an earlier run or
// by this one and not since retired, and how many of its attempts earlier
// runs retired, so a decision records it and a run restarted from the
// decision restores it as this run holds it, never attempting again under a
// live attempt's client order ID; this run's own retirements the decision
// records with the retired orders (ADR 0019, amended 2026-10-15: one
// attempt; ADR 0026, point 2, "Order identity", and point 5: recovered,
// never recomputed). ok is false when there is neither.
func (g *Gate) RestoredSaleAttempt(instrumentID string) (incidentID string, attempted bool, retired int, ok bool) {
	incident := g.restored
	if incident == "" && (g.state == StateHalted || g.state == StateDegraded && g.frozen(instrumentID)) {
		incident = g.incident
	}
	if incident == "" {
		return "", false, 0, false
	}
	if a := g.attempts[incident]; a != nil {
		retired = a.retired
	}
	return incident, g.saleAttemptedFor(incident, instrumentID), retired, true
}

// RestoredIncident is the incident whose sale attempt RestoreSaleAttempt
// restored, "" when none was.
func (g *Gate) RestoredIncident() string { return g.restored }

// RestoreRetiredSale records, from a recovered decision, that the attempt
// numbered attempt (the first is 1) of the sale back to 98% for tag and
// instrumentID was retired as never sent, so the next attempt has a client
// order ID of its own and never a retired order's (ADR 0026, point 2,
// "Order identity", and point 5: recovered, never recomputed).
func (g *Gate) RestoreRetiredSale(tag, instrumentID string, attempt int) error {
	return g.RestoreRecovery(Recovery{RetiredSales: []RetiredSaleAttempt{{Tag: tag, InstrumentID: instrumentID, Attempt: attempt}}})
}

// restoredRetired is how many of tag's sales the owner's approval records
// as retired in earlier runs (RestoreSaleAttempt).
func (g *Gate) restoredRetired(tag string) int {
	if a := g.attempts[tag]; a != nil {
		return a.retired
	}
	return 0
}

// RestoreState applies one strategy.engine.state record an earlier run of
// this account journalled under envelope ID id, at schemaVersion, before any
// order is checked: "a crash or restart while Degraded or Halted resumes in
// that same state and scope, read back from the run's durable record" (ADR
// 0019, amended 2026-09-24, "The state survives a restart"; ADR 0026, point
// 5). Leaving either state is never automatic, so a record never loosens the
// gate: a Halted gate refuses a Degraded record, and a Degraded record widens
// the scope, instruments, orders and cash components, to the union; an order
// freezes its instrument, or every one when none is stated (frozen). The
// first record out of Normal is the incident, whose one sale back to 98% it
// tags: moving from Degraded to Halted does not start another (ADR 0019,
// amendment of 2026-10-17).
func (g *Gate) RestoreState(id string, p event.EngineStatePayload, schemaVersion uint32) error {
	if err := p.ValidateSchema(schemaVersion); err != nil {
		return fmt.Errorf("risklimit: recorded %w", err)
	}
	if id == "" {
		return errors.New("risklimit: a recorded engine state needs its envelope ID")
	}
	if err := g.tighten(id, p.State, p.ScopeInstrumentIDs, p.ScopeOrderIDs, p.ScopeCashComponents); err != nil {
		return err
	}
	g.placeOrders(p.ScopeOrderIDs, p.ScopeOrderInstruments, p.OrdersUnknown)
	return nil
}

// RestoreIncidentState applies, before any order is checked, the state and
// scope of the incident in force that the owner's approval of a fresh run
// carries: a fresh run does not replay the previous run's log, and "a crash
// or restart while Degraded or Halted resumes in that same state and scope"
// (ADR 0019, amended 2026-09-24, "The state survives a restart"). As with a
// recorded state, it never loosens the gate. State is event.EngineStateDegraded
// with the instruments, orders and cash components it freezes, at least one
// of them, or event.EngineStateHalted with none; an order freezes every
// instrument until its own is stated (RestoreIncident; frozen). incidentID, the incident's
// first engine-state record, tags its one sale back to 98%, as RestoreState's
// first record out of Normal does.
func (g *Gate) RestoreIncidentState(incidentID, state string, instrumentIDs, cashComponents, orderIDs []string) error {
	scoped := len(instrumentIDs)+len(cashComponents)+len(orderIDs) > 0
	switch {
	case state == event.EngineStateHalted && scoped:
		return errors.New("risklimit: an approved Halted incident covers the whole account and names no scope")
	case state == event.EngineStateDegraded && !scoped:
		return errors.New("risklimit: an approved Degraded incident names its scope instruments, orders or cash components")
	case state != event.EngineStateHalted && state != event.EngineStateDegraded:
		return fmt.Errorf("risklimit: an approved incident's state %q is not degraded or halted", state)
	}
	return g.tighten(incidentID, state, instrumentIDs, orderIDs, cashComponents)
}

// RestoreIncident applies in, the incident in force the owner's approval
// carries, as RestoreIncidentState does, with the instrument of each order it
// states and whether its orders are unknown (frozen).
func (g *Gate) RestoreIncident(in event.IncidentInForce) error {
	if err := g.RestoreIncidentState(in.IncidentID, in.State, in.ScopeInstrumentIDs, in.ScopeCashComponents, in.ScopeOrderIDs); err != nil {
		return err
	}
	g.placeOrders(in.ScopeOrderIDs, in.ScopeOrderInstruments, in.OrdersUnknown)
	return nil
}

// placeOrders records the instrument a restored Degraded scope states for
// each of its orders ids, and that its orders are unknown. It never loosens:
// unknown stays unknown, and an order a record names without an instrument,
// or that two records place on different ones, is on none the gate knows,
// whatever another record or an order restored from an earlier run says,
// until the owner clears the incident (ADR 0019, amended 2026-09-24, "The
// state survives a restart"; fail closed, AGENTS.md).
func (g *Gate) placeOrders(ids []string, named []event.OrderInstrument, unknown bool) {
	if g.state != StateDegraded {
		return
	}
	g.ordersUnknown = g.ordersUnknown || unknown
	if g.orderInstruments == nil {
		g.orderInstruments = map[string]string{}
	}
	for _, id := range ids {
		instrument := ""
		if i := slices.IndexFunc(named, func(o event.OrderInstrument) bool { return o.OrderID == id }); i >= 0 {
			instrument = named[i].InstrumentID
		}
		if known, ok := g.orderInstruments[id]; ok && known != instrument {
			instrument = ""
		}
		g.orderInstruments[id] = instrument
	}
}

// orderInstrument is the instrument the restored records place the scope's
// order id on, "" when they do not place it (placeOrders).
func (g *Gate) orderInstrument(id string) string { return g.orderInstruments[id] }

// clearScope empties the scope: Halted covers the whole account and names
// none.
func (g *Gate) clearScope() {
	g.scope, g.orderScope, g.cashScope = nil, nil, nil
	g.orderInstruments, g.ordersUnknown = nil, false
}

// degradedState is the Degraded record of the gate's whole scope, with each
// order's instrument where it is known.
func (g *Gate) degradedState(reason, detail string) *event.EngineStatePayload {
	p := &event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: reason, Detail: detail,
		ScopeInstrumentIDs: slices.Clone(g.scope), ScopeOrderIDs: slices.Clone(g.orderScope), ScopeCashComponents: slices.Clone(g.cashScope),
		OrdersUnknown: g.ordersUnknown,
	}
	for _, id := range g.orderScope {
		if instrument := g.orderInstrument(id); instrument != "" {
			p.ScopeOrderInstruments = append(p.ScopeOrderInstruments, event.OrderInstrument{OrderID: id, InstrumentID: instrument})
		}
	}
	return p
}

// tighten moves the gate to state, a validated Degraded or Halted, without
// ever loosening it: Halted overrides everything, a Degraded state cannot
// follow Halted, and a Degraded scope widens to the union of instruments, of
// orders and of cash components. The first move out of Normal is the incident,
// incidentID, whose one sale back to 98% it tags: moving from Degraded to
// Halted does not start another (ADR 0019, amendment of 2026-10-17).
func (g *Gate) tighten(incidentID, state string, instrumentIDs, orderIDs, cash []string) error {
	if state != event.EngineStateHalted && g.state == StateHalted {
		return errors.New("risklimit: a Degraded state cannot follow Halted: leaving Halted is never automatic")
	}
	if g.state == StateNormal {
		g.incident = incidentID
		g.saleTags[incidentID] = true
	}
	if state == event.EngineStateHalted {
		g.state = StateHalted
		g.clearScope()
		return nil
	}
	g.state, g.scope, g.orderScope, g.cashScope = StateDegraded, union(g.scope, instrumentIDs), union(g.orderScope, orderIDs), union(g.cashScope, cash)
	return nil
}

// frozen reports whether a Degraded scope freezes instrumentID: the scope
// names it or an order on it ("an affected order freezes its instrument",
// ADR 0019, amended 2026-09-24), or every instrument is frozen
// (everyInstrumentFrozen).
func (g *Gate) frozen(instrumentID string) bool {
	return slices.Contains(g.scope, instrumentID) || g.everyInstrumentFrozen() ||
		slices.ContainsFunc(g.orderScope, func(id string) bool { return g.orderInstrument(id) == instrumentID })
}

// everyInstrumentFrozen reports whether a Degraded scope names an order whose
// instrument the gate does not know, or may name orders no record states:
// every instrument is frozen rather than that order's left free (fail
// closed, AGENTS.md).
func (g *Gate) everyInstrumentFrozen() bool {
	return g.ordersUnknown || slices.ContainsFunc(g.orderScope, func(id string) bool { return g.orderInstrument(id) == "" })
}

// orderFreeze states what the scope's orders freeze, as a refusal's detail
// says it. A scope with no order, or with one on no known instrument, keeps
// the words earlier builds recorded, so their journals replay unchanged.
func (g *Gate) orderFreeze() string {
	switch {
	case g.ordersUnknown:
		return "every instrument while the incident's orders are unknown"
	case len(g.orderScope) > 0 && !g.everyInstrumentFrozen():
		return "and so is each named order's instrument"
	}
	return "every instrument while the scope names an order"
}

// union is the sorted union of two ID lists.
func union(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

// Check decides every order of one decision time's plan, or of one phase of
// it, in plan order, against book. A negative working sell in the book or
// an order that fails payload validation or belongs to another account is
// a caller error with no outcome and no state change. An untagged order is
// a refusal, not an error, and halts.
//
// The checks, in order (ADR 0026, points 3 and 4):
//   - a sale back to 98% that this gate issued (Sale) goes in every state
//     and through the kill switch, once, if it is still within the broker's
//     holding net of every working sell; one it never issued halts;
//   - Halted refuses every other order;
//   - a tag naming no recorded decision refuses and halts;
//   - the kill switch refuses every other order and changes no state;
//   - Degraded refuses every buy and every order on an instrument its scope
//     names, and a sell elsewhere with no broker snapshot to size it from
//     (ADR 0019, amended 2026-09-24: sells are "sized from" the broker
//     quantity);
//   - a sell checked against a readable latest broker snapshot older at
//     book.At than MaxSnapshotAge, or taken after it, is refused
//     (stale-broker-snapshot) and changes no state; the first stale
//     refusal or withhold of the account's stale episode raises its one
//     urgent alert, and a check, a broker snapshot journalled or a sale
//     decided whose latest snapshot is fresh ends the episode (staleFor,
//     openStale);
//   - a sell beyond the latest broker snapshot's holding net of every
//     working or pending sell is a breach, refused and not resized: the
//     planner, not the gate, chooses quantities (ADR 0019, amendment of
//     2026-10-17), and so is a sell beyond the book's
//     holding net of its working and pending sells;
//   - the order count (buys only, when the decision time's orders that are
//     not risk-reducing are over it); then, unless the order is
//     risk-reducing, the mark, the price band and the order size; then for
//     an exposure-increasing order a holding with no reference price, the
//     exposure limit, and for an IRA's buy the cash available.
//
// A breach refuses the order and degrades the account, naming the
// instrument, except an IRA buy whose only breach is its missing mark
// (ADR 0026, amendment of 2026-10-29).
//
// A risk-reducing order (ADR 0026, point 4) is "a sell that moves the
// account's exposure toward 98% or lower, sized within the broker-reported
// holding": a sell within the latest broker snapshot's holding net of every
// working or pending sell, or, with no readable broker snapshot, a sell no
// larger than the account snapshot's holding the planner sized it from,
// which reports no working orders. It is exempt from the order count, the
// order size and the price band (point 3), and so from the mark, the band's
// only input; one late mark cannot refuse Boost's exit. It is not counted
// toward the count (ADR 0026, amendment of 2026-10-17: risk-reducing orders
// are not counted toward N).
//
// Exposure is account-wide: the sum of every holding x its reference price
// (the order's own at its reference price) over net liquidation, before and
// after the order (ADR 0026, point 3). Only an order that increases it is
// checked against MaxExposure, so a sale is never refused by that check even
// when the account stays above it. A released order moves the book the next
// order is checked against: its shares, valued at its reference price, and an
// IRA buy's worst-case cost out of the cash available. A released sell lowers
// the holding once; it is not also added to the working sells, which would
// count it twice against what the next sell may take.
func (g *Gate) Check(book Book, plan []Order) ([]Outcome, error) {
	if err := g.checkQuantityScale(book.QuantityScale); err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(book.WorkingSells)) {
		if book.WorkingSells[id] < 0 {
			return nil, fmt.Errorf("risklimit: working sells of %s must not be negative", id)
		}
	}
	for i, o := range plan {
		if err := g.checkQuantityScale(o.Planned.QuantityScale); err != nil {
			return nil, err
		}
		probe := o.Planned
		if probe.Tag == "" {
			probe.Tag = "untagged"
		}
		if err := probe.Validate(); err != nil {
			return nil, fmt.Errorf("risklimit: order %d: %w", i+1, err)
		}
		if o.Planned.AccountID != g.accountID {
			return nil, fmt.Errorf("risklimit: order %d belongs to account %q, not %q", i+1, o.Planned.AccountID, g.accountID)
		}
		if o.PlanID == "" {
			return nil, fmt.Errorf("risklimit: order %d has no plan ID", i+1)
		}
		if o.MarkSet && (!(o.Mark > 0) || math.IsInf(o.Mark, 0)) {
			return nil, fmt.Errorf("risklimit: order %d: a recorded mark must be finite and positive", i+1)
		}
	}
	if err := quantityBounds(book, plan); err != nil {
		return nil, err
	}
	if book.At.IsZero() {
		return nil, errors.New("risklimit: a check needs its orders' planned time, to bound the broker snapshot's age")
	}
	// A check whose latest snapshot is fresh at its trigger ends the stale
	// episode (ADR 0019, amendment of 2026-10-17, reading 10).
	g.freshCheck(book.At)
	running := &book
	running.committed = orderplan.NewCommitted(book.CashAvailable)
	running.Holdings = maps.Clone(book.Holdings)
	running.Prices = maps.Clone(book.Prices)
	running.WorkingSells = maps.Clone(book.WorkingSells)
	if running.Holdings == nil {
		running.Holdings = map[string]int64{}
	}
	if running.Prices == nil {
		running.Prices = map[string]float64{}
	}
	if running.WorkingSells == nil {
		running.WorkingSells = map[string]int64{}
	}
	planSize := book.PriorOrders + len(plan)
	counted := book.PriorCounted
	for _, o := range plan {
		if !g.riskReducing(o.Planned) {
			counted++
		}
	}
	outcomes := make([]Outcome, 0, len(plan))
	for _, o := range plan {
		out := g.check(o, planSize, counted, running)
		if out.Released != nil {
			p := o.Planned
			running.Prices[p.InstrumentID] = p.ReferencePrice
			if p.Side == event.OrderSideSell {
				// The lower holding is what the next sell may take from,
				// net of the book's working sells: the released sell is
				// counted once, not again as a working sell (ADR 0026,
				// point 2.5).
				running.Holdings[p.InstrumentID] -= p.Quantity
			} else {
				running.Holdings[p.InstrumentID] += p.Quantity
				running.CashAvailable -= out.Released.Figures.BuyCost
				running.committed.Add(out.Released.Figures.BuyCost)
			}
		}
		outcomes = append(outcomes, out)
	}
	return outcomes, nil
}

// quantityBounds refuses a plan before any release if any subset of its buys
// or sells could overflow a position (ADR 0026 D7-F; fail closed). A refusal
// can prevent an earlier trade from offsetting a later one, so the upper and
// lower bounds deliberately do not net the two sides.
func quantityBounds(book Book, plan []Order) error {
	upper, lower := maps.Clone(book.Holdings), maps.Clone(book.Holdings)
	if upper == nil {
		upper = map[string]int64{}
	}
	if lower == nil {
		lower = map[string]int64{}
	}
	for _, o := range plan {
		p := o.Planned
		if p.Side == event.OrderSideBuy {
			if upper[p.InstrumentID] > math.MaxInt64-p.Quantity {
				return fmt.Errorf("risklimit: projected quantity of %s exceeds the fixed-point integer range", p.InstrumentID)
			}
			upper[p.InstrumentID] += p.Quantity
		} else {
			if lower[p.InstrumentID] < math.MinInt64+p.Quantity {
				return fmt.Errorf("risklimit: projected quantity of %s is below the fixed-point integer range", p.InstrumentID)
			}
			lower[p.InstrumentID] -= p.Quantity
		}
	}
	return nil
}

// check decides one order of a plan of planSize orders at its decision time,
// counted of which are not risk-reducing, against book.
func (g *Gate) check(o Order, planSize, counted int, book *Book) Outcome {
	p := o.Planned
	buyCost := 0.0
	var costErr error
	if g.ira && p.Side == event.OrderSideBuy {
		cost, err := event.BuyReservation(p.Quantity, p.QuantityScale, p.LimitPrice, g.maxFees, g.roundingSlack)
		costErr = err
		if costErr == nil {
			buyCost, _ = cost.Float64()
		}
	}
	// ADR 0026's cash check cannot certify an unrepresentable debit. Keep
	// only finite input evidence until the engine-state refusals are checked.
	f := event.RiskFigures{NetLiquidation: p.NetLiquidation, ReferencePrice: p.ReferencePrice, OrdersInDecision: planSize}
	unvalued := ""
	if costErr == nil {
		f, unvalued = g.figures(o, planSize, book, buyCost)
	}
	if p.Sale != (event.SaleFigures{}) {
		return g.checkSale(o, f)
	}
	switch {
	case g.state == StateHalted:
		return Outcome{Refused: g.refusal(o, f, event.RefusedEngineHalted, "the account is Halted: no order is released until the owner clears it")}
	case !g.decided[p.Tag]:
		out := Outcome{Refused: g.refusal(o, f, event.RefusedUndecidedOrder, fmt.Sprintf("tag %q names no journalled strategy.targets.decided in this run", p.Tag))}
		g.halt(&out, fmt.Sprintf("order %s refused: %s; a defect in the order path, so its scope cannot be bounded", p.ClientOrderID, event.RefusedUndecidedOrder), p.ClientOrderID)
		return out
	case g.killEngaged:
		out := Outcome{Refused: g.refusal(o, f, event.RefusedKillSwitch, fmt.Sprintf("the kill switch is engaged (%s): every order is refused except the margin account's one sale back to 98%%", g.killID))}
		out.Refused.Alert, g.killAlerted = !g.killAlerted, true
		return out
	case g.state == StateDegraded && (p.Side == event.OrderSideBuy || g.frozen(p.InstrumentID)):
		// ADR 0019, amended 2026-09-24: "Nothing that opens or adds to a
		// position is allowed while not Normal", and named instruments, and
		// the instruments of named orders (frozen), are frozen;
		// risk-reducing sells continue elsewhere (ADR 0026, point 4).
		return Outcome{Refused: g.refusal(o, f, event.RefusedEngineDegraded, fmt.Sprintf("the account is Degraded (scope %v, orders %v): only risk-reducing sells go, and the scope's instruments are frozen, %s", g.scope, g.orderScope, g.orderFreeze()))}
	case g.state == StateDegraded && !f.BrokerSet:
		return Outcome{Refused: g.refusal(o, f, event.RefusedBrokerHolding, "the account is Degraded and no readable broker snapshot holds the quantity to size this sell from")}
	case p.Side == event.OrderSideBuy:
		// ADR 0019, amended 2026-10-21: a pending cash decrease may be a
		// withdrawal, so no buy is sized on cash that may not be there;
		// every refusal is journalled, and the first on the difference pages.
		if pc := g.withheldOnCash(); pc != nil {
			out := Outcome{Refused: g.refusal(o, f, event.RefusedPendingCashDecrease, fmt.Sprintf("reconciliation %s found a cash decrease of %s %s pending a reading of IBKR's statement: every buy is withheld until the Flex reader's records explain it or it is decided; sells and exits go", pc.inputID, event.FormatCents(-pc.cash.Residual), pc.result.Currency))}
			out.Refused.Alert, pc.alerted = !pc.alerted, true
			return out
		}
	}
	if costErr != nil {
		detail := "cannot establish a finite worst-case cash debit: " + costErr.Error()
		out := Outcome{Refused: g.refusal(o, f, event.RefusedInsufficientCash, detail)}
		g.degrade(&out, p.InstrumentID, detail, p.ClientOrderID)
		return out
	}
	// After the engine-state and kill-switch refusals, so a stale snapshot
	// never stops Boost's exit from firing the sale back to 98%.
	if detail := g.staleFor(p, book.At); detail != "" {
		out := Outcome{Refused: g.refusal(o, f, event.RefusedStaleBrokerSnapshot, detail)}
		out.Refused.Alert = g.openStale()
		return out
	}
	if reason, detail := g.breach(o, f, counted, book, unvalued); reason != "" {
		out := Outcome{Refused: g.refusal(o, f, reason, detail)}
		// ADR 0026, amendment of 2026-10-29: an IRA buy with no mark
		// withholds only that pick; every other breach still degrades.
		// Check the remaining limits without a mark deviation, preserving
		// the missing-mark refusal and its original figures as evidence.
		withheldPick := g.ira && p.Side == event.OrderSideBuy && reason == event.RefusedMissingMark
		if withheldPick {
			probe, figures := o, f
			probe.MarkSet, probe.Mark = true, p.ReferencePrice
			figures.MarkDeviation = 0
			reason, detail = g.breach(probe, figures, counted, book, unvalued)
		}
		if reason != "" {
			g.degrade(&out, p.InstrumentID, fmt.Sprintf("order %s refused: %s: %s", p.ClientOrderID, reason, detail), p.ClientOrderID)
		}
		return out
	}
	return g.release(o, f)
}

// staleFor returns why sell p cannot be checked against the latest broker
// snapshot at at, the time its strategy.order.planned is journalled, or ""
// when it can, is no sell, or no readable broker snapshot is recorded: the
// snapshot is older than MaxSnapshotAge, or was taken after at, which is
// stale too, never fresh (ADR 0019: "a stale matching snapshot is not
// success"). The snapshot gates only the broker-holding check: its net
// liquidation and mark are read by the sale's keep alone. The refusal
// changes no engine state.
func (g *Gate) staleFor(p event.OrderPlannedPayload, at time.Time) string {
	s := g.broker
	if p.Side != event.OrderSideSell || s == nil ||
		!s.Readable(event.BrokerComponentPositions) || !s.Readable(event.BrokerComponentOpenOrders) {
		// No snapshot, or one that cannot be read, is the existing case: the
		// sell is sized as it would be without one.
		return ""
	}
	return orderplan.StaleDetail(g.brokerID, s.AsOf, at, g.maxSnapshotAge)
}

// release releases o with figures f.
func (g *Gate) release(o Order, f event.RiskFigures) Outcome {
	p := o.Planned
	g.released[p.ClientOrderID] = true
	g.orders[p.ClientOrderID] = &releasedOrder{planned: p}
	if p.Side == event.OrderSideSell {
		g.ledger.release(p.ClientOrderID, p.InstrumentID, p.Quantity)
	}
	return Outcome{Released: &event.OrderReleasedPayload{
		AccountID: g.accountID, PlanID: o.PlanID, Tag: p.Tag, ClientOrderID: p.ClientOrderID,
		InstrumentID: p.InstrumentID, Side: p.Side, Quantity: p.Quantity, QuantityScale: p.QuantityScale, LimitPrice: p.LimitPrice,
		Mode: g.mode, Send: g.mode != event.TradingModeDryRun, Figures: f,
	}}
}

// halt moves the account to Halted, which names no scope, recording the
// state change on out under an ID derived from the causing order.
func (g *Gate) halt(out *Outcome, detail, cause string) {
	g.enter(out, StateHalted, &event.EngineStatePayload{
		State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: detail,
	}, event.EngineStateScopedVersion, cause)
	g.clearScope()
}

// degrade adds instrumentID to a Degraded account's scope, recording the
// state change on out with the whole scope, orders and cash components
// included.
// instrumentID is never already named: a Degraded account refuses every
// order on a named instrument before any limit is checked, and a duplicate
// would fail the state payload's validation.
func (g *Gate) degrade(out *Outcome, instrumentID, detail, cause string) {
	scope := append(slices.Clone(g.scope), instrumentID)
	slices.Sort(scope)
	g.scope = scope
	state := g.degradedState(event.EngineStateReasonRiskLimitBreached, detail)
	g.enter(out, StateDegraded, state, state.RecordVersion(), cause)
}

// enter records a state change on out.
func (g *Gate) enter(out *Outcome, state string, payload *event.EngineStatePayload, version uint32, cause string) {
	out.State, out.StateSchemaVersion, out.StateID = payload, version, g.move(state, cause)
}

// move puts the account in state and returns the ID of the engine-state
// record that says so, derived from its cause. The first change out of
// Normal is the incident: its ID tags the incident's one sale back to 98%
// (ADR 0026, point 2, "Order identity").
func (g *Gate) move(state, cause string) string {
	id := "engine-state:" + g.accountID + ":" + cause
	if g.state == StateNormal {
		g.incident = id
		g.saleTags[id] = true
	}
	g.state = state
	return id
}

// breach returns the first limit o breaches and its detail, or "" when none.
// counted is the decision time's orders that are not risk-reducing.
func (g *Gate) breach(o Order, f event.RiskFigures, counted int, book *Book, unvalued string) (reason, detail string) {
	p := o.Planned
	increases := f.ExposureAfter > f.ExposureBefore
	brokerHeld := subtractPending(f.BrokerHolding, f.WorkingSells)
	available := subtractPending(book.Holdings[p.InstrumentID], book.WorkingSells[p.InstrumentID])
	switch {
	case p.Side == event.OrderSideSell && f.BrokerSet && p.Quantity > brokerHeld:
		return event.RefusedBrokerHolding, fmt.Sprintf("sell of %s exceeds the broker's holding %s net of %s working sells (snapshot %s)", event.FormatQuantity(p.Quantity, p.QuantityScale), event.FormatQuantity(f.BrokerHolding, p.QuantityScale), event.FormatQuantity(f.WorkingSells, p.QuantityScale), g.brokerID)
	case p.Side == event.OrderSideSell && p.Quantity > available:
		return event.RefusedSellExceedsHolding, fmt.Sprintf("sell of %s %s exceeds the %s held net of working and pending sells", event.FormatQuantity(p.Quantity, p.QuantityScale), p.InstrumentID, event.FormatQuantity(available, p.QuantityScale))
	case counted > g.limits.MaxOrdersPerDecision && p.Side == event.OrderSideBuy:
		return event.RefusedOrderCount, fmt.Sprintf("%d orders that are not risk-reducing planned at one decision time; the limit is %d, so the plan's buys are refused", counted, g.limits.MaxOrdersPerDecision)
	case g.riskReducing(p):
		// Exempt from the mark, band and size (ADR 0026, point 3); a sell
		// never breaches the exposure limit, which checks only an increase.
		return "", ""
	case !o.MarkSet:
		return event.RefusedMissingMark, fmt.Sprintf("no mark recorded for %s at or after the session's close", p.InstrumentID)
	case f.MarkDeviation > g.limits.PriceBand:
		return event.RefusedPriceBand, fmt.Sprintf("reference price %v is %v from mark %v; the band is %v", p.ReferencePrice, f.MarkDeviation, o.Mark, g.limits.PriceBand)
	case f.OrderFraction > g.limits.MaxOrderFraction:
		return event.RefusedOrderSize, fmt.Sprintf("order is %v of net liquidation; the limit is %v", f.OrderFraction, g.limits.MaxOrderFraction)
	case increases && unvalued != "":
		return event.RefusedUnvaluedHolding, fmt.Sprintf("holding %s has no reference price, so the account's exposure cannot be valued", unvalued)
	case increases && f.ExposureAfter > g.limits.MaxExposure && g.ira:
		return event.RefusedIRAExposure, fmt.Sprintf("exposure after the order %v exceeds %v (before %v)", f.ExposureAfter, g.limits.MaxExposure, f.ExposureBefore)
	case increases && f.ExposureAfter > g.limits.MaxExposure:
		return event.RefusedMarginExposure, fmt.Sprintf("exposure after the order %v exceeds %v (before %v)", f.ExposureAfter, g.limits.MaxExposure, f.ExposureBefore)
	case f.CashChecked && !book.committed.Fits(f.BuyCost):
		if f.BuyCost <= f.CashAvailable {
			// Only the last bits of the recorded cash differ: say what was compared.
			return event.RefusedInsufficientCash, fmt.Sprintf("worst-case cost %v with the %v released before it exceeds the cash of %v; an IRA never borrows", f.BuyCost, book.committed.Total(), book.committed.Cash())
		}
		return event.RefusedInsufficientCash, fmt.Sprintf("worst-case cost %v exceeds the %v of cash available; an IRA never borrows", f.BuyCost, f.CashAvailable)
	}
	return "", ""
}

// figures values o against book: the account's exposure before and after it,
// its share of net liquidation, its mark deviation, for an IRA's buy its
// worst-case cost and the cash available, and the latest broker snapshot's
// holding and working sells when one is readable. It also returns the first
// holding, by instrument, that has no reference price, or "" when every one
// has.
func (g *Gate) figures(o Order, planSize int, book *Book, buyCost float64) (f event.RiskFigures, unvalued string) {
	p := o.Planned
	held := book.Holdings[p.InstrumentID]
	after := held + p.Quantity
	if p.Side == event.OrderSideSell {
		after = held - p.Quantity
	}
	others := 0.0
	for _, id := range slices.Sorted(maps.Keys(book.Holdings)) {
		price, ok := book.Prices[id]
		switch {
		case id == p.InstrumentID || book.Holdings[id] == 0:
		case !ok:
			if unvalued == "" {
				unvalued = id
			}
		default:
			others += math.Abs(event.QuantityValue(book.Holdings[id], book.QuantityScale, price))
		}
	}
	own := func(q int64) float64 { return math.Abs(event.QuantityValue(q, p.QuantityScale, p.ReferencePrice)) }
	f = event.RiskFigures{
		NetLiquidation:   p.NetLiquidation,
		ReferencePrice:   p.ReferencePrice,
		ExposureBefore:   (others + own(held)) / p.NetLiquidation,
		ExposureAfter:    (others + own(after)) / p.NetLiquidation,
		OrderFraction:    event.QuantityValue(p.Quantity, p.QuantityScale, p.ReferencePrice) / p.NetLiquidation,
		OrdersInDecision: planSize,
	}
	if o.MarkSet {
		f.Mark, f.MarkSet, f.MarkSource = o.Mark, true, o.MarkSource
		f.MarkDeviation = math.Abs(p.ReferencePrice-o.Mark) / o.Mark
	}
	if g.ira && p.Side == event.OrderSideBuy {
		f.CashChecked = true
		if p.QuantityScale == event.FractionalQuantityScale {
			f.RoundingSlack = g.roundingSlack
		}
		f.BuyCost = buyCost
		f.CashAvailable = book.CashAvailable
	}
	if holding, working, ok := g.brokerHolding(p.InstrumentID); ok {
		f.BrokerSet, f.BrokerHolding, f.WorkingSells = true, holding, working
	}
	// Recorded whenever the exemption applies, with or without a broker
	// snapshot, so the journal alone explains a sell whose mark, band and
	// size were not checked (ADR 0026, points 3 and 4).
	f.RiskReducing = g.riskReducing(p)
	return f, unvalued
}

func (g *Gate) refusal(o Order, f event.RiskFigures, reason, detail string) *event.OrderRefusedPayload {
	p := o.Planned
	return &event.OrderRefusedPayload{
		AccountID: g.accountID, PlanID: o.PlanID, Tag: p.Tag, ClientOrderID: p.ClientOrderID,
		InstrumentID: p.InstrumentID, Side: p.Side, Quantity: p.Quantity, QuantityScale: p.QuantityScale, LimitPrice: p.LimitPrice,
		Reason: reason, Detail: detail, Figures: f,
	}
}
