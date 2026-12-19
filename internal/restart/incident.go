package restart

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// CheckIncidentInForce refuses an approval that would loosen the engine
// state the approved log ends in: the incident its own approval carried in
// force, then its strategy.engine.state decisions, folded as the gate folds
// them, Halted overriding and Degraded scopes widening to
// their union (internal/risklimit). Clearing the incident by its ID is the
// owner's recovery step (ADR 0019); otherwise the incident in force must be
// that incident, under its ID, Halted, or Degraded over at least the same
// instruments, orders and cash components ("an affected order freezes its
// instrument", ADR 0019, amended 2026-09-24); it says the orders are unknown
// when the log leaves them so, and names no instrument for an order but the
// one the log states, since another would leave the order's own free. The
// incident's ID is the inherited incident's, or else the
// ID of the first strategy.engine.state record out of Normal
// (event.IncidentInForce); a log that ended Normal has none to clear and
// none to carry in force. logName names the approved log in a refusal.
func CheckIncidentInForce(entries []journal.Entry, approval event.OperatorRunApprovedPayload, logName string) error {
	incident, state, at, err := incidentAtEnd(entries, logName)
	scope, orders, cash := at.instruments, at.orders, at.cash
	if err != nil {
		return err
	}
	in := approval.IncidentInForce
	switch {
	case state == "" && approval.IncidentID != "":
		return fmt.Errorf("engine: the approval clears incident %q, but %s records no incident: it ended normal, and an approval clears only the incident the log ended in (ADR 0019)", approval.IncidentID, logName)
	case state == "" && in != nil:
		return fmt.Errorf("engine: the approval carries incident %q in force, but %s records no incident: it ended normal, and an approval carries in force only the incident the log ended in (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", in.IncidentID, logName)
	case state == "":
		return nil
	case approval.IncidentID != "" && approval.IncidentID != incident:
		return fmt.Errorf("engine: the approval clears incident %q, but %s ended %s in incident %s: an approval clears only that incident, by its ID (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", approval.IncidentID, logName, state, incident)
	case in != nil && in.IncidentID != incident:
		return fmt.Errorf("engine: the approval carries incident %q in force, but %s ended %s in incident %s: the incident in force is that one, under its ID (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", in.IncidentID, logName, state, incident)
	case approval.IncidentID != "":
		return nil
	case in == nil:
		return fmt.Errorf("engine: %s ended %s, but the approval neither clears that incident (incident_id) nor carries it in force (incident_in_force): leaving Degraded or Halted is never automatic (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", logName, state)
	case in.State == event.EngineStateHalted:
		return nil
	case state == event.EngineStateHalted:
		return fmt.Errorf("engine: %s ended halted, but the approval carries its incident in force as %s: a restart never loosens Halted (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", logName, in.State)
	}
	for _, id := range scope {
		if !slices.Contains(in.ScopeInstrumentIDs, id) {
			return fmt.Errorf("engine: %s ended degraded on %s, but the approval's incident in force does not name %s: a restart never narrows a Degraded scope (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", logName, strings.Join(slices.Concat(scope, orders, cash), ", "), id)
		}
	}
	for _, c := range cash {
		if !slices.Contains(in.ScopeCashComponents, c) {
			return fmt.Errorf("engine: %s ended degraded on %s, but the approval's incident in force does not name the cash component %s: a restart never narrows a Degraded scope (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", logName, strings.Join(slices.Concat(scope, orders, cash), ", "), c)
		}
	}
	if at.unknown && !in.OrdersUnknown {
		return fmt.Errorf("engine: %s ended degraded on orders an earlier approval could not state, but the approval's incident in force does not say so (orders_unknown): every instrument stays frozen until the incident is cleared (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", logName)
	}
	for _, named := range in.ScopeOrderInstruments {
		if instrument := at.placed[named.OrderID]; instrument != named.InstrumentID {
			return fmt.Errorf("engine: the approval's incident in force places the order %s on %s, but %s does not (it states %q): an affected order freezes its own instrument, and one not known is left out of scope_order_instruments, which freezes every instrument (ADR 0019, amended 2026-09-24)", named.OrderID, named.InstrumentID, logName, instrument)
		}
	}
	for _, o := range orders {
		if !slices.Contains(in.ScopeOrderIDs, o) {
			return fmt.Errorf("engine: %s ended degraded on the orders %s, but the approval's incident in force does not name the order %s: a restart never narrows a Degraded scope, and an affected order freezes its instrument (ADR 0019, amended 2026-09-24, \"The state survives a restart\")", logName, strings.Join(orders, ", "), o)
		}
	}
	return nil
}

