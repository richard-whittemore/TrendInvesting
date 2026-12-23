package report_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

const (
	addsSaleAttempted     = "add -sale-attempted to that command"
	leavesOutTheFlag      = "leave -sale-attempted out"
	becauseAttempted      = "the log already records the attempt"
	becauseNotIncidents   = "this is not an incident's sale"
	degradedIncident      = "state:spy"
	operatorApproveAsUser = "sudo -u ti-trader operator approve -log <previous run's log> -account joint "
)

// tagged rewrites the last record's tag: the sale's own incident, kill-switch
// engagement or alarm.
func (s *stream) tagged(tag string) {
	s.t.Helper()
	last := &s.out[len(s.out)-1]
	var p map[string]any
	if err := json.Unmarshal(last.Payload, &p); err != nil {
		s.t.Fatal(err)
	}
	p["tag"] = tag
	raw, err := json.Marshal(p)
	if err != nil {
		s.t.Fatal(err)
	}
	last.Payload, last.PayloadHash = raw, event.HashPayload(raw)
}

// degraded opens an incident, whose ID is the record's, with instrument in
// its scope.
func (s *stream) degraded(id, instrument string) {
	s.add(event.EngineStateEventType, event.EngineStateScopedVersion, id, day(0), event.EngineStatePayload{
		State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached,
		Detail: "a limit broke", ScopeInstrumentIDs: []string{instrument}})
}

// rejectedTwice is a decision recording that the venue rejected two orders in
// a row.
func (s *stream) rejectedTwice() {
	s.add(event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:0", day(0),
		event.TargetsDecidedPayload{AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: day(0), SessionPeriodEnd: day(0),
			Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}},
			Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100, VenueRejections: 2,
				RejectedInARow: []event.BoostRejectedOrder{{ClientOrderID: "tw-6"}, {ClientOrderID: "tw-7"}},
				ReplanWithheld: event.BoostReplan{Cause: event.ReplanCauseRejected, ClientOrderID: "tw-7", Released: 37}}})
}

// proposeSaleAttempted runs the operator tool's own check on the stream as a
// stopped run's log, carrying any incident with -sale-attempted and the
// adapter's settlements, as -never-sent gives them.
func proposeSaleAttempted(t *testing.T, s *stream, settlements ...event.NeverSentSettlement) error {
	t.Helper()
	inputs := []string{event.TargetWeightConfigurationEventType, event.OperatorRunApprovedEventType, event.OrderRetiredEventType,
		event.FillEventType, event.OrderLifecycleEventType, event.BrokerSnapshotEventType}
	var entries []journal.Entry
	for _, e := range s.out {
		e.StrategyVersion = event.ComposeStrategyVersion("boost", targetweight.RulesVersion, "test")
		kind := journal.KindDecision
		if slices.Contains(inputs, e.Type) {
			kind = journal.KindInput
		}
		entries = append(entries, journal.Entry{Kind: kind, Envelope: e})
	}
	end, err := restart.ReadEndState(entries, "joint", "run.log", settlements...)
	if err != nil {
		t.Fatalf("the log does not read: %v", err)
	}
	_, err = restart.ProposeApproval(end, restart.ApprovalRequest{AccountID: "joint", PreviousLog: "run.log",
		PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64), ApprovedBy: "owner", ApprovedAt: day(5), SaleAttempted: true, StartingBook: true})
	if err != nil && !strings.Contains(err.Error(), "already records an attempt") && !strings.Contains(err.Error(), "records no incident") {
		t.Fatalf("the approval is refused for another reason: %v", err)
	}
	return err
}

