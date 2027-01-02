package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

type openingStream struct {
	*fsCase
	probe  *startProbe
	sink   startSink
	log    memoryLog
	rec    *journal.Recorder
	engine *replay.Engine
	// substitute, when set, changes the result the builder sees after the
	// handler has accepted and recorded the original approval.
	substitute func(*targetweight.StateResult)
}

// Restore both overrides before any Apply. Each run, including resume,
// owns its handler, builder, recorder and sink (ADR 0030 §§1–2).
func newOpeningStream(t *testing.T, f startFixture, resume bool) *openingStream {
	t.Helper()
	s := &openingStream{}
	restore := f.installWriter(&s.sink, true, func(comp composition) replay.Handler {
		p := &startProbe{Handler: comp.handler.(*targetweight.Handler)}
		s.probe = p
		builder := targetweight.MomentumState
		if comp.strategyID == event.TargetWeightStrategyBoost {
			builder = targetweight.BoostState
		}
		build := builder(p.Handler)
		return targetweight.WithAccountState(p, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
			p.builds = append(p.builds, r)
			if s.substitute != nil {
				s.substitute(&r)
			}
			return build(r)
		})
	})
	defer restore()
	s.fsCase = fsOpen(t, f)
	if s.probe == nil || s.comp.recorder != accountStateRecorder {
		t.Fatal("writer and recorder must opt in together")
	}
	s.sink.SyncWriter = &s.log
	log, err := journal.CreateLog(&s.sink, logHeader(s.comp))
	startCheck(t, err)
	s.rec = testRecorder(t, true, s.comp.handler, log)
	s.engine, err = replay.New(s.rec)
	startCheck(t, err)
	var a *event.OperatorRunApprovedPayload
	if resume {
		if f.opts.approvalPath != "" {
			a = &f.approval
		}
	} else {
		a, err = freshRunApproval(f.isolated(t), s.comp)
		startCheck(t, err)
		if (a != nil) != (f.opts.approvalPath != "") || a != nil && !reflect.DeepEqual(*a, f.approval) {
			t.Fatal("preflight differs from supplied approval")
		}
	}
	startCheck(t, armApproval(s.comp.handler, a))
	return s
}

func (s *openingStream) apply(t *testing.T, in event.Envelope) {
	t.Helper()
	_, err := s.engine.Apply(t.Context(), in)
	startCheck(t, err)
}

func (s *openingStream) calendar(t *testing.T, seq uint64) event.Envelope {
	t.Helper()
	raw := startJSON(t, event.SessionCalendarPayload{Source: "fixture", Sessions: []string{"2025-01-02", "2025-01-03"}})
	in := s.envelope(t, "calendar", event.SessionCalendarEventType, event.SessionCalendarSchemaVersion, s.last().EventTime, raw)
	in.Sequence = seq
	return in
}

