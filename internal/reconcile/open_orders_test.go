package reconcile_test

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
)

const spyOrder, spyVenue = "order-spy", "venue-spy"

// released is a sell of 10 SPY at $500.25 the gate released, as each test's
// order starts.
func released(edit ...func(*event.OrderReleasedPayload)) event.OrderReleasedPayload {
	o := event.OrderReleasedPayload{
		AccountID: "ira", Tag: "decision", ClientOrderID: spyOrder, InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: 10, LimitPrice: 500.25, Send: true,
	}
	for _, f := range edit {
		f(&o)
	}
	return o
}

// lifecycle is the venue's report of status on o under venue order ID venue.
func lifecycle(id string, o event.OrderReleasedPayload, venue, status string, at time.Time) reconcile.OrderReport {
	return reconcile.OrderReport{ID: id, Lifecycle: &event.LimitOrderLifecyclePayload{
		QuantityScale: o.QuantityScale, AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: venue,
		InstrumentID: o.InstrumentID, Side: o.Side, Status: status, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at,
	}}
}

// filled is one execution of q of o.
func filled(id string, o event.OrderReleasedPayload, q int64, at time.Time) reconcile.OrderReport {
	return reconcile.OrderReport{ID: id, Fill: &event.TargetWeightFillPayload{
		QuantityScale: o.QuantityScale, AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "exec:" + id,
		InstrumentID: o.InstrumentID, Side: o.Side, Quantity: q, Price: 500.3, FilledAt: at,
	}}
}

// before is a time before the anchor; since is one between it and the
// observation.
var (
	before = closeAt.Add(-time.Hour)
	since  = closeAt.Add(time.Hour)
)

// clearance is the owner's clearance of the SPY sell.
func clearance(id string, at time.Time) reconcile.OrderReport {
	return reconcile.OrderReport{ID: id, Cleared: &event.RebalanceClearedPayload{
		AccountID: "ira", AsOf: at, DecisionID: "decision", ClientOrderIDs: []string{spyOrder}, Operator: "owner", Detail: "cancelled by hand",
	}}
}

func journalled(o event.OrderReleasedPayload, reports ...reconcile.OrderReport) reconcile.JournalledOrder {
	return reconcile.JournalledOrder{Released: o, TimeInForce: "DAY", Reports: reports}
}

// spyWorking is the journal holding the SPY sell acknowledged before the
// anchor, with any later reports.
func spyWorking(later ...reconcile.OrderReport) reconcile.JournalledOrders {
	o := released()
	return reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt, Orders: []reconcile.JournalledOrder{
		journalled(o, append([]reconcile.OrderReport{lifecycle("ack", o, spyVenue, event.OrderLifecycleStatusSubmitted, before)}, later...)...),
	}}
}

// openSPY is IBKR's row for the SPY sell, every attribute stated.
func openSPY(edit ...func(*reconcile.OpenOrder)) reconcile.OpenOrder {
	o := reconcile.OpenOrder{
		BrokerOrder: event.BrokerOrder{
			BrokerOrderID: spyVenue, ClientOrderID: spyOrder, InstrumentID: "SPY", Side: event.OrderSideSell,
			Status: event.BrokerOrderWorking, RemainingQuantity: 10,
		},
		OrderType: event.OrderTypeLimit, TimeInForce: "DAY", Quantity: 10, FilledQuantity: new(int64(0)),
		LimitPrice: new(500.25), StopPrice: new(float64(0)),
	}
	for _, f := range edit {
		f(&o)
	}
	return o
}

// seen is IBKR's complete view in the morning: 147 SPY and 20 TLT held, and
// the open orders given.
func seen(orders ...reconcile.OpenOrder) reconcile.OpenOrdersObservation {
	return reconcile.OpenOrdersObservation{
		AccountID: "ira", ReadAt: morning, Orders: append([]reconcile.OpenOrder{}, orders...),
		Holdings: map[string]int64{"SPY": 147, "TLT": 20},
	}
}

func kinds(r reconcile.OpenOrdersResult) []string {
	out := []string{}
	for _, f := range r.Findings {
		out = append(out, f.Kind+" "+strings.Join(f.InstrumentIDs, "+"))
	}
	return out
}

func wantKinds(t *testing.T, r reconcile.OpenOrdersResult, want ...string) {
	t.Helper()
	if len(r.Unverifiable) != 0 {
		t.Fatalf("unverifiable: %q", r.Unverifiable)
	}
	if got := kinds(r); !slices.Equal(got, want) {
		t.Fatalf("findings %q, want %q", got, want)
	}
	for _, f := range r.Findings {
		if f.Detail == "" {
			t.Errorf("finding %+v has no detail", f)
		}
	}
}

// ADR 0019: "matched" when nothing changed since the verified anchor.
func TestOpenOrdersMatchTheJournal(t *testing.T) {
	r := reconcile.OpenOrders(spyWorking(), seen(openSPY()))
	wantKinds(t, r)
	if len(r.Explained) != 0 {
		t.Errorf("explained %+v, want nothing changed since the anchor", r.Explained)
	}
	wantKinds(t, reconcile.OpenOrders(reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt}, seen()))
}

// ADR 0019: "An unknown order ... halts", amended to a finding that freezes
// "that order's instrument".
func TestAnOrderTheJournalDoesNotHoldIsUnknown(t *testing.T) {
	tlt := openSPY(func(o *reconcile.OpenOrder) {
		o.InstrumentID, o.BrokerOrderID, o.ClientOrderID, o.Side = "TLT", "venue-hand", "", event.OrderSideBuy
	})
	r := reconcile.OpenOrders(spyWorking(), seen(openSPY(), tlt))
	wantKinds(t, r, "unknown-order TLT")
	if f := r.Findings[0]; f.BrokerOrderID != "venue-hand" {
		t.Errorf("the finding names broker order %q", f.BrokerOrderID)
	}
}

