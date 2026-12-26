package report

import "github.com/richard-whittemore/TrendInvesting/internal/event"

// LifecycleClass is how an alert's incident ends for the heartbeat
// (docs/manual/alerts-and-dashboard.md, "When an incident ends"). The zero
// value, and any value not named here, is open: a kind the lifecycle does
// not list never stops a page (ADR 0019, "Alerting": an alert is a safety
// requirement).
type LifecycleClass uint8

const (
	// LifecycleUnlisted is an alert no builder has classed: always open.
	LifecycleUnlisted LifecycleClass = iota
	// LifecycleOwn ends only on the family's own ending record
	// (IncidentEnded); an acknowledgement never ends it.
	LifecycleOwn
	// LifecycleOwnOrAcknowledge ends on its own ending record or on this
	// account's acknowledgement naming its key, recorded after it opened.
	LifecycleOwnOrAcknowledge
	// LifecycleAcknowledge has no ending record: it ends only on this
	// account's acknowledgement naming its key, recorded after it opened.
	LifecycleAcknowledge
	// LifecycleRepeat is a repeating alert: it ends as LifecycleAcknowledge.
	LifecycleRepeat
	// LifecycleStanding is open while the state at start names it; its
	// builder sets IncidentEnded. An acknowledgement never ends it.
	LifecycleStanding
	// LifecycleNotice is an end or information: never open.
	LifecycleNotice
	// LifecycleOperational is not a capital-safety incident: never open here.
	LifecycleOperational
)

// Acknowledgement is one operator.alert.acknowledged record as the
// lifecycle reads it: the account and key it names and its position in the
// log, comparable with Alert.OpenedAt.
type Acknowledgement struct {
	AccountID string
	AlertKey  string
	At        int
}

// IncidentOpen reports whether a's incident is open. It reads only a's
// lifecycle fields and the acknowledgement records, never Acknowledged,
// History or Ended, which keep their delivery and dashboard meaning. An
// acknowledgement counts only for a's own account and key and only when
// recorded after the record that opened the incident; an alert with no
// account matches none. Anything the fold does not name is open.
func IncidentOpen(a Alert, acks []Acknowledgement) bool {
	switch a.Lifecycle {
	case LifecycleNotice, LifecycleOperational:
		return false
	case LifecycleOwn, LifecycleStanding:
		return !a.IncidentEnded
	case LifecycleOwnOrAcknowledge:
		return !a.IncidentEnded && !acknowledgedAfterOpening(a, acks)
	case LifecycleAcknowledge, LifecycleRepeat:
		return !acknowledgedAfterOpening(a, acks)
	default:
		return true
	}
}

func acknowledgedAfterOpening(a Alert, acks []Acknowledgement) bool {
	// Position 0 is the log's first record, never an incident's opening
	// one: with no position, no acknowledgement can be ordered after it.
	if a.AccountID == "" || a.Key == "" || a.OpenedAt <= 0 {
		return false
	}
	for _, k := range acks {
		if k.AccountID == a.AccountID && k.AlertKey == a.Key && k.At > a.OpenedAt {
			return true
		}
	}
	return false
}

// OpenIncidents returns, in order, the alerts whose incidents are open.
func OpenIncidents(alerts []Alert, acks []Acknowledgement) []Alert {
	var out []Alert
	for _, a := range alerts {
		if IncidentOpen(a, acks) {
			out = append(out, a)
		}
	}
	return out
}

// Acknowledgements returns the log's operator.alert.acknowledged records in
// order, each with its position in envelopes. It reads them itself, because
// the Acknowledged flag reaches only some alerts. One it cannot read is an
// error, never skipped (ADR 0019, "Alerting").
func Acknowledgements(envelopes []event.Envelope) ([]Acknowledgement, error) {
	var out []Acknowledgement
	for i, e := range envelopes {
		if e.Type != event.AlertAcknowledgedEventType {
			continue
		}
		var p event.AlertAcknowledgedPayload
		if err := read(e, acknowledgedVersions, &p); err != nil {
			return nil, err
		}
		out = append(out, Acknowledgement{AccountID: p.AccountID, AlertKey: p.AlertKey, At: i})
	}
	return out, nil
}

// stampOpened gives each classed alert in built that has no opening position
// yet the position of the record that opened it. A later stamp never moves
// one already set.
func stampOpened(built []Alert, at int) {
	if at <= 0 {
		return
	}
	for j := range built {
		if built[j].Lifecycle != LifecycleUnlisted && built[j].OpenedAt == 0 {
			built[j].OpenedAt = at
		}
	}
}
