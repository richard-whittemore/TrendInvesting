package report_test

import (
	"encoding/json"
	"fmt"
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
						checkQualifiedRetirement(t, body, "tw-1", event.OrderRetiredSessionOver)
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
// without regard to case, keeping the last; ADR 0015), or names an ID blank
// after trimming or matching no order released before it (the ID may be
// damaged; ADR 0026, point 2, "Boost", clarified 2026-12-16;
// event.VenueReportNames), may be about any order released before it, so the
// retired order cannot be said to have reached no venue (fail closed,
// AGENTS.md; docs/manual/order-lifecycle.md).
func TestAnUnreadableVenueReportCostsEveryRetiredOrderItsReassurance(t *testing.T) {
	for name, c := range map[string]struct {
		typ      string
		payload  string
		cautious bool
	}{
		"lifecycle not JSON":             {event.OrderLifecycleEventType, `{"client_order_id": "tw-1"`, true},
		"value not JSON":                 {event.FillEventType, `{"client_order_id": "tw-9", "fill": }`, true},
		"fill not JSON":                  {event.FillEventType, `not json`, true},
		"client order ID a number":       {event.OrderLifecycleEventType, `{"client_order_id": 5}`, true},
		"client order ID empty":          {event.FillEventType, `{"client_order_id": ""}`, true},
		"client order ID missing":        {event.OrderLifecycleEventType, `{"account_id": "joint"}`, true},
		"client order ID stated twice":   {event.OrderLifecycleEventType, `{"client_order_id": "tw-1", "client_order_id": "tw-9"}`, true},
		"client order ID mis-cased":      {event.FillEventType, `{"Client_Order_ID": "tw-9"}`, true},
		"both casings stated":            {event.OrderLifecycleEventType, `{"Client_Order_ID": "tw-1", "client_order_id": "tw-9"}`, true},
		"escaped spelling stated too":    {event.FillEventType, `{"client\u005forder_id": "tw-1", "client_order_id": "tw-9"}`, true},
		"an order never released":        {event.OrderLifecycleEventType, `{"client_order_id": "tw-9", "fill": {"client_order_id": "x"}}`, true},
		"ID with a trailing space":       {event.FillEventType, `{"client_order_id": "tw-1 "}`, true},
		"ID blank after trimming":        {event.OrderLifecycleEventType, `{"client_order_id": "  "}`, true},
		"the retired order, well-formed": {event.OrderLifecycleEventType, `{"client_order_id": "tw-1"}`, true},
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
					checkQualifiedRetirement(t, body, "tw-1", event.OrderRetiredSessionOver)
					return
				}
				if c.cautious && (strings.Contains(body, "No venue received it") || !strings.Contains(body, "IBKR reported on it")) {
					t.Errorf("body %q, want the cautious wording: an unreadable report may name this order", body)
				}
				if c.cautious && got[0].Key != "order-retired-reported:tw-1@joint" {
					t.Errorf("key %q, want the corrected notice's own key", got[0].Key)
				}
				if !c.cautious && (!strings.Contains(body, "No venue received it") || strings.Contains(body, "check IBKR")) {
					t.Errorf("body %q, want the plain wording: every report names another order", body)
				}
			})
		}
	}
}

// sessionOverDetail and preCloseDetail are the adapter's own SessionOver
// messages as it journals them in a retirement's detail
// (adapter/ibkr/sender.py); ownerDetail is the kind of free-form reason an
// owner can give the relay's retire command. Each says the order was never
// sent, which a notice that may follow a venue's report must not repeat.
const (
	sessionOverDetail = "order %[1]s was released for the session of 2026-01-01, not today's (2026-01-02); its session is over, so it is never sent (docs/manual/paper-trading.md)"
	preCloseDetail    = "order %[1]s was released for the session of 2026-01-02 and reached the sender at 15:57:00 New York, within 5 minutes of its session's 16:00 close; its session is over, so it is never sent (docs/manual/order-lifecycle.md)"
	ownerDetail       = "no contract ID for %[1]s; it was never sent and no venue received it"
)

