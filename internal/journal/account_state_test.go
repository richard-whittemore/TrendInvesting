package journal_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// Only the outer handler opts in. The same synthetic run without this
// wrapper exercises the existing durable contract (ADR 0027).
type stateWriter struct{ replay.Handler }

func (stateWriter) WritesAccountState() {}

type stateStep struct {
	in     event.Envelope
	prefix []event.Envelope
	err    error
}

type stateFault int

const (
	intact stateFault = iota
	dropState
	failBuilder
	badStateStamp
	noDecisions
)

var errBuildState = errors.New("synthetic state construction failed")

func stateCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func stateEnvelope(t *testing.T, base event.Envelope, id, typ string, version uint32, p interface{ Validate() error }) event.Envelope {
	t.Helper()
	stateCheck(t, p.Validate())
	if v, ok := p.(interface{ ValidateSchema(uint32) error }); ok {
		stateCheck(t, v.ValidateSchema(version))
	}
	raw, err := json.Marshal(p)
	stateCheck(t, err)
	base.ID, base.Type, base.SchemaVersion = id, typ, version
	base.Payload, base.PayloadHash = raw, event.HashPayload(raw)
	base.Source = "target-weight"
	base.Sequence, base.CorrelationID = 0, ""
	return base
}

// These groups exercise recording only. No strategy or gate decides a
// trade. The dry-run shapes follow cmd/state-check (ADR 0030 §§1–2).
func stateSteps(t *testing.T, name string) []stateStep {
	raw, err := os.ReadFile("../../cmd/engine/testdata/boost-dry-run.json")
	stateCheck(t, err)
	var cfg event.TargetWeightConfigurationPayload
	stateCheck(t, json.Unmarshal(raw, &cfg))
	cfg.AccountID = "synthetic-boost"
	cfg.DefaultCashBuffer()
	stateCheck(t, cfg.Validate())
	base := event.Envelope{
		EnvelopeVersion: event.CurrentEnvelopeVersion, ConfigurationHash: event.TargetWeightConfigurationHash(cfg),
		StrategyVersion: event.ComposeStrategyVersion(cfg.StrategyID, targetweight.BoostRulesVersion, "synthetic"),
	}
	var steps []stateStep
	add := func(in event.Envelope, source string) {
		in.Sequence, in.Source = uint64(len(steps)+1), source
		in.EventTime = at(2).Add(time.Duration(in.Sequence) * time.Second)
		in.RecordedAt = in.EventTime.Add(time.Millisecond)
		stateCheck(t, in.Validate())
		steps = append(steps, stateStep{in: in})
	}
	config := stateEnvelope(t, base, "configuration:"+base.ConfigurationHash, event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), cfg)
	add(config, "engine")
	if name == "second_configuration" {
		config.ID = "second-configuration"
		add(config, "engine")
		steps[1].err = errors.New("targetweight: a run is configured once")
		return steps
	}
	view := func(kind string) event.PriceView {
		return event.PriceView{View: kind, Open: 101, High: 106, Low: 100, Close: 105, Volume: 1000000}
	}
	bar := event.CompletedBarAdjustedPayload{
		CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: at(2),
			Raw: view(event.ViewRaw), SplitAdjusted: view(event.ViewSplitAdjusted)},
		Adjusted: view(event.ViewAdjusted), AdjustedBase: "2026-01-02",
	}
	switch name {
	case "quiet_first", "release_after_state", "unmarked_bar_error", "unmarked_error_with_prefix", "engine_state_last":
		add(stateEnvelope(t, base, "bar:1", event.CompletedBarEventType, event.CompletedBarAdjustedVersion, bar), "market")
	}
	switch name {
	case "quiet_first":
		return steps
	case "unmarked_bar_error", "unmarked_error_with_prefix":
		add(stateEnvelope(t, base, "bar:2", event.CompletedBarEventType, event.CompletedBarAdjustedVersion, bar), "market")
		steps[2].err = errors.New("targetweight: a second bar for SPY before its session closed")
		if name == "unmarked_error_with_prefix" {
			steps[2].prefix = []event.Envelope{stateEnvelope(t, steps[2].in, "explanation", event.EngineStateEventType,
				event.EngineStateScopedVersion, event.EngineStatePayload{State: event.EngineStateDegraded,
					Reason: event.EngineStateReasonRiskLimitBreached, ScopeInstrumentIDs: []string{"SPY"}, Detail: "synthetic explanation"})}
		}
	case "engine_state_last":
		obs := event.ReconciliationPayload{AccountID: cfg.AccountID, ReconciliationID: "morning", AsOf: at(2),
			Trigger: event.ReconciliationTriggerMorning, Currency: "USD", Unreadable: []string{},
			Positions: []event.AccountPosition{{InstrumentID: "SPY", Quantity: 140}}}
		add(stateEnvelope(t, base, "reading", event.ReconciliationEventType, obs.SchemaVersion(), obs), "broker")
		in := steps[2].in
		result := event.ReconciliationResultPayload{AccountID: cfg.AccountID, ReconciliationID: obs.ReconciliationID,
			InputID: in.ID, AnchorID: "snapshot", Classification: event.ReconciliationUnexplained, Action: event.ReconciliationActionDegrade,
			CashCompared: true, Currency: "USD", ScopeInstrumentIDs: []string{"SPY"}, Detail: "SPY: expected 147, broker 140",
			Components: []event.ReconciliationComponent{
				{Component: event.ReconciliationComponentCash, Explained: true},
				{Component: event.ReconciliationComponentPosition, InstrumentID: "SPY", Book: 147, Expected: 147, Observed: 140, Residual: -7},
			}}
		steps[2].prefix = []event.Envelope{
			stateEnvelope(t, in, "result", event.ReconciliationResultEventType, result.SchemaVersion(), result),
			stateEnvelope(t, in, "degraded", event.EngineStateEventType, event.EngineStateScopedVersion, event.EngineStatePayload{
				State: event.EngineStateDegraded, Reason: event.EngineStateReasonReconciliationUnexplained,
				ScopeInstrumentIDs: []string{"SPY"}, Detail: result.Detail}),
		}
	case "release", "release_builder", "release_after_state", "resume_matching":
		add(stateEnvelope(t, base, "close", event.SessionClosedEventType, event.SessionClosedSchemaVersion,
			event.SessionClosedPayload{PeriodEnd: bar.PeriodEnd, InstrumentIDs: []string{"SPY"}}), "market")
		last := &steps[len(steps)-1]
		last.in.CorrelationID = "session"
		release := event.OrderReleasedPayload{
			AccountID: cfg.AccountID, PlanID: "order-planned:tw-1", ClientOrderID: "tw-1", Tag: "targets-decided:synthetic",
			InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, LimitPrice: 588.26, Mode: event.TradingModeDryRun,
			Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 560.25, ExposureBefore: 0.98, ExposureAfter: 1.4,
				OrderFraction: 0.42, Mark: 560, MarkSet: true, MarkDeviation: 0.0004, OrdersInDecision: 1},
		}
		last.prefix = []event.Envelope{stateEnvelope(t, last.in, "release", event.OrderReleasedEventType, release.SchemaVersion(), release)}
	default:
		t.Fatalf("unknown fixture %q", name)
	}
	return steps
}