func (s *openingStream) checkOpening(t *testing.T, disposition string) []byte {
	t.Helper()
	crash := s.sink.flushed[len(s.sink.flushed)-1]
	r := readStart(t, crash, false, false)
	checkStartWrites(t, &s.sink, r)
	if s.rec.Failed() || !bytes.Equal(s.log.Bytes(), crash) || len(s.probe.applied) != 2 || len(s.probe.builds) != 1 {
		t.Fatal("expected a single completed opening")
	}
	input := s.probe.applied[1]
	compareStartEnvelope(t, r.Entries[1].Envelope, input)
	want := s.initialState(input)
	want.Start = &event.StateStart{ConfigurationInputID: s.comp.configEnvelope.ID, ApprovalDisposition: disposition}
	n := 3
	accepted := disposition == "accepted"
	if accepted {
		want.Start.AcceptedApprovalID = &input.ID
		want.Standing[0].AcceptedApprovalID = &input.ID
		compareStartEnvelope(t, input, s.inputs[1])
	}
	// Momentum records the acceptance before the opening state; Boost
	// emits none (ADR 0030 §1).
	momentumAccepted := accepted && s.cfg.StrategyID != "boost"
	if momentumAccepted {
		n++
	}
	if len(r.Entries) != n {
		t.Fatalf("got %d records, want %d", len(r.Entries), n)
	}
	if momentumAccepted {
		if len(s.probe.prefix) != 1 || s.probe.prefix[0].Type != event.RunApprovalAcceptedEventType {
			t.Fatal("approval never accepted at Apply")
		}
		compareStartEnvelope(t, r.Entries[2].Envelope, replay.Stamp(input, s.probe.prefix[0], 1))
	}
	d := r.Entries[n-1].Envelope
	if d.ID != "account-state:2" || d.Type != event.AccountStateEventType || d.ConfigurationHash != event.TargetWeightConfigurationHash(s.cfg) {
		t.Fatal("wrong opening stamp")
	}
	state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	startCheck(t, err)
	if !reflect.DeepEqual(state.Start, want.Start) || state.PreviousStateID != nil {
		t.Fatal("opening references a different start or predecessor")
	}
	if s.cfg.StrategyID == "boost" {
		checkBoostOpeningFacts(t, s.startFixture, state, want.Start.AcceptedApprovalID)
		return crash
	}
	want.Strategy.Momentum = &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}
	want.Releases = []event.StateRelease{}
	cash := event.StateCashAccount{AccountID: s.cfg.AccountID, CashRule: s.cfg.Execution.CashRule}
	if v := s.cfg.Execution.AccountType; v != "" {
		cash.AccountType = &v
	}
	if cash.CashRule == "cash-account" {
		cash.Settlement = &event.StateSettlement{WindowDays: 7, FillIDs: []string{}}
	}
	want.CashAccount = []event.StateCashAccount{cash}
	if accepted {
		// The owner's book starts both comparisons at approval time, in
		// whole shares; the gate book stays empty (ADR 0030 §2).
		book := s.approval.StartingBook
		for i := range 2 {
			b := &want.Book[i]
			b.SourceID, b.SourceSequence, b.Cutoff = &input.ID, new(uint64(2)), &s.approval.ApprovedAt
			b.Currency, b.TotalCashRead, b.TotalCash = &book.Currency, true, &book.TotalCash
			for _, p := range book.Positions {
				b.Positions = append(b.Positions, event.StatePosition{InstrumentID: p.InstrumentID, Quantity: p.Quantity})
			}
		}
	}
	if !reflect.DeepEqual(state, want) {
		t.Fatalf("opening differs from stated facts: got %s, want %s", d.Payload, startJSON(t, want))
	}
	return crash
}

func (s *openingStream) noCommit(t *testing.T, in event.Envelope, reason string) error {
	t.Helper()
	before := bytes.Clone(s.log.Bytes())
	flushed := len(s.sink.flushed)
	out, err := s.engine.Apply(t.Context(), in)
	requireText(t, err, reason, "missing final "+event.AccountStateEventType)
	if _, ok := s.rec.Committed(in.ID); ok || !s.rec.Failed() || len(out) != 0 || !bytes.Equal(before, s.log.Bytes()) || len(s.sink.flushed) != flushed {
		t.Fatal("failed group committed or released a prefix")
	}
	return err
}

// Input three must leave the committed group through input two byte-identical,
// ending in account-state:2. Record and input sequences differ (ADR 0030 §1).
// The positions-version snapshot carries no cash, so Boost cannot state
// its cumulative basis even with the owner's starting book (ADR 0030 §2).
func (s *openingStream) refuseThird(t *testing.T) {
	t.Helper()
	var in event.Envelope
	reason := "cannot state this input"
	if s.cfg.StrategyID == "boost" {
		at := s.last().EventTime
		p := event.AccountPositionsSnapshotPayload{AccountID: s.cfg.AccountID, AsOf: at, Currency: "USD", NetLiquidation: 10000, Positions: []event.AccountPosition{}}
		in = s.envelope(t, "snapshot", event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, at, startJSON(t, p))
		reason = "cannot state the Boost cumulative basis for snapshot " + in.ID + ": its reconciliation boundary is not built"
	} else {
		in = s.calendar(t, 3)
		in.ID = "next-calendar"
	}
	_ = s.noCommit(t, in, reason)
	if s.probe.cause != nil || len(s.probe.builds) != 2 || s.probe.builds[1].Input.Sequence != 3 {
		t.Fatalf("input three never reached construction: %v", s.probe.cause)
	}
}

// Each handler keeps its own accepted-approval record, so interleaved
// accepted runs state their own books (ADR 0030 §§1–2).
func TestMomentumStatePerRun(t *testing.T) {
	t.Run("dry", func(t *testing.T) {
		other := dryMomentumOpening(t, true)
		other.cfg.AccountID = "DUOTHER"
		other.opts.configPath = writeJSON(t, "other.json", other.cfg)
		checkOpeningStreams(t, dryMomentumOpening(t, false), other)
	})
	t.Run("accepted", func(t *testing.T) {
		other := firstFixture(t, "momentum", "empty")
		other.cfg.AccountID, other.approval.AccountID = "DUOTHER", "DUOTHER"
		other.cfg.Execution.CashRule, other.cfg.Execution.AccountType = event.CashRuleCashAccount, event.AccountTypeCash
		other.opts.configPath = writeJSON(t, "other.json", other.cfg)
		other.approval.StartingBook.TotalCash = 0
		other.opts.approvalPath = writeJSON(t, "other-approval.json", other.approval)
		checkOpeningStreams(t, firstFixture(t, "momentum", "empty"), other)
	})
}

