package report_test

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestABoostFillAcknowledgesAnOrderByTheGatesRule: the Boost engine reads a
// fill by the risk gate's check (risklimit.Gate.ObserveFill), which accepts
// a fill the order's release describes whatever the lifecycle reports said
// before it, so the reporter counts a Boost order whose only report is such
// a fill as acknowledged and does not page it as unacknowledged. A fill the
// gate refuses acknowledges nothing and is a venue report the engine did not
// read, whether or not its order is acknowledged yet, as in a momentum run
// (ADR 0022; ADR 0019, "Alerting"). A fill that cannot be read at all is
// such a report whatever order it names, as in a momentum run.
func TestABoostFillAcknowledgesAnOrderByTheGatesRule(t *testing.T) {
	order := releasedOrder("tw-1", event.TradingModePaper)
	at := day(0).Add(time.Minute)
	fill := func(id string, quantity int64, mutate func(*event.TargetWeightFillPayload)) event.TargetWeightFillPayload {
		p := event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "tw-1", FillID: id, InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: quantity, Price: 100, FilledAt: at}
		if mutate != nil {
			mutate(&p)
		}
		return p
	}
	cancel := event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "tw-1", OrderID: "7", InstrumentID: "SPY", Side: event.OrderSideBuy,
		Status: event.OrderLifecycleStatusCanceled, Quantity: order.Quantity, LimitPrice: order.LimitPrice, OccurredAt: at}
	submitted := cancel
	submitted.Status = event.OrderLifecycleStatusSubmitted
	cases := map[string]struct {
		add          func(*logRun)
		acknowledged bool
		by           string
		unread       int
	}{
		"a fill of the whole order": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:1", at, fill("f1", 9, nil))
		}, true, "fill", 0},
		"a part fill": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:1", at, fill("f1", 4, nil))
		}, true, "fill", 0},
		"a fill after a cancellation, which the gate accepts": {func(r *logRun) {
			r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "cancel", at, cancel)
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:late", at.Add(time.Minute), fill("f1", 4, nil))
		}, true, "canceled", 0},
		"the same execution twice": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:1", at, fill("f1", 4, nil))
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:again", at.Add(time.Minute), fill("f1", 4, nil))
		}, true, "fill", 0},
		"a fill past the order's quantity": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:big", at, fill("f1", 10, nil))
		}, false, "", 1},
		"a fill of the wrong side": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:side", at, fill("f1", 4, func(p *event.TargetWeightFillPayload) { p.Side = event.OrderSideSell }))
		}, false, "", 1},
		"a fill for another account": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:account", at, fill("f1", 4, func(p *event.TargetWeightFillPayload) { p.AccountID = "ira" }))
		}, false, "", 1},
		"a fill that does not validate": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:zero", at, fill("f1", 0, nil))
		}, false, "", 1},
		"a fill at a schema version this build does not read, on an acknowledged order": {func(r *logRun) {
			r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "submitted", at, submitted)
			r.add(journal.KindInput, event.FillEventType, 99, "fill:future", at.Add(time.Minute), fill("f1", 4, nil))
		}, true, "submitted", 1},
		"a fill id reused for another execution": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:1", at, fill("f1", 9, nil))
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:reused", at, fill("f1", 1, nil))
		}, true, "fill", 1},
		"a fill past the order's quantity after a lifecycle report acknowledged it": {func(r *logRun) {
			r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "submitted", at, submitted)
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:big", at.Add(time.Minute), fill("f1", 10, nil))
		}, true, "submitted", 1},
		"a fill of the wrong side after a fill acknowledged the order": {func(r *logRun) {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:1", at, fill("f1", 4, nil))
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:side", at.Add(time.Minute), fill("f2", 1, func(p *event.TargetWeightFillPayload) { p.Side = event.OrderSideSell }))
		}, true, "fill", 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			run := &logRun{t: t}
			run.session(0)
			run.release(0, order)
			c.add(run)
			orders, unread, err := report.OrderLifecycles(run.out, event.TargetWeightStrategyBoost)
			if err != nil {
				t.Fatal(err)
			}
			if len(unread) != c.unread {
				t.Errorf("unread %+v, want %d: a fill that cannot be read, or one the gate refuses, is a report the engine did not read", unread, c.unread)
			}
			got := stateOf(t, orders, "tw-1")
			if (got.State == report.LifecycleAcknowledged) != c.acknowledged || got.Acknowledgement != c.by {
				t.Errorf("state %s by %q, want acknowledged=%v by %q", got.State, got.Acknowledgement, c.acknowledged, c.by)
			}
			alerts := report.UnacknowledgedAlerts(orders, at.Add(time.Hour), 10*time.Minute, func(string) bool { return false })
			if c.acknowledged && len(alerts) != 0 {
				t.Errorf("an acknowledged order pages: %+v", alerts)
			}
			if !c.acknowledged && len(alerts) != 1 {
				t.Errorf("an order whose only report the gate refuses must still page as unacknowledged: %+v", alerts)
			}
		})
	}
}

