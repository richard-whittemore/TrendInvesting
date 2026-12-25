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
				got := report.UnacknowledgedAlertsFor(strategy, orders, day(2), 10*time.Minute, func(string) bool { return false })
				key := "order-retired:tw-1@joint"
				if late != nil {
					key = "order-retired-reported:tw-1@joint"
				}
				if len(got) != 1 || got[0].Kind != report.KindRetired || got[0].Severity != report.Routine || got[0].Key != key {
					t.Fatalf("alerts %+v, want one routine retirement notice keyed %s", got, key)
				}
				body := got[0].Body
				if late == nil {
					if strategy == event.TargetWeightStrategyBoost {
						checkQualifiedBoostRetirement(t, body)
					} else if !strings.Contains(body, "No venue received it") || strings.Contains(body, "check IBKR") {
						t.Errorf("body %q, want a plain Momentum retirement to keep saying no venue received it", body)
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

// retiredLog is a log in which tw-1 is released and then retired as session
// over, for strategy.
func retiredLog(t *testing.T, strategy string) (*logRun, event.OrderReleasedPayload, time.Time) {
	t.Helper()
	order := releasedOrder("tw-1", event.TradingModePaper)
	retiredAt := day(1).Add(time.Minute)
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
	return r, order, retiredAt
}

// undelivered returns the alerts whose keys delivered has not yet sent, as
// the reporter delivers them: a key already sent is never sent again.
func undelivered(alerts []report.Alert, delivered map[string]bool) []report.Alert {
	var out []report.Alert
	for _, a := range alerts {
		if !delivered[a.Key] {
			out = append(out, a)
		}
	}
	return out
}

// TestTheCorrectedRetiredNoticeIsToldAfterThePlainOneWasDelivered: in the
// usual order the plain retirement notice is delivered within minutes and
// the venue's report comes later. The corrected notice must still reach the
// owner then, so it cannot reuse a key the reporter has already sent (fail
// closed, AGENTS.md; docs/manual/order-lifecycle.md).
func TestTheCorrectedRetiredNoticeIsToldAfterThePlainOneWasDelivered(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		t.Run(strategy, func(t *testing.T) {
			r, _, retiredAt := retiredLog(t, strategy)
			orders, _, err := report.OrderLifecycles(r.out, strategy)
			if err != nil {
				t.Fatal(err)
			}
			delivered := map[string]bool{}
			for _, a := range report.UnacknowledgedAlerts(orders, day(2), 10*time.Minute, func(k string) bool { return delivered[k] }) {
				delivered[a.Key] = true
			}
			if len(delivered) != 1 {
				t.Fatalf("delivered %v, want the plain notice only", delivered)
			}
			at := retiredAt.Add(time.Hour)
			r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "late", at,
				event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "tw-1", OrderID: "7", InstrumentID: "SPY", Side: event.OrderSideBuy,
					Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at})
			orders, _, err = report.OrderLifecycles(r.out, strategy)
			if err != nil {
				t.Fatal(err)
			}
			got := undelivered(report.UnacknowledgedAlerts(orders, day(2), 10*time.Minute, func(k string) bool { return delivered[k] }), delivered)
			if len(got) != 1 || got[0].Kind != report.KindRetired || got[0].Severity != report.Routine ||
				!strings.Contains(got[0].Body, "IBKR reported on it") || !strings.Contains(got[0].Body, "check IBKR") {
				t.Fatalf("alerts still to send %+v, want the corrected retirement notice", got)
			}
		})
	}
}