func TestStatePerRun(t *testing.T) {
	t.Run("cross_strategy", func(t *testing.T) {
		checkOpeningStreams(t, dryMomentumOpening(t, false), firstFixture(t, "boost", "empty"))
	})
	t.Run("cross_strategy_accepted", func(t *testing.T) {
		checkOpeningStreams(t, firstFixture(t, "momentum", "empty"), firstFixture(t, "boost", "empty"))
	})
}

// A run with an approval opens accepted; a Momentum run without one opens
// dry with a calendar (ADR 0030 §§1–2).
func (s *openingStream) openingInputs(t *testing.T) string {
	t.Helper()
	if s.cfg.StrategyID == "boost" || s.opts.approvalPath != "" {
		return "accepted"
	}
	s.inputs = append(s.inputs, s.calendar(t, 2))
	return "dry"
}

func checkOpeningStreams(t *testing.T, first, other startFixture) {
	t.Helper()
	fixtures := []startFixture{first, other}
	var isolated [2][]byte
	for i, f := range fixtures {
		s := newOpeningStream(t, f, false)
		disposition := s.openingInputs(t)
		for _, in := range s.inputs {
			s.apply(t, in)
		}
		isolated[i] = s.checkOpening(t, disposition)
		s.refuseThird(t)
	}
	streams := []*openingStream{newOpeningStream(t, fixtures[0], false), newOpeningStream(t, fixtures[1], false)}
	dispositions := []string{streams[0].openingInputs(t), streams[1].openingInputs(t)}
	for i := range 2 {
		for _, s := range streams {
			s.apply(t, s.inputs[i])
		}
	}
	for i, s := range streams {
		if !bytes.Equal(isolated[i], s.checkOpening(t, dispositions[i])) {
			t.Fatalf("interleaving changed %s", s.cfg.AccountID)
		}
		s.refuseThird(t)
	}
}

func dryMomentumOpening(t *testing.T, cash bool) startFixture {
	t.Helper()
	f := firstFixture(t, "momentum", "config")
	f.cfg.Execution.CashRule = event.CashRuleTotal
	if cash {
		f.cfg.Execution.AccountType, f.cfg.Execution.CashRule = event.AccountTypeCash, event.CashRuleCashAccount
	}
	f.opts.configPath = writeJSON(t, "dry.json", f.cfg)
	return f
}