func buildState(t *testing.T, configID string, in event.Envelope, fail bool) (event.Envelope, error) {
	if fail {
		return event.Envelope{}, fmt.Errorf("building state for %s: %w", in.ID, errBuildState)
	}
	p := event.AccountStatePayload{
		AccountID: "synthetic-boost", StrategyID: "boost", InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		Orders: []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
		Standing: []event.StateStanding{}, Sales: []event.StateSale{}, Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{},
		Strategy: event.StateStrategy{Boost: &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}},
	}
	if in.Sequence == 2 {
		p.Start = &event.StateStart{ConfigurationInputID: configID, ApprovalDisposition: "dry"}
		p.Standing = []event.StateStanding{{AccountID: p.AccountID, State: "normal", MarginLevel: "clear",
			ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{}, ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{}}}
		for _, basis := range []string{"cumulative", "daily", "gate"} {
			p.Book = append(p.Book, event.StateBook{Basis: basis, Positions: []event.StatePosition{}, InterveningCashlessSnapshotIDs: []string{},
				FillsThroughBasis: []event.StateFillReference{}, WindowFills: []event.StateFillReference{}})
		}
	} else {
		p.PreviousStateID = new("account-state:2")
	}
	return stateEnvelope(t, in, fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, 1, p), nil
}

type stateRun struct {
	*journal.Recorder
	disk    disk
	log     *journal.LogWriter
	through replay.Handler
	calls   int
	emitted []event.Envelope
}

