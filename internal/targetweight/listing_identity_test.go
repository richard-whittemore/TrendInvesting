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

func TestBoostRefusesListingOfNeverSentOrder(t *testing.T) {
	for _, kind := range []string{"cleared", "retired", "retired incident sale"} {
		t.Run(kind, func(t *testing.T) {
			full := simulate(t, options{closes: syntheticCloses()[:1]})
			d := ofType(full.decisions, event.TargetsDecidedEventType)[0]
			o := releasedBy(t, full.decisions, 0)[0]
			var state event.Envelope
			if kind == "retired incident sale" {
				_, state, o, d = haltedExitSale(t)
			}
			h, s := configured(t)
			if state.ID != "" {
				mustApply(t, h, state)
			}
			mustApply(t, h, d)
			at := d.EventTime.Add(time.Hour)
			if kind == "cleared" {
				p := event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: o.Tag, ClientOrderIDs: []string{o.ClientOrderID}, Operator: "owner", Detail: "never sent"}
				mustApply(t, h, s.envelope(t, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", at, p))
			} else {
				mustApply(t, h, s.envelope(t, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retire", at, lateRetirement(o, at)))
			}
			end := at.Add(24 * time.Hour)
			out := mustApply(t, h, s.envelope(t, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "close", end, event.SessionClosedPayload{PeriodEnd: end, InstrumentIDs: []string{"QQQ"}}))
			next := ofType(out, event.TargetsDecidedEventType)[0]
			listing := echoOf(o)
			listing.RemainingQuantity = 1
			t.Run("after", func(t *testing.T) {
				b := borrowing(end.Add(time.Minute))
				b.OpenOrders = []event.BrokerOrder{listing}
				mustRefuse(t, h, s.broker(t, "listed", b), "never sent")
				b.OpenOrders = []event.BrokerOrder{}
				mustApply(t, h, s.broker(t, "clean", b))
			})
			t.Run("before", func(t *testing.T) {
				restarted, _ := configured(t)
				if state.ID != "" {
					mustApply(t, restarted, state)
				}
				mustApply(t, restarted, beforeDecision(t, listing))
				mustRefuse(t, restarted, next, "never sent")
				mustApply(t, restarted, d)
			})
		})
	}
}

func TestBoostBuyRefusesConflictingTerminalVenue(t *testing.T) {
	for _, working := range []bool{false, true} {
		opts := options{closes: syntheticCloses()[:1]}
		session := 0
		if working {
			opts = options{closes: syntheticCloses()[:21], partFill: map[int]int64{17: 5}, cancelAt: map[int]int{17: 21}}
			session = 16
		}
		full := simulate(t, opts)
		o := releasedBy(t, full.decisions, session)[0]
		if o.Side != event.OrderSideBuy {
			t.Fatal("expected buy")
		}
		ds := ofType(full.decisions, event.TargetsDecidedEventType)
		d := ds[len(ds)-1]
		x := echoOf(o)
		if working {
			w := targets(t, full.decisions)[20].Boost.WorkingOrders[0]
			if w.ClientOrderID != o.ClientOrderID || w.VenueOrderID == "" {
				t.Fatalf("want known working buy, got %+v", w)
			}
			x.BrokerOrderID = w.VenueOrderID
		}
		for _, early := range []bool{true, false} {
			h, s := configured(t)
			if early {
				mustApply(t, h, beforeDecision(t, x))
			}
			mustApply(t, h, d)
			if !early {
				mustApply(t, h, beforeDecision(t, x))
			}
			at := d.EventTime.Add(time.Hour)
			p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-conflict", InstrumentID: o.InstrumentID, Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at}
			if _, err := h.Apply(t.Context(), s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "conflict", at, p)); err == nil || !strings.Contains(err.Error(), x.BrokerOrderID) {
				t.Errorf("working %t early %t: expected conflict with %s, got %v", working, early, x.BrokerOrderID, err)
			}
			end := at.Add(24 * time.Hour)
			out := mustApply(t, h, s.envelope(t, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "close", end, event.SessionClosedPayload{PeriodEnd: end, InstrumentIDs: []string{"QQQ"}}))
			b := targets(t, out)[0].Boost
			if working && len(b.WorkingOrders) != 1 || !working && (b.Watched.Status != "" || len(b.UndecidedOrders) != 1) {
				t.Errorf("conflict changed order state: %+v", b)
			}
		}
	}
}

func TestBoostRefusedReportBlocksOnlyRetirement(t *testing.T) {
	full := simulate(t, options{closes: syntheticCloses()[:1]})
	o := releasedBy(t, full.decisions, 0)[0]
	d := ofType(full.decisions, event.TargetsDecidedEventType)[0]
	for _, listed := range []bool{false, true} {
		h, s := configured(t)
		mustApply(t, h, d)
		at := sessionEnd(1)
		mustRefuse(t, h, s.envelope(t, event.FillEventType, 99, "bad", at, map[string]any{"client_order_id": 7}), "schema")
		if listed {
			x := echoOf(o)
			x.Side = event.OrderSideSell
			mustApply(t, h, beforeDecision(t, x))
		}
		out := mustApply(t, h, s.envelope(t, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "close", at, event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"QQQ"}}))
		next := ofType(out, event.TargetsDecidedEventType)[0]
		for _, restart := range []bool{false, true} {
			if restart {
				h, s = configured(t)
				mustApply(t, h, next)
			}
			mustRefuse(t, h, s.envelope(t, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retire", at, lateRetirement(o, at)), "named")
			p := event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: o.Tag, ClientOrderIDs: []string{o.ClientOrderID}, Operator: "owner", Detail: "never sent"}
			_, err := h.Apply(t.Context(), s.envelope(t, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", at, p))
			if (err != nil) != listed {
				t.Errorf("listed %t restart %t: clearance error %v", listed, restart, err)
			}
		}
	}
}

func TestLegacyNamedOrderStillBlocksClearance(t *testing.T) {
	full := simulate(t, options{closes: syntheticCloses()[:1]})
	o := releasedBy(t, full.decisions, 0)[0]
	d := ofType(full.decisions, event.TargetsDecidedEventType)[0]
	var p event.TargetsDecidedPayload
	decode(t, d, &p)
	p.Boost.NamedOrders = []string{o.ClientOrderID}
	if p.SchemaVersion() != event.TargetsDecidedListingVersion {
		t.Error("new decisions must distinguish a refused report from a listing")
	}
	h, s := configured(t)
	mustApply(t, h, s.envelope(t, d.Type, event.TargetsDecidedSchemaVersion, d.ID, d.EventTime, p))
	at := sessionEnd(1)
	clearance := event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: o.Tag, ClientOrderIDs: []string{o.ClientOrderID}, Operator: "owner", Detail: "never sent"}
	mustRefuse(t, h, s.envelope(t, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "clear", at, clearance), "named")
}

func TestRecoveryReservesRejectedVenue(t *testing.T) {
	full := simulate(t, options{closes: syntheticCloses()[:2], reject: map[int]bool{1: true}})
	o := releasedBy(t, full.decisions, 1)[0]
	d := ofType(full.decisions, event.TargetsDecidedEventType)[1]
	venue := targets(t, full.decisions)[1].Boost.RejectedInARow[0].VenueOrderID
	if venue == "" {
		t.Fatal("missing rejected venue")
	}
	x := echoOf(o)
	x.BrokerOrderID = venue
	for _, via := range []string{"report", "listing", "before"} {
		t.Run(via, func(t *testing.T) {
			h, s := configured(t)
			if via == "before" {
				mustApply(t, h, beforeDecision(t, x))
				mustRefuse(t, h, d, venue)
				return
			}
			mustApply(t, h, d)
			if via == "listing" {
				mustRefuse(t, h, beforeDecision(t, x), venue)
				return
			}
			at := sessionEnd(2)
			p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: venue, InstrumentID: o.InstrumentID, Side: o.Side, Status: event.OrderLifecycleStatusInvalid, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at}
			mustRefuse(t, h, s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "conflict", at, p), venue)
		})
	}
}