// Reuse the paper month's working buys and the mark after its last close.
// Both comparison cases end at the first approval, before any fills.
// Preflight checks each prior log and hash (ADR 0027, amended 2026-10-17).
func priorMomentumOpening(t *testing.T, kind string) startFixture {
	t.Helper()
	f := firstFixture(t, "momentum", "empty")
	var r journal.Recovery
	switch kind {
	case "halted_unscoped", "degraded_scoped":
		p := event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"}
		if kind == "degraded_scoped" {
			p.State, p.OrdersUnknown = event.EngineStateDegraded, true
			p.ScopeInstrumentIDs = []string{"HHH"}
			p.ScopeCashComponents = []string{event.ReconciliationComponentCash}
			p.ScopeOrderIDs = []string{"tw-earlier"}
			p.ScopeOrderInstruments = []event.OrderInstrument{{OrderID: "tw-earlier", InstrumentID: "ZZZ"}}
		}
		d := event.Envelope{ID: "engine-state:" + f.cfg.AccountID + ":1", Type: event.EngineStateEventType,
			SchemaVersion: p.RecordVersion(), Payload: fsPayload(t, p.RecordVersion(), p)}
		r = craftedLog(t, f.opts.logPath, fsOpen(t, f).comp, d)
		f.prior = readFile(t, f.opts.logPath)
	case "prior_basis", "fresh_book":
		c := fsOpen(t, f)
		r, f.prior = c.control(t, c.inputs)
	default:
		c := fsPaper(t, "momentum", false)
		if kind == "later_input" {
			m := laterMark(t, readMonth(t, momentumMonthPath))
			c.inputs = append(c.inputs, c.envelope(t, m.ID, m.Type, m.SchemaVersion, m.EventTime, m.Payload))
		}
		r, f.prior = c.control(t, c.inputs)
	}
	name := filepath.Base(f.opts.logPath)
	end, err := restart.ReadEndState(r.Entries, f.cfg.AccountID, name)
	startCheck(t, err)
	a, err := restart.ProposeApproval(end, restart.ApprovalRequest{
		AccountID: f.cfg.AccountID, PreviousLog: name, PreviousLogFinalHash: r.FinalRecordHash,
		ApprovedBy: "owner", ApprovedAt: time.Date(2025, 2, 4, 13, 0, 0, 123456789, time.UTC)})
	startCheck(t, err)
	switch kind {
	case "halted_unscoped", "degraded_scoped":
		if a.IncidentInForce == nil || end.Rebalance != nil || (kind == "degraded_scoped") != a.IncidentInForce.OrdersUnknown {
			t.Fatal("incorrect previous incident")
		}
		a.StartingBook = f.approval.StartingBook
	case "prior_basis", "fresh_book":
		if end.Rebalance != nil || a.StartingBook != nil {
			t.Fatal("expected only a missing comparison basis")
		}
		if kind == "fresh_book" {
			a.StartingBook = &event.StartingBook{Currency: "USD", Positions: []event.AccountPosition{}}
		}
	default:
		if end.Rebalance == nil || end.Rebalance.Phase != event.RebalancePhaseBuysWorking {
			t.Fatal("missing working buys")
		}
		last := r.Entries[len(r.Entries)-1].Envelope
		if kind == "later_input" && (last.ID != "mark:SPY:after-close" || !last.EventTime.After(end.Rebalance.DecisionTime)) {
			t.Fatal("expected a committed mark after the working buys")
		}
		if kind == "stated_book" {
			a.StartingBook = f.approval.StartingBook
		}
	}
	f.opts.asOf = "2025-02-03T21:00:00Z"
	f.approval = a
	f.opts.approvalPath = writeJSON(t, "fresh.json", a)
	return f
}

// A dry calendar or an accepted approval that matches the handler's record
// commits its opening, and crash replay reproduces it byte for byte
// (ADR 0030 §§1–2, 4).
func replayMomentumOpening(t *testing.T, f startFixture, disposition string) []byte {
	t.Helper()
	s := newOpeningStream(t, f, false)
	s.apply(t, s.inputs[0])
	if disposition == "accepted" {
		s.apply(t, s.inputs[1])
	} else {
		s.apply(t, s.calendar(t, 2))
	}
	crash := bytes.Clone(s.checkOpening(t, disposition))
	resumed := newOpeningStream(t, f, true)
	startCheck(t, resumeRun(t.Context(), resumed.engine, resumed.rec, readStart(t, crash, false, false)))
	if !bytes.Equal(crash, resumed.checkOpening(t, disposition)) {
		t.Fatal("opening changed on crash replay")
	}
	return crash
}

// acceptedMismatch is the refusal of an accepted opening whose approval
// differs from the one the handler accepted (ADR 0030 §§1–2).
const acceptedMismatch = "does not match the approval the handler accepted"

// substituteBook hands the builder a different starting book after the
// handler accepted the original. With keepHash the supplied payload hash
// stays the original's, so only hashing the bytes can catch it.
func substituteBook(t *testing.T, keepHash bool) func(*targetweight.StateResult) {
	return func(r *targetweight.StateResult) {
		in := &r.Input
		if in.Type != event.OperatorRunApprovedEventType {
			return
		}
		edited := bytes.Replace(in.Payload, []byte(`"total_cash":10000`), []byte(`"total_cash":10001`), 1)
		if bytes.Equal(edited, in.Payload) {
			t.Error("approval payload lacks the starting cash to substitute")
		}
		in.Payload = edited
		if !keepHash {
			in.PayloadHash = event.HashPayload(edited)
		}
	}
}

func checkMissingGroup(t *testing.T, kind, missing string) {
	t.Helper()
	checkAcceptedStops(t, priorMomentumOpening(t, kind), "earlier group undecided for "+missing, nil)
}

