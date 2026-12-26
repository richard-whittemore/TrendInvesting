package event_test

import (
	"encoding/json"
	"fmt"
	"strings"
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

// TestAnAmbiguousVenueReportNamesEveryReleasedOrder: a report whose payload
// repeats a key at any depth, states a key outside ASCII, or nests past
// LivePayloadKeyDepth may be about any order released before it, even
// beside a valid single ID (ADR 0026, point 2, "Boost"; ADR 0027, "How it
// is read"). At LivePayloadKeyDepth, repeat-free, it names its own order.
func TestAnAmbiguousVenueReportNamesEveryReleasedOrder(t *testing.T) {
	deep := func(depth int) string {
		return `,"x":` + strings.Repeat("[", depth-1) + strings.Repeat("]", depth-1)
	}
	for name, c := range map[string]struct {
		ext    string
		others bool
	}{
		"a repeated ID":           {`,"client_order_id":"tw-a"`, true},
		"a nested repeat":         {`,"x":{"a":1,"a":2}`, true},
		"a key outside ASCII":     {`,"x":{"ſide":1}`, true},
		"one level too deep":      {deep(event.LivePayloadKeyDepth + 1), true},
		"two levels too deep":     {deep(event.LivePayloadKeyDepth + 2), true},
		"at the deepest readable": {deep(event.LivePayloadKeyDepth), false},
		"clean":                   {``, false},
	} {
		for _, typ := range []string{event.FillEventType, event.OrderLifecycleEventType} {
			t.Run(typ+"/"+name, func(t *testing.T) {
				payload := `{"client_order_id":"tw-a"` + c.ext + `}`
				names, ok := event.VenueReportNames(event.Envelope{Type: typ, SchemaVersion: 99, Payload: json.RawMessage(payload)},
					func(id string) bool { return id == "tw-a" || id == "tw-b" })
				if !ok || !names("tw-a") || names("tw-b") != c.others {
					t.Errorf("names tw-a %v and tw-b %v (ok %v), want true and %v", names("tw-a"), names("tw-b"), ok, c.others)
				}
			})
		}
	}
}

// TestWalkKeys: the one key walk gives its four results, clean, repeat,
// non-ASCII and walk error, first finding first, within the bound its
// caller gives (ADR 0027, "How it is read"; fail closed, AGENTS.md).
func TestWalkKeys(t *testing.T) {
	nest := func(depth int) string { return strings.Repeat("[", depth) + strings.Repeat("]", depth) }
	for name, c := range map[string]struct {
		raw       string
		depth     int
		path, key string
		nonASCII  bool
		walkErr   bool
	}{
		"empty":                 {raw: ``, depth: 3},
		"a scalar":              {raw: `7`, depth: 3},
		"a huge number":         {raw: `1e999`, depth: 3},
		"trailing bytes":        {raw: `{} x`, depth: 3},
		"an empty object":       {raw: `{}`, depth: 3},
		"an empty array":        {raw: `[]`, depth: 3},
		"a clean object":        {raw: `{"a":[1,{"b":2}],"c":{}}`, depth: 3},
		"at the bound":          {raw: nest(3), depth: 3},
		"past the bound":        {raw: nest(4), depth: 3, walkErr: true},
		"cut short":             {raw: `{"a":`, depth: 3, walkErr: true},
		"an open array":         {raw: `[`, depth: 3, walkErr: true},
		"a syntax error":        {raw: `{"a" 1}`, depth: 3, walkErr: true},
		"a top-level repeat":    {raw: `{"a":1,"A":2}`, depth: 3, path: "<a key>"},
		"a nested repeat":       {raw: `{"a":[0,{"b":1,"b":2}]}`, depth: 3, path: "a[1].b", key: "b"},
		"a key outside ASCII":   {raw: `{"o":{"ſ":1}}`, depth: 3, path: "o.<a key>", nonASCII: true},
		"first finding first":   {raw: `{"a":1,"a":2,"x":` + nest(9) + `}`, depth: 3, path: "a", key: "a"},
		"depth before a repeat": {raw: `{"x":` + nest(9) + `,"a":1,"a":2}`, depth: 3, walkErr: true},
		"a repeat after 1e999":  {raw: `{"a":1e999,"a":1}`, depth: 3, path: "a", key: "a"},
		"an empty key repeated": {raw: `{"":0,"":1}`, depth: 3, path: "<a key>"},
		"a long key repeated":   {raw: `{"` + strings.Repeat("a", 65) + `":0,"` + strings.Repeat("a", 65) + `":1}`, depth: 3, path: "<a key>"},
		"an unquotable repeat":  {raw: `{"Ab1":1,"ab1":2}`, depth: 3, path: "<a key>"},
	} {
		t.Run(name, func(t *testing.T) {
			f, err := event.WalkKeys([]byte(c.raw), c.depth)
			if (err != nil) != c.walkErr {
				t.Fatalf("error %v, want a walk error %v", err, c.walkErr)
			}
			if c.path == "" {
				if f != nil {
					t.Errorf("finding %+v, want none", f)
				}
				return
			}
			if f == nil || f.Path != c.path || f.Key != c.key || f.Quoted != (c.key != "") || f.NonASCII != c.nonASCII {
				t.Errorf("finding %+v, want path %q key %q non-ASCII %v", f, c.path, c.key, c.nonASCII)
			}
		})
	}
	deep := `{"a":1,"a":2}`
	for range 20 {
		deep = `{"a":` + deep + `}`
	}
	if f, _ := event.WalkKeys([]byte(deep), 30); f == nil || !strings.HasPrefix(f.Path, "...") || strings.Count(f.Path, "a") != event.MaxKeyPathSegments {
		t.Errorf("finding %+v, want the path cut to its innermost %d segments", f, event.MaxKeyPathSegments)
	}
}

// TestWalkKeysAcrossValues: the durable log reader's walk goes on past a
// line's first value, while WalkKeys, the live engine's, ends with it; a
// malformed or cut-short value after the first is neither a finding nor an
// error, a later value nested past the depth bound is the depth error, and
// one in the first value is the error WalkKeys gives (ADR 0027, "How it is
// read", note of 2026-12-25, second).
func TestWalkKeysAcrossValues(t *testing.T) {
	for name, c := range map[string]struct {
		raw              string
		live, across     bool
		liveErr, acrossE bool
	}{
		"a repeat in a second value":  {raw: `{}{"a":1,"a":2}`, across: true},
		"a repeat in a third value":   {raw: `{} [1] {"a":{"b":1,"b":2}}`, across: true},
		"a key outside ASCII later":   {raw: `7 {"ſ":1}`, across: true},
		"a malformed second value":    {raw: `{"a":1}x{"a":1,"a":2}`},
		"a second value cut short":    {raw: `{"a":1}{"b":`},
		"a first value cut short":     {raw: `{"a":`, liveErr: true, acrossE: true},
		"a repeat in the first value": {raw: `{"a":1,"a":2}{}`, live: true, across: true},
		// A later value nested past maxDepth is still the depth error, and
		// a repeat after it is not reached.
		"a later value past the depth": {raw: `{}[[[[1]]]]{"a":1,"a":2}`, acrossE: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, err := event.WalkKeys([]byte(c.raw), 3)
			if (f != nil) != c.live || (err != nil) != c.liveErr {
				t.Errorf("WalkKeys: finding %+v, error %v; want finding %v, error %v", f, err, c.live, c.liveErr)
			}
			f, err = event.WalkKeysAcrossValues([]byte(c.raw), 3)
			if (f != nil) != c.across || (err != nil) != c.acrossE {
				t.Errorf("WalkKeysAcrossValues: finding %+v, error %v; want finding %v, error %v", f, err, c.across, c.acrossE)
			}
		})
	}
}