// ADR 0019: "Expected broker orders come from journalled acknowledgements and
// lifecycle events, not unsubmitted proposals."
func TestAnOrderNeverAcknowledgedIsNotExpected(t *testing.T) {
	o := released()
	synthetic := lifecycle("synthetic", o, "", event.OrderLifecycleStatusCanceled, before)
	synthetic.Lifecycle.Synthetic, synthetic.Lifecycle.Message = true, "dry run"
	for name, reports := range map[string][]reconcile.OrderReport{
		"released only": nil,
		"dry run":       {synthetic},
	} {
		t.Run(name, func(t *testing.T) {
			j := reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt, Orders: []reconcile.JournalledOrder{journalled(o, reports...)}}
			wantKinds(t, reconcile.OpenOrders(j, seen()))
			r := reconcile.OpenOrders(j, seen(openSPY()))
			wantKinds(t, r, "unknown-order SPY")
			if !strings.Contains(r.Findings[0].Detail, "no acknowledgement") {
				t.Errorf("detail %q does not say the release is unacknowledged", r.Findings[0].Detail)
			}
		})
	}
}

// ADR 0019: an order cancelled, expired or lost with no journalled transition
// is a finding "even if positions and cash match".
func TestAWorkingOrderIBKRDoesNotListIsMissing(t *testing.T) {
	r := reconcile.OpenOrders(spyWorking(), seen())
	wantKinds(t, r, "missing-order SPY")
	if f := r.Findings[0]; f.ClientOrderID != spyOrder || f.BrokerOrderID != spyVenue {
		t.Errorf("the finding names %q/%q", f.ClientOrderID, f.BrokerOrderID)
	}
	o := released()
	// A cancel still pending may yet execute, so the order is still expected.
	pending := lifecycle("cancel", o, spyVenue, event.OrderLifecycleStatusCancelPending, since)
	wantKinds(t, reconcile.OpenOrders(spyWorking(pending), seen()), "missing-order SPY")
}

// ADR 0019: "An acknowledged, journalled lifecycle transition can explain the
// change."
func TestAJournalledTransitionExplainsTheChange(t *testing.T) {
	o := released()
	partial := openSPY(func(o *reconcile.OpenOrder) { o.FilledQuantity, o.RemainingQuantity = new(int64(4)), 6 })
	cancelling := openSPY(func(o *reconcile.OpenOrder) { o.Status = event.BrokerOrderCancelPending })
	fill := filled("fill", o, 4, since)
	for name, c := range map[string]struct {
		reports []reconcile.OrderReport
		open    []reconcile.OpenOrder
		ids     []string
	}{
		"cancelled or expired": {[]reconcile.OrderReport{lifecycle("end", o, spyVenue, event.OrderLifecycleStatusCanceled, since)}, nil, []string{"end"}},
		"refused":              {[]reconcile.OrderReport{lifecycle("end", o, spyVenue, event.OrderLifecycleStatusInvalid, since)}, nil, []string{"end"}},
		"filled":               {[]reconcile.OrderReport{filled("all", o, 10, since)}, nil, []string{"all"}},
		"part filled":          {[]reconcile.OrderReport{fill}, []reconcile.OpenOrder{partial}, []string{"fill"}},
		"fill redelivered":     {[]reconcile.OrderReport{fill, fill}, []reconcile.OpenOrder{partial}, []string{"fill"}},
		"cancel pending":       {[]reconcile.OrderReport{lifecycle("ask", o, spyVenue, event.OrderLifecycleStatusCancelPending, since)}, []reconcile.OpenOrder{cancelling}, []string{"ask"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := reconcile.OpenOrders(spyWorking(c.reports...), seen(c.open...))
			wantKinds(t, r)
			want := []reconcile.OrderExplanation{{InstrumentID: "SPY", ClientOrderID: spyOrder, EventIDs: c.ids}}
			if !reflect.DeepEqual(r.Explained, want) {
				t.Errorf("explained %+v, want %+v", r.Explained, want)
			}
		})
	}
	// An order that ended before the anchor is neither expected nor a change.
	r := reconcile.OpenOrders(spyWorking(lifecycle("end", o, spyVenue, event.OrderLifecycleStatusCanceled, before)), seen())
	wantKinds(t, r)
	if len(r.Explained) != 0 {
		t.Errorf("explained %+v, want none", r.Explained)
	}
}

// ADR 0019: "Every differing ... order attribute has its own bridge": each
// attribute that differs is named with both values.
func TestAChangedAttributeIsNamed(t *testing.T) {
	for attribute, c := range map[string]struct {
		edit           func(*reconcile.OpenOrder)
		expected, seen string
	}{
		"broker order id": {func(o *reconcile.OpenOrder) { o.BrokerOrderID = "venue-other" }, spyVenue, "venue-other"},
		"side":            {func(o *reconcile.OpenOrder) { o.Side = event.OrderSideBuy }, "sell", "buy"},
		"order type":      {func(o *reconcile.OpenOrder) { o.OrderType = "market" }, "limit", "market"},
		"quantity":        {func(o *reconcile.OpenOrder) { o.Quantity, o.FilledQuantity = 11, new(int64(1)) }, "10", "11"},
		"filled quantity": {func(o *reconcile.OpenOrder) { o.FilledQuantity, o.RemainingQuantity = new(int64(1)), 9 }, "0", "1"},
		"remaining quantity": {func(o *reconcile.OpenOrder) {
			o.FilledQuantity, o.RemainingQuantity = new(int64(1)), 9
		}, "10", "9"},
		"limit price":     {func(o *reconcile.OpenOrder) { o.LimitPrice = new(500.26) }, "500.25", "500.26"},
		"stop price":      {func(o *reconcile.OpenOrder) { o.StopPrice = new(0.01) }, "0", "0.01"},
		"time in force":   {func(o *reconcile.OpenOrder) { o.TimeInForce = "GTC" }, "DAY", "GTC"},
		"lifecycle state": {func(o *reconcile.OpenOrder) { o.Status = event.BrokerOrderPending }, "working", "pending"},
	} {
		t.Run(attribute, func(t *testing.T) {
			r := reconcile.OpenOrders(spyWorking(), seen(openSPY(c.edit)))
			wantKinds(t, r, "changed-order SPY")
			want := reconcile.AttributeChange{Attribute: attribute, Expected: c.expected, Observed: c.seen}
			if !slices.Contains(r.Findings[0].Changes, want) {
				t.Errorf("changes %+v, want %+v among them", r.Findings[0].Changes, want)
			}
		})
	}
}

