package event

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// EngineStateEventType identifies the engine-state decision payload for the
// Envelope's Type field: the reducer detected a capital-safety invariant
// violation it cannot continue past, and is declaring itself unable to keep
// deciding.
//
// Named "strategy.*", not "execution.*": this is the reducer's own decision
// about itself, not an external fact. No existing name was found to reuse —
// docs/architecture.md's "Safety invariants" section states the *rule*
// ("material reconciliation differences force safe mode") but names no
// event. Later work needing an engine-state event should reuse THIS type and
// EngineStatePayload — adding a Reason value, the same way
// CampaignExitedPayload's Reason grows — rather than minting a second one.
const EngineStateEventType = "strategy.engine.state"

// EngineStateSchemaVersion is schema version 1 of EngineStatePayload: the
// state halted only, with no scope, meaning the whole engine. It is what the
// Turtle reducer emits.
const EngineStateSchemaVersion uint32 = 1

// EngineStateScopedVersion is schema version 2 of EngineStatePayload
// (ADR 0019, amended 2026-09-24, "The schema change"): it adds the state
// degraded and the scope naming the affected instruments, orders and cash
// components. Version-1 records stay valid under the version-1 rules. A
// degraded record with no scope is invalid: scope is never inferred from
// absence.
const EngineStateScopedVersion uint32 = 2

// EngineStateOrderInstrumentsVersion is schema version 3 of
// EngineStatePayload: beside each order a degraded scope names, the
// instrument it is on (ScopeOrderInstruments), and whether the incident's
// orders are unknown (OrdersUnknown), so "an affected order freezes its
// instrument" and no other (ADR 0019, amended 2026-09-24). A record is
// written at it only when it states one of them (RecordVersion); a version 2
// record naming orders stays readable, its orders' instruments not known.
const EngineStateOrderInstrumentsVersion uint32 = 3

// EngineStateVersions returns every schema version of EngineStatePayload a
// reader of a recorded journal reads (ADR 0015). Each call returns a new
// slice.
func EngineStateVersions() []uint32 {
	return []uint32{EngineStateSchemaVersion, EngineStateScopedVersion, EngineStateOrderInstrumentsVersion}
}

// EngineStateNormal means neither Degraded nor Halted is in force. No
// engine-state record carries it: a record is written only when the state
// moves to Degraded or Halted, and leaving either is never automatic (ADR
// 0019, amended 2026-09-24).
const EngineStateNormal = "normal"

// EngineStateHalted means the run must stop rather than continue past the
// violation named in Reason; a halted record names no scope, since it covers
// the whole engine.
const EngineStateHalted = "halted"

// EngineStateDegraded means the engine continues within the limits ADR 0019
// (amended 2026-09-24) and ADR 0026 (point 4) set: no new risk, and the
// instruments, orders and cash components its scope names are frozen.
const EngineStateDegraded = "degraded"

// The enumerated reasons the engine can halt. A closed set, not free text,
// for the same reason every other Reason field in this package is: a
// journal must be groupable by it.
const (
	// EngineStateReasonCampaignWithoutProtectiveStop means an open Campaign
	// was found, at the start of a completed bar, without a Protective
	// Stop it could use (CONTEXT.md: "Every open Campaign has one at all
	// times"). What this reason requires is a FINITE, POSITIVE stop, and
	// nothing about its relation to the entry price — not because a stop
	// may sit anywhere, but because this invariant reads each Unit's
	// current stop and cannot tell a first level from one the Stop Ladder
	// has raised. It therefore enforces only what holds of either kind.
	// The kind-dependent relation lives at the seams that DO know which
	// one a level is: strictly below entry for an initial stop, no
	// relation for a raised one (sizing.ValidStopLevel states both, and
	// StopKindRaised is the kind this invariant uses).
	// This can only happen if memory was
	// corrupted after a Campaign opened — see
	// internal/strategy/campaign.go's checkCampaignHasAProtectiveStop for
	// why the Campaign struct cannot be built without a valid stop in the
	// first place.
	EngineStateReasonCampaignWithoutProtectiveStop = "campaign-without-protective-stop"
	// EngineStateReasonRiskLimitBreached means the target-weight risk gate
	// refused an order for breaching a hard limit (ADR 0026, point 3): an
	// order with no journalled decision halts, any other breach degrades.
	// It is recorded at schema version 2 only.
	EngineStateReasonRiskLimitBreached = "risk-limit-breached"
	// EngineStateReasonReconciliationUnexplained means a reconciliation found
	// a difference no journalled event explains, bounded to the scope it
	// names (ADR 0019, amended 2026-09-24: Degraded). Schema version 2 only.
	EngineStateReasonReconciliationUnexplained = "reconciliation-unexplained"
	// EngineStateReasonReconciliationUnverifiable means a reconciliation's
	// evidence could not be compared, so nothing it bears on can be bounded
	// (ADR 0019, amended 2026-09-24: Halted). Schema version 2 only.
	EngineStateReasonReconciliationUnverifiable = "reconciliation-unverifiable"
)

