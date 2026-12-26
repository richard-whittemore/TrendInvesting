package report_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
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
		json.RawMessage(`{"account_id":"joint","unreadable":["open-orders"],"open_orders":null}`))
}

// listing is a broker snapshot of the joint account on day n, under id and
// at version, holding raw byte for byte, which need not be JSON.
func (s *stream) listing(n int, id string, version uint32, raw string) {
	s.add(event.BrokerSnapshotEventType, version, id, day(n).Add(time.Hour), json.RawMessage(`{}`))
	s.withPayload(id, []byte(raw))
}

// markInput is the engine's refusal mark beside input id of type inputType.
func (s *stream) markInput(n int, id, inputType string) {
	s.add(event.InputRefusedEventType, event.InputRefusedSchemaVersion, "input-refused:"+id, day(n),
		event.InputRefusedPayload{InputID: id, InputType: inputType, Reason: markedReason})
}

// blockedTail closes both refusals: the history may hold a sale that reached
// IBKR, so the owner checks the earlier sales refs by orderRef and raises it
// (ADR 0019, amended 2026-10-17, reading 4; docs/manual/restart.md, "A
// listing that could name the sale").
func blockedTail(refs string) string {
	return "An earlier sale may have reached IBKR, so treat the attempt as spent: approval from this history is blocked. Keep the adapter and engine stopped, check IBKR open orders and executions by orderRef for " + refs + ", and raise it (docs/manual/restart.md, \"A listing that could name the sale\"). Do not resume the stopped run: a resumed engine hands the adapter any order it had released but never sent, and the adapter sends it."
}

// refusal is the whole of the hand-sale steps on a blocked history, for
// Boost's units or, with instance "", for an unknown instance.
func refusal(instance, refs string) string {
	if instance == "" {
		return "instance unknown: run the reporter for the account to get the exact units. Follow the reporter's instructions to stop the account's adapter, then its engine, and confirm the stops succeeded. " + blockedTail(refs)
	}
	return "Stop the adapter, then the engine: sudo systemctl stop ti-adapter-boost, then sudo systemctl stop ti-engine@boost (two commands, so a failed adapter stop ends the procedure before the engine is stopped); if the first fails, stop there and read journalctl -u ti-adapter-boost before going on. The kill switch is not enough, because it does not stop the sale back to 98%. " + blockedTail(refs)
}

// salePending is the tail of a blocked history's page on which the program's
// own protective sale may still go out: no stop, no sale by hand.
func salePending(refs string) string {
	return "If the sale is withheld, do not sell by hand: approval from this history is blocked. Check IBKR open orders and executions by orderRef for " + refs + ", and raise it (docs/manual/restart.md, \"A listing that could name the sale\")."
}

// blockedLeadIn opens the advice of a refusal page on a blocked history.
const blockedLeadIn = "an earlier sale may have filled, so check IBKR by orderRef first (steps below)"

// invitations are the program's words that invite a sale, cancel, settle,
// carry, approval or fresh-run step. None may come before a blocked
// history's tail. The fixtures' recorded details are neutral, so the sweep
// is over the program's fixed wording.
var invitations = map[string]*regexp.Regexp{
	"P1":  regexp.MustCompile(`(?i)by hand`),
	"P2":  regexp.MustCompile(`(?i)hand sale`),
	"P3":  regexp.MustCompile(`(?i)sell nothing`),
	"P4":  regexp.MustCompile(`(?i)recalculate`),
	"P5":  regexp.MustCompile(`(?i)\bsell back to 98%`),
	"P6":  regexp.MustCompile(`(?i)then sell`),
	"P7":  regexp.MustCompile(`(?i)cancel (every|or settle|anything)`),
	"P8":  regexp.MustCompile(`(?i)settle`),
	"P9":  regexp.MustCompile(`(?i)approve`),
	"P10": regexp.MustCompile(`(?i)-(positions|cash|currency|sale-attempted|never-sent|clear-incident)\b`),
	"P11": regexp.MustCompile(`(?i)start the adapter`),
	"P12": regexp.MustCompile(`(?i)beside your sale`),
}

// invited names each invitation text matches.
func invited(text string) []string {
	var out []string
	for name, p := range invitations {
		if p.MatchString(text) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// checkOnlyTail fails unless body ends with tail, compared whole, and the
// text before it invites nothing.
func checkOnlyTail(t *testing.T, path, body, tail string) {
	t.Helper()
	prefix, ok := strings.CutSuffix(body, tail)
	if !ok {
		t.Errorf("%s: the page does not end with its tail\n%s\nwant the tail\n%s", path, body, tail)
		return
	}
	if names := invited(prefix); len(names) > 0 {
		t.Errorf("%s: before its tail the page invites a step (%v):\n%s", path, names, body)
	}
}

// outcomeSegments are the sale paragraphs a journal warning appends, each
// opening " For the automatic sale back to 98%".
func outcomeSegments(body string) []string {
	parts := strings.Split(body, " For the automatic sale back to 98%")
	return parts[1:]
}

// readers are the page lists for instance: the envelope reader, the
// reporter's journal reader and the dashboard's. With no instance the
// envelope list is the dashboard's and the reporter's is left out, as the
// reporter always knows its instance.
func readers(t *testing.T, s *stream, instance string, paths ...string) map[string][]report.Alert {
	t.Helper()
	out := map[string][]report.Alert{}
	for _, path := range paths {
		var alerts []report.Alert
		var err error
		switch {
		case path == "envelopes" && instance == "":
			alerts, err = report.AlertsForDashboard(s.out, "")
		case path == "envelopes":
			alerts, err = report.Alerts(s.out, instance)
		case path == "journal" && instance == "":
			continue
		case path == "journal":
			alerts, _, err = report.JournalAlerts(s.out, entriesOf(s), instance)
		case path == "dashboard":
			alerts, err = report.JournalAlertsForDashboard(s.out, entriesOf(s), instance)
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		out[path] = alerts
	}
	return out
}

var allPaths = []string{"envelopes", "journal", "dashboard"}

// salePage is one page that gives sale advice: the prefix of its key, the
// readers that raise it, whether its blocked tail is the refusal (or the
// sale-pending tail), and the records that raise it.
type salePage struct {
	key     string
	paths   []string
	refuses bool
	add     func(*stream)
}

// waitingAlarm is an urgent alarm judged from a margin reading whose sale was
// withheld as stale, so the page says it waits.
func (s *stream) waitingAlarm(n int) {
	s.add(event.MarginReadingEventType, event.MarginReadingSchemaVersion, "broker:w", day(n),
		event.MarginReadingPayload{AccountID: "joint", AsOf: day(n), Currency: "USD", NetLiquidation: 4000, ExcessLiquidity: 400})
	s.marginAlarm(n, "w", event.MarginAlarmUrgent)
	s.caused("broker:w")
	s.saleWithheld(n, "sale-w", event.SaleWithheldStaleBrokerSnapshot)
	s.caused("broker:w")
}

// rejectedWhileStopped is a decision recording a rejection after the stop.
func (s *stream) rejectedWhileStopped() {
	s.add(event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:stopped", day(0),
		event.TargetsDecidedPayload{AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: day(0), SessionPeriodEnd: day(0),
			Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}},
			Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100, VenueRejections: 2, RejectionsWhileStopped: 1,
				RejectedInARow:       []event.BoostRejectedOrder{{ClientOrderID: "tw-6"}, {ClientOrderID: "tw-7"}},
				RejectedWhileStopped: []event.BoostReplan{{Cause: event.ReplanCauseRejected, ClientOrderID: "tw-8", Released: 6}}}})
}

