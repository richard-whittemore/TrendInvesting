package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// TestCommittedReplyRejectsInvalidStateProjection checks that removing the
// trailing state never hides an earlier state or yields a zero or wrapped
// decision sequence (ADR 0030 §1).
func TestCommittedReplyRejectsInvalidStateProjection(t *testing.T) {
	in := adapterInput(t, "input", 4, flexHash)
	decision := func(seq uint64) event.Envelope {
		return event.Envelope{Type: event.OrderReleasedEventType, Sequence: seq}
	}
	state := func(seq uint64) event.Envelope {
		return event.Envelope{Type: event.AccountStateEventType, Sequence: seq}
	}
	for _, tc := range []struct {
		name      string
		decisions []event.Envelope
	}{
		{"sequence equal", []event.Envelope{decision(2), state(3)}},
		{"sequence below", []event.Envelope{decision(1), state(3)}},
		{"state not last", []event.Envelope{state(3), decision(4)}},
		{"two states", []event.Envelope{state(3), state(4)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := journal.Committed{Input: in, Decisions: tc.decisions, WritesAccountState: true, AccountStatesBefore: 2}
			reply, err := committedReply(group, in, true, in.StrategyVersion, in.ConfigurationHash)
			if err == nil || !reflect.DeepEqual(reply, event.Envelope{}) {
				t.Fatalf("want error and no reply, got error %v and reply %q", err, reply.ID)
			}
		})
	}
}

// projectionRecorder breaks only the copy returned for delivery. The real
// recorder still commits each input normally (ADR 0027 §4, ADR 0030 §1).
type projectionRecorder struct {
	*journal.Recorder
	guard           *wireGuard
	breakGroup      func(*journal.Committed)
	poisonUnderLock error
	// atProjection, when set, runs once inside the committed lookup that
	// supplies the broken group, before its reply is projected.
	atProjection func()
}

func (r *projectionRecorder) Committed(id string) (journal.Committed, bool) {
	c, ok := r.Recorder.Committed(id)
	if ok && r.breakGroup != nil {
		r.breakGroup(&c)
		if hook := r.atProjection; hook != nil {
			r.atProjection = nil
			hook()
		}
	}
	return c, ok
}

func (r *projectionRecorder) Failed() bool {
	// answer's deferred recording check is the last recorder read before
	// unlocking, so Failed runs on answer's goroutine. A failed TryLock
	// there means mu is held by answer, not by the second input, which
	// waits on mu until answer unlocks. Sample the cause before it enters.
	if r.guard.mu.TryLock() {
		r.guard.mu.Unlock()
	} else {
		r.poisonUnderLock = r.guard.poisoned
	}
	return r.Recorder.Failed()
}

