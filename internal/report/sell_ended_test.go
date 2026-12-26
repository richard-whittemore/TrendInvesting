package report_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

func (r *logRun) sellCancel(at time.Time, o event.OrderReleasedPayload, status string) {
	r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "end:"+o.ClientOrderID, at,
		event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "7", InstrumentID: o.InstrumentID,
			Side: o.Side, Status: status, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
}

func (r *logRun) sellRetire(at time.Time, o event.OrderReleasedPayload) {
	r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retire:"+o.ClientOrderID, at,
		event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
			Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over",
			RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at})
}

func sellEnded(t *testing.T, r *logRun) []report.Alert {
	t.Helper()
	return report.SellEndedAlerts(iraInstance, r.out, event.TargetWeightStrategyMomentum)
}

// TestASellThatEndsUnfilledPagesOnceSayingWhatTheBuyPhaseDid: a momentum
// rebalance's sell that reaches a terminal state with shares still unsold
// pages once for that order, urgently, as capital safety: the buys wait for
// every sell to finish and then fit the cash available, and a retired sell
// means the buy phase never starts (docs/manual/momentum.md; ADR 0026,
// point 5, amended 2026-10-22).
func TestASellThatEndsUnfilledPagesOnceSayingWhatTheBuyPhaseDid(t *testing.T) {
	at := day(1).Add(-2 * time.Hour)
	cases := []struct {
		name     string
		end      func(r *logRun, o event.OrderReleasedPayload)
		how      string
		unsold   string
		buyPhase string
	}{
		{"cancelled", func(r *logRun, o event.OrderReleasedPayload) { r.sellCancel(at, o, event.OrderLifecycleStatusCanceled) },
			"cancelled", "10 shares", "the buys are planned now"},
		{"rejected", func(r *logRun, o event.OrderReleasedPayload) { r.sellCancel(at, o, event.OrderLifecycleStatusInvalid) },
			"rejected", "10 shares", "the buys are planned now"},
		{"part-filled", func(r *logRun, o event.OrderReleasedPayload) {
			r.sellFill(1, o, "f-part", 4)
			r.sellCancel(at.Add(30*time.Minute), o, event.OrderLifecycleStatusCanceled)
		}, "part-filled (4 of 10 shares), then cancelled", "6 shares", "the buys are planned now"},
		{"retired", func(r *logRun, o event.OrderReleasedPayload) { r.sellRetire(at, o) },
			"retired as never sent", "10 shares", "buy phase never starts"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			run := &logRun{t: t}
			sell := iraSell("tw-sell-a")
			run.session(0)
			run.release(0, sell)
			if got := sellEnded(t, run); len(got) != 0 {
				t.Fatalf("a working sell paged as ended: %+v", got)
			}
			c.end(run, sell)
			got := sellEnded(t, run)
			if len(got) != 1 {
				t.Fatalf("pages = %+v, want one", got)
			}
			a := got[0]
			if a.Kind != report.KindSellEnded || a.Severity != report.Urgent || a.Repeat || a.Standing {
				t.Errorf("page = %+v, want one urgent page", a)
			}
			if a.Class(false) != report.CapitalSafety || a.Class(true) != report.CapitalSafety {
				t.Errorf("class = %s/%s, want capital-safety", a.Class(false), a.Class(true))
			}
			if a.Key != "sell-ended:tw-sell-a@"+sell.AccountID {
				t.Errorf("key = %q, want one per order", a.Key)
			}
			text := a.Title + "\n" + a.Body
			for _, want := range []string{"AAA", c.how, c.unsold + " still held", c.buyPhase, "tw-sell-a",
				"check this order's executions and the actual position", "'Selling by hand safely', step 5",
				"docs/runbooks/missed-rebalance.md", "by hand", "fresh run", "rebalance-cleared", "ti-adapter@" + iraInstance} {
				if !strings.Contains(text, want) {
					t.Errorf("the page does not say %q:\n%s", want, text)
				}
			}
			if strings.Contains(strings.ToLower(text), "boost") {
				t.Errorf("the page names Boost:\n%s", text)
			}

			// Once only: later sessions and later records do not page again
			// under another key.
			run.session(1)
			run.session(2)
			later := sellEnded(t, run)
			if len(later) != 1 || later[0].Key != a.Key {
				t.Errorf("later firings = %+v, want the same single incident", later)
			}
		})
	}
}

// TestAFullyFilledClearedDryRunOrBoostSellPagesNothing: a sell that fills in
// full ended as planned; the owner's clearance is the owner's own act; a
// dry-run's synthetic cancel ends an order never sent (ADR 0026, point 3,
// "Mode"); a Boost run has no such sells; and a buy is not a sell.
func TestAFullyFilledClearedDryRunOrBoostSellPagesNothing(t *testing.T) {
	at := day(1).Add(time.Hour)
	ends := map[string]func(r *logRun, o event.OrderReleasedPayload){
		"filled": func(r *logRun, o event.OrderReleasedPayload) {
			r.sellFill(1, o, "f-a", 4)
			r.sellFill(1, o, "f-b", 6)
			// A cancel after the order completed is refused as on a terminal order.
			r.sellCancel(at, o, event.OrderLifecycleStatusCanceled)
		},
		"cleared": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", at,
				event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: "targets", ClientOrderIDs: []string{o.ClientOrderID},
					Operator: "owner", Detail: "sold by hand"})
		},
		"synthetic": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindDecision, event.OrderLifecycleEventType, event.OrderLifecycleSyntheticVersion, "end", at,
				event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at,
					Message: "dry run: never sent", Synthetic: true})
		},
		"refused synthetic input": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleSyntheticVersion, "end", at,
				event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at,
					Message: "refused input", Synthetic: true})
		},
		"not described": func(r *logRun, o event.OrderReleasedPayload) {
			o.Quantity = 3
			r.sellCancel(at, o, event.OrderLifecycleStatusCanceled)
		},
	}
	for name, end := range ends {
		run := &logRun{t: t}
		sell := iraSell("tw-sell-a")
		run.session(0)
		run.release(0, sell)
		end(run, sell)
		if got := sellEnded(t, run); len(got) != 0 {
			t.Errorf("%s: paged: %+v", name, got)
		}
	}

	buy := &logRun{t: t}
	b := releasedOrder("tw-buy", event.TradingModePaper)
	b.AccountID = iraInstance
	buy.session(0)
	buy.release(0, b)
	buy.sellCancel(at, b, event.OrderLifecycleStatusCanceled)
	if got := sellEnded(t, buy); len(got) != 0 {
		t.Errorf("a cancelled buy paged as a sell: %+v", got)
	}

	boost := &logRun{t: t}
	s := iraSell("tw-sell-c")
	boost.session(0)
	boost.release(0, s)
	boost.sellCancel(at, s, event.OrderLifecycleStatusCanceled)
	if got := report.SellEndedAlerts("joint", boost.out, event.TargetWeightStrategyBoost); len(got) != 0 {
		t.Errorf("a Boost run paged an ended sell: %+v", got)
	}
}