// TestAHandSalePageNamesTheFlagOnlyWhereTheToolAcceptsIt: -sale-attempted
// states a hand sale as the incident's one sale back to 98%, and
// ProposeApproval refuses it on a log that ended Normal or already records
// the attempt (ADR 0019, amended 2026-10-15), so each page that carries the
// hand-sale steps says to add it only where that tool, run on the same log,
// takes it, and otherwise to leave it out.
func TestAHandSalePageNamesTheFlagOnlyWhereTheToolAcceptsIt(t *testing.T) {
	refused := func(s *stream, tag string) {
		s.salePlanned(1, "sale-1")
		s.tagged(tag)
		s.saleRefused(1, "sale-1", event.RefusedBrokerHolding)
		s.tagged(tag)
	}
	withheld := func(reason string) func(*stream, string) {
		return func(s *stream, tag string) {
			s.saleWithheld(1, "sale-1", reason)
			s.tagged(tag)
		}
	}
	stale := func(s *stream, tag string) {
		s.staleSaleWithheld(1, "sale-1", true)
		s.tagged(tag)
	}
	urgent := func(s *stream, tag string) {
		s.marginAlarm(1, "u", event.MarginAlarmUrgent)
		s.caused("broker:u")
		s.saleWithheld(1, "sale-1", event.SaleWithheldStaleBrokerSnapshot)
		s.tagged(tag)
		s.caused("broker:u")
	}
	failed := func(s *stream, tag string) {
		s.incidentSaleReleased(tag)
		s.lifecycle(1, "life:end", "sale-1", event.OrderLifecycleStatusCanceled)
	}
	rejected := func(s *stream, _ string) { s.rejectedTwice() }
	for _, c := range []struct {
		name     string
		page     func(*stream, string)
		prefix   string
		incident bool // the account is Degraded on SPY and the sale is its
		spent    bool // the incident's sale was attempted before the page
		add      bool
	}{
		{name: "refused, the incident's", page: refused, prefix: "sale-refused:", incident: true},
		{name: "refused, an alarm's", page: refused, prefix: "sale-refused:"},
		{name: "failed, the incident's", page: failed, prefix: "sale-failed:", incident: true},
		{name: "failed, an alarm's", page: failed, prefix: "sale-failed:"},
		{name: "unreadable, the incident's", page: withheld(event.SaleWithheldUnreadable), prefix: "sale-by-hand:", incident: true},
		{name: "unreadable, an alarm's", page: withheld(event.SaleWithheldUnreadable), prefix: "sale-by-hand:"},
		{name: "unknown working sell, the incident's", page: withheld(event.SaleWithheldUnknownWorkingSell), prefix: "sale-by-hand:", incident: true},
		{name: "not positive, the incident's", page: withheld(event.SaleWithheldNotPositive), prefix: "sale-by-hand:", incident: true, add: true},
		{name: "not positive, an alarm's", page: withheld(event.SaleWithheldNotPositive), prefix: "sale-by-hand:"},
		{name: "stale, the incident's", page: stale, prefix: "missing-data:sale-withheld:", incident: true, add: true},
		{name: "stale, an engagement's", page: stale, prefix: "missing-data:sale-withheld:"},
		{name: "urgent alarm, the incident's", page: urgent, prefix: "margin-alarm:", incident: true, add: true},
		{name: "urgent alarm, the alarm's", page: urgent, prefix: "margin-alarm:"},
		{name: "two rejections, Normal", page: rejected, prefix: "replan-withheld:"},
		{name: "two rejections, Degraded on SPY", page: rejected, prefix: "replan-withheld:", incident: true, add: true},
		{name: "two rejections, the incident's sale spent", page: rejected, prefix: "replan-withheld:", incident: true, spent: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, tag := newStream(t), "alarm:u"
			if c.incident {
				tag = degradedIncident
				s.degraded(tag, "SPY")
			}
			if c.spent {
				s.salePlanned(0, "sale-0")
				s.tagged(tag)
			}
			c.page(s, tag)
			if err := proposeSaleAttempted(t, s); (err == nil) != c.add {
				t.Fatalf("the operator tool answers %v, want accepted = %v", err, c.add)
			}
			body := bodyOf(t, s, c.prefix)
			if got := strings.Contains(body, addsSaleAttempted); got != c.add {
				t.Errorf("the page says to add the flag = %v, want %v:\n%s", got, c.add, body)
			}
			if got := strings.Contains(body, leavesOutTheFlag); got == c.add {
				t.Errorf("the page says to leave the flag out = %v, want %v:\n%s", got, !c.add, body)
			}
			if want := c.incident && !c.add; strings.Contains(body, becauseAttempted) != want {
				t.Errorf("the page says the attempt is recorded = %v, want %v:\n%s", !want, want, body)
			}
			if want := !c.incident; strings.Contains(body, becauseNotIncidents) != want {
				t.Errorf("the page says the sale is not an incident's = %v, want %v:\n%s", !want, want, body)
			}
			if !strings.Contains(body, operatorApproveAsUser) || strings.Count(body, "operator approve") != strings.Count(body, "sudo -u ti-trader operator approve") {
				t.Errorf("operator approve is not run as ti-trader, who alone reads the engine's folder:\n%s", body)
			}
		})
	}
}

