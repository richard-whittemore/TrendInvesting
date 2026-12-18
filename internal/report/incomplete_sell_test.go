package report_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

func iraSell(clientID string) event.OrderReleasedPayload {
	o := releasedOrder(clientID, event.TradingModePaper)
	o.AccountID, o.InstrumentID, o.Side, o.Quantity = iraInstance, "AAA", event.OrderSideSell, 10
	return o
}

func (r *logRun) sellFill(n int, o event.OrderReleasedPayload, id string, qty int64) {
	at := day(n).Add(-time.Hour)
	r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:"+id, at,
		event.TargetWeightFillPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: id, InstrumentID: o.InstrumentID,
			Side: o.Side, Quantity: qty, Price: 100, FilledAt: at})
}

// TestASellStillIncompleteOnTheFirstSessionPagesOncePerSession: the IRA buys
// once sells finish, by fill or another accepted terminal event, then fits
// buys to settled cash (docs/manual/momentum.md; ADR 0026, point 2).
// An unfinished sell blocks that second phase. The page names the
// instrument and the shares outstanding, comes once per session while the
// sell is incomplete, and a completed sell pages nothing.
func TestASellStillIncompleteOnTheFirstSessionPagesOncePerSession(t *testing.T) {
	run := &logRun{t: t}
	sell, done := iraSell("tw-sell-a"), iraSell("tw-sell-b")
	run.session(0)
	run.release(0, sell)
	run.release(0, done)
	run.sellFill(1, done, "f-done", 10)
	run.sellFill(1, sell, "f-part", 4)

	alerts := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum)
	if len(alerts) != 0 {
		t.Fatalf("before any session has closed after the release: %+v", alerts)
	}
	run.session(1)
	alerts = report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum)
	if len(alerts) != 1 {
		t.Fatalf("first session after the release: %d pages, want one for the incomplete sell only: %+v", len(alerts), alerts)
	}
	a := alerts[0]
	if a.Kind != report.KindSellIncomplete || a.Severity != report.Urgent || a.AccountID != iraInstance {
		t.Errorf("page = %+v", a)
	}
	text := a.Title + "\n" + a.Body
	for _, want := range []string{"AAA", "6 shares", "tw-sell-a", "by hand", "ti-adapter@" + iraInstance} {
		if !strings.Contains(text, want) {
			t.Errorf("the page does not say %q:\n%s", want, text)
		}
	}
	if strings.Contains(strings.ToLower(text), "boost") {
		t.Errorf("the page names Boost:\n%s", text)
	}

	run.session(2)
	later := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum)
	if len(later) != 1 || later[0].Key == a.Key {
		t.Fatalf("a second session: %+v, want only the current session's page", later)
	}

	run.sellFill(3, sell, "f-rest", 6)
	run.session(3)
	if got := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("once completed no more pages: %d, want none", len(got))
	}
}

func TestACompletedOrRetiredSellAndABoostRunPageNothing(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.session(0)
	run.release(0, sell)
	run.sellFill(1, sell, "f-all", 10)
	run.session(1)
	if got := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("a completed sell paged: %+v", got)
	}
	open := &logRun{t: t}
	open.session(0)
	open.release(0, iraSell("tw-sell-c"))
	open.session(1)
	if got := report.IncompleteSellAlerts("joint", open.out, event.TargetWeightStrategyBoost); len(got) != 0 {
		t.Errorf("a Boost run paged an incomplete sell: %+v", got)
	}
}

// TestASellTheEngineReadsAsEndedPagesNothing: a sell ends by the venue's
// cancellation, a dry-run run's synthetic report, its retirement as never
// sent, or the owner's clearance (event.OrderReports), and then no session
// pages it; a record that does not read, and a buy, change nothing.
func TestASellTheEngineReadsAsEndedPagesNothing(t *testing.T) {
	at := day(1).Add(time.Hour)
	ends := map[string]func(r *logRun, o event.OrderReleasedPayload){
		"canceled": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "end", at,
				event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "7", InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
		},
		"synthetic": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindDecision, event.OrderLifecycleEventType, event.OrderLifecycleSyntheticVersion, "end", at,
				event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at,
					Message: "dry run: never sent", Synthetic: true})
		},
		"retired": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "end", at,
				event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
					Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over",
					RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at})
		},
		"cleared": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "end", at,
				event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: "targets", ClientOrderIDs: []string{o.ClientOrderID},
					Operator: "owner", Detail: "sold by hand"})
		},
	}
	for name, end := range ends {
		run := &logRun{t: t}
		sell := iraSell("tw-sell-a")
		run.session(0)
		run.release(0, sell)
		run.add(journal.KindDecision, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "buy", day(0), func() event.OrderReleasedPayload {
			b := releasedOrder("tw-buy", event.TradingModePaper)
			b.AccountID = iraInstance
			return b
		}())
		run.session(1)
		end(run, sell)
		run.add(journal.KindInput, event.SessionClosedEventType, 99, "unreadable", day(1), map[string]string{})
		run.session(2)
		got := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum)
		if len(got) != 0 {
			t.Errorf("%s: an ended sell paged: %+v", name, got)
		}
	}
}