// TestAnUnreadableBoostFillPagesByItsInputID: a Boost fill at a schema
// version this build does not read names no client order ID that can be
// trusted, so it pages as a venue report the engine did not read, keyed by
// its input's ID, even when the order it was for is already acknowledged
// and nothing else would page (ADR 0019, "Alerting"; ADR 0015).
func TestAnUnreadableBoostFillPagesByItsInputID(t *testing.T) {
	run := &logRun{t: t}
	run.session(0)
	run.release(0, releasedOrder("tw-1", event.TradingModePaper))
	at := day(0).Add(time.Minute)
	run.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "submitted", at,
		event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "tw-1", OrderID: "7", InstrumentID: "SPY", Side: event.OrderSideBuy,
			Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at})
	run.add(journal.KindInput, event.FillEventType, 99, "fill:future", at.Add(time.Minute), map[string]string{"shape": "unknown"})
	_, unread, err := report.OrderLifecycles(run.out, event.TargetWeightStrategyBoost)
	if err != nil {
		t.Fatal(err)
	}
	alerts := report.UnreadReportAlerts("joint", unread)
	if len(alerts) != 1 || alerts[0].Key != "venue-report-unread:fill:future@joint" || alerts[0].Severity != report.Urgent {
		t.Fatalf("an unreadable Boost fill raised %+v, want one urgent page keyed by its input ID", alerts)
	}
}