// bodyOf is the text of the one alert whose key starts with prefix.
func bodyOf(t *testing.T, s *stream, prefix string) string {
	t.Helper()
	var bodies []string
	for _, a := range alertsOf(t, s) {
		if strings.HasPrefix(a.Key, prefix) {
			bodies = append(bodies, a.Body)
		}
	}
	if len(bodies) != 1 {
		t.Fatalf("%d alerts keyed %s, want one", len(bodies), prefix)
	}
	return bodies[0]
}

// TestAnIncidentCarriedByTheApprovalTakesTheSameAdvice: a run that starts
// under an incident its approval carries records no state change, so the page
// reads the incident, and whether its sale was attempted, from the approval
// (ADR 0019, amended 2026-09-24, "The state survives a restart"). An incident
// that does not hold the instrument is not the one a hand sale belongs to.
func TestAnIncidentCarriedByTheApprovalTakesTheSameAdvice(t *testing.T) {
	for name, c := range map[string]struct {
		instrument     string
		attempted, add bool
	}{
		"unspent":            {"SPY", false, true},
		"spent":              {"SPY", true, false},
		"another instrument": {"QQQ", false, false},
	} {
		s := newStream(t)
		s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", day(0), event.OperatorRunApprovedPayload{
			AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64), ApprovedBy: "owner", ApprovedAt: day(0),
			Boost: event.BoostStateInForce{Latched: new(false)},
			IncidentInForce: &event.IncidentInForce{IncidentID: "state:earlier", State: event.EngineStateDegraded,
				ScopeInstrumentIDs: []string{c.instrument}, SaleAttempted: new(c.attempted)}})
		s.rejectedTwice()
		body := bodyOf(t, s, "replan-withheld:")
		if strings.Contains(body, addsSaleAttempted) != c.add || strings.Contains(body, leavesOutTheFlag) == c.add {
			t.Errorf("%s: want the flag added = %v:\n%s", name, c.add, body)
		}
	}
}

// TestTheStaleSalePageStopsTheProgramBeforeAnyHandSale: a sale withheld as
// stale leaves its attempt unspent, so the program can still sell from the
// next good snapshot, and the page gives the stops, the adapter then the
// engine, before any word of a sale by hand (states-and-kill-switch.md,
// "Selling by hand safely", step 1).
func TestTheStaleSalePageStopsTheProgramBeforeAnyHandSale(t *testing.T) {
	s := newStream(t)
	s.staleSaleWithheld(0, "sale-1", true)
	body := bodyOf(t, s, "missing-data:sale-withheld:")
	stopAdapter, stopEngine := strings.Index(body, "sudo systemctl stop ti-adapter-boost"), strings.Index(body, "sudo systemctl stop ti-engine@boost")
	sell := strings.Index(body, "only then sell")
	if stopAdapter < 0 || stopEngine < stopAdapter || sell < stopEngine {
		t.Errorf("the page does not stop the adapter, then the engine, before a hand sale:\n%s", body)
	}
	if strings.Contains(body, "sell by hand if it is needed") || !strings.Contains(body, "the program can still sell") {
		t.Errorf("the page orders a hand sale without the stops, or does not say the program can still sell:\n%s", body)
	}
	carriesHandSaleSteps(t, "stale", body)
}

