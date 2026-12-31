package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// Choose the recorder from the fixture's declared mode. Losing the marker
// in a wrapper must fail an enabled test before Apply (ADR 0030 §§1, 3).
func testRecorderKind(enabled bool) recorderKind {
	if enabled {
		return accountStateRecorder
	}
	return plainDurableRecorder
}

func testRecorder(t *testing.T, enabled bool, h replay.Handler, log *journal.LogWriter) *journal.Recorder {
	t.Helper()
	newRecorder, err := testRecorderKind(enabled).constructor(h)
	startCheck(t, err)
	return newRecorder(log)
}

func startCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func startJSON(t *testing.T, p any) []byte {
	t.Helper()
	raw, err := json.Marshal(p)
	startCheck(t, err)
	return raw
}

type startFixture struct {
	realBoost bool
	opts      options
	prior     []byte
	cfg       event.TargetWeightConfigurationPayload
	approval  event.OperatorRunApprovedPayload
	group     event.StateGroup
}

func firstFixture(t *testing.T, strategy, variant string) startFixture {
	dir := t.TempDir()
	var f startFixture
	var prior string
	switch strategy {
	case "boost":
		f.opts = boostOptions(t, dir)
		switch variant {
		case "config":
		case "empty":
			f.opts.mode = modePaper
			f.opts.configPath = writeBoostConfiguration(t, dir, modePaper, "DUfixture")
			f.opts.approvalPath = writeFirstRunApproval(t, "DUfixture")
		default:
			prior = f.opts.logPath
			f.opts.approvalPath = boostStartApproval(t, f.opts, variant)
			f.opts.asOf = laterAsOf
		}
	case "momentum":
		switch variant {
		case "config":
			f.opts = momentumOptions(t, dir)
		case "empty":
			f.opts, _ = paperMomentumOptions(t, dir)
		default:
			prior, f.opts = momentumStartApproval(t, variant == "carried-later-input")
		}
	}
	f.cfg = boostConfiguration(t, f.opts.configPath)
	if f.opts.approvalPath != "" {
		a, err := readApproval(f.opts.approvalPath)
		startCheck(t, err)
		f.approval = a
		if a.FirstRun() != (variant == "empty") || a.AccountID != f.cfg.AccountID {
			t.Fatal("wrong approval fixture")
		}
	}
	switch variant {
	case "latched":
		if f.approval.Boost.Latched == nil || !*f.approval.Boost.Latched {
			t.Fatal("approval must carry the true latch")
		}
	case "attempted", "retired":
		inc := f.approval.IncidentInForce
		retired := 0
		if variant == "retired" {
			retired = 1
		}
		if inc == nil || inc.IncidentID != "engine-state:joint:1" || inc.State != event.EngineStateHalted ||
			inc.SaleAttempted == nil || *inc.SaleAttempted != (variant == "attempted") ||
			inc.SaleRetiredAttempts != retired || len(inc.SaleSettlements) != retired {
			t.Fatalf("approval does not state the %s sale", variant)
		}
	case "empty":
		if f.opts.mode != modePaper || f.approval.StartingBook == nil ||
			(strategy == "momentum" && (f.approval.Momentum == nil || f.approval.Momentum.RebalanceInProgress != nil)) {
			t.Fatal("expected first paper run with starting book and no carry")
		}
	}
	if prior != "" {
		f.prior = readFile(t, prior)
		if filepath.Base(prior) != f.approval.PreviousLog || recoverFile(t, prior).FinalRecordHash != f.approval.PreviousLogFinalHash {
			t.Fatal("approval does not identify prior log")
		}
		if strategy == "momentum" {
			f.group = f.decisionGroup(t, variant == "carried-later-input")
		}
	}
	return f
}

// Each twin starts with identical prior evidence in an independent directory
// (ADR 0027, amended 2026-10-17).
func (f startFixture) isolated(t *testing.T) options {
	o := f.opts
	dir := t.TempDir()
	if f.prior != nil {
		startCheck(t, os.WriteFile(filepath.Join(dir, f.approval.PreviousLog), f.prior, 0o600))
	}
	o.logPath = filepath.Join(dir, "second.log")
	o.outPath = filepath.Join(t.TempDir(), "second.journal")
	o.socketPath = filepath.Join(shortSocketDir(t), "new", "s")
	return o
}

