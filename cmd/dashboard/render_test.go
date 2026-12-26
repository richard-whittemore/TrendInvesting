package main

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

func TestDashboardSaysWhetherAReleasedOrderWasSent(t *testing.T) {
	var buf bytes.Buffer
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY", Orders: []report.OrderLine{
		{ClientOrderID: "tw-a", Side: event.OrderSideBuy, Quantity: 39, InstrumentID: "SPY", LimitPrice: 101, Status: report.OrderReleased, Send: true},
		{ClientOrderID: "tw-b", Side: event.OrderSideBuy, Quantity: 1, InstrumentID: "SPY", LimitPrice: 101, Status: report.OrderReleased},
		{ClientOrderID: "tw-c", Side: event.OrderSideBuy, Quantity: 2, InstrumentID: "SPY", LimitPrice: 101, Status: report.OrderRefused, Reason: "order-size"},
	}}
	if err := execPage(&buf, []account{{Summary: s}}); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	for _, want := range []string{"<td>tw-a</td><td>buy 39 SPY @ 101.00</td><td>released (send requested)</td>", "<td>tw-b</td><td>buy 1 SPY @ 101.00</td><td>released (not sent)</td>", "<td>refused</td><td>order-size</td>"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q:\n%s", want, body)
		}
	}
}

// boostRetired is the Orders card's status for a Boost order the log retires:
// the card reads the summary's strategy, so it never says the order was not
// sent and asks for the IBKR check by orderRef first (fail closed, AGENTS.md;
// docs/manual/alerts-and-dashboard.md, "Reading the figures").
const boostRetired = "retired, may have reached IBKR: check IBKR open orders and executions by orderRef before acting"

// TestDashboardListsABoostRetirementWithTheIBKRCheck: the Orders card reads the
// retirement from the log, as the daily summary does, so a Boost order the
// log retires is listed as retired, with the orderRef check, and never as
// not sent; only Momentum's says "retired without being sent".
func TestDashboardListsABoostRetirementWithTheIBKRCheck(t *testing.T) {
	released := event.OrderReleasedPayload{AccountID: "joint <b>", PlanID: "plan", Tag: "targets:0", ClientOrderID: "tw-b", InstrumentID: "SPY",
		Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 101, Mode: event.TradingModePaper, Send: true,
		Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, ExposureBefore: 0.5, ExposureAfter: 0.98, OrderFraction: 0.48, OrdersInDecision: 1}}
	retired := event.OrderRetiredPayload{AccountID: "joint <b>", ClientOrderID: "tw-b", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, LimitPrice: 101,
		Reason: event.OrderRetiredSessionOver, Detail: "its session is over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: t0}
	path := writeJournalWith(t, t.TempDir(),
		journal.Entry{Kind: journal.KindDecision, Envelope: envelope(t, 4, event.OrderReleasedEventType, released.SchemaVersion(), "release", released)},
		journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 5, event.OrderRetiredEventType, retired.SchemaVersion(), "retired", retired)})
	body := get(newHandlerFor([]string{path}, nil), http.MethodGet, "/").Body.String()
	if want := "<td>tw-b</td><td>buy 9 SPY @ 101.00</td><td>" + boostRetired + "</td><td>session over</td>"; !strings.Contains(body, want) {
		t.Errorf("page lacks %q:\n%s", want, body)
	}
	if strings.Contains(body, "without being sent") {
		t.Errorf("the page says a Boost order was not sent:\n%s", body)
	}
	line := report.OrderLine{ClientOrderID: "tw-b", Side: event.OrderSideBuy, Quantity: 9, InstrumentID: "SPY", LimitPrice: 101, Status: report.OrderRetired, Reason: event.OrderRetiredSessionOver}
	for strategy, want := range map[string]string{event.TargetWeightStrategyMomentum: "retired without being sent", "": boostRetired, "another": boostRetired} {
		var buf bytes.Buffer
		if err := execPage(&buf, []account{{Summary: report.Summary{AccountID: "ira", StrategyID: strategy, Date: "2024-01-02", Benchmark: "SPY", Orders: []report.OrderLine{line}}}}); err != nil {
			t.Fatal(err)
		}
		if want := "<td>tw-b</td><td>buy 9 SPY @ 101.00</td><td>" + want + "</td>"; !strings.Contains(buf.String(), want) {
			t.Errorf("%q: page lacks %q:\n%s", strategy, want, buf.String())
		}
	}
}