// TestTheWaitingAlarmPageIsTrueWhenTheExtraSnapshotSellsOrFails: the adapter
// tries one extra full snapshot at once while the market is open, and the
// next scheduled one decides the sale if that fails (docs/manual/
// ibkr-adapter.md, "The extra full snapshot for an urgent sale"), so the page
// claims neither that the sale still waits nor that it waits for the close.
func TestTheWaitingAlarmPageIsTrueWhenTheExtraSnapshotSellsOrFails(t *testing.T) {
	s := newStream(t)
	s.marginAlarm(0, "u", event.MarginAlarmUrgent)
	s.caused("broker:u")
	s.saleWithheld(0, "sale-1", event.SaleWithheldStaleBrokerSnapshot)
	s.caused("broker:u")
	body := bodyOf(t, s, "margin-alarm:")
	for _, want := range []string{
		"look first for \"sale back to 98% released for sending\"",
		"tries one extra full snapshot at once",
		"if that fails, the next scheduled full snapshot, normally the one after the close, decides it",
		"while the alarm is still urgent",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not say %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "decides it again from the next full snapshot, normally the one after the close") {
		t.Errorf("the page still says the sale waits for the close:\n%s", body)
	}
}

// TestTheMissingMarkAdviceNamesEachAccountsAdapter: the title can name any
// account, and each IRA's adapter is an instance of the template unit
// (deploy/systemd), so the advice names both units.
func TestTheMissingMarkAdviceNamesEachAccountsAdapter(t *testing.T) {
	got := report.WhatToDo("ira: no recorded mark for SPY")
	if !strings.Contains(got, "journalctl -u ti-adapter-boost, or ti-adapter@<instance> for an IRA") {
		t.Errorf("the advice names only Boost's adapter: %q", got)
	}
}

// incidentSaleReleased is the sale back to 98% sale-1, tagged tag, planned
// and released to be sent.
func (s *stream) incidentSaleReleased(tag string) {
	s.salePlanned(0, "sale-1")
	s.tagged(tag)
	s.saleReleased(0, "sale-1", true)
	s.tagged(tag)
}

// retiredUnsent is the adapter's retirement of order client for account, a
// sale as salePlanned plans it.
func (s *stream) retiredUnsent(client, account string) {
	s.add(event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:"+client, day(1), event.OrderRetiredPayload{
		AccountID: account, ClientOrderID: client, InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95,
		Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: day(1)})
}

// carrying is the approval the run started from, with in in force.
func (s *stream) carrying(in *event.IncidentInForce) {
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", day(0), event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64), ApprovedBy: "owner", ApprovedAt: day(0),
		Boost: event.BoostStateInForce{Latched: new(false)}, IncidentInForce: in})
}