func boostStartApproval(t *testing.T, o options, variant string) string {
	a := event.OperatorRunApprovedPayload{AccountID: "joint", ApprovedBy: "owner",
		ApprovedAt: time.Date(2026, time.October, 17, 13, 0, 0, 0, time.UTC),
		Boost:      event.BoostStateInForce{Latched: new(variant == "latched")}}
	if variant == "latched" || variant == "unlatched" {
		a.PreviousLog = "earlier.log"
		a.PreviousLogFinalHash = "sha256:" + event.HashPayload([]byte("synthetic earlier log"))
		r := recordedApprovalLog(t, o.logPath, o, a, func(*event.Envelope) {})
		end, err := restart.ReadEndState(r.Entries, a.AccountID, filepath.Base(o.logPath))
		startCheck(t, err)
		if end.Latched != *a.Boost.Latched {
			t.Fatal("prior Boost run ended with the wrong latch")
		}
		return writeApproval(t, filepath.Dir(o.logPath), filepath.Base(o.logPath), r.FinalRecordHash, end.Latched)
	}
	comp, err := compose(o.configPath, o.build, mustAsOf(t, o.asOf))
	startCheck(t, err)
	halt, sale := incidentSale(t, a.AccountID)
	a.PreviousLog = filepath.Base(o.logPath)
	incident := &event.IncidentInForce{IncidentID: halt.ID, State: event.EngineStateHalted, SaleAttempted: new(variant == "attempted")}
	a.IncidentInForce = incident
	decisions := []event.Envelope{halt}
	if variant == "retired" {
		id := orderplan.SaleClientOrderID(halt.ID, "SPY")
		var p event.OrderPlannedPayload
		startCheck(t, event.DecodeStrict(sale.Payload, &p))
		p.ClientOrderID = id
		sale.ID, sale.Payload = "order-planned:"+id, startJSON(t, p)
		release := event.OrderReleasedPayload{AccountID: a.AccountID, PlanID: sale.ID, Tag: halt.ID, ClientOrderID: id,
			InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 1, LimitPrice: 99, Mode: modePaper, Send: true,
			Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100, OrdersInDecision: 1}}
		decisions = append(decisions, sale, event.Envelope{ID: "order-released:" + id, Type: event.OrderReleasedEventType,
			SchemaVersion: event.OrderReleasedSchemaVersion, Payload: startJSON(t, release)})
		incident.SaleRetiredAttempts = 1
		incident.SaleSettlements = []event.NeverSentSettlement{{
			Log: a.PreviousLog, Run: comp.configEnvelope.ID + "@" + comp.configEnvelope.RecordedAt.Format(time.RFC3339Nano),
			InputID: "session:1", Evidence: event.NeverSentUnmarked,
			Retirement: event.OrderRetiredPayload{AccountID: a.AccountID, ClientOrderID: id,
				InstrumentID: "SPY", Side: event.OrderSideSell, Quantity: 1, LimitPrice: 99,
				Reason: event.OrderRetiredByOwnerReason, Detail: "ended before send",
				RetiredBy: "owner", RetiredAt: a.ApprovedAt.Add(-time.Hour)},
		}}
	}
	a.PreviousLogFinalHash = craftedLog(t, o.logPath, comp, decisions...).FinalRecordHash
	return writeJSON(t, "approval.json", a)
}

func priorMonth(t *testing.T, later bool) (options, event.TargetWeightConfigurationPayload) {
	if !later {
		dir, log, cfg, path := runPaperMonthMidRebalance(t)
		o := momentumOptions(t, dir)
		o.mode, o.configPath, o.logPath = modePaper, path, log
		return o, cfg
	}
	o, cfg := paperMomentumOptions(t, t.TempDir())
	stop := startEngine(t, o)
	feed := newMomentumFeed(t, o.socketPath, cfg, o.build, 3)
	month := readMonth(t, momentumMonthPath)
	for _, in := range month {
		feed.send(in)
	}
	n := len(feed.decisions)
	feed.send(laterMark(t, month))
	if len(feed.decisions) != n {
		t.Fatal("extra mark emitted decisions")
	}
	startCheck(t, feed.client.Close())
	startCheck(t, stop())
	return o, cfg
}