// checkQualifiedRetirement fails unless body, a retirement notice for order
// id retired for reason, gives no assurance that the order never reached a
// venue and asks for the IBKR check of open orders and executions by its
// orderRef: a broker listing the notice does not read may have named it
// (fail closed, AGENTS.md; docs/manual/order-lifecycle.md).
func checkQualifiedRetirement(t *testing.T, body, id, reason string) {
	t.Helper()
	for _, unsafe := range []string{"No venue received it", "no venue received it", "never sent", "none will acknowledge it"} {
		if strings.Contains(body, unsafe) {
			t.Errorf("body %q, want no assurance of non-delivery (%q)", body, unsafe)
		}
	}
	for _, want := range []string{"The engine recorded this retirement", "may have reached IBKR", "check IBKR open orders and executions", "orderRef " + id, "reason: " + reason} {
		if !strings.Contains(body, want) {
			t.Errorf("body %q, want %q", body, want)
		}
	}
}

// retiredOrdersLog is a log, for strategy, in which each of ids is released
// at session 0 and retired at session 1 for reason, by by, with detail (a
// format whose one value is the order's ID).
func retiredOrdersLog(t *testing.T, strategy string, ids []string, reason, by, detail string) *logRun {
	t.Helper()
	r := &logRun{t: t}
	if strategy == event.TargetWeightStrategyBoost {
		boostDecisionOf(r, releasedOrder(ids[0], event.TradingModePaper).Tag)
	}
	r.session(0)
	for _, id := range ids {
		r.release(0, releasedOrder(id, event.TradingModePaper))
	}
	r.session(1)
	retiredAt := day(1).Add(time.Minute)
	for _, id := range ids {
		order := releasedOrder(id, event.TradingModePaper)
		r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:"+id, retiredAt,
			event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: id, InstrumentID: "SPY", Side: order.Side, Quantity: order.Quantity, LimitPrice: order.LimitPrice,
				Reason: reason, Detail: fmt.Sprintf(detail, id), RetiredBy: by, RetiredAt: retiredAt})
	}
	return r
}

// TestARetiredNoticeWithoutAKnownStrategyAsksForTheIBKRCheck: only a
// Momentum run's plain notice may say no venue received the order. A notice
// rendered with no strategy, or one this build does not know, gets the
// cautious IBKR-check wording (fail closed, AGENTS.md;
// docs/manual/order-lifecycle.md). Key and severity are unchanged.
func TestARetiredNoticeWithoutAKnownStrategyAsksForTheIBKRCheck(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		r, _, _ := retiredLog(t, strategy)
		orders, _, err := report.OrderLifecycles(r.out, strategy)
		if err != nil {
			t.Fatal(err)
		}
		for name, render := range map[string]func() []report.Alert{
			"no strategy": func() []report.Alert {
				return report.UnacknowledgedAlerts(orders, day(2), 10*time.Minute, func(string) bool { return false })
			},
			"an unknown strategy": func() []report.Alert {
				return report.UnacknowledgedAlertsFor("synthetic-strategy", orders, day(2), 10*time.Minute, func(string) bool { return false })
			},
		} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				got := render()
				if len(got) != 1 || got[0].Key != "order-retired:tw-1@joint" || got[0].Severity != report.Routine || got[0].Kind != report.KindRetired {
					t.Fatalf("alerts %+v, want one routine notice under the ordinary key", got)
				}
				checkQualifiedRetirement(t, got[0].Body, "tw-1", event.OrderRetiredSessionOver)
			})
		}
	}
}

// TestABoostRetiredNoticeShowsTheReasonNotTheDetail: the adapter's
// SessionOver message says the order "is never sent", and an owner's retire
// reason may say the same; the journal keeps either verbatim. Boost's plain
// notice, which says the order may have reached IBKR, shows the
// retirement's reason code instead, so the detail cannot certify
// non-delivery beside it (docs/manual/order-lifecycle.md).
func TestABoostRetiredNoticeShowsTheReasonNotTheDetail(t *testing.T) {
	for name, c := range map[string]struct{ reason, by, detail string }{
		"late session":     {event.OrderRetiredSessionOver, event.OrderRetiredByAdapter, sessionOverDetail},
		"pre-close margin": {event.OrderRetiredSessionOver, event.OrderRetiredByAdapter, preCloseDetail},
		"owner detail":     {event.OrderRetiredByOwnerReason, "owner", ownerDetail},
	} {
		t.Run(name, func(t *testing.T) {
			r := retiredOrdersLog(t, event.TargetWeightStrategyBoost, []string{"tw-1"}, c.reason, c.by, c.detail)
			detail := fmt.Sprintf(c.detail, "tw-1")
			orders, _, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
			if err != nil {
				t.Fatal(err)
			}
			got := report.UnacknowledgedAlertsFor(event.TargetWeightStrategyBoost, orders, day(2), 10*time.Minute, func(string) bool { return false })
			if len(got) != 1 || got[0].Key != "order-retired:tw-1@joint" || got[0].Severity != report.Routine {
				t.Fatalf("alerts %+v, want one routine notice under the ordinary key", got)
			}
			if strings.Contains(got[0].Body, detail) {
				t.Errorf("body %q, want the reason code, not the detail", got[0].Body)
			}
			checkQualifiedRetirement(t, got[0].Body, "tw-1", c.reason)
		})
	}
}

