package targetweight_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// withExtension is in with ext, one member, put first in its payload's
// object, and the payload hash restated.
func withExtension(in event.Envelope, ext string) event.Envelope {
	in.Payload = append([]byte("{"+ext+","), in.Payload[1:]...)
	in.PayloadHash = event.HashPayload(in.Payload)
	return in
}

// deepExtension is an extension member whose payload nests depth levels.
func deepExtension(depth int) string {
	return `"x":` + strings.Repeat("[", depth-1) + strings.Repeat("]", depth-1)
}

// ambiguities are the three payloads the live rule refuses, each with the
// cause the ambiguous-payload refusal (event.RefuseAmbiguousPayload) must
// give (docs/manual/engine.md, "An input that repeats a
// key"): a key repeated below the top level, a key outside ASCII, and a
// payload deeper than a durable log line can hold.
func ambiguities(typ string) map[string]struct{ ext, cause string } {
	return map[string]struct{ ext, cause string }{
		"nested repeat": {`"x":{"a":1,"a":2}`, typ + ` payload: key "a" is stated more than once, at x.a`},
		"non-ascii key": {`"x":{"ſide":1}`, typ + ` payload: a key outside ASCII, which encoding/json can match to another key, at x.<a key>`},
		"too deep":      {deepExtension(event.LivePayloadKeyDepth + 1), typ + ` payload cannot be walked for repeated keys, so it is refused whole`},
	}
}

// assertStoppingRefusal checks one ambiguous-payload refusal
// (event.RefuseAmbiguousPayload): a stopping refusal of the uncounted input
// with the cause, returned with one version 1 mark (for a payload deeper than
// event.LivePayloadKeyDepth the mark is never durable; the engine's own test
// of that stop is in cmd/engine).
func assertStoppingRefusal(t *testing.T, in event.Envelope, out []event.Envelope, err error, cause string) {
	t.Helper()
	var failed *event.ProcessingFailedError
	if !errors.As(err, &failed) || !failed.Refused || failed.InputID != in.ID || failed.InputType != in.Type || failed.Err == nil || failed.Err.Error() != cause {
		t.Fatalf("got %v, want a stopping refusal with cause %q", err, cause)
	}
	if len(cause) > 2048 {
		t.Errorf("cause is %d bytes, want at most 2048", len(cause))
	}
	if got := refusalOf(t, out); got.InputID != in.ID || got.InputType != in.Type || got.Reason != err.Error() || got.Validate() != nil {
		t.Errorf("mark %+v, want the uncounted input and the stop's text", got)
	}
}

// TestAnInputThatRepeatsAKeyAtAnyDepthStopsTheRun: every money-gating input
// whose refusal is recorded is refused before it is read when its payload
// repeats a key at any depth, states a key outside ASCII, or nests deeper
// than LivePayloadKeyDepth; the refusal is one version 1 mark and a
// stopping error (ADR 0027, "How it is read"; fail closed, AGENTS.md).
func TestAnInputThatRepeatsAKeyAtAnyDepthStopsTheRun(t *testing.T) {
	for strategy, setup := range map[string]func(*testing.T) (*targetweight.Handler, *stream){"boost": configured, "momentum": momentumHandler} {
		account := map[string]string{"boost": "joint", "momentum": iraAccount}[strategy]
		_, s := setup(t)
		for _, base := range refusedReports(t, s, account, sessionEnd(0)) {
			for name, c := range ambiguities(base.Type) {
				t.Run(strategy+"/"+base.Type+"/"+name, func(t *testing.T) {
					h, s := setup(t)
					in := withExtension(refusedReports(t, s, account, sessionEnd(0))[indexOf(t, base.Type)], c.ext)
					out, err := h.Apply(t.Context(), in)
					assertStoppingRefusal(t, in, out, err, c.cause)
				})
			}
		}
	}
}

