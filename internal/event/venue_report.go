package event

import (
	"encoding/json"
	"strings"
)

// VenueReportNames reads which orders a venue's report in (execution.fill or
// execution.order.lifecycle) may be about, when the engine refuses the
// report: names reports whether a released order's client order ID is one.
// released reports whether the run had released an order under an ID when the
// report arrived.
// It reads only the report's client_order_id, so it reads a report at a
// schema version no build knows and one whose other fields are wrong. The
// refusal does not undo what the report says: the order may have reached
// IBKR, so it is never retired as never sent (ADR 0026, point 2, "Boost",
// amended 2026-10-22; fail closed, AGENTS.md), whatever account the report
// states.
//
// A report that states no such ID, a blank one or one that does not read may
// be about any order released before it, so names holds every one. So may one
// whose ID matches no order the run had released: the ID may be damaged (cut
// short, a trailing space). No ADR
// states that case: it is this code's fail-closed reading (AGENTS.md). ADR
// 0019, amended 2026-09-24, "An affected order freezes its instrument",
// covers only a discrepancy that names an order. An order released later is
// never named: the caller asks only of those released when the report
// arrives.
//
// ok is false for any other input, which names no order here.
func VenueReportNames(in Envelope, released func(clientOrderID string) bool) (names func(clientOrderID string) bool, ok bool) {
	if in.Type != FillEventType && in.Type != OrderLifecycleEventType {
		return nil, false
	}
	var p struct {
		ClientOrderID string `json:"client_order_id"`
	}
	if err := json.Unmarshal(in.Payload, &p); err != nil || strings.TrimSpace(p.ClientOrderID) == "" || !released(p.ClientOrderID) {
		return func(string) bool { return true }, true
	}
	return func(id string) bool { return id == p.ClientOrderID }, true
}