// ADR 0019: "a symbol rename must not merge unrelated instruments", and an
// affected order freezes its instrument: both are named.
func TestAChangedInstrumentNamesBoth(t *testing.T) {
	r := reconcile.OpenOrders(spyWorking(), seen(openSPY(func(o *reconcile.OpenOrder) { o.InstrumentID = "QQQ"; o.Side = event.OrderSideBuy })))
	wantKinds(t, r, "changed-order QQQ+SPY")
}

// The limit comparison is event.SameLimitPrice: the venue's echo of a limit
// need not be bit-equal to the engine's.
func TestALimitEchoedInAnotherDoubleIsTheSame(t *testing.T) {
	wantKinds(t, reconcile.OpenOrders(spyWorking(), seen(openSPY(func(o *reconcile.OpenOrder) {
		o.LimitPrice = new(math.Nextafter(500.25, 501))
	}))))
}

// An order the journal ended that IBKR still lists is a changed lifecycle
// state, never an explained one.
func TestAnEndedOrderStillOpenIsChanged(t *testing.T) {
	o := released()
	for state, report := range map[string]reconcile.OrderReport{
		"canceled": lifecycle("end", o, spyVenue, event.OrderLifecycleStatusCanceled, since),
		"invalid":  lifecycle("end", o, spyVenue, event.OrderLifecycleStatusInvalid, since),
		"filled":   filled("end", o, 10, since),
	} {
		t.Run(state, func(t *testing.T) {
			r := reconcile.OpenOrders(spyWorking(report), seen(openSPY()))
			wantKinds(t, r, "changed-order SPY")
			if want := (reconcile.AttributeChange{Attribute: "lifecycle state", Expected: state, Observed: "working"}); !slices.Contains(r.Findings[0].Changes, want) {
				t.Errorf("changes %+v", r.Findings[0].Changes)
			}
			if len(r.Explained) != 0 {
				t.Errorf("explained %+v beside a difference", r.Explained)
			}
		})
	}
}

// IBKR does not always echo a client order ID: the venue order ID a lifecycle
// report names then identifies the order. One echoed under another client
// order ID is not ours.
func TestAnOrderIsIdentifiedByItsVenueIDWhenNoneIsEchoed(t *testing.T) {
	wantKinds(t, reconcile.OpenOrders(spyWorking(), seen(openSPY(func(o *reconcile.OpenOrder) { o.ClientOrderID = "" }))))
	wantKinds(t, reconcile.OpenOrders(spyWorking(), seen(openSPY(func(o *reconcile.OpenOrder) { o.ClientOrderID = "another" }))),
		"unknown-order SPY", "missing-order SPY")
}

// A fill shows the venue received the order before its acknowledgement is
// journalled; its venue order ID is then not yet known and not compared.
func TestAFilledOrderIsExpectedBeforeItsAcknowledgement(t *testing.T) {
	o := released()
	j := reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt, Orders: []reconcile.JournalledOrder{journalled(o, filled("fill", o, 4, since))}}
	wantKinds(t, reconcile.OpenOrders(j, seen(openSPY(func(o *reconcile.OpenOrder) { o.FilledQuantity, o.RemainingQuantity = new(int64(4)), 6 }))))
	wantKinds(t, reconcile.OpenOrders(j, seen()), "missing-order SPY")
}

// ADR 0019: "Working sell quantity never exceeds the holding", ours and any
// unknown ones together, in every state that can still execute.
func TestWorkingSellsAboveTheHoldingNeedContainment(t *testing.T) {
	hand := func(q int64, status string) reconcile.OpenOrder {
		return openSPY(func(o *reconcile.OpenOrder) {
			o.BrokerOrderID, o.ClientOrderID, o.Quantity, o.RemainingQuantity, o.Status = "venue-hand", "", q, q, status
		})
	}
	wantKinds(t, reconcile.OpenOrders(spyWorking(), seen(openSPY(), hand(137, event.BrokerOrderWorking))), "unknown-order SPY")
	for _, status := range []string{event.BrokerOrderWorking, event.BrokerOrderPending, event.BrokerOrderCancelPending} {
		r := reconcile.OpenOrders(spyWorking(), seen(openSPY(), hand(138, status)))
		wantKinds(t, r, "containment-required SPY", "unknown-order SPY")
		if f := r.Findings[0]; !f.HoldingRead || f.Holding != 147 || f.WorkingSells != 148 || !strings.Contains(f.Detail, "CONTAINMENT REQUIRED") {
			t.Errorf("containment %+v", f)
		}
		if f := r.Findings[1]; f.HoldingRead {
			t.Errorf("unknown order reports a holding: %+v", f)
		}
	}
	// Our own matching sell above the holding is contained too, held or not.
	for _, holdings := range []map[string]int64{{"SPY": 9}, {}, {"SPY": -5}} {
		obs := seen(openSPY())
		obs.Holdings = holdings
		r := reconcile.OpenOrders(spyWorking(), obs)
		wantKinds(t, r, "containment-required SPY")
		if f := r.Findings[0]; !f.HoldingRead || f.Holding != holdings["SPY"] {
			t.Errorf("containment %+v, want %d held", f, holdings["SPY"])
		}
	}
	// A total past an int64 is still above the holding, never wrapped.
	r := reconcile.OpenOrders(spyWorking(), seen(openSPY(), hand(math.MaxInt64, event.BrokerOrderWorking)))
	wantKinds(t, r, "containment-required SPY", "unknown-order SPY")
	if got := r.Findings[0].WorkingSells; got != math.MaxInt64 {
		t.Errorf("working sells %d", got)
	}
	ours := openSPY()
	obs := seen(ours, hand(math.MaxInt64-ours.RemainingQuantity, event.BrokerOrderWorking))
	obs.Holdings["SPY"] = math.MaxInt64
	wantKinds(t, reconcile.OpenOrders(spyWorking(), obs), "unknown-order SPY")
	obs.Orders[1].Quantity++
	obs.Orders[1].RemainingQuantity++
	r = reconcile.OpenOrders(spyWorking(), obs)
	wantKinds(t, r, "containment-required SPY", "unknown-order SPY")
	if f := r.Findings[0]; !f.HoldingRead || f.Holding != math.MaxInt64 || f.WorkingSells != math.MaxInt64 || !strings.Contains(f.Detail, "largest representable quantity") {
		t.Errorf("overflow containment %+v", f)
	}
	// A buy opens no short.
	buy := hand(1000, event.BrokerOrderWorking)
	buy.Side = event.OrderSideBuy
	wantKinds(t, reconcile.OpenOrders(spyWorking(), seen(openSPY(), buy)), "unknown-order SPY")
}