// TestAnEndedSellWhileAnotherSellWorksSaysTheBuysWait: the buys are planned
// only once every sell of the rebalance has finished, and never once one of
// its sells was retired (docs/manual/momentum.md; ADR 0026, point 5, amended
// 2026-10-22), so the page says so from the log as it stands.
func TestAnEndedSellWhileAnotherSellWorksSaysTheBuysWait(t *testing.T) {
	run := &logRun{t: t}
	first, second := iraSell("tw-sell-a"), iraSell("tw-sell-b")
	second.InstrumentID = "BBB"
	run.session(0)
	run.release(0, first)
	run.release(0, second)
	run.sellCancel(day(1).Add(-3*time.Hour), first, event.OrderLifecycleStatusCanceled)
	got := sellEnded(t, run)
	if len(got) != 1 || !strings.Contains(got[0].Body, "buys wait for the rebalance's other sells") {
		t.Fatalf("pages = %+v, want one saying the buys wait", got)
	}

	retired := &logRun{t: t}
	retired.session(0)
	retired.release(0, first)
	retired.release(0, second)
	retired.sellRetire(day(1).Add(-3*time.Hour), second)
	retired.sellCancel(day(1).Add(-2*time.Hour), first, event.OrderLifecycleStatusCanceled)
	got = sellEnded(t, retired)
	if len(got) != 2 {
		t.Fatalf("pages = %+v, want one per ended sell", got)
	}
	for _, a := range got {
		if !strings.Contains(a.Body, "buy phase never starts") {
			t.Errorf("a rebalance with a retired sell: %s", a.Body)
		}
	}
}

// TestAnEndedSellOfAClearedRebalanceSaysTheBuysAreNeverPlanned: the owner's
// clearance ends the rebalance's remaining sells and the engine plans
// nothing more for it, so its buy phase, if still pending, is never planned
// (ADR 0026, point 5; docs/runbooks/missed-rebalance.md, "A stuck
// rebalance"). The cleared sell itself pages nothing; the venue-cancelled one
// must not say the buys went ahead.
func TestAnEndedSellOfAClearedRebalanceSaysTheBuysAreNeverPlanned(t *testing.T) {
	run := &logRun{t: t}
	first, second := iraSell("tw-sell-a"), iraSell("tw-sell-b")
	second.InstrumentID = "BBB"
	run.session(0)
	run.release(0, first)
	run.release(0, second)
	run.sellCancel(day(1).Add(-3*time.Hour), first, event.OrderLifecycleStatusCanceled)
	at := day(1).Add(-2 * time.Hour)
	run.add(journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", at,
		event.RebalanceClearedPayload{AccountID: second.AccountID, AsOf: at, DecisionID: second.Tag, ClientOrderIDs: []string{second.ClientOrderID},
			Operator: "owner", Detail: "sold by hand"})
	got := sellEnded(t, run)
	if len(got) != 1 {
		t.Fatalf("pages = %+v, want one for the cancelled sell", got)
	}
	if body := got[0].Body; !strings.Contains(body, "The owner's clearance ended the rebalance's remaining sells, so its buy phase is never planned: the account holds that cash until the next month-end decides afresh.") || strings.Contains(body, "went ahead") {
		t.Errorf("a cleared rebalance's page: %s", body)
	}
}

// TestAStillWorkingSellThatLaterEndsHandsOverToTheEndedPage: while the sell
// works past a session the still-working page comes once per session; when
// it then ends with shares unsold, the still-working pages stop and the
// ended page comes once, saying the order is no longer working.
func TestAStillWorkingSellThatLaterEndsHandsOverToTheEndedPage(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.session(0)
	run.release(0, sell)
	run.session(1)
	if got := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum); len(got) != 1 {
		t.Fatalf("still-working pages = %+v, want one", got)
	}
	if got := sellEnded(t, run); len(got) != 0 {
		t.Fatalf("a working sell paged as ended: %+v", got)
	}
	run.sellCancel(day(2).Add(-4*time.Hour), sell, event.OrderLifecycleStatusCanceled)
	run.session(2)
	if got := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("still-working page after the sell ended: %+v", got)
	}
	got := sellEnded(t, run)
	if len(got) != 1 || !strings.Contains(got[0].Body, "no longer working") || !strings.Contains(got[0].Body, "still-working page") {
		t.Fatalf("ended pages = %+v, want one that supersedes the still-working page", got)
	}
}

func TestSellEndedPageNamesNoBrokerNumber(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-broker")
	sell.AccountID = "DU0000001"
	run.session(0)
	run.release(0, sell)
	run.sellCancel(day(1).Add(-time.Hour), sell, event.OrderLifecycleStatusCanceled)
	for _, instance := range []string{iraInstance, "", "trad;ira"} {
		got := report.SellEndedAlerts(instance, run.out, event.TargetWeightStrategyMomentum)
		if len(got) != 1 {
			t.Fatalf("%q: pages = %+v", instance, got)
		}
		page := got[0].Title + "\n" + got[0].Body
		if strings.Contains(page, "DU") {
			t.Errorf("%q: broker number in page: %s", instance, page)
		}
		if got[0].AccountID != sell.AccountID || !strings.HasSuffix(got[0].Key, "@"+sell.AccountID) {
			t.Errorf("%q: incident lost its broker identity: %+v", instance, got[0])
		}
		if instance == iraInstance {
			if !strings.Contains(page, "sudo systemctl stop ti-adapter@trad-ira") || !strings.Contains(page, "ti-engine@trad-ira") {
				t.Errorf("missing the instance's units: %s", page)
			}
		} else if !strings.Contains(page, "instance unknown") || strings.Contains(page, "systemctl stop") {
			t.Errorf("%q: an unknown instance must not guess units: %s", instance, page)
		}
	}
}

// TestFractionalSellEnded keeps ADR 0026 D7-F's partial-fill difference
// exact on the ended page.
func TestFractionalSellEnded(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("fractional-sale")
	sell.Quantity, sell.QuantityScale = 72500, 10000
	run.session(0)
	run.add(journal.KindDecision, event.OrderReleasedEventType, sell.SchemaVersion(), "release:fractional", day(0), sell)
	fill := event.TargetWeightFillPayload{AccountID: sell.AccountID, ClientOrderID: sell.ClientOrderID, FillID: "fractional-fill", InstrumentID: sell.InstrumentID, Side: sell.Side, Quantity: 35000, QuantityScale: 10000, Price: 100, FilledAt: day(1).Add(-3 * time.Hour)}
	run.add(journal.KindInput, event.FillEventType, 6, "fractional-fill", fill.FilledAt, fill)
	end := event.LimitOrderLifecyclePayload{AccountID: sell.AccountID, ClientOrderID: sell.ClientOrderID, OrderID: "7", InstrumentID: sell.InstrumentID,
		Side: sell.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: sell.Quantity, QuantityScale: sell.QuantityScale, LimitPrice: sell.LimitPrice, OccurredAt: day(1).Add(-2 * time.Hour)}
	run.add(journal.KindInput, event.OrderLifecycleEventType, end.SchemaVersion(), "end:fractional", end.OccurredAt, end)
	got := sellEnded(t, run)
	if len(got) != 1 || !strings.Contains(got[0].Title, "3.75 shares still held") || !strings.Contains(got[0].Body, "part-filled (3.5 of 7.25 shares), then cancelled") {
		t.Fatalf("fractional ended page: %+v", got)
	}
}