// TestAFailedIRAFlexReaderIsWordedAsRunAgainByItsTimer: the Flex reader's page
// says its timer runs it again and gives its manual row.
func TestAFailedIRAFlexReaderIsWordedAsRunAgainByItsTimer(t *testing.T) {
	at := day(0)
	page := report.UnitFailedAlert("lightsail", "ti-flex@trad-ira.service", "0123456789abcdef0123456789abcdef", "refused", at)
	if !strings.Contains(page.Body, "Flex reader is run again by its timer") || strings.Contains(page.Body, "does not restart") ||
		!strings.Contains(page.Body, "docs/manual/reconciliation.md") {
		t.Errorf("the Flex reader's page:\n%s", page.Body)
	}
}

func TestIncompleteSellUsesCurrentQuantityAndEndsAfterFill(t *testing.T) {
	r := &logRun{t: t}
	o := iraSell("tw-current")
	r.session(0)
	r.release(0, o)
	r.session(1)
	if got := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum); len(got) != 1 {
		t.Fatal(got)
	}
	r.sellFill(2, o, "partial", 4)
	got := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum)
	if len(got) != 1 || !strings.Contains(got[0].Title, "6 shares outstanding") {
		t.Errorf("stale quantity: %+v", got)
	}
	r.sellFill(2, o, "rest", 6)
	if got := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("filled sell still pages: %+v", got)
	}
}

func TestRefusedSyntheticInputDoesNotEndSell(t *testing.T) {
	r := &logRun{t: t}
	o := iraSell("tw-refused")
	r.session(0)
	r.release(0, o)
	r.session(1)
	r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleSyntheticVersion, "refused", day(2), event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: day(2), Synthetic: true, Message: "refused input"})
	r.session(2)
	got := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum)
	if len(got) == 0 || !strings.Contains(got[len(got)-1].Key, day(2).Format(time.DateOnly)) {
		t.Fatalf("refused input ended sell: %+v", got)
	}
}

func TestIncompleteSellPageOrdersSafeHandSaleSteps(t *testing.T) {
	r := &logRun{t: t}
	r.session(0)
	r.release(0, iraSell("tw-safe"))
	r.session(1)
	body := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum)[0].Body
	last := -1
	for _, step := range []string{"sudo systemctl stop ti-adapter@trad-ira", "cancel the program's working order", "confirm no open order", "check this order's executions and the actual position", "'Selling by hand safely', step 5", "by hand", "record the hand sale"} {
		n := strings.Index(body, step)
		if n <= last {
			t.Errorf("missing or out-of-order %q: %s", step, body)
		}
		last = n
	}
	for _, want := range []string{"settled cash", "docs/manual/momentum.md", "withholds every month", "docs/runbooks/missed-rebalance.md", "rebalance-cleared"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q: %s", want, body)
		}
	}
}

// ADR 0026's session ordering and CONTEXT.md's order lifecycle leave an
// unfinished sell open when an older close is recorded but refused.
func TestRefusedOlderSessionDoesNotDropIncompleteSell(t *testing.T) {
	r := &logRun{t: t}
	r.session(0)
	r.release(0, iraSell("tw-older-session"))
	r.session(1)
	before := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum)
	if len(before) != 1 {
		t.Fatalf("before refused input: %+v", before)
	}
	for _, end := range []time.Time{day(0), day(1)} {
		r.add(journal.KindInput, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "redelivered:"+end.String(), day(2), event.SessionClosedPayload{PeriodEnd: end, InstrumentIDs: []string{"SPY"}})
		after := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum)
		if len(after) != 1 || after[0] != before[0] {
			t.Fatalf("refused close changed the open page: before=%+v after=%+v", before, after)
		}
	}
}

func TestIncompleteSellPageUsesInstanceAndNoBrokerNumber(t *testing.T) {
	r := &logRun{t: t}
	sell := iraSell("tw-broker-account")
	sell.AccountID = "DU0000001"
	r.session(0)
	r.release(0, sell)
	r.session(1)
	got := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum)
	if len(got) != 1 {
		t.Fatalf("pages: %+v", got)
	}
	page := got[0].Title + "\n" + got[0].Body
	for _, unit := range []string{"ti-adapter@trad-ira", "ti-engine@trad-ira"} {
		if !strings.Contains(page, unit) {
			t.Errorf("missing %s: %s", unit, page)
		}
	}
	if strings.Contains(page, "DU") {
		t.Errorf("broker number in page: %s", page)
	}
	if got[0].AccountID != sell.AccountID || !strings.HasSuffix(got[0].Key, "@"+sell.AccountID) {
		t.Errorf("incident lost its broker identity: %+v", got[0])
	}
}

