package risklimit_test

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/risklimit"
)

func sellIdentityReport(client, status string) event.LimitOrderLifecyclePayload {
	return event.LimitOrderLifecyclePayload{
		AccountID: "joint", ClientOrderID: client, OrderID: "ib-z", InstrumentID: "SPY",
		Side: event.OrderSideSell, Status: status, Quantity: 20, LimitPrice: 1, OccurredAt: at.Add(time.Minute),
	}
}

func TestRestoredListingRefusesConflictingReport(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	a := listed("tw-old", event.BrokerOrderWorking, 20)
	z := a
	a.BrokerOrderID, z.BrokerOrderID = "ib-a", "ib-z"
	observe(t, g, "broker:1", boosted(a, z))
	if err := g.RestoreReleased(restoredSell(20), nil, time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	err := g.ObserveLifecycle(sellIdentityReport("tw-old", event.OrderLifecycleStatusSubmitted))
	if err == nil || !strings.Contains(err.Error(), "ib-a") || !strings.Contains(err.Error(), "ib-z") {
		t.Fatalf("want refusal naming both venue IDs, got %v", err)
	}
	pendingIs(t, g, 40, "neither listing is discarded")
}

func TestForeignCancellationCannotEndSell(t *testing.T) {
	for _, source := range []string{"listing", "lifecycle", "recorded", "before restore"} {
		t.Run(source, func(t *testing.T) {
			g := gate(t, limits(), event.TradingModePaper)
			client := "tw-sell"
			switch source {
			case "listing", "lifecycle":
				released(t, check(t, g, order(event.OrderSideSell, 20, 147))[0])
				if source == "listing" {
					observe(t, g, "broker:1", boosted(listed(client, event.BrokerOrderWorking, 20)))
				} else {
					sellStatus(t, g, client, event.OrderLifecycleStatusSubmitted, 20, 1, 0)
				}
			default:
				client = "tw-old"
				venue := "ib-tw-old"
				if source == "before restore" {
					observe(t, g, "broker:1", boosted(listed(client, event.BrokerOrderWorking, 20)))
					venue = ""
				}
				if err := g.RestoreReleased(restoredSell(20), nil, time.Time{}, venue); err != nil {
					t.Fatal(err)
				}
			}
			for _, status := range []string{event.OrderLifecycleStatusCanceled, event.OrderLifecycleStatusInvalid} {
				if err := g.ObserveLifecycle(sellIdentityReport(client, status)); err == nil || !strings.Contains(err.Error(), "ib-z") {
					t.Errorf("want %s under ib-z refused as a venue conflict, got %v", status, err)
				}
			}
			observe(t, g, "broker:2", later(boosted(), 2))
			pendingIs(t, g, 20, "absence alone cannot free shares")
			sellStatus(t, g, client, event.OrderLifecycleStatusCanceled, 20, 1, 3)
			observe(t, g, "broker:3", later(boosted(), 4))
			pendingIs(t, g, 0, "a later cancellation of the actual sell still applies")
		})
	}
}

// A recovery must recognise exactly the same orders and spend the same
// incident attempt as continuous observation (ADR 0026, points 4 and 5).
func TestRecoveryUsesSnapshotOrder(t *testing.T) {
	first := listed("tw-old", event.BrokerOrderWorking, 20)
	second := first
	first.BrokerOrderID, second.BrokerOrderID = "ib-z", "ib-a"
	for _, early := range []bool{true, false} {
		g := restoreAroundListings(t, early, first, second)
		pendingIs(t, g, 40, "the earlier venue stays pending and the later one is unknown")
		halt(t, g)
		s, ok := requestSale(t, g, event.SaleTriggerExit)
		if !ok || s.Order != nil || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell || !strings.Contains(s.Withheld.Detail, "ib-a") {
			t.Errorf("restored early %t: want unknown ib-a, got %+v", early, s)
		}
		if _, ok := requestSale(t, g, event.SaleTriggerExit); ok {
			t.Error("unknown sell did not spend the attempt")
		}
	}
}

func restoreAroundListings(t *testing.T, early bool, first, second event.BrokerOrder) *risklimit.Gate {
	t.Helper()
	g := gate(t, limits(), event.TradingModePaper)
	restore := func() {
		if err := g.RestoreReleased(restoredSell(20), nil, time.Time{}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if early {
		restore()
	}
	observe(t, g, "broker:1", boosted(first))
	observe(t, g, "broker:2", later(boosted(second), 1))
	if !early {
		restore()
	}
	return g
}

func TestRecoveryPreservesEachClientEcho(t *testing.T) {
	first := listed("tw-old", event.BrokerOrderWorking, 20)
	for _, early := range []bool{true, false} {
		second := unechoed(first.BrokerOrderID, 20)
		g := restoreAroundListings(t, early, first, second)
		pendingIs(t, g, 20, "an absent echo does not erase the first")
		halt(t, g)
		s, ok := requestSale(t, g, event.SaleTriggerExit)
		if !ok || s.Order == nil || s.Order.Quantity != 34 {
			t.Errorf("restored early %t: expected 34 after one sell, got %+v", early, s)
		}
		second.ClientOrderID = "another"
		g = restoreAroundListings(t, early, first, second)
		pendingIs(t, g, 40, "a different client ID stays unknown")
		halt(t, g)
		s, ok = requestSale(t, g, event.SaleTriggerExit)
		if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell {
			t.Fatalf("conflicting echo: %+v", s)
		}
		observe(t, g, "broker:3", later(boosted(unechoed(first.BrokerOrderID, 20)), 2))
		pendingIs(t, g, 20, "the original echo still identifies the venue")
	}
}

func TestLearningVenueDoesNotAbsorbForeignEcho(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	foreign := listed("other", event.BrokerOrderWorking, 5)
	foreign.BrokerOrderID = "ib-tw-old"
	observe(t, g, "broker:1", boosted(unechoed(foreign.BrokerOrderID, 12)))
	observe(t, g, "broker:2", later(boosted(foreign), 1))
	if err := g.RestoreReleased(restoredSell(20), nil, time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	sellStatus(t, g, "tw-old", event.OrderLifecycleStatusSubmitted, 20, 1, 2)
	observe(t, g, "broker:3", later(boosted(), 3))
	pendingIs(t, g, 12, "only the unechoed listing can imply a partial fill")
}

func TestRecoveryStagesInferredVenue(t *testing.T) {
	for _, first := range []string{"inferred", "recorded"} {
		t.Run(first+" first", func(t *testing.T) {
			g := gate(t, limits(), event.TradingModePaper)
			b := listed("tw-old", event.BrokerOrderWorking, 20)
			observe(t, g, "broker:1", boosted(b))
			a := restoredSell(10)
			a.ClientOrderID = "other"
			recorded := risklimit.RestoredOrder{Order: a, VenueOrderID: b.BrokerOrderID}
			inferred := risklimit.RestoredOrder{Order: restoredSell(20)}
			parts := []risklimit.RestoredOrder{recorded, inferred}
			if first == "inferred" {
				parts[0], parts[1] = parts[1], parts[0]
			}
			if err := g.RestoreRecovery(risklimit.Recovery{Released: parts}); err == nil || !strings.Contains(err.Error(), "venue order") {
				t.Errorf("want venue collision, got %v", err)
			}
			pendingIs(t, g, 20, "only the unknown listing survives refusal")
			recorded.VenueOrderID = "ib-other"
			if err := g.RestoreRecovery(risklimit.Recovery{Released: []risklimit.RestoredOrder{recorded, inferred}}); err != nil {
				t.Fatal(err)
			}
			pendingIs(t, g, 30, "clean retry")
		})
	}
}

func TestRestoredEchoCannotClaimHeldVenue(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	a := restoredSell(10)
	a.ClientOrderID = "other"
	b := listed("tw-old", event.BrokerOrderWorking, 20)
	if err := g.RestoreReleased(a, nil, time.Time{}, b.BrokerOrderID); err != nil {
		t.Fatal(err)
	}
	observe(t, g, "broker:1", boosted(b))
	if err := g.RestoreReleased(restoredSell(20), nil, time.Time{}, ""); err == nil || !strings.Contains(err.Error(), "venue order") {
		t.Fatalf("want refusal for an existing owner, got %v", err)
	}
	pendingIs(t, g, 30, "existing owner and unknown listing")
}

func TestRecoveryBreaksVenueTiesOnlyWithinSnapshot(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	a := listed("tw-old", event.BrokerOrderWorking, 20)
	z := a
	a.BrokerOrderID, z.BrokerOrderID = "ib-a", "ib-z"
	observe(t, g, "broker:1", boosted(z))
	observe(t, g, "broker:2", later(boosted(a, z), 1))
	if err := g.RestoreReleased(restoredSell(20), nil, time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	halt(t, g)
	sale, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || sale.Withheld == nil || sale.Withheld.Reason != event.SaleWithheldUnknownWorkingSell || !strings.Contains(sale.Withheld.Detail, "ib-a") {
		t.Fatalf("the first snapshot identified ib-z, want ib-a unknown, got %+v", sale.Withheld)
	}
}

// The adapter's snapshot includes every API client's orders. A foreign
// reference cannot establish identity before our acknowledgement (ADR
// 0025, point 5 and ADR 0026, points 4 and 5).
func TestForeignClientSellBeforeAcknowledgement(t *testing.T) {
	raw, err := os.ReadFile("../../adapter/ibkr/tests/testdata/foreign_sell.json")
	if err != nil {
		t.Fatal(err)
	}
	var foreign event.BrokerOrder
	if err := json.Unmarshal(raw, &foreign); err != nil {
		t.Fatal(err)
	}
	g := gate(t, limits(), event.TradingModePaper)
	released(t, check(t, g, order(event.OrderSideSell, 20, 147))[0])
	observe(t, g, "broker:1", boosted(foreign))
	pendingIs(t, g, 25, "foreign sell alongside our full release")
	halt(t, g)
	s, ok := requestSale(t, g, event.SaleTriggerExit)
	if !ok || s.Withheld == nil || s.Withheld.Reason != event.SaleWithheldUnknownWorkingSell {
		t.Errorf("foreign sell must withhold: %+v", s)
	}
	ack := sellIdentityReport("tw-sell", event.OrderLifecycleStatusSubmitted)
	ack.OrderID = "order:11:7"
	if err := g.ObserveLifecycle(ack); err != nil {
		t.Fatal(err)
	}
	pendingIs(t, g, 25, "genuine acknowledgement leaves foreign sell unknown")
}

func TestRestoreUsesOnlyTheReleasedSide(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	sell := listed("tw-old", event.BrokerOrderWorking, 20)
	buy := sell
	buy.Side, buy.BrokerOrderID = event.OrderSideBuy, "ib-a"
	observe(t, g, "broker:1", boosted(buy, sell))
	o := restoredSell(20)
	o.Side = event.OrderSideBuy
	ids, err := g.RestoreWithIdentities(risklimit.Recovery{Working: []risklimit.RestoredOrder{{Order: o}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids[o.ClientOrderID]; !got.Listed || got.VenueOrderID != buy.BrokerOrderID {
		t.Fatalf("working buy has identity %+v, want %s", got, buy.BrokerOrderID)
	}
	pendingIs(t, g, 20, "sell beside the restored buy stays unknown")
}

func TestRecoveryChecksEveryEchoBeforeApplying(t *testing.T) {
	for _, early := range []bool{false, true} {
		g := gate(t, limits(), event.TradingModePaper)
		a := risklimit.RestoredOrder{Order: restoredSell(20), VenueOrderID: "ib-a"}
		b := risklimit.RestoredOrder{Order: restoredSell(10), VenueOrderID: "ib-b"}
		b.Order.ClientOrderID = "other"
		rec := risklimit.Recovery{Released: []risklimit.RestoredOrder{a}, Working: []risklimit.RestoredOrder{b}}
		x := listed(a.Order.ClientOrderID, event.BrokerOrderWorking, 20)
		y := x
		x.BrokerOrderID, y.BrokerOrderID = a.VenueOrderID, b.VenueOrderID
		if early {
			observe(t, g, "broker:1", boosted(x, y))
			observe(t, g, "broker:2", later(boosted(), 1))
			if err := g.RestoreRecovery(rec); err == nil || !strings.Contains(err.Error(), "ib-b") {
				t.Fatalf("want refusal of second echo, got %v", err)
			}
			rec.Working[0].VenueOrderID = "ib-c"
			if err := g.RestoreRecovery(rec); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := g.RestoreRecovery(rec); err != nil {
				t.Fatal(err)
			}
			if _, err := g.ObserveBroker("broker:1", boosted(x, y)); err == nil || !strings.Contains(err.Error(), "ib-b") {
				t.Fatalf("want refusal of snapshot, got %v", err)
			}
			observe(t, g, "broker:1", boosted())
		}
		pendingIs(t, g, 30, "only the two restored releases")
	}
}

func TestBuyListingGuardsVenueOnBothSides(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	o := restoredSell(20)
	o.Side = event.OrderSideBuy
	if err := g.RestoreReleased(o, nil, time.Time{}, ""); err != nil {
		t.Fatal(err)
	}
	x := listed(o.ClientOrderID, event.BrokerOrderWorking, 20)
	x.Side = event.OrderSideBuy
	observe(t, g, "broker:1", boosted(x))
	p := sellIdentityReport(o.ClientOrderID, event.OrderLifecycleStatusCanceled)
	p.Side = o.Side
	if err := g.ObserveLifecycle(p); err == nil || !strings.Contains(err.Error(), x.BrokerOrderID) {
		t.Fatalf("buy lost venue: %v", err)
	}
	y := restoredSell(10)
	y.ClientOrderID = "other"
	if err := g.RestoreReleased(y, nil, time.Time{}, x.BrokerOrderID); err == nil {
		t.Fatal("sell took buy's venue")
	}
	p.OrderID = x.BrokerOrderID
	if err := g.ObserveLifecycle(p); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryRefusesWrongSideListingOfNeverSentOrder(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	o := restoredSell(20)
	x := listed(o.ClientOrderID, event.BrokerOrderWorking, 20)
	x.Side = event.OrderSideBuy
	observe(t, g, "broker:1", boosted(x))
	rec := risklimit.Recovery{Released: []risklimit.RestoredOrder{{Order: o}}, NeverSent: map[string]bool{o.ClientOrderID: true}}
	if err := g.RestoreRecovery(rec); err == nil || !strings.Contains(err.Error(), "never sent") {
		t.Fatalf("want contradiction, got %v", err)
	}
	pendingIs(t, g, 0, "refusal adds no sell")
}

func TestLateVenueCannotTakeAnotherReleasesEcho(t *testing.T) {
	for _, via := range []string{"listing", "report"} {
		for _, early := range []bool{false, true} {
			g := gate(t, limits(), event.TradingModePaper)
			a, b := restoredSell(20), restoredSell(20)
			b.ClientOrderID = "other"
			rec := risklimit.Recovery{Released: []risklimit.RestoredOrder{{Order: a, VenueOrderID: "ib-a"}, {Order: b}}}
			x := listed(a.ClientOrderID, event.BrokerOrderWorking, 20)
			x.BrokerOrderID = "ib-z"
			if early {
				observe(t, g, "first", boosted(x))
			}
			if err := g.RestoreRecovery(rec); err != nil {
				t.Fatal(err)
			}
			if !early {
				observe(t, g, "first", boosted(x))
			}
			observe(t, g, "clean", later(boosted(), 1))
			var err error
			if via == "report" {
				err = g.ObserveLifecycle(sellIdentityReport(b.ClientOrderID, event.OrderLifecycleStatusCanceled))
			} else {
				x.ClientOrderID = b.ClientOrderID
				_, err = g.ObserveBroker("late", later(boosted(x), 2))
			}
			if err == nil || !strings.Contains(err.Error(), "ib-z") {
				t.Errorf("%s early=%t: expected conflict, got %v", via, early, err)
			}
			if err := g.RestoreSaleAttempt("incident", false, 0); err != nil {
				t.Errorf("unrelated approval: %v", err)
			}
		}
	}
}

func TestRejectedOwnershipSurvivesWithoutPendingShares(t *testing.T) {
	a := restoredSell(20)
	g := gate(t, limits(), event.TradingModePaper)
	rec := risklimit.Recovery{Rejected: []event.BoostRejectedOrder{{ClientOrderID: "rejected", VenueOrderID: "ib-z"}, {ClientOrderID: "no-venue"}}, Working: []risklimit.RestoredOrder{{Order: a, VenueOrderID: "ib-z"}}}
	if err := g.RestoreRecovery(rec); err == nil {
		t.Fatal("accepted shared working and rejected venue")
	}
	pendingIs(t, g, 0, "failed recovery")
	rec.Working[0].VenueOrderID = ""
	if err := g.RestoreRecovery(rec); err != nil {
		t.Fatal(err)
	}
	if err := g.ObserveLifecycle(sellIdentityReport(a.ClientOrderID, event.OrderLifecycleStatusCanceled)); err == nil {
		t.Fatal("accepted rejected venue")
	}
	pendingIs(t, g, 20, "only working release")
}

func TestRecoveryChecksEarlyEchoOfRejectedOrder(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	x := listed("rejected", event.BrokerOrderWorking, 20)
	observe(t, g, "early", boosted(x))
	rec := risklimit.Recovery{Rejected: []event.BoostRejectedOrder{{ClientOrderID: "rejected", VenueOrderID: "ib-z"}}, Working: []risklimit.RestoredOrder{{Order: restoredSell(20), VenueOrderID: x.BrokerOrderID}}}
	if err := g.RestoreRecovery(rec); err == nil {
		t.Fatal("ignored conflicting echo of a rejected order")
	}
}

func TestVenueEchoesSurviveRecoveryWithoutBecomingOwners(t *testing.T) {
	g := gate(t, limits(), event.TradingModePaper)
	observe(t, g, "early", boosted(listed("unknown", event.BrokerOrderWorking, 10)))
	a := event.BoostVenueEcho{ClientOrderID: "a", VenueOrderID: "ib-z"}
	b := event.BoostVenueEcho{ClientOrderID: "b", VenueOrderID: "ib-z"}
	c := event.BoostVenueEcho{ClientOrderID: "c", VenueOrderID: "ib-a"}
	owned := event.BoostVenueEcho{ClientOrderID: "rejected", VenueOrderID: "ib-r"}
	rec := risklimit.Recovery{
		Rejected:    []event.BoostRejectedOrder{{ClientOrderID: owned.ClientOrderID, VenueOrderID: owned.VenueOrderID}},
		VenueEchoes: []event.BoostVenueEcho{b, a, owned, c},
	}
	if err := g.RestoreRecovery(rec); err != nil {
		t.Fatal(err)
	}
	want := []event.BoostVenueEcho{c, a, b}
	if got := g.VenueEchoes(); !slices.Equal(got, want) {
		t.Fatalf("additional claims in replay order: got %+v, want %+v", got, want)
	}
	next := gate(t, limits(), event.TradingModePaper)
	if err := next.RestoreRecovery(risklimit.Recovery{VenueEchoes: g.VenueEchoes()}); err != nil {
		t.Fatal(err)
	}
	if err := next.RestoreReleased(restoredSell(20), nil, time.Time{}, "ib-z"); err == nil || !strings.Contains(err.Error(), "ib-z") {
		t.Fatalf("recovered claims should veto another owner: %v", err)
	}
	pendingIs(t, next, 0, "echoes do not restore working shares")
}

func TestConflictingRecoveredEchoLeavesGateUnchanged(t *testing.T) {
	for _, tc := range []struct{ name, client, venue string }{
		{"missing client", "", "ib-a"},
		{"missing venue", "a", ""},
		{"never sent", "cleared", "ib-a"},
		{"staged owner", "a", "ib-sell"},
		{"prior owner", "a", "ib-rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gate(t, limits(), event.TradingModePaper)
			if err := g.RestoreRecovery(risklimit.Recovery{Rejected: []event.BoostRejectedOrder{{ClientOrderID: "prior", VenueOrderID: "ib-rejected"}}}); err != nil {
				t.Fatal(err)
			}
			rec := risklimit.Recovery{
				Working:     []risklimit.RestoredOrder{{Order: restoredSell(20), VenueOrderID: "ib-sell"}},
				NeverSent:   map[string]bool{"cleared": true},
				VenueEchoes: []event.BoostVenueEcho{{ClientOrderID: "first", VenueOrderID: "ib-first"}, {ClientOrderID: tc.client, VenueOrderID: tc.venue}},
			}
			ids, err := g.RestoreWithIdentities(rec)
			if err == nil || !strings.Contains(err.Error(), "conflicting recovered venue echo") || ids != nil || len(g.VenueEchoes()) != 0 {
				t.Fatalf("want atomic refusal, got identities %v, echoes %v, error %v", ids, g.VenueEchoes(), err)
			}
			pendingIs(t, g, 0, "refusal restores no working sell")
		})
	}
}
