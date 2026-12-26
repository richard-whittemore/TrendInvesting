package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// heldSale is the synthetic sale the logs of these tests release.
func heldSale() event.OrderReleasedPayload {
	return event.OrderReleasedPayload{AccountID: "joint", ClientOrderID: "tw-sale-1", Tag: "margin-alarm:joint:broker:1", InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95, Mode: event.TradingModePaper, Send: true,
		PlanID: "planned:1", Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100}}
}

// saleFill is an execution of shares of o, reported under fill ID id.
func saleFill(t *testing.T, o event.OrderReleasedPayload, id string, shares int64) event.Envelope {
	return event.Envelope{ID: id, Type: event.FillEventType, SchemaVersion: event.FillTargetWeightVersion, Payload: encoded(t,
		event.TargetWeightFillPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: id, InstrumentID: o.InstrumentID,
			Side: o.Side, Quantity: shares, Price: 100, FilledAt: saleClock(2)})}
}

// saleStatus is IBKR's status of o as still working, with change made to it.
func saleStatus(t *testing.T, o event.OrderReleasedPayload, id string, change func(*event.LimitOrderLifecyclePayload)) event.Envelope {
	p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-1", InstrumentID: o.InstrumentID,
		Side: o.Side, Status: event.OrderLifecycleStatusSubmitted, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: saleClock(3)}
	if change != nil {
		change(&p)
	}
	return event.Envelope{ID: id, Type: event.OrderLifecycleEventType, SchemaVersion: event.OrderLifecycleLimitVersion, Payload: encoded(t, p)}
}

// endedLog writes at path the log of a run of strategy that its first-run
// approval started, that recorded decisions and then each of inputs.
func endedLog(t *testing.T, path, strategy string, decisions []event.Envelope, inputs ...event.Envelope) {
	t.Helper()
	endedLogReleasing(t, path, strategy, decisions, nil, inputs...)
}

// endedLogReleasing is endedLog, with the decision later holds under an
// input's ID recorded as that input's.
func endedLogReleasing(t *testing.T, path, strategy string, decisions []event.Envelope, later map[string]event.Envelope, inputs ...event.Envelope) {
	t.Helper()
	started := filepath.Join(t.TempDir(), "started.log")
	approvalOnlyLog(t, started, strategy)
	file, err := os.Open(started)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	recovery, err := journal.RecoverLog(file)
	if err != nil {
		t.Fatal(err)
	}
	sequence := uint64(0)
	stamp := func(kind string, e event.Envelope) journal.Entry {
		if kind == journal.KindInput {
			sequence++
		}
		e.EnvelopeVersion, e.EventTime, e.RecordedAt, e.Sequence = event.CurrentEnvelopeVersion, saleClock(0), saleClock(0), sequence
		e.Source, e.StrategyVersion, e.ConfigurationHash, e.PayloadHash = testSource(e.Type), runVersion(strategy), recovery.Header.ConfigurationHash, event.HashPayload(e.Payload)
		return journal.Entry{Kind: kind, Envelope: e}
	}
	var groups [][]journal.Entry
	add := func(kind string, e event.Envelope) {
		entry := stamp(kind, e)
		if kind == journal.KindInput {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], entry)
	}
	for _, entry := range recovery.Entries {
		add(entry.Kind, entry.Envelope)
	}
	add(journal.KindInput, event.Envelope{ID: "session:1", Type: event.SessionClosedEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})})
	for i, d := range decisions {
		add(journal.KindDecision, d)
		groups[len(groups)-1][i+1].Envelope.Sequence = uint64(i + 1)
	}
	for _, input := range inputs {
		add(journal.KindInput, input)
		if d, ok := later[input.ID]; ok {
			add(journal.KindDecision, d)
			groups[len(groups)-1][1].Envelope.Sequence = 1
		}
	}
	writeGroups(t, path, recovery.Header.ConfigurationHash, groups)
}

// releasedOrder is the decision that released o.
func releasedOrder(t *testing.T, o event.OrderReleasedPayload) event.Envelope {
	return event.Envelope{ID: "released:" + o.ClientOrderID, Type: event.OrderReleasedEventType, SchemaVersion: o.SchemaVersion(), Payload: encoded(t, o)}
}