func laterMark(t *testing.T, month []fixtureInput) fixtureInput {
	mark := month[len(month)-2]
	var p event.MarkRecordedPayload
	startCheck(t, event.DecodeStrict(mark.Payload, &p))
	if mark.Type != event.MarkRecordedEventType || mark.SchemaVersion != 1 || p.InstrumentID != "SPY" {
		t.Fatal("expected the month's last SPY mark")
	}
	mark.ID = "mark:SPY:after-close"
	mark.EventTime = month[len(month)-1].EventTime.Add(time.Second)
	p.AsOf = mark.EventTime
	mark.Payload = startJSON(t, p)
	return mark
}

func momentumStartApproval(t *testing.T, later bool) (string, options) {
	o, cfg := priorMonth(t, later)
	r := recoverFile(t, o.logPath)
	name := filepath.Base(o.logPath)
	end, err := restart.ReadEndState(r.Entries, cfg.AccountID, name)
	startCheck(t, err)
	if end.Rebalance == nil || end.Rebalance.Phase != event.RebalancePhaseBuysWorking || len(end.Rebalance.ClientOrderIDs) == 0 {
		t.Fatal("prior month did not leave working buys")
	}
	a, err := restart.ProposeApproval(end, restart.ApprovalRequest{AccountID: cfg.AccountID, PreviousLog: name,
		PreviousLogFinalHash: r.FinalRecordHash, ApprovedBy: "owner",
		ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC)})
	startCheck(t, err)
	if !reflect.DeepEqual(a.Momentum.RebalanceInProgress, end.Rebalance) {
		t.Fatal("approval changed the working rebalance")
	}
	o.asOf = "2025-02-03T21:00:00Z"
	o.approvalPath = writeJSON(t, "approval.json", a)
	return o.logPath, o
}

type startLine struct {
	Record *journal.Record `json:"record"`
	Commit *struct {
		Sequence   uint64 `json:"sequence"`
		RecordHash string `json:"record_hash"`
	} `json:"commit"`
}

// Read both commits from the verified prior log, independently of replay (ADR 0030 §2).
func (f startFixture) decisionGroup(t *testing.T, later bool) event.StateGroup {
	r, err := journal.RecoverLog(bytes.NewReader(f.prior))
	startCheck(t, err)
	reb := f.approval.Momentum.RebalanceInProgress
	var group, final event.StateGroup
	var input event.Envelope
	var found bool
	var buys []string
	for _, line := range bytes.Split(f.prior, []byte("\n"))[1:] {
		if bytes.HasPrefix(line, []byte(`{"stopped":`)) || len(line) == 0 {
			continue
		}
		var l startLine
		startCheck(t, event.DecodeStrict(line, &l))
		if c := l.Commit; c != nil {
			final = event.StateGroup{LogID: "prior-month", CommitSequence: c.Sequence, RecordHash: c.RecordHash}
			if found {
				group = final
				found = false
			}
			continue
		}
		e := l.Record.Envelope
		if l.Record.Kind == journal.KindInput {
			input = e
			continue
		}
		if e.Type == event.TargetsDecidedEventType && e.ID == reb.DecisionID {
			if input.Type != event.SessionClosedEventType || input.ID != "session:2025-01-31" || !e.EventTime.Equal(reb.DecisionTime) {
				t.Fatal("rebalance is not from the January close")
			}
			found = true
		}
		if found && e.Type == event.OrderReleasedEventType {
			var release event.OrderReleasedPayload
			startCheck(t, event.DecodeStrict(e.Payload, &release))
			if !release.Send || release.Side != event.OrderSideBuy || release.Tag != reb.DecisionID {
				t.Fatal("unexpected release in close group")
			}
			buys = append(buys, release.ClientOrderID)
		}
	}
	slices.Sort(buys)
	if r.Torn != nil || !r.Stopped || group.CommitSequence == 0 || final.RecordHash != r.FinalRecordHash || !slices.Equal(buys, reb.ClientOrderIDs) {
		t.Fatal("rebalance commit, final hash or working IDs disagree with prior log")
	}
	if later {
		if group.CommitSequence+1 != final.CommitSequence || group.RecordHash == final.RecordHash ||
			input.Type != event.MarkRecordedEventType || input.SchemaVersion != 1 || input.ID != "mark:SPY:after-close" ||
			!input.EventTime.After(reb.DecisionTime) || !input.EventTime.Before(mustAsOf(t, f.opts.asOf)) {
			t.Fatal("later mark must commit alone after the rebalance")
		}
	} else if group != final {
		t.Fatal("rebalance was not the final group")
	}
	prefix := r.Entries[:group.CommitSequence]
	end, err := restart.ReadEndState(prefix, f.cfg.AccountID, f.approval.PreviousLog)
	startCheck(t, err)
	if !reflect.DeepEqual(end.Rebalance, reb) {
		t.Fatal("rebalance changed after the close")
	}
	return group
}