func newStateRun(t *testing.T, steps []stateStep, optIn bool, fault stateFault) *stateRun {
	r := &stateRun{}
	config := steps[0].in
	var handler replay.Handler = replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		r.calls++
		if fault == noDecisions || in.Sequence == 1 {
			return nil, nil
		}
		step := steps[in.Sequence-1]
		r.emitted = slices.Clone(step.prefix)
		for i := range r.emitted {
			r.emitted[i].Payload = bytes.Clone(r.emitted[i].Payload)
		}
		if step.err != nil && event.RecordsRefusal(in.Type) {
			return r.emitted, step.err
		}
		last := in.Sequence == uint64(len(steps))
		state, err := buildState(t, config.ID, in, last && fault == failBuilder)
		if err != nil {
			return r.emitted, err
		}
		if last && fault == badStateStamp {
			state.Source = ""
		}
		r.emitted = append(r.emitted, state)
		if last && fault == dropState {
			r.emitted = r.emitted[:len(r.emitted)-1]
		}
		return r.emitted, step.err
	})
	if optIn {
		handler = stateWriter{handler}
	}
	var err error
	r.log, err = journal.CreateLog(&r.disk, journal.NewLogHeader(config.ConfigurationHash, config.StrategyVersion))
	stateCheck(t, err)
	r.Recorder = journal.NewDurableRecorder(handler, r.log, journal.DefaultMaxRecords)
	if fault == noDecisions {
		// A repeated sequence must reach the opening check (ADR 0030 §1)
		// before the engine can reject it as non-contiguous.
		r.through = r.Recorder
	} else {
		r.through, err = replay.New(r.Recorder)
		stateCheck(t, err)
	}
	return r
}

// expectedGroup numbers decisions independently of the interleaved records
// and of the adapter's sent sequence (ADR 0030 §2, ADR 0027 §6).
func expectedGroup(step stateStep, prior []journal.Entry, decisions []event.Envelope) []journal.Entry {
	in := step.in
	want := []journal.Entry{{Kind: journal.KindInput, Envelope: in}}
	var seq uint64
	for _, e := range prior {
		if e.Kind == journal.KindDecision {
			seq++
		}
	}
	for _, d := range decisions {
		seq++
		d.Sequence, d.CausationID, d.CorrelationID = seq, in.ID, in.CorrelationID
		if d.CorrelationID == "" {
			d.CorrelationID = in.ID
		}
		want = append(want, journal.Entry{Kind: journal.KindDecision, Envelope: d})
	}
	return want
}

func (r *stateRun) checkJournal(t *testing.T, want []journal.Entry) {
	t.Helper()
	assertEntries(t, r.Entries(), want)
	if len(want) == 0 {
		return // A refusal on the first resumed input leaves no journal span.
	}
	for _, e := range r.Entries() {
		stateCheck(t, e.Envelope.Validate())
	}
	h, err := r.Header(r.log.Header().ConfigurationHash, r.log.Header().StrategyVersion)
	stateCheck(t, err)
	var buf bytes.Buffer
	stateCheck(t, r.WriteJournal(&buf, h))
	got, records, err := journal.Read(&buf)
	stateCheck(t, err)
	_, err = journal.VerifyRecords(got, records)
	stateCheck(t, err)
	if got != h || len(records) != len(want) {
		t.Fatalf("journal header %+v, records %d, want %+v and %d", got, len(records), h, len(want))
	}
	seed := headerSeed(h)
	for i, e := range want {
		seed = chainHash(seed, e.Kind, e.Envelope)
		checkStateRecord(t, records[i], i, e, hashString(seed))
	}
}

func checkStateRecord(t *testing.T, got journal.Record, i int, want journal.Entry, hash string) {
	t.Helper()
	if got.Sequence != uint64(i+1) || got.RecordHash != hash {
		t.Fatalf("record %d: sequence %d, hash %s, want %s", i, got.Sequence, got.RecordHash, hash)
	}
	stateCheck(t, got.Envelope.Validate())
	assertEntries(t, []journal.Entry{{Kind: got.Kind, Envelope: got.Envelope}}, []journal.Entry{want})
}