// failedSale is the alarm's sale sale-a, planned and released on day n and
// cancelled by IBKR with nothing filled.
func (s *stream) failedSale(n int) {
	s.salePlanned(n, "sale-a")
	s.saleReleased(n, "sale-a", true)
	s.lifecycle(n, "life:a", "sale-a", event.OrderLifecycleStatusCanceled)
}

// salePages are every page that gives sale advice on a blocked history
// (docs/manual/states-and-kill-switch.md, "Selling by hand safely").
var salePages = map[string]salePage{
	"refused": {"sale-refused:", allPaths, true, func(s *stream) {
		s.salePlanned(2, "sale-a")
		s.saleRefused(2, "sale-a", event.RefusedBrokerHolding)
	}},
	"withheld, values unreadable": {"sale-by-hand:", allPaths, true, func(s *stream) {
		s.saleWithheld(2, "sale-a", event.SaleWithheldUnreadable)
	}},
	"withheld, unknown working sell": {"sale-by-hand:", allPaths, true, func(s *stream) {
		s.saleWithheld(2, "sale-a", event.SaleWithheldUnknownWorkingSell)
	}},
	"failed": {"sale-failed:", allPaths, true, func(s *stream) { s.failedSale(2) }},
	"unread report": {"venue-report-unread:", []string{"journal", "dashboard"}, true, func(s *stream) {
		s.twFill(2, "fill:x", "sale-1", 5)
		s.markInput(2, "fill:x", event.FillEventType)
	}},
	"withheld, not positive": {"sale-by-hand:", allPaths, false, func(s *stream) {
		s.saleWithheld(2, "sale-a", event.SaleWithheldNotPositive)
	}},
	"stale": {"missing-data:sale-withheld:", allPaths, false, func(s *stream) { s.staleSaleWithheld(2, "sale-a", true) }},
	"failed, end marked": {"sale-failed:", []string{"envelopes"}, false, func(s *stream) {
		s.failedSale(2)
		s.markInput(2, "life:a", event.OrderLifecycleEventType)
	}},
	"urgent alarm":          {"margin-alarm:", allPaths, false, func(s *stream) { s.marginAlarm(2, "u", event.MarginAlarmUrgent) }},
	"urgent alarm, waiting": {"margin-alarm:", allPaths, false, func(s *stream) { s.waitingAlarm(2) }},
	"rejection":             {"replan-withheld:", allPaths, false, func(s *stream) { s.rejectedTwice() }},
	"rejection while stopped": {"rejected-while-stopped:", allPaths, false, func(s *stream) {
		s.rejectedWhileStopped()
	}},
}

// blockedHistory is the incident's sale sale-1 released, then a listing that
// could name it.
func blockedHistory(t *testing.T) *stream {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.unreadableListing(1)
	return s
}

// tailOf is the tail page c must end with on a blocked history.
func tailOf(c salePage, instance, refs string) string {
	if c.refuses {
		return refusal(instance, refs)
	}
	return salePending(refs)
}

// TestEveryBlockedSalePageGivesOnlyItsTail: once a listing that could name
// the incident's released sale without identifying it follows the release,
// the operator tool refuses approval from the log, so every later page that
// gives sale advice ends with its fixed tail and invites no sale, cancel,
// settle, carry, approval or fresh-run step before it: the refusal where the
// program will not make the sale, and the sale-pending tail, with no stop,
// where its own protective sale may still go out (ADR 0019, amended
// 2026-10-17, reading 4; docs/manual/restart.md, "A listing that could name
// the sale"; fail closed, AGENTS.md). Each reader is read by key.
func TestEveryBlockedSalePageGivesOnlyItsTail(t *testing.T) {
	for name, c := range salePages {
		for _, instance := range []string{"boost", ""} {
			t.Run(name+"/"+instance, func(t *testing.T) {
				s := blockedHistory(t)
				c.add(s)
				if toolAddsTheFlag(t, s) {
					t.Fatal("setup: the tool reads the log")
				}
				for path, alerts := range readers(t, s, instance, c.paths...) {
					body := pageOn(t, alerts, c.key)
					if c.key == "venue-report-unread:" {
						segments := outcomeSegments(body)
						if len(segments) != 1 {
							t.Fatalf("%s: %d sale paragraphs, want one:\n%s", path, len(segments), body)
						}
						body = segments[0]
					}
					checkOnlyTail(t, path, body, tailOf(c, instance, "sale-1"))
				}
			})
		}
	}
}

// TestBlockedHandSaleStepsAreOnlyTheRefusal: on a blocked history the
// hand-sale steps are the refusal alone: stop the adapter, then the engine,
// keep both stopped, check IBKR by orderRef for the earlier sale, and raise
// it, with no cancel step before the check (ADR 0019, amended 2026-10-17,
// reading 4; docs/manual/states-and-kill-switch.md, "Selling by hand safely").
func TestBlockedHandSaleStepsAreOnlyTheRefusal(t *testing.T) {
	s := blockedHistory(t)
	salePages["refused"].add(s)
	for path, alerts := range readers(t, s, "boost", allPaths...) {
		body := pageOn(t, alerts, "sale-refused:")
		if !strings.HasSuffix(body, refusal("boost", "sale-1")) {
			t.Errorf("%s: the steps are not the refusal:\n%s", path, body)
		}
		if strings.Contains(strings.ToLower(body), "cancel") {
			t.Errorf("%s: the page gives a cancel step on a blocked history:\n%s", path, body)
		}
	}
}

// TestUnknownInstanceKeepsTheRefusal: a journal read with no known instance
// still gets the refusal and the orderRef check, which need no unit names,
// and no unit command (ADR 0019, "Alerting").
func TestUnknownInstanceKeepsTheRefusal(t *testing.T) {
	s := blockedHistory(t)
	salePages["refused"].add(s)
	for path, alerts := range readers(t, s, "", "envelopes", "dashboard") {
		body := pageOn(t, alerts, "sale-refused:")
		checkOnlyTail(t, path, body, refusal("", "sale-1"))
		if strings.Contains(body, "systemctl") {
			t.Errorf("%s: the page names a unit command for an unknown instance:\n%s", path, body)
		}
	}
}

