package targetweight_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// reportTwins are three copies of the venue report in: the clean report;
// the repeated one, which states its real top-level field client_order_id a
// second time with the same value (a compatible non-null scalar, read clean
// last-wins); and the reference, the clean report naming an order no run
// released, whose ordinary refusal names every released order as the
// repeated one's does (ADR 0027, "How it is read"; ADR 0026, point 2,
// "Boost", amended 2026-10-22).
func reportTwins(t *testing.T, in event.Envelope) (clean, repeated, reference event.Envelope, cause string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(in.Payload, &fields); err != nil {
		t.Fatal(err)
	}
	id := fields["client_order_id"]
	if len(id) == 0 {
		t.Fatalf("setup: %s states no client_order_id", in.Type)
	}
	repeated = withExtension(in, `"client_order_id":`+string(id))
	fields["client_order_id"] = json.RawMessage(`"tw-unknown"`)
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	reference = in
	reference.Payload, reference.PayloadHash = raw, event.HashPayload(raw)
	return in, repeated, reference, in.Type + ` payload: key "client_order_id" is stated more than once, at client_order_id`
}

// assertTwinEqual applies the repeated and the reference twins of in each
// to a fresh handler holding inputs, and checks the repeated one's single
// stopping mark, that it emits nothing else (no release, no buy plan), and
// that it leaves the same state as the reference's ordinary refusal: the
// twin-equal state oracle of the repeated-key refusal (ADR 0027, "How it is
// read"). It returns the repeated twin's handler and one fed nothing after
// inputs.
func assertTwinEqual(t *testing.T, inputs []event.Envelope, in event.Envelope, decideFrom time.Time) (repeated, before *targetweight.Handler) {
	t.Helper()
	_, rep, ref, cause := reportTwins(t, in)
	before, _ = prefixHandler(t, inputs, decideFrom)
	repeated, _ = prefixHandler(t, inputs, decideFrom)
	reference, _ := prefixHandler(t, inputs, decideFrom)
	out, err := repeated.Apply(t.Context(), rep)
	assertStoppingRefusal(t, rep, out, err, cause)
	if _, err := reference.Apply(t.Context(), ref); err == nil {
		t.Fatal("setup: the reference report was read, want it refused as naming no released order")
	}
	if !targetweight.SameState(repeated, reference) {
		t.Error("the repeated report left state other than its unknown-ID refusal twin's")
	}
	return repeated, before
}

// asPaper is a Boost run's inputs as a paper run's: its configuration in
// paper mode for a paper account, and every later input stating that
// account and naming each order by the ID the paper run releases it under
// in its place, so a twin that counts a fill, names an order or retires one
// does so as a paper run (ADR 0026, point 3, "Mode"). It returns the
// inputs, the decisions a paper handler fed them makes, and their
// configuration's hash.
func asPaper(t *testing.T, inputs []event.Envelope, decideFrom time.Time) (paperInputs, decisions []event.Envelope, hash string) {
	t.Helper()
	var cfg event.TargetWeightConfigurationPayload
	decode(t, inputs[0], &cfg)
	account := cfg.AccountID
	cfg.Mode, cfg.AccountID = event.TradingModePaper, "DUfixture"
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hash = event.TargetWeightConfigurationHash(cfg)
	live, err := targetweight.New(strategyVersion, mustConfig(t, inputs[0]), targetweight.Options{DecideFrom: decideFrom})
	if err != nil {
		t.Fatal(err)
	}
	paper, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: decideFrom})
	if err != nil {
		t.Fatal(err)
	}
	pairs := []string{`"account_id":"` + account + `"`, `"account_id":"DUfixture"`}
	for i, in := range inputs {
		if i == 0 {
			in.Payload = raw
		} else {
			replace := strings.NewReplacer(pairs...)
			in.Payload, in.ID = []byte(replace.Replace(string(in.Payload))), replace.Replace(in.ID)
		}
		in.PayloadHash, in.ConfigurationHash = event.HashPayload(in.Payload), hash
		paperInputs = append(paperInputs, in)
		was, now := released(t, mustApply(t, live, inputs[i])), mustApply(t, paper, in)
		decisions = append(decisions, now...)
		if len(released(t, now)) != len(was) {
			t.Fatalf("setup: input %s released %d orders live and %d on paper", in.ID, len(was), len(released(t, now)))
		}
		for k, o := range released(t, now) {
			if was[k].ClientOrderID != o.ClientOrderID {
				pairs = append(pairs, was[k].ClientOrderID, o.ClientOrderID)
			}
		}
	}
	return paperInputs, decisions, hash
}

