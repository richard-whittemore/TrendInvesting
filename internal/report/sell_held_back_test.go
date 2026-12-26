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
			for _, want := range append(c.want, "HHH", "Check IBKR", "if the sell ended, start a fresh run to release it", "buys go ahead", "ti-adapter@"+iraInstance, a.Key,
				"check executions and the actual position", "'Selling by hand safely', step 5", "neither is a number to sell", "never more than IBKR shows held now") {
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

// approveHeldBack journals a fresh run's approval carrying in in force, or
// none when in is nil: the owner cleared the incident, or there was none.
// The run records its acceptance after it (acceptApproval) only when it is
// the log's second record: the engine refuses an approval anywhere else and
// records no acceptance of it (ADR 0027, amended 2026-10-17, note of
// 2026-10-28).
func approveHeldBack(s *stream, n int, in *event.IncidentInForce) {
	s.add(event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", day(n), event.OperatorRunApprovedPayload{
		AccountID: iraInstance, PreviousLog: "run-0.log", PreviousLogFinalHash: "sha256:" + strings.Repeat("0", 64),
		ApprovedBy: "owner", ApprovedAt: day(n), Momentum: &event.MomentumStateInForce{}, IncidentInForce: in,
	})
	if len(s.out) == 2 {
		s.acceptApproval(day(n))
	}
}

// TestASellHeldBackNamesTheIncidentInForce: the gate refuses every order
// while Halted and an instrument's sells while Degraded on it, and a fresh
// run carries the incident in force unless its approval clears it (ADR 0019,
// amended 2026-09-24), and the engine applies only an approval recorded as
// the log's second record (ADR 0027, amended 2026-10-17), so a misplaced
// one clears nothing. While one freezes the holding the page says to
// clear it first. Degraded elsewhere refuses only buys and the frozen
// instruments' orders, so the fresh run alone still releases the sell, which
// then goes only sized from a readable broker snapshot. The
// state named is the one at the journal's end, whether the incident came
// before or after the held-back sell, and the key and title never change
// with it.
func TestASellHeldBackNamesTheIncidentInForce(t *testing.T) {
	skip := func(s *stream) { iraSkip(s, 2, event.OrderSkippedHeldByWorkingSells) }
	state := func(state string, scope ...string) func(*stream) {
		return func(s *stream) { s.engineState(1, state, event.EngineStateReasonRiskLimitBreached, scope...) }
	}
	carried := func(in event.IncidentInForce) func(*stream) {
		in.IncidentID, in.SaleAttempted = "engine-state:0", new(false)
		return func(s *stream) { approveHeldBack(s, 1, &in) }
	}
	cleared := func(s *stream) { approveHeldBack(s, 2, nil) }
	degraded, halted := event.EngineStateDegraded, event.EngineStateHalted
	order := []string{"tw-other"}
	const (
		first     = "Clear that incident first"
		carries   = "carries it in force"
		clears    = "-clear-incident"
		elsewhere = "does not freeze HHH"
		goAhead   = "the month's other sells and its buys go ahead"
		sized     = "only when IBKR's latest snapshot, its holdings and open orders both readable, sizes it"
	)
	frozen, free := []string{first, carries, clears, "docs/runbooks/halted-account.md"}, []string{elsewhere, "refuses every buy", "start a fresh run to release it", sized}
	for name, c := range map[string]struct {
		journal    []func(*stream)
		want, deny []string
	}{
		"degraded on it before":       {[]func(*stream){state(degraded, "HHH"), skip}, append(frozen, "Degraded on instruments [HHH]"), []string{elsewhere, goAhead}},
		"degraded on it after":        {[]func(*stream){skip, state(degraded, "HHH")}, append(frozen, "Degraded on instruments [HHH]"), []string{elsewhere, goAhead}},
		"degraded elsewhere before":   {[]func(*stream){state(degraded, "OTHER"), skip}, append(free, "Degraded on instruments [OTHER]"), []string{first, goAhead}},
		"degraded elsewhere after":    {[]func(*stream){skip, state(degraded, "OTHER")}, append(free, "Degraded on instruments [OTHER]"), []string{first, goAhead}},
		"halted before":               {[]func(*stream){state(halted), skip}, append(frozen, "Halted", "refuses every order"), []string{elsewhere, goAhead}},
		"halted after":                {[]func(*stream){skip, state(halted)}, append(frozen, "Halted", "refuses every order"), []string{elsewhere, goAhead}},
		"widened to it":               {[]func(*stream){state(degraded, "OTHER"), skip, state(degraded, "HHH", "OTHER")}, frozen, []string{elsewhere, goAhead}},
		"a misplaced clearing after":  {[]func(*stream){state(halted), skip, cleared}, append(frozen, "Halted", "refuses every order"), []string{elsewhere, goAhead}},
		"a misplaced clearing before": {[]func(*stream){state(degraded, "HHH"), cleared, skip}, append(frozen, "Degraded on instruments [HHH]"), []string{elsewhere, goAhead}},
		"carried on it":               {[]func(*stream){carried(event.IncidentInForce{State: degraded, ScopeInstrumentIDs: []string{"HHH"}}), skip}, frozen, []string{elsewhere}},
		"carried, halted":             {[]func(*stream){carried(event.IncidentInForce{State: halted}), skip}, frozen, []string{elsewhere}},
		"carried, cash only":          {[]func(*stream){carried(event.IncidentInForce{State: degraded, ScopeCashComponents: []string{"cash"}}), skip}, free, []string{first}},
		"carried, its own order":      {[]func(*stream){carried(event.IncidentInForce{State: degraded, ScopeOrderIDs: order, ScopeOrderInstruments: []event.OrderInstrument{{OrderID: order[0], InstrumentID: "HHH"}}}), skip}, frozen, []string{elsewhere}},
		"carried, another's order":    {[]func(*stream){carried(event.IncidentInForce{State: degraded, ScopeOrderIDs: order, ScopeOrderInstruments: []event.OrderInstrument{{OrderID: order[0], InstrumentID: "OTHER"}}}), skip}, free, []string{first}},
		"carried, order on none":      {[]func(*stream){carried(event.IncidentInForce{State: degraded, ScopeOrderIDs: order}), skip}, frozen, []string{elsewhere}},
		"carried, its orders unknown": {[]func(*stream){carried(event.IncidentInForce{State: degraded, ScopeInstrumentIDs: []string{"OTHER"}, OrdersUnknown: true}), skip}, frozen, []string{elsewhere}},
		"carried by an older approval": {[]func(*stream){func(s *stream) {
			s.approveIncident(1, "approval", degraded, []string{"OTHER"}, nil)
		}, skip}, append(frozen, "treat"), []string{elsewhere}},
	} {
		t.Run(name, func(t *testing.T) {
			normal, s := newIRAStream(t), newIRAStream(t)
			skip(normal)
			for _, journal := range c.journal {
				journal(s)
			}
			got, plain := heldBack(t, s), heldBack(t, normal)
			if len(got) != 1 || len(plain) != 1 {
				t.Fatalf("pages = %+v, want one", got)
			}
			if got[0].Key != plain[0].Key || got[0].Title != plain[0].Title {
				t.Errorf("key %q, title %q: want them unchanged by the state, %q and %q", got[0].Key, got[0].Title, plain[0].Key, plain[0].Title)
			}
			for _, want := range c.want {
				if !strings.Contains(got[0].Body, want) {
					t.Errorf("the page does not say %q:\n%s", want, got[0].Body)
				}
			}
			for _, deny := range c.deny {
				if strings.Contains(got[0].Body, deny) {
					t.Errorf("the page says %q:\n%s", deny, got[0].Body)
				}
			}
		})
	}
}