// TestThePageFollowsTheAttemptAsTheToolDoes: the attempt of the incident's
// sale is spent and taken back on the page by the tool's own rule: only by a
// retirement the engine applies, of the attempt this log planned (ADR 0019,
// amended 2026-10-17, reading 4; targetweight.RetirementVerdict). Every page
// is compared with ProposeApproval on the same log.
func TestThePageFollowsTheAttemptAsTheToolDoes(t *testing.T) {
	const tag = degradedIncident
	for _, c := range []struct {
		name  string
		build func(*stream)
		add   bool
	}{
		{"retired unsent", func(s *stream) {
			s.degraded(tag, "SPY")
			s.incidentSaleReleased(tag)
			s.retiredUnsent("sale-1", "joint")
		}, true},
		{"filled, then retired", func(s *stream) {
			s.degraded(tag, "SPY")
			s.incidentSaleReleased(tag)
			s.twFill(0, "fill:a", "sale-1", 20)
			s.retiredUnsent("sale-1", "joint")
		}, false},
		{"acknowledged, then retired", func(s *stream) {
			s.degraded(tag, "SPY")
			s.incidentSaleReleased(tag)
			s.lifecycle(0, "life:sub", "sale-1", event.OrderLifecycleStatusSubmitted)
			s.retiredUnsent("sale-1", "joint")
		}, false},
		{"released in dry-run, then retired", func(s *stream) {
			s.degraded(tag, "SPY")
			s.salePlanned(0, "sale-1")
			s.tagged(tag)
			s.saleReleased(0, "sale-1", false)
			s.tagged(tag)
			s.retiredUnsent("sale-1", "joint")
		}, false},
		{"never released, then retired", func(s *stream) {
			s.degraded(tag, "SPY")
			s.salePlanned(0, "sale-1")
			s.tagged(tag)
			s.retiredUnsent("sale-1", "joint")
		}, false},
		{"another account's retirement", func(s *stream) {
			s.degraded(tag, "SPY")
			s.incidentSaleReleased(tag)
			s.retiredUnsent("sale-1", "other")
		}, false},
		{"the approval's attempt, retired in this run", func(s *stream) {
			s.carrying(&event.IncidentInForce{IncidentID: tag, State: event.EngineStateDegraded, ScopeInstrumentIDs: []string{"SPY"},
				SaleAttempted: new(true), SaleClientOrderID: "sale-1"})
			s.saleReleased(0, "sale-1", true)
			s.tagged(tag)
			s.retiredUnsent("sale-1", "joint")
		}, false},
		{"another order retired", func(s *stream) {
			s.degraded(tag, "SPY")
			s.incidentSaleReleased(tag)
			s.saleReleased(0, "tw-other", true)
			s.retiredUnsent("tw-other", "joint")
		}, false},
		{"the incident widened by a later record", func(s *stream) {
			s.degraded(tag, "SPY")
			s.add(event.EngineStateEventType, event.EngineStateScopedVersion, "state:later", day(0), event.EngineStatePayload{
				State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "another", ScopeInstrumentIDs: []string{"QQQ", "SPY"}})
			s.incidentSaleReleased(tag)
		}, false},
		{"an ordinary order under the incident's tag", func(s *stream) {
			s.degraded(tag, "SPY")
			s.planned(0, "tw-a", 3)
			s.tagged(tag)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStream(t)
			c.build(s)
			s.rejectedTwice()
			if err := proposeSaleAttempted(t, s); (err == nil) != c.add {
				t.Fatalf("the operator tool answers %v, want accepted = %v", err, c.add)
			}
			body := bodyOf(t, s, "replan-withheld:")
			if strings.Contains(body, addsSaleAttempted) != c.add || strings.Contains(body, leavesOutTheFlag) == c.add {
				t.Errorf("want the page to add the flag = %v:\n%s", c.add, body)
			}
		})
	}
}

// TestAnIncidentOpenedAfterAnApprovalCarryingNoneIsTheOneRead: the tool
// folds the incident over the whole log, the run's approval carrying none in
// force changing nothing, and the page on the incident the run then opened
// agrees with it on that incident's sale. The approval is the run's second
// input, straight after the configuration (ADR 0027, amended 2026-10-17),
// so no incident can be open before it in the same log; one left open by an
// earlier run reaches this one only through its approval.
func TestAnIncidentOpenedAfterAnApprovalCarryingNoneIsTheOneRead(t *testing.T) {
	s := newStream(t)
	s.carrying(nil)
	s.degraded(degradedIncident, "SPY")
	s.saleWithheld(1, "sale-1", event.SaleWithheldNotPositive)
	s.tagged(degradedIncident)
	if err := proposeSaleAttempted(t, s); err != nil {
		t.Fatal(err)
	}
	if body := bodyOf(t, s, "sale-by-hand:"); !strings.Contains(body, addsSaleAttempted) {
		t.Errorf("the page does not add the flag the tool accepts:\n%s", body)
	}
}

