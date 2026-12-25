package report_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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

// retiredAgain is a second retirement of client, recorded on day n, that no
// mark refuses.
func (s *stream) retiredAgain(n int, client string) {
	s.add(event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired-again:"+client, day(n), event.OrderRetiredPayload{
		AccountID: "joint", ClientOrderID: client, InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95,
		Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: day(n)})
}

// withPayload replaces the payload of the record with ID id by raw.
func (s *stream) withPayload(id string, raw []byte) {
	s.t.Helper()
	for i := range s.out {
		if s.out[i].ID == id {
			s.out[i].Payload, s.out[i].PayloadHash = raw, event.HashPayload(raw)
			return
		}
	}
	s.t.Fatalf("no record %s", id)
}

// toolAddsTheFlag is the operator tool's answer on the stream as a stopped
// run's log: whether it accepts -sale-attempted. A log the tool cannot read
// takes no flag at all, so a page on it must leave the flag out.
func toolAddsTheFlag(t *testing.T, s *stream) bool {
	t.Helper()
	end, err := restart.ReadEndState(toolEntries(s), "joint", "run.log")
	if err != nil {
		return false
	}
	_, err = restart.ProposeApproval(end, restart.ApprovalRequest{AccountID: "joint", PreviousLog: "run.log",
		PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64), ApprovedBy: "owner", ApprovedAt: day(5), SaleAttempted: true, StartingBook: true})
	if err != nil && !strings.Contains(err.Error(), "already records an attempt") {
		t.Fatalf("the approval is refused for another reason: %v", err)
	}
	return err == nil
}

// checkJournalPagesAgreeWithTool fails unless the reporter's and the
// dashboard's replan-withheld page give the flag advice the operator tool
// takes on the same log. A journal the reporter refuses has no page.
func checkJournalPagesAgreeWithTool(t *testing.T, s *stream) {
	t.Helper()
	add := toolAddsTheFlag(t, s)
	pages := map[string][]report.Alert{}
	if fromLog, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost"); err == nil {
		pages["journal"] = fromLog
	}
	dashboard, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "boost")
	if err != nil {
		t.Fatal(err)
	}
	pages["dashboard"] = dashboard
	for path, alerts := range pages {
		body := pageOn(t, alerts, "replan-withheld:")
		if add {
			if !strings.Contains(body, addsSaleAttempted) {
				t.Errorf("%s: the tool accepts the flag, want the page to add it:\n%s", path, body)
			}
			continue
		}
		checkSpent(t, path, body)
	}
}