// indexOf is where refusedReports puts its report of typ.
func indexOf(t *testing.T, typ string) int {
	t.Helper()
	for i, want := range []string{event.FillEventType, event.OrderLifecycleEventType, event.OrderRetiredEventType, event.RebalanceClearedEventType} {
		if want == typ {
			return i
		}
	}
	t.Fatalf("no report of type %s", typ)
	return -1
}

// TestAnObservationThatRepeatsAKeyAtAnyDepthStopsTheRun: an
// account.broker.snapshot or account.reconciliation whose payload is
// ambiguous below its top level is refused whole with a stopping mark,
// where the decoder would have kept the last copy (ADR 0019; ADR 0027).
func TestAnObservationThatRepeatsAKeyAtAnyDepthStopsTheRun(t *testing.T) {
	obs := observation("joint", 0, 1000)
	for _, broker := range []bool{true, false} {
		typ := map[bool]string{true: event.BrokerSnapshotEventType, false: event.ReconciliationEventType}[broker]
		for name, c := range ambiguities(typ) {
			t.Run(typ+"/"+name, func(t *testing.T) {
				h, s := bookedBoost(t)
				var in event.Envelope
				if broker {
					in = s.broker(t, "reading", borrowing(obs.AsOf))
				} else {
					in = reconciliationInput(t, s, "reading", obs)
				}
				in = withExtension(in, c.ext)
				out, err := h.Apply(t.Context(), in)
				assertStoppingRefusal(t, in, out, err, c.cause)
			})
		}
	}
}

// TestADeepButReadablePayloadIsNotRefusedAsAmbiguous: a repeat-free
// payload at LivePayloadKeyDepth is read as today; the refusal it gets
// (an order no run released) does not stop the run.
func TestADeepButReadablePayloadIsNotRefusedAsAmbiguous(t *testing.T) {
	h, s := configured(t)
	in := withExtension(refusedReports(t, s, "joint", sessionEnd(0))[0], deepExtension(event.LivePayloadKeyDepth))
	_, err := h.Apply(t.Context(), in)
	var failed *event.ProcessingFailedError
	if err == nil || errors.As(err, &failed) {
		t.Errorf("got %v, want the ordinary refusal of an unknown order", err)
	}
}

// ambiguousReport is a report stating only order id, with ext beside it.
func ambiguousReport(id, ext string) json.RawMessage {
	if ext == "" {
		return json.RawMessage(`{"client_order_id":"` + id + `"}`)
	}
	return json.RawMessage(`{"client_order_id":"` + id + `",` + ext + `}`)
}