// TestTheLastSellCancelledThenItsBuysRetiredSaysNothingWasBought: the most
// common way a DAY sell ends unfilled is IBKR's end-of-day cancel. When it
// was the rebalance's last working sell the engine releases the buys at once,
// but orders go out only within their session's regular hours, so buys that
// reach the sender after the close are retired as session over, never sent,
// and the cash waits (docs/manual/momentum.md; ADR 0026, point 5, amended
// 2026-10-22; amendment of 2026-12-05, "orders go out only within their
// session's regular hours"). The page never says the buys went ahead when the
// log shows them retired, nor before any buy outcome is in the log.
func TestTheLastSellCancelledThenItsBuysRetiredSaysNothingWasBought(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.session(0)
	run.release(0, sell)
	run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)

	got := sellEnded(t, run)
	if len(got) != 1 {
		t.Fatalf("pages = %+v, want one", got)
	}
	planned := got[0].Body
	for _, want := range []string{"the buys are planned now", "if this report reached the engine within 5 minutes of the session's close or after it they are retired as session over, never sent"} {
		if !strings.Contains(planned, want) {
			t.Errorf("before any buy outcome the page does not say %q:\n%s", want, planned)
		}
	}
	if strings.Contains(planned, "went ahead") {
		t.Errorf("before any buy outcome the page says the buys went ahead:\n%s", planned)
	}

	buy := iraSell("tw-buy-a")
	buy.Side, buy.InstrumentID = event.OrderSideBuy, "CCC"
	run.add(journal.KindDecision, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "release:tw-buy-a", day(1).Add(time.Minute), buy)
	run.sellRetire(day(1).Add(2*time.Minute), buy)

	got = sellEnded(t, run)
	if len(got) != 1 || got[0].Key != "sell-ended:tw-sell-a@"+sell.AccountID {
		t.Fatalf("pages = %+v, want only the sell's page (a retired buy is not a sell)", got)
	}
	body := got[0].Body
	if !strings.Contains(body, "retired as session over (they reached the sender within 5 minutes of their session's close or after it), never sent") || !strings.Contains(body, "holds that cash until the next month-end") {
		t.Errorf("retired buys: the page does not say nothing was bought:\n%s", body)
	}
	if strings.Contains(body, "went ahead") || strings.Contains(body, "planned now") {
		t.Errorf("retired buys: the page says the buys went ahead or are planned:\n%s", body)
	}
	if got := report.IncompleteSellAlerts(iraInstance, run.out, event.TargetWeightStrategyMomentum); len(got) != 0 {
		t.Errorf("the buys changed the still-working pages: %+v", got)
	}
}

// TestTheLastSellCancelledThenItsBuysSentSaysTheBuyPhaseWentAhead: once a
// venue reports on a buy of the rebalance, by a lifecycle report or a fill,
// it was sent, so the buy phase went ahead on the cash available; a buy of it
// retired alongside is still named, since its cash waits.
func TestTheLastSellCancelledThenItsBuysSentSaysTheBuyPhaseWentAhead(t *testing.T) {
	at := day(1).Add(-3 * time.Hour)
	cases := map[string]struct {
		sent    func(r *logRun, b event.OrderReleasedPayload)
		retire  bool
		want    string
		notWant string
	}{
		"acknowledged": {sent: func(r *logRun, b event.OrderReleasedPayload) { r.acknowledge(b, at.Add(2*time.Minute)) },
			want: "the buy phase went ahead on the cash available", notWant: "retired"},
		"filled": {sent: func(r *logRun, b event.OrderReleasedPayload) { r.sellFill(1, b, "f-buy", 10) },
			want: "the buy phase went ahead on the cash available", notWant: "retired"},
		"one sent, one retired": {sent: func(r *logRun, b event.OrderReleasedPayload) { r.acknowledge(b, at.Add(2*time.Minute)) }, retire: true,
			want: "went ahead on the cash available, which lacks this sale's unsold proceeds, but 1 of its buys were retired as session over (they reached the sender within 5 minutes of their session's close or after it), never sent", notWant: "planned now"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			sell := iraSell("tw-sell-a")
			run.session(0)
			run.release(0, sell)
			run.sellCancel(at, sell, event.OrderLifecycleStatusCanceled)
			buy := iraSell("tw-buy-a")
			buy.Side, buy.InstrumentID = event.OrderSideBuy, "CCC"
			run.add(journal.KindDecision, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "release:tw-buy-a", at.Add(time.Minute), buy)
			c.sent(run, buy)
			if c.retire {
				other := buy
				other.ClientOrderID, other.InstrumentID = "tw-buy-b", "DDD"
				run.add(journal.KindDecision, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "release:tw-buy-b", at.Add(time.Minute), other)
				run.sellRetire(at.Add(3*time.Minute), other)
			}
			got := sellEnded(t, run)
			if len(got) != 1 || !strings.Contains(got[0].Body, c.want) || strings.Contains(got[0].Body, c.notWant) {
				t.Fatalf("pages = %+v, want one saying %q", got, c.want)
			}
		})
	}
}

// retireOrder records a retirement of a released order with the given reason,
// under an event ID of its own so a redelivery can be recorded twice.
func (r *logRun) retireOrder(id string, at time.Time, o event.OrderReleasedPayload, reason, by string) {
	r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, id, at,
		event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
			Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: reason, Detail: reason, RetiredBy: by, RetiredAt: at})
}

func (r *logRun) releaseBuy(at time.Time, id, instrument string) event.OrderReleasedPayload {
	b := iraSell(id)
	b.Side, b.InstrumentID = event.OrderSideBuy, instrument
	r.add(journal.KindDecision, event.OrderReleasedEventType, event.OrderReleasedSchemaVersion, "release:"+id, at, b)
	return b
}

// TestARetirementTheEngineRefusesPagesNothingAndDoesNotStopTheBuyPhase: a
// sell retirement is read by the rule the engine applies
// (event.OrderReports.Retire): one that does not describe the order as
// released, or that follows a venue report on it (the order was sent), ends
// nothing, so it pages nothing and the rebalance's buy phase is not said to
// be never started (ADR 0026, amendment of 2026-10-22, "an order the adapter
// can never send is retired").
func TestARetirementTheEngineRefusesPagesNothingAndDoesNotStopTheBuyPhase(t *testing.T) {
	at := day(1).Add(-3 * time.Hour)
	cases := map[string]func(r *logRun, o event.OrderReleasedPayload){
		"does not describe the sell": func(r *logRun, o event.OrderReleasedPayload) {
			o.Quantity = 3
			r.sellRetire(at, o)
		},
		"after an acknowledgement": func(r *logRun, o event.OrderReleasedPayload) {
			r.acknowledge(o, at)
			r.sellRetire(at.Add(time.Minute), o)
		},
	}
	for name, refused := range cases {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			a, b := iraSell("tw-sell-a"), iraSell("tw-sell-b")
			b.InstrumentID = "BBB"
			run.session(0)
			run.release(0, a)
			run.release(0, b)
			refused(run, a)
			if got := sellEnded(t, run); len(got) != 0 {
				t.Fatalf("a retirement the engine refuses paged: %+v", got)
			}
			run.sellCancel(at.Add(time.Hour), b, event.OrderLifecycleStatusCanceled)
			got := sellEnded(t, run)
			if len(got) != 1 || got[0].Key != "sell-ended:tw-sell-b@"+b.AccountID {
				t.Fatalf("pages = %+v, want only the cancelled sell's", got)
			}
			if strings.Contains(got[0].Body, "never starts") {
				t.Errorf("a refused retirement stopped the buy phase:\n%s", got[0].Body)
			}
		})
	}
}