// TestTheCorrectedRetiredNoticeShowsTheReasonNotTheDetail: once IBKR has
// reported on a retired order, the corrected notice warns that the order
// may have reached the venue. For either strategy it then shows the
// retirement's reason code, never the free-form detail: the adapter's
// session-over message and an owner's reason can say the order is never
// sent or that no venue received it, which must not stand beside the
// warning (docs/manual/order-lifecycle.md).
func TestTheCorrectedRetiredNoticeShowsTheReasonNotTheDetail(t *testing.T) {
	for name, c := range map[string]struct{ reason, by, detail string }{
		"late session":     {event.OrderRetiredSessionOver, event.OrderRetiredByAdapter, sessionOverDetail},
		"pre-close margin": {event.OrderRetiredSessionOver, event.OrderRetiredByAdapter, preCloseDetail},
		"owner detail":     {event.OrderRetiredByOwnerReason, "owner", ownerDetail},
	} {
		for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				r := retiredOrdersLog(t, strategy, []string{"tw-1"}, c.reason, c.by, c.detail)
				detail := fmt.Sprintf(c.detail, "tw-1")
				at := day(1).Add(time.Hour)
				r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "late", at,
					event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "tw-1", FillID: "f1", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 9, Price: 100, FilledAt: at})
				orders, _, err := report.OrderLifecycles(r.out, strategy)
				if err != nil {
					t.Fatal(err)
				}
				got := report.UnacknowledgedAlertsFor(strategy, orders, day(2), 10*time.Minute, func(string) bool { return false })
				if len(got) != 1 || got[0].Key != "order-retired-reported:tw-1@joint" || got[0].Severity != report.Routine {
					t.Fatalf("alerts %+v, want the routine corrected notice", got)
				}
				body := got[0].Body
				for _, unsafe := range []string{detail, "never sent", "no venue received it", "No venue received it"} {
					if strings.Contains(body, unsafe) {
						t.Errorf("body %q, want no assurance of non-delivery (%q)", body, unsafe)
					}
				}
				for _, want := range []string{"reason: " + c.reason, "IBKR reported on it", "orderRef is tw-1"} {
					if !strings.Contains(body, want) {
						t.Errorf("body %q, want %q", body, want)
					}
				}
			})
		}
	}
}

// TestAnUnreadableVenueReportCostsEveryRetiredOrderNotOnlyTheOneNamed: a
// venue's report that states the client order ID twice names one retired
// order to encoding/json and maybe another to the venue, so every retired
// order in the log loses the reassurance, not only the one it seems to
// name, and none of their notices repeats a detail that says it was never
// sent (fail closed, AGENTS.md; ADR 0015; docs/manual/order-lifecycle.md).
func TestAnUnreadableVenueReportCostsEveryRetiredOrderNotOnlyTheOneNamed(t *testing.T) {
	for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
		t.Run(strategy, func(t *testing.T) {
			ids := []string{"tw-1", "tw-2"}
			r := retiredOrdersLog(t, strategy, ids, event.OrderRetiredSessionOver, event.OrderRetiredByAdapter, sessionOverDetail)
			r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "odd", day(1).Add(time.Hour), map[string]any{})
			last := &r.out[len(r.out)-1].Envelope
			last.Payload = []byte(`{"client_order_id": "tw-1", "client_order_id": "tw-9"}`)
			last.PayloadHash = event.HashPayload(last.Payload)
			orders, _, err := report.OrderLifecycles(r.out, strategy)
			if err != nil {
				t.Fatal(err)
			}
			got := report.UnacknowledgedAlertsFor(strategy, orders, day(2), 10*time.Minute, func(string) bool { return false })
			if len(got) != len(ids) {
				t.Fatalf("alerts %+v, want one notice per retired order", got)
			}
			for i, a := range got {
				if a.Key != "order-retired-reported:"+ids[i]+"@joint" {
					t.Errorf("notice %d key %q, want the corrected notice for %s", i, a.Key, ids[i])
				}
				for _, unsafe := range []string{"never sent", "No venue received it", "no venue received it"} {
					if strings.Contains(a.Body, unsafe) {
						t.Errorf("%s: body %q, want no assurance of non-delivery (%q)", ids[i], a.Body, unsafe)
					}
				}
				if !strings.Contains(a.Body, "check IBKR") || !strings.Contains(a.Body, "reason: "+event.OrderRetiredSessionOver) {
					t.Errorf("%s: body %q, want the IBKR check and the reason code", ids[i], a.Body)
				}
			}
		})
	}
}