func maxSPYSell() reconcile.OpenOrder {
	return openSPY(func(o *reconcile.OpenOrder) {
		o.BrokerOrderID, o.ClientOrderID = "venue-hand", ""
		o.Quantity, o.RemainingQuantity = math.MaxInt64, math.MaxInt64
	})
}

// ADR 0019: "An unavailable balance is not zero".
func TestContainmentDistinguishesUnreadHoldingFromZero(t *testing.T) {
	unread := seen(openSPY(), maxSPYSell())
	unread.Holdings = nil
	r := reconcile.OpenOrders(spyWorking(), unread)
	if got := kinds(r); !slices.Equal(got, []string{"containment-required SPY"}) {
		t.Fatalf("findings %q, want overflow containment for SPY", got)
	}
	if f := r.Findings[0]; f.Holding != 0 || f.HoldingRead {
		t.Errorf("want unread holding, got %+v", f)
	}

	zero := seen(openSPY())
	zero.Holdings["SPY"] = 0
	r = reconcile.OpenOrders(spyWorking(), zero)
	wantKinds(t, r, "containment-required SPY")
	if f := r.Findings[0]; f.Holding != 0 || !f.HoldingRead {
		t.Errorf("want a read holding of zero, got %+v", f)
	}
}

// ADR 0019: "Working sell quantity never exceeds the holding". Only an
// overflow proves that breach when the holdings could not be read.
func TestContainmentWithoutHoldingsRequiresOverflow(t *testing.T) {
	tlt := openSPY(func(o *reconcile.OpenOrder) {
		o.BrokerOrderID, o.ClientOrderID, o.InstrumentID = "venue-tlt", "", "TLT"
	})
	obs := seen(openSPY(), maxSPYSell(), tlt)
	obs.Holdings = nil
	r := reconcile.OpenOrders(spyWorking(), obs)
	if len(r.Unverifiable) != 1 || !strings.Contains(r.Unverifiable[0], "the broker's holdings could not be read") {
		t.Errorf("unverifiable %q, want only the unreadable holdings", r.Unverifiable)
	}
	if got := kinds(r); !slices.Equal(got, []string{"containment-required SPY"}) {
		t.Fatalf("findings %q, want containment for SPY only", got)
	}
	f := r.Findings[0]
	if f.HoldingRead || f.Holding != 0 || f.WorkingSells != math.MaxInt64 || !strings.Contains(f.Detail, "largest representable quantity") ||
		!strings.Contains(f.Detail, "holding was not read") || strings.Contains(f.Detail, "held") {
		t.Errorf("overflow with unreadable holding: %+v", f)
	}
}

// ADR 0019: unverifiable evidence does not suppress containment. Either
// row alone fits the holding, but both together could open a short.
func TestContainmentCountsDuplicateBrokerRows(t *testing.T) {
	row := openSPY()
	obs := seen(row, row)
	obs.Holdings["SPY"] = 15
	r := reconcile.OpenOrders(spyWorking(), obs)
	if !slices.Contains(r.Unverifiable, `broker order "venue-spy" is listed twice`) {
		t.Errorf("unverifiable %q, want the duplicate broker order", r.Unverifiable)
	}
	if got := kinds(r); !slices.Equal(got, []string{"containment-required SPY"}) {
		t.Fatalf("findings %q, want containment for both rows together", got)
	}
	if f := r.Findings[0]; !f.HoldingRead || f.WorkingSells != 20 || f.Holding != 15 {
		t.Errorf("containment %+v, want 20 working sells against 15 held", f)
	}
}