// TestEveryFillTheBoostEngineRefusesPagesOnce: each execution the Boost
// engine refuses raises one urgent page naming its order and the reason,
// whatever becomes of the order before or after it, and a fill the engine
// accepts raises none. A log read again, as after a restart, raises the same
// incident (docs/manual/order-lifecycle.md; ADR 0019, "Alerting").
func TestEveryFillTheBoostEngineRefusesPagesOnce(t *testing.T) {
	// The engine's own client order ID, which a clearance is checked against.
	id := orderplan.ClientOrderID("targets", "SPY", event.OrderSideBuy)
	at := day(0).Add(time.Minute)
	fill := func(r *logRun, input, fillID string, quantity int64) {
		r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, input, at,
			event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: id, FillID: fillID, InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: quantity, Price: 100, FilledAt: at})
	}
	paper, dry := releasedOrder(id, event.TradingModePaper), releasedOrder(id, event.TradingModeDryRun)
	acknowledge := func(r *logRun) { r.acknowledge(paper, at) }
	retire := func(r *logRun) {
		r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired", at,
			event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: id, InstrumentID: "SPY", Side: paper.Side, Quantity: paper.Quantity, LimitPrice: paper.LimitPrice,
				Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at})
	}
	clearOrder := func(r *logRun) {
		r.add(journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "cleared", at,
			event.RebalanceClearedPayload{AccountID: "joint", DecisionID: paper.Tag, ClientOrderIDs: []string{id}, AsOf: at, Operator: "owner", Detail: "never sent"})
	}
	const past = "past its 9 shares"
	type page struct{ input, reason string }
	for name, c := range map[string]struct {
		order event.OrderReleasedPayload
		add   func(*logRun)
		state report.OrderState
		pages []page
	}{
		"refused before the acknowledgement": {paper, func(r *logRun) {
			fill(r, "big", "f1", 10)
			acknowledge(r)
		}, report.LifecycleAcknowledged, []page{{"big", past}}},
		"refused before a valid fill acknowledges the order": {paper, func(r *logRun) {
			fill(r, "big", "f1", 10)
			fill(r, "whole", "f2", 9)
		}, report.LifecycleAcknowledged, []page{{"big", past}}},
		"refused before the retirement": {paper, func(r *logRun) {
			fill(r, "big", "f1", 10)
			retire(r)
		}, report.LifecycleRetired, []page{{"big", past}}},
		"refused after the acknowledgement": {paper, func(r *logRun) {
			acknowledge(r)
			fill(r, "big", "f1", 10)
		}, report.LifecycleAcknowledged, []page{{"big", past}}},
		"refused after the retirement": {paper, func(r *logRun) {
			retire(r)
			fill(r, "big", "f1", 10)
		}, report.LifecycleRetired, []page{{"big", "retired as never sent"}}},
		"refused on an order never acknowledged": {paper, func(r *logRun) {
			fill(r, "big", "f1", 10)
		}, report.LifecycleReleased, []page{{"big", past}}},
		"refused on an order the owner cleared as never sent": {paper, func(r *logRun) {
			clearOrder(r)
			fill(r, "whole", "f1", 9)
		}, report.LifecycleReleased, []page{{"whole", "cleared as never sent"}}},
		"refused on an order a dry-run never sent": {dry, func(r *logRun) {
			fill(r, "whole", "f1", 9)
		}, report.LifecycleReleased, []page{{"whole", "dry-run"}}},
		"one refused execution delivered twice": {paper, func(r *logRun) {
			fill(r, "big", "f1", 10)
			fill(r, "big:again", "f1", 10)
		}, report.LifecycleReleased, []page{{"big", past}}},
		"one refused execution delivered again after the retirement": {paper, func(r *logRun) {
			fill(r, "big", "f1", 10)
			retire(r)
			fill(r, "big:again", "f1", 10)
		}, report.LifecycleRetired, []page{{"big", past}}},
		"two refused executions": {paper, func(r *logRun) {
			fill(r, "big", "f1", 10)
			fill(r, "bigger", "f2", 11)
		}, report.LifecycleReleased, []page{{"big", past}, {"bigger", past}}},
		"two refused executions under one fill id": {paper, func(r *logRun) {
			fill(r, "big", "f1", 10)
			fill(r, "bigger", "f1", 11)
		}, report.LifecycleReleased, []page{{"big", past}, {"bigger", past}}},
		"accepted in two parts, one delivered twice": {paper, func(r *logRun) {
			fill(r, "part", "f1", 4)
			fill(r, "part:again", "f1", 4)
			fill(r, "rest", "f2", 5)
		}, report.LifecycleAcknowledged, nil},
	} {
		t.Run(name, func(t *testing.T) {
			r := &logRun{t: t}
			boostDecisionOf(r, c.order.Tag)
			r.session(0)
			r.release(0, c.order)
			c.add(r)
			read := func() []report.Alert {
				t.Helper()
				orders, unread, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
				if err != nil {
					t.Fatal(err)
				}
				if o := stateOf(t, orders, id); o.State != c.state {
					t.Errorf("state %s, want %s", o.State, c.state)
				}
				return report.UnreadReportAlerts("joint", unread)
			}
			pages := read()
			if len(pages) != len(c.pages) {
				t.Fatalf("pages %+v, want %d", pages, len(c.pages))
			}
			for i, want := range c.pages {
				got := pages[i]
				if got.Key != "venue-report-unread:"+want.input+"@joint" || got.Severity != report.Urgent || !strings.Contains(got.Body, strconv.Quote(id)) || !strings.Contains(got.Body, want.reason) {
					t.Errorf("page %+v, want one urgent page for input %s naming order %s and %q", got, want.input, id, want.reason)
				}
			}
			r.session(1)
			if again := read(); !reflect.DeepEqual(again, pages) {
				t.Errorf("read again: %+v, want the same incidents %+v", again, pages)
			}
		})
	}
}