// TestAnAmbiguousReportOnAnotherOrderNamesEveryReleasedOrder: a Boost fill
// or status report that states one released order's ID validly but is
// ambiguous elsewhere, at any depth, may be about any order released before
// it, so the retirement of another released order is refused; the clean
// report, and one at LivePayloadKeyDepth, name only their own order (ADR
// 0026, point 2, "Boost"; ADR 0027, "How it is read").
func TestAnAmbiguousReportOnAnotherOrderNamesEveryReleasedOrder(t *testing.T) {
	setup, _, _ := unsentBoost(t, true)
	named := saleOf(t, setup, "kill:19")
	var other event.OrderReleasedPayload
	for _, e := range ofType(setup.decisions, event.OrderReleasedEventType) {
		decode(t, e, &other)
		if other.ClientOrderID != named.ClientOrderID {
			break
		}
	}
	if other.ClientOrderID == "" || other.ClientOrderID == named.ClientOrderID {
		t.Fatalf("setup: want an order other than %q released", named.ClientOrderID)
	}
	cases := map[string]struct {
		ext   string
		names bool
	}{"clean": {"", false}, "at the deepest readable": {deepExtension(event.LivePayloadKeyDepth), false}}
	for name, c := range ambiguities("") {
		cases[name] = struct {
			ext   string
			names bool
		}{c.ext, true}
	}
	for name, c := range cases {
		for _, typ := range []string{event.FillEventType, event.OrderLifecycleEventType} {
			t.Run(typ+"/"+name, func(t *testing.T) {
				r, o, at := unsentBoost(t, true)
				err := applyAfter(t, r, typ, 99, "refused", at, ambiguousReport(other.ClientOrderID, c.ext))
				var failed *event.ProcessingFailedError
				if stops := errors.As(err, &failed) && failed.Refused; err == nil || stops != c.names {
					t.Fatalf("the report: %v, want refused, stopping %v", err, c.names)
				}
				err = applyAfter(t, r, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:late", at, lateRetirement(o, at))
				if refused := err != nil && strings.Contains(err.Error(), "a venue has named"); refused != c.names {
					t.Errorf("the retirement of %s after it: %v, want refused %v", o.ClientOrderID, err, c.names)
				}
			})
		}
	}
}

// prefixHandler is a fresh handler, deciding from decideFrom, that has
// applied inputs, the run's configuration first, and the decisions it made.
func prefixHandler(t *testing.T, inputs []event.Envelope, decideFrom time.Time) (*targetweight.Handler, []event.Envelope) {
	t.Helper()
	var cfg event.TargetWeightConfigurationPayload
	decode(t, inputs[0], &cfg)
	h, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: decideFrom})
	if err != nil {
		t.Fatal(err)
	}
	var decisions []event.Envelope
	for _, in := range inputs {
		decisions = append(decisions, mustApply(t, h, in)...)
	}
	return h, decisions
}

// repeatedCopies are the copies of fill whose payload repeats a key, each
// with its refusal's cause: below the top level; a real field at the top
// level, the same scalar stated twice, which read clean would be counted
// last-wins; and the same field stated again as null, which read clean
// would keep the first scalar (ADR 0027, "How it is read").
func repeatedCopies(t *testing.T, fill event.Envelope) map[string]struct {
	in    event.Envelope
	cause string
} {
	t.Helper()
	var p struct {
		Quantity int64 `json:"quantity"`
	}
	decode(t, fill, &p)
	trailingNull := fill
	trailingNull.Payload = append(append([]byte{}, fill.Payload[:len(fill.Payload)-1]...), []byte(`,"quantity":null}`)...)
	trailingNull.PayloadHash = event.HashPayload(trailingNull.Payload)
	topLevel := fill.Type + ` payload: key "quantity" is stated more than once, at quantity`
	return map[string]struct {
		in    event.Envelope
		cause string
	}{
		"nested repeat":        {withExtension(fill, `"x":{"a":1,"a":2}`), fill.Type + ` payload: key "a" is stated more than once, at x.a`},
		"top-level same value": {withExtension(fill, `"quantity":`+strconv.FormatInt(p.Quantity, 10)), topLevel},
		"top-level then null":  {trailingNull, topLevel},
	}
}

// assertAmbiguousCopyStops applies, to a handler holding inputs, each copy
// of fill that repeats a key (repeatedCopies), and checks the stopping
// refusal, that no order is released, and that the handler is left as it
// was before the copy, a momentum run's report on every order it released
// included.
func assertAmbiguousCopyStops(t *testing.T, inputs []event.Envelope, fill event.Envelope, decideFrom time.Time, momentum bool) {
	t.Helper()
	for name, c := range repeatedCopies(t, fill) {
		t.Run(name, func(t *testing.T) {
			assertCopyStops(t, inputs, c.in, c.cause, decideFrom, momentum)
		})
	}
}