// TestASellHeldBackShortInstructionPutsTheIncidentFirst: the phone's one
// sentence cannot see the engine's state, so after the opener that sends to
// every alert first (alerts-and-dashboard.md, "Pushover details") it names
// the incident before the fresh run, as does the page sent while the engine
// is Normal, for an incident raised after it was read (ADR 0019, amended
// 2026-09-24).
func TestASellHeldBackShortInstructionPutsTheIncidentFirst(t *testing.T) {
	s := newIRAStream(t)
	iraSkip(s, 2, event.OrderSkippedHeldByWorkingSells)
	a := heldBack(t, s)[0]
	do := report.WhatToDo(a.Title)
	opener, own, found := strings.Cut(do, "; otherwise ")
	if !found || !strings.HasPrefix(opener, "Read this alert and every other alert first") {
		t.Errorf("the short instruction does not open by sending to every alert: %q", do)
	}
	incident, fresh := strings.Index(own, "if the engine is Halted, or Degraded on it, clear that incident first"), strings.Index(own, "start a fresh run")
	if incident != 0 || fresh <= incident {
		t.Errorf("the short instruction does not put the incident first: %q", do)
	}
	if !strings.Contains(a.Body, "If the engine is Halted, or Degraded on HHH, by then") {
		t.Errorf("the page does not cover a later incident:\n%s", a.Body)
	}
}