// TestBlockedRejectionPagesCloseWithoutApproval: the two rejection pages say
// the program's sells still go, so on a blocked history they give no stop
// and no approval: they say to find and fix the rejections, that no fresh run
// can start from this log, and end with the sale-pending tail (ADR 0026,
// point 2, "Boost", amended 2026-10-18, and point 4; ADR 0019, amended
// 2026-10-17, reading 4).
func TestBlockedRejectionPagesCloseWithoutApproval(t *testing.T) {
	for name, key := range map[string]string{"rejection": "replan-withheld:", "rejection while stopped": "rejected-while-stopped:"} {
		s := blockedHistory(t)
		salePages[name].add(s)
		for path, alerts := range readers(t, s, "boost", allPaths...) {
			body := pageOn(t, alerts, key)
			checkOnlyTail(t, name+"/"+path, body, salePending("sale-1"))
			until, none := strings.Index(body, "until you start a fresh run"), strings.Index(body, "No fresh run can start from this log. ")
			if until < 0 || none < until || !strings.Contains(body, "(journal-query orders lists the rejections) and fix it. No fresh run") {
				t.Errorf("%s/%s: want the fact of the fresh run, then the fix, then that none can start from this log:\n%s", name, path, body)
			}
			if strings.Contains(body, "systemctl") {
				t.Errorf("%s/%s: the page gives a stop while the program's sells still go:\n%s", name, path, body)
			}
		}
	}
}

// TestBlockedRefusedSaleLeadsWithTheOrderRefCheck: the refused sale's page
// says the program will not try again and leads with the orderRef check in
// place of a sale by hand (ADR 0019, amended 2026-10-17, reading 4).
func TestBlockedRefusedSaleLeadsWithTheOrderRefCheck(t *testing.T) {
	s := blockedHistory(t)
	salePages["refused"].add(s)
	for path, alerts := range readers(t, s, "boost", allPaths...) {
		body := pageOn(t, alerts, "sale-refused:")
		checkOnlyTail(t, path, body, "so the program will not try again: "+blockedLeadIn+". "+refusal("boost", "sale-1"))
		if strings.Contains(body, "margin-warning.md") {
			t.Errorf("%s: the page points to the hand-sale runbook:\n%s", path, body)
		}
	}
}

// TestBlockedWithheldSaleLeadsWithTheOrderRefCheck: a sale withheld for a
// reason that counts as the attempt leads with the orderRef check. For an
// unknown working sell it keeps CONTAINMENT REQUIRED but drops the advice to
// cancel the listed sells: that sell may be the earlier sale
// itself, so it is checked first. A history with no such listing keeps the
// imperative: sell nothing by hand yet, stop first.
func TestBlockedWithheldSaleLeadsWithTheOrderRefCheck(t *testing.T) {
	for _, name := range []string{"withheld, values unreadable", "withheld, unknown working sell"} {
		for _, blocked := range []bool{true, false} {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			if blocked {
				s.unreadableListing(1)
			}
			salePages[name].add(s)
			for path, alerts := range readers(t, s, "boost", allPaths...) {
				body := pageOn(t, alerts, "sale-by-hand:")
				if !blocked {
					if name == "withheld, unknown working sell" && !strings.Contains(body, "CONTAINMENT REQUIRED: IBKR lists a sell of SPY, which may be this program's own released sale or one placed elsewhere. why: unknown-working-sell. It counts as this incident's one attempt, so the program will not try again: sell nothing by hand yet: first stop the adapter, then the engine") {
						t.Errorf("%s/%s, not blocked: the page lost its imperative:\n%s", name, path, body)
					}
					continue
				}
				checkOnlyTail(t, name+"/"+path, body, "so the program will not try again: "+blockedLeadIn+". "+refusal("boost", "sale-1"))
				if name == "withheld, unknown working sell" && !strings.Contains(body, "CONTAINMENT REQUIRED: IBKR lists a sell of SPY, which may be this program's own released sale or one placed elsewhere. ") {
					t.Errorf("%s/%s: the page lost CONTAINMENT REQUIRED:\n%s", name, path, body)
				}
			}
		}
	}
}

// TestBlockedFailedSaleLeadsWithTheOrderRefCheck: a failed sale the program
// does not retry gives the orderRef check and the refusal in place of the
// recalculation and sale by hand. One whose end the log may mark refused may
// still be working or be made again, so it gets the sale-pending tail and no
// stop (ADR 0019, amended 2026-10-17, reading 4).
func TestBlockedFailedSaleLeadsWithTheOrderRefCheck(t *testing.T) {
	s := blockedHistory(t)
	salePages["failed"].add(s)
	for path, alerts := range readers(t, s, "boost", allPaths...) {
		body := pageOn(t, alerts, "sale-failed:")
		checkOnlyTail(t, path, body, "Use the 20 unfilled in the log as a cross-check only. An"+blockedLeadIn[2:]+". "+refusal("boost", "sale-1"))
		if !strings.Contains(body, "The program will not try the sale again.") {
			t.Errorf("%s: the page lost that the program does not retry:\n%s", path, body)
		}
	}
	s = blockedHistory(t)
	salePages["failed, end marked"].add(s)
	alerts, err := report.Alerts(s.out, "boost")
	if err != nil {
		t.Fatal(err)
	}
	body := pageOn(t, alerts, "sale-failed:")
	checkOnlyTail(t, "end marked", body, "Do not rely on the quantity unfilled in the log. "+salePending("sale-1"))
	if strings.Contains(body, "systemctl") {
		t.Errorf("end marked: the page gives a stop while the program may make the sale again:\n%s", body)
	}
}

// TestUnknownOutcomeRefusesOnABlockedHistory: a journal warning on a sale
// whose outcome is unknown gives the refusal on a blocked history, whether
// the warning's report came after the listing or before it, since the
// warnings are written once the whole log is read, and for each unresolved
// sale when the orders do not read (ADR 0019, amended 2026-10-15 and
// 2026-10-17, reading 4).
func TestUnknownOutcomeRefusesOnABlockedHistory(t *testing.T) {
	for name, build := range map[string]func(*stream){
		"report after the listing": func(s *stream) {
			s.unreadableListing(1)
			salePages["unread report"].add(s)
		},
		"report before the listing": func(s *stream) {
			salePages["unread report"].add(s)
			s.unreadableListing(3)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			build(s)
			for path, alerts := range readers(t, s, "boost", "journal", "dashboard") {
				segments := outcomeSegments(pageOn(t, alerts, "venue-report-unread:"))
				if len(segments) != 1 {
					t.Fatalf("%s: %d sale paragraphs, want one", path, len(segments))
				}
				checkOnlyTail(t, path, segments[0], "Check IBKR for this order and its executions. An"+blockedLeadIn[2:]+". "+refusal("boost", "sale-1"))
			}
		})
	}
	t.Run("orders unreadable", func(t *testing.T) {
		s := newStream(t)
		s.degraded(degradedIncident, "SPY")
		s.incidentSaleReleased(degradedIncident)
		s.laterSale(0, "sale-2")
		s.unreadableListing(1)
		s.retiredUnsent("tw-other", "joint")
		s.markRetirement("tw-other", event.InputRefusedSchemaVersion+7)
		dashboard, err := report.JournalAlertsForDashboard(s.out, entriesOf(s), "boost")
		if err != nil {
			t.Fatal(err)
		}
		segments := outcomeSegments(pageOn(t, dashboard, "orders-unreadable@"))
		if len(segments) != 2 {
			t.Fatalf("%d sale paragraphs, want one for each unresolved sale", len(segments))
		}
		for i, segment := range segments {
			checkOnlyTail(t, fmt.Sprintf("sale %d", i+1), segment, refusal("boost", "sale-1, sale-2"))
		}
	})
}