// The engine accepts the approval but the opening cannot be stated, so only
// the configuration is committed and the writer stops (ADR 0030 §§1–3).
// substitute, when set, changes what the builder sees after acceptance.
func checkAcceptedStops(t *testing.T, f startFixture, reason string, substitute func(*targetweight.StateResult)) *openingStream {
	t.Helper()
	s := newOpeningStream(t, f, false)
	s.substitute = substitute
	s.apply(t, s.inputs[0])
	_ = s.noCommit(t, s.inputs[1], reason)
	if s.probe.cause != nil || len(s.probe.prefix) != 1 || s.probe.prefix[0].Type != event.RunApprovalAcceptedEventType || len(s.probe.builds) != 1 {
		t.Fatal("approval never accepted at Apply")
	}
	compareStartEntries(t, s.rec.Entries(), []journal.Entry{
		{Kind: journal.KindInput, Envelope: s.inputs[0]},
		{Kind: journal.KindInput, Envelope: s.inputs[1]},
		{Kind: journal.KindDecision, Envelope: replay.Stamp(s.inputs[1], s.probe.prefix[0], 1)},
	})
	s.configOnly(t)
	// The recorder has already stopped. Probe the writer directly so the
	// recorder's refusal cannot mask a later Apply (ADR 0030 §§2–3).
	out, err := s.comp.handler.Apply(t.Context(), s.calendar(t, 3))
	requireText(t, err, "no usable starting state")
	if len(out) != 0 || len(s.probe.applied) != 2 || len(s.probe.builds) != 1 {
		t.Fatal("writer continued after unusable start")
	}
	return s
}

// A synthetic builder states this accepted opening independently of the
// real one: both comparison books from the cash-only approval and an empty
// gate book (ADR 0030 §2).
func statedMomentumOpening(t *testing.T, f startFixture) []byte {
	t.Helper()
	c := fsOpen(t, f)
	w := targetweight.WithAccountState(c.comp.handler.(*targetweight.Handler), func(r targetweight.StateResult) (event.AccountStatePayload, error) {
		state, err := f.build(r)
		startCheck(t, err)
		book := f.approval.StartingBook
		for i := range 2 {
			b := &state.Book[i]
			b.SourceID, b.SourceSequence, b.Cutoff = &r.Input.ID, &r.Input.Sequence, &f.approval.ApprovedAt
			b.TotalCashRead, b.TotalCash, b.Currency = true, &book.TotalCash, &book.Currency
		}
		return state, nil
	})
	w.AwaitApproval()
	var dest memoryLog
	log, err := journal.CreateLog(&dest, logHeader(c.comp))
	startCheck(t, err)
	rec := journal.NewAccountStateRecorder(w, log, durableRecordLimit)
	for _, in := range c.inputs {
		_, err = rec.Apply(t.Context(), in)
		startCheck(t, err)
	}
	r := readStart(t, dest.Bytes(), false, false)
	if len(r.Entries) != 4 || r.Entries[2].Envelope.Type != event.RunApprovalAcceptedEventType {
		t.Fatal("missing acceptance before the first state")
	}
	state := divergenceState(t, r.Entries[3].Envelope)
	if state.Start.ApprovalDisposition != "accepted" || len(state.Book) != 3 || !state.Book[0].TotalCashRead || !state.Book[1].TotalCashRead {
		t.Fatal("expected an accepted opening with both comparison books stated")
	}
	return dest.Bytes()
}