// TestARedeliveredBuyRetirementIsCountedOnce: the same buy's retirement
// recorded twice is one retired buy, not two.
func TestARedeliveredBuyRetirementIsCountedOnce(t *testing.T) {
	at := day(1).Add(-3 * time.Hour)
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.session(0)
	run.release(0, sell)
	run.sellCancel(at, sell, event.OrderLifecycleStatusCanceled)
	sent := run.releaseBuy(at.Add(time.Minute), "tw-buy-a", "CCC")
	run.acknowledge(sent, at.Add(2*time.Minute))
	lost := run.releaseBuy(at.Add(time.Minute), "tw-buy-b", "DDD")
	run.retireOrder("retire:tw-buy-b", at.Add(3*time.Minute), lost, event.OrderRetiredSessionOver, event.OrderRetiredByAdapter)
	run.retireOrder("retire:tw-buy-b:again", at.Add(4*time.Minute), lost, event.OrderRetiredSessionOver, event.OrderRetiredByAdapter)

	got := sellEnded(t, run)
	if len(got) != 1 || !strings.Contains(got[0].Body, "but 1 of its buys were retired as session over") {
		t.Fatalf("pages = %+v, want the one retired buy counted once", got)
	}
}

// TestBuysRetiredForMixedReasonsAreNamedAsNeverSent: the session-over wording
// is used only when every retired buy was retired for that reason; an owner's
// retirement beside one takes the plain wording (ADR 0026, amendment of
// 2026-10-22).
func TestBuysRetiredForMixedReasonsAreNamedAsNeverSent(t *testing.T) {
	at := day(1).Add(-3 * time.Hour)
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.session(0)
	run.release(0, sell)
	run.sellCancel(at, sell, event.OrderLifecycleStatusCanceled)
	late := run.releaseBuy(at.Add(time.Minute), "tw-buy-a", "CCC")
	owner := run.releaseBuy(at.Add(time.Minute), "tw-buy-b", "DDD")
	run.retireOrder("retire:a", at.Add(2*time.Minute), late, event.OrderRetiredSessionOver, event.OrderRetiredByAdapter)
	run.retireOrder("retire:b", at.Add(3*time.Minute), owner, event.OrderRetiredByOwnerReason, "owner")

	got := sellEnded(t, run)
	if len(got) != 1 || !strings.Contains(got[0].Body, "its buys were retired as never sent, so nothing was bought") || strings.Contains(got[0].Body, "session over") {
		t.Fatalf("pages = %+v, want the plain never-sent wording", got)
	}
}

// momentumDecision records a momentum month-end decision with the given
// outcome under id, as the engine journals it.
func (r *logRun) momentumDecision(id string, m int, outcome string) {
	p := iraDecision(m)
	if outcome == event.TargetsOutcomeWithheld {
		p.Outcome, p.Targets, p.WithheldReason, p.Detail = outcome, nil, event.WithheldRebalanceInProgress, "a rebalance is in progress"
	}
	r.add(journal.KindDecision, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, id, monthEnd(m), p)
}

// TestAnEndedSellIsCurrentOnlyUntilTheNextDecidedRebalance: the page and the
// dashboard card for a sell that ended unsold say "the next month-end decides
// afresh from IBKR's holdings" (docs/manual/alerts-and-dashboard.md, the
// sell-ended row), so once a later decided month-end rebalance of the same
// account is recorded the ended sell is history: the dashboard lists it no
// more. Its page is still returned, marked history, so a reporter that has
// not yet delivered it pages it once (ADR 0026, amendment of 2026-12-05, "a
// Momentum sell that ends unfilled pages once"). A withheld decision decides
// nothing, so the ended sell stays current through it; its own rebalance's
// decision, recorded before it, does not end it.
func TestAnEndedSellIsCurrentOnlyUntilTheNextDecidedRebalance(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.momentumDecision(sell.Tag, 1, event.TargetsOutcomeDecided)
	run.session(0)
	run.release(0, sell)
	run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
	if got := sellEnded(t, run); len(got) != 1 || got[0].History {
		t.Fatalf("pages = %+v, want the ended sell, current", got)
	}
	run.momentumDecision("targets:withheld", 2, event.TargetsOutcomeWithheld)
	if got := sellEnded(t, run); len(got) != 1 || got[0].History {
		t.Fatalf("after a withheld decision pages = %+v, want the ended sell still current", got)
	}
	run.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
	got := sellEnded(t, run)
	if len(got) != 1 || !got[0].History || got[0].Key != "sell-ended:tw-sell-a@"+sell.AccountID {
		t.Fatalf("after the next decided rebalance pages = %+v, want the ended sell marked history", got)
	}

	// The next rebalance's own ended sell is current, and only it.
	next := iraSell("tw-sell-b")
	next.Tag = "targets:next"
	run.release(3, next)
	run.sellRetire(day(4), next)
	got = sellEnded(t, run)
	if len(got) != 2 || !got[0].History || got[1].History || got[1].Key != "sell-ended:tw-sell-b@"+next.AccountID {
		t.Fatalf("pages = %+v, want the first sell history and only the next rebalance's ended sell current", got)
	}
}

// TestAnEndedSellStaysCurrentThroughWhatDecidesNothingAfresh: only a later
// decided month-end rebalance of the same account, of a decision session
// later than the sell's own, makes an ended sell history; anything else may leave
// the shares still held, so the sell stays current (fail closed). The
// owner's clearance supersedes nothing (docs/manual/alerts-and-dashboard.md,
// the sell-ended row), nor does the sell's own decision recorded again, a
// decided record of another account or of another strategy, or one the
// reporter cannot read.
func TestAnEndedSellStaysCurrentThroughWhatDecidesNothingAfresh(t *testing.T) {
	cases := map[string]func(r *logRun, o event.OrderReleasedPayload){
		// Accepted: a second sell of the rebalance is still working, and the
		// clearance names exactly it (event.OrderReports.Clear).
		"clearance": func(r *logRun, o event.OrderReleasedPayload) {
			working := iraSell("tw-sell-b")
			working.InstrumentID = "BBB"
			r.release(0, working)
			r.add(journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", day(2),
				event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: day(2), DecisionID: o.Tag, ClientOrderIDs: []string{working.ClientOrderID},
					Operator: "owner", Detail: "sold by hand"})
			if got := sellEnded(r.t, r); len(got) != 1 || !got[0].History && !strings.Contains(got[0].Body, "The owner's clearance ended the rebalance's remaining sells") {
				r.t.Fatalf("pages = %+v, want the clearance accepted", got)
			}
		},
		"own decision recorded again": func(r *logRun, o event.OrderReleasedPayload) {
			r.momentumDecision(o.Tag, 1, event.TargetsOutcomeDecided)
		},
		"another account": func(r *logRun, o event.OrderReleasedPayload) {
			p := iraDecision(3)
			p.AccountID = "other-account"
			r.add(journal.KindDecision, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:other", monthEnd(3), p)
		},
		"another strategy": func(r *logRun, o event.OrderReleasedPayload) {
			p := event.TargetsDecidedPayload{AccountID: o.AccountID, StrategyID: event.TargetWeightStrategyBoost, DecisionTime: monthEnd(3), SessionPeriodEnd: monthEnd(3),
				Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}},
				Boost: event.BoostFigures{InstrumentID: "SPY", Close: 100}}
			if err := p.Validate(); err != nil {
				r.t.Fatalf("the Boost decision must be readable, so only its strategy keeps the sell current: %v", err)
			}
			r.add(journal.KindDecision, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, "targets:boost", monthEnd(3), p)
		},
		"unknown schema version": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindDecision, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion+99, "targets:future", monthEnd(3), iraDecision(3))
		},
	}
	for name, after := range cases {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			sell := iraSell("tw-sell-a")
			run.momentumDecision(sell.Tag, 1, event.TargetsOutcomeDecided)
			run.session(0)
			run.release(0, sell)
			run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
			after(run, sell)
			if got := sellEnded(t, run); len(got) != 1 || got[0].History {
				t.Fatalf("pages = %+v, want the ended sell still current", got)
			}
		})
	}
}