// TestAnUnreadableVenueReportCostsEveryRetiredOrderItsReassurance: a venue
// report whose payload does not read, names no readable client order ID, or
// states that key twice or in another case (which encoding/json would match
// without regard to case, keeping the last; ADR 0015), may be about any order, so no retired order in that log can be said to
// have reached no venue (fail closed, AGENTS.md;
// docs/manual/order-lifecycle.md). Well-formed reports naming other orders
// leave the plain notice as it is.
func TestAnUnreadableVenueReportCostsEveryRetiredOrderItsReassurance(t *testing.T) {
	for name, c := range map[string]struct {
		typ      string
		payload  string
		cautious bool
	}{
		"lifecycle not JSON":           {event.OrderLifecycleEventType, `{"client_order_id": "tw-1"`, true},
		"value not JSON":               {event.FillEventType, `{"client_order_id": "tw-9", "fill": }`, true},
		"fill not JSON":                {event.FillEventType, `not json`, true},
		"client order ID a number":     {event.OrderLifecycleEventType, `{"client_order_id": 5}`, true},
		"client order ID empty":        {event.FillEventType, `{"client_order_id": ""}`, true},
		"client order ID missing":      {event.OrderLifecycleEventType, `{"account_id": "joint"}`, true},
		"client order ID stated twice": {event.OrderLifecycleEventType, `{"client_order_id": "tw-1", "client_order_id": "tw-9"}`, true},
		"client order ID mis-cased":    {event.FillEventType, `{"Client_Order_ID": "tw-9"}`, true},
		"both casings stated":          {event.OrderLifecycleEventType, `{"Client_Order_ID": "tw-1", "client_order_id": "tw-9"}`, true},
		"escaped spelling stated too":  {event.FillEventType, `{"client\u005forder_id": "tw-1", "client_order_id": "tw-9"}`, true},
		"another order, well-formed":   {event.OrderLifecycleEventType, `{"client_order_id": "tw-9", "fill": {"client_order_id": "x"}}`, false},
	} {
		for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				r, _, retiredAt := retiredLog(t, strategy)
				at := retiredAt.Add(time.Hour)
				version := event.OrderLifecycleLimitVersion
				if c.typ == event.FillEventType {
					version = event.FillTargetWeightVersion
				}
				r.add(journal.KindInput, c.typ, version, "odd", at, map[string]any{})
				last := &r.out[len(r.out)-1].Envelope
				last.Payload = []byte(c.payload)
				last.PayloadHash = event.HashPayload(last.Payload)
				orders, _, err := report.OrderLifecycles(r.out, strategy)
				if err != nil {
					t.Fatal(err)
				}
				got := report.UnacknowledgedAlertsFor(strategy, orders, day(2), 10*time.Minute, func(string) bool { return false })
				if len(got) != 1 || got[0].Kind != report.KindRetired {
					t.Fatalf("alerts %+v, want one retirement notice", got)
				}
				body := got[0].Body
				if !c.cautious && strategy == event.TargetWeightStrategyBoost {
					checkQualifiedBoostRetirement(t, body)
					return
				}
				if c.cautious && (strings.Contains(body, "No venue received it") || !strings.Contains(body, "check IBKR")) {
					t.Errorf("body %q, want the cautious wording: an unreadable report may name this order", body)
				}
				if !c.cautious && (!strings.Contains(body, "No venue received it") || strings.Contains(body, "check IBKR")) {
					t.Errorf("body %q, want the plain wording: every report names another order", body)
				}
			})
		}
	}
}

// checkQualifiedBoostRetirement fails unless body, a plain Boost retirement
// notice, says the engine recorded the retirement and the order may have
// reached IBKR, with no assurance that it was never sent: a listing the
// notice does not read may have named it (ADR 0019, amended 2026-10-17,
// reading 4; docs/manual/order-lifecycle.md).
func checkQualifiedBoostRetirement(t *testing.T, body string) {
	t.Helper()
	for _, unsafe := range []string{"No venue received it", "never sent", "none will acknowledge it"} {
		if strings.Contains(body, unsafe) {
			t.Errorf("body %q, want no assurance of non-delivery (%q)", body, unsafe)
		}
	}
	for _, want := range []string{"The engine recorded this retirement", "may have reached IBKR", "check IBKR open orders and executions", "orderRef tw-1", "session over"} {
		if !strings.Contains(body, want) {
			t.Errorf("body %q, want %q", body, want)
		}
	}
}

// TestUnacknowledgedAlertsWithoutStrategyQualifiesRetirement: a caller that
// passes no strategy gets the qualified notice, the safe default.
func TestUnacknowledgedAlertsWithoutStrategyQualifiesRetirement(t *testing.T) {
	r, _, _ := retiredLog(t, event.TargetWeightStrategyBoost)
	orders, _, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
	if err != nil {
		t.Fatal(err)
	}
	got := report.UnacknowledgedAlerts(orders, day(2), 10*time.Minute, func(string) bool { return false })
	if len(got) != 1 || got[0].Key != "order-retired:tw-1@joint" || got[0].Severity != report.Routine {
		t.Fatalf("alerts %+v, want one routine notice under the ordinary key", got)
	}
	checkQualifiedBoostRetirement(t, got[0].Body)
}

