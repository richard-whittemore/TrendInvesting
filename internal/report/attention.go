package report

import (
	"fmt"
	"strings"
)

// Attention is whether an alert asks the owner to act
// (alerts-and-dashboard.md, "Action needed or for information").
type Attention string

const (
	// ActionNeeded is every alert not shown to need none. One that repeats
	// is sent again until its acknowledgement is recorded (ADR 0019,
	// "Alerting").
	ActionNeeded Attention = "action needed"
	// ForInformation is an alert that needs no action, where the account
	// stays Normal and nothing is withheld or stopped: it is sent once per
	// episode and never repeated.
	ForInformation Attention = "for information"
)

// Attention classes a by its kind, and a reconciliation by what its own
// condition does (NoAction), since one kind covers both. It fails closed: a
// kind not named here, an unknown one included, needs action.
func (a Alert) Attention() Attention {
	switch a.Kind {
	case KindReconciliation:
		if a.NoAction {
			return ForInformation
		}
	case KindAcknowledged, KindAccountChanged:
		return ForInformation
	}
	return ActionNeeded
}

// OpenInformation is the daily summary's section naming each alert for
// information whose situation still stands, acknowledged or not, or "" when
// there is none. A notice of something already over (not Standing) is never
// open.
func OpenInformation(alerts []Alert) string {
	var b strings.Builder
	for _, a := range alerts {
		if a.Attention() != ForInformation || !a.Standing || a.History || a.Ended {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("Open for information (each was sent once):\n")
		}
		fmt.Fprintf(&b, "  %s, since %s\n", a.Title, a.At.UTC().Format("2006-01-02 15:04Z"))
	}
	return b.String()
}

// WhatToDoAbout selects the phone instruction when a title covers several
// causes (alerts-and-dashboard.md, "Pushover details"). A reconciliation for
// information skips the recovery runbook. Only an active Flex reader
// failure gives the expiry instruction, without copying journal text to
// the phone (ADR 0019, "Alerting"). A break at an
// earlier log refused for a reconciliation result recorded as an input,
// told by its key's historyReconciliationInputMarker, gives only the stop
// that leaves that log exactly as it is, never the restore advice
// (AGENTS.md rule 6; alerts-and-dashboard.md, "The history across
// restarts").
func WhatToDoAbout(a Alert) string {
	if a.Kind == KindHistoryUnavailable && strings.HasSuffix(a.Key, historyReconciliationInputMarker) {
		return historyReconciliationInputDo
	}
	if a.Kind == KindReconciliation && a.Attention() == ForInformation {
		return "Nothing now, if you moved money that day; otherwise check IBKR's activity for the transfer (docs/manual/reconciliation.md, \"A deposit or withdrawal you make\")."
	}
	if a.Kind == KindChannelRefused && strings.Contains(a.Body, recordsNotAtFault) {
		return recordsRefusedDo
	}
	const expired = "error 1012: token expired: generate a new one with that account's paper login"
	if a.Kind == KindUnitFailed && strings.HasPrefix(a.Key, "unit-failed:ti-flex@") && strings.HasSuffix(a.Title, " failed") {
		_, field, _ := strings.Cut(a.Body, unitFailedReasonLabel)
		reason, _, complete := strings.Cut(field, "\n")
		if complete && reason == "flex: "+expired {
			return "Flex " + expired + "."
		}
	}
	return WhatToDo(a.Title)
}