// A cut-short start retries the supplied approval. A committed opening
// must reproduce its state on replay or stop at that approval (ADR 0027
// §6 and ADR 0030 §4). A builder handed a substituted book stops at the
// same place on every path, so a mismatch is never committed.
func TestMomentumAcceptedStopResume(t *testing.T) {
	f := firstFixture(t, "momentum", "empty")
	stopped := checkAcceptedStops(t, f, acceptedMismatch, substituteBook(t, false))
	config := stopped.sink.flushed[len(stopped.sink.flushed)-1]
	stated := statedMomentumOpening(t, f)
	// The real builder states the same opening the synthetic writer did,
	// byte for byte, from the same matching approval (ADR 0030 §2).
	if !bytes.Equal(replayMomentumOpening(t, f, "accepted"), stated) {
		t.Fatal("the builder's accepted opening differs from the independently stated one")
	}
	for _, kind := range []string{"configuration_only", "stated_book"} {
		t.Run(kind, func(t *testing.T) {
			o := f.isolated(t)
			source := config
			if kind == "stated_book" {
				o.approvalPath = ""
				source = stated
			}
			o.resumePath = filepath.Join(filepath.Dir(o.logPath), "source.log")
			startCheck(t, os.WriteFile(o.resumePath, source, 0o600))
			var trace startTrace
			restore := f.installWriter(&trace.sink, true, func(comp composition) replay.Handler {
				trace.probe = &startProbe{Handler: comp.handler.(*targetweight.Handler)}
				build, substitute := targetweight.MomentumState(trace.probe.Handler), substituteBook(t, false)
				return targetweight.WithAccountState(trace.probe, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
					substitute(&r)
					return build(r)
				})
			})
			defer restore()
			ctx, cancel := context.WithTimeout(t.Context(), testWaitBound(t))
			defer cancel()
			err := run(ctx, o, &trace)
			requireText(t, err, acceptedMismatch, "missing final "+event.AccountStateEventType)
			p := trace.probe
			if p == nil || !p.armedAtOpening || len(p.applied) != 2 || p.cause != nil || len(p.prefix) != 1 || p.prefix[0].Type != event.RunApprovalAcceptedEventType {
				t.Fatalf("resume did not re-arm and accept the approval: %v", err)
			}
			compareStartEnvelope(t, p.applied[1], stopped.inputs[1])
			var divergence *journal.ResumeDivergenceError
			if kind == "stated_book" {
				if !errors.As(err, &divergence) || divergence.Input != stopped.inputs[1].ID || !strings.Contains(divergence.Reason, "account-state:2 at position 3") {
					t.Fatalf("want divergence at the missing opening state, got %v", err)
				}
			} else if errors.As(err, &divergence) || !strings.Contains(trace.output.String(), "resumed 1 record(s)") {
				t.Fatalf("expected a successful configuration replay before retrying approval: %v", err)
			}
			sink := &trace.sink
			if !slices.Equal(sink.calls, []string{"write", "sync", "write", "sync"}) {
				t.Fatalf("want only the header and configuration written and flushed, got %v", sink.calls)
			}
			checkStartWrites(t, sink, readStart(t, config, false, true))
			if len(sink.flushed) != 2 || !bytes.Equal(sink.flushed[0], sink.writes[0]) || !bytes.Equal(sink.flushed[1], config) {
				t.Fatal("expected the header alone at the first flush and configuration only at the last")
			}
			if !bytes.Equal(readFile(t, o.resumePath), source) || !bytes.Equal(readFile(t, o.logPath), config) || strings.Contains(trace.output.String(), "listening on ") {
				t.Fatal("resume changed the source, committed past configuration or started serving")
			}
			for _, path := range []string{filepath.Dir(o.socketPath), o.outPath} {
				if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("refused resume left %s: %v", path, statErr)
				}
			}
		})
	}
}

func (s *openingStream) configOnly(t *testing.T) {
	t.Helper()
	r := readStart(t, s.log.Bytes(), false, true)
	if len(r.Entries) != 1 {
		t.Fatal("expected configuration alone")
	}
	compareStartEnvelope(t, r.Entries[0].Envelope, s.comp.configEnvelope)
}

func TestMomentumFirstState(t *testing.T) {
	for _, kind := range []string{"dry", "dry_cash_account"} {
		t.Run(kind, func(t *testing.T) { replayMomentumOpening(t, dryMomentumOpening(t, kind == "dry_cash_account"), "dry") })
	}
	t.Run("accepted_first", func(t *testing.T) { replayMomentumOpening(t, firstFixture(t, "momentum", "empty"), "accepted") })
	// The prior log ends at its approval with no fills. The new book
	// makes this approval the source for both comparisons (ADR 0030 §2).
	t.Run("accepted_fresh_book", func(t *testing.T) {
		f := priorMomentumOpening(t, "fresh_book")
		if f.approval.FirstRun() || f.approval.StartingBook == nil || f.approval.IncidentInForce != nil {
			t.Fatal("want a follow-on approval with a new book and no incident")
		}
		replayMomentumOpening(t, f, "accepted")
	})
	t.Run("accepted_cut_short", testMomentumAcceptedCutShort)
	for _, kind := range []string{"substituted_book", "original_payload_hash"} {
		t.Run("mismatch_refused/"+kind, func(t *testing.T) {
			checkAcceptedStops(t, firstFixture(t, "momentum", "empty"), acceptedMismatch, substituteBook(t, kind == "original_payload_hash"))
		})
	}
	for _, kind := range []string{"halted_unscoped", "degraded_scoped"} {
		t.Run("incident_refused/"+kind, func(t *testing.T) { checkMissingGroup(t, kind, "restored incident") })
	}
	for _, kind := range []string{"no_book", "stated_book", "later_input"} {
		t.Run("carried_refused/"+kind, func(t *testing.T) { checkMissingGroup(t, kind, "carried rebalance") })
	}
	for _, kind := range []string{"configuration", "carried_incident", "armed_then_approval"} {
		name := "rejected/" + kind
		if kind == "armed_then_approval" {
			name = kind
		}
		t.Run(name, func(t *testing.T) { refuseMomentumStart(t, kind) })
	}
}