// TestTheDashboardShowsTheDayAfterARetiredSalesAmbiguousListing: the
// incident's sale X is released, its retirement T applied the next day, and a
// broker listing U that could name it comes the day after. The ordinary
// request shows U's later day, which lists no line for the sale and never
// calls it not sent; T's day is in its explicitly dated summary (manual,
// "Reading the figures").
func TestTheDashboardShowsTheDayAfterARetiredSalesAmbiguousListing(t *testing.T) {
	released := event.OrderReleasedPayload{AccountID: "joint <b>", PlanID: "plan", Tag: "targets:0", ClientOrderID: "sale-1", InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: 9, LimitPrice: 99, Mode: event.TradingModePaper, Send: true,
		Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, ExposureBefore: 1.5, ExposureAfter: 0.98, OrderFraction: 0.2, OrdersInDecision: 1, RiskReducing: true}}
	retiredAt := t0.AddDate(0, 0, 1)
	retired := event.OrderRetiredPayload{AccountID: "joint <b>", ClientOrderID: "sale-1", InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 9, LimitPrice: 99,
		Reason: event.OrderRetiredSessionOver, Detail: "its session is over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: retiredAt}
	retirement := envelope(t, 5, event.OrderRetiredEventType, retired.SchemaVersion(), "retired", retired)
	retirement.EventTime, retirement.RecordedAt = retiredAt, retiredAt
	listing := envelope(t, 6, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:unreadable", map[string]any{"account_id": "joint <b>", "open_orders": nil})
	listedAt := t0.AddDate(0, 0, 2)
	listing.EventTime, listing.RecordedAt = listedAt, listedAt
	path := writeJournalWith(t, t.TempDir(),
		journal.Entry{Kind: journal.KindDecision, Envelope: envelope(t, 4, event.OrderReleasedEventType, released.SchemaVersion(), "release", released)},
		journal.Entry{Kind: journal.KindInput, Envelope: retirement},
		journal.Entry{Kind: journal.KindInput, Envelope: listing})
	body := get(newHandlerFor([]string{path}, nil), http.MethodGet, "/").Body.String()
	if !strings.Contains(body, ", 2024-01-04, engine ") {
		t.Errorf("the page does not show U's day:\n%s", body)
	}
	if strings.Contains(body, "<td>sale-1</td>") || strings.Contains(body, "without being sent") {
		t.Errorf("U's day lists the sale or calls it not sent:\n%s", body)
	}
}

// TestDashboardNamesRetirementsItCouldNotRead: when the summary could not
// read the log's retirements, the Orders card says so beside its orders, as
// the daily summary does (manual, "Reading the figures").
func TestDashboardNamesRetirementsItCouldNotRead(t *testing.T) {
	var buf bytes.Buffer
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY", RetirementsNotRead: "a mark <b> not read"}
	if err := execPage(&buf, []account{{Summary: s}}); err != nil {
		t.Fatal(err)
	}
	if want := "Retirements not read: a mark &lt;b&gt; not read; an order retired today may show as released or not be listed: check IBKR"; !strings.Contains(buf.String(), want) {
		t.Errorf("page lacks %q:\n%s", want, buf.String())
	}
}

func TestDashboardShowsEveryTimeInUTC(t *testing.T) {
	eastern := time.FixedZone("EST", -5*3600)
	var buf bytes.Buffer
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY", HaveSnapshot: true, HoldingsAsOf: time.Date(2024, time.January, 2, 16, 0, 0, 0, eastern)}
	alerts := []alertView{{Kind: report.KindRefusal, Severity: report.Urgent, At: time.Date(2024, time.January, 2, 16, 5, 0, 0, eastern), Title: "t"}}
	if err := execPage(&buf, []account{{Summary: s, Alerts: alerts}}); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	if !strings.Contains(body, "as of 2024-01-02 21:00Z") || !strings.Contains(body, "<td>2024-01-02 21:05Z</td>") || strings.Contains(body, "16:0") {
		t.Fatalf("a time with an offset must be shown in UTC, as its Z says:\n%s", body)
	}
}

// TestDashboardShowsTheDaysWithheldSalesAndFillSides: the dashboard shows
// the summary the reporter sends, so a lapsed sale back to 98% and a
// target-weight fill's side appear on the page as in the daily summary.
func TestDashboardShowsTheDaysWithheldSalesAndFillSides(t *testing.T) {
	var buf bytes.Buffer
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY",
		Fills:         []report.FillLine{{InstrumentID: "SPY", Side: event.OrderSideSell, ClientOrderID: "sale-1", Quantity: 5, Price: 96}},
		SalesWithheld: []report.SaleWithheldLine{{ClientOrderID: "sale-1", InstrumentID: "SPY", Trigger: event.SaleTriggerExit, Reason: event.SaleWithheldLapsed, Detail: "the exit is no longer refused"}}}
	if err := execPage(&buf, []account{{Summary: s}}); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	for _, want := range []string{"<td>sell</td><td>SPY</td><td>5 @ 96.00</td><td>sale-1</td>", "<h3>Sales back to 98% withheld</h3>", "<td>sale-1</td><td>SPY</td><td>lapsed</td><td>exit</td><td>the exit is no longer refused</td>"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q:\n%s", want, body)
		}
	}
}

