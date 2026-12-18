package targetweight_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

func echoOf(o event.OrderReleasedPayload) event.BrokerOrder {
	return event.BrokerOrder{
		ClientOrderID: o.ClientOrderID, BrokerOrderID: "ib-listed", Side: o.Side,
		InstrumentID: o.InstrumentID, Status: event.BrokerOrderWorking, RemainingQuantity: o.Quantity,
	}
}

func beforeDecision(t *testing.T, listing event.BrokerOrder) event.Envelope {
	t.Helper()
	b := borrowing(sessionEnd(0).Add(-time.Minute))
	b.OpenOrders = []event.BrokerOrder{listing}
	s := &stream{hash: event.TargetWeightConfigurationHash(testConfiguration())}
	return s.broker(t, "broker:before", b)
}

func TestBoostRecoversListingBeforeDecision(t *testing.T) {
	full := simulate(t, options{closes: syntheticCloses()[:21], brokers: true})
	o := releasedBy(t, full.decisions, 20)[0]
	d := ofType(full.decisions, event.TargetsDecidedEventType)[20]
	listing := echoOf(o)
	opts := options{recorded: []event.Envelope{beforeDecision(t, listing)}, recovery: &d, snapshots: full.inputs, closes: syntheticCloses()[:21]}
	at := sessionEnd(21)
	t.Run("retirement", func(t *testing.T) {
		r := simulate(t, opts)
		if err := applyAfter(t, r, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retire", at, lateRetirement(o, at)); err == nil || !strings.Contains(err.Error(), "venue") {
			t.Fatalf("want retirement refused as named, got %v", err)
		}
	})
	t.Run("clearance", func(t *testing.T) {
		r := simulate(t, opts)
		p := event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: o.Tag, ClientOrderIDs: []string{o.ClientOrderID}, Operator: "owner", Detail: "never sent"}
		if err := applyAfter(t, r, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", at, p); err == nil || !strings.Contains(err.Error(), "named") {
			t.Fatalf("want clearance refused as named, got %v", err)
		}
	})
	opts.closes = syntheticCloses()[:22]
	r := simulate(t, opts)
	next := ofType(r.decisions, event.TargetsDecidedEventType)[0]
	b := targets(t, r.decisions)[0].Boost
	if b.Watched.VenueOrderID != listing.BrokerOrderID || !slices.Contains(b.NamedOrders, o.ClientOrderID) {
		t.Errorf("missing listed order in watch or named orders: %+v, %v", b.Watched, b.NamedOrders)
	}
	again := simulate(t, options{recovery: &next, closes: opts.closes})
	if err := applyAfter(t, again, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retire", at, lateRetirement(o, at)); err == nil || !strings.Contains(err.Error(), "venue") {
		t.Fatalf("second recovery lost naming: %v", err)
	}
}

func TestBoostRecoversIncidentListingBeforeDecision(t *testing.T) {
	full, state, sale, d := haltedExitSale(t)
	listing := echoOf(sale)
	r := simulate(t, options{recorded: []event.Envelope{state, beforeDecision(t, listing)}, recovery: &d, snapshots: full.inputs})
	next := ofType(r.decisions, event.TargetsDecidedEventType)[0]
	b := targets(t, r.decisions)[0].Boost
	if b.RestoredSale == nil || b.RestoredSale.Order == nil || !b.RestoredSale.Order.Named || b.RestoredSale.Order.VenueOrderID != listing.BrokerOrderID {
		t.Fatalf("want live sale named under %s: %+v", listing.BrokerOrderID, b.RestoredSale)
	}
	again := simulate(t, options{recovery: &next, prelude: []event.Envelope{state}, snapshots: full.inputs})
	at := sessionEnd(len(syntheticCloses()))
	if err := applyAfter(t, again, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retire", at, lateRetirement(sale, at)); err == nil || !strings.Contains(err.Error(), "venue") {
		t.Fatalf("second recovery lost naming: %v", err)
	}
}