// TestRefuseAmbiguousPayload: the live refusal's text names the key only
// when it is a plain lower-case name, never a value, and a walk error's
// text is fixed (ADR 0027, "How it is read").
func TestRefuseAmbiguousPayload(t *testing.T) {
	for raw, want := range map[string]string{
		`{"a":1}`: "",
		`{"a":{"total_cash":1,"total_cash":"secret"}}`: `t payload: key "total_cash" is stated more than once, at a.total_cash`,
		`{"secret":1,"Secret":2}`:                      `t payload: a key is stated more than once, at <a key>`,
		`{"ſecret":1}`:                                 `t payload: a key outside ASCII, which encoding/json can match to another key, at <a key>`,
		`{"a":`:                                        `t payload cannot be walked for repeated keys, so it is refused whole`,
		`{"a":` + strings.Repeat("[", event.LivePayloadKeyDepth) + strings.Repeat("]", event.LivePayloadKeyDepth) + `}`: `t payload cannot be walked for repeated keys, so it is refused whole`,
	} {
		err := event.RefuseAmbiguousPayload("t", []byte(raw))
		if got := fmt.Sprint(err); (want == "" && err != nil) || (want != "" && got != want) {
			t.Errorf("%.40s: %v, want %q", raw, err, want)
		}
	}
}