// TestDashboardShowsTheDaysSkippedTrades: a skipped trade is recorded so no
// planned trade disappears silently (ADR 0026, point 8), and the dashboard
// shows the summary the reporter sends, so each of the day's skips appears
// with its side, the shares the rule asked for and its reason.
func TestDashboardShowsTheDaysSkippedTrades(t *testing.T) {
	var buf bytes.Buffer
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY",
		Skipped: []report.SkippedLine{{ClientOrderID: "tw-a", InstrumentID: "SPY", Side: event.OrderSideBuy, Reason: event.OrderSkippedBelowOneShare, Shares: 0.004}}}
	if err := execPage(&buf, []account{{Summary: s}}); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	for _, want := range []string{"<h3>Trades skipped</h3>", "<td>tw-a</td><td>buy</td><td>SPY</td><td>0.004 shares</td><td>below-one-share</td>"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q:\n%s", want, body)
		}
	}
	buf.Reset()
	if err := execPage(&buf, []account{{Summary: report.Summary{AccountID: "joint"}}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "Trades skipped") {
		t.Error("a day with no skipped trade shows the section")
	}
}

// TestDashboardBoundsSkippedSharesDecimals: the recorded shares are the
// planner's unrounded float (ADR 0026, point 8), so 0.1+0.2 shows to the
// schema's six decimals, not as binary noise.
func TestDashboardBoundsSkippedSharesDecimals(t *testing.T) {
	a, b := 0.1, 0.2
	var buf bytes.Buffer
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY",
		Skipped: []report.SkippedLine{{ClientOrderID: "tw-n", InstrumentID: "SPY", Side: event.OrderSideBuy, Reason: event.OrderSkippedBelowOneShare, Shares: a + b}}}
	if err := execPage(&buf, []account{{Summary: s}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "<td>0.3 shares</td>") || strings.Contains(buf.String(), "0.30000000000000004") {
		t.Errorf("the page prints noise:\n%s", buf.String())
	}
}

// TestDashboardShowsAFractionalSkipsMoneyNotZeroShares: a fractional skip
// records requested_value and the increment (ADR 0026, D7-F), so its row
// states the money and the increment, escaped like its neighbours.
func TestDashboardShowsAFractionalSkipsMoneyNotZeroShares(t *testing.T) {
	var buf bytes.Buffer
	s := report.Summary{AccountID: "joint", Date: "2024-01-02", Benchmark: "SPY",
		Skipped: []report.SkippedLine{{ClientOrderID: "tw-f<b>", InstrumentID: "SPY", Side: event.OrderSideBuy, Reason: event.OrderSkippedBelowIncrement,
			QuantityScale: event.FractionalQuantityScale, RequestedValue: "0.4", FractionalIncrement: "0.01"}}}
	if err := execPage(&buf, []account{{Summary: s}}); err != nil {
		t.Fatal(err)
	}
	body := buf.String()
	if want := "<td>SPY</td><td>value 0.40 (increment 0.01 shares)</td><td>below-increment</td>"; !strings.Contains(body, want) {
		t.Errorf("page lacks %q:\n%s", want, body)
	}
	if strings.Contains(body, "0 shares") || strings.Contains(body, "tw-f<b>") {
		t.Errorf("page shows zero shares or unescaped text:\n%s", body)
	}
}