// ADR 0019: "incomplete, stale, inconsistent or unavailable evidence is
// unverifiable", never "no orders".
func TestOrdersThatCannotBeReadAreUnverifiable(t *testing.T) {
	row := func(edit func(*reconcile.OpenOrder)) func(*reconcile.JournalledOrders, *reconcile.OpenOrdersObservation) {
		return func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) { edit(&o.Orders[0]) }
	}
	for name, c := range map[string]struct {
		edit func(*reconcile.JournalledOrders, *reconcile.OpenOrdersObservation)
		want string
	}{
		"orders not read":   {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) { o.Orders = nil }, `the broker's open orders could not be read`},
		"holdings not read": {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) { o.Holdings = nil }, `the broker's holdings could not be read`},
		"another account":   {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) { o.AccountID = "joint" }, `do not name one account`},
		"no account": {func(j *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) {
			j.AccountID, o.AccountID = "", ""
		}, `do not name one account`},
		"no anchor": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) { j.AnchorReadAt = time.Time{} }, `there is no verified anchor`},
		"stale":     {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) { o.ReadAt = before }, "precede the anchor"},
		"another scale": {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) {
			o.QuantityScale = event.FractionalQuantityScale
		}, `the observation's is 10000`},

		"no broker order id":    {row(func(o *reconcile.OpenOrder) { o.BrokerOrderID = "" }), `broker order id is not stated`},
		"no instrument":         {row(func(o *reconcile.OpenOrder) { o.InstrumentID = "" }), `instrument is not stated`},
		"no side":               {row(func(o *reconcile.OpenOrder) { o.Side = "" }), `side is not buy or sell`},
		"unknown status":        {row(func(o *reconcile.OpenOrder) { o.Status = "gone" }), `status is not one of an open order`},
		"no type":               {row(func(o *reconcile.OpenOrder) { o.OrderType = "" }), `order type is not stated`},
		"no time in force":      {row(func(o *reconcile.OpenOrder) { o.TimeInForce = "" }), `time in force is not stated`},
		"no quantity":           {row(func(o *reconcile.OpenOrder) { o.Quantity = 0 }), `quantities are not a positive total`},
		"nothing remaining":     {row(func(o *reconcile.OpenOrder) { o.RemainingQuantity = 0 }), `quantities are not a positive total`},
		"filled not stated":     {row(func(o *reconcile.OpenOrder) { o.FilledQuantity = nil }), `filled quantity is not stated`},
		"filled negative":       {row(func(o *reconcile.OpenOrder) { o.FilledQuantity = new(int64(-1)) }), `quantities are not a positive total`},
		"quantities disagree":   {row(func(o *reconcile.OpenOrder) { o.RemainingQuantity = 9 }), `quantities are not a positive total`},
		"limit not stated":      {row(func(o *reconcile.OpenOrder) { o.LimitPrice = nil }), `limit price is not stated`},
		"limit not a number":    {row(func(o *reconcile.OpenOrder) { o.LimitPrice = new(math.NaN()) }), `limit price is not stated`},
		"limit infinite":        {row(func(o *reconcile.OpenOrder) { o.LimitPrice = new(math.Inf(1)) }), `limit price is not stated`},
		"limit order, no limit": {row(func(o *reconcile.OpenOrder) { o.LimitPrice = new(float64(0)) }), `limit price is none on a limit order`},
		"stop not stated":       {row(func(o *reconcile.OpenOrder) { o.StopPrice = nil }), `stop price is not stated`},
		"stop negative":         {row(func(o *reconcile.OpenOrder) { o.StopPrice = new(float64(-1)) }), `stop price is not stated`},

		"one client id twice": {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) {
			o.Orders = append(o.Orders, openSPY(func(o *reconcile.OpenOrder) { o.BrokerOrderID = "venue-2" }))
		}, `client order "order-spy" is listed twice`},
		"one broker id twice": {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) {
			o.Orders = append(o.Orders, openSPY(func(o *reconcile.OpenOrder) { o.ClientOrderID = "" }))
		}, `broker order "venue-spy" is listed twice`},
		"two rows are one order": {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) {
			o.Orders[0].BrokerOrderID = "venue-2"
			o.Orders = append(o.Orders, openSPY(func(o *reconcile.OpenOrder) { o.ClientOrderID = "" }))
		}, `broker orders venue-2 and venue-spy are both client order order-spy`},

		"journal of another account": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Released.AccountID = "joint"
		}, `order order-spy is of another account`},
		"journal time in force unknown": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) { j.Orders[0].TimeInForce = "" }, `the time in force it was sent with is not stated`},
		"read time not stated":          {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) { o.ReadAt = time.Time{} }, `when the open orders were read is not stated`},
		"read time not whole": {func(_ *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) {
			o.ReadAt = morning.Add(time.Millisecond)
		}, `not each on a whole second`},
		"anchor not whole": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.AnchorReadAt = closeAt.Add(time.Millisecond)
		}, `not each on a whole second`},
		"report after the read": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports = append(j.Orders[0].Reports, lifecycle("late", released(), spyVenue, event.OrderLifecycleStatusCanceled, morning.Add(time.Second)))
		}, `after the open orders were read`},
		"cancel with no time": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports = append(j.Orders[0].Reports, lifecycle("untimed", released(), spyVenue, event.OrderLifecycleStatusCanceled, time.Time{}))
		}, "occurred at is required"},
		"fill with no time": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports = append(j.Orders[0].Reports, filled("untimed", released(), 1, time.Time{}))
		}, "filled at is required"},
		"report with no venue order id": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports[0].Lifecycle.OrderID = ""
		}, "order id is required"},
		"one fill id for two executions": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports = append(j.Orders[0].Reports, filled("f", released(), 1, since), filled("f", released(), 2, since))
		}, `it reuses fill id exec:f for a different execution`},
		"fill of another instrument": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			f := filled("f", released(), 1, since)
			f.Fill.InstrumentID = "TLT"
			j.Orders[0].Reports = append(j.Orders[0].Reports, f)
		}, `it fills order order-spy and describes no order`},
		"clearance not valid": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			c := clearance("clear", since)
			c.Cleared.Operator = ""
			j.Orders[0].Reports = append(j.Orders[0].Reports, c)
		}, "operator is required"},
		"clearance of another order": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			c := clearance("clear", since)
			c.Cleared.ClientOrderIDs = []string{"another"}
			j.Orders[0].Reports = append(j.Orders[0].Reports, c)
		}, "does not clear"},
		"clearance of another rebalance": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			c := clearance("clear", since)
			c.Cleared.DecisionID = "another"
			j.Orders[0].Reports = append(j.Orders[0].Reports, c)
		}, "does not clear"},
		"clearance of another account": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			c := clearance("clear", since)
			c.Cleared.AccountID = "joint"
			j.Orders[0].Reports = append(j.Orders[0].Reports, c)
		}, "does not clear"},
		"fill of another account": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			f := filled("f", released(), 1, since)
			f.Fill.AccountID = "joint"
			j.Orders[0].Reports = append(j.Orders[0].Reports, f)
		}, "it fills order order-spy and describes no order"},
		"fill of another side": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			f := filled("f", released(), 1, since)
			f.Fill.Side = event.OrderSideBuy
			j.Orders[0].Reports = append(j.Orders[0].Reports, f)
		}, "it fills order order-spy and describes no order"},
		"fill of another scale": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			f := filled("f", released(), 1, since)
			f.Fill.QuantityScale = event.FractionalQuantityScale
			j.Orders[0].Reports = append(j.Orders[0].Reports, f)
		}, "it fills order order-spy and describes no order"},
		"release of nothing": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Released.Quantity, j.Orders[0].Reports[0].Lifecycle.Quantity = 0, 0
		}, `does not state a client order id, an instrument and a positive quantity`},
		"release of no instrument": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Released.InstrumentID, j.Orders[0].Reports[0].Lifecycle.InstrumentID = "", ""
		}, `does not state a client order id, an instrument and a positive quantity`},
		"release of no client order id": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Released.ClientOrderID, j.Orders[0].Reports[0].Lifecycle.ClientOrderID = "", ""
		}, `does not state a client order id, an instrument and a positive quantity`},
		"unrecognised scale": {func(j *reconcile.JournalledOrders, o *reconcile.OpenOrdersObservation) {
			j.Orders, o.QuantityScale = nil, 7
		}, `quantity scale 7 is not recognised`},
		"released twice": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders = append(j.Orders, j.Orders[0])
		}, `order order-spy is released twice`},
		"empty report": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports = append(j.Orders[0].Reports, reconcile.OrderReport{ID: "neither"})
		}, `report "neither": it is not exactly one`},
		"two reports in one": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports[0].Fill = filled("x", released(), 1, before).Fill
		}, `report "ack": it is not exactly one`},
		"report with no id": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports[0].ID = ""
		}, `it has no event id`},
		"report on another order": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports[0].Lifecycle.ClientOrderID = "another"
		}, `it reports order another and describes no order`},
		"fill of another order": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			f := filled("f", released(), 1, since)
			f.Fill.ClientOrderID = "another"
			j.Orders[0].Reports = append(j.Orders[0].Reports, f)
		}, `it fills order another and describes no order`},
		"report of another quantity": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports[0].Lifecycle.Quantity = 11
		}, `it reports order order-spy and describes no order`},
		"filled past its quantity": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			j.Orders[0].Reports = append(j.Orders[0].Reports, filled("f", released(), 11, since))
		}, `it takes the order past its 10 shares`},
		"one venue id for two orders": {func(j *reconcile.JournalledOrders, _ *reconcile.OpenOrdersObservation) {
			o := released(func(o *event.OrderReleasedPayload) { o.ClientOrderID, o.InstrumentID = "order-tlt", "TLT" })
			j.Orders = append(j.Orders, journalled(o, lifecycle("ack2", o, spyVenue, event.OrderLifecycleStatusSubmitted, before)))
		}, `journalled orders order-spy and order-tlt share venue order venue-spy`},
	} {
		t.Run(name, func(t *testing.T) {
			j, obs := spyWorking(), seen(openSPY())
			c.edit(&j, &obs)
			r := reconcile.OpenOrders(j, obs)
			if !strings.Contains(strings.Join(r.Unverifiable, "\n"), c.want) {
				t.Fatalf("unverifiable %q, want a reason naming %q", r.Unverifiable, c.want)
			}
			if len(r.Findings) != 0 || len(r.Explained) != 0 {
				t.Errorf("findings %+v, explained %+v: evidence that cannot be compared explains nothing", r.Findings, r.Explained)
			}
		})
	}
}