// TestBlockedPagesWhoseSaleMayStillGoGiveNoStop: on the pages where the
// program's own protective sale may still go out, an urgent alarm, waiting
// or not, a stale or a not-positive withheld sale, a stop between release
// and send would strand that sale, so on a blocked history each keeps its
// facts and ends with the sale-pending tail: no stop command, no unit, no
// sale by hand. The tail is the same for every instance, known or not. A
// warning-level alarm is unchanged.
func TestBlockedPagesWhoseSaleMayStillGoGiveNoStop(t *testing.T) {
	ends := map[string]string{
		"urgent alarm":           "once for this alarm; watch for the sale's alerts. ",
		"urgent alarm, waiting":  "Check the order reference at IBKR before you act. The latest full IBKR snapshot",
		"stale":                  "while what fired the sale is in force. ",
		"withheld, not positive": "until one comes nothing sells. Check the account at IBKR. ",
	}
	for name, fact := range ends {
		for _, instance := range []string{"boost", ""} {
			s := blockedHistory(t)
			c := salePages[name]
			c.add(s)
			for path, alerts := range readers(t, s, instance, allPaths...) {
				body := pageOn(t, alerts, c.key)
				where := name + "/" + instance + "/" + path
				checkOnlyTail(t, where, body, salePending("sale-1"))
				if !strings.Contains(body, fact) {
					t.Errorf("%s: the page lost %q:\n%s", where, fact, body)
				}
				if strings.Contains(body, "systemctl") || strings.Contains(strings.ToLower(body), "stop the adapter") || strings.Contains(body, "margin-warning.md, \"An urgent alarm\".") {
					t.Errorf("%s: the page gives a stop or a hand-sale pointer:\n%s", where, body)
				}
			}
		}
	}
	warning := func(listed bool) string {
		s := newStream(t)
		s.degraded(degradedIncident, "SPY")
		s.incidentSaleReleased(degradedIncident)
		if listed {
			s.unreadableListing(1)
		}
		s.marginAlarm(2, "v", event.MarginAlarmWarning)
		alerts, err := report.Alerts(s.out, "boost")
		if err != nil {
			t.Fatal(err)
		}
		return pageOn(t, alerts, "margin-alarm:")
	}
	if blocked, clean := warning(true), warning(false); blocked != clean {
		t.Errorf("the warning-level alarm changed on a blocked history:\n%s\nwant\n%s", blocked, clean)
	}
}

// TestBlockedAdviceComesFirstForEveryTag: the blocked reading comes before
// every other advice, whatever the sale's tag (the incident's, another
// incident's, an alarm's or a kill-switch engagement's) and whether
// the state in force freezes the instrument (ADR 0019, amended 2026-10-17,
// reading 4).
func TestBlockedAdviceComesFirstForEveryTag(t *testing.T) {
	for _, tag := range []string{degradedIncident, "state:other", "alarm:u", "kill-switch:1"} {
		s := blockedHistory(t)
		s.saleWithheld(2, "sale-a", event.SaleWithheldUnreadable)
		s.tagged(tag)
		for path, alerts := range readers(t, s, "boost", allPaths...) {
			checkOnlyTail(t, fmt.Sprintf("tag %q/%s", tag, path), pageOn(t, alerts, "sale-by-hand:"), refusal("boost", "sale-1"))
		}
	}
	for name, before := range map[string]func(*stream){
		"freezing": func(*stream) {},
		"not freezing": func(s *stream) {
			s.engineState(1, event.EngineStateDegraded, event.EngineStateReasonRiskLimitBreached, "QQQ")
		},
	} {
		s := blockedHistory(t)
		before(s)
		s.rejectedTwice()
		for path, alerts := range readers(t, s, "boost", allPaths...) {
			checkOnlyTail(t, name+"/"+path, pageOn(t, alerts, "replan-withheld:"), salePending("sale-1"))
		}
	}
}

// TestTheRefusalNamesEveryEarlierIncidentSale: the tail names each sale of
// the incident released before a listing that could name it, dry-run ones
// too, sorted, and never an ordinary order; a sale released after the
// listing is named once a later listing follows it. A page written between
// the two listings keeps the first set (ADR 0019, amended 2026-10-17,
// reading 4).
func TestTheRefusalNamesEveryEarlierIncidentSale(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.salePlanned(0, "sale-1d")
	s.tagged(degradedIncident)
	s.saleReleased(0, "sale-1d", false)
	s.tagged(degradedIncident)
	s.laterSale(0, "sale-2")
	s.planned(0, "tw-n", 5)
	s.released(0, "tw-n", 5)
	s.unreadableListing(1)
	s.laterSale(2, "sale-3")
	s.saleWithheld(2, "sale-a", event.SaleWithheldUnreadable)
	s.staleSaleWithheld(2, "sale-s", true)
	s.failedSale(2)
	s.unreadableListing(3)
	s.saleWithheld(4, "sale-b", event.SaleWithheldUnreadable)
	s.staleSaleWithheld(4, "sale-t", true)
	first, second := "sale-1, sale-1d, sale-2", "sale-1, sale-1d, sale-2, sale-3"
	for path, alerts := range readers(t, s, "boost", "envelopes", "journal") {
		for key, tail := range map[string]string{
			"sale-by-hand:sale-withheld:sale-a:":              refusal("boost", first),
			"missing-data:sale-withheld:sale-withheld:sale-s": salePending(first),
			"sale-failed:sale-a@":                             refusal("boost", first),
			"sale-by-hand:sale-withheld:sale-b:":              refusal("boost", second),
			"missing-data:sale-withheld:sale-withheld:sale-t": salePending(second),
		} {
			body := pageOn(t, alerts, key)
			checkOnlyTail(t, path+"/"+key, body, tail)
			if strings.Contains(body, "tw-n") {
				t.Errorf("%s/%s: the page names the ordinary order:\n%s", path, key, body)
			}
		}
	}
}

