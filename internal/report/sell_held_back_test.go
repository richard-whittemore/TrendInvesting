package report_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// iraSkip journals month m's skipped sell of 100 HHH, an exit, for reason.
func iraSkip(s *stream, m int, reason string) {
	p := event.OrderSkippedPayload{AccountID: iraInstance, Tag: "targets", ClientOrderID: "tw-skip-" + monthEnd(m).Format("01"), InstrumentID: "HHH",
		Side: event.OrderSideSell, Phase: event.OrderSideSell, Reason: reason, Shares: 100, NetLiquidation: 10000, HeldQuantity: 100, ReferencePrice: 20}
	if reason == event.OrderSkippedBelowOneShare {
		p.Shares, p.TargetWeight = 0.4, 0.1
	}
	s.add(event.OrderSkippedEventType, event.OrderSkippedSchemaVersion, "skip:"+p.ClientOrderID, monthEnd(m), p)
}

// iraPlan journals a planned sell of quantity of 100 HHH held at a $20 close
// in a $10,000 account, toward target.
func iraPlan(s *stream, quantity int64, target float64, scale int64) {
	p := event.OrderPlannedPayload{AccountID: iraInstance, Tag: "targets", ClientOrderID: "tw-plan", InstrumentID: "HHH",
		Side: event.OrderSideSell, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit, Quantity: quantity, LimitPrice: 19,
		TargetWeight: target, NetLiquidation: 10000, HeldQuantity: 100, ReferencePrice: 20, PriceBand: 0.05}
	if scale != 0 {
		p.QuantityScale, p.FractionalIncrement, p.HeldQuantity = scale, "0.0001", 100*scale
	}
	s.add(event.OrderPlannedEventType, p.SchemaVersion(), "plan", monthEnd(2), p)
}

func heldBack(t *testing.T, s *stream) []report.Alert {
	t.Helper()
	return ofKind(alertsOf(t, s), report.KindSellHeldBack)
}

// TestASellHeldBackByWorkingSellsPages: an IRA exit or reduction skipped or
// cut because its shares are counted as already being sold pages, naming the
// holding, the shares counted, what to check at IBKR and what releases the
// count: a fresh run (ADR 0026, point 2.5, clarified 2026-12-15).
func TestASellHeldBackByWorkingSellsPages(t *testing.T) {
	for name, c := range map[string]struct {
		journal func(s *stream)
		want    []string
	}{
		"exit skipped":      {func(s *stream) { iraSkip(s, 2, event.OrderSkippedHeldByWorkingSells) }, []string{"100 of its 100 shares", "Nothing more was sold"}},
		"exit cut":          {func(s *stream) { iraPlan(s, 70, 0, 0) }, []string{"30 of its 100 shares", "Only 70 shares"}},
		"reduction cut":     {func(s *stream) { iraPlan(s, 20, 0.1, 0) }, []string{"80 of its 100 shares", "Only 20 shares"}},
		"fractional cut":    {func(s *stream) { iraPlan(s, 695000, 0, event.FractionalQuantityScale) }, []string{"30.5 of its 100 shares", "Only 69.5 shares"}},
		"fractional reduce": {func(s *stream) { iraPlan(s, 205000, 0.1, event.FractionalQuantityScale) }, []string{"79.5 of its 100 shares", "Only 20.5 shares"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newIRAStream(t)
			c.journal(s)
			got := heldBack(t, s)
			if len(got) != 1 {
				t.Fatalf("pages = %+v, want one", got)
			}
			a := got[0]
			if a.Severity != report.Urgent || !a.Repeat || a.Class(false) != report.CapitalSafety {
				t.Errorf("page = %+v, want an urgent capital-safety page that repeats until acknowledged", a)
			}
			text := a.Title + "\n" + a.Body
			for _, want := range append(c.want, "HHH", "Check IBKR", "if the sell ended, start a fresh run to release it", "buys go ahead", "ti-adapter@"+iraInstance, a.Key) {
				if !strings.Contains(text, want) {
					t.Errorf("the page does not say %q:\n%s", want, text)
				}
			}
			if strings.Contains(text, "rebalance-cleared does not") || strings.Contains(a.Body+report.WhatToDo(a.Title), "another rebalance-cleared") {
				t.Errorf("the remedy names a clearance:\n%s", text)
			}
			if strings.Contains(strings.ToLower(text), "boost") {
				t.Errorf("the page names Boost:\n%s", text)
			}
			if report.WhatToDo(a.Title) == report.WhatToDo("no such title") {
				t.Errorf("no short instruction for %q", a.Title)
			}
		})
	}
}