// mustConfig is the configuration in.
func mustConfig(t *testing.T, in event.Envelope) event.TargetWeightConfigurationPayload {
	t.Helper()
	var cfg event.TargetWeightConfigurationPayload
	decode(t, in, &cfg)
	return cfg
}

// paperReleasedBy is releasedBy for a paper run (asPaper), whose decisions
// name its paper account.
func paperReleasedBy(t *testing.T, es []event.Envelope, n int) []event.OrderReleasedPayload {
	t.Helper()
	var out []event.OrderReleasedPayload
	for _, o := range released(t, es) {
		if o.Tag == strings.Replace(decisionTag(n), ":joint:", ":DUfixture:", 1) {
			out = append(out, o)
		}
	}
	return out
}

// paperRun is the Boost run simulate gives for opts as a paper run's
// (asPaper).
func paperRun(t *testing.T, opts options) run {
	t.Helper()
	r := simulate(t, opts)
	r.inputs, r.decisions, r.hash = asPaper(t, r.inputs, sessionEnd(0))
	for _, o := range released(t, r.decisions) {
		if o.Mode != event.TradingModePaper || !o.Send {
			t.Fatalf("setup: %s released in mode %q, send %v; want a paper order sent", o.ClientOrderID, o.Mode, o.Send)
		}
	}
	return r
}

// finalSell is a Momentum run's report, of typ, that ends the rebalance's
// last working sell and so plans its buys, with the inputs before it and the
// instant the run decides from. The venue is silent but for the reports
// built here: each earlier sell is filled in full, and the last sell's only
// venue report is the one returned (a full fill, or a cancellation with
// nothing filled), so no venue has named it before that report.
func finalSell(t *testing.T, typ string) (before []event.Envelope, in event.Envelope, from time.Time) {
	t.Helper()
	r := simulateMomentum(t, momentumOptions{silentVenue: true, held: map[string]int64{"FFF": 100}, stopAfter: "2025-01-31"})
	from = closeOf(momentumCalendar()[0])
	var sells []event.OrderReleasedPayload
	for _, o := range released(t, r.decisions) {
		if o.Side != event.OrderSideSell {
			t.Fatalf("setup: January released %s %s before its sells ended", o.Side, o.InstrumentID)
		}
		sells = append(sells, o)
	}
	if len(sells) == 0 {
		t.Fatal("setup: January released no sell")
	}
	s := &stream{hash: r.hash, sequence: uint64(len(r.inputs))}
	at := r.inputs[len(r.inputs)-1].EventTime
	report := func(o event.OrderReleasedPayload, typ string) event.Envelope {
		at = at.Add(time.Minute)
		if typ == event.FillEventType {
			return s.envelope(t, typ, event.FillTargetWeightVersion, "fill:"+o.ClientOrderID, at, event.TargetWeightFillPayload{
				QuantityScale: o.QuantityScale, AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "fill:" + o.ClientOrderID,
				InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, Price: o.LimitPrice, Commission: 0.5, FilledAt: at})
		}
		p := event.LimitOrderLifecyclePayload{
			QuantityScale: o.QuantityScale, AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-" + o.ClientOrderID,
			InstrumentID: o.InstrumentID, Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at}
		return s.envelope(t, typ, p.SchemaVersion(), "cancel:"+o.ClientOrderID, at, p)
	}
	before = r.inputs
	for _, o := range sells[:len(sells)-1] {
		before = append(before, report(o, event.FillEventType))
	}
	return before, report(sells[len(sells)-1], typ), from
}