// TestPagesBeforeTheListingAreUnchangedAndAfterAreBlocked: a page raised
// before the listing keeps the body it had, and every page after it is
// blocked whatever follows: a clear listing, a retirement applied or marked
// refused, or an exact listing of the sale. A sale retired before the
// listing, or filled in full, is still released, and a listing that lists
// it exactly beside a row it cannot identify still could name it; one that
// does not decode or is at an unknown snapshot version could too (ADR 0019,
// amended 2026-10-17, reading 4).
func TestPagesBeforeTheListingAreUnchangedAndAfterAreBlocked(t *testing.T) {
	const exact = `{"account_id":"joint","open_orders":[{"broker_order_id":"7","client_order_id":"sale-1","instrument_id":"SPY"}]}`
	cases := map[string]struct{ before, after func(*stream) }{
		"listing alone": {func(s *stream) { s.unreadableListing(1) }, func(*stream) {}},
		"then a clear listing": {func(s *stream) { s.unreadableListing(1) }, func(s *stream) {
			s.listing(1, "broker:clear", event.BrokerSnapshotSchemaVersion, `{"account_id":"joint","open_orders":[]}`)
		}},
		"then a retirement": {func(s *stream) { s.unreadableListing(1) }, func(s *stream) { s.retiredUnsent("sale-1", "joint") }},
		"then a marked retirement": {func(s *stream) { s.unreadableListing(1) }, func(s *stream) {
			s.retiredUnsent("sale-1", "joint")
			s.markRetirement("sale-1", event.InputRefusedSchemaVersion)
		}},
		"then an exact listing": {func(s *stream) { s.unreadableListing(1) }, func(s *stream) { s.listing(1, "broker:exact", event.BrokerSnapshotSchemaVersion, exact) }},
		"retired before the listing": {func(s *stream) {
			s.retiredUnsent("sale-1", "joint")
			s.unreadableListing(1)
		}, func(*stream) {}},
		"an exact row beside a partial one": {func(s *stream) {
			s.listing(1, "broker:partial", event.BrokerSnapshotSchemaVersion, `{"account_id":"joint","open_orders":[{"client_order_id":"sale-1","instrument_id":"SPY"},{"instrument_id":"SPY"}]}`)
		}, func(*stream) {}},
		"filled in full": {func(s *stream) {
			s.twFill(1, "fill:full", "sale-1", 20)
			s.unreadableListing(1)
		}, func(*stream) {}},
		"a listing that is no JSON": {func(s *stream) {
			s.listing(1, "broker:broken", event.BrokerSnapshotSchemaVersion, `not json`)
		}, func(*stream) {}},
		"a listing at an unknown version": {func(s *stream) {
			s.listing(1, "broker:unknown", 999, `{"account_id":"joint","open_orders":[]}`)
		}, func(*stream) {}},
	}
	const pageA, pageB = "sale-by-hand:sale-withheld:sale-a:", "sale-by-hand:sale-withheld:sale-b:"
	control := newStream(t)
	control.degraded(degradedIncident, "SPY")
	control.incidentSaleReleased(degradedIncident)
	control.saleWithheld(1, "sale-a", event.SaleWithheldUnreadable)
	controls := readers(t, control, "boost", "envelopes", "journal")
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStream(t)
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.saleWithheld(1, "sale-a", event.SaleWithheldUnreadable)
			c.before(s)
			c.after(s)
			s.saleWithheld(2, "sale-b", event.SaleWithheldUnreadable)
			for path, alerts := range readers(t, s, "boost", "envelopes", "journal") {
				if got, want := pageOn(t, alerts, pageA), pageOn(t, controls[path], pageA); got != want {
					t.Errorf("%s: the page before the listing changed:\n%s\nwant\n%s", path, got, want)
				}
				checkOnlyTail(t, path, pageOn(t, alerts, pageB), refusal("boost", "sale-1"))
			}
		})
	}
}

// controlHistories are the sale pages on histories with no listing that could
// name an incident sale: none (the plain history), one ambiguous only over
// an ordinary order and an alarm's sale, one recorded before the incident's
// sale was released, and one after a sale of an incident the approval
// carried, which this log did not plan. operator approve does not refuse any
// of them (ADR 0019, amended 2026-10-17, reading 4).
var controlHistories = map[string]func(s *stream, listed bool){
	"no listing": func(s *stream, _ bool) {
		s.degraded(degradedIncident, "SPY")
		s.incidentSaleReleased(degradedIncident)
	},
	"listing over other orders": func(s *stream, listed bool) {
		s.degraded(degradedIncident, "SPY")
		s.planned(0, "tw-n", 5)
		s.released(0, "tw-n", 5)
		s.salePlanned(0, "sale-n")
		s.saleReleased(0, "sale-n", true)
		if listed {
			s.unreadableListing(1)
		}
	},
	"listing before the release": func(s *stream, listed bool) {
		s.degraded(degradedIncident, "SPY")
		if listed {
			s.unreadableListing(0)
		}
		s.incidentSaleReleased(degradedIncident)
	},
	"carried incident": func(s *stream, listed bool) {
		s.carrying(&event.IncidentInForce{IncidentID: degradedIncident, State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"},
			SaleAttempted: new(true), SaleClientOrderID: "sale-1"})
		s.saleReleased(0, "sale-1", true)
		s.tagged(degradedIncident)
		if listed {
			s.unreadableListing(1)
		}
	},
}

// mainBodies are the SHA-256 digests of the plain history's pages as the
// reporter wrote them before blocked histories had their own wording, by
// page, the same from every reader: a history with no blocking listing
// reads byte for byte as it did. The unknown working sell's is its page in
// the listed-sell wording, which says the listed sell may be the program's
// own and recalculates before any hand sale (ADR 0019, note of 2026-12-25).
var mainBodies = map[string]string{
	"failed":                         "61aafa7e8b74b38ece7babb063442ac9a261dcbeecfa5a72d620d5be88af89c5",
	"failed, end marked":             "ba1d9ada809ffae855019d6da8a567fe0c471655d40cec1eaad9e04e78e6fab2",
	"refused":                        "65d7762ba93eb1e7fc0e3ff52af5f88407427bb6e9d746dac29ea610d925d34b",
	"rejection":                      "ac56d267ff5d78fb898f12e680cfe3337f8239e5a50a31a9ee39c8f41e4f3777",
	"rejection while stopped":        "12e9ab39ad6d320f0321cf594fb73f7ca391f713c83ed8312badb889c39361f0",
	"stale":                          "4e7994b0c123ce09e7f7ebbf4aa58b3e66cd1a0b90aad0075b82cf26b104996d",
	"unread report":                  "3fb786e4cfa828c39afaa9e5df20784a5ab5fb08d651c5b436d42dc8865026b0",
	"urgent alarm":                   "83d9c620124aafe94c44059832ddb5480d1ac8be186b4b7fb27d8c3e30f2c212",
	"urgent alarm, waiting":          "8d882b37462529f9f04e2f382f59c80f436bef6b907306feb8c1a5c86813fab2",
	"withheld, not positive":         "8ab8ab7fca63797190d24e82134558f87cca850c55a066e58cb5f49dbbbcae14",
	"withheld, unknown working sell": "3f6e83a1ff6c51920757087992f5c4a2f1b0b9ff49c28a8b4dbdd4c104324c27",
	"withheld, values unreadable":    "8b1469634bd4cfd82709d088997371bcd5a254383fc16dd711ce26c0863fc33b",
}

