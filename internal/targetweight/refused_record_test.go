package targetweight_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// refusedRecord is a venue record the engine refuses, about order o.
type refusedRecord struct {
	typ     string
	version uint32
	payload any
}

// refusedRecords are the venue records the engine refuses that name order o:
// a fill past its shares, and a fill and a status report at a schema version
// no build reads, the last in a shape of its own but for the order's ID.
func refusedRecords(o event.OrderReleasedPayload, at time.Time) map[string]refusedRecord {
	return map[string]refusedRecord{
		"a fill past the order's shares": {event.FillEventType, event.FillTargetWeightVersion, (&account{}).fill(o, "refused", o.Quantity+1, o.LimitPrice, at)},
		"a fill at an unknown version":   {event.FillEventType, 99, (&account{}).fill(o, "refused", 1, o.LimitPrice, at)},
		"a status report at an unknown version": {event.OrderLifecycleEventType, 99,
			map[string]any{"client_order_id": o.ClientOrderID, "quantity": map[string]any{"shares": "5"}}},
	}
}

// lateRetirement is the adapter's retirement of order o at at.
func lateRetirement(o event.OrderReleasedPayload, at time.Time) event.OrderRetiredPayload {
	return event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
		Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over",
		RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
}

// unsentBoost is a Boost run that released an order its adapter never sent,
// the order, and an instant after the run's last input: the decided session
// 16's order, which awaits the venue's word, or the sale back to 98%, which
// no decided session released.
func unsentBoost(t *testing.T, sale bool) (run, event.OrderReleasedPayload, time.Time) {
	t.Helper()
	if sale {
		r := simulate(t, options{brokers: true, kill: map[int]bool{19: true}, unsentIDs: []string{orderplan.SaleClientOrderID("kill:19", "SPY")}})
		return r, saleOf(t, r, "kill:19"), sessionEnd(len(syntheticCloses()) - 1).Add(time.Hour)
	}
	closes := flippingCloses()[:20]
	r := simulate(t, options{closes: closes, hold: heldFrom(2), unsent: []int{16}})
	o := releasedBy(t, r.decisions, 16)
	if len(o) != 1 {
		t.Fatalf("setup: session 16 releases %+v, want one order", o)
	}
	return r, o[0], sessionEnd(len(closes) - 1).Add(time.Hour)
}