// EngineStatePayload records the engine halting because a capital-safety
// invariant it depends on no longer holds.
//
// Deliberately minimal — State, Reason and Detail only, no InstrumentID or
// PeriodEnd of its own: Detail carries whatever figures the specific Reason
// needs (see checkCampaignHasAProtectiveStop's Detail message), and the
// envelope this payload travels in already carries EventTime and, via
// CausationID, the input that triggered the halt.
type EngineStatePayload struct {
	State string `json:"state"`
	// Reason is one of the enumerated EngineStateReason constants.
	Reason string `json:"reason"`
	// Detail carries the figures behind this particular halt, in prose. It
	// is required: a reason without its figures cannot be checked (the same
	// rule ProposalDeclinedPayload.Detail and DrawdownStepAppliedPayload's
	// figures follow).
	Detail string `json:"detail"`
	// The scope (from schema version 2): what a degraded engine has frozen,
	// each list strictly ascending. All three are omitted when empty, so a
	// halted record encodes exactly as it did at version 1.
	ScopeInstrumentIDs  []string `json:"scope_instrument_ids,omitempty"`
	ScopeOrderIDs       []string `json:"scope_order_ids,omitempty"`
	ScopeCashComponents []string `json:"scope_cash_components,omitempty"`
	// ScopeOrderInstruments is the instrument of each order ScopeOrderIDs
	// names that is known, strictly ascending by order (schema version 3):
	// "an affected order freezes its instrument" (ADR 0019, amended
	// 2026-09-24). An order it leaves out has no known instrument, so it
	// freezes every instrument (fail closed, AGENTS.md).
	ScopeOrderInstruments []OrderInstrument `json:"scope_order_instruments,omitempty"`
	// OrdersUnknown marks a degraded state whose incident an approval carried
	// from before approvals stated orders (IncidentInForce.OrdersUnknown;
	// schema version 3): it may name orders nothing records, so it freezes
	// every instrument.
	OrdersUnknown bool `json:"orders_unknown,omitempty"`
}

// OrderInstrument is one order a Degraded scope names and the instrument it
// is on, as the journal's own order records (strategy.order.planned,
// risk.order.released) state it.
type OrderInstrument struct {
	OrderID      string `json:"order_id"`
	InstrumentID string `json:"instrument_id"`
}

// EveryInstrumentFrozen reports whether a Degraded scope's orders freeze
// every instrument, as the gate applies it (risklimit.Gate): one of them has
// no instrument stated, or the orders are unknown. Otherwise each freezes its
// own instrument (ADR 0019, amended 2026-09-24; fail closed, AGENTS.md).
func EveryInstrumentFrozen(orderIDs []string, placed []OrderInstrument, unknown bool) bool {
	return unknown || slices.ContainsFunc(orderIDs, func(id string) bool { return instrumentOf(id, placed) == "" })
}

func instrumentOf(orderID string, placed []OrderInstrument) string {
	for _, o := range placed {
		if o.OrderID == orderID {
			return o.InstrumentID
		}
	}
	return ""
}

// OrderNames is each order of a scope as a person reads it: its ID, with its
// instrument in brackets where that is stated.
func OrderNames(orderIDs []string, placed []OrderInstrument) []string {
	names := make([]string, 0, len(orderIDs))
	for _, id := range orderIDs {
		if instrument := instrumentOf(id, placed); instrument != "" {
			id += " (" + instrument + ")"
		}
		names = append(names, id)
	}
	return names
}

// UnstatedOrders names the orders of an incident whose orders are unknown
// (IncidentInForce.OrdersUnknown).
const UnstatedOrders = "orders no record states"

// DescribeOrderScope is an incident's orders, joined by sep, and what they
// freeze, as the tools that show an approval print it; empty when the scope
// names none and none are unknown.
func DescribeOrderScope(orderIDs []string, placed []OrderInstrument, unknown bool, sep string) string {
	text := ""
	if len(orderIDs) > 0 {
		freeze := "each freezing its instrument"
		if EveryInstrumentFrozen(orderIDs, placed, unknown) {
			freeze = "every instrument frozen while one is named"
		}
		text = "orders " + strings.Join(OrderNames(orderIDs, placed), sep) + " (" + freeze + ")"
	}
	if unknown {
		if text != "" {
			text += ", "
		}
		text += UnstatedOrders + " (every instrument frozen)"
	}
	return text
}

