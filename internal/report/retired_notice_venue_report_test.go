package report_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestARetiredNoticeNeverSaysNoVenueReceivedAnOrderTheVenueReportedOn: a
// venue's report naming a retired order shows it was sent after all, so the
// retirement notice the owner first receives must not reassure that no venue
// received it; it tells the owner to check IBKR, as the day's summary does,
// and the report still pages as unread. A plain retirement, with no venue
// report naming the order, keeps the notice that no venue received it (the
// owner's decision of 2026-10-22; docs/manual/order-lifecycle.md; fail
// closed, AGENTS.md).
func TestARetiredNoticeNeverSaysNoVenueReceivedAnOrderTheVenueReportedOn(t *testing.T) {
	order := releasedOrder("tw-1", event.TradingModePaper)
	retiredAt := day(1).Add(time.Minute)
	at := retiredAt.Add(time.Minute)
	fill := event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "tw-1", FillID: "f1", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, Price: 100, FilledAt: at}
	lifecycle := event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "tw-1", OrderID: "7", InstrumentID: "SPY", Side: event.OrderSideBuy,
		Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at}
	for name, late := range map[string]any{"no venue report": nil, "a later fill": fill, "a later lifecycle report": lifecycle} {
		for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				r := &logRun{t: t}
				if strategy == event.TargetWeightStrategyBoost {
					boostDecisionOf(r, order.Tag)
				}
				r.session(0)
				r.release(0, order)
				r.session(1)
				r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:tw-1", retiredAt,
					event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "tw-1", InstrumentID: "SPY", Side: order.Side, Quantity: order.Quantity, LimitPrice: order.LimitPrice,
						Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: retiredAt})
				switch p := late.(type) {
				case event.TargetWeightFillPayload:
					r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "late", at, p)
				case event.LimitOrderLifecyclePayload:
					r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "late", at, p)
				}
				orders, unread, err := report.OrderLifecycles(r.out, strategy)
				if err != nil {
					t.Fatal(err)
				}
				// Before the notice's first delivery: nothing has been sent yet.
				got := report.UnacknowledgedAlerts(orders, day(2), 10*time.Minute, func(string) bool { return false })
				if len(got) != 1 || got[0].Kind != report.KindRetired || got[0].Severity != report.Routine || got[0].Key != "order-retired:tw-1@joint" {
					t.Fatalf("alerts %+v, want one routine retirement notice", got)
				}
				body := got[0].Body
				if late == nil {
					if !strings.Contains(body, "No venue received it") || strings.Contains(body, "check IBKR") {
						t.Errorf("body %q, want a plain retirement to keep saying no venue received it", body)
					}
					if len(unread) != 0 {
						t.Errorf("unread %+v, want none", unread)
					}
					return
				}
				if strings.Contains(body, "No venue received it") || strings.Contains(body, "never sent") {
					t.Errorf("body %q, want no reassurance that the order never reached a venue the venue reported on", body)
				}
				if !strings.Contains(body, "IBKR reported on it") || !strings.Contains(body, "check IBKR") {
					t.Errorf("body %q, want it to say IBKR reported on the order and to check IBKR", body)
				}
				pages := report.UnreadReportAlerts("joint", unread)
				if len(pages) != 1 || pages[0].Key != "venue-report-unread:late@joint" || pages[0].Severity != report.Urgent {
					t.Errorf("pages %+v, want the venue's report still paged as unread", pages)
				}
			})
		}
	}
}