// Check the actual log lines including each commit. The journal's seed
// includes its span, while the log's seed has no span (ADR 0017, ADR 0027).
func (r *stateRun) checkLog(t *testing.T, want []journal.Entry) {
	t.Helper()
	h := r.log.Header()
	got := recoverLog(t, r.disk.durable)
	if got.Header != h || got.Torn != nil || got.Stopped || !bytes.Equal(r.disk.written.Bytes(), r.disk.durable) {
		t.Fatal("expected a fully flushed log of this run")
	}
	assertEntries(t, got.Entries, want)
	seed := sha256.Sum256(event.CanonicalBytes(map[string]any{
		"log_version": h.LogVersion, "chain_algorithm": h.ChainAlgorithm,
		"configuration_hash": h.ConfigurationHash, "strategy_version": h.StrategyVersion,
	}))
	lines := bytes.Split(r.disk.durable, []byte("\n"))[1:]
	calls := []string{"write", "sync"}
	for i, e := range want {
		var line struct{ Record journal.Record }
		stateCheck(t, event.DecodeStrict(lines[0], &line))
		lines = lines[1:]
		seed = chainHash(seed, e.Kind, e.Envelope)
		checkStateRecord(t, line.Record, i, e, hashString(seed))
		if i+1 == len(want) || want[i+1].Kind == journal.KindInput {
			var end struct {
				Commit struct {
					Sequence uint64
					Hash     string `json:"record_hash"`
				}
			}
			stateCheck(t, event.DecodeStrict(lines[0], &end))
			lines = lines[1:]
			if end.Commit.Sequence != uint64(i+1) || end.Commit.Hash != hashString(seed) {
				t.Fatalf("commit at record %d: %+v", i+1, end.Commit)
			}
			calls = append(calls, "write", "sync")
		}
	}
	if len(lines) != 1 || len(lines[0]) != 0 || !slices.Equal(r.disk.calls, calls) ||
		got.FinalRecordHash != hashString(seed) || r.log.FinalRecordHash() != hashString(seed) {
		t.Fatalf("unexpected log ending, calls %v, final hash %s", r.disk.calls, got.FinalRecordHash)
	}
}

func (r *stateRun) checkState(t *testing.T, in, d event.Envelope, prior []journal.Entry) {
	t.Helper()
	config, ok := r.Committed(prior[0].Envelope.ID)
	if !ok {
		t.Fatal("opening configuration missing")
	}
	p, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	stateCheck(t, err)
	if d.ID != fmt.Sprintf("account-state:%d", in.Sequence) || d.Type != event.AccountStateEventType || d.SchemaVersion != 1 ||
		d.Source != "target-weight" || d.EventTime != in.EventTime || d.RecordedAt != in.RecordedAt ||
		d.StrategyVersion != config.Input.StrategyVersion || d.ConfigurationHash != config.Input.ConfigurationHash ||
		d.PayloadHash != event.HashPayload(d.Payload) || p.AccountID != "synthetic-boost" || p.StrategyID != "boost" ||
		p.InputID != in.ID || p.InputType != in.Type || p.InputSequence != in.Sequence || p.Report != nil {
		t.Fatalf("wrong state for %s: %+v", in.ID, p)
	}
	if len(prior) == 1 {
		if p.Start == nil || p.Start.ConfigurationInputID != config.Input.ID || p.PreviousStateID != nil {
			t.Fatal("first state does not start at the committed configuration")
		}
	} else if p.Start != nil || p.PreviousStateID == nil || *p.PreviousStateID != prior[len(prior)-1].Envelope.ID {
		t.Fatal("replacement does not follow the prior committed state")
	}
}