// A committed group that cannot be projected must poison the guard before
// the next input can reach the reducer, on both delivery paths (ADR 0027
// §4, ADR 0030 §1). Conflicts and committed refusals affect only one input.
func TestCommittedReplyProjectionFailurePoisons(t *testing.T) {
	state := event.Envelope{Type: event.AccountStateEventType, Sequence: 2}
	for _, tc := range []struct {
		name       string
		breakGroup func(*journal.Committed)
		conflict   bool
		refusal    error
	}{
		{name: "state not last", breakGroup: func(c *journal.Committed) {
			c.WritesAccountState = true
			c.Decisions = []event.Envelope{state, {Type: event.OrderReleasedEventType, Sequence: 3}}
		}},
		{name: "sequence at earlier states", breakGroup: func(c *journal.Committed) {
			c.WritesAccountState, c.AccountStatesBefore = true, 2
			c.Decisions = []event.Envelope{state}
		}},
		{name: "payload cannot be encoded", breakGroup: func(c *journal.Committed) {
			c.Decisions = []event.Envelope{{Type: event.OrderReleasedEventType, Sequence: 2, Payload: json.RawMessage("{")}}
		}},
		{name: "different content", conflict: true},
		{name: "committed refusal", refusal: errors.New("strategy: refused")},
	} {
		for _, delivery := range []string{"first", "repeat"} {
			if tc.conflict && delivery == "first" {
				continue
			}
			t.Run(tc.name+"/"+delivery, func(t *testing.T) {
				calls := 0
				guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
					calls++
					if in.ID == "bar-1" {
						return nil, tc.refusal
					}
					return nil, nil
				}))
				rec := &projectionRecorder{Recorder: recorder, guard: guard}
				first := stubInputAt(t, "bar-1", 1)
				decide := newDecider(guard, engine, rec, first.StrategyVersion, first.ConfigurationHash, nil)
				if delivery == "repeat" {
					if _, err := decide(t.Context(), first); !errors.Is(err, tc.refusal) {
						t.Fatalf("initial delivery: %v, want %v", err, tc.refusal)
					}
				}
				rec.breakGroup = tc.breakGroup
				if tc.conflict {
					first.Source = "another-adapter"
				}
				next := stubInputAt(t, "bar-2", 2)
				waiting := make(chan error, 1)
				if tc.breakGroup != nil {
					// A second input started at the projection point must
					// wait on mu until the guard is poisoned. It is parked
					// acquiring mu before the first answer goes on, so
					// releasing mu before the poison would let it reach the
					// reducer. It decides through a recorder of its own, so
					// only the first answer samples rec.poisonUnderLock.
					second := newDecider(guard, engine, &projectionRecorder{Recorder: recorder, guard: guard, breakGroup: tc.breakGroup}, first.StrategyVersion, first.ConfigurationHash, nil)
					rec.atProjection = func() {
						secondID := make(chan goroutineIDResult, 1)
						go func() {
							secondID <- goroutineID()
							_, err := second(t.Context(), next)
							waiting <- err
						}()
						awaitBlockedOnMutex(t, awaitGoroutineID(t, secondID), "(*wireGuard).answer")
					}
				}
				reply, cause := decide(t.Context(), first)
				if _, ok := recorder.Committed(first.ID); !ok || calls != 1 || cause == nil || !reflect.DeepEqual(reply, event.Envelope{}) {
					t.Fatalf("committed %t, applied %d times, reply %q, error %v; want one commit and only an error", ok, calls, reply.ID, cause)
				}
				if tc.breakGroup != nil {
					if !errors.Is(cause, errUndeliverable) || !strings.HasPrefix(cause.Error(), "engine: the decisions committed for input bar-1 cannot be turned into a reply, so no further decisions will be made: ") {
						t.Errorf("unexpected projection failure: %v", cause)
					}
					if !errors.Is(rec.poisonUnderLock, cause) {
						t.Errorf("poison while holding mu = %v, want %v", rec.poisonUnderLock, cause)
					}
				}
				var err error
				if tc.breakGroup != nil {
					err = <-waiting
				} else {
					_, err = decide(t.Context(), next)
				}
				_, recorded := recorder.Committed(next.ID)
				if tc.breakGroup == nil {
					if err != nil || !recorded || calls != 2 {
						t.Fatalf("next input: %v, recorded %t, calls %d; want it decided", err, recorded, calls)
					}
				} else if !errors.Is(err, cause) || recorded || calls != 1 {
					t.Fatalf("next input: %v, recorded %t, calls %d; want same cause and no apply or record", err, recorded, calls)
				}
			})
		}
	}
}