func TestBoostWrongSideListingCannotIdentifySell(t *testing.T) {
	opts := options{brokers: true, closes: syntheticCloses()[:22], unsent: []int{20}}
	full := simulate(t, opts)
	o := releasedBy(t, full.decisions, 20)[0]
	listing := echoOf(o)
	listing.Side = event.OrderSideBuy
	opts.brokerMutate = map[int]func(*event.BrokerSnapshotPayload){21: func(b *event.BrokerSnapshotPayload) { b.OpenOrders = []event.BrokerOrder{listing} }}
	live := simulate(t, opts)
	for _, early := range []bool{false, true} {
		r := live
		if early {
			d := ofType(full.decisions, event.TargetsDecidedEventType)[20]
			r = simulate(t, options{recorded: []event.Envelope{beforeDecision(t, listing)}, recovery: &d, snapshots: full.inputs, closes: opts.closes})
		}
		decisions := ofType(r.decisions, event.TargetsDecidedEventType)
		d := decisions[len(decisions)-1]
		var p event.TargetsDecidedPayload
		decode(t, d, &p)
		if w := p.Boost.Watched; w.ClientOrderID != o.ClientOrderID || w.VenueOrderID != "" || !slices.Contains(p.Boost.NamedOrders, o.ClientOrderID) {
			t.Errorf("before recovery %t: want named sell without venue ID, got %+v, %v", early, w, p.Boost.NamedOrders)
		}
		h, s := configured(t)
		state := haltedState(t)
		mustApply(t, h, state)
		p.Boost.RestoredSale = &event.BoostRestoredSale{IncidentID: state.ID}
		mustApply(t, h, s.envelope(t, d.Type, d.SchemaVersion, d.ID, d.EventTime, p))
		b := borrowing(sessionEnd(22))
		b.ExcessLiquidity = 100
		b.OpenOrders = []event.BrokerOrder{{BrokerOrderID: listing.BrokerOrderID, InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 5}}
		out := mustApply(t, h, s.broker(t, "broker:urgent", b))
		withheld := ofType(out, event.SaleWithheldEventType)
		if len(withheld) != 1 {
			t.Errorf("expected unknown sell to withhold, got sales %+v", sales(t, out))
			continue
		}
		var reason event.SaleWithheldPayload
		decode(t, withheld[0], &reason)
		if reason.Reason != event.SaleWithheldUnknownWorkingSell {
			t.Errorf("want unknown sell, got %+v", reason)
		}
		at := sessionEnd(23)
		clearance := event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: o.Tag, ClientOrderIDs: []string{o.ClientOrderID}, Operator: "owner", Detail: "never sent"}
		mustRefuse(t, h, s.envelope(t, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", at, clearance), "named")
	}
}

// The venue can first name an order after another release replaced it
// on the watch. Keep that ID on whichever list still holds the order
// (ADR 0026, point 5).
func TestBoostRecoversListingBesideWatch(t *testing.T) {
	for _, working := range []bool{false, true} {
		opts := options{closes: flippingCloses()[:21], hold: heldFrom(2), unsent: []int{16}}
		session := 16
		if working {
			session = 17
			opts.hold, opts.unsent = heldFrom(18), []int{session}
		}
		base := simulate(t, opts)
		o := releasedBy(t, base.decisions, session)[0]
		listing := echoOf(o)
		if working {
			opts.fills = map[int][]event.TargetWeightFillPayload{18: {{
				AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "early",
				InstrumentID: o.InstrumentID, Side: o.Side, Quantity: 5, Price: o.LimitPrice,
				FilledAt: sessionEnd(18).Add(-2 * time.Hour),
			}}}
			listing.RemainingQuantity -= 5
		}
		full := simulate(t, opts)
		d := ofType(full.decisions, event.TargetsDecidedEventType)[20]
		r := simulate(t, options{recorded: []event.Envelope{beforeDecision(t, listing)}, recovery: &d, snapshots: full.inputs, closes: flippingCloses()[:22]})
		b := targets(t, r.decisions)[0].Boost
		var venue string
		if working {
			for _, w := range b.WorkingOrders {
				if w.ClientOrderID == o.ClientOrderID {
					venue = w.VenueOrderID
				}
			}
		} else {
			for _, u := range b.UndecidedOrders {
				if u.ClientOrderID == o.ClientOrderID {
					venue = u.VenueOrderID
				}
			}
		}
		if venue != listing.BrokerOrderID || !slices.Contains(b.NamedOrders, o.ClientOrderID) {
			t.Errorf("working %t: venue %q, named %v, want %s under %s", working, venue, b.NamedOrders, o.ClientOrderID, listing.BrokerOrderID)
		}
	}
}