// TestARepeatedReportOnTheLastWorkingSellIsTwinEqual: with one working sell
// left, the clean fill or lifecycle report that ends it makes it terminal
// and plans the rebalance's buys in the same exchange; the same report with
// a real top-level field repeated is refused whole with one stopping mark,
// no buy plan and no release, and leaves the state of its clean unknown-ID
// refusal twin: terminal flags, quantities, fees, reservations and budget as
// before it, and every released order named by a venue, the report's own
// included, so none is retired as never sent (ADR 0026, point 2, "Boost",
// amended 2026-10-22, read alike for Momentum, and point 3; ADR 0027, "How
// it is read"; fail closed, AGENTS.md).
func TestARepeatedReportOnTheLastWorkingSellIsTwinEqual(t *testing.T) {
	for _, typ := range []string{event.FillEventType, event.OrderLifecycleEventType} {
		t.Run(typ, func(t *testing.T) {
			inputs, in, from := finalSell(t, typ)
			var p struct {
				ClientOrderID string `json:"client_order_id"`
			}
			decode(t, in, &p)
			clean, decisions := prefixHandler(t, inputs, from)
			if o, _ := clean.MomentumOrder(p.ClientOrderID); o == nil || o.Terminal || o.Released.Side != event.OrderSideSell {
				t.Fatalf("setup: %s is %+v before the clean report, want a working sell", p.ClientOrderID, o)
			} else if o.Venue {
				t.Fatalf("setup: %s is named by a venue before the report, want the report its only venue report", p.ClientOrderID)
			}
			var buys int
			for _, o := range released(t, mustApply(t, clean, in)) {
				if o.Side == event.OrderSideBuy {
					buys++
				}
			}
			if o, _ := clean.MomentumOrder(p.ClientOrderID); !o.Terminal || buys == 0 {
				t.Fatalf("clean control: sell ended %v with %d buys released, want it terminal and buys planned", o.Terminal, buys)
			}

			repeated, before := assertTwinEqual(t, inputs, in, from)
			for _, o := range released(t, decisions) {
				was, _ := before.MomentumOrder(o.ClientOrderID)
				now, _ := repeated.MomentumOrder(o.ClientOrderID)
				if now.Terminal != was.Terminal || now.Filled != was.Filled || !reflect.DeepEqual(now.Fills, was.Fills) {
					t.Errorf("order %s: ended %v, filled %d, fills %+v; want %v, %d, %+v as before the report",
						o.ClientOrderID, now.Terminal, now.Filled, now.Fills, was.Terminal, was.Filled, was.Fills)
				}
				if !now.Venue {
					t.Errorf("order %s is not named by a venue after the repeated report, want every released order named", o.ClientOrderID)
				}
			}
			if got, want := repeated.MomentumBudget(), before.MomentumBudget(); want == nil || !reflect.DeepEqual(got, want) {
				t.Errorf("budget %+v after the repeated report, want %+v as before it", got, want)
			}
		})
	}
}