// TestProjectionFailureKeptAfterWireRefusal checks that when the wire
// refuses a frame while a committed group is being projected, the run's
// final error names the refusal first and then the undeliverable group
// (ADR 0027, ADR 0030 §1; docs/manual/engine.md, "What can go wrong, and
// what the program does then").
func TestProjectionFailureKeptAfterWireRefusal(t *testing.T) {
	for _, delivery := range []string{"first", "repeat"} {
		t.Run(delivery, func(t *testing.T) {
			guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return nil, nil
			}))
			_, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			guard.stop, guard.stopGrace = stop, time.Hour
			rec := &projectionRecorder{Recorder: recorder, guard: guard}
			first := stubInputAt(t, "bar-1", 1)
			decide := newDecider(guard, engine, rec, first.StrategyVersion, first.ConfigurationHash, nil)
			if delivery == "repeat" {
				if _, err := decide(t.Context(), first); err != nil {
					t.Fatalf("initial delivery: %v", err)
				}
			}
			refusal := errors.New("duplicate top-level JSON key")
			rec.breakGroup = func(c *journal.Committed) {
				c.WritesAccountState, c.AccountStatesBefore = true, 2
				c.Decisions = []event.Envelope{{Type: event.AccountStateEventType, Sequence: 2}}
			}
			rec.atProjection = func() { guard.beforeRefusal(refusal) }
			_, cause := decide(t.Context(), first)
			if !errors.Is(cause, errUndeliverable) {
				t.Fatalf("decision error = %v, want the projection failure", cause)
			}
			guard.close()
			run := guard.runFailure()
			if !errors.Is(run, errRefusedDuringDecision) || !errors.Is(run, refusal) || !strings.HasPrefix(run.Error(), guard.failure().Error()) {
				t.Fatalf("run = %v, want it to start with the wire refusal", run)
			}
			if !errors.Is(run, errUndeliverable) || !strings.Contains(run.Error(), "engine: the decision still running then failed: "+cause.Error()) {
				t.Fatalf("run = %v, want it to name the projection failure %v", run, cause)
			}
		})
	}
}

// TestStateReplyBytes pins the complete adapter frames independently of
// both recorder settings (ADR 0030 §1 and §7 decision 2).
func TestStateReplyBytes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sent, applied uint64
		wire, stored  uint64 // First decision of the final success, zero for an empty list or refusal.
		setup         func(*testing.T, *replyPlan)
	}{
		{"empty/first_then_later", 3, 3, 0, 0, quietReplies},
		{"ordered/release/boost_dry", 6, 6, 2, 6, boostRelease},
		{"ordered/release/momentum_paper", 401, 401, 3, 402, momentumRelease},
		{"ordered/engine_state", 3, 3, 1, 2, haltReply},
		{"shift/operator_flex", 5, 7, 2, 7, shiftedRelease},
		{"refused/unshifted", 3, 3, 0, 0, unshiftedRefusal},
		{"refused/operator_flex", 3, 5, 0, 0, shiftedRefusal},
		{"unmarked/second_bar", 5, 5, 1, 4, secondBar},
	} {
		t.Run("first/"+tc.name, func(t *testing.T) {
			strategy, variant := "boost", "config"
			if tc.name == "ordered/release/momentum_paper" {
				strategy, variant = "momentum", "empty"
			}
			f := firstFixture(t, strategy, variant)
			p := &replyPlan{startFixture: f}
			p.comp = p.compose(t)
			p.inputs = []event.Envelope{p.comp.configEnvelope}
			tc.setup(t, p)
			p.freeze(t)
			p.checkNumbers(t, tc.sent, tc.applied, tc.wire, tc.stored)
			p.exercise(t)
		})
	}
}

func (p *replyPlan) compose(t *testing.T) composition {
	c, err := compose(p.opts.configPath, p.opts.build, mustAsOf(t, p.opts.asOf))
	startCheck(t, err)
	rules := targetweight.BoostRulesVersion
	if p.cfg.StrategyID == "momentum" {
		rules = targetweight.MomentumRulesVersion
	}
	if _, ok := c.handler.(journal.AccountStateWriter); ok || c.adapter != "ibkr" || c.mode != p.opts.mode ||
		c.strategyVersion != event.ComposeStrategyVersion(p.cfg.StrategyID, rules, p.opts.build) || c.configurationHash != event.TargetWeightConfigurationHash(p.cfg) {
		t.Fatal("unexpected installed composition")
	}
	return c
}

func (p *replyPlan) send(t *testing.T, id, kind string, v uint32, at time.Time, payload interface{ Validate() error }, target bool) {
	base := p.comp.configEnvelope
	base.EventTime, base.RecordedAt = at, at.Add(time.Millisecond)
	in := conclusionEnvelope(t, base, id, kind, v, payload)
	p.request(t, in, target)
}