// TestAdviceWithoutABlockedHistoryIsUnchanged: with no listing that could
// name an incident sale released before it, every sale page reads byte for
// byte as before, cancel step and the listed-sell imperative included, and
// a listing that does not block changes no page. These bodies are also the
// corpus each invitation pattern must match, so the patterns bite, and the
// fixed tails match none.
func TestAdviceWithoutABlockedHistoryIsUnchanged(t *testing.T) {
	matched := map[string]bool{}
	for history, build := range controlHistories {
		for name, c := range salePages {
			t.Run(history+"/"+name, func(t *testing.T) {
				plain, listed := newStream(t), newStream(t)
				build(plain, false)
				build(listed, true)
				c.add(plain)
				c.add(listed)
				clean, after := readers(t, plain, "boost", c.paths...), readers(t, listed, "boost", c.paths...)
				for path := range clean {
					body := pageOn(t, clean[path], c.key)
					if got := pageOn(t, after[path], c.key); got != body {
						t.Errorf("%s: a listing that blocks nothing changed the page:\n%s\nwant\n%s", path, got, body)
					}
					for _, p := range invited(body) {
						matched[p] = true
					}
					if history != "no listing" {
						continue
					}
					sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
					if want := mainBodies[name]; sum != want {
						t.Errorf("%s: the page is not main's (sha256 %s, want %s):\n%s", path, sum, want, body)
					}
				}
			})
		}
	}
	for name := range invitations {
		if !matched[name] {
			t.Errorf("pattern %s matches no page on a history that is not blocked", name)
		}
	}
	for name, tail := range map[string]string{"refusal": refusal("boost", "sale-1"), "unknown instance": refusal("", "sale-1"), "tail": blockedTail("sale-1"), "lead-in": blockedLeadIn} {
		if names := invited(tail); len(names) > 0 {
			t.Errorf("the %s invites a step (%v): %s", name, names, tail)
		}
	}
}

// TestPagesWithNoSaleAdviceAreUnchangedWhenBlocked: the complete-sale
// failure page and the journal's note on a refused report of a complete
// sale give no sale, approval or stop step, so a blocked history leaves
// them byte for byte as they are, and they invite nothing.
func TestPagesWithNoSaleAdviceAreUnchangedWhenBlocked(t *testing.T) {
	for name, c := range map[string]salePage{
		"complete after a failure": {"sale-failed:", allPaths, false, func(s *stream) {
			s.salePlanned(2, "sale-a")
			s.saleReleased(2, "sale-a", true)
			s.twFill(2, "fill:a", "sale-a", 20)
			s.lifecycle(2, "life:a", "sale-a", event.OrderLifecycleStatusCanceled)
		}},
		"refused report on a complete sale": {"venue-report-unread:", []string{"journal", "dashboard"}, false, func(s *stream) {
			s.twFill(2, "fill:full", "sale-1", 20)
			s.twFill(2, "fill:extra", "sale-1", 5)
			s.markInput(2, "fill:extra", event.FillEventType)
		}},
	} {
		plain := newStream(t)
		plain.degraded(degradedIncident, "SPY")
		plain.incidentSaleReleased(degradedIncident)
		c.add(plain)
		blocked := blockedHistory(t)
		c.add(blocked)
		clean, after := readers(t, plain, "boost", c.paths...), readers(t, blocked, "boost", c.paths...)
		for path := range clean {
			body := pageOn(t, clean[path], c.key)
			if got := pageOn(t, after[path], c.key); got != body {
				t.Errorf("%s/%s: the page changed on a blocked history:\n%s\nwant\n%s", name, path, got, body)
			}
			text := body
			if c.key == "venue-report-unread:" {
				text = strings.Join(outcomeSegments(body), "")
			}
			if names := invited(text); len(names) > 0 {
				t.Errorf("%s/%s: the page invites a step (%v):\n%s", name, path, names, body)
			}
		}
	}
}

// saleAdviceBuilders are the functions of the package that give sale advice,
// by the tail each ends with on a blocked history, and the pass-through
// functions that take or hand on advice without writing a page: the reader
// loop, adviceOn, which defers to adviceFor, and handSaleSteps, which is the
// refusal itself.
var (
	refusalBuilders = []string{"sale.unknownOutcome", "sale.failureAlert", "sales.refused", "byHandAlert"}
	pendingBuilders = []string{"marginAlarmAlert", "byHandAlert", "staleSaleAlert", "rejectionAlert", "stoppedRejectionAlert", "sale.failureAlert"}
	passThrough     = []string{"alerts", "incidentSale.adviceOn", "handSaleSteps"}
	// builderFixtures are the salePages fixtures that raise each builder's
	// page on a blocked history, so the sweep reaches every builder listed.
	builderFixtures = map[string][]string{
		"sale.unknownOutcome":   {"unread report"},
		"sale.failureAlert":     {"failed", "failed, end marked"},
		"sales.refused":         {"refused"},
		"byHandAlert":           {"withheld, values unreadable", "withheld, unknown working sell", "withheld, not positive"},
		"marginAlarmAlert":      {"urgent alarm", "urgent alarm, waiting"},
		"staleSaleAlert":        {"stale"},
		"rejectionAlert":        {"rejection"},
		"stoppedRejectionAlert": {"rejection while stopped"},
	}
)

// TestEverySaleAdviceBuilderIsSwept: every function in the package's source
// that calls handSaleSteps, adviceFor or adviceOn, or takes an attemptAdvice,
// is a page builder the sweep above covers, with its tail, or one of the
// fixed pass-through functions; a new builder fails here until it is given a
// tail, and a listed name that no longer exists fails too.
func TestEverySaleAdviceBuilderIsSwept(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				recv := fn.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				if id, ok := recv.(*ast.Ident); ok {
					name = id.Name + "." + name
				}
			}
			advice := false
			for _, field := range fn.Type.Params.List {
				if id, ok := field.Type.(*ast.Ident); ok && id.Name == "attemptAdvice" {
					advice = true
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var callee string
				switch f := call.Fun.(type) {
				case *ast.Ident:
					callee = f.Name
				case *ast.SelectorExpr:
					callee = f.Sel.Name
				}
				if callee == "handSaleSteps" || callee == "adviceFor" || callee == "adviceOn" {
					advice = true
				}
				return true
			})
			if advice {
				found[name] = true
			}
		}
	}
	known := map[string]bool{}
	for _, list := range [][]string{refusalBuilders, pendingBuilders, passThrough} {
		for _, name := range list {
			known[name] = true
		}
	}
	for name := range found {
		if !known[name] {
			t.Errorf("%s gives sale advice but the blocked-history sweep does not cover it: give it a tail", name)
		}
	}
	for name := range known {
		if !found[name] {
			t.Errorf("%s is listed but gives no sale advice in the package's source", name)
		}
	}
	for want, names := range map[bool][]string{true: refusalBuilders, false: pendingBuilders} {
		for _, name := range names {
			tailed := false
			for _, fixture := range builderFixtures[name] {
				c, ok := salePages[fixture]
				if !ok {
					t.Errorf("%s: fixture %q is not in salePages", name, fixture)
				}
				tailed = tailed || (ok && c.refuses == want)
			}
			if !tailed {
				t.Errorf("%s has no blocked fixture in salePages ending with its tail (refusal = %v)", name, want)
			}
		}
	}
}