// TestAnEndedSellStaysCurrentThroughItsOwnRebalancesWithheldPicksRecord: the
// buy phase of the sell's own rebalance records a copy of its decision under
// "<decision ID>:withheld-picks" when a buy has no mark, after the sells have
// ended. That copy is of the same decision session, so nothing has decided
// afresh and the shares may still be held: the sell stays current. Only a
// decision of a later session ends the card (docs/manual/alerts-and-dashboard.md,
// the sell-ended row).
func TestAnEndedSellStaysCurrentThroughItsOwnRebalancesWithheldPicksRecord(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.momentumDecision(sell.Tag, 1, event.TargetsOutcomeDecided)
	run.session(0)
	run.release(0, sell)
	run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
	run.momentumDecision(sell.Tag+":withheld-picks", 1, event.TargetsOutcomeDecided)
	if got := sellEnded(t, run); len(got) != 1 || got[0].History {
		t.Fatalf("after its own rebalance's withheld-picks record pages = %+v, want the ended sell still current", got)
	}
	run.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
	if got := sellEnded(t, run); len(got) != 1 || !got[0].History {
		t.Fatalf("after a later decided rebalance pages = %+v, want the ended sell marked history", got)
	}
}

// TestAnEndedSellStaysCurrentWhenItsOwnDecisionSessionCannotBeTold: a sell
// whose own decision the reporter cannot read, or finds recorded with two
// sessions, has no session to compare a later decision with, so no decision can be shown to be later and the sell
// stays current (fail closed; docs/manual/alerts-and-dashboard.md, the
// sell-ended row). The rule holds whatever the order of the records: the
// sell's own decision recorded again with another session after the later
// decision leaves it current too.
func TestAnEndedSellStaysCurrentWhenItsOwnDecisionSessionCannotBeTold(t *testing.T) {
	none := func(*logRun, string) {}
	cases := map[string]struct{ before, after func(r *logRun, tag string) }{
		"own decision unreadable": {func(r *logRun, tag string) {
			r.add(journal.KindDecision, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion+99, tag, monthEnd(1), iraDecision(1))
		}, none},
		"own decision absent": {none, none},
		"own decision recorded with two sessions": {func(r *logRun, tag string) {
			r.momentumDecision(tag, 1, event.TargetsOutcomeDecided)
			r.momentumDecision(tag, 2, event.TargetsOutcomeDecided)
		}, none},
		"own decision recorded again with another session after the later decision": {func(r *logRun, tag string) {
			r.momentumDecision(tag, 1, event.TargetsOutcomeDecided)
		}, func(r *logRun, tag string) {
			r.momentumDecision(tag, 2, event.TargetsOutcomeDecided)
		}},
	}
	for name, own := range cases {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			sell := iraSell("tw-sell-a")
			own.before(run, sell.Tag)
			run.session(0)
			run.release(0, sell)
			run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
			run.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
			own.after(run, sell.Tag)
			if got := sellEnded(t, run); len(got) != 1 || got[0].History {
				t.Fatalf("pages = %+v, want the ended sell still current", got)
			}
		})
	}
}

// TestAnEndedSellStaysCurrentWhenALaterDecisionsSessionCannotBeTold: the
// fail-closed rule holds for the later decision's side too. A later decision
// ID recorded with two different sessions tells none, whether its other
// record comes after it or before the sell ended, since the sessions are
// compared only once every record is read, so the sell stays current
// (docs/manual/alerts-and-dashboard.md, the sell-ended row). A later
// decision the reporter cannot read, the only way its session can be unread
// (a session that is not a date fails the record's validation), is
// TestAnEndedSellStaysCurrentThroughWhatDecidesNothingAfresh's "unknown
// schema version" case.
func TestAnEndedSellStaysCurrentWhenALaterDecisionsSessionCannotBeTold(t *testing.T) {
	none := func(*logRun) {}
	cases := map[string]struct{ beforeEnd, afterEnd func(r *logRun) }{
		"later decision recorded again with an earlier session after it": {none, func(r *logRun) {
			r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
			r.momentumDecision("targets:next", 1, event.TargetsOutcomeDecided)
		}},
		"later decision recorded with another session before the sell ended": {func(r *logRun) {
			r.momentumDecision("targets:next", 2, event.TargetsOutcomeDecided)
		}, func(r *logRun) {
			r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
		}},
		"later decision recorded twice with later sessions": {none, func(r *logRun) {
			r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
			r.momentumDecision("targets:next", 4, event.TargetsOutcomeDecided)
		}},
	}
	for name, next := range cases {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			sell := iraSell("tw-sell-a")
			run.momentumDecision(sell.Tag, 1, event.TargetsOutcomeDecided)
			run.session(0)
			run.release(0, sell)
			next.beforeEnd(run)
			run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
			next.afterEnd(run)
			if got := sellEnded(t, run); len(got) != 1 || got[0].History {
				t.Fatalf("pages = %+v, want the ended sell still current", got)
			}
		})
	}
}