func (p *replyPlan) request(t *testing.T, in event.Envelope, target bool) {
	in.Source = feedSource(t, in.Type)
	in.Sequence = uint64(len(p.inputs) + 1)
	if in.Type == event.MarkRecordedEventType || in.Type == event.ReconciliationEventType {
		in.CorrelationID = "session<&>\""
	}
	startCheck(t, in.Validate())
	startCheck(t, servingIdentity(p.comp).check(in))
	sent := in
	if target && p.clearance.ID != "" {
		p.preludes(t)
		in.Sequence += 2
	}
	p.inputs = append(p.inputs, in)
	p.requests = append(p.requests, replyRequest{sent: sent, at: in.Sequence, target: target, raw: append(startJSON(t, sent), '\n')})
}

func (p *replyPlan) bar(t *testing.T, target bool) {
	at, price := boostSession(0), boostClose(0)
	view := func(label string) event.PriceView {
		return event.PriceView{View: label, Open: price, High: price, Low: price, Close: price, Volume: 1e6}
	}
	p.send(t, "bar:0", event.CompletedBarEventType, event.CompletedBarAdjustedVersion, at, event.CompletedBarAdjustedPayload{
		CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: at, SplitAdjusted: view(event.ViewSplitAdjusted), Raw: view(event.ViewRaw)},
		Adjusted:            view(event.ViewAdjusted), AdjustedBase: "2024-01-02",
	}, target)
}

func (p *replyPlan) mark(t *testing.T, target bool) {
	at := boostSession(0)
	p.send(t, "mark:0", event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, at, event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: boostClose(0), Source: "ibkr"}, target)
}

func quietReplies(t *testing.T, p *replyPlan) {
	p.bar(t, true)
	p.mark(t, true)
}

// The first morning observation from TestUnverifiableAlertThenMatchAndRecurringCloseDifference
// classifies the reading successfully and halts the account (ADR 0019).
func haltReply(t *testing.T, p *replyPlan) {
	at := boostSession(0)
	positions := func(n int64) []event.AccountPosition {
		return []event.AccountPosition{{InstrumentID: "SPY", Quantity: n}}
	}
	p.send(t, "book", event.AccountSnapshotEventType, event.AccountSnapshotCashVersion, at, event.AccountCashSnapshotPayload{
		AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: p.cfg.AccountID, AsOf: at, Currency: "USD", NetLiquidation: 5000, Positions: positions(10)},
		SettledCash:                     new(float64(1000)), TotalCash: 1000,
	}, false)
	at = boostSession(1).Add(-time.Hour)
	p.send(t, "first", event.ReconciliationEventType, event.ReconciliationSchemaVersion, at, event.ReconciliationPayload{
		AccountID: p.cfg.AccountID, ReconciliationID: "first", Trigger: event.ReconciliationTriggerMorning, AsOf: at,
		Unreadable: []string{event.ReconciliationComponentCash}, Positions: positions(9),
	}, true)
}