// TestEveryStatusReportOnABoostOrderNeverSentPagesOnce: a status report on
// an order the owner cleared as never sent, or one a dry-run released, shows
// the order reached IBKR, so the Boost engine refuses it whether or not it
// describes the order as released, and each raises one urgent page and
// acknowledges nothing. The same report on a working order acknowledges it
// and raises none. A log read again, as after a restart, raises the same
// incidents (ADR 0026, point 2, "Boost", amended 2026-10-18; point 3,
// "Mode"; ADR 0019, "Alerting").
func TestEveryStatusReportOnABoostOrderNeverSentPagesOnce(t *testing.T) {
	id := orderplan.ClientOrderID("targets", "SPY", event.OrderSideBuy)
	at := day(0).Add(time.Minute)
	statuses := []string{event.OrderLifecycleStatusSubmitted, event.OrderLifecycleStatusCancelPending, event.OrderLifecycleStatusCanceled, event.OrderLifecycleStatusInvalid}
	for name, c := range map[string]struct {
		mode     string
		clear    bool
		quantity int64
		reason   string // why each report is refused; empty when it is read
	}{
		"a working order":                     {event.TradingModePaper, false, 9, ""},
		"a cleared order":                     {event.TradingModePaper, true, 9, "cleared as never sent"},
		"a cleared order, of other figures":   {event.TradingModePaper, true, 10, "cleared as never sent"},
		"a dry-run's order":                   {event.TradingModeDryRun, false, 9, "dry-run"},
		"a dry-run's order, of other figures": {event.TradingModeDryRun, false, 10, "dry-run"},
		"a working order, of other figures":   {event.TradingModePaper, false, 10, "does not describe"},
	} {
		for _, status := range statuses {
			t.Run(name+"/"+status, func(t *testing.T) {
				r := &logRun{t: t}
				order := releasedOrder(id, c.mode)
				boostDecisionOf(r, order.Tag)
				r.session(0)
				r.release(0, order)
				if c.clear {
					r.add(journal.KindInput, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "cleared", at,
						event.RebalanceClearedPayload{AccountID: "joint", DecisionID: order.Tag, ClientOrderIDs: []string{id}, AsOf: at, Operator: "owner", Detail: "never sent"})
				}
				r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "status", at,
					event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: id, OrderID: "7", InstrumentID: "SPY", Side: order.Side,
						Status: status, Quantity: c.quantity, LimitPrice: order.LimitPrice, OccurredAt: at})
				want := report.LifecycleAcknowledged
				if c.reason != "" {
					want = report.LifecycleReleased
				}
				read := func() []report.Alert {
					t.Helper()
					orders, unread, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
					if err != nil {
						t.Fatal(err)
					}
					if o := stateOf(t, orders, id); o.State != want {
						t.Errorf("state %s, want %s", o.State, want)
					}
					return report.UnreadReportAlerts("joint", unread)
				}
				pages := read()
				switch {
				case c.reason == "" && len(pages) != 0:
					t.Errorf("pages %+v, want none for a report the engine reads", pages)
				case c.reason != "" && (len(pages) != 1 || pages[0].Key != "venue-report-unread:status@joint" || pages[0].Severity != report.Urgent ||
					!strings.Contains(pages[0].Body, strconv.Quote(id)) || !strings.Contains(pages[0].Body, c.reason)):
					t.Errorf("pages %+v, want one urgent page naming order %s and %q", pages, id, c.reason)
				}
				r.session(1)
				if again := read(); !reflect.DeepEqual(again, pages) {
					t.Errorf("read again: %+v, want the same incidents %+v", again, pages)
				}
			})
		}
	}
}