func TestBoostRecoversUnlistedWorkingVeto(t *testing.T) {
	full := simulate(t, options{closes: syntheticCloses()[:1]})
	d := ofType(full.decisions, event.TargetsDecidedEventType)[0]
	o := releasedBy(t, full.decisions, 0)[0]
	var p event.TargetsDecidedPayload
	decode(t, d, &p)
	p.Boost.WorkingOrders = []event.BoostWatchedOrder{{ClientOrderID: "prior", Side: event.OrderSideSell, Released: 3, LimitPrice: 100, VenueOrderID: "X"}}
	h, s := configured(t)
	mustApply(t, h, s.envelope(t, d.Type, 10, d.ID, d.EventTime, p))
	o.ClientOrderID, o.Side, o.Quantity, o.LimitPrice = "prior", event.OrderSideSell, 3, 100
	at := sessionEnd(1)
	mustRefuse(t, h, s.envelope(t, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retire", at, lateRetirement(o, at)), "named")
}

func TestBoostRecoversVenueConflictAfterCleanSnapshot(t *testing.T) {
	full := simulate(t, options{brokers: true, closes: syntheticCloses()[:21], unsent: []int{20}})
	d := ofType(full.decisions, event.TargetsDecidedEventType)[20]
	o := releasedBy(t, full.decisions, 20)[0]
	if o.Side != event.OrderSideSell {
		t.Fatal("expected a second sell")
	}
	var p event.TargetsDecidedPayload
	decode(t, d, &p)
	p.Boost.WorkingOrders = []event.BoostWatchedOrder{{ClientOrderID: "prior", Side: event.OrderSideSell, Released: 3, LimitPrice: 100, VenueOrderID: "X"}}
	p.Boost.NamedOrders = []string{"prior"}
	h, s := configured(t)
	mustApply(t, h, s.envelope(t, d.Type, 10, d.ID, d.EventTime, p))
	at := sessionEnd(21)
	b := borrowing(at.Add(-time.Hour))
	b.OpenOrders = []event.BrokerOrder{{ClientOrderID: "prior", BrokerOrderID: "Y", Side: event.OrderSideSell, InstrumentID: o.InstrumentID, Status: event.BrokerOrderWorking, RemainingQuantity: 3}}
	mustApply(t, h, s.broker(t, "echo", b))
	mustApply(t, h, s.broker(t, "clean", borrowing(at.Add(-time.Minute))))
	out := mustApply(t, h, s.envelope(t, event.SessionClosedEventType, event.SessionClosedSchemaVersion, "close", at, event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"QQQ"}}))
	next := ofType(out, event.TargetsDecidedEventType)[0]
	if next.SchemaVersion != 13 {
		t.Errorf("missing versioned venue claims, got %d", next.SchemaVersion)
	}
	restarted, rs := configured(t)
	mustApply(t, restarted, next)
	cancel := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "Y", InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, LimitPrice: o.LimitPrice, Status: event.OrderLifecycleStatusCanceled, OccurredAt: at}
	mustRefuse(t, h, s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "cancel", at, cancel), "Y")
	mustRefuse(t, restarted, rs.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "cancel", at, cancel), "Y")
}