// TestARefusedVenueRecordRefusesTheRetirementOfItsOrder: Boost refuses a
// venue record it cannot read or that does not fit the order, and goes on.
// The record still says the order may have reached IBKR, so the order's
// retirement as never sent is refused, for the sale back to 98% and for a
// decided session's order alike: a retirement never ends an order that may
// be working, nor lets it be planned a second time (ADR 0026, point 2,
// "Boost", amended 2026-10-22; fail closed, AGENTS.md). With no such record
// the same retirement is read, as it is after a record naming another order
// this run released.
func TestARefusedVenueRecordRefusesTheRetirementOfItsOrder(t *testing.T) {
	for kind, sale := range map[string]bool{"a decided session's order": false, "the sale back to 98%": true} {
		retire := func(t *testing.T, r run, o event.OrderReleasedPayload, at time.Time) error {
			return applyAfter(t, r, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:late", at, lateRetirement(o, at))
		}
		t.Run(kind+", no refused record", func(t *testing.T) {
			r, o, at := unsentBoost(t, sale)
			if err := retire(t, r, o, at); err != nil {
				t.Fatalf("the retirement of an order no venue record names: %v, want it read", err)
			}
		})
		_, named, at := unsentBoost(t, sale)
		for name, record := range refusedRecords(named, at) {
			t.Run(kind+", "+name, func(t *testing.T) {
				r, o, at := unsentBoost(t, sale)
				if err := applyAfter(t, r, record.typ, record.version, "refused", at, record.payload); err == nil {
					t.Fatal("setup: the record was read, want it refused")
				}
				if err := retire(t, r, o, at); err == nil || !strings.Contains(err.Error(), "a venue has named") {
					t.Errorf("the retirement after the refused record: %v, want it refused as an order a venue named", err)
				}
			})
		}
		setup, _, _ := unsentBoost(t, sale)
		var other event.OrderReleasedPayload
		for _, e := range ofType(setup.decisions, event.OrderReleasedEventType) {
			decode(t, e, &other)
			if other.ClientOrderID != named.ClientOrderID {
				break
			}
		}
		if other.ClientOrderID == "" || other.ClientOrderID == named.ClientOrderID {
			t.Fatalf("setup: the run released %q, want an order other than %q too", other.ClientOrderID, named.ClientOrderID)
		}
		for name, record := range refusedRecords(other, at) {
			t.Run(kind+", another order: "+name, func(t *testing.T) {
				r, o, at := unsentBoost(t, sale)
				if err := applyAfter(t, r, record.typ, record.version, "refused", at, record.payload); err == nil {
					t.Fatal("setup: the record was read, want it refused")
				}
				if err := retire(t, r, o, at); err != nil {
					t.Errorf("the retirement after a refused record naming another order: %v, want it read", err)
				}
			})
		}
	}
}

// TestARefusedVenueRecordNamingNoOrderRefusesEveryRetirement: a venue record
// that names no order, or whose order cannot be read or is none this run
// released (its ID may be damaged), may be about any order released before
// it, so the retirement of each is refused (event.VenueReportNames;
// ADR 0026, point 2, "Boost", clarified 2026-12-16).
func TestARefusedVenueRecordNamingNoOrderRefusesEveryRetirement(t *testing.T) {
	for name, payload := range map[string]any{
		"no order named":        map[string]any{"status": "working"},
		"an empty order ID":     map[string]any{"client_order_id": " "},
		"an unreadable ID":      map[string]any{"client_order_id": 7},
		"not an object":         []int{1},
		"an order ID cut short": map[string]any{"client_order_id": "tw-"},
		"an order not released": map[string]any{"client_order_id": "tw-another"},
		"a list of its orders":  map[string]any{"orders": []map[string]any{{"client_order_id": "tw-another"}}},
	} {
		for _, typ := range []string{event.FillEventType, event.OrderLifecycleEventType} {
			t.Run(typ+", "+name, func(t *testing.T) {
				r, o, at := unsentBoost(t, true)
				if err := applyAfter(t, r, typ, 99, "refused", at, payload); err == nil {
					t.Fatal("setup: the record was read, want it refused")
				}
				if err := applyAfter(t, r, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:late", at, lateRetirement(o, at)); err == nil || !strings.Contains(err.Error(), "a venue has named") {
					t.Errorf("the retirement after it: %v, want it refused", err)
				}
			})
		}
	}
}

// TestARecoveredRunRefusesTheRetirementARefusedRecordForbids: a refused
// record on the watched order stands between two sessions, so the next
// decision records the order as named, and a run restarted from that
// decision refuses the retirement as the full run does (ADR 0026, point 5:
// recovered, never recomputed).
func TestARecoveredRunRefusesTheRetirementARefusedRecordForbids(t *testing.T) {
	closes := flippingCloses()[:18]
	opts := options{closes: closes, hold: heldFrom(2), unsent: []int{17}}
	full := simulate(t, opts)
	o := releasedBy(t, full.decisions, 17)[0]
	at := sessionEnd(17).Add(time.Minute)
	if err := applyAfter(t, full, event.FillEventType, 99, "refused", at, map[string]any{"client_order_id": o.ClientOrderID}); err == nil {
		t.Fatal("setup: the record was read, want it refused")
	}
	// A session that closes with no bar is withheld, and its decision
	// records the orders as they stand.
	end := sessionEnd(18)
	s := &stream{hash: full.hash, sequence: uint64(len(full.inputs) + 1)}
	out, err := full.recorder.Apply(t.Context(), s.envelope(t, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "session:18", end, event.SessionClosedPayload{PeriodEnd: end, InstrumentIDs: []string{"QQQ"}}))
	if err != nil {
		t.Fatalf("setup: close session 18: %v", err)
	}
	decisions := ofType(out, event.TargetsDecidedEventType)
	if len(decisions) != 1 {
		t.Fatalf("setup: session 18 decides %d times, want once", len(decisions))
	}
	var p event.TargetsDecidedPayload
	if err := json.Unmarshal(decisions[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Boost.NamedOrders, o.ClientOrderID) {
		t.Fatalf("the decision names %v, want %s", p.Boost.NamedOrders, o.ClientOrderID)
	}
	recovered := simulate(t, options{recovery: &decisions[0], snapshots: full.inputs, closes: closes})
	for name, r := range map[string]run{"the full run": full, "the recovered run": recovered} {
		if err := applyAfter(t, r, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:late", end.Add(time.Hour), lateRetirement(o, end.Add(time.Hour))); err == nil || !strings.Contains(err.Error(), "a venue has named") {
			t.Errorf("%s: the retirement: %v, want it refused", name, err)
		}
	}
}

// TestAMomentumRefusedVenueRecordRefusesTheRetirementOfItsOrder: the IRA's
// run reads a refused venue record as Boost does: the order it names may
// have reached IBKR, so its retirement is refused and the rebalance stays in
// progress; one naming another order, and an order nothing names, retire as
// before; and one naming no order, or none the run released, refuses every
// retirement (ADR 0026, point 2, "Boost", amended 2026-10-22, read alike
// here; fail closed, AGENTS.md).
func TestAMomentumRefusedVenueRecordRefusesTheRetirementOfItsOrder(t *testing.T) {
	orders := januaryReleases(t)
	if len(orders) < 2 {
		t.Fatalf("setup: January released %d orders, want two or more", len(orders))
	}
	at := closeOf("2025-02-28")
	held := []string{"decided:", "withheld:rebalance-in-progress"}
	check := func(name string, record refusedRecord, refused []event.OrderReleasedPayload, want []string) {
		t.Run(name, func(t *testing.T) {
			refusals := map[string]string{"refused": ""}
			for _, o := range refused {
				refusals["retired:"+o.ClientOrderID] = "was sent"
			}
			r := simulateMomentum(t, momentumOptions{silentVenue: true, refusals: refusals, beforeClose: func(s *stream, session string) []event.Envelope {
				if session != "2025-02-28" {
					return nil
				}
				out := []event.Envelope{s.envelope(t, record.typ, record.version, "refused", at, record.payload)}
				for _, o := range orders {
					out = append(out, retiredAt(t, s, "retired:"+o.ClientOrderID, session, o))
				}
				return out
			}})
			if got := withheldReasons(t, r); !equalStrings(got, want) {
				t.Errorf("decisions %v, want %v", got, want)
			}
		})
	}
	other := orders[0]
	other.ClientOrderID = "tw-another"
	for name, record := range refusedRecords(orders[0], at) {
		check(name, record, orders[:1], held)
	}
	for name, record := range refusedRecords(other, at) {
		check("an order not released: "+name, record, orders, held)
	}
	check("no order named", refusedRecord{event.FillEventType, 99, map[string]any{}}, orders, held)
	// A report on one order that is ambiguous elsewhere, at any depth, may
	// be about any order released before it (ADR 0027, "How it is read").
	for name, ext := range map[string]string{"a nested repeat": `"x":{"a":1,"a":2}`, "a key outside ASCII": `"x":{"ſide":1}`, "too deep": deepExtension(event.LivePayloadKeyDepth + 1)} {
		for _, typ := range []string{event.FillEventType, event.OrderLifecycleEventType} {
			check("an ambiguous "+typ+" on one order: "+name, refusedRecord{typ, 99, ambiguousReport(orders[0].ClientOrderID, ext)}, orders, held)
		}
	}
}

// TestADryRunsRefusedVenueRecordNamesNoOrder: a dry-run's orders reach no
// venue, so a venue record it refuses names none, and its next decision
// lists no named order, which one of a dry-run may never do (BoostFigures'
// NoVenue; ADR 0026, point 3, "Mode", amended 2026-10-22). It holds for an
// order the run released and for one watched in the decision it was restarted
// from: the run itself watches none, but a recovered dry-run decision that
// states one is read, and only a watched, undecided or working order could
// be listed.
func TestADryRunsRefusedVenueRecordNamesNoOrder(t *testing.T) {
	closes, at := syntheticCloses()[:18], sessionEnd(17).Add(-4*time.Hour)
	full := simulate(t, options{mutate: boostDryRun, startHeld: 58, closes: closes})
	entry := releasedBy(t, full.decisions, 16)
	if len(entry) != 1 {
		t.Fatalf("setup: session 16 releases %+v, want Boost's entry", entry)
	}
	o := entry[0]
	decision := ofType(full.decisions, event.TargetsDecidedEventType)[16]
	var d event.TargetsDecidedPayload
	decode(t, decision, &d)
	d.Boost.Watched = event.BoostWatchedOrder{ClientOrderID: o.ClientOrderID, Side: o.Side, Released: o.Quantity, LimitPrice: o.LimitPrice}
	recovery := reencode(t, decision, d)

	for from, c := range map[string]struct {
		opts    options
		watched string // the order the decision after the record watches
	}{
		"an order the run released":            {options{mutate: boostDryRun, startHeld: 58, closes: closes}, ""},
		"an order its recovered decision held": {options{mutate: boostDryRun, startHeld: 58, closes: closes, recovery: &recovery, snapshots: full.inputs}, o.ClientOrderID},
	} {
		for name, record := range refusedRecords(o, at) {
			t.Run(from+", "+name, func(t *testing.T) {
				opts := c.opts
				var refusal error
				opts.intrude = map[int]func(func(string, uint32, string, time.Time, any) error){17: func(apply func(string, uint32, string, time.Time, any) error) {
					refusal = apply(record.typ, record.version, "refused", at, record.payload)
				}}
				all := targets(t, simulate(t, opts).decisions)
				if refusal == nil {
					t.Fatal("setup: the record was read, want it refused")
				}
				next := all[len(all)-1]
				if !next.SessionPeriodEnd.Equal(sessionEnd(17)) || next.Boost.Watched.ClientOrderID != c.watched {
					t.Fatalf("setup: the last decision is of %v and watches %q, want session 17's watching %q", next.SessionPeriodEnd, next.Boost.Watched.ClientOrderID, c.watched)
				}
				if len(next.Boost.NamedOrders) != 0 {
					t.Errorf("the decision after the refused record names %v, want none", next.Boost.NamedOrders)
				}
			})
		}
	}
}
