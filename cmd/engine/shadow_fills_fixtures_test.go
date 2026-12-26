package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// paperPlaceholderAccount is the invented paper account the filled run
// names: a paper run must name an account whose ID begins "DU", and this
// one belongs to no one (docs/manual/shadow-replay.md, "In the release and
// nightly on main").
const paperPlaceholderAccount = "DU1234567"

// boostFilledPaperLog records a synthetic Boost paper run of three sessions
// from cash, crashed and resumed in the middle, and returns the resumed
// run's log, which begins with a copy of the crashed one (ADR 0027 §6).
// Session 0 releases one buy of SPY to send; the venue reports a partial
// fill of half of it; the engine then crashes (its clean stop's mark is
// taken off, as a crash leaves the log) and is resumed from its log, which
// rebuilds the partial fill; the venue reports the rest of the order; and
// sessions 1 and 2 close on a snapshot holding the whole order. The account,
// closes and fills are invented (ADR 0026, point 3, "Mode";
// docs/manual/restart.md, "Resuming after a crash").
func boostFilledPaperLog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	first, cfg := paperBoostOptions(t, dir)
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
	fill := func(f *boostFeed, n int, quantity int64, filledAt time.Time) {
		price := boostClose(1)
		id := "fill:" + order.ClientOrderID + ":" + string(rune('0'+n))
		f.send(event.FillEventType, event.FillTargetWeightVersion, id, filledAt, event.TargetWeightFillPayload{
			AccountID: order.AccountID, ClientOrderID: order.ClientOrderID, FillID: id, InstrumentID: order.InstrumentID,
			Side: order.Side, Quantity: quantity, Price: price, FilledAt: filledAt,
		})
		f.held += quantity
		f.cash -= float64(float64(quantity) * price)
	}
	fill(feed, 1, part, at)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the first run: %v", err)
	}
	asCrashed(t, first.logPath)

	resumed := first
	resumed.logPath, resumed.outPath, resumed.resumePath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal"), first.logPath
	resumed.approvalPath = "" // a crash resumes from its log, its approval included
	stop = startEngine(t, resumed)
	after := newBoostFeed(t, resumed.socketPath, cfg, "test-build", feed.sequence)
	after.held, after.cash = feed.held, feed.cash
	fill(after, 2, order.Quantity-part, at.Add(time.Hour))
	after.sessions(1, 3)
	_ = after.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the resumed run: %v", err)
	}
	return resumed.logPath
}

// haltedSession is the session of the halted run before whose close the
// morning reconciliation is read.
const haltedSession = 1

// boostHaltedDryRunLog records a synthetic Boost dry run of three sessions
// from cash in which, before session 1's close, a reconciliation arrives
// whose positions could not be read. An unavailable component is not zero,
// so the reading is unverifiable, and an unverifiable reading moves the
// whole account to Halted, naming no scope (ADR 0019;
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
		asOf := boostSession(i).Add(-8 * time.Hour)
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

// TestTheCommittedLogsReachFillsAcrossARestart: the filled Boost log holds
// one buy of SPY released to send, a partial fill of it recorded before the
// crash, the rest recorded after the resume, and later sessions whose close
// snapshot, holding the whole order, records no reconciliation difference
// and no state change, and plans nothing more. So a build that drops or
// double-counts a fill, or whose book loses the partial fill recorded
// before a restart, books a holding other than the snapshot's and decides
// the committed log differently (ADR 0019, amended 2026-10-21; ADR 0027
// §6; docs/manual/restart.md, "Resuming after a crash").
func TestTheCommittedLogsReachFillsAcrossARestart(t *testing.T) {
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
	if len(fills) != 2 || fills[0].ClientOrderID != order.ClientOrderID || fills[1].ClientOrderID != order.ClientOrderID ||
		fills[0].FillID == fills[1].FillID || fills[0].Quantity <= 0 || fills[0].Quantity >= order.Quantity ||
		fills[0].Quantity+fills[1].Quantity != order.Quantity {
		t.Errorf("fills %+v of order %s (%d shares), want a partial fill and the rest, two executions", fills, order.ClientOrderID, order.Quantity)
	}
	refused, states := committedSafetyRecords(t, id, filledShadowLogSuffix)
	if len(refused) != 0 || len(states) != 0 {
		t.Errorf("refused %+v and states %+v, want neither: the book matches the snapshot holding the whole order", refused, states)
	}
	if n := countRecords(recoverFile(t, path), journal.KindDecision, event.ReconciliationResultEventType); n != 0 {
		t.Errorf("%d reconciliation results, want none: the close snapshot matches the fills", n)
	}
}