// TestTheReportBlocksExactlyWhereTheToolRefuses: on each blocked history
// the operator tool refuses the log over the listing and the page says
// approval from this history is blocked; on each control the tool reads the
// log and no page says so. Any other tool error fails the test rather than
// counting as a refusal (ADR 0019, amended 2026-10-17, reading 4;
// restart.ReadEndState).
func TestTheReportBlocksExactlyWhereTheToolRefuses(t *testing.T) {
	const blockedWords = "approval from this history is blocked"
	pages := []string{"refused", "withheld, values unreadable", "stale", "rejection"}
	check := func(t *testing.T, s *stream, page string, blocked bool) {
		t.Helper()
		_, err := restart.ReadEndState(toolEntries(s), "joint", "run.log")
		switch {
		case blocked && (err == nil || !strings.Contains(err.Error(), "cannot be read back") || !strings.Contains(err.Error(), "may list order(s)")):
			t.Errorf("the tool does not refuse the log over the listing: %v", err)
		case !blocked && err != nil:
			t.Fatalf("the tool refuses a control log: %v", err)
		}
		c := salePages[page]
		for path, alerts := range readers(t, s, "boost", c.paths...) {
			if got := strings.Contains(pageOn(t, alerts, c.key), blockedWords); got != blocked {
				t.Errorf("%s: the page says approval is blocked = %v, the tool refuses = %v", path, got, blocked)
			}
		}
	}
	for _, page := range pages {
		t.Run("blocked/"+page, func(t *testing.T) {
			s := blockedHistory(t)
			salePages[page].add(s)
			check(t, s, page, true)
		})
		for history, build := range controlHistories {
			t.Run(history+"/"+page, func(t *testing.T) {
				s := newStream(t)
				build(s, history != "no listing")
				salePages[page].add(s)
				check(t, s, page, false)
			})
		}
	}
}

// toolListed are the orders the operator tool's refusal of a blocked log
// names as ones the listing may hold, and pageChecked are the orderRefs a
// blocked page's tail sends the owner to check at IBKR.
var (
	toolListed  = regexp.MustCompile(`may list order\(s\) (.+?), released before it`)
	pageChecked = regexp.MustCompile(`by orderRef for (.+?), and raise it`)
)

// TestABlockedPageChecksTheOrdersTheToolNames: on the two blocked histories
// below, every sale page's every tail sends the owner to check at least the
// incident's sales the operator tool's refusal says the listing may hold (the
// tool also lists orders a -never-sent file names, which the page leaves
// out; these histories have none) (ADR 0019, amended
// 2026-10-17, reading 4; docs/manual/restart.md, "A listing that could name
// the sale"; restart.ReadEndState). With two of the incident's sales released
// before the one listing (the first retired as never sent, which frees the
// attempt, then a second), the page names both, as the tool does. With the
// second sale released after the first such listing and another listing
// following, the tool stops at the first listing and names the first sale
// alone, while the page names both: a superset, the safe side, since a
// cancel at IBKR could hit either sale or the evidence of it.
func TestABlockedPageChecksTheOrdersTheToolNames(t *testing.T) {
	histories := map[string]struct {
		build      func(s *stream)
		tool, page string
	}{
		"both released before the listing": {func(s *stream) {
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.retiredUnsent("sale-1", "joint")
			s.laterSale(1, "sale-2")
			s.unreadableListing(1)
		}, "sale-1, sale-2", "sale-1, sale-2"},
		"the second released after the first listing": {func(s *stream) {
			s.degraded(degradedIncident, "SPY")
			s.incidentSaleReleased(degradedIncident)
			s.unreadableListing(0)
			s.retiredUnsent("sale-1", "joint")
			s.laterSale(1, "sale-2")
			s.unreadableListing(1)
		}, "sale-1", "sale-1, sale-2"},
	}
	for history, h := range histories {
		for page, c := range salePages {
			t.Run(history+"/"+page, func(t *testing.T) {
				s := newStream(t)
				h.build(s)
				c.add(s)
				_, err := restart.ReadEndState(toolEntries(s), "joint", "run.log")
				if err == nil {
					t.Fatal("the tool reads the log, want it refused over the listing")
				}
				m := toolListed.FindStringSubmatch(err.Error())
				if len(m) != 2 {
					t.Fatalf("the tool's refusal names no listed orders: %v", err)
				}
				if m[1] != h.tool {
					t.Fatalf("setup: the tool names %q, want %q", m[1], h.tool)
				}
				for path, alerts := range readers(t, s, "boost", c.paths...) {
					body := pageOn(t, alerts, c.key)
					tails := pageChecked.FindAllStringSubmatch(body, -1)
					if len(tails) == 0 {
						t.Errorf("%s: the page names no orders to check:\n%s", path, body)
					}
					for _, got := range tails {
						if got[1] != h.page {
							t.Errorf("%s: the page checks %q, want %q (the tool names %q):\n%s", path, got[1], h.page, h.tool, body)
						}
						for _, id := range strings.Split(h.tool, ", ") {
							if !slices.Contains(strings.Split(got[1], ", "), id) {
								t.Errorf("%s: the page leaves out %s, which the tool names", path, id)
							}
						}
					}
				}
			})
		}
	}
}

// alertOn is the one alert keyed with prefix.
func alertOn(t *testing.T, alerts []report.Alert, prefix string) report.Alert {
	t.Helper()
	var out []report.Alert
	for _, a := range alerts {
		if strings.HasPrefix(a.Key, prefix) {
			out = append(out, a)
		}
	}
	if len(out) != 1 {
		t.Fatalf("%d alerts keyed %s, want one", len(out), prefix)
	}
	return out[0]
}

// handSaleTitlePages are the pages whose title names a hand sale when the
// history is not blocked.
var handSaleTitlePages = []string{"refused", "withheld, values unreadable", "withheld, unknown working sell", "withheld, not positive"}

// TestABlockedSalePagesTitleLeadsWithTheOrderRefCheck: on a blocked history
// the refused and withheld pages' titles send the owner to the orderRef
// check, not to a sale by hand, since Pushover shows the title and one line
// (ADR 0019, amended 2026-10-17, reading 4; docs/manual/alerts-and-dashboard.md,
// "Pushover details").
func TestABlockedSalePagesTitleLeadsWithTheOrderRefCheck(t *testing.T) {
	for _, name := range handSaleTitlePages {
		c := salePages[name]
		s := blockedHistory(t)
		c.add(s)
		for path, alerts := range readers(t, s, "boost", c.paths...) {
			title := alertOn(t, alerts, c.key).Title
			if !strings.Contains(title, "check IBKR by orderRef first") || strings.Contains(title, "sell by hand") {
				t.Errorf("%s/%s: title %q", name, path, title)
			}
		}
	}
}

// TestAnUnblockedSalePageKeepsItsSellByHandTitle: on every history that
// blocks nothing the titles stay main's, byte for byte, but for the listed
// sell's, whose holding may be flat, short or already covered, so its title
// sends the owner to IBKR before any hand sale, not to one (ADR 0019, note
// of 2026-12-25, rule 2: "check IBKR and decide by hand";
// docs/manual/alerts-and-dashboard.md, "Pushover details").
func TestAnUnblockedSalePageKeepsItsSellByHandTitle(t *testing.T) {
	want := map[string]string{
		"refused":                        "joint: sale back to 98% refused, sell by hand (SPY)",
		"withheld, values unreadable":    "joint: sale of SPY withheld, sell by hand (broker-values-unreadable)",
		"withheld, unknown working sell": "joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)",
		"withheld, not positive":         "joint: sale of SPY withheld, sell by hand (non-positive-broker-values)",
	}
	for history, build := range controlHistories {
		for _, name := range handSaleTitlePages {
			c := salePages[name]
			s := newStream(t)
			build(s, true)
			c.add(s)
			for path, alerts := range readers(t, s, "boost", c.paths...) {
				if got := alertOn(t, alerts, c.key).Title; got != want[name] {
					t.Errorf("%s/%s/%s: title %q, want %q", history, name, path, got, want[name])
				}
			}
		}
	}
}