// TestARepeatedBoostReportOnAnOpenOrderIsTwinEqual: a Boost paper run's
// clean fill or lifecycle report on an order it released and no venue has
// named yet, its adapter silent on it until then, is counted; with a real
// top-level field repeated it is refused whole with one stopping mark and
// leaves the state of its clean unknown-ID refusal twin, every released order
// named, so none is retired as never sent (ADR 0026, point 2, "Boost",
// amended 2026-10-22; ADR 0027, "How it is read"; fail closed, AGENTS.md).
func TestARepeatedBoostReportOnAnOpenOrderIsTwinEqual(t *testing.T) {
	closes := flippingCloses()[:20]
	r := paperRun(t, options{closes: closes, hold: heldFrom(2), unsent: []int{16}})
	got := paperReleasedBy(t, r.decisions, 16)
	if len(got) != 1 {
		t.Fatalf("setup: session 16 releases %+v, want one order", got)
	}
	o, at := got[0], sessionEnd(len(closes)-1).Add(time.Hour)
	s := &stream{hash: r.hash, sequence: uint64(len(r.inputs))}
	for typ, in := range map[string]event.Envelope{
		event.FillEventType: s.envelope(t, event.FillEventType, event.FillTargetWeightVersion, "fill:late", at, (&account{}).fill(o, "fill:late", o.Quantity, o.LimitPrice, at)),
		event.OrderLifecycleEventType: s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack:late", at, event.LimitOrderLifecyclePayload{
			AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-" + o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
			Status: event.OrderLifecycleStatusSubmitted, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at}),
	} {
		t.Run(typ, func(t *testing.T) {
			clean, _ := prefixHandler(t, r.inputs, sessionEnd(0))
			was, _ := prefixHandler(t, r.inputs, sessionEnd(0))
			if clean.BoostNamed(o.ClientOrderID) {
				t.Fatalf("setup: %s is named before the report, want it named by no venue yet", o.ClientOrderID)
			}
			mustApply(t, clean, in)
			if targetweight.SameBooksBesideNames(clean, was) {
				t.Fatal("clean control: the report left the books as before it, want it counted")
			}
			repeated, _ := assertTwinEqual(t, r.inputs, in, sessionEnd(0))
			for _, d := range released(t, r.decisions) {
				if !repeated.BoostNamed(d.ClientOrderID) {
					t.Errorf("order %s is not named after the repeated report, want every released order named", d.ClientOrderID)
				}
			}
		})
	}
}

