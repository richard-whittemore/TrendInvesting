package report_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestEveryVenueReportOnARetiredOrderPagesOnce: an order retired as never
// sent that the venue then reports on was sent after all, so the engine
// refuses every such report, whether or not it describes the order as
// released, and each raises one urgent page, in a Boost and a momentum run
// alike. The order stays retired, so no unacknowledged-order page would
// follow. Reading the log again raises the same incident, never another (the
// owner's decision of 2026-10-22; ADR 0019, "Alerting").
func TestEveryVenueReportOnARetiredOrderPagesOnce(t *testing.T) {
	order, earlier := releasedOrder("tw-1", event.TradingModePaper), releasedOrder("tw-0", event.TradingModePaper)
	retiredAt := day(1).Add(time.Minute)
	at := retiredAt.Add(time.Minute)
	fill := func(mutate func(*event.TargetWeightFillPayload)) event.TargetWeightFillPayload {
		p := event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "tw-1", FillID: "f1", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, Price: 100, FilledAt: at}
		mutate(&p)
		return p
	}
	lifecycle := func(mutate func(*event.LimitOrderLifecyclePayload)) event.LimitOrderLifecyclePayload {
		p := event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "tw-1", OrderID: "7", InstrumentID: "SPY", Side: event.OrderSideBuy,
			Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at}
		mutate(&p)
		return p
	}
	for name, payload := range map[string]any{
		"a fill of the order as released":      fill(func(*event.TargetWeightFillPayload) {}),
		"a part fill":                          fill(func(p *event.TargetWeightFillPayload) { p.Quantity = 4 }),
		"a fill past the order's quantity":     fill(func(p *event.TargetWeightFillPayload) { p.Quantity = 10 }),
		"a fill of the wrong side":             fill(func(p *event.TargetWeightFillPayload) { p.Side = event.OrderSideSell }),
		"a fill of another instrument":         fill(func(p *event.TargetWeightFillPayload) { p.InstrumentID = "QQQ" }),
		"a fill for another account":           fill(func(p *event.TargetWeightFillPayload) { p.AccountID = "ira" }),
		"a fill reusing another order's id":    fill(func(p *event.TargetWeightFillPayload) { p.FillID = "f0" }),
		"a report of the order as released":    lifecycle(func(*event.LimitOrderLifecyclePayload) {}),
		"a report of other figures":            lifecycle(func(p *event.LimitOrderLifecyclePayload) { p.Quantity = 10 }),
		"a report of the wrong side":           lifecycle(func(p *event.LimitOrderLifecyclePayload) { p.Side = event.OrderSideSell }),
		"a report of the order's cancellation": lifecycle(func(p *event.LimitOrderLifecyclePayload) { p.Status = event.OrderLifecycleStatusCanceled }),
	} {
		for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				r := &logRun{t: t}
				if strategy == event.TargetWeightStrategyBoost {
					boostDecisionOf(r, order.Tag)
				}
				r.session(0)
				r.release(0, earlier)
				r.release(0, order)
				r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "fill:earlier", day(0).Add(time.Minute),
					event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "tw-0", FillID: "f0", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, Price: 100, FilledAt: day(0).Add(time.Minute)})
				r.session(1)
				r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:tw-1", retiredAt,
					event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "tw-1", InstrumentID: "SPY", Side: order.Side, Quantity: order.Quantity, LimitPrice: order.LimitPrice,
						Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: retiredAt})
				eventType, version := event.FillEventType, event.FillTargetWeightVersion
				if _, ok := payload.(event.LimitOrderLifecyclePayload); ok {
					eventType, version = event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion
				}
				r.add(journal.KindInput, eventType, version, "late", at, payload)

				read := func() []report.Alert {
					t.Helper()
					orders, unread, err := report.OrderLifecycles(r.out, strategy)
					if err != nil {
						t.Fatal(err)
					}
					if o := stateOf(t, orders, "tw-1"); o.State != report.LifecycleRetired {
						t.Fatalf("order %+v, want it still retired", o)
					}
					for _, a := range report.UnacknowledgedAlerts(orders, day(2), 10*time.Minute, func(string) bool { return false }) {
						if a.Severity == report.Urgent {
							t.Errorf("alert %+v: a retired order is never paged as unacknowledged", a)
						}
					}
					return report.UnreadReportAlerts("joint", unread)
				}
				first := read()
				if len(first) != 1 || first[0].Key != "venue-report-unread:late@joint" || first[0].Severity != report.Urgent || !strings.Contains(first[0].Body, "tw-1") {
					t.Fatalf("pages %+v, want one urgent page for the venue's report on the retired order", first)
				}
				if strategy == event.TargetWeightStrategyBoost && eventType == event.FillEventType && !strings.Contains(first[0].Body, "retired as never sent") {
					t.Errorf("body %q, want it to say the order was retired as never sent, the reason the engine refuses the fill for", first[0].Body)
				}
				// A later input, and a second reading, as after a restart.
				r.session(2)
				if again := read(); !reflect.DeepEqual(again, first) {
					t.Errorf("read again: %+v, want the same one incident %+v", again, first)
				}
			})
		}
	}
}