// TestTheCommittedLogsReachAHaltedState: the halted Boost log holds a
// reconciliation whose positions could not be read, classified unverifiable
// with the action halt, and the one move to Halted it makes, for
// reconciliation-unverifiable with no scope. So a build that moves an
// unverifiable reading to Degraded, or to no state, decides the committed
// log differently (ADR 0019; docs/manual/states-and-kill-switch.md, "The
// three states").
func TestTheCommittedLogsReachAHaltedState(t *testing.T) {
	_, states := committedSafetyRecords(t, event.TargetWeightStrategyBoost, haltedShadowLogSuffix)
	if len(states) != 1 || states[0].State != event.EngineStateHalted || states[0].Reason != event.EngineStateReasonReconciliationUnverifiable ||
		len(states[0].ScopeInstrumentIDs)+len(states[0].ScopeOrderIDs)+len(states[0].ScopeCashComponents) != 0 {
		t.Errorf("engine states %+v, want one: Halted for reconciliation-unverifiable with no scope", states)
	}
}

// TestAFillOrHaltDecidedDifferentlyFailsOnlyItsCommittedLog: a candidate
// that drops the fill recorded after the restart, counts it twice, drops
// the partial fill recorded before the restart (the one the resume rebuilt),
// or moves the halted log's unverifiable reading to Degraded fails the
// replay of the log that holds it, and passes every other committed log, so
// the filled and halted logs are what catch it (docs/manual/shadow-replay.md,
// "In the release and nightly on main").
//
// The replay re-decides a resumed log from its first input through the
// handler a resume uses, so a book that loses the partial fill is caught
// here; a defect confined to the resume's own reading of the log is not
// replayed, and is left to the engine's resume tests.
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
		if strings.HasSuffix(e.Name(), ".log") && path != filled && path != halted {
			others = append(others, path)
		}
	}
	// The replay masks the placeholder account as it masks every account ID.
	const filledDifference = "difference: account <account …67>"
	for _, c := range []struct {
		name, log string
		mutate    func(*testing.T)
		want      string
	}{
		{"drop the fill after the restart", filled, func(t *testing.T) { changeFill(t, 1, dropFill) }, filledDifference},
		{"count the fill after the restart twice", filled, func(t *testing.T) { changeFill(t, 1, doubleFill) }, filledDifference},
		{"lose the partial fill before the restart", filled, func(t *testing.T) { changeFill(t, 0, dropFill) }, filledDifference},
		{"degrade instead of halting", halted, haltAsDegraded, `payload.state: recorded "halted", candidate "degraded"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.mutate(t)
			report, err := shadowReplayOf(t, c.log)
			if err == nil || !strings.Contains(report, c.want) {
				t.Errorf("the replay of %s = %v, want a failure stating %q:\n%s", c.log, err, c.want, report)
			}
			report, err = shadowReplayOf(t, append([]string{"-repo", filepath.Join("..", "..")}, others...)...)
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

// dropFill and doubleFill are what changeFill does to a fill: leave it
// unapplied, or apply it and then the same execution again under another
// fill ID, as a build counting it twice would.
const (
	dropFill   = "drop"
	doubleFill = "double"
)

// changeFill makes the shadow candidate drop or double the n-th fill (from
// 0) of each log it re-decides, until t ends.
func changeFill(t *testing.T, n int, how string) {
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
			if seen-1 != n {
				return handler.Apply(ctx, in)
			}
			if how == dropFill {
				return nil, nil
			}
			out, err := handler.Apply(ctx, in)
			if err != nil {
				return out, err
			}
			var p event.TargetWeightFillPayload
			if err := json.Unmarshal(in.Payload, &p); err != nil {
				t.Fatal(err)
			}
			p.FillID += ":again"
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			again := in
			again.ID, again.Payload, again.PayloadHash = in.ID+":again", raw, event.HashPayload(raw)
			more, err := handler.Apply(ctx, again)
			return append(out, more...), err
		})
	}
}