// TestASpentSalesPageAllowsForTheAdaptersSettlement: operator approve
// -never-sent takes back the attempt of a sale the ended run's adapter never
// sent (ADR 0019, amended 2026-10-17, reading 4), and then the tool accepts
// -sale-attempted, so a page that says to leave it out names that exception.
func TestASpentSalesPageAllowsForTheAdaptersSettlement(t *testing.T) {
	s := newStream(t)
	s.degraded(degradedIncident, "SPY")
	s.incidentSaleReleased(degradedIncident)
	s.rejectedTwice()
	if err := proposeSaleAttempted(t, s); err == nil {
		t.Fatal("the tool accepts the flag on a spent attempt")
	}
	settled := event.NeverSentSettlement{Log: "run.log", Run: "run", InputID: "configuration", Evidence: event.NeverSentUnmarked,
		Retirement: event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "sale-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95,
			Reason: event.OrderRetiredByOwnerReason, Detail: "the run ended first", RetiredBy: "owner", RetiredAt: day(2)}}
	if err := proposeSaleAttempted(t, s, settled); err != nil {
		t.Fatalf("the tool refuses the flag with the settlement: %v", err)
	}
	if body := bodyOf(t, s, "replan-withheld:"); !strings.Contains(body, "Only if you also give -never-sent, and it settles this very sale as never sent, add -sale-attempted after all") {
		t.Errorf("the page says the tool always refuses the flag:\n%s", body)
	}
}

// TestTheFailedSalePageStopsTheProgramBeforeAnyHandSale: a sale IBKR ended
// unfilled may need a hand sale. The page gives the stops and leaves sizing
// to the owner after cancellation (states-and-kill-switch.md, "Selling by
// hand safely", steps 1 and 5).
func TestTheFailedSalePageStopsTheProgramBeforeAnyHandSale(t *testing.T) {
	s := newStream(t)
	s.incidentSaleReleased("alarm:u")
	s.twFill(0, "fill:a", "sale-1", 5)
	s.lifecycle(1, "life:end", "sale-1", event.OrderLifecycleStatusCanceled)
	body := bodyOf(t, s, "sale-failed:")
	carriesHandSaleSteps(t, "failed", body)
	stop := strings.Index(body, "sudo systemctl stop ti-adapter-boost, then sudo systemctl stop ti-engine@boost")
	if stop < 0 || strings.Contains(body[:max(stop, 0)], "; sell the remaining") || strings.Contains(body, "left to sell by hand") {
		t.Errorf("the page omits the stops or directs a sale from the log:\n%s", body)
	}
	for _, want := range []string{"15 unfilled in the log", "cross-check only", "After confirming nothing is working", "recalculate from IBKR", "'Selling by hand safely', step 5"} {
		if !strings.Contains(body, want) {
			t.Errorf("failed sale page lacks %q", want)
		}
	}
}

// TestTheHeldBackSellPageApprovesAsTheLogsUser: the engine's folder is
// readable by ti-trader alone, so the approval that clears the incident is
// run as that user (docs/manual/operator.md).
func TestTheHeldBackSellPageApprovesAsTheLogsUser(t *testing.T) {
	s := newIRAStream(t)
	s.engineState(1, event.EngineStateHalted, event.EngineStateReasonRiskLimitBreached)
	iraSkip(s, 2, event.OrderSkippedHeldByWorkingSells)
	got := heldBack(t, s)
	if len(got) != 1 || !strings.Contains(got[0].Body, "sudo -u ti-trader operator approve -clear-incident") {
		t.Errorf("pages = %+v, want the approval run as ti-trader", got)
	}
}