func (p *replyPlan) checkOutcome(t *testing.T, r replyResult) {
	in, out := r.input, r.out
	if in.Type == event.OrderLifecycleEventType || in.Type == event.RebalanceClearedEventType {
		reason := fmt.Sprintf("targetweight: %s %s reports order tw-unknown in a dry-run, which sends no order, so no venue can report on one: find what fed it before going on", in.Type, in.ID)
		if in.Type == event.RebalanceClearedEventType {
			reason = fmt.Sprintf("targetweight: clearance %s names order order-1, which is not an order this run released that the venue has not ruled on; Boost clears only an order the adapter never sent", in.ID)
		} else if p.cfg.StrategyID == "momentum" {
			reason = fmt.Sprintf("targetweight: %s %s names order tw-unknown, which this run never released", in.Type, in.ID)
		}
		if r.reason != reason || len(out) != 1 || out[0].Type != event.InputRefusedEventType || out[0].SchemaVersion != 1 || out[0].ID != "input-refused:"+in.ID {
			t.Fatalf("expected marked refusal %q, got %q (%d decisions)", reason, r.reason, len(out))
		}
		return
	}
	if in.ID == "bar:second" {
		if r.reason != "targetweight: a second bar for SPY before its session closed" || len(out) != 0 {
			t.Fatal("want plain second bar error only")
		}
		return
	}
	if r.reason != "" {
		t.Fatalf("unexpected refusal %s: %s", in.ID, r.reason)
	}
	switch in.Type {
	case event.OperatorRunApprovedEventType:
		if len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType {
			t.Fatal("missing approval acceptance")
		}
		a, err := event.DecodeRunApprovalAccepted(out[0].Payload, out[0].SchemaVersion)
		startCheck(t, err)
		if a.AccountID != "DUIRA" || a.ApprovalSequence != 2 || a.ApprovalID != in.ID || a.RebalanceInProgress != nil {
			t.Fatal("wrong approval")
		}
	case event.SessionClosedEventType:
		switch {
		case p.withheld:
			if len(out) != 1 {
				t.Fatal("expected only withheld target")
			}
			assertWithheldBoostTarget(t, out[0], boostSession(0))
			var target event.TargetsDecidedPayload
			decodeReplyPayload(t, out[0], &target)
			if target.SessionPeriodEnd != boostSession(0) || target.DecisionTime != boostSession(0) || len(target.Targets) != 0 ||
				target.Detail != "no account snapshot for joint as of the session closing 2024-01-02T21:00:00Z" {
				t.Fatalf("unexpected withheld target: %+v", target)
			}
		case in.Sequence == uint64(len(p.inputs)):
			p.checkRelease(t, out)
		case len(out) != 0:
			t.Fatalf("unexpected warm-up decision %s", out[0].Type)
		}
	case event.ReconciliationEventType:
		if len(out) != 2 || out[0].Type != event.ReconciliationResultEventType || out[1].Type != event.EngineStateEventType {
			t.Fatal("want reconciliation result then engine state")
		}
		var result event.ReconciliationResultPayload
		var state event.EngineStatePayload
		decodeReplyPayload(t, out[0], &result)
		decodeReplyPayload(t, out[1], &state)
		if result.InputID != in.ID || result.Classification != event.ReconciliationUnverifiable || result.Action != event.ReconciliationActionHalt ||
			state.State != event.EngineStateHalted || state.Reason != event.EngineStateReasonReconciliationUnverifiable {
			t.Fatal("reading did not halt the account")
		}
	default:
		if len(out) != 0 {
			t.Fatalf("%s: expected a quiet input, got %s", in.ID, out[0].Type)
		}
	}
}

func decodeReplyPayload(t *testing.T, d event.Envelope, v interface{ ValidateSchema(uint32) error }) {
	t.Helper()
	startCheck(t, event.DecodeStrict(d.Payload, v))
	startCheck(t, v.ValidateSchema(d.SchemaVersion))
}

func (p *replyPlan) cancelUnknown(t *testing.T, at time.Time, target bool) {
	version, qty, scale := uint32(2), int64(1), int64(0)
	if p.cfg.StrategyID == "momentum" {
		version, qty, scale = 4, 10000, 10000
	}
	p.send(t, "status:unknown", event.OrderLifecycleEventType, version, at, event.LimitOrderLifecyclePayload{
		AccountID: p.cfg.AccountID, ClientOrderID: "tw-unknown", OrderID: "order:11:7", InstrumentID: "SPY", Side: event.OrderSideBuy,
		Status: event.OrderLifecycleStatusCanceled, Quantity: qty, QuantityScale: scale, LimitPrice: 100, OccurredAt: at,
	}, target)
}

func (p *replyPlan) boostOpen(t *testing.T) {
	p.bar(t, false)
	at := boostSession(0)
	p.send(t, "snapshot:0", event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, at, event.AccountPositionsSnapshotPayload{
		AccountID: p.cfg.AccountID, AsOf: at, Currency: "USD", NetLiquidation: 4000,
	}, false)
	p.mark(t, false)
}

