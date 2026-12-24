package event_test

import (
	"encoding/json"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestVenueReportNames: a venue's report names the order its
// client_order_id states, read at any schema version whatever else it
// holds; one that states none that reads, or one that matches no order the
// run released, may be about any order released before it
// (ADR 0026, point 2, "Boost", clarified 2026-12-16); and any
// other input names none.
func TestVenueReportNames(t *testing.T) {
	for name, c := range map[string]struct {
		typ, payload     string
		ok, same, others bool
	}{
		"a fill":                  {event.FillEventType, `{"client_order_id":"tw-a"}`, true, true, false},
		"a status report":         {event.OrderLifecycleEventType, `{"client_order_id":"tw-a","status":{"new":"shape"}}`, true, true, false},
		"another order":           {event.FillEventType, `{"client_order_id":"tw-b"}`, true, false, true},
		"an order ID cut short":   {event.FillEventType, `{"client_order_id":"tw-"}`, true, true, true},
		"a trailing space":        {event.OrderLifecycleEventType, `{"client_order_id":"tw-a "}`, true, true, true},
		"an order not of the run": {event.FillEventType, `{"client_order_id":"tw-z"}`, true, true, true},
		"two IDs in a fill":       {event.FillEventType, `{"client_order_id":"tw-a","client_order_id":"tw-b"}`, true, true, true},
		"two lifecycle IDs":       {event.OrderLifecycleEventType, `{"client_order_id":"tw-b","CLIENT_ORDER_ID":"tw-a"}`, true, true, true},
		"one ID, two statuses":    {event.OrderLifecycleEventType, `{"client_order_id":"tw-a","status":"x","status":"y"}`, true, true, false},
		"no order ID":             {event.FillEventType, `{}`, true, true, true},
		"a blank order ID":        {event.FillEventType, `{"client_order_id":" "}`, true, true, true},
		"an order ID of no text":  {event.OrderLifecycleEventType, `{"client_order_id":7}`, true, true, true},
		"no object":               {event.OrderLifecycleEventType, `[]`, true, true, true},
		"null":                    {event.FillEventType, `null`, true, true, true},
		"not a report of a venue": {event.OrderRetiredEventType, `{"client_order_id":"tw-a"}`, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			names, ok := event.VenueReportNames(event.Envelope{Type: c.typ, SchemaVersion: 99, Payload: json.RawMessage(c.payload)},
				func(id string) bool { return id == "tw-a" || id == "tw-b" })
			if ok != c.ok {
				t.Fatalf("ok = %v, want %v", ok, c.ok)
			}
			if ok && (names("tw-a") != c.same || names("tw-b") != c.others) {
				t.Errorf("names tw-a %v and tw-b %v, want %v and %v", names("tw-a"), names("tw-b"), c.same, c.others)
			}
		})
	}
}

// TestARefusedReportOnlyStopsARetirement: a report the run refused leaves its
// order working with what had filled, and stops nothing but its retirement
// as never sent; an input that is no venue's report stops none.
func TestARefusedReportOnlyStopsARetirement(t *testing.T) {
	released := func(id string) event.OrderReleasedPayload {
		return event.OrderReleasedPayload{AccountID: "ira", ClientOrderID: id, InstrumentID: "AAA", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 10}
	}
	retire := func(r *event.OrderReports, id string) error {
		_, err := r.Retire(event.OrderRetiredPayload{AccountID: "ira", ClientOrderID: id, InstrumentID: "AAA", Side: event.OrderSideSell, Quantity: 5, LimitPrice: 10})
		return err
	}
	r := event.NewOrderReports()
	r.Release(released("tw-a"))
	r.Release(released("tw-b"))
	payload := json.RawMessage(`{"client_order_id":"tw-a"}`)
	r.Refused(event.Envelope{Type: event.RebalanceClearedEventType, Payload: json.RawMessage(`{}`)})
	r.Refused(event.Envelope{Type: event.FillEventType, SchemaVersion: 99, Payload: payload})
	if got := r.Working(); len(got) != 2 {
		t.Errorf("working %v, want both orders still", got)
	}
	if o, _ := r.Order("tw-a"); o.Filled != 0 || len(o.Fills) != 0 {
		t.Errorf("order %+v, want nothing filled", o)
	}
	if err := retire(r, "tw-a"); err == nil {
		t.Error("the order a refused report names was retired as never sent")
	}
	if err := retire(r, "tw-b"); err != nil {
		t.Errorf("the retirement of an order no report names: %v, want it read", err)
	}
}
