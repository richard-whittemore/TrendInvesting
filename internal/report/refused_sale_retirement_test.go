package report_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// markRetirement is the engine's mark beside the retirement of client, at
// version, which may be one this build does not read.
func (s *stream) markRetirement(client string, version uint32) {
	id := "retired:" + client
	var payload any = event.InputRefusedPayload{InputID: id, InputType: event.OrderRetiredEventType, Reason: "the venue named the order"}
	if version == event.InputProcessingFailedVersion {
		payload = event.InputProcessingFailedPayload{InputID: id, InputType: event.OrderRetiredEventType, Outcome: event.OutcomeProcessingFailed, Reason: "failed after"}
	}
	s.add(event.InputRefusedEventType, version, "input-refused:"+id, day(1), payload)
}

// toolEntries are the stream's records as the operator tool reads them
// (proposeSaleAttempted).
func toolEntries(s *stream) []journal.Entry {
	inputs := []string{event.TargetWeightConfigurationEventType, event.OperatorRunApprovedEventType, event.OrderRetiredEventType,
		event.FillEventType, event.OrderLifecycleEventType, event.BrokerSnapshotEventType}
	var entries []journal.Entry
	for _, e := range s.out {
		kind := journal.KindDecision
		if slices.Contains(inputs, e.Type) {
			kind = journal.KindInput
		}
		entries = append(entries, journal.Entry{Kind: kind, Envelope: e})
	}
	return entries
}

// pageOn is the body of the one alert keyed with prefix in alerts.
func pageOn(t *testing.T, alerts []report.Alert, prefix string) string {
	t.Helper()
	var bodies []string
	for _, a := range alerts {
		if strings.HasPrefix(a.Key, prefix) {
			bodies = append(bodies, a.Body)
		}
	}
	if len(bodies) != 1 {
		t.Fatalf("%d alerts keyed %s, want one", len(bodies), prefix)
	}
	return bodies[0]
}

// checkSpent fails unless body tells the owner to leave -sale-attempted out
// because the log records the attempt.
func checkSpent(t *testing.T, path, body string) {
	t.Helper()
	if strings.Contains(body, addsSaleAttempted) || !strings.Contains(body, leavesOutTheFlag) || !strings.Contains(body, becauseAttempted) {
		t.Errorf("%s: want the page to leave the flag out as the attempt is spent:\n%s", path, body)
	}
}

// TestARetirementTheEngineMarksRefusedLeavesTheIncidentsSaleSpent: a
// retirement marked refused retired nothing, so the incident's sale stays
// attempted on every page as the operator tool reads it, and no later
// retirement, of the same sale or a later one, takes it back (ADR 0027, note
// of 2026-12-17, "a refused venue report is marked in the log"; ADR 0019,
// amended 2026-10-17, reading 4). An unmarked retirement still takes it back.
func TestARetirementTheEngineMarksRefusedLeavesTheIncidentsSaleSpent(t *testing.T) {
	for _, c := range []struct {
		name  string
		build func(*stream)
		add   bool
	}{
		{"unmarked", func(s *stream) {
			s.retiredUnsent("sale-1", "joint")
		}, true},
		{"marked refused", func(s *stream) {
			s.retiredUnsent("sale-1", "joint")
			s.markRetirement("sale-1", event.InputRefusedSchemaVersion)
		}, false},
		{"marked refused, then retired again", func(s *stream) {
			s.retiredUnsent("sale-1", "joint")
			s.markRetirement("sale-1", event.InputRefusedSchemaVersion)
			s.add(event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired-again:sale-1", day(2), event.OrderRetiredPayload{
				AccountID: "joint", ClientOrderID: "sale-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95,
				Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: day(2)})
		}, false},
		{"marked refused, then a later sale retired", func(s *stream) {
			s.retiredUnsent("sale-1", "joint")
			s.markRetirement("sale-1", event.InputRefusedSchemaVersion)
			s.salePlanned(1, "sale-2")
			s.tagged(degradedIncident)
			s.saleReleased(1, "sale-2", true)
			s.tagged(degradedIncident)
			s.retiredUnsent("sale-2", "joint")
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			c.build(s)
			s.rejectedTwice()
			if err := proposeSaleAttempted(t, s); (err == nil) != c.add {
				t.Fatalf("the operator tool answers %v, want accepted = %v", err, c.add)
			}
			envelopes, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			fromLog, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
			if err != nil {
				t.Fatal(err)
			}
			for path, alerts := range map[string][]report.Alert{"envelopes": envelopes, "journal": fromLog} {
				body := pageOn(t, alerts, "replan-withheld:")
				if c.add {
					if !strings.Contains(body, addsSaleAttempted) {
						t.Errorf("%s: want the page to add the flag the tool accepts:\n%s", path, body)
					}
					continue
				}
				checkSpent(t, path, body)
			}
		})
	}
}

// TestADamagedMarkBesideAnIncidentSalesRetirementRetiresNothing: a mark that
// does not read, or that says the engine counted the retirement and then
// failed, leaves the log's state unknown (journal.Refusals). The operator
// tool refuses the reading, the reporter refuses the journal, and the
// dashboard warns that the orders do not read, and none of them takes the
// attempt back (fail closed, AGENTS.md; docs/manual/alerts-and-dashboard.md).
func TestADamagedMarkBesideAnIncidentSalesRetirementRetiresNothing(t *testing.T) {
	for name, version := range map[string]uint32{
		"unreadable version": event.InputRefusedSchemaVersion + 7,
		"processing failure": event.InputProcessingFailedVersion,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.retiredUnsent("sale-1", "joint")
			s.markRetirement("sale-1", version)
			s.rejectedTwice()
			if _, err := restart.ReadEndState(toolEntries(s), "joint", "run.log"); err == nil {
				t.Error("the operator tool reads the attempt beside a damaged mark")
			}
			if _, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost"); err == nil {
				t.Error("the reporter reads a journal with a damaged mark")
			}
			envelopes, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			checkSpent(t, "envelopes", pageOn(t, envelopes, "replan-withheld:"))
			dashboard, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "boost")
			if err != nil {
				t.Fatal(err)
			}
			checkSpent(t, "dashboard", pageOn(t, dashboard, "replan-withheld:"))
			unreadable := pageOn(t, dashboard, "orders-unreadable@")
			if !strings.Contains(unreadable, "orderRef sale-1") {
				t.Errorf("the dashboard's warning leaves out the sale whose retirement it cannot read:\n%s", unreadable)
			}
			checkSpent(t, "dashboard warning", unreadable)
		})
	}
}
