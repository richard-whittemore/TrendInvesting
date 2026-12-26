package targetweight_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
)

// applyOut applies one input after the run, as applyAfter does, and returns
// what the recorder committed for it besides the error.
func applyOut(t *testing.T, r run, typ string, version uint32, id string, at time.Time, payload any) ([]event.Envelope, error) {
	t.Helper()
	s := &stream{hash: r.hash, sequence: uint64(len(r.inputs))}
	return r.recorder.Apply(context.Background(), s.envelope(t, typ, version, id, at, payload))
}

// retiredRun is a Boost run whose session-n order the adapter (by "") or
// the owner (by a name) retires as never sent at session 19, with the
// order, the time after the run and the last close.
func retiredRun(t *testing.T, n int, by string) (run, event.OrderReleasedPayload, time.Time, float64) {
	t.Helper()
	closes := flippingCloses()[:22]
	r := simulate(t, options{closes: closes, hold: heldFrom(2), retire: map[int][]int{19: {n}}, retireBy: by})
	o := releasedBy(t, r.decisions, n)
	if len(o) != 1 {
		t.Fatalf("setup: session %d releases %+v", n, o)
	}
	return r, o[0], sessionEnd(len(closes) - 1).Add(time.Hour), closes[len(closes)-1]
}

// listing is a broker snapshot row of order o exactly: its client order ID
// and instrument, with the status given.
func listing(o event.OrderReleasedPayload, status string) event.BrokerOrder {
	return event.BrokerOrder{BrokerOrderID: "ib-" + o.ClientOrderID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
		Side: o.Side, Status: status, RemainingQuantity: o.Quantity}
}

// assertRetiredListingStops checks the stop of a refused listing: the
// committed group holds exactly one strategy.input.refused, the reason names
// the order and the retirement, and Apply reports a refused input.
func assertRetiredListingStops(t *testing.T, out []event.Envelope, err error, id string) {
	t.Helper()
	var failed *event.ProcessingFailedError
	if !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("the listing of retired order %s: err %v, want a refused input that stops the run", id, err)
	}
	if !strings.Contains(err.Error(), "lists order "+id+", which was retired as never sent") {
		t.Errorf("the refusal %v, want it to name order %s as retired as never sent", err, id)
	}
	if len(out) != 1 || out[0].Type != event.InputRefusedEventType || out[0].SchemaVersion != 1 {
		t.Errorf("the refused snapshot committed %+v, want exactly one strategy.input.refused version 1", out)
	}
}

// TestABoostSnapshotListingARetiredOrderIsRefused: a retired order never
// left the adapter, so IBKR cannot list it; a broker snapshot of the run's
// account whose row has the order's client order ID and instrument proves
// the retirement wrong, as a quiet order may be working at IBKR, and is
// refused whole before the risk gate or any book reads it, stopping the run
// for a person (ADR 0026, note of 2026-12-26; docs/manual/boost.md, "IBKR
// lists a retired order"). The row's status, side and quantity are not read.
func TestABoostSnapshotListingARetiredOrderIsRefused(t *testing.T) {
	for name, c := range map[string]struct {
		session int
		by      string
		row     func(event.OrderReleasedPayload) []event.BrokerOrder
	}{
		"adapter": {17, "", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			return []event.BrokerOrder{listing(o, event.BrokerOrderWorking)}
		}},
		"owner": {17, "richard", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			return []event.BrokerOrder{listing(o, event.BrokerOrderWorking)}
		}},
		"pending": {17, "", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			return []event.BrokerOrder{listing(o, event.BrokerOrderPending)}
		}},
		"cancel_pending": {17, "", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			return []event.BrokerOrder{listing(o, event.BrokerOrderCancelPending)}
		}},
		"watched": {18, "", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			return []event.BrokerOrder{listing(o, event.BrokerOrderWorking)}
		}},
		"older_undecided": {16, "", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			return []event.BrokerOrder{listing(o, event.BrokerOrderWorking)}
		}},
		"other_quantity": {17, "", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			l := listing(o, event.BrokerOrderWorking)
			l.RemainingQuantity = 1
			return []event.BrokerOrder{l}
		}},
		"other_side": {17, "", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			l := listing(o, event.BrokerOrderWorking)
			l.Side = event.OrderSideSell
			if o.Side == event.OrderSideSell {
				l.Side = event.OrderSideBuy
			}
			return []event.BrokerOrder{l}
		}},
		"two_rows": {17, "", func(o event.OrderReleasedPayload) []event.BrokerOrder {
			a, b := listing(o, event.BrokerOrderWorking), listing(o, event.BrokerOrderPending)
			a.BrokerOrderID, b.BrokerOrderID = "ib-1", "ib-2"
			return []event.BrokerOrder{a, b}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, o, at, price := retiredRun(t, c.session, c.by)
			broker := (&account{cash: 4000}).broker(at, price)
			broker.OpenOrders = c.row(o)
			out, err := applyOut(t, r, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:retired-listing", at, broker)
			assertRetiredListingStops(t, out, err, o.ClientOrderID)
		})
	}
}