// TestQualifiedBoostRetirementShowsTheReasonNotTheDetail: the adapter's
// SessionOver message says the order "is never sent", and an owner's retire
// detail may say the same; the relay keeps either verbatim. A Boost notice
// that says the order may have reached IBKR shows the retirement's reason
// code, never that free-form detail, so it cannot certify non-delivery
// (ADR 0019, amended 2026-10-17, reading 4; docs/manual/order-lifecycle.md).
func TestQualifiedBoostRetirementShowsTheReasonNotTheDetail(t *testing.T) {
	for name, c := range map[string]struct{ reason, by, detail string }{
		"late session": {event.OrderRetiredSessionOver, event.OrderRetiredByAdapter,
			"order tw-1 was released for the session of 2026-01-01, not today's (2026-01-02); its session is over, so it is never sent (docs/manual/paper-trading.md)"},
		"pre-close margin": {event.OrderRetiredSessionOver, event.OrderRetiredByAdapter,
			"order tw-1 was released for the session of 2026-01-02 and reached the sender at 15:57:00 New York, within 5 minutes of its session's 16:00 close; its session is over, so it is never sent (docs/manual/order-lifecycle.md)"},
		"owner detail": {event.OrderRetiredByOwnerReason, "owner",
			"no contract ID; it was never sent and no venue received it"},
	} {
		t.Run(name, func(t *testing.T) {
			order := releasedOrder("tw-1", event.TradingModePaper)
			retiredAt := day(1).Add(time.Minute)
			r := &logRun{t: t}
			boostDecisionOf(r, order.Tag)
			r.session(0)
			r.release(0, order)
			r.session(1)
			r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:tw-1", retiredAt,
				event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "tw-1", InstrumentID: "SPY", Side: order.Side, Quantity: order.Quantity, LimitPrice: order.LimitPrice,
					Reason: c.reason, Detail: c.detail, RetiredBy: c.by, RetiredAt: retiredAt})
			orders, _, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
			if err != nil {
				t.Fatal(err)
			}
			got := report.UnacknowledgedAlertsFor(event.TargetWeightStrategyBoost, orders, day(2), 10*time.Minute, func(string) bool { return false })
			if len(got) != 1 || got[0].Kind != report.KindRetired {
				t.Fatalf("alerts %+v, want one retirement notice", got)
			}
			body := got[0].Body
			for _, unsafe := range []string{"never sent", "no venue received it", c.detail} {
				if strings.Contains(body, unsafe) {
					t.Errorf("body %q, want no assurance of non-delivery (%q)", body, unsafe)
				}
			}
			for _, want := range []string{c.reason, "may have reached IBKR", "orderRef tw-1"} {
				if !strings.Contains(body, want) {
					t.Errorf("body %q, want %q", body, want)
				}
			}
		})
	}
}

// TestTheCorrectedRetiredNoticeShowsTheReasonNotTheDetail: the notice that
// IBKR reported on a retired order replaces the plain one, so, as Boost's
// plain notice does, it shows the retirement's reason code, never the
// adapter's free-form detail that says the order "is never sent" (ADR 0019,
// amended 2026-10-17, reading 4; docs/manual/order-lifecycle.md).
func TestTheCorrectedRetiredNoticeShowsTheReasonNotTheDetail(t *testing.T) {
	const detail = "order tw-1 was released for the session of 2026-01-01, not today's (2026-01-02); its session is over, so it is never sent (docs/manual/paper-trading.md)"
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		t.Run(strategy, func(t *testing.T) {
			order := releasedOrder("tw-1", event.TradingModePaper)
			retiredAt := day(1).Add(time.Minute)
			at := retiredAt.Add(time.Minute)
			r := &logRun{t: t}
			if strategy == event.TargetWeightStrategyBoost {
				boostDecisionOf(r, order.Tag)
			}
			r.session(0)
			r.release(0, order)
			r.session(1)
			r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:tw-1", retiredAt,
				event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: "tw-1", InstrumentID: "SPY", Side: order.Side, Quantity: order.Quantity, LimitPrice: order.LimitPrice,
					Reason: event.OrderRetiredSessionOver, Detail: detail, RetiredBy: event.OrderRetiredByAdapter, RetiredAt: retiredAt})
			r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "late", at,
				event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "tw-1", FillID: "f1", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, Price: 100, FilledAt: at})
			orders, _, err := report.OrderLifecycles(r.out, strategy)
			if err != nil {
				t.Fatal(err)
			}
			got := report.UnacknowledgedAlertsFor(strategy, orders, day(2), 10*time.Minute, func(string) bool { return false })
			if len(got) != 1 || got[0].Key != "order-retired-reported:tw-1@joint" {
				t.Fatalf("alerts %+v, want the corrected retirement notice", got)
			}
			body := got[0].Body
			if strings.Contains(body, detail) || strings.Contains(body, "never sent") || !strings.Contains(body, "reason: "+event.OrderRetiredSessionOver) {
				t.Errorf("body %q, want the reason code and not the free-form detail", body)
			}
		})
	}
}
