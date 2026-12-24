package report

// The maintenance window (internal/maintenance) holds only operational unit
// failures and Gateway logouts. A failure still present when a session becomes
// near is classified afresh, even before the window closes (ADR 0019,
// "Alerting"; docs/manual/alerts-and-dashboard.md, "Maintenance windows").

// NeverHeld lists unconditional exclusions: a window never holds one, and no
// edit to the held list may add one. An order refused (the kill switch is a
// refusal), a Halted or Degraded account, a reconciliation that did not
// match, a decision withheld, an order the venue did not acknowledge, a sale
// that failed or must be made by hand, a margin alarm, a broker snapshot that
// could not be read, or one of whose values could not, a momentum sell that
// ended without filling in full (ADR 0026, amendment of 2026-12-05) and one
// held back for shares counted as being sold (its point 2.5) all
// concern the money and wait for no one (AGENTS.md, rule 5; ADR 0019,
// "Alerting"; docs/manual/alerts-and-dashboard.md, "Maintenance windows").
var NeverHeld = []Kind{
	KindRefusal, KindHalted, KindDegraded, KindReconciliation, KindWithheld, KindUnacknowledged,
	KindSaleFailed, KindSaleByHand, KindMarginAlarm, KindSellEnded, KindSellHeldBack,
	KindSnapshotUnreadable, KindSnapshotRecordUnread,
}

// heldDuringMaintenance lists the only kinds eligible for a hold.
var heldDuringMaintenance = []Kind{KindUnitFailed, KindGatewayLoggedOut}

// HeldDuringMaintenance excludes capital-safety alerts and every NeverHeld
// kind (alerts-and-dashboard.md, "Maintenance windows"). For a unit failure,
// the key must identify the unit so Class can apply the session rule.
func HeldDuringMaintenance(a Alert, near bool) bool {
	for _, never := range NeverHeld {
		if a.Kind == never {
			return false
		}
	}
	for _, held := range heldDuringMaintenance {
		if a.Kind == held {
			return a.Class(near) == Operational
		}
	}
	return false
}

// HoldsHeartbeat reports whether this firing observes an open capital-safety
// incident (alerts-and-dashboard.md, "Maintenance windows"). Standing alerts
// persist until recovery, repeating ones until acknowledgement. A failed unit,
// lost heartbeat, overdue order or incomplete read is reported only while
// observed. A one-time event in the journal is not itself an open incident.
func (a Alert) HoldsHeartbeat(near bool) bool {
	if a.History || a.Ended || a.Class(near) != CapitalSafety {
		return false
	}
	switch a.Kind {
	case KindUnitFailed, KindHeartbeat, KindUnacknowledged, KindIncompleteRead, KindIncompleteReadDelivery:
		return true
	}
	return a.Standing || a.Repeat && !a.Acknowledged
}