func (p *replyPlan) closeSession(t *testing.T) {
	at := boostSession(0)
	p.send(t, "session:0", event.SessionClosedEventType, event.SessionClosedSchemaVersion, at, event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}}, true)
}

func boostRelease(t *testing.T, p *replyPlan) {
	p.boostOpen(t)
	p.cancelUnknown(t, boostSession(0), true)
	p.closeSession(t)
}

func momentumRelease(t *testing.T, p *replyPlan) {
	approval, err := approvalEnvelope(p.approval, p.comp, mustAsOf(t, p.opts.asOf))
	startCheck(t, err)
	p.inputs = append(p.inputs, approval)
	month := readMonth(t, momentumMonthPath)
	if len(month) != 398 || p.cfg.AccountID != "DUIRA" {
		t.Fatal("expected the paper IRA month")
	}
	for i, line := range month {
		switch n := i + 1; {
		case n == 1 && line.Type != event.SessionCalendarEventType, n == 388 && line.Type != event.UniverseSnapshotEventType,
			n == 389 && line.Type != event.AccountSnapshotEventType, n >= 390 && n <= 397 && line.Type != event.MarkRecordedEventType,
			n == 398 && line.Type != event.SessionClosedEventType:
			t.Fatalf("unexpected line %d: %s", n, line.Type)
		case n == 398:
			p.cancelUnknown(t, line.EventTime, true)
		}
		raw := bytes.ReplaceAll(line.Payload, []byte(`"account_id":"trad-ira"`), []byte(`"account_id":"DUIRA"`))
		in := event.Envelope{ID: line.ID, Type: line.Type, SchemaVersion: line.SchemaVersion, EnvelopeVersion: 1,
			EventTime: line.EventTime, RecordedAt: line.EventTime.Add(time.Millisecond), StrategyVersion: p.comp.strategyVersion,
			ConfigurationHash: p.comp.configurationHash, PayloadHash: event.HashPayload(raw), Payload: raw}
		p.request(t, in, i == 397)
	}
}

// checkRelease matches releases to plans and checks their mode. Dry-run
// Boost cancels each unsent release synthetically, while paper requests
// sending without a synthetic cancel (ADR 0026 point 3, “Mode”, as amended
// 2026-10-22, and docs/manual/engine.md, “What it does, step by step”).
// From cash, 98% of $4,000 at $400 rounds toward zero to nine SPY shares
// (docs/manual/boost.md, “The one order”).
func (p *replyPlan) checkRelease(t *testing.T, out []event.Envelope) {
	if len(out) < 3 || out[0].Type != event.TargetsDecidedEventType {
		t.Fatal("missing target, plan or release")
	}
	var target event.TargetsDecidedPayload
	decodeReplyPayload(t, out[0], &target)
	if target.Outcome != event.TargetsOutcomeDecided || target.AccountID != p.cfg.AccountID {
		t.Fatal("no target decision")
	}
	plans := map[string]event.OrderPlannedPayload{}
	var releases []event.OrderReleasedPayload
	var cancels []event.LimitOrderLifecyclePayload
	for _, d := range out[1:] {
		switch d.Type {
		case event.OrderPlannedEventType:
			var plan event.OrderPlannedPayload
			decodeReplyPayload(t, d, &plan)
			if _, ok := plans[d.ID]; ok || plan.Tag != out[0].ID {
				t.Fatal("duplicate or unrelated plan")
			}
			plans[d.ID] = plan
		case event.OrderReleasedEventType:
			var release event.OrderReleasedPayload
			decodeReplyPayload(t, d, &release)
			plan, ok := plans[release.PlanID]
			if !ok || release.Mode != p.cfg.Mode || release.Send != (p.cfg.Mode == modePaper) || release.AccountID != p.cfg.AccountID ||
				release.AccountID != plan.AccountID || release.Tag != plan.Tag || release.ClientOrderID != plan.ClientOrderID ||
				release.InstrumentID != plan.InstrumentID || release.Side != plan.Side || release.Side != event.OrderSideBuy ||
				release.Quantity != plan.Quantity || release.QuantityScale != plan.QuantityScale || release.QuantityScale != p.cfg.Execution.QuantityScale() || release.LimitPrice != plan.LimitPrice {
				t.Fatalf("release does not match plan and mode: %+v", release)
			}
			delete(plans, release.PlanID)
			releases = append(releases, release)
		case event.OrderLifecycleEventType:
			var cancel event.LimitOrderLifecyclePayload
			decodeReplyPayload(t, d, &cancel)
			if !cancel.Synthetic || cancel.Status != event.OrderLifecycleStatusCanceled || len(releases) != 1 || !cancel.Describes(releases[0]) {
				t.Fatal("expected synthetic cancel of dry release")
			}
			cancels = append(cancels, cancel)
		default:
			t.Fatalf("unexpected close decision %s", d.Type)
		}
	}
	if len(plans) > 0 || len(releases) == 0 {
		t.Fatal("expected matching releases")
	}
	if p.cfg.Mode == modeDryRun {
		if len(releases) != 1 || releases[0].Quantity != 9 || releases[0].InstrumentID != "SPY" || len(cancels) != 1 {
			t.Fatal("expected dry release of nine SPY and synthetic cancel")
		}
	} else if len(cancels) != 0 {
		t.Fatal("paper release had synthetic cancel")
	}
}

