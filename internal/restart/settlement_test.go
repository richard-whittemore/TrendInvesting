package restart_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// sessionInput is the input whose committed reply released the decisions
// after it, recorded a second after its session's close.
func sessionInput(t *testing.T, id string) journal.Entry {
	entry := recorded(t, journal.KindInput, id, event.SessionClosedEventType, event.SessionClosedSchemaVersion, event.SessionClosedPayload{
		PeriodEnd: time.Date(2026, time.October, 17, 20, 0, 0, 0, time.UTC), InstrumentIDs: []string{"SPY"},
	})
	entry.Envelope.RecordedAt = time.Date(2026, time.October, 17, 20, 0, 1, 0, time.UTC)
	return entry
}

// neverSent is the adapter's settlement, for the ended run of run-1.log, of
// order client, a sale of 5 SPY at 90 that input session:1 released and the
// adapter never sent. Its run is endedWithAnUnsentSale's identity: that log
// holds no approval, so it is named by its first input, session:1, and that
// input's recorded time.
func neverSent(client string) event.NeverSentSettlement {
	return event.NeverSentSettlement{
		Log: "run-1.log", Run: "session:1@2026-10-17T20:00:01Z", InputID: "session:1", Evidence: event.NeverSentUnmarked,
		Retirement: event.OrderRetiredPayload{
			AccountID: "joint", ClientOrderID: client, InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 90,
			Reason: event.OrderRetiredByOwnerReason, Detail: "the run ended before the adapter sent it", RetiredBy: "owner",
			RetiredAt: time.Date(2026, time.October, 17, 21, 0, 0, 0, time.UTC),
		},
	}
}

// endedWithAnUnsentSale is a log that ended Halted after input session:1
// planned and released the incident's sale, joint-sale-1, which the adapter
// never sent.
func endedWithAnUnsentSale(t *testing.T) []journal.Entry {
	halted := engineStateEntry(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "x"})
	return []journal.Entry{sessionInput(t, "session:1"), halted, incidentSale(t, incidentID), saleReleased(t, "joint-sale-1")}
}

// TestASaleTheAdapterNeverSentIsNotAttemptedOnceSettled: the run ended with
// the incident's sale released and never sent, and the adapter's settlement
// says so; the engine's own retirement rule (targetweight.RetirementVerdict)
// applies it, so the approval states the sale not attempted and one of its
// sales retired, carrying the settlement as its evidence, and the fresh run
// tries it again under the next attempt's client order ID (ADR 0019,
// amended 2026-10-17, reading 4, as the owner's decision of 2026-10-22
// reads it; ADR 0026, point 2, "Order identity"). Without the settlement
// the attempt stays spent (fail closed, AGENTS.md).
func TestASaleTheAdapterNeverSentIsNotAttemptedOnceSettled(t *testing.T) {
	entries := endedWithAnUnsentSale(t)
	unsettled, err := restart.ReadEndState(entries, "joint", "run-1.log")
	if err != nil {
		t.Fatal(err)
	}
	if !unsettled.SaleAttempted || unsettled.SaleRetiredAttempts != 0 {
		t.Fatalf("unsettled: %+v, want the sale attempted", unsettled)
	}

	end, err := restart.ReadEndState(entries, "joint", "run-1.log", neverSent("joint-sale-1"))
	if err != nil {
		t.Fatal(err)
	}
	if end.SaleAttempted || end.SaleClientOrderID != "" || end.SaleRetiredAttempts != 1 || len(end.SaleSettlements) != 1 {
		t.Fatalf("settled: %+v, want the sale not attempted and one retired", end)
	}
	p, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: "joint", PreviousLog: "run-1.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("a", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 22, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	in := p.IncidentInForce
	if in == nil || *in.SaleAttempted || in.SaleRetiredAttempts != 1 || len(in.SaleSettlements) != 1 || in.SaleSettlements[0].Retirement.ClientOrderID != "joint-sale-1" {
		t.Fatalf("approval: %+v, want the sale not attempted, one retired, with its settlement", in)
	}
	if err := restart.CheckSaleAttempt(entries, p, "run-1.log"); err != nil {
		t.Errorf("CheckSaleAttempt = %v, want the approval accepted against the log", err)
	}
	// The settlement survives the approval file's own round trip.
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := event.DecodeOperatorRunApproved(raw); err != nil {
		t.Errorf("DecodeOperatorRunApproved = %v, want the proposed approval read back", err)
	}
}