// Working sells that the readable rows already show above the holding need
// containment whatever else could not be read: a person acts immediately
// (ADR 0019).
func TestContainmentIsReportedBesideUnverifiableEvidence(t *testing.T) {
	obs := seen(openSPY(func(o *reconcile.OpenOrder) { o.LimitPrice, o.FilledQuantity = nil, nil }))
	obs.Holdings = map[string]int64{"SPY": 9}
	r := reconcile.OpenOrders(spyWorking(), obs)
	if len(r.Unverifiable) == 0 || !slices.Equal(kinds(r), []string{"containment-required SPY"}) {
		t.Fatalf("got %+v", r)
	}
}

// ADR 0019: "Stable ordering by instrument ... and order identity": the result
// does not depend on the order either side lists its orders in.
func TestOpenOrdersOutputOrderIsFixed(t *testing.T) {
	order := func(client, instrument string) event.OrderReleasedPayload {
		return released(func(o *event.OrderReleasedPayload) { o.ClientOrderID, o.InstrumentID = client, instrument })
	}
	var orders []reconcile.JournalledOrder
	for _, o := range []event.OrderReleasedPayload{order("c", "TLT"), order("b", "SPY"), order("a", "SPY"), order("e", "IEF"), order("d", "IEF")} {
		reports := []reconcile.OrderReport{lifecycle("ack-"+o.ClientOrderID, o, "venue-"+o.ClientOrderID, event.OrderLifecycleStatusSubmitted, before)}
		if o.InstrumentID == "IEF" {
			reports = append(reports, lifecycle("end-"+o.ClientOrderID, o, "venue-"+o.ClientOrderID, event.OrderLifecycleStatusCanceled, since))
		}
		orders = append(orders, journalled(o, reports...))
	}
	var open []reconcile.OpenOrder
	for _, id := range []string{"z", "y", "x"} {
		open = append(open, openSPY(func(o *reconcile.OpenOrder) {
			o.BrokerOrderID, o.ClientOrderID, o.Quantity, o.RemainingQuantity = id, "", 50, 50
		}))
	}
	j := reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt, Orders: orders}
	first := reconcile.OpenOrders(j, seen(open...))
	wantKinds(t, first, "containment-required SPY", "unknown-order SPY", "unknown-order SPY", "unknown-order SPY",
		"missing-order SPY", "missing-order SPY", "missing-order TLT")
	if len(first.Explained) != 2 || first.Explained[0].ClientOrderID != "d" {
		t.Errorf("explained %+v", first.Explained)
	}
	slices.Reverse(orders)
	slices.Reverse(open)
	if second := reconcile.OpenOrders(j, seen(open...)); !reflect.DeepEqual(first, second) {
		t.Errorf("the order of the inputs changed the result:\n%+v\n%+v", first, second)
	}
}

// Fractional orders compare in their scale's units and are shown in shares
// (ADR 0026, D7-F).
func TestFractionalOpenOrders(t *testing.T) {
	o := released(func(o *event.OrderReleasedPayload) {
		o.QuantityScale, o.Quantity = event.FractionalQuantityScale, 72500
	})
	j := reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt, Orders: []reconcile.JournalledOrder{
		journalled(o, lifecycle("ack", o, spyVenue, event.OrderLifecycleStatusSubmitted, before)),
	}}
	obs := seen(openSPY(func(o *reconcile.OpenOrder) { o.Quantity, o.RemainingQuantity = 72500, 72500 }))
	obs.QuantityScale, obs.Holdings = event.FractionalQuantityScale, map[string]int64{"SPY": 72499}
	r := reconcile.OpenOrders(j, obs)
	wantKinds(t, r, "containment-required SPY")
	if !strings.Contains(r.Findings[0].Detail, "7.25") {
		t.Errorf("detail %q does not state shares", r.Findings[0].Detail)
	}
}