// The refusal is inside the writer, after preflight but before restoration
// (ADR 0027, amended 2026-10-17).
type startProbe struct {
	*targetweight.Handler
	reject         bool
	armed          bool
	armedAtOpening bool
	applied        []event.Envelope
	prefix         []event.Envelope
	cause          error
	builds         []targetweight.StateResult
}

func (p *startProbe) AwaitApproval() {
	p.armed = true
	p.Handler.AwaitApproval()
}

func (p *startProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	if len(p.applied) == 0 {
		p.armedAtOpening = p.armed
	}
	p.applied = append(p.applied, in)
	if in.Type == event.OperatorRunApprovedEventType && p.reject {
		in.ConfigurationHash = event.HashPayload([]byte("different configuration"))
	}
	out, err := p.Handler.Apply(ctx, in)
	p.prefix, p.cause = slices.Clone(out), err
	return out, err
}

// Only synthetic facts for the first group after configuration (ADR 0030 §§1–2).
func (f startFixture) build(r targetweight.StateResult) (event.AccountStatePayload, error) {
	cfg := f.cfg
	in := r.Input
	a, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
	if err != nil {
		return event.AccountStatePayload{}, err
	}
	accepted := r.ApprovalDisposition == "accepted"
	p := f.initialState(in)
	s := &p.Standing[0]
	if cfg.StrategyID == "boost" {
		p.Strategy.Boost = &event.StateBoost{Latched: accepted && *a.Boost.Latched, UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
		if incident := a.IncidentInForce; accepted && incident != nil {
			s.State, s.IncidentID = incident.State, &incident.IncidentID
			p.Sales = []event.StateSale{{TagID: incident.IncidentID, TagKind: "incident", InstrumentID: "SPY", Trigger: "exit",
				Attempted: *incident.SaleAttempted, AttemptNumber: 1, RetiredCount: uint64(incident.SaleRetiredAttempts),
				Evidence: []event.StateSaleEvidence{{Kind: "approval", RecordID: in.ID}}}}
		}
	} else {
		p.Releases = []event.StateRelease{}
		p.CashAccount = []event.StateCashAccount{{AccountID: cfg.AccountID, CashRule: cfg.Execution.CashRule}}
		p.Strategy.Momentum = &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}
		if b := a.Momentum.RebalanceInProgress; accepted && b != nil {
			p.Strategy.Momentum.Rebalance = &event.StateRebalance{DecisionID: b.DecisionID, DecisionTime: b.DecisionTime, Phase: b.Phase,
				WorkingOrderIDs: b.ClientOrderIDs, Carried: true,
				FollowApproval: &event.StateOrigin{ApprovalLink: event.StateApprovalLink{PreviousLog: a.PreviousLog, PreviousLogFinalHash: a.PreviousLogFinalHash},
					EarlierGroup: f.group}}
		}
	}
	return p, nil
}