func (r *stateRun) commit(t *testing.T, steps []stateStep, fault stateFault) {
	t.Helper()
	var want []journal.Entry
	for i, step := range steps {
		in := step.in
		out, err := r.through.Apply(t.Context(), in)
		if !errors.Is(err, step.err) || r.Failed() || r.calls != i+1 {
			t.Fatalf("control %s: failed=%t calls=%d err=%v", in.ID, r.Failed(), r.calls, err)
		}
		var failed *event.ProcessingFailedError
		if errors.As(step.err, &failed) {
			var got *event.ProcessingFailedError
			if !errors.As(err, &got) || got != failed || !errors.Is(err, failed.Err) ||
				got.InputID != in.ID || got.InputType != in.Type {
				t.Fatalf("lost processing failure for %s: %v", in.ID, err)
			}
		}
		marked := step.err != nil && event.RecordsRefusal(in.Type)
		hasState := i != 0 && !marked && (i != len(steps)-1 || fault == intact)
		wantCount := len(step.prefix)
		if hasState {
			wantCount++
		}
		if len(out) != wantCount {
			t.Fatalf("%s returned %d decisions, want prefix %d, state=%t", in.ID, len(out), len(step.prefix), hasState)
		}
		decisions := slices.Clone(step.prefix)
		if hasState {
			state := out[len(out)-1]
			r.checkState(t, in, state, want)
			decisions = append(decisions, state)
		}
		group := expectedGroup(step, want, decisions)
		r.NoteSent(in.ID, 100+in.Sequence)
		c, ok := r.Committed(in.ID)
		var refusal string
		if step.err != nil {
			refusal = step.err.Error()
		}
		if !ok || c.Refusal != refusal || c.Sent != 100+in.Sequence || !reflect.DeepEqual(c.Input, in) || !reflect.DeepEqual(c.Decisions, out) {
			t.Fatalf("wrong committed reply for %s", in.ID)
		}
		for j, d := range out {
			if !reflect.DeepEqual(group[j+1].Envelope, d) {
				t.Fatalf("%s: wrong decision %d", in.ID, j)
			}
		}
		want = append(want, group...)
		r.checkLog(t, want)
		r.checkJournal(t, want)
	}
}

type stateSnapshot struct {
	calls            []string
	written, durable []byte
	recovery         journal.Recovery
	hash             string
	commits          []journal.Committed
}

func (r *stateRun) snapshot(t *testing.T) stateSnapshot {
	t.Helper()
	s := stateSnapshot{calls: slices.Clone(r.disk.calls), written: bytes.Clone(r.disk.written.Bytes()),
		durable: bytes.Clone(r.disk.durable), recovery: recoverLog(t, r.disk.durable), hash: r.log.FinalRecordHash()}
	for _, e := range s.recovery.Entries {
		if e.Kind == journal.KindInput {
			c, ok := r.Committed(e.Envelope.ID)
			if !ok {
				t.Fatalf("missing lookup for %s", e.Envelope.ID)
			}
			s.commits = append(s.commits, c)
		}
	}
	return s
}

func (r *stateRun) checkRejected(t *testing.T, step stateStep, before stateSnapshot, held []journal.Entry, out []event.Envelope, err, cause error) {
	t.Helper()
	in := step.in
	if out != nil || !r.Failed() || err == nil || !strings.Contains(err.Error(), in.ID) ||
		!strings.Contains(err.Error(), "missing final strategy.account.state") || cause != nil && !errors.Is(err, cause) {
		t.Fatalf("%s: released %d, failed=%t, err=%v, want missing final strategy.account.state and cause %v", in.ID, len(out), r.Failed(), err, cause)
	}
	r.NoteSent(in.ID, 100+in.Sequence)
	checkStopped := func() {
		t.Helper()
		if _, ok := r.Committed(in.ID); ok || r.calls != len(before.commits)+1 || !reflect.DeepEqual(r.snapshot(t), before) {
			t.Fatalf("committed, applied again or changed durable history after %s", in.ID)
		}
		r.checkJournal(t, held)
	}
	checkStopped()
	next := in
	next.ID, next.Sequence = "next", in.Sequence+1
	for _, retry := range []event.Envelope{in, next} {
		stateCheck(t, retry.Validate())
		if got, retryErr := r.Apply(t.Context(), retry); got != nil || retryErr == nil ||
			!strings.Contains(retryErr.Error(), "missing final strategy.account.state") {
			t.Fatalf("after recording stopped, %s returned %d decisions and %v, want the missing state failure", retry.ID, len(got), retryErr)
		}
		checkStopped()
	}
}

func rejectMissing(t *testing.T, steps []stateStep, fault stateFault, throughEngine bool) {
	t.Helper()
	r := newStateRun(t, steps, true, fault)
	r.commit(t, steps[:len(steps)-1], intact)
	step := steps[len(steps)-1]
	before, prior := r.snapshot(t), r.Entries()
	want := joined(prior, expectedGroup(step, prior, step.prefix))
	apply := r.Apply
	if throughEngine {
		apply = r.through.Apply
	}
	in := step.in
	in.Payload = bytes.Clone(in.Payload)
	out, err := apply(t.Context(), in)
	// Reusing either producer's buffer must not alter the evidence.
	in.Payload[0] = '!'
	for _, d := range r.emitted {
		d.Payload[0] = '!'
	}
	cause := step.err
	if fault == failBuilder {
		cause = errBuildState
	}
	r.checkRejected(t, step, before, want, out, err, cause)
}