// TestASaleTheAdapterSentStaysAttempted: a sale a venue named, reported
// executed or IBKR listed was sent, so it stays attempted; a settlement
// claiming it never sent is refused, naming the settlement, never read as a
// retirement (ADR 0019, amended 2026-10-15; fail closed, AGENTS.md).
func TestASaleTheAdapterSentStaysAttempted(t *testing.T) {
	for name, named := range map[string]journal.Entry{
		"reported": saleReported(t, "joint-sale-1"),
		"executed": fillOf(t, "joint-sale-1", "joint"),
		"listed":   saleListed(t, "joint-sale-1"),
	} {
		entries := append(endedWithAnUnsentSale(t), named)
		end, err := restart.ReadEndState(entries, "joint", "run-1.log")
		if err != nil || !end.SaleAttempted {
			t.Errorf("%s, no settlement: %+v %v, want the sale attempted", name, end, err)
		}
		if _, err := restart.ReadEndState(entries, "joint", "run-1.log", neverSent("joint-sale-1")); err == nil || !strings.Contains(err.Error(), "joint-sale-1") || !strings.Contains(err.Error(), "venue") {
			t.Errorf("%s, settled as never sent: %v, want the settlement refused", name, err)
		}
	}
}

// TestASettlementThatDoesNotMatchTheLogIsRefused: each settlement is checked
// against the approved log by the engine's retirement rule and the input
// that released the order; one that does not match refuses the approval
// with a named error, never ignored (fail closed, AGENTS.md). A settlement
// of another log is not this approval's, and is left out.
func TestASettlementThatDoesNotMatchTheLogIsRefused(t *testing.T) {
	entries := endedWithAnUnsentSale(t)
	type change func(*event.NeverSentSettlement)
	for _, c := range []struct {
		name   string
		change change
		want   string
	}{
		{"another input", func(s *event.NeverSentSettlement) { s.InputID = "session:9" }, "session:9"},
		{"another quantity", func(s *event.NeverSentSettlement) { s.Retirement.Quantity = 6 }, "released as"},
		{"another account", func(s *event.NeverSentSettlement) { s.Retirement.AccountID = "ira" }, "account"},
		{"an order never released", func(s *event.NeverSentSettlement) { s.Retirement.ClientOrderID = "joint-sale-9" }, "did not release"},
		{"unknown evidence", func(s *event.NeverSentSettlement) { s.Evidence = "probably" }, "evidence"},
		{"the adapter's own reason", func(s *event.NeverSentSettlement) {
			s.Retirement.Reason, s.Retirement.RetiredBy = event.OrderRetiredSessionOver, event.OrderRetiredByAdapter
		}, "owner"},
		{"no run", func(s *event.NeverSentSettlement) { s.Run = "" }, "no run"},
	} {
		s := neverSent("joint-sale-1")
		c.change(&s)
		if _, err := restart.ReadEndState(entries, "joint", "run-1.log", s); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "run-1.log") {
			t.Errorf("%s: ReadEndState = %v, want a refusal saying %q in run-1.log", c.name, err, c.want)
		}
	}
	twice := []event.NeverSentSettlement{neverSent("joint-sale-1"), neverSent("joint-sale-1")}
	if _, err := restart.ReadEndState(entries, "joint", "run-1.log", twice...); err == nil || !strings.Contains(err.Error(), "retired already") {
		t.Errorf("settled twice: %v, want the second refused", err)
	}
	retired := append(endedWithAnUnsentSale(t), retiredEntry(t, "joint-sale-1"))
	if _, err := restart.ReadEndState(retired, "joint", "run-1.log", neverSent("joint-sale-1")); err == nil || !strings.Contains(err.Error(), "retired already") {
		t.Errorf("retired in the log, then settled: %v, want the settlement refused", err)
	}
	other := neverSent("joint-sale-1")
	other.Log = "run-0.log"
	if end, err := restart.ReadEndState(entries, "joint", "run-1.log", other); err != nil || !end.SaleAttempted {
		t.Errorf("another log's settlement: %+v %v, want it left out and the sale attempted", end, err)
	}
}

