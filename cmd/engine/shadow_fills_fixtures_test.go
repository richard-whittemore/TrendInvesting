package main

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// paperPlaceholderAccount is the invented paper account the filled run
// names: a paper run must name an account whose ID begins "DU", and this
// one is an invented placeholder, not an account of this project
// (docs/manual/shadow-replay.md, "In the release and nightly on main").
const paperPlaceholderAccount = "DU0000000"

// boostFilledPaperLog records a synthetic Boost paper run of three sessions
// from cash, crashed and resumed in the middle, and returns the resumed
// run's log, which begins with a copy of the crashed one (ADR 0027 §6).
// Session 0 releases one buy of SPY to send; the venue reports a partial
// fill of half of it; the engine then crashes (its clean stop's mark is
// taken off, as a crash leaves the log), its log holding that one fill, and
// is resumed from its log; the partial fill arrives again, the same fill ID
// and payload under another input ID, which changes nothing, and the venue
// reports the rest of the order; a reconciliation holding the whole order
// follows, before session 1; and sessions 1 and 2 close on a snapshot
// holding the whole order. The account, closes, fills and reading are
// invented (ADR 0026, point 3, "Mode"; ADR 0019, amended 2026-10-21;
// docs/manual/restart.md, "Resuming after a crash").
//
// The second copy is a second input, journalled under its own input ID: the
// engine reads it as the execution it read before, by its fill ID, and
// counts it once (ADR 0019, "Explained means", points 3 and 4: no duplicate
// use, each change applied exactly once; event.OrderReports.CheckFill). It
// is not ADR 0027's re-delivery on request, the same input sent again under
// its own ID, which is answered from the committed group and never
// journalled, so no log holds one (ADR 0027, amendment "re-delivery on
// request"). The IBKR adapter does not send this shape: it mints every input
// ID afresh, passes over IBKR's replay of an execution it has recorded, and
// stops at start on two fills under different input IDs naming one
// execution (docs/manual/ibkr-adapter.md, "One execution under two input
// IDs"). The log pins the engine's own count, the second defence.
func boostFilledPaperLog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	first := boostOptions(t, dir)
	first.mode, first.configPath = modePaper, writeBoostConfiguration(t, dir, modePaper, paperPlaceholderAccount)
	first.approvalPath = writeFirstRunApproval(t, paperPlaceholderAccount)
	cfg := boostConfiguration(t, first.configPath)
	first.logPath, first.outPath = filepath.Join(dir, "run-1.log"), filepath.Join(dir, "run-1.journal")
	stop := startEngine(t, first)
	feed := newBoostFeed(t, first.socketPath, cfg, "test-build", paperFirstInput)
	feed.sessions(0, 1)
	if len(feed.pending) != 1 || feed.pending[0].Quantity < 2 {
		t.Fatalf("session 0 released %+v to send, want one order of two shares or more", feed.pending)
	}
	order := feed.pending[0]
	feed.pending = nil
	part := order.Quantity / 2
	at := boostSession(1).Add(-2 * time.Hour)
	execution := func(n int, quantity int64, filledAt time.Time) event.TargetWeightFillPayload {
		return event.TargetWeightFillPayload{
			AccountID: order.AccountID, ClientOrderID: order.ClientOrderID, FillID: "fill:" + order.ClientOrderID + ":" + string(rune('0'+n)),
			InstrumentID: order.InstrumentID, Side: order.Side, Quantity: quantity, Price: boostClose(1), FilledAt: filledAt,
		}
	}
	fill := func(f *boostFeed, envelopeID string, p event.TargetWeightFillPayload) {
		f.send(event.FillEventType, event.FillTargetWeightVersion, envelopeID, p.FilledAt, p)
	}
	partial := execution(1, part, at)
	fill(feed, partial.FillID, partial)
	feed.held, feed.cash = partial.Quantity, lessCost(t, feed.cash, partial)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the first run: %v", err)
	}
	if n := countRecords(recoverFile(t, first.logPath), journal.KindInput, event.FillEventType); n != 1 {
		t.Fatalf("the crashed run's log holds %d fills, want the partial fill alone", n)
	}
	asCrashed(t, first.logPath)

	resumed := first
	resumed.logPath, resumed.outPath, resumed.resumePath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal"), first.logPath
	resumed.approvalPath = "" // a crash resumes from its log, its approval included
	stop = startEngine(t, resumed)
	after := newBoostFeed(t, resumed.socketPath, cfg, "test-build", feed.sequence)
	after.held, after.cash = feed.held, feed.cash
	fill(after, partial.FillID+":redelivered", partial)
	rest := execution(2, order.Quantity-part, at.Add(time.Hour))
	fill(after, rest.FillID, rest)
	after.held, after.cash = order.Quantity, lessCost(t, after.cash, rest)
	asOf := rest.FilledAt.Add(time.Minute)
	after.send(event.ReconciliationEventType, event.ReconciliationSchemaVersion, "reconciliation:filled:1", asOf, event.ReconciliationPayload{
		AccountID: order.AccountID, ReconciliationID: "filled:1", Trigger: event.ReconciliationTriggerMorning, AsOf: asOf, Unreadable: []string{},
		Positions: []event.AccountPosition{{InstrumentID: order.InstrumentID, Quantity: order.Quantity}}, TotalCash: after.cash, Currency: "USD",
	})
	after.sessions(1, 3)
	_ = after.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the resumed run: %v", err)
	}
	return resumed.logPath
}