// TestASellNotHeldBackPagesNothing: a sell planned at its full size, one
// skipped for rounding and a Boost run page nothing.
func TestASellNotHeldBackPagesNothing(t *testing.T) {
	for name, journal := range map[string]func(s *stream){
		"whole exit":           func(s *stream) { iraPlan(s, 100, 0, 0) },
		"whole reduction":      func(s *stream) { iraPlan(s, 50, 0.1, 0) },
		"fractional exit":      func(s *stream) { iraPlan(s, 1000000, 0, event.FractionalQuantityScale) },
		"fractional reduction": func(s *stream) { iraPlan(s, 500000, 0.1, event.FractionalQuantityScale) },
		"below one share":      func(s *stream) { iraSkip(s, 2, event.OrderSkippedBelowOneShare) },
	} {
		s := newIRAStream(t)
		journal(s)
		if got := heldBack(t, s); len(got) != 0 {
			t.Errorf("%s: paged %+v", name, got)
		}
	}
	boost := newStream(t)
	boost.skipped(1, "tw-1", event.OrderSideSell, event.OrderSkippedHeldByWorkingSells, 3)
	if got := heldBack(t, boost); len(got) != 0 {
		t.Errorf("a Boost run paged %+v", got)
	}
}

// TestASellHeldBackPagesPerMonthUntilAcknowledged: one incident per month's
// order, a re-recorded skip included, each repeated until its own
// acknowledgement; a channel that starts with no state is told of the open
// one and not of the acknowledged one (ADR 0019, "Alerting").
func TestASellHeldBackPagesPerMonthUntilAcknowledged(t *testing.T) {
	s := newIRAStream(t)
	iraSkip(s, 2, event.OrderSkippedHeldByWorkingSells)
	iraSkip(s, 2, event.OrderSkippedHeldByWorkingSells)
	iraSkip(s, 3, event.OrderSkippedHeldByWorkingSells)
	got := heldBack(t, s)
	if len(got) != 2 || got[0].Key == got[1].Key {
		t.Fatalf("pages = %+v, want one per month", got)
	}
	s.ack("ack", event.AlertAcknowledgedSchemaVersion, event.AlertAcknowledgedPayload{
		AccountID: iraInstance, AlertKey: got[0].Key, AcknowledgedBy: "owner", AcknowledgedAt: monthEnd(3).Add(time.Minute),
	})
	got = heldBack(t, s)
	if !got[0].Acknowledged || got[1].Acknowledged {
		t.Errorf("acknowledged = %t and %t, want the first month's only", got[0].Acknowledged, got[1].Acknowledged)
	}
	if !report.Due(got[1], true, monthEnd(3), monthEnd(3).Add(time.Hour), time.Minute) {
		t.Error("the unacknowledged page does not repeat")
	}
	start, ok, err := report.StateAtStartAlert(s.out, alertsOf(t, s))
	if err != nil || !ok {
		t.Fatalf("no state for a channel that starts with none: %v", err)
	}
	if !strings.Contains(start.Body, "1 open alert(s)") || !strings.Contains(start.Body, got[1].Title) {
		t.Errorf("the state at start does not name the one open page:\n%s", start.Body)
	}
}

// TestASellHeldBackIsNeverHeldByAWindow: the page is capital safety, named in
// NeverHeld so no later edit to the held list can hold it.
func TestASellHeldBackIsNeverHeldByAWindow(t *testing.T) {
	if !slices.Contains(report.NeverHeld, report.KindSellHeldBack) {
		t.Errorf("%s is not in NeverHeld", report.KindSellHeldBack)
	}
}

// TestAnUnreadableSkippedTradeRefusesTheAlerts: a skip is a decision, so one
// this build cannot read is an error, never a page left out (ADR 0015).
func TestAnUnreadableSkippedTradeRefusesTheAlerts(t *testing.T) {
	s := newIRAStream(t)
	iraSkip(s, 2, event.OrderSkippedHeldByWorkingSells)
	s.out[len(s.out)-1].Payload = []byte(`{`)
	if _, err := report.Alerts(s.out, iraInstance); err == nil {
		t.Fatal("Alerts accepted a corrupt skipped trade")
	}
}