// An unknown dashboard deployment must not guess stop commands (ADR 0019,
// "Alerting"; docs/live-trading/lessons-2026-10.md L8).
func TestIncompleteSellWithUnknownInstanceOmitsUnitCommands(t *testing.T) {
	r := &logRun{t: t}
	r.session(0)
	r.release(0, iraSell("tw-unknown"))
	r.session(1)
	for _, instance := range []string{"", "trad ira", "trad;ira", "trad/ira"} {
		got := report.IncompleteSellAlerts(instance, r.out, event.TargetWeightStrategyMomentum)
		if len(got) != 1 {
			t.Fatalf("pages: %+v", got)
		}
		body := got[0].Body
		if !strings.Contains(body, "instance unknown: run the reporter for the account to get the exact units") {
			t.Error("missing unknown-instance instruction")
		}
		for _, forbidden := range []string{"systemctl stop", "ti-adapter", "ti-engine"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("unknown instance contains %q", forbidden)
			}
		}
	}
}

// TestFractionalIncompleteSell keeps ADR 0026 D7-F's partial-fill difference
// exact all the way to the actionable incomplete-sell page.
func TestFractionalIncompleteSell(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("fractional-sale")
	sell.Quantity, sell.QuantityScale = 72500, 10000
	run.session(0)
	run.add(journal.KindDecision, event.OrderReleasedEventType, sell.SchemaVersion(), "release:fractional", day(0), sell)
	fill := event.TargetWeightFillPayload{AccountID: sell.AccountID, ClientOrderID: sell.ClientOrderID, FillID: "fractional-fill", InstrumentID: sell.InstrumentID, Side: sell.Side, Quantity: 35000, QuantityScale: 10000, Price: 100, FilledAt: day(1).Add(-time.Hour)}
	run.add(journal.KindInput, event.FillEventType, 6, "fractional-fill", fill.FilledAt, fill)
	run.session(1)
	got := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum)
	if len(got) != 1 || !strings.Contains(got[0].Title, "3.75 shares outstanding") || !strings.Contains(got[0].Body, "3.75 of its 7.25 shares") {
		t.Fatalf("fractional outstanding page: %+v", got)
	}
}

// D7-F configuration is readable once every quantity surface preserves its scale (ADR 0015).
func TestFractionalSummaryAcceptsFractionalConfiguration(t *testing.T) {
	s := newIRAStream(t)
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(s.out[0].Payload, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Execution.ShareQuantity = event.ShareQuantityFractional
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.out[0].Payload = raw
	s.out[0].PayloadHash = event.HashPayload(raw)
	s.out[0].SchemaVersion = cfg.SchemaVersion()
	if _, err := report.Summarize(s.out, "2025-01-28", "SPY"); err != nil {
		t.Fatalf("fractional summary: %v", err)
	}
}

func TestWholeShareSummaryRejectsFractionalRecord(t *testing.T) {
	s := newIRAStream(t)
	p := event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: iraInstance, QuantityScale: 10000, AsOf: day(0), NetLiquidation: 1000, Currency: "USD", Positions: []event.AccountPosition{{InstrumentID: "AAA", Quantity: 72500}}}, SettledCash: new(float64(100)), TotalCash: 100}
	s.add(event.AccountSnapshotEventType, p.SchemaVersion(), "fractional-snapshot", day(0), p)
	if _, err := report.Summarize(s.out, "2025-01-28", "SPY"); err == nil || !strings.Contains(err.Error(), "fractional") {
		t.Fatalf("fractional record in whole-share run must be refused: %v", err)
	}
}

func TestIncompleteSellIgnoresListingUnderAnotherOrdersVenue(t *testing.T) {
	for _, side := range []string{event.OrderSideSell, event.OrderSideBuy} {
		r := &logRun{t: t}
		r.session(0)
		a, b := iraSell("a"), iraSell("b")
		a.Side = side
		r.release(0, a)
		r.release(0, b)
		at := day(1)
		r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ended", at,
			event.LimitOrderLifecyclePayload{AccountID: a.AccountID, ClientOrderID: a.ClientOrderID, OrderID: "v", InstrumentID: a.InstrumentID, Side: a.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: a.Quantity, LimitPrice: a.LimitPrice, OccurredAt: at})
		snap := event.BrokerSnapshotPayload{AccountID: b.AccountID, AsOf: at, NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{{BrokerOrderID: "v", ClientOrderID: b.ClientOrderID, InstrumentID: b.InstrumentID, Side: b.Side, Status: event.BrokerOrderWorking, RemainingQuantity: b.Quantity}}}
		r.add(journal.KindInput, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "conflict", at, snap)
		p := event.OrderRetiredPayload{AccountID: b.AccountID, ClientOrderID: b.ClientOrderID, InstrumentID: b.InstrumentID, Side: b.Side, Quantity: b.Quantity, LimitPrice: b.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
		r.add(journal.KindInput, event.OrderRetiredEventType, p.SchemaVersion(), "retired", at, p)
		r.session(1)
		if alerts := report.IncompleteSellAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum); len(alerts) != 0 {
			t.Errorf("%s: refused snapshot prevented retirement", side)
		}
	}
}