// TestTheEngineChecksTheApprovalsSettlements: the engine reads the approval
// against the approved log with the same rule, so an approval stating the
// sale not attempted holds only with a settlement the log bears out; one
// whose settlement the log refutes, or that settles an order that is no
// sale of the incident, is refused (ADR 0019, amended 2026-10-15; fail
// closed, AGENTS.md).
func TestTheEngineChecksTheApprovalsSettlements(t *testing.T) {
	entries := endedWithAnUnsentSale(t)
	carried := func(settlements ...event.NeverSentSettlement) event.OperatorRunApprovedPayload {
		return event.OperatorRunApprovedPayload{AccountID: "joint", PreviousLog: "run-1.log", IncidentInForce: &event.IncidentInForce{
			IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false), SaleRetiredAttempts: len(settlements), SaleSettlements: settlements}}
	}
	if err := restart.CheckSaleAttempt(entries, carried(neverSent("joint-sale-1")), "run-1.log"); err != nil {
		t.Errorf("settled: %v, want accepted", err)
	}
	handSold := carried(neverSent("joint-sale-1"))
	handSold.IncidentInForce.SaleAttempted = new(true)
	if err := restart.CheckSaleAttempt(entries, handSold, "run-1.log"); err != nil {
		t.Errorf("settled, and a hand sale stated attempted: %v, want accepted", err)
	}
	if err := restart.CheckSaleAttempt(append(entries, saleReported(t, "joint-sale-1")), handSold, "run-1.log"); err == nil {
		t.Error("a hand sale stated attempted beside a settlement the log refutes: accepted, want the settlement still checked")
	}
	if err := restart.CheckSaleAttempt(entries, carried(), "run-1.log"); err == nil || !strings.Contains(err.Error(), "joint-sale-1") {
		t.Errorf("unsettled, stated not attempted: %v, want refused", err)
	}
	refuted := carried(neverSent("joint-sale-1"))
	if err := restart.CheckSaleAttempt(append(entries, saleReported(t, "joint-sale-1")), refuted, "run-1.log"); err == nil || !strings.Contains(err.Error(), "venue") {
		t.Errorf("a settlement the log refutes: %v, want refused", err)
	}
	buy := neverSent("tw-buy-1")
	buy.Retirement.Side = event.OrderSideBuy
	withBuy := append(endedWithAnUnsentSale(t), recorded(t, journal.KindDecision, "order-released:tw-buy-1", event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, event.OrderReleasedPayload{
		AccountID: "joint", PlanID: "order-planned:tw-buy-1", Tag: "d", ClientOrderID: "tw-buy-1", InstrumentID: "SPY", Side: event.OrderSideBuy,
		Quantity: 5, LimitPrice: 90, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 90, OrdersInDecision: 1},
	}))
	if err := restart.CheckSaleAttempt(withBuy, carried(neverSent("joint-sale-1"), buy), "run-1.log"); err == nil || !strings.Contains(err.Error(), "tw-buy-1") {
		t.Errorf("a settlement of an order that is no sale of the incident: %v, want refused", err)
	}
	// The operator tool carries only the incident's sales: a settled buy
	// beside the sale is checked and left out of the approval.
	end, err := restart.ReadEndState(withBuy, "joint", "run-1.log", neverSent("joint-sale-1"), buy)
	if err != nil || len(end.SaleSettlements) != 1 || end.SaleRetiredAttempts != 1 {
		t.Errorf("a settled buy beside the sale: %+v %v, want only the sale carried", end, err)
	}
}

// TestReadSettlementsReadsTheAdaptersLinesStrictly: the adapter's
// settlement file is read strictly, one settlement a line, every key
// stated once and none unknown; anything else, a key stated twice among
// them, since two runs or two orders in one line name no single release,
// refuses, naming the file and the
// line, rather than being read as no settlement (fail closed, AGENTS.md).
func TestReadSettlementsReadsTheAdaptersLinesStrictly(t *testing.T) {
	line := func(s event.NeverSentSettlement) string {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	good := line(neverSent("joint-sale-1"))
	got, err := restart.ReadSettlements([]byte(good+"\n\n"+line(neverSent("joint-sale-2"))+"\n"), "p.never-sent")
	if err != nil || len(got) != 2 || got[1].Retirement.ClientOrderID != "joint-sale-2" {
		t.Fatalf("ReadSettlements = %+v %v, want both lines", got, err)
	}
	if got, err := restart.ReadSettlements(nil, "p.never-sent"); err != nil || len(got) != 0 {
		t.Errorf("an empty file: %+v %v, want none", got, err)
	}
	for name, c := range map[string]struct{ raw, want string }{
		"not JSON":                  {good + "\nnot json\n", "line 2"},
		"an unknown key":            {strings.Replace(good, `"log"`, `"extra":1,"log"`, 1) + "\n", "line 1"},
		"a missing key":             {strings.Replace(good, `"evidence":"unmarked",`, "", 1) + "\n", "evidence"},
		"retirement null":           {`{"evidence":"unmarked","input_id":"session:1","log":"run-1.log","retirement":null,"run":"r"}` + "\n", "not an object"},
		"two values":                {good + good + "\n", "line 1"},
		"retirement not an object":  {strings.Replace(good, `"retirement":{`, `"retirement":5,"x":{`, 1) + "\n", "line 1"},
		"a retirement key missing":  {strings.Replace(good, `"side":"sell",`, "", 1) + "\n", "retirement.side"},
		"a value of the wrong type": {strings.Replace(good, `"quantity":5`, `"quantity":"5"`, 1) + "\n", "line 1"},
		"a run stated twice":        {strings.Replace(good, `"log"`, `"run":"operator-run-approved:run-0","log"`, 1) + "\n", `"run" twice`},
		"a retirement key twice":    {strings.Replace(good, `"side":"sell"`, `"side":"buy","side":"sell"`, 1) + "\n", `"retirement.side" twice`},
		"a key twice in a list":     {`{"evidence":[{"x":1,"x":2}]}` + "\n", `"evidence.x" twice`},
		"no comma between keys":     {`{"evidence":1 "log":2}` + "\n", "line 1"},
		"an object cut short":       {`{"evidence":"a"` + "\n", "line 1"},
		"no comma in a list":        {`{"evidence":[1 2]}` + "\n", "line 1"},
		"a list cut short":          {`{"evidence":["a"` + "\n", "line 1"},
		"a list":                    {`{"evidence":["a"]}` + "\n", "states no input_id"},
		"a key in other capitals":   {strings.Replace(good, `"log"`, `"Run":"operator-run-approved:run-0","log"`, 1) + "\n", "Run"},
	} {
		if _, err := restart.ReadSettlements([]byte(c.raw), "p.never-sent"); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "p.never-sent") {
			t.Errorf("%s: ReadSettlements = %v, want a refusal naming %q in p.never-sent", name, err, c.want)
		}
	}
}