// A start cut short after the configuration resumes, arms the handler
// again and records the approval after it. The fresh handler's record
// matches, so the opening equals an uncrashed run's byte for byte
// (ADR 0027 §6 and ADR 0030 §§1–2, 4).
func testMomentumAcceptedCutShort(t *testing.T) {
	f := firstFixture(t, "momentum", "empty")
	want := replayMomentumOpening(t, f, "accepted")
	cut := newOpeningStream(t, f, false)
	cut.apply(t, cut.inputs[0])
	config := bytes.Clone(cut.sink.flushed[len(cut.sink.flushed)-1])
	resumed := newOpeningStream(t, f, true)
	startCheck(t, resumeRun(t.Context(), resumed.engine, resumed.rec, readStart(t, config, false, true)))
	if !resumed.probe.armedAtOpening || len(resumed.probe.applied) != 1 || len(resumed.probe.builds) != 0 {
		t.Fatal("resume must replay the configuration alone into an armed handler")
	}
	resumed.apply(t, resumed.inputs[1])
	if !bytes.Equal(want, resumed.checkOpening(t, "accepted")) {
		t.Fatal("the resumed accepted opening differs from an uncrashed run's")
	}
}

func refuseMomentumStart(t *testing.T, kind string) {
	t.Helper()
	f := firstFixture(t, "momentum", "empty")
	if kind == "carried_incident" {
		f = priorMomentumOpening(t, "no_book")
		// The prior run accepted both inherited facts. The new run must
		// inherit neither when its own approval is refused (ADR 0030 §2).
		f.approval.IncidentInForce = &event.IncidentInForce{IncidentID: "engine-state:DUIRA:1", State: event.EngineStateHalted, SaleAttempted: new(false)}
		r := recordedApprovalLog(t, f.opts.logPath, f.opts, f.approval, func(*event.Envelope) {})
		f.prior = readFile(t, f.opts.logPath)
		f.approval.PreviousLogFinalHash = r.FinalRecordHash
		f.opts.asOf = "2025-02-05T21:00:00Z"
		f.opts.approvalPath = writeJSON(t, "approval.json", f.approval)
	}
	s := newOpeningStream(t, f, false)
	s.apply(t, s.inputs[0])
	in := s.inputs[1]
	s.probe.reject = kind != "armed_then_approval"
	if !s.probe.reject {
		in = s.calendar(t, 2)
	}
	out, err := s.engine.Apply(t.Context(), in)
	if s.probe.cause == nil || !errors.Is(err, s.probe.cause) || len(out) != 1 {
		t.Fatalf("lost approval refusal or state: %v", err)
	}
	s.checkOpening(t, "required-approval-not-accepted")
	if !s.probe.reject {
		late := s.inputs[1]
		late.Sequence = 3
		_ = s.noCommit(t, late, "no usable starting state")
		if len(s.probe.applied) != 2 || len(s.probe.builds) != 1 {
			t.Fatal("late approval reached handler or builder")
		}
	}
}