// TestAnEndedSellWhoseSupersessionCannotBeToldIsNotWordedAsHeldNow: once a
// decided record of the account under another rebalance ID follows the
// sell's end, but its session cannot be compared with the sell's own, the
// card stays current (fail closed) yet no longer states the shares as held
// now: that record may be a later month-end rebalance, decided from IBKR's
// holdings, that already sold them (ADR 0026, point 5, amended 2026-10-22;
// docs/manual/alerts-and-dashboard.md, the sell-ended row). With no such
// record, or one whose session is told and is not later, the card keeps
// the current wording.
func TestAnEndedSellWhoseSupersessionCannotBeToldIsNotWordedAsHeldNow(t *testing.T) {
	type tc struct {
		own, after func(r *logRun, tag string)
		untold     bool
	}
	none := func(*logRun, string) {}
	cases := map[string]tc{
		"own decision absent, a later decision recorded": {none, func(r *logRun, tag string) {
			r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
		}, true},
		"own decision recorded with two sessions, a later decision recorded": {func(r *logRun, tag string) {
			r.momentumDecision(tag, 1, event.TargetsOutcomeDecided)
			r.momentumDecision(tag, 2, event.TargetsOutcomeDecided)
		}, func(r *logRun, tag string) {
			r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
		}, true},
		"later decision recorded with two sessions": {func(r *logRun, tag string) {
			r.momentumDecision(tag, 1, event.TargetsOutcomeDecided)
		}, func(r *logRun, tag string) {
			r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
			r.momentumDecision("targets:next", 4, event.TargetsOutcomeDecided)
		}, true},
		"own decision absent, no later decision": {none, none, false},
		"own rebalance's withheld-picks copy": {func(r *logRun, tag string) {
			r.momentumDecision(tag, 1, event.TargetsOutcomeDecided)
		}, func(r *logRun, tag string) {
			r.momentumDecision(tag+":withheld-picks", 1, event.TargetsOutcomeDecided)
		}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			sell := iraSell("tw-sell-a")
			c.own(run, sell.Tag)
			run.session(0)
			run.release(0, sell)
			run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
			c.after(run, sell.Tag)
			got := sellEnded(t, run)
			if len(got) != 1 || got[0].History {
				t.Fatalf("pages = %+v, want the ended sell still current", got)
			}
			a := got[0]
			if !c.untold {
				if !strings.HasSuffix(a.Title, "10 shares still held") || !strings.Contains(a.Body, "of its 10 shares are still held") {
					t.Fatalf("page = %+v, want the current wording", a)
				}
				return
			}
			if want := iraInstance + ": sell of AAA ended cancelled, 10 shares unsold at its end; a later decision's session cannot be told"; a.Title != want {
				t.Fatalf("title = %q, want %q", a.Title, want)
			}
			for _, want := range []string{
				"10 of its 10 shares were unsold when it ended",
				"A later decided record of this account follows the sell's end, but the reporter cannot tell whether it is of a later decision session than this rebalance's, so it may be a later month-end rebalance, decided from IBKR's holdings, that has already sold them: the share count is as of the sell's end, not now.",
				"First check the actual position in IBKR. Either leave any shares that remain to a later rebalance",
			} {
				if !strings.Contains(a.Body, want) {
					t.Fatalf("body = %q, want it to contain %q", a.Body, want)
				}
			}
			if strings.Contains(a.Body, "shares are still held") {
				t.Fatalf("body = %q, must not state the shares as held now", a.Body)
			}
			// The record may be a later rebalance that decided to keep or
			// re-buy the instrument, so neither the hand-sale size from the
			// sell's own rebalance, its buy phase nor the wait for the next
			// month-end is stated as current; the choice is the history
			// page's (ADR 0026, point 5, amended 2026-10-22).
			for _, banned := range []string{"Sell by hand only what the rebalance still needs", "buy phase", "The buys wait", "next month-end decides afresh"} {
				if strings.Contains(a.Body, banned) {
					t.Fatalf("body = %q, must not contain %q", a.Body, banned)
				}
			}
			for _, want := range []string{
				"Either leave any shares that remain to a later rebalance, or, if you do not want them, sell them by hand",
				"(3) only then sell the shares by hand;",
			} {
				if !strings.Contains(a.Body, want) {
					t.Fatalf("body = %q, want it to contain %q", a.Body, want)
				}
			}
			if _, got, _ := strings.Cut(report.WhatToDo(a.Title), "; otherwise "); !strings.HasPrefix(got, "check the account's actual position at IBKR first: a later decision may already have sold the shares;") {
				t.Fatalf("WhatToDo(%q) = %q, want the IBKR position checked first", a.Title, got)
			}
		})
	}
}

// TestAnUntoldSellBecomesHistoryOnATellableLaterDecision: when only a later
// decision's session cannot be told, the sell's own session still is, so a
// following decision of a told later session ends the card, and the history
// wording takes precedence over the untold one
// (docs/manual/alerts-and-dashboard.md, the sell-ended row).
func TestAnUntoldSellBecomesHistoryOnATellableLaterDecision(t *testing.T) {
	run := &logRun{t: t}
	sell := iraSell("tw-sell-a")
	run.momentumDecision(sell.Tag, 1, event.TargetsOutcomeDecided)
	run.session(0)
	run.release(0, sell)
	run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
	run.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
	run.momentumDecision("targets:next", 4, event.TargetsOutcomeDecided)
	run.momentumDecision("targets:m5", 5, event.TargetsOutcomeDecided)
	got := sellEnded(t, run)
	if len(got) != 1 || !got[0].History {
		t.Fatalf("pages = %+v, want the ended sell made history", got)
	}
	if !strings.HasSuffix(got[0].Title, "a later rebalance has since been decided") {
		t.Fatalf("title = %q, want the history title", got[0].Title)
	}
}

// TestEverySellOfARebalanceThatEndedBecomesHistoryTogether: with several
// sells of one rebalance ended unsold, each pages once and each stays current
// until the account's next decided rebalance, which makes them all history.
func TestEverySellOfARebalanceThatEndedBecomesHistoryTogether(t *testing.T) {
	run := &logRun{t: t}
	a, b := iraSell("tw-sell-a"), iraSell("tw-sell-b")
	b.InstrumentID = "BBB"
	run.momentumDecision(a.Tag, 1, event.TargetsOutcomeDecided)
	run.session(0)
	run.release(0, a)
	run.release(0, b)
	run.sellCancel(day(1).Add(-2*time.Hour), a, event.OrderLifecycleStatusCanceled)
	run.sellRetire(day(1).Add(-time.Hour), b)
	got := sellEnded(t, run)
	if len(got) != 2 || got[0].History || got[1].History {
		t.Fatalf("pages = %+v, want both ended sells current", got)
	}
	run.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
	got = sellEnded(t, run)
	if len(got) != 2 || !got[0].History || !got[1].History {
		t.Fatalf("after the next decided rebalance pages = %+v, want both marked history", got)
	}
}

// TestAHistoryPageSaysALaterRebalanceWasDecided: a page first delivered
// after the account's next decided rebalance does not state as current that
// the shares are held or that the next month-end is still to decide: it says
// a later rebalance has since been decided and that the share count is as of
// the sell's end (docs/manual/alerts-and-dashboard.md, the sell-ended rows).
// Its key, urgency and kind are the current page's, so it stays one page per
// order (ADR 0026, amendment of 2026-12-05, "a Momentum sell that ends
// unfilled pages once").
func TestAHistoryPageSaysALaterRebalanceWasDecided(t *testing.T) {
	at := day(1).Add(-2 * time.Hour)
	for _, c := range []struct {
		name, short, unsold string
		end                 func(r *logRun, o event.OrderReleasedPayload)
	}{
		{"cancelled", "cancelled", "10", func(r *logRun, o event.OrderReleasedPayload) { r.sellCancel(at, o, event.OrderLifecycleStatusCanceled) }},
		{"part-filled", "part-filled", "6", func(r *logRun, o event.OrderReleasedPayload) {
			r.sellFill(1, o, "f-part", 4)
			r.sellCancel(at.Add(30*time.Minute), o, event.OrderLifecycleStatusCanceled)
		}},
		{"retired", "retired", "10", func(r *logRun, o event.OrderReleasedPayload) { r.sellRetire(at, o) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := &logRun{t: t}
			sell := iraSell("tw-sell-a")
			run.momentumDecision(sell.Tag, 1, event.TargetsOutcomeDecided)
			run.session(0)
			run.release(0, sell)
			c.end(run, sell)
			before := sellEnded(t, run)
			run.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
			after := sellEnded(t, run)
			if len(before) != 1 || len(after) != 1 || before[0].History || !after[0].History {
				t.Fatalf("pages = %+v then %+v, want one current, then the same one history", before, after)
			}
			current, history := before[0], after[0]
			if history.Key != current.Key || history.Kind != current.Kind || history.Severity != current.Severity || !history.At.Equal(current.At) ||
				history.Standing != current.Standing || history.Repeat != current.Repeat {
				t.Errorf("history page = %+v, want the current page's key, kind, urgency and delivery %+v", history, current)
			}
			if want := "sell of AAA ended " + c.short + ", " + c.unsold + " shares unsold at its end; a later rebalance has since been decided"; !strings.HasSuffix(history.Title, want) {
				t.Errorf("title = %q, want it to end %q", history.Title, want)
			}
			for _, want := range []string{"A later month-end rebalance of this account has since been decided", c.unsold + " of its 10 shares were unsold when it ended",
				"as of the sell's end", "check the actual position", "tw-sell-a", "docs/runbooks/missed-rebalance.md", "ti-adapter@" + iraInstance, "This page comes once for this order."} {
				if !strings.Contains(history.Body, want) {
					t.Errorf("the history page does not say %q:\n%s", want, history.Body)
				}
			}
			for _, text := range []string{history.Title + "\n" + history.Body, report.WhatToDo(history.Title)} {
				for _, stale := range []string{"still held", "next month-end decides afresh", "buys are planned now"} {
					if strings.Contains(text, stale) {
						t.Errorf("the history page states %q as current:\n%s", stale, text)
					}
				}
			}
			if do := report.WhatToDo(history.Title); !strings.Contains(do, "; otherwise check the account's actual position at IBKR first") {
				t.Errorf("the phone's what to do = %q, want the position checked first", do)
			}
		})
	}
}