// orderInstrumentErrors checks the instruments a scope states for its
// orders: each an order the scope names, once, with its instrument; and that
// only a degraded state has unknown orders, since halted covers the whole
// account and names no scope.
func orderInstrumentErrors(state string, orderIDs []string, named []OrderInstrument, unknown bool) []error {
	var errs []error
	ids := make([]string, 0, len(named))
	for _, o := range named {
		ids = append(ids, o.OrderID)
		if !slices.Contains(orderIDs, o.OrderID) {
			errs = append(errs, fmt.Errorf("scope order instrument: order %q is not one the scope names", o.OrderID))
		}
		if o.InstrumentID == "" {
			errs = append(errs, fmt.Errorf("scope order instrument: order %q states no instrument; one not known is left out", o.OrderID))
		}
	}
	errs = append(errs, ascendingIDs("scope order instrument: order id", ids)...)
	if unknown && state != EngineStateDegraded {
		errs = append(errs, errors.New("orders unknown: only a degraded state has orders to state"))
	}
	return errs
}

// RecordVersion is the schema version p is written at: version 3 when it
// names an order or states its orders unknown, else version 2, so a record
// naming no order is the one an earlier build wrote.
func (p EngineStatePayload) RecordVersion() uint32 {
	if len(p.ScopeOrderIDs) > 0 || p.OrdersUnknown {
		return EngineStateOrderInstrumentsVersion
	}
	return EngineStateScopedVersion
}

// ValidateSchema checks p under the rules of schemaVersion: version 1 knows
// only halted with no scope, for campaign-without-protective-stop, the one
// reason version-1 readers know; version 2 carries every later reason and
// the scope, but no order's instrument nor unknown orders, which version 3
// adds. Any other version is refused (ADR 0015).
func (p EngineStatePayload) ValidateSchema(schemaVersion uint32) error {
	if schemaVersion < EngineStateOrderInstrumentsVersion {
		switch {
		case len(p.ScopeOrderInstruments) > 0:
			return fmt.Errorf("invalid engine state payload: schema version %d cannot state scope_order_instruments; version %d states them", schemaVersion, EngineStateOrderInstrumentsVersion)
		case p.OrdersUnknown:
			return fmt.Errorf("invalid engine state payload: schema version %d cannot state orders_unknown; version %d states it", schemaVersion, EngineStateOrderInstrumentsVersion)
		}
	}
	switch schemaVersion {
	case EngineStateSchemaVersion:
		if p.State != EngineStateHalted || p.scoped() {
			return fmt.Errorf("invalid engine state payload: schema version 1 records only %q with no scope", EngineStateHalted)
		}
		if p.Reason != EngineStateReasonCampaignWithoutProtectiveStop {
			return fmt.Errorf("invalid engine state payload: schema version 1 records only the reason %q", EngineStateReasonCampaignWithoutProtectiveStop)
		}
	case EngineStateScopedVersion, EngineStateOrderInstrumentsVersion:
	default:
		return fmt.Errorf("invalid engine state payload: schema version %d is not recognised", schemaVersion)
	}
	return p.Validate()
}

func (p EngineStatePayload) scoped() bool {
	return len(p.ScopeInstrumentIDs)+len(p.ScopeOrderIDs)+len(p.ScopeCashComponents) > 0
}

// Validate checks that State and Reason are each one of their enumerated
// constants, that Detail is present, and that a degraded state names a scope
// and a halted one does not.
func (p EngineStatePayload) Validate() error {
	var errs []error
	switch p.State {
	case EngineStateHalted:
		if p.scoped() {
			errs = append(errs, errors.New("a halted state covers the whole engine and names no scope"))
		}
	case EngineStateDegraded:
		if !p.scoped() {
			errs = append(errs, errors.New("a degraded state names its scope: scope is never inferred from absence"))
		}
	default:
		errs = append(errs, fmt.Errorf("state %q is not a recognised engine state", p.State))
	}
	errs = append(errs, ascendingIDs("scope instrument id", p.ScopeInstrumentIDs)...)
	errs = append(errs, ascendingIDs("scope order id", p.ScopeOrderIDs)...)
	errs = append(errs, ascendingIDs("scope cash component", p.ScopeCashComponents)...)
	errs = append(errs, orderInstrumentErrors(p.State, p.ScopeOrderIDs, p.ScopeOrderInstruments, p.OrdersUnknown)...)
	switch p.Reason {
	case EngineStateReasonCampaignWithoutProtectiveStop, EngineStateReasonRiskLimitBreached,
		EngineStateReasonReconciliationUnexplained, EngineStateReasonReconciliationUnverifiable:
		// recognised
	default:
		errs = append(errs, fmt.Errorf("reason %q is not a recognised engine state reason", p.Reason))
	}
	if p.Detail == "" {
		errs = append(errs, errors.New("detail is required: a halt without its figures cannot be checked"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid engine state payload: %w", err)
	}
	return nil
}