// incidentScope is a Degraded incident's scope as incidentAtEnd folds it:
// the instruments, orders and cash components it names. placed is the
// instrument of each order, "" when records disagree, and unknown reports
// that an approval which could not state the incident's orders carried it.
type incidentScope struct {
	instruments, orders, cash []string
	placed                    map[string]string
	unknown                   bool
}

// place records that a record puts order on instrument; records that
// disagree leave the order on none, whatever a later one says.
func (s *incidentScope) place(order, instrument string) {
	if s.placed == nil {
		s.placed = map[string]string{}
	}
	if known, ok := s.placed[order]; ok && known != instrument {
		instrument = ""
	}
	s.placed[order] = instrument
}

// orderInstruments is the instrument of each order the scope names that the
// log places on one, strictly ascending by order.
func (s incidentScope) orderInstruments() []event.OrderInstrument {
	var out []event.OrderInstrument
	for _, id := range slices.Sorted(slices.Values(s.orders)) {
		if instrument := s.placed[id]; instrument != "" {
			out = append(out, event.OrderInstrument{OrderID: id, InstrumentID: instrument})
		}
	}
	return out
}

// placeFromOrders places the scope's orders from the log's own order
// records: every strategy.order.planned and risk.order.released decision
// naming one. A record that cannot be read refuses, since it may be the one
// that places the order elsewhere.
func (s *incidentScope) placeFromOrders(entries []journal.Entry, logName string) error {
	if len(s.orders) == 0 {
		return nil
	}
	for _, entry := range entries {
		if entry.Kind != journal.KindDecision {
			continue
		}
		var order, instrument string
		switch env := entry.Envelope; env.Type {
		case event.OrderPlannedEventType:
			p, err := readRecord[event.OrderPlannedPayload](env, event.OrderPlannedVersions(), logName)
			if err != nil {
				return err
			}
			order, instrument = p.ClientOrderID, p.InstrumentID
		case event.OrderReleasedEventType:
			p, err := readRecord[event.OrderReleasedPayload](env, event.OrderReleasedVersions(), logName)
			if err != nil {
				return err
			}
			order, instrument = p.ClientOrderID, p.InstrumentID
		default:
			continue
		}
		if slices.Contains(s.orders, order) {
			s.place(order, instrument)
		}
	}
	return nil
}