// TestReadSettlementsRefusesDeepNesting requires a refusal at the first
// excessive container, before reading its malformed contents (fail closed,
// AGENTS.md rule 5).
func TestReadSettlementsRefusesDeepNesting(t *testing.T) {
	for _, line := range []string{
		strings.Repeat("[", 10000),
		`{"retirement":{"side":{"x":{!`,
	} {
		got, err := restart.ReadSettlements([]byte(line), "p.never-sent")
		if got != nil || err == nil || !strings.Contains(err.Error(), "p.never-sent line 1") || !strings.Contains(err.Error(), "nesting exceeds 3 levels") {
			t.Errorf("ReadSettlements = %v, %v, want a nesting refusal naming p.never-sent line 1", got, err)
		}
	}
}

// approvedRun is endedWithAnUnsentSale as a fresh run: the configuration,
// then its own run approval, operator-run-approved:run-1, then the run.
func approvedRun(t *testing.T) []journal.Entry {
	approval := approvalEntry(t, event.OperatorRunApprovedPayload{
		AccountID: "joint", PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC), Boost: event.BoostStateInForce{Latched: new(false)},
	})
	approval.Envelope.ID = "operator-run-approved:run-1"
	return started(append([]journal.Entry{approval}, endedWithAnUnsentSale(t)...)...)
}

// TestASettlementNamesTheRunThatReleasedTheOrder: a never-sent settlement
// names the run whose order it settles by that run's identity, the log's
// own run approval, which every fresh run records and a crash resume copies
// (ADR 0027, section 6), else its first committed input's ID and recorded
// time, as the adapter writes it (adapter/ibkr/relay.py run_identity). A
// settlement naming any other run is not of this log's release, even when
// its log's file name, input and order match, so it refuses the reading by
// name, never retires the order (fail closed, AGENTS.md).
func TestASettlementNamesTheRunThatReleasedTheOrder(t *testing.T) {
	unapproved := endedWithAnUnsentSale(t)
	unapprovedRun := "session:1@2026-10-17T20:00:01Z"
	approved := approvedRun(t)
	for _, c := range []struct {
		name    string
		entries []journal.Entry
		run     string
		ok      bool
	}{
		{"the approved run", approved, "operator-run-approved:run-1", true},
		{"an unapproved run, by its first input", unapproved, unapprovedRun, true},
		{"another approval", approved, "operator-run-approved:run-0", false},
		{"the approved run's first input", approved, "configuration@0001-01-01T00:00:00Z", false},
		{"an approval naming an unapproved run", unapproved, "operator-run-approved:run-1", false},
		{"another first input", unapproved, "session:2@2026-10-17T20:00:01Z", false},
		{"another recorded time", unapproved, "session:1@2026-10-17T20:00:02Z", false},
		{"the same time written otherwise", unapproved, "session:1@2026-10-17T20:00:01+00:00", false},
		{"no recorded time", unapproved, "session:1", false},
	} {
		s := neverSent("joint-sale-1")
		s.Run = c.run
		end, err := restart.ReadEndState(c.entries, "joint", "run-1.log", s)
		switch {
		case c.ok && (err != nil || end.SaleAttempted):
			t.Errorf("%s: ReadEndState = %+v %v, want the sale settled", c.name, end, err)
		case !c.ok && (err == nil || !strings.Contains(err.Error(), c.run) || !strings.Contains(err.Error(), "run-1.log")):
			t.Errorf("%s: ReadEndState = %v, want a refusal naming run %q and run-1.log", c.name, err, c.run)
		}
		if c.ok {
			continue
		}
		carried := event.OperatorRunApprovedPayload{AccountID: "joint", PreviousLog: "run-1.log", IncidentInForce: &event.IncidentInForce{
			IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false), SaleRetiredAttempts: 1, SaleSettlements: []event.NeverSentSettlement{s}}}
		if err := restart.CheckSaleAttempt(c.entries, carried, "run-1.log"); err == nil || !strings.Contains(err.Error(), c.run) {
			t.Errorf("%s: CheckSaleAttempt = %v, want the approval's settlement refused naming run %q", c.name, err, c.run)
		}
	}
	// One settlement of another run refuses the reading, even beside one of
	// this run.
	wrong := neverSent("joint-sale-1")
	wrong.Run = "operator-run-approved:run-0"
	if _, err := restart.ReadEndState(unapproved, "joint", "run-1.log", neverSent("joint-sale-1"), wrong); err == nil || !strings.Contains(err.Error(), wrong.Run) {
		t.Errorf("mixed settlements: ReadEndState = %v, want a refusal naming run %q", err, wrong.Run)
	}
	// A log with no committed input names no run, so it refuses by that
	// name rather than by the order it never released.
	s := neverSent("joint-sale-1")
	for _, entries := range [][]journal.Entry{nil, unapproved[1:]} {
		_, err := restart.ReadEndState(entries, "joint", "run-1.log", s)
		if err == nil || !strings.Contains(err.Error(), "begins with no committed input") || !strings.Contains(err.Error(), s.Run) || !strings.Contains(err.Error(), "run-1.log") {
			t.Errorf("a log of %d entries beginning with no input: ReadEndState = %v, want a refusal naming no committed input, run %q and run-1.log", len(entries), err, s.Run)
		}
		carried := event.OperatorRunApprovedPayload{AccountID: "joint", PreviousLog: "run-1.log", IncidentInForce: &event.IncidentInForce{
			IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(false), SaleRetiredAttempts: 1, SaleSettlements: []event.NeverSentSettlement{s}}}
		if err := restart.CheckSaleAttempt(entries, carried, "run-1.log"); err == nil || !strings.Contains(err.Error(), "begins with no committed input") || !strings.Contains(err.Error(), s.Run) {
			t.Errorf("a log of %d entries beginning with no input: CheckSaleAttempt = %v, want the approval's settlement refused naming no committed input and run %q", len(entries), err, s.Run)
		}
	}
}