// TestAMarkedRetirementWhoseOrderDoesNotReadTakesNothingBack: a marked
// retirement that is no JSON, or whose order ID is not a string, may be the
// attempt's, and the operator tool refuses the log at it, so no later
// retirement takes the attempt back on any page. One whose order ID is empty
// names no order, and the tool reads on (restart.ReadEndState; fail closed,
// AGENTS.md).
func TestAMarkedRetirementWhoseOrderDoesNotReadTakesNothingBack(t *testing.T) {
	for name, raw := range map[string]string{
		"no JSON":            `not json`,
		"order not a string": `{"account_id":"joint","client_order_id":7}`,
		"order empty":        `{"account_id":"joint","client_order_id":""}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.retiredUnsent("sale-1", "joint")
			s.withPayload("retired:sale-1", []byte(raw))
			s.markRetirement("sale-1", event.InputRefusedSchemaVersion)
			s.retiredAgain(2, "sale-1")
			s.rejectedTwice()
			if name != "order empty" && toolAddsTheFlag(t, s) {
				t.Fatal("setup: the tool reads the log")
			}
			checkJournalPagesAgreeWithTool(t, s)
			envelopes, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			if add := toolAddsTheFlag(t, s); add != strings.Contains(pageOn(t, envelopes, "replan-withheld:"), addsSaleAttempted) {
				t.Errorf("envelopes: the page disagrees with the tool, which accepts the flag = %v", add)
			}
		})
	}
}

// TestDamageBesideAnotherOrdersRetirementLeavesTheSalesOwnRetirementStanding:
// the operator tool refuses the log over a damaged mark only beside a record
// that may name an incident sale; beside another order's retirement it reads
// on and applies the sale's own retirement. The reporter's and the
// dashboard's pages follow it, and the dashboard still warns that the orders
// do not read (journal.Refusals; ADR 0027, note of 2026-12-17).
func TestDamageBesideAnotherOrdersRetirementLeavesTheSalesOwnRetirementStanding(t *testing.T) {
	for name, version := range map[string]uint32{
		"unreadable version": event.InputRefusedSchemaVersion + 7,
		"processing failure": event.InputProcessingFailedVersion,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.retiredUnsent("tw-other", "joint")
			s.markRetirement("tw-other", version)
			s.retiredUnsent("sale-1", "joint")
			s.rejectedTwice()
			if !toolAddsTheFlag(t, s) {
				t.Fatal("setup: the tool does not read past the damage")
			}
			checkJournalPagesAgreeWithTool(t, s)
			dashboard, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "boost")
			if err != nil {
				t.Fatal(err)
			}
			pageOn(t, dashboard, "orders-unreadable@")
		})
	}
}

// TestARetirementMarkedRefusedBeforeItsSaleWasPlannedStillHoldsTheOrder: the
// engine refuses, and marks, a retirement of an order it has not planned. If
// the incident's sale then takes that order ID, no later retirement of it
// takes the attempt back, nor does a later sale's, as the operator tool
// reads it (restart.ReadEndState; ADR 0027, note of 2026-12-17).
func TestARetirementMarkedRefusedBeforeItsSaleWasPlannedStillHoldsTheOrder(t *testing.T) {
	for name, later := range map[string]func(*stream){
		"retired again": func(s *stream) { s.retiredAgain(2, "sale-1") },
		"retired again, then a later sale retired": func(s *stream) {
			s.retiredAgain(2, "sale-1")
			s.salePlanned(2, "sale-2")
			s.tagged(degradedIncident)
			s.saleReleased(2, "sale-2", true)
			s.tagged(degradedIncident)
			s.retiredUnsent("sale-2", "joint")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.retiredUnsent("sale-1", "joint")
			s.markRetirement("sale-1", event.InputRefusedSchemaVersion)
			s.incidentSaleReleased(degradedIncident)
			later(s)
			s.rejectedTwice()
			if toolAddsTheFlag(t, s) {
				t.Fatal("setup: the tool takes the attempt back")
			}
			checkJournalPagesAgreeWithTool(t, s)
			envelopes, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			checkSpent(t, "envelopes", pageOn(t, envelopes, "replan-withheld:"))
		})
	}
}

// TestAMarkTheToolCannotPlaceRefusesTheSalesRetirement: a mark naming the
// sale's retirement from outside its group, or naming no input readably,
// makes the operator tool refuse the log, so the retirement takes nothing
// back on the reporter's or the dashboard's page (restart.MisplacedRefusalMarks;
// fail closed, AGENTS.md).
func TestAMarkTheToolCannotPlaceRefusesTheSalesRetirement(t *testing.T) {
	for name, mark := range map[string]any{
		"outside its group": event.InputRefusedPayload{InputID: "retired:sale-1", InputType: event.OrderRetiredEventType, Reason: "late"},
		"no input ID":       map[string]string{"input_type": event.OrderRetiredEventType, "reason": "lost"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.retiredUnsent("sale-1", "joint")
			s.retiredUnsent("tw-other", "joint")
			s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:stray", day(1), mark)
			s.rejectedTwice()
			if toolAddsTheFlag(t, s) {
				t.Fatal("setup: the tool reads the log")
			}
			checkJournalPagesAgreeWithTool(t, s)
		})
	}
}

// laterSale is the incident's sale client, planned and released on day n.
func (s *stream) laterSale(n int, client string) {
	s.salePlanned(n, client)
	s.tagged(degradedIncident)
	s.saleReleased(n, client, true)
	s.tagged(degradedIncident)
}

// TestAnUnmarkedRetirementTheToolRefusesSpendsTheAttemptPastALaterSale: an
// unmarked retirement of the incident's sale that the engine's own rule
// refuses (targetweight.RetirementVerdict) retired nothing, and rules 1.41.0
// and earlier could still plan a later sale after it. The operator tool then
// holds the attempt spent by the earlier sale, whatever becomes of the later
// one (restart.ReadEndState, countPassed), so no page says to add
// -sale-attempted once the later sale is retired. The same holds for a
// refused retirement of an earlier sale than the latest one planned (ADR
// 0019, amended 2026-10-15; fail closed, AGENTS.md).
func TestAnUnmarkedRetirementTheToolRefusesSpendsTheAttemptPastALaterSale(t *testing.T) {
	for name, refused := range map[string]func(*stream){
		"acknowledged": func(s *stream) {
			s.lifecycle(0, "life:sub", "sale-1", event.OrderLifecycleStatusSubmitted)
			s.retiredUnsent("sale-1", "joint")
		},
		"filled": func(s *stream) {
			s.twFill(0, "fill:a", "sale-1", 5)
			s.retiredUnsent("sale-1", "joint")
		},
		"an earlier sale's, acknowledged": func(s *stream) {
			s.laterSale(0, "sale-0b")
			s.lifecycle(0, "life:sub", "sale-1", event.OrderLifecycleStatusSubmitted)
			s.retiredUnsent("sale-1", "joint")
		},
		"an earlier sale's, marked refused": func(s *stream) {
			s.laterSale(0, "sale-0b")
			s.retiredUnsent("sale-1", "joint")
			s.markRetirement("sale-1", event.InputRefusedSchemaVersion)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			refused(s)
			s.salePlanned(1, "sale-2")
			s.tagged(degradedIncident)
			s.saleReleased(1, "sale-2", true)
			s.tagged(degradedIncident)
			s.retiredUnsent("sale-2", "joint")
			s.rejectedTwice()
			checkToolAttempted(t, s, true)
			checkJournalPagesAgreeWithTool(t, s)
			envelopes, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			checkSpent(t, "envelopes", pageOn(t, envelopes, "replan-withheld:"))
		})
	}
}

// checkToolAttempted fails the test unless the operator tool reads the
// stream as a stopped run's log and holds the incident's sale attempted =
// want: a log the tool cannot read is a broken setup, not an answer.
func checkToolAttempted(t *testing.T, s *stream, want bool, settlements ...event.NeverSentSettlement) {
	t.Helper()
	end, err := restart.ReadEndState(toolEntries(s), "joint", "run.log", settlements...)
	if err != nil {
		t.Fatalf("setup: the tool does not read the log: %v", err)
	}
	if end.SaleAttempted != want {
		t.Fatalf("setup: the tool holds the sale attempted = %v, want %v", end.SaleAttempted, want)
	}
}

// TestASaleSpentByAnEarlierSaleIsNotTakenBackByASettlement: once a sale
// planned after a refused retirement leaves the attempt spent by the earlier
// sale, the adapter's settlement of the later sale as never sent retires that
// sale but does not take the attempt back, so operator approve refuses
// -sale-attempted even with -never-sent, and no page offers it
// (restart.ReadEndState, retireSale; ADR 0019, amended 2026-10-15).
func TestASaleSpentByAnEarlierSaleIsNotTakenBackByASettlement(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.lifecycle(0, "life:sub", "sale-1", event.OrderLifecycleStatusSubmitted)
	s.retiredUnsent("sale-1", "joint")
	s.laterSale(1, "sale-2")
	s.rejectedTwice()
	settled := event.NeverSentSettlement{Log: "run.log", Run: "configuration@2024-01-02T20:00:00Z", InputID: "retired:sale-1", Evidence: event.NeverSentUnmarked,
		Retirement: event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "sale-2", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95,
			Reason: event.OrderRetiredByOwnerReason, Detail: "the run ended first", RetiredBy: "owner", RetiredAt: day(2)}}
	checkToolAttempted(t, s, true, settled)
	if err := proposeSaleAttempted(t, s, settled); err == nil {
		t.Fatal("setup: the tool accepts the flag with the later sale settled")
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
		checkSpent(t, path, body)
		if strings.Contains(body, "add -sale-attempted after all") {
			t.Errorf("%s: the page offers the flag with -never-sent, which the tool refuses:\n%s", path, body)
		}
	}
}

// TestARefusedRetirementLaterAppliedLeavesNothingSpent: a retirement of the
// incident's sale refused only for naming another account retired nothing,
// but a later one the engine applies retires the sale, so a sale planned
// after it spends nothing for it, and the pages take the flag where the
// operator tool does (restart.ReadEndState, countPassed;
// targetweight.RetirementVerdict).
func TestARefusedRetirementLaterAppliedLeavesNothingSpent(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.retiredUnsent("sale-1", "other")
	s.retiredAgain(1, "sale-1")
	s.laterSale(2, "sale-2")
	s.add(event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:sale-2", day(2), event.OrderRetiredPayload{
		AccountID: "joint", ClientOrderID: "sale-2", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95,
		Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: day(2)})
	s.rejectedTwice()
	checkToolAttempted(t, s, false)
	checkJournalPagesAgreeWithTool(t, s)
	envelopes, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pageOn(t, envelopes, "replan-withheld:"), addsSaleAttempted) {
		t.Error("envelopes: the tool accepts the flag, want the page to add it")
	}
}

// unreadableListing is a broker snapshot of the joint account on day n whose
// open-order listing is declared unreadable, so it may list any order
// released before it without identifying it.
func (s *stream) unreadableListing(n int) {
	s.add(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, fmt.Sprintf("broker:unreadable:%d", n), day(n).Add(time.Hour),
		json.RawMessage(`{"account_id":"joint","open_orders":null}`))
}

// TestAdviceAfterAmbiguousListing: once a listing that could name the
// incident's released sale without identifying it follows the release, the
// operator tool refuses approval from the log (restart.ReadEndState), so no
// later page tells the owner to add or leave out -sale-attempted, offers
// -never-sent, promises the tool carries the attempt, or gives the approval
// command; it warns that approval from this history is blocked and keeps the
// stop and containment steps (ADR 0019, amended 2026-10-17, reading 4;
// docs/manual/states-and-kill-switch.md, "Selling by hand safely", step 6).
// A retirement after the listing does not free the attempt for advice.
func TestAdviceAfterAmbiguousListing(t *testing.T) {
	for name, after := range map[string]func(*stream){
		"listing alone":                func(*stream) {},
		"listing then retirement":      func(s *stream) { s.retiredUnsent("sale-1", "joint") },
		"listing then a clear listing": func(s *stream) { s.snapshot(1, 1000, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.unreadableListing(1)
			after(s)
			s.rejectedTwice()
			if toolAddsTheFlag(t, s) {
				t.Fatal("setup: the tool accepts the flag on this log")
			}
			pages := map[string][]report.Alert{}
			fromLog, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			pages["envelopes"] = fromLog
			fromJournal, _, err := report.JournalAlerts(s.out, entriesOf(s), "boost")
			if err != nil {
				t.Fatalf("journal: %v", err)
			}
			pages["journal"] = fromJournal
			for path, alerts := range pages {
				body := pageOn(t, alerts, "replan-withheld:")
				for _, unsafe := range []string{"-sale-attempted", "-never-sent", "carries it", "operator approve", "-clear-incident"} {
					if strings.Contains(body, unsafe) {
						t.Errorf("%s: the page says %q on a blocked history:\n%s", path, unsafe, body)
					}
				}
				for _, want := range []string{"Approval from this history is blocked", "Treat the attempt as spent", "sudo systemctl stop ti-adapter-boost", "check IBKR orders and executions"} {
					if !strings.Contains(body, want) {
						t.Errorf("%s: the page lacks %q:\n%s", path, want, body)
					}
				}
			}
		})
	}
}

// TestAdviceWithoutAmbiguousListingIsUnchanged: the clean control. With no
// listing after the release, the page still gives the ordinary spent advice
// and the approval command.
func TestAdviceWithoutAmbiguousListingIsUnchanged(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.snapshot(1, 1000, 0)
	s.rejectedTwice()
	alerts, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	body := pageOn(t, alerts, "replan-withheld:")
	checkSpent(t, "envelopes", body)
	if strings.Contains(body, "Approval from this history is blocked") || !strings.Contains(body, "operator approve") {
		t.Errorf("a clean history gets the blocked warning:\n%s", body)
	}
}

// TestAnAlarmsSalePageAfterAnAmbiguousListingWarns: a page about another
// sale, the margin alarm's, after the incident's sale was released and a
// listing that could name it followed, keeps its own sale's steps but gives
// no approval command or flag advice: the operator tool refuses approval
// from the whole log (ADR 0019, amended 2026-10-17, reading 4). Without the
// listing the page keeps the ordinary non-incident advice.
func TestAnAlarmsSalePageAfterAnAmbiguousListingWarns(t *testing.T) {
	for _, ambiguous := range []bool{true, false} {
		s := newStream(t)
		s.degraded(degradedIncident, "SPY")
		s.incidentSaleReleased(degradedIncident)
		if ambiguous {
			s.unreadableListing(1)
		} else {
			s.snapshot(1, 1000, 0)
		}
		s.saleWithheld(2, "sale-a", event.SaleWithheldNotPositive)
		alerts, err := report.Alerts(s.out, "boost")
		if err != nil {
			t.Fatal(err)
		}
		var body string
		for _, a := range alerts {
			if strings.Contains(a.Body, "sale-a") && strings.Contains(a.Body, "Before you sell anything by hand") {
				body = a.Body
			}
		}
		if body == "" {
			t.Fatalf("ambiguous %v: no hand-sale page for sale-a in %+v", ambiguous, alerts)
		}
		blocked := strings.Contains(body, "Approval from this history is blocked")
		if ambiguous && (!blocked || strings.Contains(body, "operator approve") || strings.Contains(body, "-sale-attempted")) {
			t.Errorf("after the listing: want the blocked warning and no approval step:\n%s", body)
		}
		if !ambiguous && (blocked || !strings.Contains(body, "this is not an incident's sale")) {
			t.Errorf("clean control: want the ordinary non-incident advice:\n%s", body)
		}
	}
}

// stopFirst is the fixed check that opens each phone instruction a blocked
// history can reach: the phone shows the title and that one sentence, never
// the page's body, so it cannot say whether the page warns that approval is
// blocked, and it sends the owner to the full alert, stopped, first (fail
// closed, AGENTS.md; ADR 0019, amended 2026-10-17, reading 4).
const stopFirst = "Read the full alert before acting: if it says approval from this history is blocked, or you cannot read it, keep the adapter and engine stopped and raise it"

// TestPhoneInstructionsStopForAPersonBeforeAnySale: the stopped-rejection,
// refused and withheld sale pages can carry the blocked-history warning, so
// their one-line what-to-do opens with the fixed check, never a condition on
// a body the phone does not show, and says nothing of a sale or a fresh run
// before it.
func TestPhoneInstructionsStopForAPersonBeforeAnySale(t *testing.T) {
	for _, title := range []string{
		"joint: order b-3 rejected: another rejection while Boost's buys are stopped (1st since the stop)",
		"joint: sale back to 98% refused, sell by hand (SPY)",
		"joint: sale of SPY withheld, sell by hand (broker-values-unreadable)",
		"joint: sale of SPY withheld, sell by hand (unknown-working-sell)",
		"joint: sale of SPY withheld, sell by hand (non-positive-broker-values)",
	} {
		got := report.WhatToDo(title)
		if !strings.HasPrefix(got, stopFirst) {
			t.Errorf("%s: the instruction does not open with the fixed check: %q", title, got)
		}
		if strings.Contains(got, "if the page says") {
			t.Errorf("%s: the instruction is conditional on a body the phone never shows: %q", title, got)
		}
	}
}

// TestPhoneHandSaleChecksExecutionsAfterCancelling: after cancelling, the
// refused and unreadable-values pages' one line checks IBKR's executions by
// orderRef and the holding again, sells only what is still above 98%, and
// keeps both stopped if they cannot be checked: an automatic order can fill while
// its cancellation is pending (docs/manual/states-and-kill-switch.md,
// "Selling by hand safely", step 5).
func TestPhoneHandSaleChecksExecutionsAfterCancelling(t *testing.T) {
	for _, title := range []string{
		"joint: sale back to 98% refused, sell by hand (SPY)",
		"joint: sale of SPY withheld, sell by hand (broker-values-unreadable)",
	} {
		got := report.WhatToDo(title)
		confirm, check, sell := strings.Index(got, "confirm none is open"), strings.Index(got, "check IBKR's executions by orderRef and the holding again"), strings.Index(got, "only what still holds the account over 98%")
		if confirm < 0 || check < confirm || sell < check || !strings.Contains(got, "if you cannot check them, keep both stopped and raise it") {
			t.Errorf("%s: want cancel, then the executions check, then the sale of what is still above 98%%, and none unchecked: %q", title, got)
		}
	}
}

// TestUnreadSnapshotPhoneWarnsOfABlockedApproval: an unreadable broker
// snapshot record can be the listing that blocks approval from the log
// (restart.ReadEndState), and the engine can stop at it with no later page,
// so its one line warns of that before it points to a fresh run.
func TestUnreadSnapshotPhoneWarnsOfABlockedApproval(t *testing.T) {
	got := report.WhatToDo("joint: broker snapshot record could not be read")
	warn, fresh := strings.Index(got, unreadBlockedWarning), strings.Index(got, "after an approved fresh run")
	if warn < 0 || fresh < warn {
		t.Errorf("the instruction does not warn of a blocked approval before the fresh run: %q", got)
	}
}

// unreadBlockedWarning is the unread snapshot record's fixed warning.
const unreadBlockedWarning = "if a sale of the program's went out before this record, approval from this log may be blocked, so keep the adapter and engine stopped and check IBKR orders and executions by orderRef first"

// TestUnreadSnapshotPageWarnsOfABlockedApproval: the unread record's page,
// public text too, warns before its settling steps that approval from the
// log may be blocked, even when the log ends at that record.
func TestUnreadSnapshotPageWarnsOfABlockedApproval(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.unreadableListing(1)
	alerts, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range alerts {
		if a.Kind != report.KindSnapshotRecordUnread {
			continue
		}
		for name, text := range map[string]string{"private": a.Body, "public": a.PublicBody} {
			warn, fresh := strings.Index(text, "If a sale of the program's went out before this record, approval from this log may be blocked: keep the adapter and engine stopped and check IBKR orders and executions by orderRef first"), strings.Index(text, "approved a fresh run")
			if warn < 0 || fresh < warn {
				t.Errorf("%s: the page does not warn of a blocked approval before the fresh run:\n%s", name, text)
			}
		}
		return
	}
	t.Fatalf("no unread snapshot page in %+v", alerts)
}

// TestBlockedHandSaleStepsCheckExecutionsBeforeAnySale: on a blocked
// history the steps warn and check IBKR by orderRef before cancelling, and
// after cancelling check executions and the holding again before any sale,
// selling nothing unchecked (docs/manual/states-and-kill-switch.md, "Selling
// by hand safely", step 5).
func TestBlockedHandSaleStepsCheckExecutionsBeforeAnySale(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.unreadableListing(1)
	s.rejectedTwice()
	alerts, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	body := pageOn(t, alerts, "replan-withheld:")
	blocked, cancel := strings.Index(body, "Approval from this history is blocked"), strings.Index(body, "Then cancel every open order")
	recheck, sell := strings.Index(body, "check IBKR's executions by orderRef and the holding again"), strings.Index(body, "only then sell")
	if blocked < 0 || cancel < blocked || recheck < cancel || sell < recheck || !strings.Contains(body, "do not sell if you cannot check them") {
		t.Errorf("want the blocked warning, then cancel, then the executions check, then the sale:\n%s", body)
	}
}

// TestUnknownInstanceKeepsTheBlockedWarning: a copied journal read with no
// instance still gets the blocked-history warning and the orderRef check,
// which need no deployment units.
func TestUnknownInstanceKeepsTheBlockedWarning(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.unreadableListing(1)
	s.rejectedTwice()
	alerts, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "")
	if err != nil {
		t.Fatal(err)
	}
	body := pageOn(t, alerts, "replan-withheld:")
	for _, want := range []string{"instance unknown", "Approval from this history is blocked", "check IBKR orders and executions by orderRef"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q:\n%s", want, body)
		}
	}
}

// TestRetiredPhoneInstructionFitsEveryAccount: the retired-order line goes
// out on Boost and IRA notices alike, so it must not say only Boost's case.
func TestRetiredPhoneInstructionFitsEveryAccount(t *testing.T) {
	got := report.WhatToDo("ira: order m-1 retired (session over)")
	if strings.Contains(got, "a Boost retirement") || !strings.Contains(got, "unless the notice says no venue received it") {
		t.Errorf("the retired instruction is not true for both accounts: %q", got)
	}
}

// TestBlockedSalePagesLeadWithTheOrderRefCheck: on a blocked history an
// earlier sale of the incident may have filled, so the refused and withheld
// sale pages open their advice with the orderRef check of the steps below,
// never with a sale now; a clean history keeps its sale wording (ADR 0019,
// amended 2026-10-17, reading 4; docs/manual/states-and-kill-switch.md,
// "Selling by hand safely", step 5).
func TestBlockedSalePagesLeadWithTheOrderRefCheck(t *testing.T) {
	const lead = "check IBKR by orderRef first (steps below)"
	for name, c := range map[string]struct {
		key, sellNow string
		page         func(*stream)
	}{
		"refused": {"sale-refused:", "sell back to 98% by hand", func(s *stream) {
			s.salePlanned(2, "sale-a")
			s.saleRefused(2, "sale-a", event.RefusedBrokerHolding)
		}},
		"withheld": {"sale-by-hand:", "act by hand at IBKR now", func(s *stream) {
			s.saleWithheld(2, "sale-a", event.SaleWithheldUnreadable)
		}},
	} {
		for _, blocked := range []bool{true, false} {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			if blocked {
				s.unreadableListing(1)
			} else {
				s.snapshot(1, 1000, 0)
			}
			c.page(s)
			alerts, err := report.Alerts(s.out, "boost")
			if err != nil {
				t.Fatal(err)
			}
			body := pageOn(t, alerts, c.key)
			if blocked && (!strings.Contains(body, lead) || strings.Contains(body, c.sellNow) || strings.Index(body, lead) > strings.Index(body, "Approval from this history is blocked")) {
				t.Errorf("%s, blocked: want the orderRef check ahead of the steps and no sale now:\n%s", name, body)
			}
			if !blocked && (strings.Contains(body, lead) || !strings.Contains(body, c.sellNow)) {
				t.Errorf("%s, clean: want the ordinary sale wording:\n%s", name, body)
			}
		}
	}
}

// TestPhoneHandSaleKeepsBothStoppedWhenUnchecked: with a fill of unknown
// size the fresh run's book is unknown, so the refused and unreadable-values
// pages' one line keeps the adapter and engine stopped and raises it when
// the executions cannot be checked, and gives no fresh-run advice
// (docs/manual/states-and-kill-switch.md, "Selling by hand safely", step 5).
func TestPhoneHandSaleKeepsBothStoppedWhenUnchecked(t *testing.T) {
	for _, title := range []string{
		"joint: sale back to 98% refused, sell by hand (SPY)",
		"joint: sale of SPY withheld, sell by hand (broker-values-unreadable)",
	} {
		got := report.WhatToDo(title)
		if !strings.Contains(got, "if you cannot check them, keep both stopped and raise it") || strings.Contains(got, "fresh run") {
			t.Errorf("%s: want both kept stopped when unchecked and no fresh run: %q", title, got)
		}
	}
}