// TestAMomentumRetiredNoticeKeepsTheRecordedDetail: Momentum's plain notice
// says no venue received the order and gives the retirement's recorded
// detail verbatim, as the journal holds it, whether the adapter or the owner
// retired it (ADR 0026, amendment of 2026-10-22;
// docs/manual/order-lifecycle.md).
func TestAMomentumRetiredNoticeKeepsTheRecordedDetail(t *testing.T) {
	for name, c := range map[string]struct{ reason, by, detail string }{
		"late session": {event.OrderRetiredSessionOver, event.OrderRetiredByAdapter, sessionOverDetail},
		"owner detail": {event.OrderRetiredByOwnerReason, "owner", ownerDetail},
	} {
		t.Run(name, func(t *testing.T) {
			r := retiredOrdersLog(t, event.TargetWeightStrategyMomentum, []string{"tw-1"}, c.reason, c.by, c.detail)
			detail := fmt.Sprintf(c.detail, "tw-1")
			orders, _, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyMomentum)
			if err != nil {
				t.Fatal(err)
			}
			got := report.UnacknowledgedAlertsFor(event.TargetWeightStrategyMomentum, orders, day(2), 10*time.Minute, func(string) bool { return false })
			if len(got) != 1 || got[0].Key != "order-retired:tw-1@joint" || got[0].Severity != report.Routine {
				t.Fatalf("alerts %+v, want one routine notice under the ordinary key", got)
			}
			for _, want := range []string{": " + detail + ".", "No venue received it", "retired by " + c.by} {
				if !strings.Contains(got[0].Body, want) {
					t.Errorf("body %q, want %q", got[0].Body, want)
				}
			}
		})
	}
}

