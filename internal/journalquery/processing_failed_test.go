package journalquery_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journalquery"
)

// TestAProcessingFailureIsNeverReadAsARefusal: the engine counted a report
// and then failed, so no figure is made from its journal (fail closed,
// AGENTS.md; ADR 0027, note of 2026-12-17), nor from one holding a version of
// the mark this build does not know. A plain refusal is passed over as before.
func TestAProcessingFailureIsNeverReadAsARefusal(t *testing.T) {
	d := at(time.March, 2)
	retired := retiredRec(retiredPayload(5, 0, d))
	failed := event.InputProcessingFailedPayload{InputID: "e1", InputType: event.OrderRetiredEventType, Outcome: event.OutcomeProcessingFailed, Reason: "the count is broken"}
	for name, c := range map[string]struct {
		version uint32
		payload any
		want    string
	}{
		"counted, then failed": {event.InputProcessingFailedVersion, failed, "state needs investigation"},
		"an unknown version":   {3, failed, "unsupported refusal mark schema version"},
		"refused":              {event.InputRefusedSchemaVersion, event.InputRefusedPayload{InputID: "e1", InputType: event.OrderRetiredEventType, Reason: "already terminal"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			js := []journalquery.Journal{load(t, "j", build(t, retired, dec(event.InputRefusedEventType, c.version, d, c.payload)))}
			for report, query := range map[string]func([]journalquery.Journal, journalquery.Filter) (journalquery.Table, error){
				"orders": journalquery.Orders, "refusals": journalquery.Refusals, "fills": journalquery.Fills, "totals": journalquery.Totals,
				"positions": journalquery.Positions, "reconcile": journalquery.Reconcile, "operator": journalquery.Operator,
			} {
				if c.want == "" && report == "reconcile" {
					continue // it needs a snapshot to compare, which this journal holds none of
				}
				_, err := query(js, journalquery.Filter{})
				if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
					t.Errorf("%s: %v, want %q", report, err, c.want)
				}
			}
		})
	}
}