// retirementOf is the adapter's retirement of order o at at, an input
// after inputs.
func retirementOf(t *testing.T, hash string, inputs []event.Envelope, o event.OrderReleasedPayload, at time.Time) event.Envelope {
	t.Helper()
	s := &stream{hash: hash, sequence: uint64(len(inputs))}
	return s.envelope(t, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:late", at, lateRetirement(o, at))
}

// TestARepeatedMomentumRetirementRetiresNothing: the clean retirement of a
// sell no venue received makes it terminal and retired and marks the
// rebalance's sell retired; the same retirement with a real top-level field
// repeated is refused whole with one stopping mark, retires nothing and
// leaves the state of its clean unknown-ID refusal twin (ADR 0026, point 5, amended 2026-10-22; ADR 0027, "How it is
// read"; fail closed, AGENTS.md).
func TestARepeatedMomentumRetirementRetiresNothing(t *testing.T) {
	r := simulateMomentum(t, momentumOptions{silentVenue: true, held: map[string]int64{"FFF": 100}, stopAfter: "2025-01-31"})
	from := closeOf(momentumCalendar()[0])
	var sell event.OrderReleasedPayload
	for _, o := range released(t, r.decisions) {
		if o.Side == event.OrderSideSell {
			sell = o
			break
		}
	}
	if sell.ClientOrderID == "" {
		t.Fatal("setup: January released no sell")
	}
	in := retirementOf(t, r.hash, r.inputs, sell, r.inputs[len(r.inputs)-1].EventTime.Add(time.Hour))
	clean, _ := prefixHandler(t, r.inputs, from)
	mustApply(t, clean, in)
	if o, _ := clean.MomentumOrder(sell.ClientOrderID); !o.Terminal || !o.Retired || !clean.MomentumSellRetired() {
		t.Fatalf("clean control: sell ended %v, retired %v, rebalance's sell retired %v; want all three", o.Terminal, o.Retired, clean.MomentumSellRetired())
	}
	repeated, _ := assertTwinEqual(t, r.inputs, in, from)
	if o, _ := repeated.MomentumOrder(sell.ClientOrderID); o.Terminal || o.Retired || repeated.MomentumSellRetired() {
		t.Errorf("after the repeated retirement: sell ended %v, retired %v, rebalance's sell retired %v; want none", o.Terminal, o.Retired, repeated.MomentumSellRetired())
	}
}

// TestARepeatedBoostRetirementRetiresNothing: a Boost paper run's clean
// retirement of an order its adapter never sent records it retired, takes
// a held order out of the undecided verdicts or records a sale back to 98%
// with its tag and attempt, and ends a watched order as canceled at the
// retirement; the same retirement with a real top-level field repeated is
// refused whole with one stopping mark, does none of these, and leaves the
// state of its clean unknown-ID refusal twin (ADR 0026, point 2, "Boost", amended 2026-10-22; ADR 0027, "How it is
// read"; fail closed, AGENTS.md).
func TestARepeatedBoostRetirementRetiresNothing(t *testing.T) {
	closes := flippingCloses()[:20]
	for name, c := range map[string]struct {
		opts    options
		session int // the decided session whose order is retired; 0 for the sale
		end     int
	}{
		"a decided session's order": {options{closes: closes, hold: heldFrom(2), unsent: []int{16}}, 16, len(closes) - 1},
		"the watched order":         {options{closes: closes, hold: heldFrom(2), unsent: []int{18}}, 18, len(closes) - 1},
		"the sale back to 98%": {options{brokers: true, kill: map[int]bool{19: true},
			unsentIDs: []string{orderplan.SaleClientOrderID("kill:19", "SPY")}}, 0, len(syntheticCloses()) - 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := paperRun(t, c.opts)
			var o event.OrderReleasedPayload
			if c.session == 0 {
				o = saleOf(t, r, "kill:19")
			} else if got := paperReleasedBy(t, r.decisions, c.session); len(got) == 1 {
				o = got[0]
			} else {
				t.Fatalf("setup: session %d releases %+v, want one order", c.session, got)
			}
			at := sessionEnd(c.end).Add(time.Hour)
			in := retirementOf(t, r.hash, r.inputs, o, at)
			clean, _ := prefixHandler(t, r.inputs, sessionEnd(0))
			held := clean.BoostUndecided(o.ClientOrderID)
			watchedID, _, _, watched := clean.BoostWatch()
			watched = watched && watchedID == o.ClientOrderID
			if held != (c.session != 0) {
				t.Fatalf("setup: the order awaits the venue's word %v, want %v", held, c.session != 0)
			}
			if c.session == 18 && !watched {
				t.Fatal("setup: the order retired is not the watched one")
			}
			mustApply(t, clean, in)
			got, ok := clean.BoostRetired(o.ClientOrderID)
			if !ok || got.RetiredAt != at.UTC() {
				t.Fatalf("clean control: retired %+v %v, want the order recorded retired at %v", got, ok, at)
			}
			if held && clean.BoostUndecided(o.ClientOrderID) {
				t.Error("clean control: the held order still awaits the venue's word, want it out of the undecided verdicts")
			}
			if !held && (got.SaleTag == "" || got.SaleAttempt == 0) {
				t.Errorf("clean control: the retired sale is recorded with tag %q, attempt %d; want both", got.SaleTag, got.SaleAttempt)
			}
			if _, status, ended, _ := clean.BoostWatch(); watched && (status != event.OrderLifecycleStatusCanceled || !ended.Equal(at)) {
				t.Errorf("clean control: the watch ended %q at %v, want canceled at %v", status, ended, at)
			}

			repeated, _ := assertTwinEqual(t, r.inputs, in, sessionEnd(0))
			if _, ok := repeated.BoostRetired(o.ClientOrderID); ok {
				t.Error("the repeated retirement recorded the order retired, want it not retired")
			}
			if held && !repeated.BoostUndecided(o.ClientOrderID) {
				t.Error("the repeated retirement took the order out of the undecided verdicts")
			}
			if _, status, _, _ := repeated.BoostWatch(); watched && status != "" {
				t.Errorf("the repeated retirement ended the watch as %q, want it still watching", status)
			}
		})
	}
}