// TestARetiredOrderKeepsItsPlainNoticeWhenNoReportCanBeAboutIt: a venue's
// report counts against a retired order's notice only when it names that
// order, or names none readably and was recorded after the order's release
// (ADR 0026, point 2, "Boost", clarified 2026-12-16; event.VenueReportNames).
// A report naming another released order, or recorded before the order was
// released, cannot be about it, so the order keeps its plain notice under
// the plain key, while an order released before an unnamed report takes the
// cautious one (fail closed, AGENTS.md; docs/manual/order-lifecycle.md).
func TestARetiredOrderKeepsItsPlainNoticeWhenNoReportCanBeAboutIt(t *testing.T) {
	unnamed := func(r *logRun, at time.Time) {
		r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "unnamed:"+at.Format(time.RFC3339), at,
			event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: "tw-9", OrderID: "9", InstrumentID: "SPY", Side: event.OrderSideBuy,
				Status: event.OrderLifecycleStatusSubmitted, Quantity: 9, LimitPrice: 101, OccurredAt: at})
	}
	retire := func(r *logRun, o event.OrderReleasedPayload, at time.Time) {
		r.add(journal.KindInput, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:"+o.ClientOrderID, at,
			event.OrderRetiredPayload{AccountID: "joint", ClientOrderID: o.ClientOrderID, InstrumentID: "SPY", Side: o.Side, Quantity: o.Quantity, LimitPrice: o.LimitPrice,
				Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at})
	}
	for name, c := range map[string]struct {
		build func(r *logRun)
		// cautious and plain are the retired orders whose notices must
		// take the cautious and the plain wording.
		cautious, plain []string
	}{
		"a report naming another released order": {func(r *logRun) {
			r.session(0)
			r.release(0, releasedOrder("tw-1", event.TradingModePaper))
			r.release(0, releasedOrder("tw-2", event.TradingModePaper))
			r.session(1)
			retire(r, releasedOrder("tw-1", event.TradingModePaper), day(1).Add(time.Minute))
			r.acknowledge(releasedOrder("tw-2", event.TradingModePaper), day(1).Add(2*time.Minute))
		}, nil, []string{"tw-1"}},
		"an unnamed report before the release": {func(r *logRun) {
			r.session(0)
			unnamed(r, day(0).Add(time.Minute))
			r.release(0, releasedOrder("tw-1", event.TradingModePaper))
			r.session(1)
			retire(r, releasedOrder("tw-1", event.TradingModePaper), day(1).Add(time.Minute))
		}, nil, []string{"tw-1"}},
		"two orders, released before and after an unnamed report": {func(r *logRun) {
			r.session(0)
			r.release(0, releasedOrder("tw-1", event.TradingModePaper))
			r.session(1)
			retire(r, releasedOrder("tw-1", event.TradingModePaper), day(1).Add(time.Minute))
			unnamed(r, day(1).Add(2*time.Minute))
			r.release(1, releasedOrder("tw-2", event.TradingModePaper))
			r.session(2)
			retire(r, releasedOrder("tw-2", event.TradingModePaper), day(2).Add(time.Minute))
		}, []string{"tw-1"}, []string{"tw-2"}},
	} {
		for _, strategy := range []string{event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum} {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				r := &logRun{t: t}
				if strategy == event.TargetWeightStrategyBoost {
					boostDecisionOf(r, "targets")
				}
				c.build(r)
				orders, _, err := report.OrderLifecycles(r.out, strategy)
				if err != nil {
					t.Fatal(err)
				}
				got := map[string]report.Alert{}
				for _, a := range report.UnacknowledgedAlertsFor(strategy, orders, day(3), 10*time.Minute, func(string) bool { return false }) {
					if a.Kind == report.KindRetired {
						got[strings.TrimSuffix(strings.SplitN(a.Key, ":", 2)[1], "@joint")] = a
					}
				}
				if len(got) != len(c.cautious)+len(c.plain) {
					t.Fatalf("retirement notices %+v, want one each for %v and %v", got, c.cautious, c.plain)
				}
				for _, id := range c.cautious {
					a := got[id]
					if a.Key != "order-retired-reported:"+id+"@joint" || strings.Contains(a.Body, "No venue received it") || !strings.Contains(a.Body, "IBKR reported on it") {
						t.Errorf("notice for %s %+v, want the cautious notice under its own key", id, a)
					}
				}
				for _, id := range c.plain {
					a := got[id]
					if a.Key != "order-retired:"+id+"@joint" || strings.Contains(a.Body, "IBKR reported on it") {
						t.Errorf("notice for %s %+v, want the plain notice under the plain key", id, a)
					}
					if strategy == event.TargetWeightStrategyBoost {
						checkQualifiedRetirement(t, a.Body, id, event.OrderRetiredSessionOver)
					} else if !strings.Contains(a.Body, "No venue received it") {
						t.Errorf("notice for %s %q, want Momentum's plain wording", id, a.Body)
					}
				}
			})
		}
	}
}

// TestARetiredNoticeSaysTheReportIsPagedOnlyWhenItIs: a venue's report that
// can be read and names no order released before it raises no page of its
// own (OrderLifecycles), so the cautious notice it causes must not promise
// one: it says no page may follow and to check IBKR. A report that is
// unread, as one on the retired order is, or any report in a Boost dry-run
// log (ADR 0026, point 3, "Mode"), is paged, and the notice says so (fail
// closed, AGENTS.md; docs/manual/order-lifecycle.md).
func TestARetiredNoticeSaysTheReportIsPagedOnlyWhenItIs(t *testing.T) {
	const boostLive = "boost-live"
	for name, c := range map[string]struct {
		clientID string
		fill     bool
		paged    bool // outside a Boost dry run, which pages every report
	}{
		"a readable lifecycle report naming no released order": {"tw-9", false, false},
		"a readable fill naming no released order":             {"tw-9", true, false},
		"a lifecycle report on the retired order":              {"tw-1", false, true},
		"a fill on the retired order":                          {"tw-1", true, true},
	} {
		for _, run := range []string{event.TargetWeightStrategyBoost, boostLive, event.TargetWeightStrategyMomentum} {
			t.Run(run+"/"+name, func(t *testing.T) {
				strategy := run
				if run == boostLive {
					strategy = event.TargetWeightStrategyBoost
				}
				r, order, retiredAt := retiredLog(t, strategy)
				if run == boostLive {
					asLiveRun(r)
				}
				at := retiredAt.Add(time.Hour)
				if c.fill {
					r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, "late", at,
						event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: c.clientID, FillID: "f9", InstrumentID: "SPY", Side: order.Side,
							Quantity: order.Quantity, Price: order.LimitPrice, FilledAt: at})
				} else {
					r.add(journal.KindInput, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "late", at,
						event.LimitOrderLifecyclePayload{AccountID: "joint", ClientOrderID: c.clientID, OrderID: "9", InstrumentID: "SPY", Side: order.Side,
							Status: event.OrderLifecycleStatusSubmitted, Quantity: order.Quantity, LimitPrice: order.LimitPrice, OccurredAt: at})
				}
				orders, unread, err := report.OrderLifecycles(r.out, strategy)
				if err != nil {
					t.Fatal(err)
				}
				paged := c.paged || run == event.TargetWeightStrategyBoost
				if (len(unread) > 0) != paged {
					t.Fatalf("unread %+v, want paged %v", unread, paged)
				}
				checkPagedLine(t, strategy, orders, paged)
			})
		}
	}
}