// lessCost is cash less what execution p cost, worked out in integer
// cents: the broker states cash to the cent, and a fill's value is booked
// rounded to the cent (ADR 0019, amendment 2026-12-02, "The booking
// rule"), while subtracting the float product leaves a value no broker
// states. It models only a buy with no commission, whose price is a whole
// number of cents, from cash that is a whole number of cents, and refuses
// any other fill or cash rather than state wrong cash.
func lessCost(t *testing.T, cash float64, p event.TargetWeightFillPayload) float64 {
	t.Helper()
	if p.Side != event.OrderSideBuy || p.Commission != 0 {
		t.Fatalf("fill %+v is not a buy with commission 0, the only fill lessCost models", p)
	}
	price := int64(math.Round(p.Price * 100))
	if float64(price)/100 != p.Price {
		t.Fatalf("fill price %v is not a whole number of cents", p.Price)
	}
	cents := int64(math.Round(cash * 100))
	if float64(cents)/100 != cash {
		t.Fatalf("cash %v is not a whole number of cents", cash)
	}
	return float64(cents-p.Quantity*price) / 100
}

// haltedSession is the session of the halted run before whose close the
// morning reconciliation is read.
const haltedSession = 0

// boostHaltedDryRunLog records a synthetic Boost dry run of three sessions
// from cash in which, before session 0's close and so before its first
// decision, a reconciliation as of the book's snapshot arrives whose
// positions could not be read. An unavailable component is not zero, so the
// reading is unverifiable, and an unverifiable reading moves the whole
// account to Halted, naming no scope; the first decision's buy is then
// refused, since a Halted account allows no order (ADR 0019;
// docs/manual/states-and-kill-switch.md, "The three states"). The reading
// is invented.
func boostHaltedDryRunLog(t *testing.T) string {
	t.Helper()
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.beforeClose = func(i int) {
		if i != haltedSession {
			return
		}
		asOf := boostSession(i)
		feed.send(event.ReconciliationEventType, event.ReconciliationSchemaVersion, "reconciliation:morning:1", asOf, event.ReconciliationPayload{
			AccountID: feed.account, ReconciliationID: "morning:1", Trigger: event.ReconciliationTriggerMorning, AsOf: asOf,
			Unreadable: []string{event.ReconciliationComponentPositions}, Positions: []event.AccountPosition{}, TotalCash: feed.cash, Currency: "USD",
		})
	}
	feed.sessions(0, 3)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// TestTheCommittedLogsReachAFillCountedOnce: the filled Boost log holds one
// buy of SPY released to send, a partial fill of it recorded before the
// crash, the same fill again under another input ID and the rest recorded
// after the resume, and one reconciliation holding the whole order,
// classified explained by the two fills, each counted once, with the action
// continue; it records no refusal and no state change. So a build that drops
// a fill, counts the fill delivered twice under one fill ID again, or loses
// the partial fill books a holding other than the broker's and decides the
// committed log differently. The replay never resumes, so the crash and
// resume are how the log was recorded, not what it gates. The reconciliation
// compares the position alone: the book's snapshots state no cash, so cash
// is not compared, and every fill's commission is 0, so a build that books
// a fill's price, cash or commission wrongly replays this log identically
// (ADR 0019, amended 2026-10-21; ADR 0027 §6; docs/manual/restart.md,
// "Resuming after a crash").
func TestTheCommittedLogsReachAFillCountedOnce(t *testing.T) {
	id := event.TargetWeightStrategyBoost
	path := filepath.Join(shadowLogsDir, id+"-"+currentRulesOf(t, id)+filledShadowLogSuffix)
	_, planned, released := committedDecisions(t, id, filledShadowLogSuffix)
	if len(planned) != 1 || len(released) != 1 || !released[0].Send || released[0].Mode != event.TradingModePaper ||
		released[0].AccountID != paperPlaceholderAccount {
		t.Fatalf("planned %+v and released %+v, want one buy released to send in paper for %s", planned, released, paperPlaceholderAccount)
	}
	order := released[0]
	var fills []event.TargetWeightFillPayload
	for _, e := range recoverFile(t, path).Entries {
		if e.Kind == journal.KindInput && e.Envelope.Type == event.FillEventType {
			var p event.TargetWeightFillPayload
			if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			fills = append(fills, p)
		}
	}
	if len(fills) != 3 {
		t.Fatalf("fills %+v of order %s, want three: a partial fill, the same execution redelivered, and the rest", fills, order.ClientOrderID)
	}
	if fills[0] != fills[1] || fills[0].ClientOrderID != order.ClientOrderID || fills[2].ClientOrderID != order.ClientOrderID ||
		fills[0].FillID == fills[2].FillID || fills[0].Quantity <= 0 || fills[0].Quantity >= order.Quantity ||
		fills[0].Quantity+fills[2].Quantity != order.Quantity {
		t.Errorf("fills %+v of order %s (%d shares), want a partial fill, the same execution redelivered, and the rest", fills, order.ClientOrderID, order.Quantity)
	}
	// The reading states the cash left from the 4,000 the Boost feed opens
	// with after the two executions, to the cent, worked out as lessCost
	// works it, which refuses any fill but a buy with commission 0.
	want := lessCost(t, lessCost(t, 4000, fills[0]), fills[2])
	for _, e := range recoverFile(t, path).Entries {
		if e.Kind == journal.KindInput && e.Envelope.Type == event.ReconciliationEventType {
			var p event.ReconciliationPayload
			if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			if p.TotalCash != want {
				t.Errorf("the reconciliation states total cash %v, want %v to the cent", p.TotalCash, want)
			}
		}
	}
	refused, states := committedSafetyRecords(t, id, filledShadowLogSuffix)
	if len(refused) != 0 || len(states) != 0 {
		t.Errorf("refused %+v and states %+v, want neither: the book matches the broker holding the whole order", refused, states)
	}
	var results []event.ReconciliationResultPayload
	for _, e := range recoverFile(t, path).Entries {
		if e.Kind == journal.KindDecision && e.Envelope.Type == event.ReconciliationResultEventType {
			var p event.ReconciliationResultPayload
			if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			results = append(results, p)
		}
	}
	if len(results) != 1 || results[0].Classification != event.ReconciliationExplained || results[0].Action != event.ReconciliationActionContinue ||
		results[0].CashCompared || len(results[0].Components) != 1 || results[0].Components[0].Component != event.ReconciliationComponentPosition ||
		results[0].Components[0].InstrumentID != order.InstrumentID ||
		results[0].Components[0].Observed != order.Quantity || results[0].Components[0].Residual != 0 ||
		strings.Join(results[0].Components[0].Explanations, ",") != fills[0].FillID+","+fills[2].FillID {
		t.Errorf("reconciliation results %+v, want one, comparing the position alone (no cash), explained by the two fills each counted once, holding the whole order", results)
	}
}

// TestTheCommittedLogsReachAHaltedState: the halted Boost log holds a
// reconciliation whose positions could not be read, classified unverifiable
// for that reason alone with the action halt, the one move to Halted it
// makes, for reconciliation-unverifiable with no scope, and the first
// decision's buy refused for engine-halted, with nothing released. So a
// build that moves an unverifiable reading to Degraded, or to no state, or
// releases an order while Halted, decides the committed log differently
// (ADR 0019; docs/manual/states-and-kill-switch.md, "The three states").
func TestTheCommittedLogsReachAHaltedState(t *testing.T) {
	id := event.TargetWeightStrategyBoost
	refused, states := committedSafetyRecords(t, id, haltedShadowLogSuffix)
	if len(states) != 1 || states[0].State != event.EngineStateHalted || states[0].Reason != event.EngineStateReasonReconciliationUnverifiable ||
		len(states[0].ScopeInstrumentIDs)+len(states[0].ScopeOrderIDs)+len(states[0].ScopeCashComponents) != 0 {
		t.Errorf("engine states %+v, want one: Halted for reconciliation-unverifiable with no scope", states)
	}
	var results []event.ReconciliationResultPayload
	for _, e := range recoverFile(t, filepath.Join(shadowLogsDir, id+"-"+currentRulesOf(t, id)+haltedShadowLogSuffix)).Entries {
		if e.Kind == journal.KindDecision && e.Envelope.Type == event.ReconciliationResultEventType {
			var p event.ReconciliationResultPayload
			if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			results = append(results, p)
		}
	}
	reason := unreadablePositionsReason(t)
	if len(results) != 1 || results[0].Classification != event.ReconciliationUnverifiable || results[0].Action != event.ReconciliationActionHalt ||
		len(results[0].Unverifiable) != 1 || results[0].Unverifiable[0] != reason {
		t.Errorf("reconciliation results %+v, want one, unverifiable for %q alone, with the action halt", results, reason)
	}
	_, planned, released := committedDecisions(t, id, haltedShadowLogSuffix)
	if len(released) != 0 {
		t.Errorf("released %+v, want none: a Halted account releases no order", released)
	}
	if len(planned) == 0 || len(planned) != len(refused) {
		t.Fatalf("planned %+v and refused %+v, want at least one planned order, each refused while Halted", planned, refused)
	}
	for i, r := range refused {
		if r.ClientOrderID != planned[i].ClientOrderID || r.Reason != event.RefusedEngineHalted {
			t.Errorf("refused %+v for planned order %s, want that order refused for %s", r, planned[i].ClientOrderID, event.RefusedEngineHalted)
		}
	}
}

// unreadablePositionsReason is the reason the reconcile package states when
// a reading's positions could not be read, asked of it on a book holding
// nothing and stating no cash, so that reason is its only one: an
// unavailable component is not zero, so the reading is unverifiable (ADR
// 0019; docs/manual/states-and-kill-switch.md, "The three states").
func unreadablePositionsReason(t *testing.T) string {
	t.Helper()
	asOf := boostSession(haltedSession)
	book := reconcile.PositionsBook("snapshot", event.AccountPositionsSnapshotPayload{AccountID: "account", AsOf: asOf, Currency: "USD", Positions: []event.AccountPosition{}})
	r := reconcile.Classify(&book, nil, "reading", event.ReconciliationPayload{
		AccountID: "account", ReconciliationID: "reading", Trigger: event.ReconciliationTriggerMorning, AsOf: asOf,
		Unreadable: []string{event.ReconciliationComponentPositions}, Positions: []event.AccountPosition{}, Currency: "USD",
	})
	if len(r.Unverifiable) != 1 {
		t.Fatalf("an unreadable positions reading on an empty book is unverifiable for %q, want one reason", r.Unverifiable)
	}
	return r.Unverifiable[0]
}

// TestAFillOrHaltDecidedDifferentlyFailsOnlyItsCommittedLog: a candidate
// that drops the fill recorded after the restart, counts the redelivered
// partial fill as a new execution, loses the partial fill and its
// redelivery, or moves the halted log's unverifiable reading to Degraded
// fails the replay of the log that holds it, naming the session, the record
// and the field, and passes every other committed log, so the filled and
// halted logs are what catch it (docs/manual/shadow-replay.md, "In the
// release and nightly on main").
//
// The replay re-decides a resumed log from its first input through the
// handler a resume uses, but never resumes: a defect confined to the
// resume's own reading of the log is not replayed, and is left to the
// engine's resume tests.
func TestAFillOrHaltDecidedDifferentlyFailsOnlyItsCommittedLog(t *testing.T) {
	id := event.TargetWeightStrategyBoost
	rules := currentRulesOf(t, id)
	filled := filepath.Join(shadowLogsDir, id+"-"+rules+filledShadowLogSuffix)
	halted := filepath.Join(shadowLogsDir, id+"-"+rules+haltedShadowLogSuffix)
	var others []string
	entries, err := os.ReadDir(shadowLogsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		path := filepath.Join(shadowLogsDir, e.Name())
		// An earlier rules version's filled or halted log is left out too: its
		// account has no session compared without the current one beside it.
		if strings.HasSuffix(e.Name(), ".log") && path != filled && path != halted &&
			!strings.HasSuffix(e.Name(), filledShadowLogSuffix) && !strings.HasSuffix(e.Name(), haltedShadowLogSuffix) {
			others = append(others, path)
		}
	}
	// The replay masks the placeholder account as it masks every account ID.
	const filledDifference = "difference: account <account …00>, session 2024-01-03"
	const reconciliationDegraded = `payload.action: recorded "continue", candidate "degrade"`
	// Each change is also replayed against the other of the two logs, which
	// must stay a pass that leaves no declaration unseen. Neither change
	// reaches the other log (the halted log records no fill and the filled
	// log no move to Halted), so this check shows only that the other log
	// still passes under the change. It does not show that a change made in
	// one log is caught in the other.
	other := map[string]string{filled: halted, halted: filled}
	for _, c := range []struct {
		name, log string
		mutate    func(*testing.T)
		want      []string
	}{
		{"drop the fill after the restart", filled, func(t *testing.T) { changeFill(t, dropFill, 2) },
			[]string{filledDifference + ", record 14 (" + event.ReconciliationResultEventType, reconciliationDegraded, "FAIL: 4 undeclared difference(s)"}},
		{"count the redelivered fill as a new execution", filled, func(t *testing.T) { changeFill(t, renewFill, 1) },
			[]string{filledDifference + ", record 12 (" + event.InputRefusedEventType, "past its 9 shares", reconciliationDegraded, "FAIL: 5 undeclared difference(s)"}},
		{"lose the partial fill and its redelivery", filled, func(t *testing.T) { changeFill(t, dropFill, 0, 1) },
			[]string{filledDifference + ", record 14 (" + event.ReconciliationResultEventType, reconciliationDegraded, "FAIL: 4 undeclared difference(s)"}},
		{"degrade instead of halting", halted, haltAsDegraded,
			[]string{"session 2024-01-02", "(" + event.EngineStateEventType, `payload.state: recorded "halted", candidate "degraded"`, "FAIL: 1 undeclared difference(s)"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.mutate(t)
			report, err := shadowReplayOf(t, c.log)
			if err == nil {
				t.Errorf("the replay of %s passed, want a failure:\n%s", c.log, report)
			}
			for _, want := range c.want {
				if !strings.Contains(report, want) {
					t.Errorf("the replay of %s does not state %q:\n%s", c.log, want, report)
				}
			}
			report, err = shadowReplayOf(t, append([]string{"-repo", filepath.Join("..", ".."), other[c.log]}, others...)...)
			if verdict := committedReplayVerdict(report, err); verdict != nil {
				t.Errorf("the other committed logs fail under the same change = %v, want a pass:\n%s", verdict, report)
			}
		})
	}
}

// haltAsDegraded makes the shadow candidate record every move to Halted as
// a move to Degraded, as a build degrading where it should halt would, until
// t ends. Every other record is left byte for byte as decided.
func haltAsDegraded(t *testing.T) {
	t.Helper()
	original := shadowCandidate
	t.Cleanup(func() { shadowCandidate = original })
	shadowCandidate = func(c composition) replay.Handler {
		handler := original(c)
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := handler.Apply(ctx, in)
			for i := range out {
				if out[i].Type != event.EngineStateEventType {
					continue
				}
				var payload map[string]any
				if decodeErr := json.Unmarshal(out[i].Payload, &payload); decodeErr != nil {
					t.Fatal(decodeErr)
				}
				if payload["state"] != event.EngineStateHalted {
					continue
				}
				payload["state"] = event.EngineStateDegraded
				raw, encodeErr := json.Marshal(payload)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				out[i].Payload, out[i].PayloadHash = raw, event.HashPayload(raw)
			}
			return out, err
		})
	}
}