// The open orders are those of the true read, whatever close the reading is
// stamped with (ADR 0019, amended 2026-10-18): a DAY order's expiry received
// just after the close, and before the read, explains its absence, the read's
// own second included, since it was recorded before the observation.
func TestAnExpiryReceivedAfterTheCloseExplainsTheAbsence(t *testing.T) {
	o := released()
	for name, at := range map[string]time.Time{"after the close": closeAt.Add(3*time.Second + 250*time.Millisecond), "the read's own second": closeAt.Add(5*time.Minute + 900*time.Millisecond)} {
		t.Run(name, func(t *testing.T) {
			j := reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt.Add(-24 * time.Hour), Orders: []reconcile.JournalledOrder{
				journalled(o, lifecycle("ack", o, spyVenue, event.OrderLifecycleStatusSubmitted, closeAt.Add(-10*time.Minute)),
					lifecycle("expired", o, spyVenue, event.OrderLifecycleStatusCanceled, at)),
			}}
			obs := seen()
			obs.ReadAt = closeAt.Add(5 * time.Minute)
			r := reconcile.OpenOrders(j, obs)
			wantKinds(t, r)
			if len(r.Explained) != 1 || !slices.Equal(r.Explained[0].EventIDs, []string{"ack", "expired"}) {
				t.Errorf("explained %+v", r.Explained)
			}
		})
	}
}

// The risk gate's rule (risklimit's ObserveLifecycle and CheckFill): the first
// end stands and a report after it changes nothing, but an execution after a
// cancel counts, and is named.
func TestReportsAfterAnOrderEnded(t *testing.T) {
	o := released()
	end := lifecycle("end", o, spyVenue, event.OrderLifecycleStatusCanceled, since)
	again := lifecycle("again", o, spyVenue, event.OrderLifecycleStatusCanceled, since.Add(time.Minute))
	stale := lifecycle("stale", o, spyVenue, event.OrderLifecycleStatusSubmitted, since.Add(time.Minute))
	for name, c := range map[string]struct {
		reports []reconcile.OrderReport
		ids     []string
	}{
		"cancel delivered twice":    {[]reconcile.OrderReport{end, end}, []string{"end"}},
		"cancel reported again":     {[]reconcile.OrderReport{end, again}, []string{"end"}},
		"submitted after a cancel":  {[]reconcile.OrderReport{end, stale}, []string{"end"}},
		"part fill after a cancel":  {[]reconcile.OrderReport{end, filled("late", o, 4, since.Add(time.Minute))}, []string{"end", "late"}},
		"whole fill after a cancel": {[]reconcile.OrderReport{end, filled("late", o, 10, since)}, []string{"end", "late"}},
		"cancel after a whole fill": {[]reconcile.OrderReport{filled("all", o, 10, since), end}, []string{"all"}},
		"a status reported again":   {[]reconcile.OrderReport{stale, end}, []string{"end"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := reconcile.OpenOrders(spyWorking(c.reports...), seen())
			wantKinds(t, r)
			if len(r.Explained) != 1 || !slices.Equal(r.Explained[0].EventIDs, c.ids) {
				t.Errorf("explained %+v, want %q", r.Explained, c.ids)
			}
			wantKinds(t, reconcile.OpenOrders(spyWorking(c.reports...), seen(openSPY())), "changed-order SPY")
		})
	}
	// A fill after an end the anchor already held is still named.
	early := lifecycle("end", o, spyVenue, event.OrderLifecycleStatusCanceled, before)
	r := reconcile.OpenOrders(spyWorking(early, filled("late", o, 4, since)), seen())
	wantKinds(t, r)
	if len(r.Explained) != 1 || !slices.Equal(r.Explained[0].EventIDs, []string{"late"}) {
		t.Errorf("explained %+v, want the late fill", r.Explained)
	}
}

// The owner's clearance ends an acknowledged order (event.OrderReports'
// Clear; ADR 0026, point 5); one IBKR still lists is a difference.
func TestAnOrderTheOwnerClearedIsNotExpected(t *testing.T) {
	fill := filled("fill", released(), 4, since)
	for name, reports := range map[string][]reconcile.OrderReport{
		"cleared":                       {fill, clearance("clear", since)},
		"cleared, its fill redelivered": {fill, clearance("clear", since), fill},
		"clearance delivered twice":     {fill, clearance("clear", since), clearance("clear", since)},
	} {
		t.Run(name, func(t *testing.T) {
			r := reconcile.OpenOrders(spyWorking(reports...), seen())
			wantKinds(t, r)
			if len(r.Explained) != 1 || !slices.Equal(r.Explained[0].EventIDs, []string{"fill", "clear"}) {
				t.Errorf("explained %+v", r.Explained)
			}
			r = reconcile.OpenOrders(spyWorking(reports...), seen(openSPY()))
			wantKinds(t, r, "changed-order SPY")
			if want := (reconcile.AttributeChange{Attribute: "lifecycle state", Expected: "cleared", Observed: "working"}); !slices.Contains(r.Findings[0].Changes, want) {
				t.Errorf("changes %+v", r.Findings[0].Changes)
			}
		})
	}
}

// A cancel the venue confirms after the owner cancelled the order by hand and
// cleared it agrees with the clearance, so it changes nothing.
func TestALifecycleReportAfterAClearanceOfAnAcknowledgedOrderChangesNothing(t *testing.T) {
	o := released()
	for _, status := range []string{event.OrderLifecycleStatusCanceled, event.OrderLifecycleStatusSubmitted} {
		r := reconcile.OpenOrders(spyWorking(clearance("clear", since), lifecycle("later", o, spyVenue, status, since)), seen())
		wantKinds(t, r)
		if len(r.Explained) != 1 || !slices.Equal(r.Explained[0].EventIDs, []string{"clear"}) {
			t.Errorf("%s: explained %+v", status, r.Explained)
		}
	}
}