// assertCopyStops is assertAmbiguousCopyStops for one copy, in, refused
// with cause.
func assertCopyStops(t *testing.T, inputs []event.Envelope, in event.Envelope, cause string, decideFrom time.Time, momentum bool) {
	t.Helper()
	before, decisions := prefixHandler(t, inputs, decideFrom)
	live, _ := prefixHandler(t, inputs, decideFrom)
	out, err := live.Apply(t.Context(), in)
	assertStoppingRefusal(t, in, out, err, cause)
	if got := ofType(out, event.OrderReleasedEventType); len(got) != 0 {
		t.Errorf("the refused fill released %d orders, want none", len(got))
	}
	if !targetweight.SameBooksBesideNames(live, before) {
		t.Error("the refused fill changed the books, want them as before it")
	}
	if !momentum {
		return
	}
	for _, o := range released(t, decisions) {
		was, _ := before.MomentumOrder(o.ClientOrderID)
		now, _ := live.MomentumOrder(o.ClientOrderID)
		if was.Filled != now.Filled || was.Terminal != now.Terminal || !reflect.DeepEqual(was.Fills, now.Fills) {
			t.Errorf("order %s after the refused fill: filled %d, ended %v; want filled %d, ended %v as before it",
				o.ClientOrderID, now.Filled, now.Terminal, was.Filled, was.Terminal)
		}
	}
}

// TestAnAmbiguousFillOnTheLastOpenSellReleasesNoBuys: a current-version
// fill that completes a Momentum rebalance's last open sell, which read
// clean releases the rebalance's buys, is refused whole and stops the run
// when a key is repeated at or below its top level: no buy is released and the
// books are as before it (ADR 0026, point 3; ADR 0027, "How it is read";
// fail closed, AGENTS.md).
func TestAnAmbiguousFillOnTheLastOpenSellReleasesNoBuys(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{})
	from := closeOf(momentumCalendar()[0])
	h, _ := prefixHandler(t, r.inputs[:1], from)
	for i, in := range r.inputs[1:] {
		out := mustApply(t, h, in)
		if in.Type != event.FillEventType {
			continue
		}
		var buys int
		for _, o := range released(t, out) {
			if o.Side == event.OrderSideBuy {
				buys++
			}
		}
		if buys == 0 {
			continue
		}
		if in.SchemaVersion != event.FillTargetWeightVersion {
			t.Fatalf("setup: the releasing fill is version %d, want the current %d", in.SchemaVersion, event.FillTargetWeightVersion)
		}
		assertAmbiguousCopyStops(t, r.inputs[:i+1], in, from, true)
		return
	}
	t.Fatal("setup: no fill released the rebalance's buys")
}

// TestAnAmbiguousBoostFillOnAnOpenOrderStops: a current-version fill on an
// order a Boost run released and still has open, read clean, is counted;
// with a key repeated at or below its top level it is refused whole, stops the
// run, and leaves the books as before it (ADR 0027, "How it is read"; fail
// closed, AGENTS.md).
func TestAnAmbiguousBoostFillOnAnOpenOrderStops(t *testing.T) {
	r := simulate(t, options{})
	for i, in := range r.inputs {
		if in.Type != event.FillEventType {
			continue
		}
		if in.SchemaVersion != event.FillTargetWeightVersion {
			t.Fatalf("setup: the fill is version %d, want the current %d", in.SchemaVersion, event.FillTargetWeightVersion)
		}
		assertAmbiguousCopyStops(t, r.inputs[:i], in, sessionEnd(0), false)
		return
	}
	t.Fatal("setup: the Boost run made no fill")
}

// TestAnAmbiguousCopyOfACountedFillOnlyStops: a copy, under a new ID, of a
// fill the run has already counted is refused whole when its payload
// repeats a key: one version 1 mark and a stopping error, and the books
// as before it, with no second count of the execution (ADR 0027, "How it
// is read"; fail closed, AGENTS.md).
func TestAnAmbiguousCopyOfACountedFillOnlyStops(t *testing.T) {
	r := simulate(t, options{})
	for i, in := range r.inputs {
		if in.Type != event.FillEventType {
			continue
		}
		again := in
		again.ID += ":again"
		assertAmbiguousCopyStops(t, r.inputs[:i+1], again, sessionEnd(0), false)
		return
	}
	t.Fatal("setup: the Boost run made no fill")
}