func shiftedRelease(t *testing.T, p *replyPlan) {
	p.boostOpen(t)
	p.shift(t)
	p.closeSession(t)
}

func (p *replyPlan) shift(t *testing.T) {
	var err error
	p.clearance, err = operator.RebalanceCleared(event.RebalanceClearedPayload{
		AccountID: p.cfg.AccountID, AsOf: time.Date(1999, 12, 31, 12, 0, 0, 0, time.UTC), DecisionID: "targets:test",
		ClientOrderIDs: []string{"order-1"}, Operator: "owner", Detail: "test",
	})
	startCheck(t, err)
}

func (p *replyPlan) preludes(t *testing.T) {
	seq := uint64(len(p.inputs) + 1)
	op := p.clearance.Envelope(seq, p.comp.strategyVersion, p.comp.configurationHash)
	ledger, err := event.DecodeFlexLedger([]byte(ledgerRecord("T1")))
	startCheck(t, err)
	if len(ledger) != 1 {
		t.Fatal("expected one transfer")
	}
	move := ledger[0]
	base := p.comp.configEnvelope
	base.EventTime, base.RecordedAt = move.Payload.AsOf, move.Payload.AsOf
	transfer := conclusionEnvelope(t, base, move.ID, event.CashMovementEventType, event.CashMovementTransferVersion, move.Payload)
	transfer.Source, transfer.Sequence = event.FlexSource, seq+1
	p.inputs = append(p.inputs, op, transfer)
}

func (p *replyPlan) queue(t *testing.T, o options, req replyRequest) {
	if req.at != req.sent.Sequence {
		startCheck(t, os.WriteFile(filepath.Join(o.operatorDir, p.clearance.FileName()), p.clearance.Encode(), 0o600))
		writeFile(t, o.cashLedger, ledgerRecord("T1"))
	}
}

func unshiftedRefusal(t *testing.T, p *replyPlan) {
	p.bar(t, false)
	p.cancelUnknown(t, boostSession(0), true)
}

func shiftedRefusal(t *testing.T, p *replyPlan) {
	p.bar(t, false)
	p.shift(t)
	p.cancelUnknown(t, boostSession(0), true)
}

// The duplicate bar is an ordinary unmarked error. Its immediate
// redelivery occupies no slot (ADR 0030 §§1, 3 and ADR 0027 §4).
func secondBar(t *testing.T, p *replyPlan) {
	p.withheld = true
	p.bar(t, false)
	second := p.inputs[1]
	second.ID = "bar:second"
	p.request(t, second, true)
	repeat := p.requests[1]
	repeat.repeat = true
	p.requests = append(p.requests, repeat)
	p.mark(t, true)
	p.closeSession(t)
}