// The phone texts of a blocked history, restated (docs/manual/states-and-kill-switch.md,
// "Selling by hand safely").
const (
	phoneOpener          = "Read the full alert first: if it or any later alert says approval from this history is blocked, or you cannot read it, place no order, start no fresh run, never resume a stopped run, and once you can, check IBKR by orderRef as it says, then raise it"
	phoneBlockedRefused  = "Approval from this history is blocked: stop the adapter, then the engine (\"Selling by hand safely\", step 1, with its guard), keep both stopped, place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (docs/manual/restart.md)."
	phoneBlockedWithheld = "Approval from this history is blocked: place no order and cancel nothing before the orderRef check, start no fresh run and never resume a stopped run; read the full alert on your private ntfy server or the dashboard, check IBKR's open orders and executions by orderRef for every order reference it gives, and raise it (docs/manual/restart.md)."
)

// blockedPageFormats are the title formats a blocked page carries: those of
// the builders TestEverySaleAdviceBuilderIsSwept sweeps, and the orders
// unreadable page, so a new blocked builder fails until it is listed here.
var blockedPageFormats = []string{
	"%s: margin cushion %s",
	"%s: order %s rejected, two orders in a row; Boost buys stopped",
	"%s: order %s rejected: another rejection while Boost's buys are stopped (%s since the stop)",
	"%s: sale back to 98%% failed (%s, %s)",
	"%s: sale back to 98%% refused, check IBKR by orderRef first (%s)",
	"%s: sale of %s withheld (%s)",
	"%s: sale of %s withheld, check IBKR by orderRef first (%s)",
	"%s: the orders in the journal cannot be read",
	"%s: venue report %s not read",
}

// TestEveryBlockedPagesPhoneLineReadsTheFullAlertFirst: every page a blocked
// history can raise sends Pushover a line that is a blocked line or opens
// with the Opener (after "Urgent: " on the urgent level), and neither its
// title nor a blocked line invites a sale, cancel, approval or fresh run
// (ADR 0019, amended 2026-10-17, reading 4; fail closed, AGENTS.md).
func TestEveryBlockedPagesPhoneLineReadsTheFullAlertFirst(t *testing.T) {
	urgentOpener := "Urgent: " + strings.ToLower(phoneOpener[:1]) + phoneOpener[1:]
	for name, text := range map[string]string{"opener": phoneOpener, "refused": phoneBlockedRefused, "withheld": phoneBlockedWithheld} {
		if names := invited(strings.ReplaceAll(text, `"Selling by hand safely"`, "")); len(names) > 0 {
			t.Errorf("the %s line invites a step (%v)", name, names)
		}
	}
	check := func(where string, a report.Alert, seen map[string]bool) {
		line := report.WhatToDoAbout(a)
		seen[report.MatchFormat(a.Title)] = true
		if strings.Contains(a.Title, "sell by hand") {
			t.Errorf("%s: blocked title %q", where, a.Title)
		}
		if names := invited(a.Title); len(names) > 0 {
			t.Errorf("%s: title %q invites a step (%v)", where, a.Title, names)
		}
		switch {
		case line == phoneBlockedRefused:
			if names := invited(strings.ReplaceAll(line, `"Selling by hand safely"`, "")); len(names) > 0 {
				t.Errorf("%s: the line sent invites a step (%v): %q", where, names, line)
			}
		case strings.HasPrefix(line, phoneBlockedWithheld+" "):
			reason := a.Title[strings.LastIndex(a.Title, "(")+1 : len(a.Title)-1]
			if want, ok := blockedWithheldClauses[reason]; !ok || line != phoneBlockedWithheld+" "+want {
				t.Errorf("%s: reason %q takes %q, want the blocked sentence and %q", where, reason, line, want)
			}
			if names := invited(strings.ReplaceAll(line, `"Selling by hand safely"`, "")); len(names) > 0 {
				t.Errorf("%s: the line sent invites a step (%v): %q", where, names, line)
			}
		case strings.HasPrefix(line, phoneOpener+"; otherwise "), strings.HasPrefix(line, urgentOpener+"; otherwise "):
		default:
			t.Errorf("%s: title %q takes %q, which reads neither a blocked line nor the full alert first", where, a.Title, line)
		}
	}
	seen := map[string]bool{}
	for name, c := range salePages {
		s := blockedHistory(t)
		c.add(s)
		for path, alerts := range readers(t, s, "boost", c.paths...) {
			check(name+"/"+path, alertOn(t, alerts, c.key), seen)
		}
	}
	check("orders unreadable", report.Alert{Title: "joint: the orders in the journal cannot be read"}, seen)
	var got []string
	for f := range seen {
		got = append(got, f)
	}
	slices.Sort(got)
	if !slices.Equal(got, blockedPageFormats) {
		t.Errorf("blocked pages take the formats\n%q\nwant\n%q", got, blockedPageFormats)
	}
}

// blockedWithheldClauses are each reason's clause after the blocked withheld
// sentence: the stop where the program will not make the sale, and none
// where its own sale may still go (ADR 0019, amended 2026-10-17, reading 4).
var blockedWithheldClauses = map[string]string{
	"broker-values-unreadable":   "broker-values-unreadable: first stop the adapter, then the engine (\"Selling by hand safely\", step 1, with its guard), and keep both stopped.",
	"unknown-working-sell":       "unknown-working-sell: first stop the adapter, then the engine (\"Selling by hand safely\", step 1, with its guard), and keep both stopped.",
	"non-positive-broker-values": "non-positive-broker-values: do not stop the program and place no order: it may still act on the next positive IBKR snapshot.",
}

// TestAnUnblockedHandSalePhoneLineStopsOnlyBeforeAHandSale: on a history
// that blocks nothing, the line Pushover sends for a refused or withheld
// sale stops the adapter and the engine only before a hand sale, as the
// body does, so the not-positive page, whose program sale may still go,
// is not told to stop unconditionally (states-and-kill-switch.md, "Selling
// by hand safely", step 1).
func TestAnUnblockedHandSalePhoneLineStopsOnlyBeforeAHandSale(t *testing.T) {
	const conditional = phoneOpener + "; otherwise, before any hand sale, stop the adapter, then the engine"
	for history, build := range controlHistories {
		for _, name := range handSaleTitlePages {
			c := salePages[name]
			s := newStream(t)
			build(s, true)
			c.add(s)
			for path, alerts := range readers(t, s, "boost", c.paths...) {
				if line := report.WhatToDoAbout(alertOn(t, alerts, c.key)); !strings.HasPrefix(line, conditional) {
					t.Errorf("%s/%s/%s: the stop is not conditional on a hand sale: %q", history, name, path, line)
				}
			}
		}
	}
}