// TestABoostSnapshotListingARetiredSaleIsRefused: a retired sale back to
// 98% is refused alike when a later snapshot lists it, before the sale's
// own withhold reads the listing (ADR 0019, note of 2026-12-25), so no
// sale.withheld is recorded and no attempt is spent.
func TestABoostSnapshotListingARetiredSaleIsRefused(t *testing.T) {
	first := orderplan.SaleClientOrderID("kill:19", "SPY")
	r := simulate(t, options{brokers: true, kill: map[int]bool{19: true}, retireIDs: map[int][]string{21: {first}}})
	o := saleOf(t, r, "kill:19")
	last := r.inputs[len(r.inputs)-1]
	at := last.EventTime.Add(time.Hour)
	broker := (&account{cash: 4000}).broker(at, syntheticCloses()[len(syntheticCloses())-1])
	broker.OpenOrders = []event.BrokerOrder{listing(o, event.BrokerOrderWorking)}
	out, err := applyOut(t, r, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:retired-sale", at, broker)
	assertRetiredListingStops(t, out, err, first)
}

// TestABoostRefusedRetiredListingLearnsNothing: the refusal comes before
// every other check, so a row of another released order in the same
// snapshot is not read: its venue order ID is not learned and it is not
// named, so the owner's clearance of it as never sent is still read, where
// an accepted listing would bar it (fail closed, AGENTS.md).
func TestABoostRefusedRetiredListingLearnsNothing(t *testing.T) {
	for name, retiredFirst := range map[string]bool{"retired_first": true, "retired_after_a_working_row": false} {
		t.Run(name, func(t *testing.T) {
			closes := flippingCloses()[:22]
			r := simulate(t, options{closes: closes, hold: heldFrom(2), unsent: []int{18}, retire: map[int][]int{19: {17}}})
			retired, other := releasedBy(t, r.decisions, 17)[0], releasedBy(t, r.decisions, 18)[0]
			at := sessionEnd(len(closes) - 1).Add(time.Hour)
			broker := (&account{cash: 4000}).broker(at, closes[len(closes)-1])
			rows := []event.BrokerOrder{listing(retired, event.BrokerOrderWorking), listing(other, event.BrokerOrderWorking)}
			rows[0].BrokerOrderID, rows[1].BrokerOrderID = "ib-1", "ib-2"
			if !retiredFirst {
				rows[0], rows[1] = rows[1], rows[0]
				rows[0].BrokerOrderID, rows[1].BrokerOrderID = "ib-1", "ib-2"
			}
			broker.OpenOrders = rows
			out, err := applyOut(t, r, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:mixed", at, broker)
			assertRetiredListingStops(t, out, err, retired.ClientOrderID)
			// The other order was not named: its clearance as never sent is
			// read, where an accepted listing of it would bar it.
			next := &stream{hash: r.hash, sequence: uint64(len(r.inputs)) + 1}
			cleared := event.RebalanceClearedPayload{AccountID: "joint", AsOf: at.Add(time.Minute), DecisionID: other.Tag,
				ClientOrderIDs: []string{other.ClientOrderID}, Operator: "owner", Detail: "never sent"}
			if _, err := r.recorder.Apply(context.Background(), next.envelope(t, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "cleared:other", at.Add(time.Minute), cleared)); err != nil {
				t.Errorf("the clearance of the other order after the refused snapshot: %v, want it read, the refused listing naming nothing", err)
			}
		})
	}
}

// TestARetirementOfAnOrderIBKRListedIsRefused: the control. A listing of a
// released order not retired names it, so a later retirement of it as
// never sent is refused (ADR 0026, point 2, "Boost").
func TestARetirementOfAnOrderIBKRListedIsRefused(t *testing.T) {
	closes := flippingCloses()[:20]
	r := simulate(t, options{closes: closes, hold: heldFrom(2), unsent: []int{17}})
	o := releasedBy(t, r.decisions, 17)[0]
	at := sessionEnd(len(closes) - 1).Add(time.Hour)
	broker := (&account{cash: 4000}).broker(at, closes[len(closes)-1])
	broker.OpenOrders = []event.BrokerOrder{listing(o, event.BrokerOrderWorking)}
	if err := applyAfter(t, r, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:listing", at, broker); err != nil {
		t.Fatalf("the listing of a released order not retired: %v, want it read", err)
	}
	p := event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
		Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over",
		RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at.Add(time.Minute)}
	if err := applyAfter(t, r, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:listed", at.Add(time.Minute), p); err == nil || !strings.Contains(err.Error(), "venue") {
		t.Errorf("the retirement of an order IBKR listed: %v; want it refused as one a venue named", err)
	}
}

// TestABoostListingNearAMissIsNotARetiredListing: a row that differs from
// the retired order in client order ID or instrument is not that order and
// names nothing; only an exact match is refused for the retirement
// (ADR 0026, note of 2026-12-26). A snapshot of another account is refused
// by the gate's account check, not as a retired listing.
func TestABoostListingNearAMissIsNotARetiredListing(t *testing.T) {
	for name, edit := range map[string]func(*event.BrokerOrder, *event.BrokerSnapshotPayload){
		"other_instrument":        func(l *event.BrokerOrder, _ *event.BrokerSnapshotPayload) { l.InstrumentID = "QQQ" },
		"other_id":                func(l *event.BrokerOrder, _ *event.BrokerSnapshotPayload) { l.ClientOrderID += "x" },
		"empty_id_broker_id_only": func(l *event.BrokerOrder, _ *event.BrokerSnapshotPayload) { l.ClientOrderID = "" },
		"upper_case": func(l *event.BrokerOrder, _ *event.BrokerSnapshotPayload) {
			l.ClientOrderID = strings.ToUpper(l.ClientOrderID)
		},
		"padded":        func(l *event.BrokerOrder, _ *event.BrokerSnapshotPayload) { l.ClientOrderID = " " + l.ClientOrderID },
		"other_account": func(_ *event.BrokerOrder, b *event.BrokerSnapshotPayload) { b.AccountID = "ira" },
	} {
		t.Run(name, func(t *testing.T) {
			r, o, at, price := retiredRun(t, 17, "")
			broker := (&account{cash: 4000}).broker(at, price)
			l := listing(o, event.BrokerOrderWorking)
			edit(&l, &broker)
			broker.OpenOrders = []event.BrokerOrder{l}
			_, err := applyOut(t, r, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:near-miss", at, broker)
			if err != nil && strings.Contains(err.Error(), "retired as never sent") {
				t.Errorf("a near miss of the retired order was refused as its listing: %v", err)
			}
		})
	}
}

// TestABoostListingOfARetiredOrderIsRefusedAfterARecovery: a handler
// recovered from a decision recorded after the retirement restores the
// retired order with its release (BoostFigures.RetiredOrders), so a later
// listing of it is refused as the full run refuses it (ADR 0026, point 5:
// recovered, never recomputed; note of 2026-12-26).
func TestABoostListingOfARetiredOrderIsRefusedAfterARecovery(t *testing.T) {
	opts := options{retire: map[int][]int{1: {0}}, noSnap: map[int]bool{1: true}}
	full := simulate(t, opts)
	o := releasedBy(t, full.decisions, 0)[0]
	recovery := ofType(full.decisions, event.TargetsDecidedEventType)[1]
	at := sessionEnd(1).Add(time.Hour)
	for name, r := range map[string]run{
		"the full run":      simulate(t, options{retire: opts.retire, noSnap: opts.noSnap, closes: syntheticCloses()[:2]}),
		"the recovered run": simulate(t, options{recovery: &recovery, snapshots: full.inputs, reports: venueReports(full.inputs, 1), closes: syntheticCloses()[:2]}),
	} {
		t.Run(name, func(t *testing.T) {
			broker := (&account{cash: 4000}).broker(at, syntheticCloses()[1])
			broker.OpenOrders = []event.BrokerOrder{listing(o, event.BrokerOrderWorking)}
			out, err := applyOut(t, r, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:recovered-listing", at, broker)
			assertRetiredListingStops(t, out, err, o.ClientOrderID)
		})
	}
}

// TestABoostListingOfAnEarlierRunsOrderIsNotComparedAcrossRuns: the rule
// holds within one run's log. A run that released nothing under a client
// order ID reads a listing of it as before, whatever an earlier run's log
// holds (a stated limit, as Momentum's at 1.47.0; ADR 0026, note of
// 2026-12-26).
func TestABoostListingOfAnEarlierRunsOrderIsNotComparedAcrossRuns(t *testing.T) {
	_, o, _, _ := retiredRun(t, 17, "")
	closes := flippingCloses()[:15]
	r := simulate(t, options{closes: closes, hold: heldFrom(2)})
	at := sessionEnd(len(closes) - 1).Add(time.Hour)
	broker := (&account{cash: 4000}).broker(at, closes[len(closes)-1])
	broker.OpenOrders = []event.BrokerOrder{listing(o, event.BrokerOrderWorking)}
	if _, err := applyOut(t, r, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:earlier-run", at, broker); err != nil &&
		strings.Contains(err.Error(), "retired as never sent") {
		t.Errorf("a listing of an order this run never released was refused as retired: %v", err)
	}
}