func checkStateResume(t *testing.T, steps []stateStep, optIn bool, sourceFault, fault stateFault) {
	t.Helper()
	source := newStateRun(t, steps, optIn && sourceFault == intact, sourceFault)
	source.commit(t, steps, sourceFault)
	original := source.snapshot(t)
	recovery := recoverLog(t, source.disk.durable)
	dest := newStateRun(t, steps, optIn, fault)
	last := steps[len(steps)-1]
	var before stateSnapshot
	var prior []journal.Entry
	var out []event.Envelope
	through := replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
		if in.ID == last.in.ID {
			before, prior = dest.snapshot(t), dest.Entries()
		}
		var err error
		out, err = dest.through.Apply(ctx, in)
		return out, err
	})
	err := journal.Resume(t.Context(), through, dest.Recorder, recovery)
	if !reflect.DeepEqual(source.snapshot(t), original) || !reflect.DeepEqual(recovery, original.recovery) {
		t.Fatal("resume changed its source")
	}
	if optIn && fault != intact {
		var divergence *journal.ResumeDivergenceError
		if sourceFault == intact {
			stateID := recovery.Entries[len(recovery.Entries)-1].Envelope.ID
			if !errors.As(err, &divergence) || divergence.Input != last.in.ID || !strings.Contains(divergence.Reason, stateID) {
				t.Errorf("expected divergence naming the recorded state: %v", err)
			}
		} else if errors.As(err, &divergence) {
			t.Errorf("matching omission reported as a divergence: %v", err)
		}
		cause := last.err
		switch fault {
		case failBuilder:
			cause = errBuildState
		case badStateStamp:
			if err == nil || !strings.Contains(err.Error(), "emission 1") || !strings.Contains(err.Error(), "event source is required") {
				t.Errorf("lost state stamp failure: %v", err)
			}
		}
		dest.checkRejected(t, last, before, prior, out, err, cause)
		return
	}
	stateCheck(t, err)
	if dest.Failed() || dest.calls != len(steps) || !bytes.Equal(dest.disk.durable, original.durable) {
		t.Fatal("resume did not reproduce the source")
	}
	dest.checkLog(t, original.recovery.Entries)
	dest.checkJournal(t, original.recovery.Entries)
	for _, c := range original.commits {
		c.Sent = 0
		if got, ok := dest.Committed(c.Input.ID); !ok || !reflect.DeepEqual(got, c) {
			t.Fatalf("resume changed the committed group for %s", c.Input.ID)
		}
	}
}

// Vary one condition of the opening exemption at a time (ADR 0030 §1).
func checkStateOpening(t *testing.T) {
	steps := stateSteps(t, "quiet_first")
	config, bar := steps[0].in, steps[1].in
	bar.Sequence = 1
	late := config
	late.Sequence = 2
	repeated := config
	repeated.ID = "another-configuration"
	for _, tc := range []struct {
		name   string
		inputs []stateStep
	}{
		{"first_bar", []stateStep{{in: bar}}},
		{"first_configuration_at_two", []stateStep{{in: late}}},
		{"configuration_at_one_after_group", []stateStep{{in: config}, {in: repeated}}},
	} {
		t.Run(tc.name+"/apply", func(t *testing.T) {
			rejectMissing(t, tc.inputs, noDecisions, false)
		})
		t.Run(tc.name+"/resume", func(t *testing.T) {
			checkStateResume(t, tc.inputs, true, noDecisions, noDecisions)
		})
	}
}

func TestStateRecording(t *testing.T) {
	t.Run("conclusion/missing_state/opening", checkStateOpening)
	for _, tc := range []struct {
		name          string
		source, fault stateFault
	}{
		{"resume_divergence", intact, dropState},
		{"resume_builder", dropState, failBuilder},
		{"resume_stamp", dropState, badStateStamp},
		{"resume_builder_divergence", intact, failBuilder},
		{"resume_stamp_divergence", intact, badStateStamp},
	} {
		t.Run("conclusion/missing_state/"+tc.name, func(t *testing.T) {
			checkStateResume(t, stateSteps(t, "release"), true, tc.source, tc.fault)
		})
	}
	for _, name := range []string{
		"release", "quiet_first", "release_builder", "unmarked_bar_error", "release_after_state",
		"second_configuration", "resume_matching", "engine_state_last", "unmarked_error_with_prefix",
	} {
		t.Run("conclusion/missing_state/"+name, func(t *testing.T) {
			steps := stateSteps(t, name)
			if name == "resume_matching" {
				checkStateResume(t, steps, true, intact, intact)
				checkStateResume(t, steps, true, dropState, dropState)
				return
			}
			newStateRun(t, steps, true, intact).commit(t, steps, intact)
			fault := dropState
			if name == "release_builder" {
				fault = failBuilder
			}
			rejectMissing(t, steps, fault, false)
			rejectMissing(t, steps, fault, true)
		})
	}
	for _, name := range []string{"release", "release_after_state", "unmarked_bar_error"} {
		t.Run("conclusion/opt_out/"+name, func(t *testing.T) {
			checkStateResume(t, stateSteps(t, name), false, dropState, dropState)
		})
	}
}