// listingInput is broker snapshot input broker:listing holding raw as its
// payload, byte for byte.
func listingInput(raw string) journal.Entry {
	return journal.Entry{Kind: journal.KindInput, Envelope: event.Envelope{ID: "broker:listing", Type: event.BrokerSnapshotEventType,
		SchemaVersion: event.BrokerSnapshotSchemaVersion, Payload: json.RawMessage(raw)}}
}

// clearListing is a later, readable listing of the account with no open
// order, under its own input ID.
func clearListing() journal.Entry {
	e := listingInput(`{"account_id":"joint","open_orders":[]}`)
	e.Envelope.ID = "broker:clear"
	return e
}

// ambiguousListings are open-order listings, recorded after the incident's
// sale is released, that could name it although no row identifies it
// exactly: the listing is absent or declared unreadable, its declaration is
// malformed, a field the reading relies on is stated in another case, a
// row's identity is missing, empty, padded, stated twice or decoded lossily, or a row does not decode as a broker order. Each refuses
// the reading (ADR 0019, amended 2026-10-17, reading 4: a released order
// consumes the attempt unless retired as never sent; fail closed, AGENTS.md).
var ambiguousListings = map[string]string{
	"a null snapshot":                         `null`,
	"open orders left out":                    `{"account_id":"joint"}`,
	"open orders null":                        `{"account_id":"joint","open_orders":null}`,
	"open orders unreadable, absent":          `{"account_id":"joint","unreadable":["open-orders"]}`,
	"open orders unreadable, empty":           `{"account_id":"joint","unreadable":["open-orders"],"open_orders":[]}`,
	"unreadable of the wrong type":            `{"account_id":"joint","unreadable":"positions","open_orders":[]}`,
	"unreadable with a null element":          `{"account_id":"joint","unreadable":[null],"open_orders":[]}`,
	"unreadable with an empty element":        `{"account_id":"joint","unreadable":[""],"open_orders":[]}`,
	"unreadable with a number":                `{"account_id":"joint","unreadable":[1],"open_orders":[]}`,
	"unreadable in the wrong case":            `{"account_id":"joint","unreadable":["OPEN-ORDERS"],"open_orders":[]}`,
	"unreadable repeated":                     `{"account_id":"joint","unreadable":["positions","positions"],"open_orders":[]}`,
	"unreadable out of order":                 `{"account_id":"joint","unreadable":["positions","excess-liquidity"],"open_orders":[]}`,
	"unreadable stated twice":                 `{"account_id":"joint","unreadable":["open-orders"],"unreadable":[],"open_orders":[]}`,
	"unreadable under another case":           `{"account_id":"joint","Unreadable":["open-orders"],"open_orders":[]}`,
	"unreadable in capitals":                  `{"account_id":"joint","UNREADABLE":["open-orders"],"open_orders":[]}`,
	"the account under another case":          `{"Account_ID":"joint","open_orders":[]}`,
	"the list under another case":             `{"account_id":"joint","Open_Orders":[]}`,
	"a client ID under another case":          `{"account_id":"joint","open_orders":[{"Client_Order_ID":"joint-sale-1","instrument_id":"SPY"}]}`,
	"an instrument under another case":        `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","Instrument_ID":"SPY"}]}`,
	"a null row":                              `{"account_id":"joint","open_orders":[null]}`,
	"an empty row":                            `{"account_id":"joint","open_orders":[{}]}`,
	"a row with no client ID":                 `{"account_id":"joint","open_orders":[{"broker_order_id":"7","instrument_id":"SPY"}]}`,
	"a row with a null client ID":             `{"account_id":"joint","open_orders":[{"client_order_id":null,"instrument_id":"SPY"}]}`,
	"a row with an empty client ID":           `{"account_id":"joint","open_orders":[{"client_order_id":"","instrument_id":"SPY"}]}`,
	"the sale's ID with no instrument":        `{"account_id":"joint","open_orders":[{"broker_order_id":"7","client_order_id":"joint-sale-1"}]}`,
	"the sale's ID, instrument null":          `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":null}]}`,
	"the sale's ID, instrument empty":         `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":""}]}`,
	"no account":                              `{"open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"SPY"}]}`,
	"an empty account":                        `{"account_id":"","open_orders":[]}`,
	"a blank client ID":                       `{"account_id":"joint","open_orders":[{"client_order_id":"  ","instrument_id":"SPY"}]}`,
	"a padded client ID":                      `{"account_id":"joint","open_orders":[{"client_order_id":" joint-sale-1","instrument_id":"SPY"}]}`,
	"a blank account":                         `{"account_id":" ","open_orders":[]}`,
	"a padded account":                        `{"account_id":"joint ","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"SPY"}]}`,
	"a blank instrument":                      `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":" "}]}`,
	"a padded instrument":                     `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"SPY "}]}`,
	"a client ID stated twice":                `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","client_order_id":"other-1","instrument_id":"SPY"}]}`,
	"a client ID twice in another case":       `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","Client_Order_ID":"other-1","instrument_id":"SPY"}]}`,
	"an instrument stated twice":              `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"SPY","instrument_id":"QQQ"}]}`,
	"an exact row stated twice":               `{"account_id":"joint","open_orders":[{"client_order_id":"other-1","client_order_id":"joint-sale-1","instrument_id":"SPY"}]}`,
	"the account stated twice":                `{"account_id":"joint","account_id":"ira","open_orders":[]}`,
	"the list stated twice":                   `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"SPY"}],"open_orders":[]}`,
	"another order beside a partial row":      `{"account_id":"joint","open_orders":[{"client_order_id":"other-1","instrument_id":"SPY"},{"instrument_id":"SPY"}]}`,
	"the exact sale beside a partial row":     `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"SPY"},{"client_order_id":"other-1"}]}`,
	"a row whose side does not decode":        `{"account_id":"joint","open_orders":[{"client_order_id":"other-1","instrument_id":"QQQ","side":{}}]}`,
	"a row whose remainder does not decode":   `{"account_id":"joint","open_orders":[{"client_order_id":"other-1","instrument_id":"QQQ","remaining_quantity":"5"}]}`,
	"an unpaired surrogate in the instrument": `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"SP\ud800"}]}`,
	"an unpaired surrogate in the client ID":  `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-\udc00","instrument_id":"SPY"}]}`,
	"invalid UTF-8 in the client ID":          "{\"account_id\":\"joint\",\"open_orders\":[{\"client_order_id\":\"joint-sale-\xff\",\"instrument_id\":\"SPY\"}]}",
	"invalid UTF-8 in the account":            "{\"account_id\":\"joi\xc3nt\",\"open_orders\":[]}",
	"a scalar row":                            `{"account_id":"joint","open_orders":[1]}`,
	"a numeric client ID":                     `{"account_id":"joint","open_orders":[{"client_order_id":7,"instrument_id":"SPY"}]}`,
	"a numeric account":                       `{"account_id":7,"open_orders":[]}`,
	"open orders not a list":                  `{"account_id":"joint","open_orders":{}}`,
}