// monthDecision is the synthetic decision of the rebalance that released o,
// as an IRA's engine records one.
func monthDecision(t *testing.T, o event.OrderReleasedPayload) event.Envelope {
	return event.Envelope{ID: o.Tag, Type: event.TargetsDecidedEventType, SchemaVersion: event.TargetsDecidedSchemaVersion, Payload: encoded(t, event.TargetsDecidedPayload{
		AccountID: o.AccountID, StrategyID: event.TargetWeightStrategyMomentum, DecisionTime: saleClock(0), SessionPeriodEnd: saleClock(0),
		Outcome:  event.TargetsOutcomeDecided,
		Targets:  []event.TargetWeight{{InstrumentID: o.InstrumentID, Weight: 0.5, Shares: []event.SleeveShare{{Sleeve: "momentum", Weight: 0.5}}}},
		Momentum: event.MomentumFigures{CloseSession: "2026-10-16", TrendInstrument: "SPY", TrendCloses: 300, TrendClose: 110, TrendMean: 100},
		Glide:    event.GlideFigures{RebalanceSession: "2026-10-19", AgeMonths: 30 * 12}})}
}

// haltedState is the decision that opened an incident, the account Halted.
func haltedState(t *testing.T) event.Envelope {
	return event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
}

// TestAFreshRunIsNotApprovedBlindToARefusedSale: a report from IBKR the
// engine refused moves nothing in its log, so a fresh run that took the last
// close as its book could sell the same shares again. `operator approve`
// therefore writes nothing until the owner states the book, and then
// approves with the report still named (docs/manual/operator.md, "A refused
// report on a sale"; ADR 0026, point 6). What it cannot tell from a sale it
// holds back the same way. A buy, a report the engine read, and a plain late
// status of a sale whose every share the log counts need no book.
func TestAFreshRunIsNotApprovedBlindToARefusedSale(t *testing.T) {
	const boost, ira = event.TargetWeightStrategyBoost, event.TargetWeightStrategyMomentum
	sale, buy := heldSale(), heldSale()
	buy.ClientOrderID, buy.Side = "tw-buy-1", event.OrderSideBuy
	unread := func(e event.Envelope) event.Envelope { e.SchemaVersion = 99; return e }
	unreleased := sale
	unreleased.ClientOrderID = "tw-sale-9"
	cutShort, spaced := sale, sale
	cutShort.ClientOrderID, spaced.ClientOrderID = "tw-sale-", "tw-sale-1 "
	canceled := func(p *event.LimitOrderLifecyclePayload) {
		p.Status, p.Message = event.OrderLifecycleStatusCanceled, "canceled"
	}
	whole := saleFill(t, sale, "e1", 20)
	for name, c := range map[string]struct {
		strategy string
		inputs   []event.Envelope
		refused  string // the report the refusal names, empty for an approval without a book
		warned   bool   // whether that approval prints CHECK IBKR FIRST
	}{
		"a fill past the sale's shares":                      {boost, []event.Envelope{saleFill(t, sale, "e1", 21)}, "sale tw-sale-1 (20 SPY): execution.fill e1, refused: ", true},
		"a fill past an IRA sale's shares":                   {ira, []event.Envelope{saleFill(t, sale, "e1", 21)}, "sale tw-sale-1 (20 SPY): execution.fill e1, refused: ", true},
		"a status of the sale that disagrees with it":        {boost, []event.Envelope{saleStatus(t, sale, "s1", func(p *event.LimitOrderLifecyclePayload) { p.Quantity = 21 })}, "sale tw-sale-1 (20 SPY): execution.order.lifecycle s1, refused: ", true},
		"a status of the sale at an unknown version":         {boost, []event.Envelope{unread(saleStatus(t, sale, "s1", nil))}, "sale tw-sale-1 (20 SPY): execution.order.lifecycle s1, refused: ", true},
		"an order the log did not release":                   {boost, []event.Envelope{unread(saleFill(t, unreleased, "e1", 20))}, `order "tw-sale-9", which the log did not release before the report and which may be a sale: execution.fill e1, refused: `, true},
		"a fill whose order ID is cut short":                 {boost, []event.Envelope{saleFill(t, cutShort, "e1", 20)}, `order "tw-sale-", which the log did not release before the report and which may be a sale: execution.fill e1, refused: `, true},
		"an IRA's fill whose order ID is cut short":          {ira, []event.Envelope{saleFill(t, cutShort, "e1", 20)}, `order "tw-sale-", which the log did not release before the report and which may be a sale: execution.fill e1, refused: `, true},
		"a status whose order ID has a stray space":          {boost, []event.Envelope{saleStatus(t, spaced, "s1", nil)}, `order "tw-sale-1 ", which the log did not release before the report and which may be a sale: execution.order.lifecycle s1, refused: `, true},
		"an IRA's status whose order ID has a stray space":   {ira, []event.Envelope{saleStatus(t, spaced, "s1", nil)}, `order "tw-sale-1 ", which the log did not release before the report and which may be a sale: execution.order.lifecycle s1, refused: `, true},
		"a cut-short fill after the whole fill":              {boost, []event.Envelope{whole, saleFill(t, cutShort, "e2", 20)}, `order "tw-sale-", which the log did not release before the report and which may be a sale: execution.fill e2, refused: `, true},
		"an order the report does not name":                  {boost, []event.Envelope{{ID: "e1", Type: event.FillEventType, SchemaVersion: 99, Payload: encoded(t, map[string]int{"order": 7})}}, "an order the report does not name, which may be a sale: execution.fill e1, refused: ", true},
		"a cancel after the whole fill":                      {ira, []event.Envelope{whole, saleStatus(t, sale, "late", canceled)}, "sale tw-sale-1 (20 SPY): execution.order.lifecycle late, refused: ", true},
		"another fill after the whole fill":                  {ira, []event.Envelope{whole, saleFill(t, sale, "e2", 1)}, "sale tw-sale-1 (20 SPY): execution.fill e2, refused: ", true},
		"the first status after the whole fill":              {ira, []event.Envelope{whole, saleStatus(t, sale, "late", nil)}, "", true},
		"a repeated status after the whole fill":             {ira, []event.Envelope{saleStatus(t, sale, "ack", nil), whole, saleStatus(t, sale, "again", nil)}, "", false},
		"a fill the engine read":                             {boost, []event.Envelope{whole}, "", false},
		"a fill past a buy's shares":                         {boost, []event.Envelope{saleFill(t, buy, "e1", 21)}, "", false},
		"a status of a buy at an unknown version, in an IRA": {ira, []event.Envelope{unread(saleStatus(t, buy, "s1", nil))}, "", false},
		"a report on a buy's ID that gives no side":          {boost, []event.Envelope{{ID: "e1", Type: event.FillEventType, SchemaVersion: 99, Payload: encoded(t, map[string]string{"client_order_id": buy.ClientOrderID})}}, "order tw-buy-1 (20 SPY), released as a buy, which the report does not call a buy: execution.fill e1, refused: ", true},
		"a report on a buy's ID that spells its side SELL":   {ira, []event.Envelope{{ID: "e1", Type: event.FillEventType, SchemaVersion: 99, Payload: encoded(t, map[string]string{"client_order_id": buy.ClientOrderID, "side": "SELL"})}}, "order tw-buy-1 (20 SPY), released as a buy, which the report does not call a buy: execution.fill e1, refused: ", true},
		"no report": {boost, nil, "", false},
	} {
		for _, incident := range []bool{false, true} {
			ending := "normal"
			decisions := []event.Envelope{releasedOrder(t, sale), releasedOrder(t, buy)}
			if c.strategy == ira {
				decisions = append([]event.Envelope{monthDecision(t, sale)}, decisions...)
			}
			if incident {
				ending, decisions = "incident", append(decisions, haltedState(t))
			}
			t.Run(name+"/"+ending, func(t *testing.T) {
				dir := t.TempDir()
				path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
				endedLog(t, path, c.strategy, decisions, c.inputs...)
				approve := func(more ...string) (string, error) {
					return invoke(t, append([]string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at}, more...)...)
				}
				said, err := approve()
				if c.refused == "" {
					if err != nil {
						t.Fatalf("refused, want it approved with no stated book: %v", err)
					}
					if got := strings.Contains(said, "CHECK IBKR FIRST"); got != c.warned {
						t.Errorf("printed %q, want CHECK IBKR FIRST in it: %t", said, c.warned)
					}
					if _, err := os.Stat(out); err != nil {
						t.Error(err)
					}
					return
				}
				if err == nil {
					t.Fatalf("approved with no stated book, want it refused; printed %q", said)
				}
				for _, want := range []string{"operator: no approval is written without a stated book: run-1.log ", "CHECK IBKR FIRST", c.refused,
					"cancel what is still working", "wait until IBKR shows it filled or cancelled, and only then read the holdings and cash",
					"whether or not it sold anything", "-positions SYM=shares,... (empty when none) -cash <TotalCashValue> -currency USD",
					"fraction of a share", "don't round it: stop and raise it", `docs/manual/operator.md, "A refused report on a sale"`} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("refusal %q does not contain %q", err, want)
					}
				}
				left, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if said != "" || len(left) != 1 {
					t.Errorf("printed %q and left %v, want nothing printed as approved and only the log", said, left)
				}
				// What the refusal says to do is accepted, with the same -out.
				for _, positions := range []string{"SPY=40", ""} {
					_ = os.Remove(out)
					said, err := approve("-positions", positions, "-cash", "-250.5", "-currency", "USD")
					if err != nil {
						t.Fatalf("-positions %q: %v", positions, err)
					}
					for _, want := range []string{"CHECK IBKR FIRST", c.refused, "the book you stated must be the one after that"} {
						if !strings.Contains(said, want) {
							t.Errorf("printed %q, want %q in it", said, want)
						}
					}
					raw, err := os.ReadFile(out)
					if err != nil {
						t.Fatal(err)
					}
					p, err := event.DecodeOperatorRunApproved(raw)
					if err != nil {
						t.Fatal(err)
					}
					if p.StartingBook == nil || p.StartingBook.TotalCash != -250.5 || (len(p.StartingBook.Positions) == 0) != (positions == "") ||
						(p.IncidentInForce != nil) != incident {
						t.Errorf("-positions %q: approval %s", positions, raw)
					}
				}
			})
		}
	}
}