// A bar has no refusal mark. Only a processing failure exempts it
// from the final state requirement (ADR 0030 §§1, 3).
func TestStateWriterUnmarkedErrors(t *testing.T) {
	t.Run("plain_error", func(t *testing.T) {
		steps := stateSteps(t, "quiet_first")
		steps[1].err = errors.New("synthetic bar error")
		rejectMissing(t, steps, dropState, true)
	})
	t.Run("processing_failure", func(t *testing.T) {
		steps := stateSteps(t, "quiet_first")
		in := steps[1].in
		steps[1].err = &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: errors.New("synthetic bar error")}
		newStateRun(t, steps, true, dropState).commit(t, steps, dropState)
	})
}

// These outcomes keep their existing recording behaviour. The state
// presence check does not judge refusal marks (ADR 0030 §3).
func TestStateWriterMarkedErrors(t *testing.T) {
	for _, outcome := range []string{"ordinary", "stopping", "counted"} {
		t.Run(outcome, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")
			retired := event.OrderRetiredPayload{AccountID: "synthetic-boost", ClientOrderID: "tw-1", InstrumentID: "SPY",
				Side: event.OrderSideBuy, Quantity: 3, LimitPrice: 588.26, Reason: event.OrderRetiredSessionOver,
				RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at(2), Detail: "synthetic retirement"}
			in := stateEnvelope(t, steps[1].in, "retired", event.OrderRetiredEventType, retired.SchemaVersion(), retired)
			in.Sequence, in.Source = 3, "adapter"
			cause := errors.New("synthetic report error")
			applyErr := cause
			if outcome != "ordinary" {
				applyErr = &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause, Refused: outcome == "stopping"}
			}
			var mark event.Envelope
			reason := applyErr.Error()
			if outcome == "counted" {
				reason = cause.Error()
				mark = stateEnvelope(t, in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, 2,
					event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: reason})
			} else {
				mark = stateEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
					event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason})
			}
			steps = append(steps, stateStep{in: in, prefix: []event.Envelope{mark}, err: applyErr})
			r := newStateRun(t, steps, true, intact)
			r.commit(t, steps, intact)
			c, _ := r.Committed(in.ID)
			got, err := event.RefusalMarkReason(in, c.Decisions[0])
			stateCheck(t, err)
			if got != reason || errors.Is(journal.Refusals(r.Entries())[3].Damaged, journal.ErrProcessingFailed) != (outcome == "counted") {
				t.Fatalf("wrong report outcome: %s", got)
			}
		})
	}
}

// A valid prefix can itself end in state. That state was not the final
// emission and cannot make the prefix committable (ADR 0030 §1).
func TestStateWriterStateBeforeBadStamp(t *testing.T) {
	steps := stateSteps(t, "release")
	in := steps[1].in
	early, err := buildState(t, steps[0].in.ID, in, false)
	stateCheck(t, err)
	bad := steps[1].prefix[0]
	bad.Source = ""
	steps[1].prefix = []event.Envelope{early, bad}
	r := newStateRun(t, steps, true, dropState)
	r.commit(t, steps[:1], intact)
	before, prior := r.snapshot(t), r.Entries()
	out, err := r.Apply(t.Context(), in)
	if err == nil || !strings.Contains(err.Error(), "emission 1") {
		t.Fatalf("lost stamp failure: %v", err)
	}
	if _, ok := r.Committed(in.ID); ok {
		t.Error("committed a prefix ending in an earlier state")
	}
	held := joined(prior, expectedGroup(steps[1], prior, []event.Envelope{early}))
	r.checkRejected(t, steps[1], before, held, out, err, nil)
}