// TestAStatusReportUnderAnotherOrdersVenueIDIsUnread: a venue order ID names
// one order, so the Boost engine refuses a status report giving an order the
// ID another order it lists carries: the watched order, one awaiting the
// venue's word, a working one, the sale back to 98% the decision restores,
// or, between two sells, any sell the run released. It acknowledges nothing
// and raises one urgent page. The same report under an ID no listed order
// carries is read, one a refused report alone named included (ADR 0026,
// point 5, amended 2026-10-18; fail closed, AGENTS.md).
func TestAStatusReportUnderAnotherOrdersVenueIDIsUnread(t *testing.T) {
	order := func(id, side, tag string) event.OrderReleasedPayload {
		o := releasedOrder(id, event.TradingModePaper)
		o.Side, o.Tag = side, tag
		return o
	}
	status := func(r *logRun, input string, o event.OrderReleasedPayload, venueID, status string) {
		r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, input, day(1),
			event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: o.ClientOrderID, OrderID: venueID, InstrumentID: "SPY", Side: o.Side,
				Status: status, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: day(1)})
	}
	decide := func(r *logRun, tag string, b event.BoostFigures) {
		b.InstrumentID, b.Close = "SPY", 100
		r.add(journal.KindDecision, event.TargetsDecidedEventType, event.TargetsDecidedSchemaVersion, tag, day(1), event.TargetsDecidedPayload{
			AccountID: "joint", StrategyID: event.TargetWeightStrategyBoost, DecisionTime: day(1), SessionPeriodEnd: day(1),
			Outcome: event.TargetsOutcomeDecided, Targets: []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}}, Boost: b})
	}
	const buy, sell, submitted, canceled = event.OrderSideBuy, event.OrderSideSell, event.OrderLifecycleStatusSubmitted, event.OrderLifecycleStatusCanceled
	listing := func(id string) event.BoostWatchedOrder {
		return event.BoostWatchedOrder{ClientOrderID: id, Side: buy, Released: 9, LimitPrice: 101, VenueOrderID: "7"}
	}
	for name, c := range map[string]struct {
		side   string // the side of tw-b, the order reported under venue order 7
		before func(*logRun)
		read   bool
	}{
		"an order awaiting the venue's word": {buy, func(r *logRun) {
			a := order("tw-a", buy, "targets")
			r.release(0, a)
			status(r, "a", a, "7", submitted)
		}, false},
		"a working order": {buy, func(r *logRun) {
			a := order("tw-a", buy, "targets")
			r.release(0, a)
			status(r, "a", a, "7", event.OrderLifecycleStatusCancelPending)
		}, false},
		"the decision's watched order": {buy, func(r *logRun) {
			decide(r, "targets:1", event.BoostFigures{Watched: listing("tw-a")})
		}, false},
		"the decision's working order": {buy, func(r *logRun) {
			decide(r, "targets:1", event.BoostFigures{WorkingOrders: []event.BoostWatchedOrder{listing("tw-a")}})
		}, false},
		"the decision's restored sale": {buy, func(r *logRun) {
			decide(r, "targets:1", event.BoostFigures{RestoredSale: &event.BoostRestoredSale{IncidentID: "incident", Attempted: true,
				Order: &event.BoostRestoredSaleOrder{ClientOrderID: "tw-a", Side: sell, Released: 9, LimitPrice: 95, Trigger: event.SaleTriggerExit, Attempt: 1, Named: true, VenueOrderID: "7"}}})
		}, false},
		"an ended sell, between two sells": {sell, func(r *logRun) {
			a := order("tw-a", sell, "alarm:u")
			r.release(0, a)
			status(r, "a", a, "7", canceled)
		}, false},
		"a broker listing's order": {buy, func(r *logRun) {
			a := order("tw-a", buy, "targets")
			r.release(0, a)
			r.add(journal.KindInput, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker", day(1), event.BrokerSnapshotPayload{
				AccountID: "joint", AsOf: day(1), NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{},
				OpenOrders: []event.BrokerOrder{{BrokerOrderID: "7", ClientOrderID: "tw-a", InstrumentID: "SPY", Side: buy, Status: event.BrokerOrderWorking, RemainingQuantity: 9}}})
		}, false},
		"none, the order that had it ended and no longer listed": {buy, func(r *logRun) {
			a := order("tw-a", buy, "targets")
			r.release(0, a)
			status(r, "a", a, "7", canceled)
			decide(r, "targets:1", event.BoostFigures{})
		}, true},
		"none, a refused broker snapshot alone having named it": {buy, func(r *logRun) {
			a := order("tw-a", buy, "targets")
			r.release(0, a)
			r.release(0, order("tw-c", buy, "targets"))
			r.release(0, order("tw-d", buy, "targets"))
			status(r, "a", a, "3", submitted)
			// It gives tw-c the ID tw-a carries, so the engine refuses it whole.
			r.add(journal.KindInput, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker", day(1), event.BrokerSnapshotPayload{
				AccountID: "joint", AsOf: day(1), NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{},
				OpenOrders: []event.BrokerOrder{
					{BrokerOrderID: "3", ClientOrderID: "tw-c", InstrumentID: "SPY", Side: buy, Status: event.BrokerOrderWorking, RemainingQuantity: 9},
					{BrokerOrderID: "7", ClientOrderID: "tw-d", InstrumentID: "SPY", Side: buy, Status: event.BrokerOrderWorking, RemainingQuantity: 9}}})
		}, true},
		"none, a refused report on a retired sell alone having named it": {sell, func(r *logRun) {
			a := order("tw-a", sell, "alarm:u")
			r.release(0, a)
			r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired", day(1),
				event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "tw-a", InstrumentID: "SPY", Side: sell, Quantity: a.Quantity, LimitPrice: a.LimitPrice,
					Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: day(1)})
			status(r, "a", a, "7", submitted)
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := &logRun{t: t}
			boostDecisionOf(r, "targets")
			c.before(r)
			b := order("tw-b", c.side, "targets")
			r.release(1, b)
			status(r, "b", b, "7", submitted)
			orders, unread, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
			if err != nil {
				t.Fatal(err)
			}
			if got := stateOf(t, orders, "tw-b").State == report.LifecycleAcknowledged; got != c.read {
				t.Errorf("tw-b acknowledged = %v, want %v", got, c.read)
			}
			var pages []report.Alert
			for _, a := range report.UnreadReportAlerts("joint", unread) {
				if a.Key == "venue-report-unread:b@joint" {
					pages = append(pages, a)
				}
			}
			if c.read && len(pages) != 0 || !c.read && (len(pages) != 1 || pages[0].Severity != report.Urgent || !strings.Contains(pages[0].Body, "venue order 7, which order tw-a already carries")) {
				t.Errorf("pages %+v, want one naming both orders only for a report the engine refuses", pages)
			}
		})
	}
}