// A fill after a clearance, or any first word on an order cleared before the
// venue reported it, proves the clearance wrong (ADR 0026, amended
// 2026-10-18): a finding on the instrument, whatever IBKR lists and whatever
// the venue's date on it, since the date does not say whether the anchor
// already took it in.
func TestAReportThatContradictsAClearanceIsAFinding(t *testing.T) {
	o := released()
	ack := lifecycle("ack", o, spyVenue, event.OrderLifecycleStatusSubmitted, before)
	for name, c := range map[string]struct {
		before []reconcile.OrderReport
		report func(time.Time) reconcile.OrderReport
	}{
		"part fill":            {[]reconcile.OrderReport{ack}, func(at time.Time) reconcile.OrderReport { return filled("later", o, 4, at) }},
		"whole fill":           {[]reconcile.OrderReport{ack}, func(at time.Time) reconcile.OrderReport { return filled("later", o, 10, at) }},
		"fill, never reported": {nil, func(at time.Time) reconcile.OrderReport { return filled("later", o, 4, at) }},
		"first acknowledgement": {nil, func(at time.Time) reconcile.OrderReport {
			return lifecycle("later", o, spyVenue, event.OrderLifecycleStatusSubmitted, at)
		}},
		"first word a cancel": {nil, func(at time.Time) reconcile.OrderReport {
			return lifecycle("later", o, spyVenue, event.OrderLifecycleStatusCanceled, at)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			with := func(cleared, later time.Time) reconcile.JournalledOrders {
				return reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt, Orders: []reconcile.JournalledOrder{
					journalled(o, slices.Concat(c.before, []reconcile.OrderReport{clearance("clear", cleared), c.report(later)})...),
				}}
			}
			r := reconcile.OpenOrders(with(since, since), seen())
			wantKinds(t, r, "cleared-order-reported SPY")
			if f := r.Findings[0]; f.ClientOrderID != spyOrder || !strings.Contains(f.Detail, `journalled event(s) "later" after the clearance prove it wrong`) || len(r.Explained) != 0 {
				t.Errorf("finding %+v, explained %+v", f, r.Explained)
			}
			both := kinds(reconcile.OpenOrders(with(since, since), seen(openSPY())))
			slices.Sort(both)
			if !slices.Equal(both, []string{"changed-order SPY", "cleared-order-reported SPY"}) {
				t.Errorf("findings %q with the order still listed", both)
			}
			// Dated before the clearance and the anchor, and journalled after
			// the clearance: its report was delayed.
			delayed := reconcile.OpenOrders(with(before.Add(2*time.Minute), before.Add(time.Minute)), seen())
			wantKinds(t, delayed, "cleared-order-reported SPY")
			if len(delayed.Explained) != 0 {
				t.Errorf("explained %+v beside a difference", delayed.Explained)
			}
		})
	}
}

// The first venue order ID stands, as in the risk gate (risklimit's
// learnVenue); a row under a later one is a finding on the instrument.
func TestTheFirstVenueOrderIDStands(t *testing.T) {
	again := lifecycle("again", released(), "venue-2", event.OrderLifecycleStatusSubmitted, since)
	wantKinds(t, reconcile.OpenOrders(spyWorking(again), seen(openSPY())))
	wantKinds(t, reconcile.OpenOrders(spyWorking(again), seen(openSPY(func(o *reconcile.OpenOrder) { o.BrokerOrderID = "venue-2" }))), "changed-order SPY")
	wantKinds(t, reconcile.OpenOrders(spyWorking(again), seen(openSPY(func(o *reconcile.OpenOrder) { o.BrokerOrderID, o.ClientOrderID = "venue-2", "" }))),
		"unknown-order SPY", "missing-order SPY")
}

// Evidence that conflicts between two orders, or two rows, is unverifiable
// for the same reasons in whatever order it is listed.
func TestConflictsDoNotDependOnTheOrderOfTheInputs(t *testing.T) {
	spy := released()
	tlt := released(func(o *event.OrderReleasedPayload) { o.ClientOrderID, o.InstrumentID = "order-tlt", "TLT" })
	other := filled("other", tlt, 1, since)
	other.Fill.FillID = "exec:f"
	for name, c := range map[string]struct {
		spyReport, tltReport reconcile.OrderReport
		venue, want          string
	}{
		"one fill under two orders":   {filled("f", spy, 1, since), filled("f", spy, 1, since), "venue-tlt", "it fills order order-spy and describes no order order-tlt"},
		"one fill id, two executions": {filled("f", spy, 1, since), other, "venue-tlt", "it reuses fill id exec:f"},
		"one venue id":                {filled("f", spy, 1, since), filled("g", tlt, 1, since), spyVenue, "journalled orders order-spy and order-tlt share"},
	} {
		t.Run(name, func(t *testing.T) {
			j := reconcile.JournalledOrders{AccountID: "ira", AnchorReadAt: closeAt, Orders: []reconcile.JournalledOrder{
				journalled(spy, lifecycle("ack", spy, spyVenue, event.OrderLifecycleStatusSubmitted, before), c.spyReport),
				journalled(tlt, lifecycle("ack-tlt", tlt, c.venue, event.OrderLifecycleStatusSubmitted, before), c.tltReport),
			}}
			// Two rows of one order as well: the rows' order counts for nothing either.
			obs := seen(openSPY(), openSPY(func(o *reconcile.OpenOrder) { o.BrokerOrderID = "venue-2" }))
			first := reconcile.OpenOrders(j, obs)
			if !strings.Contains(strings.Join(first.Unverifiable, "\n"), c.want) {
				t.Fatalf("unverifiable %q, want %q", first.Unverifiable, c.want)
			}
			slices.Reverse(j.Orders)
			slices.Reverse(obs.Orders)
			if second := reconcile.OpenOrders(j, obs); !reflect.DeepEqual(first, second) {
				t.Errorf("the order of the inputs changed the result:\n%+v\n%+v", first, second)
			}
		})
	}
}

// A report dated the anchor's own second is after it, so it explains.
func TestAReportOfTheAnchorsOwnSecondExplains(t *testing.T) {
	r := reconcile.OpenOrders(spyWorking(lifecycle("end", released(), spyVenue, event.OrderLifecycleStatusCanceled, closeAt)), seen())
	wantKinds(t, r)
	if len(r.Explained) != 1 || !slices.Equal(r.Explained[0].EventIDs, []string{"end"}) {
		t.Errorf("explained %+v, want the report of the anchor's second", r.Explained)
	}
}