// incidentAtEnd folds the incident the approved log ends in, as
// CheckIncidentInForce describes: its ID, its state and its scope of
// instruments, orders and cash components, or nothing when the log ended
// Normal. Each order's instrument is the one the folded records and the log's
// own order records state (placeFromOrders); an order the log's own approval,
// or a strategy.engine.state record of version 3, leaves without one stays
// without one, through every later fresh run, until the owner clears the
// incident. An incident that an approval
// before event.OperatorRunApprovedOrderScopeVersion carried Degraded has its
// orders unknown, since that approval could not state them, and so has one a
// record says so of (scope is never inferred from absence, ADR 0019, amended
// 2026-09-24).
func incidentAtEnd(entries []journal.Entry, logName string) (incident, state string, scope incidentScope, err error) {
	if err := soleApproval(entries, logName); err != nil {
		return "", "", incidentScope{}, err
	}
	widen := func(to, ids []string) []string {
		for _, id := range ids {
			if !slices.Contains(to, id) {
				to = append(to, id)
			}
		}
		return to
	}
	// final reports that an order the record leaves without an instrument
	// stays so: the gate that restores or writes the record does not know it.
	fold := func(id, next string, ids, orderIDs, cashIDs []string, placed []event.OrderInstrument, unknown, final bool) {
		if incident == "" {
			incident = id
		}
		if next == event.EngineStateHalted || state == event.EngineStateHalted {
			state, scope = event.EngineStateHalted, incidentScope{}
			return
		}
		state = event.EngineStateDegraded
		scope.instruments, scope.orders, scope.cash = widen(scope.instruments, ids), widen(scope.orders, orderIDs), widen(scope.cash, cashIDs)
		scope.unknown = scope.unknown || unknown
		for _, o := range placed {
			scope.place(o.OrderID, o.InstrumentID)
		}
		for _, order := range orderIDs {
			if final && !slices.ContainsFunc(placed, func(o event.OrderInstrument) bool { return o.OrderID == order }) {
				scope.place(order, "")
			}
		}
	}
	for _, entry := range entries {
		env := entry.Envelope
		switch {
		case entry.Kind == journal.KindInput && env.Type == event.OperatorRunApprovedEventType:
			// The approved log's own approval: the incident it carried in
			// force was restored without a strategy.engine.state decision,
			// so it is the state the log starts in. It is read at the
			// schema version it was recorded at (ADR 0015).
			inherited, err := event.DecodeRecordedOperatorRunApproved(env.Payload, env.SchemaVersion)
			if err != nil {
				return "", "", incidentScope{}, fmt.Errorf("engine: %s in %s: %w", env.ID, logName, err)
			}
			if in := inherited.IncidentInForce; in != nil {
				fold(in.IncidentID, in.State, in.ScopeInstrumentIDs, in.ScopeOrderIDs, in.ScopeCashComponents, in.ScopeOrderInstruments,
					in.OrdersUnknown || env.SchemaVersion < event.OperatorRunApprovedOrderScopeVersion, true)
			}
		case entry.Kind == journal.KindDecision && env.Type == event.EngineStateEventType:
			p, err := readDecision[event.EngineStatePayload](env, event.EngineStateVersions(), logName)
			if err != nil {
				return "", "", incidentScope{}, err
			}
			fold(env.ID, p.State, p.ScopeInstrumentIDs, p.ScopeOrderIDs, p.ScopeCashComponents, p.ScopeOrderInstruments, p.OrdersUnknown,
				env.SchemaVersion >= event.EngineStateOrderInstrumentsVersion)
		}
	}
	if err := scope.placeFromOrders(entries, logName); err != nil {
		return "", "", incidentScope{}, err
	}
	return incident, state, scope, nil
}

// readDecision decodes a decision the approved log's engine wrote, refusing
// one at a schema version not in versions, or one that does not decode or
// validate at its own (ADR 0015): a later version may state what this build
// would drop, such as a wider scope, and a null or invalid record is no
// record an engine wrote, never one that states nothing.
func readDecision[T interface{ Validate() error }](env event.Envelope, versions []uint32, logName string) (T, error) {
	var p T
	if err := checkVersion(env, versions, logName); err != nil {
		return p, err
	}
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return p, fmt.Errorf("engine: decode %s in %s: %w", env.ID, logName, err)
	}
	validate := p.Validate
	if v, ok := any(p).(interface{ ValidateSchema(uint32) error }); ok {
		validate = func() error { return v.ValidateSchema(env.SchemaVersion) }
	}
	if err := validate(); err != nil {
		return p, fmt.Errorf("engine: %s in %s: %w", env.ID, logName, err)
	}
	return p, nil
}

// checkVersion refuses a record of the approved log at a schema version not
// in versions, naming it: what a version this build does not read states is
// unknown, never nothing (ADR 0015).
func checkVersion(env event.Envelope, versions []uint32, logName string) error {
	if !slices.Contains(versions, env.SchemaVersion) {
		return fmt.Errorf("engine: %s in %s is at schema version %d, not one of %v this build reads (ADR 0015)", env.ID, logName, env.SchemaVersion, versions)
	}
	return nil
}