// TestEveryVenueReportInABoostDryRunPages: a dry-run sends no order, so its
// engine refuses a fill or a status report even on an order the run never
// released, and each raises the page; in a paper run such a report is
// reconciliation's to explain and raises none (ADR 0026, point 3, "Mode",
// amended 2026-10-22; ADR 0019).
func TestEveryVenueReportInABoostDryRunPages(t *testing.T) {
	for mode, want := range map[string]int{event.TradingModeDryRun: 2, event.TradingModePaper: 0} {
		r := &logRun{t: t}
		r.add(journal.KindInput, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", day(0), boostConfigurationIn(t, mode))
		r.acknowledge(releasedOrder("tw-stray", mode), day(1))
		for _, input := range []string{"fill", "fill:again"} {
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, input, day(1),
				event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "tw-stray", FillID: "f1", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, Price: 100, FilledAt: day(1)})
		}
		_, unread, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
		if err != nil {
			t.Fatal(err)
		}
		if len(unread) != want {
			t.Errorf("%s: unread %+v, want %d: the status report and the one execution", mode, unread, want)
		}
	}
}

// boostConfigurationIn is the test Boost account's configuration in mode.
func boostConfigurationIn(t *testing.T, mode string) event.TargetWeightConfigurationPayload {
	t.Helper()
	var p event.TargetWeightConfigurationPayload
	for _, e := range newStream(t).out {
		if e.Type == event.TargetWeightConfigurationEventType {
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
		}
	}
	p.Mode = mode
	return p
}