// TestAnUntoldOrHistoryPageSaysTheEngineStopped: an untold or history page
// still tells the owner, at step (4), to start a fresh run, so when the
// engine counted a report and then failed, or a report carries more than one
// mark, it says the engine has stopped and that no run starts from the log
// until the cause is found, as the current page does (docs/manual/engine.md,
// "A report counted before the engine failed" and "A report marked more than
// once"; ADR 0027, note of 2026-12-17). It still states no buy phase of the
// sell's own rebalance as current (ADR 0026, point 5, amended 2026-10-22).
func TestAnUntoldOrHistoryPageSaysTheEngineStopped(t *testing.T) {
	// The report counted is the cancellation of the rebalance's other sell,
	// recorded after the later decision, so that sell's page is current.
	countedCancel := func(r *logRun, o event.OrderReleasedPayload) {
		at := monthEnd(3).Add(time.Hour)
		r.failedOn("end:"+o.ClientOrderID, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, at, event.LimitOrderLifecyclePayload{AccountID: o.AccountID,
			ClientOrderID: o.ClientOrderID, OrderID: "8", InstrumentID: o.InstrumentID, Side: o.Side, Status: event.OrderLifecycleStatusCanceled,
			Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at})
	}
	stops := map[string]struct {
		stop func(r *logRun, o event.OrderReleasedPayload)
		says string
	}{
		"counted then failed": {countedCancel, "then failed and stopped"},
		"marked twice": {func(r *logRun, o event.OrderReleasedPayload) {
			countedCancel(r, o)
			r.markRefused("end:"+o.ClientOrderID, event.OrderLifecycleEventType, monthEnd(3).Add(time.Hour))
		}, "more than one mark"},
	}
	pages := map[string]struct {
		own, later func(r *logRun, tag string)
		history    bool
	}{
		"untold": {func(*logRun, string) {}, func(r *logRun, _ string) {
			r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
		}, false},
		"history": {func(r *logRun, tag string) {
			r.momentumDecision(tag, 1, event.TargetsOutcomeDecided)
		}, func(r *logRun, _ string) {
			r.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
		}, true},
	}
	for stopName, s := range stops {
		for pageName, p := range pages {
			t.Run(stopName+", "+pageName, func(t *testing.T) {
				run := &logRun{t: t}
				sell, other := iraSell("tw-sell-a"), iraSell("tw-sell-b")
				other.InstrumentID = "BBB"
				p.own(run, sell.Tag)
				run.session(0)
				run.release(0, sell)
				run.release(0, other)
				run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
				p.later(run, sell.Tag)
				s.stop(run, other)
				got := sellEnded(t, run)
				if len(got) != 2 || got[0].Key != "sell-ended:tw-sell-a@"+sell.AccountID || got[0].History != p.history || got[1].History {
					t.Fatalf("pages = %+v, want tw-sell-a's with history %v, then tw-sell-b's current", got, p.history)
				}
				a := got[0]
				if p.history != strings.HasSuffix(a.Title, "a later rebalance has since been decided") ||
					!p.history != strings.HasSuffix(a.Title, "a later decision's session cannot be told") {
					t.Fatalf("title = %q, want the %s title", a.Title, pageName)
				}
				for _, want := range []string{s.says, "Start no run from this log, step (4) below included, until the cause is found", "start a fresh run"} {
					if !strings.Contains(a.Body, want) {
						t.Errorf("body = %q, want it to contain %q", a.Body, want)
					}
				}
				for _, banned := range []string{"Sell by hand only what the rebalance still needs", "buy phase", "The buys wait", "next month-end decides afresh", "still held"} {
					if strings.Contains(a.Body, banned) {
						t.Errorf("body = %q, must not contain %q", a.Body, banned)
					}
				}
			})
		}
	}
}

// TestAnUntoldThenHistoryPageOfAStoppedEngineStatesItsStepsOnce: a sell
// whose own decision session is told, followed by a later decision ID
// recorded with two sessions (untold) and then by a decision of a told later
// session (history), is history, worded as history, and its body joins the
// stopped-engine sentence to the steps with a single space, however many of
// the untold and history wordings were built (docs/manual/alerts-and-dashboard.md,
// the sell-ended rows; docs/manual/engine.md, "A report counted before the
// engine failed"; ADR 0027, note of 2026-12-17).
func TestAnUntoldThenHistoryPageOfAStoppedEngineStatesItsStepsOnce(t *testing.T) {
	run := &logRun{t: t}
	sell, other := iraSell("tw-sell-a"), iraSell("tw-sell-b")
	other.InstrumentID = "BBB"
	run.momentumDecision(sell.Tag, 1, event.TargetsOutcomeDecided)
	run.session(0)
	run.release(0, sell)
	run.release(0, other)
	run.sellCancel(day(1).Add(-2*time.Hour), sell, event.OrderLifecycleStatusCanceled)
	run.momentumDecision("targets:next", 3, event.TargetsOutcomeDecided)
	run.momentumDecision("targets:next", 4, event.TargetsOutcomeDecided)
	run.momentumDecision("targets:m5", 5, event.TargetsOutcomeDecided)
	at := monthEnd(5).Add(time.Hour)
	run.failedOn("end:"+other.ClientOrderID, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, at, event.LimitOrderLifecyclePayload{AccountID: other.AccountID,
		ClientOrderID: other.ClientOrderID, OrderID: "8", InstrumentID: other.InstrumentID, Side: other.Side, Status: event.OrderLifecycleStatusCanceled,
		Quantity: other.Quantity, LimitPrice: other.LimitPrice, OccurredAt: at})
	got := sellEnded(t, run)
	if len(got) != 2 || got[0].Key != "sell-ended:tw-sell-a@"+sell.AccountID || !got[0].History || got[1].History {
		t.Fatalf("pages = %+v, want tw-sell-a's history, then tw-sell-b's current", got)
	}
	a := got[0]
	if want := iraInstance + ": sell of AAA ended cancelled, 10 shares unsold at its end; a later rebalance has since been decided"; a.Title != want {
		t.Fatalf("title = %q, want %q", a.Title, want)
	}
	want := "the share count is as of the sell's end, not now. The engine counted a report from IBKR or the adapter, then failed and stopped, so it plans no more buys. Start no run from this log, step (4) below included, until the cause is found: docs/manual/engine.md, 'A report counted before the engine failed', says what to do. The program sends nothing more for this sale."
	if !strings.Contains(a.Body, want) {
		t.Fatalf("body = %q, want it to contain %q", a.Body, want)
	}
	if strings.Contains(a.Body, "  ") {
		t.Fatalf("body = %q, want no double space", a.Body)
	}
}