func TestMomentumBookState(t *testing.T) {
	for _, kind := range []string{"empty", "holdings_d7f"} {
		t.Run("opening/"+kind, func(t *testing.T) {
			f := firstFixture(t, "momentum", "empty")
			f.approval.ApprovedAt = f.approval.ApprovedAt.Add(123456789 * time.Nanosecond)
			if kind == "empty" {
				f.approval.StartingBook.TotalCash = 0
			} else {
				f.approval.StartingBook.Positions = []event.AccountPosition{{InstrumentID: "AAA", Quantity: 2}, {InstrumentID: "CCC", Quantity: 5}}
			}
			f.opts.approvalPath = writeJSON(t, "book.json", f.approval)
			replayMomentumOpening(t, f, "accepted")
		})
	}
	t.Run("refused/prior_basis", func(t *testing.T) { checkMissingGroup(t, "prior_basis", "comparison basis") })
	for _, kind := range []string{"engine_state", "snapshot", "kill_switch", "input_3"} {
		t.Run("refused/"+kind, func(t *testing.T) {
			s := newOpeningStream(t, dryMomentumOpening(t, false), false)
			s.apply(t, s.inputs[0])
			if kind == "input_3" {
				s.apply(t, s.calendar(t, 2))
				s.checkOpening(t, "dry")
				s.refuseThird(t)
				return
			}
			in := s.comp.configEnvelope
			in.ID, in.Sequence = kind, 2
			switch kind {
			case "engine_state":
				in.Type, in.SchemaVersion = event.EngineStateEventType, event.EngineStateScopedVersion
				in.ID = "engine-state:" + s.cfg.AccountID + ":1"
				in.Payload = startJSON(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})
			case "kill_switch":
				in.Type, in.SchemaVersion = event.KillSwitchEventType, event.KillSwitchSchemaVersion
				in.Payload = startJSON(t, event.KillSwitchPayload{AccountID: s.cfg.AccountID, AsOf: in.EventTime, Engaged: true, Operator: "owner", Detail: "test"})
			case "snapshot":
				in.Type, in.SchemaVersion = event.AccountSnapshotEventType, event.AccountSnapshotCashVersion
				in.Payload = startJSON(t, event.AccountCashSnapshotPayload{
					AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{
						AccountID: s.cfg.AccountID, AsOf: in.EventTime, NetLiquidation: 10000, Currency: "USD", Positions: []event.AccountPosition{}},
					TotalCash: 10000, SettledCash: new(10000.0)})
			}
			in.PayloadHash = event.HashPayload(in.Payload)
			_ = s.noCommit(t, in, "cannot state this input")
			if len(s.probe.builds) != 1 || s.probe.cause != nil {
				t.Fatalf("input did not apply successfully: %v", s.probe.cause)
			}
			s.configOnly(t)
		})
	}
}

// A validly stamped opening input with an ambiguous key commits nothing past
// the configuration and delivers nothing, because recovery would refuse the
// log (ADR 0030 §4). That holds for a dry calendar, a calendar refused while
// awaiting approval and a refused approval. Only the builder's key check
// refuses: the handler's own outcome is unchanged.
func TestMomentumOpeningRefusesAmbiguousKeys(t *testing.T) {
	for _, c := range []struct{ name, old, replacement, reason string }{
		{"dry/repeated_key", `{`, `{"source":"x",`, `key "source" is stated more than once`},
		{"dry/nested_repeated_key", `{`, `{"x":{"k":1,"k":2},`, "x.k"},
		{"dry/non_ascii_key", `{`, `{"ſource":"x",`, "outside ASCII"},
		{"armed_calendar/repeated_key", `{`, `{"source":"x",`, `key "source" is stated more than once`},
		{"armed_calendar/nested_repeated_key", `{`, `{"x":{"k":1,"k":2},`, "x.k"},
		{"armed_calendar/non_ascii_key", `{`, `{"ſource":"x",`, "outside ASCII"},
		{"refused_approval/repeated_key", `{`, `{"account_id":"DUIRA",`, `key "account_id" is stated more than once`},
		{"refused_approval/nested_repeated_key", `"currency":"USD"`, `"currency":"USD","currency":"USD"`, `key "currency" is stated more than once, at starting_book.currency`},
		{"refused_approval/non_ascii_key", `{`, `{"ſtarting_book":null,`, "a key outside ASCII"},
	} {
		t.Run(c.name, func(t *testing.T) {
			kind, _, _ := strings.Cut(c.name, "/")
			f := dryMomentumOpening(t, false)
			if kind != "dry" {
				f = firstFixture(t, "momentum", "empty")
			}
			s := newOpeningStream(t, f, false)
			s.apply(t, s.inputs[0])
			in := s.calendar(t, 2)
			if kind == "refused_approval" {
				in, s.probe.reject = s.inputs[1], true
			}
			raw := strings.Replace(string(in.Payload), c.old, c.replacement, 1)
			if raw == string(in.Payload) {
				t.Fatalf("payload lacks %s", c.old)
			}
			in.Payload = []byte(raw)
			in.PayloadHash = event.HashPayload(in.Payload)
			reason := c.reason
			if kind == "refused_approval" {
				reason = "build account state for " + in.ID + ": " + in.Type + " payload: " + reason
			}
			err := s.noCommit(t, in, reason)
			if len(s.probe.builds) != 1 || (kind == "dry") != (s.probe.cause == nil) {
				t.Fatalf("input did not reach the builder with the handler's outcome: %v", s.probe.cause)
			}
			if s.probe.cause != nil && !errors.Is(err, s.probe.cause) {
				t.Fatalf("lost handler error %v in %v", s.probe.cause, err)
			}
			if kind == "armed_calendar" {
				requireText(t, s.probe.cause, "before the owner's approval")
			}
			s.configOnly(t)
		})
	}
}
