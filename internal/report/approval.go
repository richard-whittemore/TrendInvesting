package report

import (
	"fmt"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// readApproval decodes a fresh run's approval by the rule the engine reads it
// by (event.DecodeRecordedOperatorRunApproved), at any version an engine has
// recorded, version 1 included: a key left out, or one the approval does not
// hold, is refused, never read as a state the owner did not state (ADR 0026,
// point 5; ADR 0015). A caller returns the error, so the journal is reported
// unreadable (docs/manual/alerts-and-dashboard.md).
func readApproval(e event.Envelope) (event.OperatorRunApprovedPayload, error) {
	p, err := event.DecodeRecordedOperatorRunApproved(e.Payload, e.SchemaVersion)
	if err != nil {
		return p, fmt.Errorf("report: %s %q: %w", e.Type, e.ID, err)
	}
	return p, nil
}