// TestAnUnmatchedReportWithNoSaleBeforeItNeedsNoBook: a report the build
// reads whose order ID matches no released order may be about any order
// released before it (ADR 0026, point 2, clarified 2026-12-16), so when no
// sale was, it hides none and the approval needs no stated book.
func TestAnUnmatchedReportWithNoSaleBeforeItNeedsNoBook(t *testing.T) {
	buy, earlier := heldSale(), heldSale()
	buy.ClientOrderID, buy.Side = "tw-buy-1", event.OrderSideBuy
	earlier.ClientOrderID = "tw-earlier-run"
	for name, decisions := range map[string][]event.Envelope{"no order released": nil, "only a buy released": {releasedOrder(t, buy)}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
			endedLog(t, path, event.TargetWeightStrategyBoost, decisions, saleFill(t, earlier, "e1", 20))
			said, err := invoke(t, "approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
			if err != nil || strings.Contains(said, "CHECK IBKR FIRST") {
				t.Errorf("printed %q, %v; want it approved with nothing to check", said, err)
			}
		})
	}
}

// TestAReportIsMatchedOnlyToOrdersReleasedBeforeIt: a report that matched no
// order when it arrived may be about the sale released before it, even when
// the log releases an order under its ID afterwards, as a buy or as a sale
// (ADR 0026, point 2, clarified 2026-12-16): it is named, never counted as a
// fill or status of that later order, and needs a stated book.
func TestAReportIsMatchedOnlyToOrdersReleasedBeforeIt(t *testing.T) {
	sale := heldSale()
	for _, side := range []string{event.OrderSideBuy, event.OrderSideSell} {
		later := heldSale()
		later.ClientOrderID, later.Side = "tw-later-1", side
		for kind, early := range map[string]event.Envelope{"fill": saleFill(t, later, "early", 20), "status": saleStatus(t, later, "early", nil),
			"unknown version": {ID: "early", Type: event.FillEventType, SchemaVersion: 99, Payload: saleFill(t, later, "early", 20).Payload}} {
			t.Run(side+"/"+kind, func(t *testing.T) {
				dir := t.TempDir()
				path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
				next := event.Envelope{ID: "session:2", Type: event.SessionClosedEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
				inputs := []event.Envelope{early, next}
				if kind == "status" {
					inputs = append(inputs, saleFill(t, later, "whole", 20))
				}
				endedLogReleasing(t, path, event.TargetWeightStrategyBoost, []event.Envelope{releasedOrder(t, sale)},
					map[string]event.Envelope{next.ID: releasedOrder(t, later)}, inputs...)
				_, err := invoke(t, "approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
				if err == nil {
					t.Fatal("approved with no stated book, want it refused")
				}
				want := `order "tw-later-1", which the log did not release before the report and which may be a sale: ` + early.Type + " early, refused: "
				if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "shares as filled") {
					t.Errorf("refusal %q, want %q in it and no count of filled shares", err, want)
				}
			})
		}
	}
}

// TestAFillBeforeItsOrderWasReleasedCompletesNoSale: a fill that arrived
// before its ID was released moved nothing in the log, so it does not make a
// late status of that later sale one of a sale filled in full, which needs no
// book (docs/manual/operator.md, "A refused report on a sale").
func TestAFillBeforeItsOrderWasReleasedCompletesNoSale(t *testing.T) {
	later := heldSale()
	dir := t.TempDir()
	path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	next := event.Envelope{ID: "session:2", Type: event.SessionClosedEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})}
	late := saleStatus(t, later, "late", nil)
	late.SchemaVersion = 99
	endedLogReleasing(t, path, event.TargetWeightStrategyBoost, nil, map[string]event.Envelope{next.ID: releasedOrder(t, later)},
		saleFill(t, later, "early", 20), next, late)
	_, err := invoke(t, "approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
	if err == nil || strings.Contains(err.Error(), "shares as filled") {
		t.Errorf("approve = %v, want it refused without a count of filled shares", err)
	}
}