func (f startFixture) initialState(in event.Envelope) event.AccountStatePayload {
	cfg := f.cfg
	s := event.StateStanding{AccountID: cfg.AccountID, State: "normal", MarginLevel: "clear",
		ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{},
		ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{}}
	p := event.AccountStatePayload{AccountID: cfg.AccountID, StrategyID: cfg.StrategyID, InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		Orders: []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
		Sales: []event.StateSale{}, PendingCash: []event.StatePendingCash{}}
	for _, basis := range []string{"cumulative", "daily", "gate"} {
		p.Book = append(p.Book, event.StateBook{Basis: basis, Positions: []event.StatePosition{},
			InterveningCashlessSnapshotIDs: []string{},
			FillsThroughBasis:              []event.StateFillReference{}, WindowFills: []event.StateFillReference{}})
	}
	p.Standing = []event.StateStanding{s}
	return p
}

// Record each write separately. Only a successful Sync advances the crash copy (ADR 0027 §§2–5).
type startSink struct {
	mu sync.Mutex
	journal.SyncWriter
	writes     [][]byte
	flushed    [][]byte
	calls      []string
	beforeSync func()
	completed  atomic.Uint64
}

func (s *startSink) Write(raw []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.SyncWriter.Write(raw)
	s.writes = append(s.writes, bytes.Clone(raw[:n]))
	s.calls = append(s.calls, "write")
	return n, err
}

func (s *startSink) Sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.beforeSync != nil {
		s.beforeSync()
	}
	if err := s.SyncWriter.Sync(); err != nil {
		return err
	}
	s.calls = append(s.calls, "sync")
	s.flushed = append(s.flushed, bytes.Join(s.writes, nil))
	s.completed.Add(1)
	return nil
}

func (f startFixture) instrument(t *testing.T, comp composition, enabled, reject bool) (*startProbe, replay.Handler) {
	t.Helper()
	if _, ok := comp.handler.(journal.AccountStateWriter); ok {
		t.Error("installed composition opted into state")
	}
	p := &startProbe{Handler: comp.handler.(*targetweight.Handler), reject: reject}
	var outer replay.Handler = p
	if enabled {
		build := f.build
		if f.realBoost {
			build = targetweight.BoostState(p.Handler)
		}
		outer = targetweight.WithAccountState(p, func(result targetweight.StateResult) (event.AccountStatePayload, error) {
			if len(p.applied) != 2 || p.applied[1].ID != result.Input.ID {
				t.Error("builder called outside the completed opening input")
			}
			p.builds = append(p.builds, result)
			return build(result)
		})
	}
	if _, ok := outer.(journal.AccountStateWriter); ok != enabled {
		t.Errorf("recorder handler opt-in = %t before Apply, want %t", ok, enabled)
	}
	return p, outer
}

type startTrace struct {
	probe  *startProbe
	sink   startSink
	output bytes.Buffer
}

func (r *startTrace) Write(raw []byte) (int, error) {
	if bytes.Contains(raw, []byte("recorded the owner")) {
		r.sink.calls = append(r.sink.calls, "approval")
	}
	if bytes.Contains(raw, []byte("listening on ")) {
		r.sink.calls = append(r.sink.calls, "ready")
	}
	return r.output.Write(raw)
}

// Serial only. The engine stops before either override is restored (ADR 0029 §2).
func (f startFixture) install(t *testing.T, enabled, reject bool, r *startTrace) func() {
	restore := f.installWriter(&r.sink, enabled, func(comp composition) replay.Handler {
		var outer replay.Handler
		r.probe, outer = f.instrument(t, comp, enabled, reject)
		return outer
	})
	t.Cleanup(restore)
	return restore
}

// The caller owns restoration once the engine has stopped (ADR 0027).
func (f startFixture) installWriter(sink *startSink, enabled bool, wrap func(composition) replay.Handler) func() {
	original, oldSink := liveStrategies, durableLogSink
	restore := func() { liveStrategies, durableLogSink = original, oldSink }
	liveStrategies = slices.Clone(original)
	durableLogSink = func(file *os.File) journal.SyncWriter { sink.SyncWriter = oldSink(file); return sink }
	for i, s := range original {
		if s.id != f.cfg.StrategyID {
			continue
		}
		liveStrategies[i].compose = func(path string, raw []byte, build string, at time.Time) (composition, error) {
			comp, err := s.compose(path, raw, build, at)
			if err == nil {
				comp.handler = wrap(comp)
				comp.recorder = testRecorderKind(enabled)
			}
			return comp, err
		}
	}
	return restore
}