// dropFill and renewFill are what changeFill does to a fill: leave it
// unapplied, or apply it under another fill ID, as a build that does not
// recognise a redelivered execution by its fill ID would count it again
// (docs/manual/shadow-replay.md, "In the release and nightly on main").
const (
	dropFill  = "drop"
	renewFill = "renew"
)

// changeFill makes the shadow candidate drop or renew each listed fill input,
// counted from 0, of each log it re-decides, until t ends.
func changeFill(t *testing.T, how string, ns ...int) {
	t.Helper()
	original := shadowCandidate
	t.Cleanup(func() { shadowCandidate = original })
	shadowCandidate = func(c composition) replay.Handler {
		handler, seen := original(c), 0
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			if in.Type != event.FillEventType {
				return handler.Apply(ctx, in)
			}
			seen++
			if !slices.Contains(ns, seen-1) {
				return handler.Apply(ctx, in)
			}
			if how == dropFill {
				return nil, nil
			}
			var p event.TargetWeightFillPayload
			if err := json.Unmarshal(in.Payload, &p); err != nil {
				t.Fatal(err)
			}
			p.FillID += ":renewed"
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			renewed := in
			renewed.Payload, renewed.PayloadHash = raw, event.HashPayload(raw)
			return handler.Apply(ctx, renewed)
		})
	}
}