// TestARetiredNoticeCountsARepeatOfAPagedFillAsPaged: the Boost engine pages
// an execution it refuses once, so the same execution delivered again raises
// no page of its own; its first copy was paged ("venue report ... not
// read"), so the notice still says the report is paged separately (fail
// closed, AGENTS.md; docs/manual/order-lifecycle.md).
func TestARetiredNoticeCountsARepeatOfAPagedFillAsPaged(t *testing.T) {
	for _, run := range []string{"dry-run", "live"} {
		t.Run(run, func(t *testing.T) {
			r, order, retiredAt := retiredLog(t, event.TargetWeightStrategyBoost)
			if run == "live" {
				asLiveRun(r)
			}
			for i, id := range []string{"late", "late:again"} {
				at := retiredAt.Add(time.Duration(i+1) * time.Hour)
				r.add(journal.KindInput, event.FillEventType, event.FillTargetWeightVersion, id, at,
					event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: "tw-1", FillID: "f1", InstrumentID: "SPY", Side: order.Side,
						Quantity: order.Quantity, Price: order.LimitPrice, FilledAt: retiredAt.Add(time.Hour)})
			}
			orders, unread, err := report.OrderLifecycles(r.out, event.TargetWeightStrategyBoost)
			if err != nil {
				t.Fatal(err)
			}
			if len(unread) != 1 || unread[0].InputID != "late" {
				t.Fatalf("unread %+v, want the first copy only", unread)
			}
			checkPagedLine(t, event.TargetWeightStrategyBoost, orders, true)
		})
	}
}

// checkPagedLine checks that tw-1's cautious retirement notice says the
// venue's report is paged separately when paged, and otherwise that it may
// be the only word of it.
func checkPagedLine(t *testing.T, strategy string, orders []report.Order, paged bool) {
	t.Helper()
	got := report.UnacknowledgedAlertsFor(strategy, orders, day(2), 10*time.Minute, func(string) bool { return false })
	if len(got) != 1 || got[0].Key != "order-retired-reported:tw-1@joint" {
		t.Fatalf("alerts %+v, want the cautious retirement notice", got)
	}
	const pagedLine = "The venue's report is paged separately."
	const unpagedLine = "The venue's report that may be about it raises no page of its own, so this notice may be the only word of it: check IBKR before acting."
	body := got[0].Body
	if paged && (!strings.Contains(body, pagedLine) || strings.Contains(body, unpagedLine)) {
		t.Errorf("body %q, want %q", body, pagedLine)
	}
	if !paged && (strings.Contains(body, pagedLine) || !strings.Contains(body, unpagedLine)) {
		t.Errorf("body %q, want %q and no promise of a page", body, unpagedLine)
	}
}

// asLiveRun makes r's Boost configuration a live run's (its account, joint,
// is no IBKR paper account), so a report naming no released order is
// reconciliation's to explain, not a dry-run's stray, as in a paper run.
func asLiveRun(r *logRun) {
	r.t.Helper()
	for i, e := range r.out {
		if e.Envelope.Type != event.TargetWeightConfigurationEventType {
			continue
		}
		var p event.TargetWeightConfigurationPayload
		if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
			r.t.Fatal(err)
		}
		p.Mode = event.TradingModeLive
		raw, err := json.Marshal(p)
		if err != nil {
			r.t.Fatal(err)
		}
		r.out[i].Envelope.Payload, r.out[i].Envelope.PayloadHash = raw, event.HashPayload(raw)
		return
	}
	r.t.Fatal("no configuration in the log")
}
