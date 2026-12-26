package report_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// listedSellWithhold is the engine's own withhold of an incident's sale
// beside a listed sell (orderplan.PlanSale; ADR 0019, note of 2026-12-25,
// rule 1): a snapshot of the account holding held SPY at $90 with $8,530 net
// liquidation, whose open orders list the sell given.
func listedSellWithhold(t *testing.T, held int64, listed event.BrokerOrder) event.SaleWithheldPayload {
	t.Helper()
	positions := []event.BrokerPosition{}
	if held != 0 {
		positions = append(positions, event.BrokerPosition{InstrumentID: "SPY", Quantity: held, Mark: 90, MarkSet: true})
	}
	in := orderplan.SaleInput{
		AccountID: "joint", Tag: "engine-state:joint:tw-1", InstrumentID: "SPY",
		Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, Target: 0.98, PriceBand: 0.05,
		SnapshotID: "broker-snapshot:1", At: day(0), MaxSnapshotAge: 30 * time.Minute,
		Snapshot: &event.BrokerSnapshotPayload{
			AccountID: "joint", AsOf: day(0), MarketOpen: true, NetLiquidation: 8530, ExcessLiquidity: 5222.5,
			Positions: positions, OpenOrders: []event.BrokerOrder{listed},
		},
	}
	got, err := orderplan.PlanSale(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Withheld == nil || got.Withheld.Reason != event.SaleWithheldUnknownWorkingSell {
		t.Fatalf("the engine did not withhold the sale beside a listed sell: %+v", got)
	}
	return *got.Withheld
}

// TestAListedSellPageNeverSaysWhoReleasedItAndRecalculatesBeforeAHandSale:
// from Boost rules 1.49.0 an incident's sale is withheld as
// unknown-working-sell beside any listed sell of its instrument, the
// program's own released sell included, and before any sizing check, so with
// the account flat or short too (ADR 0019, note of 2026-12-25, rule 1). The
// page says CONTAINMENT REQUIRED, quotes the engine's detail of the listed
// orders, says the listed sell may be this program's own without saying who
// released it, and puts the stops, the check of IBKR's open orders,
// executions and current holding, the recalculation and "sell nothing at or
// below 98%" before any hand sale, which it advises only if one is still
// needed (rule 2: "check IBKR and decide by hand";
// docs/manual/states-and-kill-switch.md, "Selling by hand safely", steps 1
// and 5).
func TestAListedSellPageNeverSaysWhoReleasedItAndRecalculatesBeforeAHandSale(t *testing.T) {
	own := orderplan.SaleClientOrderID("engine-state:joint:tw-1", "SPY")
	cases := map[string]struct {
		held   int64
		listed event.BrokerOrder
	}{
		"this program's own released sell":     {147, event.BrokerOrder{BrokerOrderID: "ib-7", ClientOrderID: own, InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 54}},
		"a sell placed elsewhere":              {147, event.BrokerOrder{BrokerOrderID: "ib-8", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 20}},
		"a listed sell covering the excess":    {147, event.BrokerOrder{BrokerOrderID: "ib-9", ClientOrderID: "mine", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 100}},
		"a listed sell beside a flat holding":  {0, event.BrokerOrder{BrokerOrderID: "ib-10", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 10}},
		"a listed sell beside a short holding": {-10, event.BrokerOrder{BrokerOrderID: "ib-11", InstrumentID: "SPY", Side: event.OrderSideSell, Status: event.BrokerOrderWorking, RemainingQuantity: 5}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := listedSellWithhold(t, c.held, c.listed)
			s := newStream(t)
			s.add(event.SaleWithheldEventType, event.SaleWithheldSchemaVersion, "sale-withheld:"+name, day(0), p)
			got := ofKind(alertsOf(t, s), report.KindSaleByHand)
			if len(got) != 1 {
				t.Fatalf("alerts = %+v", got)
			}
			// Pushover shows the title and one line, so the title gives
			// rule 2's check of IBKR first, never a bare "sell by hand"
			// (docs/manual/alerts-and-dashboard.md, "Pushover details").
			if want := "joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)"; got[0].Title != want {
				t.Errorf("title %q, want %q", got[0].Title, want)
			}
			body := got[0].Body
			for _, want := range []string{"CONTAINMENT REQUIRED", p.Detail, "which may be this program's own", "flat or short"} {
				if !strings.Contains(body, want) {
					t.Errorf("the page lacks %q:\n%s", want, body)
				}
			}
			// A listed sell left to fill on a flat or short holding, or one
			// larger than the excess, oversells: each is cancelled before the
			// holding is checked ("Selling by hand safely", step 3).
			if strings.Contains(body, "let fill") || strings.Contains(body, "let it fill") {
				t.Errorf("the page lets a listed sell fill:\n%s", body)
			}
			if strings.Contains(body, "did not release") {
				t.Errorf("the page says who released the listed sell:\n%s", body)
			}
			inOrder(t, body,
				"stop the adapter, then the engine",
				"cancel every listed sell and confirm none is open",
				"check IBKR's open orders, executions (fills) and the current holding",
				"recalculate",
				"at or below 98% of net liquidation",
				"sell nothing",
				"sell back to 98% by hand")
		})
	}
}

// TestTheListedSellPhoneLineRecalculatesBeforeAHandSale: the phone line of
// the same page (Pushover's what to do) keeps CONTAINMENT REQUIRED, says
// the listed sell may be the program's own, and after the stops has every
// listed sell cancelled, checks the fills and holding and
// recalculates before any hand sale, selling nothing at or under 98%, which
// a flat or short holding is too (ADR 0019, note of 2026-12-25, rules 1 and
// 2; docs/manual/states-and-kill-switch.md, "Selling by hand safely", step
// 5).
func TestTheListedSellPhoneLineRecalculatesBeforeAHandSale(t *testing.T) {
	got := report.WhatToDo("joint: sale of SPY withheld, check IBKR before any sale (unknown-working-sell)")
	for _, want := range []string{"CONTAINMENT REQUIRED", "may be this program's"} {
		if !strings.Contains(got, want) {
			t.Errorf("the phone line lacks %q: %q", want, got)
		}
	}
	if strings.Contains(got, "let fill") || strings.Contains(got, "let it fill") {
		t.Errorf("the phone line lets a listed sell fill: %q", got)
	}
	inOrder(t, got,
		"stop the adapter, then the engine",
		"cancel each until none is open",
		"check fills and holding",
		"recalculate",
		"at or under 98%, sell nothing",
		"sell by hand only the excess")
}

// inOrder fails unless text holds each phrase, each after the one before.
func inOrder(t *testing.T, text string, phrases ...string) {
	t.Helper()
	at := 0
	for _, ph := range phrases {
		i := strings.Index(text[at:], ph)
		if i < 0 {
			t.Errorf("%q is missing after %d, or comes too early:\n%s", ph, at, text)
			return
		}
		at += i + len(ph)
	}
}