// TestARefusedSaleHidesNoOtherRefusal: a stated book answers every refusal
// that asks for one at once, and it supersedes a pending cash difference
// (ADR 0019, amended 2026-10-21), so the tool gives the refusals together:
// an owner who states the book for the sale must have read of the cash, and
// one who states it for the cash must have read to check IBKR first.
func TestARefusedSaleHidesNoOtherRefusal(t *testing.T) {
	sale := heldSale()
	refused := saleFill(t, sale, "e1", 21)
	// The pending result stands in the group of the reconciliation that
	// caused it, as the engine records it.
	reading := event.Envelope{ID: "reconciliation:7", Type: event.ReconciliationEventType, SchemaVersion: event.ReconciliationSchemaVersion,
		Payload: encoded(t, event.ReconciliationPayload{AccountID: "joint", ReconciliationID: "r7", AsOf: saleClock(0), Unreadable: []string{}})}
	pending := event.Envelope{ID: "reconciliation-result:joint:reconciliation:7", CausationID: reading.ID, Type: event.ReconciliationResultEventType, SchemaVersion: event.ReconciliationResultSchemaVersion,
		Payload: encoded(t, event.ReconciliationResultPayload{AccountID: "joint", InputID: "reconciliation:7", ReconciliationID: "r7",
			Classification: event.ReconciliationPendingCashRead, Action: event.ReconciliationActionAlert, CashCompared: true, Currency: "USD",
			Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 1000, Expected: 1000, Observed: 1500, Residual: 500}}, Detail: "test"})}
	for name, c := range map[string]struct {
		decisions []event.Envelope
		inputs    []event.Envelope
		args      []string
		also      []string
	}{
		"the last close's cash not recorded": {nil, []event.Envelope{approvalReading(t, "a", false), refused}, nil, []string{"its total cash is not recorded"}},
		"the last close's cash not recorded and a pending cash difference": {nil, []event.Envelope{reading, approvalReading(t, "a", false), refused}, nil,
			[]string{"its total cash is not recorded", "cash difference pending a reading of IBKR's statement"}},
		"both cash refusals and no refused report": {nil, []event.Envelope{reading, approvalReading(t, "a", false)}, nil,
			[]string{"its total cash is not recorded", "cash difference pending a reading of IBKR's statement"}},
		"a pending cash difference":         {nil, []event.Envelope{reading, refused}, nil, []string{"cash difference pending a reading of IBKR's statement"}},
		"an incident that is not the log's": {nil, []event.Envelope{refused}, []string{"-clear-incident", "other"}, []string{"records no incident, so there is none to clear"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
			endedLogReleasing(t, path, event.TargetWeightStrategyBoost, append([]event.Envelope{releasedOrder(t, sale)}, c.decisions...), map[string]event.Envelope{reading.ID: pending}, c.inputs...)
			args := append([]string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at}, c.args...)
			_, err := invoke(t, args...)
			if err == nil {
				t.Fatal("approved with no stated book, want it refused")
			}
			wants := c.also
			if slices.ContainsFunc(c.inputs, func(e event.Envelope) bool { return e.ID == refused.ID }) {
				wants = append([]string{"no approval is written without a stated book", "CHECK IBKR FIRST"}, wants...)
			}
			for _, want := range wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not contain %q", err, want)
				}
			}
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the refused approval's file: %v, want none", err)
			}
			if len(c.args) > 0 {
				return
			}
			if _, err := invoke(t, append(args, "-positions", "SPY=40", "-cash", "0", "-currency", "USD")...); err != nil {
				t.Errorf("with the book both refusals ask for: %v", err)
			}
		})
	}
}