// TestARetirementAfterAReportTheEngineRefusedEndsNoOrder: a venue's report the
// momentum run refuses still names its order, so the run refuses the order's
// retirement as never sent (event.OrderReports' Refused; ADR 0026, point 2,
// "Boost", amended 2026-10-22, read alike there). The sell has not ended, so
// no page says it did, and a buy so named is not counted as never sent.
func TestARetirementAfterAReportTheEngineRefusedEndsNoOrder(t *testing.T) {
	at := day(1).Add(-2 * time.Hour)
	for name, refused := range map[string]func(r *logRun, o event.OrderReleasedPayload){
		"a fill at an unknown version": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindInput, event.FillEventType, 99, "refused", at, map[string]string{"client_order_id": o.ClientOrderID})
		},
		"a status report at an unknown version": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindInput, event.OrderLifecycleEventType, 99, "refused", at, map[string]string{"client_order_id": o.ClientOrderID})
		},
		"a fill past its shares": func(r *logRun, o event.OrderReleasedPayload) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "refused", at, event.TargetWeightFillPayload{AccountID: o.AccountID,
				ClientOrderID: o.ClientOrderID, FillID: "past", InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity + 1, Price: o.LimitPrice, FilledAt: at})
		},
		"a status report not describing it": func(r *logRun, o event.OrderReleasedPayload) {
			o.Quantity++
			r.sellCancel(at, o, event.OrderLifecycleStatusCanceled)
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			sell := iraSell("tw-sell-a")
			run.session(0)
			run.release(0, sell)
			refused(run, sell)
			run.sellRetire(at.Add(time.Minute), sell)
			if got := sellEnded(t, run); len(got) != 0 {
				t.Errorf("pages %+v, want none: the engine refused the retirement, so the sell has not ended", got)
			}
			orders, unread, err := report.OrderLifecycles(run.out, event.TargetWeightStrategyMomentum)
			if err != nil || len(unread) != 1 || stateOf(t, orders, sell.ClientOrderID).State != report.LifecycleReleased {
				t.Errorf("orders %+v, unread %+v, %v; want the sell still released and the refused report paged", orders, unread, err)
			}

			buys := func(named bool) string {
				run := &logRun{t: t}
				run.session(0)
				run.release(0, sell)
				run.sellCancel(at, sell, event.OrderLifecycleStatusCanceled)
				buy := run.releaseBuy(at, "tw-buy-b", "BBB")
				if named {
					refused(run, buy)
				}
				run.retireOrder("retire:buy", at.Add(time.Minute), buy, event.OrderRetiredSessionOver, event.OrderRetiredByAdapter)
				got := sellEnded(t, run)
				if len(got) != 1 {
					t.Fatalf("pages %+v, want the canceled sell's one", got)
				}
				return got[0].Body
			}
			if buys(true) == buys(false) {
				t.Error("the page says of the buy phase what it says when the buy was retired as never sent; the engine refused that retirement")
			}
		})
	}
}

// TestARefusedReportNamingNoOrderOfTheRunStopsEveryRetirement: a venue's
// report on an order the momentum run did not release is refused, and its ID
// may be a damaged one, so no order released before it is read as retired
// (event.VenueReportNames; fail closed, AGENTS.md). It raises no alert: it is
// reconciliation's to explain (ADR 0019). A refused report on a buy the run
// released names that buy alone, so the sell still retires, and one on the
// sell leaves the buy to.
func TestARefusedReportNamingNoOrderOfTheRunStopsEveryRetirement(t *testing.T) {
	at := day(1).Add(-2 * time.Hour)
	const sell, buy = "tw-sell-a", "tw-buy-b"
	status := func(r *logRun, o event.OrderReleasedPayload, id string) {
		o.ClientOrderID = id
		r.sellCancel(at, o, event.OrderLifecycleStatusCanceled)
	}
	fill := func(r *logRun, o event.OrderReleasedPayload, id string) {
		r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "stray", at, event.TargetWeightFillPayload{AccountID: o.AccountID,
			ClientOrderID: id, FillID: "stray", InstrumentID: o.InstrumentID, Side: o.Side, Quantity: 1, Price: o.LimitPrice, FilledAt: at})
	}
	unknown := func(r *logRun, _ event.OrderReleasedPayload, id string) {
		r.add(journal.KindInput, event.OrderLifecycleEventType, 99, "stray", at, map[string]string{"client_order_id": id})
	}
	for name, c := range map[string]struct {
		report      func(*logRun, event.OrderReleasedPayload, string)
		id          string
		unread      int
		sell, buy   report.OrderState
		sellRetired int // pages saying the sell ended
	}{
		"a status report, its ID cut short":    {status, "tw-sell-", 0, report.LifecycleReleased, report.LifecycleReleased, 0},
		"a fill, its ID with a trailing space": {fill, sell + " ", 0, report.LifecycleReleased, report.LifecycleReleased, 0},
		"an unknown version, an unknown ID":    {unknown, "tw-z", 1, report.LifecycleReleased, report.LifecycleReleased, 0},
		"an unknown version, the buy":          {unknown, buy, 1, report.LifecycleRetired, report.LifecycleReleased, 1},
		"an unknown version, the sell":         {unknown, sell, 1, report.LifecycleReleased, report.LifecycleRetired, 0},
	} {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			run.session(0)
			s := iraSell(sell)
			run.release(0, s)
			b := run.releaseBuy(at.Add(-time.Minute), buy, "BBB")
			c.report(run, s, c.id)
			run.sellRetire(at.Add(time.Minute), s)
			run.retireOrder("retire:buy", at.Add(time.Minute), b, event.OrderRetiredSessionOver, event.OrderRetiredByAdapter)
			orders, unread, err := report.OrderLifecycles(run.out, event.TargetWeightStrategyMomentum)
			if err != nil || len(unread) != c.unread {
				t.Errorf("unread %+v, %v, want %d", unread, err, c.unread)
			}
			if got := stateOf(t, orders, sell).State; got != c.sell {
				t.Errorf("the sell is %s, want %s", got, c.sell)
			}
			if got := stateOf(t, orders, buy).State; got != c.buy {
				t.Errorf("the buy is %s, want %s", got, c.buy)
			}
			if got := sellEnded(t, run); len(got) != c.sellRetired {
				t.Errorf("pages %+v, want %d", got, c.sellRetired)
			}
		})
	}
}