// TestSaleSettlementAfterMissingListingInstrument: after the incident's sale
// is released, a listing that could name it but does not identify it refuses
// both readings of the approval, naming the listing and the log, whether the
// sale is then settled by the adapter or retired in the log, even after a
// later clear listing, and whatever the approval states of the attempt or
// clears. A listing that identifies every row, or one recorded before the
// sale's release, does not (ADR 0019, amended 2026-10-17, reading 4; fail
// closed, AGENTS.md).
func TestSaleSettlementAfterMissingListingInstrument(t *testing.T) {
	carried := func(attempted bool, settlements ...event.NeverSentSettlement) event.OperatorRunApprovedPayload {
		return event.OperatorRunApprovedPayload{AccountID: "joint", IncidentInForce: &event.IncidentInForce{
			IncidentID: incidentID, State: event.EngineStateHalted, SaleAttempted: new(attempted), SaleRetiredAttempts: len(settlements), SaleSettlements: settlements}}
	}
	refused := func(t *testing.T, what string, err error) {
		t.Helper()
		for _, want := range []string{"broker:listing", "run-1.log", "may list order(s) joint-sale-1", "keep the adapter and engine stopped"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s = %v, want the listing refusal naming broker:listing in run-1.log, the sale and the instruction to keep both stopped (missing %q)", what, err, want)
				return
			}
		}
	}
	for name, raw := range ambiguousListings {
		for _, later := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/later clear listing %v", name, later), func(t *testing.T) {
				entries := append(endedWithAnUnsentSale(t), listingInput(raw))
				if later {
					entries = append(entries, clearListing())
				}
				_, err := restart.ReadEndState(entries, "joint", "run-1.log", neverSent("joint-sale-1"))
				refused(t, "ReadEndState with the settlement", err)
				refused(t, "CheckSaleAttempt carrying the settlement", restart.CheckSaleAttempt(entries, carried(false, neverSent("joint-sale-1")), "run-1.log"))
				refused(t, "CheckSaleAttempt stating the sale attempted", restart.CheckSaleAttempt(entries, carried(true), "run-1.log"))
				refused(t, "CheckSaleAttempt clearing the incident", restart.CheckSaleAttempt(entries, event.OperatorRunApprovedPayload{AccountID: "joint", IncidentID: incidentID}, "run-1.log"))
				retired := append(slices.Clone(entries), retiredEntry(t, "joint-sale-1"))
				_, err = restart.ReadEndState(retired, "joint", "run-1.log")
				refused(t, "ReadEndState with the retirement", err)
				refused(t, "CheckSaleAttempt after the retirement", restart.CheckSaleAttempt(retired, carried(false), "run-1.log"))
			})
		}
	}

	identified := map[string]string{
		"no open order":                       `{"account_id":"joint","open_orders":[]}`,
		"positions unreadable, no open order": `{"account_id":"joint","unreadable":["positions"],"open_orders":[]}`,
		"a null declaration":                  `{"account_id":"joint","unreadable":null,"open_orders":[]}`,
		"an empty declaration":                `{"account_id":"joint","unreadable":[],"open_orders":[]}`,
		"another client ID":                   `{"account_id":"joint","open_orders":[{"broker_order_id":"7","client_order_id":"other-1","instrument_id":"SPY"}]}`,
		"the sale's ID in another instrument": `{"account_id":"joint","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"QQQ"}]}`,
		"another account":                     `{"account_id":"ira","open_orders":[{"client_order_id":"joint-sale-1","instrument_id":"SPY"}]}`,
		"valid non-ASCII identity":            `{"account_id":"joint","open_orders":[{"client_order_id":"caf\u00e9-1","instrument_id":"\u00c9TF"}]}`,
	}
	for name, raw := range identified {
		t.Run(name, func(t *testing.T) {
			entries := append(endedWithAnUnsentSale(t), listingInput(raw))
			end, err := restart.ReadEndState(entries, "joint", "run-1.log", neverSent("joint-sale-1"))
			if err != nil || end.SaleAttempted || end.SaleRetiredAttempts != 1 || len(end.SaleSettlements) != 1 {
				t.Errorf("ReadEndState = %+v, %v, want the settled sale not attempted", end, err)
			}
			if err := restart.CheckSaleAttempt(entries, carried(false, neverSent("joint-sale-1")), "run-1.log"); err != nil {
				t.Errorf("CheckSaleAttempt = %v, want the settlement accepted", err)
			}
		})
	}

	// A listing at a snapshot version this build does not read cannot show
	// the sale absent, even when it looks clear.
	for _, version := range []uint32{0, 99} {
		t.Run(fmt.Sprintf("an apparently clear listing at version %d", version), func(t *testing.T) {
			listing := listingInput(`{"account_id":"joint","open_orders":[]}`)
			listing.Envelope.SchemaVersion = version
			entries := append(endedWithAnUnsentSale(t), listing)
			_, err := restart.ReadEndState(entries, "joint", "run-1.log", neverSent("joint-sale-1"))
			refused(t, "ReadEndState with the settlement", err)
			refused(t, "CheckSaleAttempt carrying the settlement", restart.CheckSaleAttempt(entries, carried(false, neverSent("joint-sale-1")), "run-1.log"))
			retired := append(slices.Clone(entries), retiredEntry(t, "joint-sale-1"))
			_, err = restart.ReadEndState(retired, "joint", "run-1.log")
			refused(t, "ReadEndState with the retirement", err)
		})
	}
	// An undecodable listing before any release is still refused as
	// undecodable.
	t.Run("an undecodable listing before the release", func(t *testing.T) {
		entries := append([]journal.Entry{listingInput(ambiguousListings["a scalar row"])}, endedWithAnUnsentSale(t)...)
		settlement := neverSent("joint-sale-1")
		settlement.Run = "broker:listing@0001-01-01T00:00:00Z" // the log's first input names its run
		if _, err := restart.ReadEndState(entries, "joint", "run-1.log", settlement); err == nil || !strings.Contains(err.Error(), "decode broker:listing in run-1.log") {
			t.Errorf("ReadEndState = %v, want the undecodable listing refused", err)
		}
	})
	// Each row that is not an object, except null, fails the listing's
	// decode, so the log is refused even before the release; a null row
	// decodes and is weighed only from the release on (docs/manual/restart.md,
	// "A listing that could name the sale").
	for name, rows := range map[string]string{"a text row": `["x"]`, "a true row": `[true]`, "a false row": `[false]`, "a list row": `[[]]`} {
		t.Run("before the release, "+name, func(t *testing.T) {
			entries := append([]journal.Entry{listingInput(`{"account_id":"joint","open_orders":` + rows + `}`)}, endedWithAnUnsentSale(t)...)
			settlement := neverSent("joint-sale-1")
			settlement.Run = "broker:listing@0001-01-01T00:00:00Z" // the log's first input names its run
			if _, err := restart.ReadEndState(entries, "joint", "run-1.log", settlement); err == nil || !strings.Contains(err.Error(), "decode broker:listing in run-1.log") {
				t.Errorf("ReadEndState = %v, want the undecodable listing refused", err)
			}
		})
	}
	t.Run("before the release, a null row", func(t *testing.T) {
		entries := append([]journal.Entry{listingInput(`{"account_id":"joint","open_orders":[null]}`)}, endedWithAnUnsentSale(t)...)
		settlement := neverSent("joint-sale-1")
		settlement.Run = "broker:listing@0001-01-01T00:00:00Z" // the log's first input names its run
		end, err := restart.ReadEndState(entries, "joint", "run-1.log", settlement)
		if err != nil || end.SaleAttempted || end.SaleRetiredAttempts != 1 {
			t.Errorf("ReadEndState = %+v, %v, want the settled sale not attempted", end, err)
		}
	})
	// A listing before the sale's release names no later order.
	t.Run("a partial listing before the release", func(t *testing.T) {
		entries := append([]journal.Entry{listingInput(ambiguousListings["the sale's ID with no instrument"])}, endedWithAnUnsentSale(t)...)
		settlement := neverSent("joint-sale-1")
		settlement.Run = "broker:listing@0001-01-01T00:00:00Z" // the log's first input names its run
		end, err := restart.ReadEndState(entries, "joint", "run-1.log", settlement)
		if err != nil || end.SaleAttempted || end.SaleRetiredAttempts != 1 {
			t.Errorf("ReadEndState = %+v, %v, want the settled sale not attempted", end, err)
		}
	})
	// Outside an incident a listing that could name an order being settled
	// as never sent refuses the reading too, even after a later clear
	// listing: it may name that order (ADR 0019, amended 2026-10-17,
	// reading 4; fail closed, AGENTS.md).
	for name, raw := range ambiguousListings {
		for _, later := range []bool{false, true} {
			t.Run(fmt.Sprintf("no incident, a settled release, %s/later clear listing %v", name, later), func(t *testing.T) {
				entries := []journal.Entry{sessionInput(t, "session:1"), saleReleased(t, "joint-sale-1"), listingInput(raw)}
				if later {
					entries = append(entries, clearListing())
				}
				_, err := restart.ReadEndState(entries, "joint", "run-1.log", neverSent("joint-sale-1"))
				refused(t, "ReadEndState with the settlement", err)
			})
		}
	}
	// Without an incident or a settlement the sale scan does not run.
	t.Run("a log with no incident and no settlement", func(t *testing.T) {
		entries := []journal.Entry{sessionInput(t, "session:1"), saleReleased(t, "joint-sale-1"), listingInput(ambiguousListings["the sale's ID with no instrument"])}
		if _, err := restart.ReadEndState(entries, "joint", "run-1.log"); err != nil {
			t.Errorf("ReadEndState = %v, want no sale scan", err)
		}
	})
}
