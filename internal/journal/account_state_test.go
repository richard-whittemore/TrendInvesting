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

// stateWriter lets the same synthetic handler run under either durable
// constructor (ADR 0027, ADR 0030 §§1, 3).
type stateWriter struct{ replay.Handler }

func (stateWriter) WritesAccountState() {}

type stateStep struct {
	in         event.Envelope
	prefix     []event.Envelope
	err        error
	repeatOf   string // Original input ID for an explicitly repeated fill (ADR 0030 §2).
	builderErr error  // Optional cause for failBuilder, independent of Apply.
}

type stateFault int

const (
	intact stateFault = iota
	dropState
	dropMark
	dropFatalMark
	invalidFatalMark
	extraFatalMark
	wrongFailureInput
	badFatalStamp
	unexpectedState
	invalidMark
	invalidMarkWithoutState
	dropBoth
	failBuilder
	badStateStamp
	badTrailingStamp
	nullStateOrders
	unsupportedStateVersion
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

func buildState(t *testing.T, configID string, step stateStep, fail bool) (event.Envelope, error) {
	in := step.in
	if fail {
		if step.builderErr != nil {
			return event.Envelope{}, step.builderErr
		}
		return event.Envelope{}, fmt.Errorf("building state for %s: %w", in.ID, errBuildState)
	}
	p := event.AccountStatePayload{
		AccountID: "synthetic-boost", StrategyID: "boost", InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		Orders: []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{},
		Standing: []event.StateStanding{}, Sales: []event.StateSale{}, Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{},
		Strategy: event.StateStrategy{Boost: &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}},
	}
	switch {
	case step.err != nil && event.RecordsRefusal(in.Type):
		p.Report = &event.StateReport{Outcome: "refused", RefusalDecisionID: new("input-refused:" + in.ID),
			ClientOrderIDs: []string{}, PossibleVenueOrderIDs: []string{}}
	case event.RecordsRefusal(in.Type) && !event.RefusalStopsRun(in.Type):
		p.Report = &event.StateReport{Outcome: "applied", ClientOrderIDs: []string{"tw-1"}, PossibleVenueOrderIDs: []string{}}
		if in.Type == event.FillEventType {
			var f event.TargetWeightFillPayload
			stateCheck(t, event.DecodeStrict(in.Payload, &f))
			p.Report.ClientOrderIDs, p.Report.ExecutionID = []string{f.ClientOrderID}, &f.FillID
			if step.repeatOf != "" {
				p.Report.Outcome, p.Report.OriginalInputID = "repeated", &step.repeatOf
			} else {
				p.Fills = []event.StateFill{{InputID: in.ID, InputSequence: in.Sequence, AccountID: f.AccountID, FillID: f.FillID,
					ClientOrderID: f.ClientOrderID, InstrumentID: f.InstrumentID, Side: f.Side, Quantity: f.Quantity,
					Price: f.Price, FilledAt: f.FilledAt, BookedValueCents: f.Quantity * int64(f.Price*100)}}
			}
		}
	}
	if in.Sequence <= 2 {
		p.Start = &event.StateStart{ConfigurationInputID: configID, ApprovalDisposition: "dry"}
		p.Standing = []event.StateStanding{{AccountID: p.AccountID, State: "normal", MarginLevel: "clear",
			ScopeInstrumentIDs: []string{}, ScopeCashComponents: []string{}, ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{}}}
		for _, basis := range []string{"cumulative", "daily", "gate"} {
			p.Book = append(p.Book, event.StateBook{Basis: basis, Positions: []event.StatePosition{}, InterveningCashlessSnapshotIDs: []string{},
				FillsThroughBasis: []event.StateFillReference{}, WindowFills: []event.StateFillReference{}})
		}
	} else {
		// The synthetic stream has one state per contiguous input after configuration (ADR 0030 §1).
		p.PreviousStateID = new(fmt.Sprintf("account-state:%d", in.Sequence-1))
	}
	return stateEnvelope(t, in, fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, 1, p), nil
}

type stateRun struct {
	*journal.Recorder
	disk      disk
	log       *journal.LogWriter
	through   replay.Handler
	calls     int
	builds    int
	lastInput event.Envelope
	emitted   []event.Envelope
}

func newStateRun(t *testing.T, steps []stateStep, optIn bool, fault stateFault) *stateRun {
	config := steps[0].in
	return newStateRunWithHeader(t, steps, optIn, fault, journal.NewLogHeader(config.ConfigurationHash, config.StrategyVersion))
}

func newStateRunWithHeader(t *testing.T, steps []stateStep, optIn bool, fault stateFault, header journal.LogHeader) *stateRun {
	r := &stateRun{}
	config := steps[0].in
	var handler replay.Handler = replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		r.calls++
		r.lastInput = in
		r.lastInput.Payload = bytes.Clone(in.Payload)
		if fault == noDecisions {
			return nil, nil
		}
		// Index steps from the first fixture input, so a fixture that omits the
		// opening configuration can show the recorder refusing it (ADR 0030 §1).
		index := in.Sequence - config.Sequence
		step := steps[index]
		r.emitted = slices.Clone(step.prefix)
		for i := range r.emitted {
			r.emitted[i].Payload = bytes.Clone(r.emitted[i].Payload)
		}
		if in.Sequence == 1 {
			return r.emitted, step.err
		}
		last := index+1 == uint64(len(steps))
		var failed *event.ProcessingFailedError
		if errors.As(step.err, &failed) || step.err != nil && event.RefusalStopsRun(in.Type) {
			if last && fault == dropFatalMark {
				r.emitted = r.emitted[:len(r.emitted)-1]
			}
			return r.emitted, step.err
		}
		r.builds++
		state, err := buildState(t, config.ID, step, last && fault == failBuilder)
		if err != nil {
			return r.emitted, errors.Join(step.err, err)
		}
		if last {
			switch fault {
			case badStateStamp:
				state.Source = ""
			case nullStateOrders:
				state.Payload = bytes.Replace(state.Payload, []byte(`"orders":[]`), []byte(`"orders":null`), 1)
				state.PayloadHash = event.HashPayload(state.Payload)
			case unsupportedStateVersion:
				state.SchemaVersion = 2
			}
		}
		r.emitted = append(r.emitted, state)
		if last {
			n := len(r.emitted)
			switch fault {
			case dropState, invalidMarkWithoutState:
				r.emitted = r.emitted[:n-1]
			case dropMark:
				r.emitted = slices.Delete(r.emitted, n-2, n-1)
			case dropBoth:
				r.emitted = r.emitted[:n-2]
			}
		}
		return r.emitted, step.err
	})
	if fault == badTrailingStamp {
		original := handler
		handler = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := original.Apply(ctx, in)
			if in.Sequence-config.Sequence+1 == uint64(len(steps)) {
				bad := fatalPrefix(t, in, "engine_state")[0]
				bad.Source = ""
				out = append(out, bad)
				r.emitted = out
				return r.emitted, err
			}
			return out, err
		})
	}
	var err error
	r.log, err = journal.CreateLog(&r.disk, header)
	stateCheck(t, err)
	if optIn {
		r.Recorder = journal.NewAccountStateRecorder(stateWriter{handler}, r.log, journal.DefaultMaxRecords)
	} else {
		r.Recorder = journal.NewDurableRecorder(handler, r.log, journal.DefaultMaxRecords)
	}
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
	for i, e := range r.Entries() {
		stateCheck(t, e.Envelope.Validate())
		if !bytes.Equal(e.Envelope.Payload, want[i].Envelope.Payload) {
			t.Fatalf("held payload changed at record %d", i+1)
		}
	}
	h, err := r.Header(r.log.Header().ConfigurationHash, r.log.Header().StrategyVersion)
	stateCheck(t, err)
	var buf bytes.Buffer
	stateCheck(t, r.WriteJournal(&buf, h))
	var expected bytes.Buffer
	stateCheck(t, journal.Write(&expected, h, want))
	if !bytes.Equal(buf.Bytes(), expected.Bytes()) {
		t.Fatal("journal bytes differ from the expected evidence")
	}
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
	if !bytes.Equal(got.Envelope.Payload, want.Envelope.Payload) {
		t.Fatalf("recorded payload changed at record %d", i+1)
	}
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
	var finalHash string
	if len(want) > 0 {
		finalHash = hashString(seed)
	}
	if len(lines) != 1 || len(lines[0]) != 0 || !slices.Equal(r.disk.calls, calls) ||
		got.FinalRecordHash != finalHash || r.log.FinalRecordHash() != finalHash {
		t.Fatalf("unexpected log ending, calls %v, final hash %s", r.disk.calls, got.FinalRecordHash)
	}
}

func (r *stateRun) checkState(t *testing.T, step stateStep, d event.Envelope, prior []journal.Entry) {
	t.Helper()
	in := step.in
	config, ok := r.Committed(prior[0].Envelope.ID)
	if !ok {
		t.Fatal("opening configuration missing")
	}
	var cfg event.TargetWeightConfigurationPayload
	stateCheck(t, event.DecodeStrict(prior[0].Envelope.Payload, &cfg))
	p, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	stateCheck(t, err)
	if d.ID != fmt.Sprintf("account-state:%d", in.Sequence) || d.Type != event.AccountStateEventType || d.SchemaVersion != 1 ||
		d.Source != "target-weight" || !d.EventTime.Equal(in.EventTime) || !d.RecordedAt.Equal(in.RecordedAt) ||
		d.StrategyVersion != config.Input.StrategyVersion || d.ConfigurationHash != config.Input.ConfigurationHash ||
		d.PayloadHash != event.HashPayload(d.Payload) || p.AccountID != cfg.AccountID || p.StrategyID != cfg.StrategyID ||
		p.InputID != in.ID || p.InputType != in.Type || p.InputSequence != in.Sequence {
		t.Fatalf("wrong state for %s: %+v", in.ID, p)
	}
	switch {
	case step.err != nil && event.RecordsRefusal(in.Type):
		if p.Report == nil || p.Report.Outcome != "refused" || p.Report.RefusalDecisionID == nil ||
			*p.Report.RefusalDecisionID != "input-refused:"+in.ID {
			t.Fatalf("wrong refusal reference for %s: %+v", in.ID, p.Report)
		}
	case step.repeatOf != "":
		original, ok := r.Committed(step.repeatOf)
		if !ok || original.Input.Sequence >= in.Sequence || original.Input.Type != event.FillEventType ||
			in.Type != event.FillEventType || !bytes.Equal(original.Input.Payload, in.Payload) {
			t.Fatalf("%s must repeat an earlier committed fill %s", in.ID, step.repeatOf)
		}
		if p.Report == nil || p.Report.Outcome != "repeated" || p.Report.OriginalInputID == nil ||
			*p.Report.OriginalInputID != step.repeatOf || len(p.Fills) != 0 {
			t.Fatalf("expected a repeat of %s without fill replacements: %+v", step.repeatOf, p.Report)
		}
	case in.Type == event.OrderLifecycleEventType || in.Type == event.FillEventType ||
		in.Type == event.OrderRetiredEventType || in.Type == event.RebalanceClearedEventType:
		if p.Report == nil || p.Report.Outcome != "applied" || p.Report.RefusalDecisionID != nil {
			t.Fatalf("expected an applied report for %s: %+v", in.ID, p.Report)
		}
	case p.Report != nil:
		t.Fatalf("unexpected report for %s: %+v", in.ID, p.Report)
	}
	if in.Type == event.FillEventType && step.err == nil {
		var fill event.TargetWeightFillPayload
		stateCheck(t, event.DecodeStrict(in.Payload, &fill))
		if p.Report.ExecutionID == nil || *p.Report.ExecutionID != fill.FillID {
			t.Fatalf("wrong execution for %s: %+v", in.ID, p.Report)
		}
		// The report names the affected order, also on a repeat (ADR 0030 §2).
		if !slices.Equal(p.Report.ClientOrderIDs, []string{fill.ClientOrderID}) {
			t.Fatalf("wrong client order for %s: %+v", in.ID, p.Report)
		}
	}
	if len(prior) == 1 {
		if p.Start == nil || p.Start.ConfigurationInputID != config.Input.ID || p.PreviousStateID != nil {
			t.Fatal("first state does not start at the committed configuration")
		}
	} else if p.Start != nil || p.PreviousStateID == nil || *p.PreviousStateID != prior[len(prior)-1].Envelope.ID {
		t.Fatal("replacement does not follow the prior committed state")
	}
}

// Check the original Apply result even through the recorder and engine
// wrappers. A plain stopping observation must stay plain (ADR 0030 §3).
func checkStateCause(t *testing.T, step stateStep, err error, fault stateFault) {
	t.Helper()
	var want, got *event.ProcessingFailedError
	errors.As(step.err, &want)
	errors.As(err, &got)
	mismatch := got != nil && (got.InputID != step.in.ID || got.InputType != step.in.Type)
	if step.err != nil && !errors.Is(err, step.err) || got != want || mismatch != (fault == wrongFailureInput) ||
		got != nil && !errors.Is(err, want.Err) {
		t.Fatalf("%s: lost or changed Apply error %v in %v", step.in.ID, step.err, err)
	}
}

func fatalMarkExpectation(step stateStep) (id string, version uint32, reason string) {
	var failed *event.ProcessingFailedError
	if errors.As(step.err, &failed) {
		if !failed.Refused {
			return "input-processing-failed:" + step.in.ID, 2, failed.Err.Error()
		}
		return "input-refused:" + step.in.ID, 1, failed.Error()
	}
	return "input-refused:" + step.in.ID, 1, step.err.Error()
}

func (r *stateRun) checkFatalMark(t *testing.T, step stateStep, decisions []event.Envelope, index int) {
	t.Helper()
	id, version, reason := fatalMarkExpectation(step)
	if len(decisions) == 0 {
		t.Fatalf("no mark for %s", step.in.ID)
	}
	for _, d := range decisions {
		if d.Type == event.AccountStateEventType {
			t.Fatalf("unexpected account state on %s", step.in.ID)
		}
	}
	mark := decisions[len(decisions)-1]
	got, err := event.RefusalMarkReason(step.in, mark)
	stateCheck(t, err)
	if mark.Type != event.InputRefusedEventType || mark.ID != id || mark.SchemaVersion != version || got != reason {
		t.Fatalf("expected %s version %d with reason %q, got %+v", id, version, reason, mark)
	}
	refusal, ok := journal.Refusals(r.Entries())[index]
	if !ok || version == 2 && !errors.Is(refusal.Damaged, journal.ErrProcessingFailed) ||
		version == 1 && (refusal.Damaged != nil || refusal.Reason != reason) {
		t.Fatalf("wrong outcome at record index %d: %+v", index, refusal)
	}
}

func (r *stateRun) commit(t *testing.T, steps []stateStep, fault stateFault) {
	t.Helper()
	var want []journal.Entry
	for i, step := range steps {
		in := step.in
		beforeBuilds := r.builds
		out, err := r.through.Apply(t.Context(), in)
		if !errors.Is(err, step.err) || r.Failed() || r.calls != i+1 {
			t.Fatalf("control %s: failed=%t calls=%d err=%v", in.ID, r.Failed(), r.calls, err)
		}
		var failed *event.ProcessingFailedError
		fatal := errors.As(step.err, &failed) || step.err != nil && event.RefusalStopsRun(in.Type)
		checkStateCause(t, step, err, intact)
		if fatal && r.builds != beforeBuilds {
			t.Fatalf("built state for a fatal error on %s", in.ID)
		}
		decisions := slices.Clone(step.prefix)
		hasState := i != 0 && !fatal
		if i == len(steps)-1 {
			if fault == dropMark || fault == dropBoth {
				decisions = decisions[:len(decisions)-1]
			}
			hasState = hasState && (fault == intact || fault == dropMark)
		}
		wantCount := len(decisions)
		if hasState {
			wantCount++
		}
		if len(out) != wantCount {
			t.Fatalf("%s returned %d decisions, want prefix %d, state=%t", in.ID, len(out), len(decisions), hasState)
		}
		if hasState {
			state := out[len(out)-1]
			r.checkState(t, step, state, want)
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
		if fatal && event.RecordsRefusal(in.Type) {
			r.checkFatalMark(t, step, c.Decisions, len(want))
		}
		if hasState && step.err != nil && event.RecordsRefusal(in.Type) && (i != len(steps)-1 || fault != dropMark) {
			if len(c.Decisions) < 2 {
				t.Fatalf("missing refusal and state for %s", in.ID)
			}
			mark := c.Decisions[len(c.Decisions)-2]
			reason, err := event.RefusalMarkReason(in, mark)
			stateCheck(t, err)
			got, ok := journal.Refusals(r.Entries())[len(want)]
			if mark.Type != event.InputRefusedEventType || mark.SchemaVersion != 1 || mark.ID != "input-refused:"+in.ID ||
				reason != step.err.Error() || !ok || got.Damaged != nil || got.Reason != step.err.Error() {
				t.Fatalf("wrong refusal for %s at record index %d: %s, %+v", in.ID, len(want), reason, got)
			}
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

func (r *stateRun) checkRejected(t *testing.T, step stateStep, before stateSnapshot, held []journal.Entry, out []event.Envelope, err error, fault stateFault) {
	t.Helper()
	in := step.in
	wantMark := fault == dropMark || fault == invalidMark || fault == invalidMarkWithoutState || fault == dropBoth
	wantState := fault != dropMark && fault != invalidMark
	markDiagnostic := "has no valid strategy.input.refused mark. An ordinary refusal needs its own version 1 mark " +
		"immediately before the final state, with the exact error text from Apply as its reason"
	switch fault {
	case failBuilder:
		wantMark = step.err == nil && event.RecordsRefusal(in.Type)
		if event.RefusalStopsRun(in.Type) {
			markDiagnostic = "missing final strategy.input.refused version 1 mark input-refused:" + in.ID
		}
	case dropFatalMark, invalidFatalMark, badFatalStamp:
		id, version, _ := fatalMarkExpectation(step)
		markDiagnostic = fmt.Sprintf("missing final strategy.input.refused version %d mark %s", version, id)
		wantMark = true
		// An unmarked plain observation error is indistinguishable from
		// a failed state build after success (ADR 0030 §§1, 3).
		var failed *event.ProcessingFailedError
		wantState = !errors.As(step.err, &failed)
	case extraFatalMark, wrongFailureInput, unexpectedState:
		wantState = false
	}
	cause := errBuildState
	if step.builderErr != nil {
		cause = step.builderErr
	}
	diagnostic := func(err error) bool {
		return err != nil && strings.Contains(err.Error(), fmt.Sprintf("event %s at input %d", in.ID, in.Sequence)) &&
			errors.Is(err, cause) == (fault == failBuilder) &&
			(fault != badFatalStamp || strings.Contains(err.Error(), "emission 1 of event "+in.ID+" cannot be journalled") &&
				strings.Contains(err.Error(), "event source is required")) &&
			strings.Contains(err.Error(), markDiagnostic) == wantMark &&
			strings.Contains(err.Error(), "unexpected strategy.input.refused") == (fault == extraFatalMark) &&
			strings.Contains(err.Error(), "processing failure names") == (fault == wrongFailureInput) &&
			strings.Contains(err.Error(), "unexpected strategy.account.state") == (fault == unexpectedState) &&
			strings.Contains(err.Error(), "missing final strategy.account.state") == wantState
	}
	checkStateCause(t, step, err, fault)
	if out != nil || !r.Failed() || !diagnostic(err) {
		t.Errorf("%s: released %d, failed=%t, err=%v, want mark diagnostic=%t state diagnostic=%t, cause %v, builder failure=%t",
			in.ID, len(out), r.Failed(), err, wantMark, wantState, step.err, fault == failBuilder)
		return
	}
	r.checkRejectionEvidence(t, step, before, held, fault, diagnostic)
}

func (r *stateRun) checkRejectionEvidence(t *testing.T, step stateStep, before stateSnapshot, held []journal.Entry, fault stateFault, diagnostic func(error) bool) {
	t.Helper()
	r.checkRejectionRetries(t, step, fault, diagnostic, func() {
		t.Helper()
		if r.calls != len(before.commits)+1 || !reflect.DeepEqual(r.snapshot(t), before) {
			t.Fatalf("applied again or changed durable history after %s", step.in.ID)
		}
		r.checkJournal(t, held)
	})
}

func (r *stateRun) checkRejectionRetries(t *testing.T, step stateStep, fault stateFault, diagnostic func(error) bool, checkEvidence func()) {
	t.Helper()
	in := step.in
	r.NoteSent(in.ID, 100+in.Sequence)
	checkStopped := func() {
		t.Helper()
		if c, ok := r.Committed(in.ID); ok {
			t.Fatalf("committed %s after rejection: decisions=%d sent=%d", in.ID, len(c.Decisions), c.Sent)
		}
		checkEvidence()
	}
	checkStopped()
	next := in
	next.ID, next.Sequence = "next", in.Sequence+1
	for _, retry := range []event.Envelope{in, next} {
		stateCheck(t, retry.Validate())
		got, retryErr := r.Apply(t.Context(), retry)
		if got != nil || !diagnostic(retryErr) {
			t.Fatalf("after recording stopped, %s returned %d decisions and %v, want the original recording failure", retry.ID, len(got), retryErr)
		}
		if _, ok := r.Committed(next.ID); ok || !r.Failed() {
			t.Fatal("recorder advanced after a rejected group")
		}
		checkStateCause(t, step, retryErr, fault)
		checkStopped()
	}
}

func rejectMissing(t *testing.T, steps []stateStep, fault stateFault, throughEngine bool) {
	t.Helper()
	r := newStateRun(t, steps, true, fault)
	r.commit(t, steps[:len(steps)-1], intact)
	step := steps[len(steps)-1]
	before, prior := r.snapshot(t), r.Entries()
	survivors := step.prefix
	if fault == dropMark || fault == dropBoth || fault == dropFatalMark || fault == badFatalStamp {
		survivors = survivors[:len(survivors)-1]
	}
	if fault == dropMark || fault == invalidMark {
		state, err := buildState(t, prior[0].Envelope.ID, step, false)
		stateCheck(t, err)
		r.checkState(t, step, state, prior)
		survivors = append(slices.Clone(survivors), state)
	}
	want := joined(prior, expectedGroup(step, prior, survivors))
	apply := r.Apply
	if throughEngine {
		apply = r.through.Apply
	}
	in := step.in
	in.Payload = bytes.Clone(in.Payload)
	beforeBuilds := r.builds
	out, err := apply(t.Context(), in)
	if fault == failBuilder && r.builds != beforeBuilds+1 {
		t.Fatal("expected one attempt to build the final state")
	}
	if fault == dropFatalMark && r.builds != beforeBuilds {
		t.Fatal("built state for a fatal outcome")
	}
	// Reusing either producer's buffer must not alter the evidence.
	in.Payload[0] = '!'
	for _, d := range r.emitted {
		d.Payload[0] = '!'
	}
	r.checkRejected(t, step, before, want, out, err, fault)
}

func resumeStateRun(t *testing.T, source, dest *stateRun, last stateStep) (stateSnapshot, []journal.Entry, []event.Envelope, error) {
	t.Helper()
	original := source.snapshot(t)
	recovery := recoverLog(t, source.disk.durable)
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
	return before, prior, out, err
}

func checkStateResume(t *testing.T, steps []stateStep, optIn bool, sourceFault, fault stateFault) {
	t.Helper()
	source := newStateRun(t, steps, optIn && sourceFault == intact, sourceFault)
	source.commit(t, steps, sourceFault)
	original := source.snapshot(t)
	dest := newStateRun(t, steps, optIn, fault)
	last := steps[len(steps)-1]
	before, prior, out, err := resumeStateRun(t, source, dest, last)
	if optIn && fault != intact {
		start := slices.IndexFunc(original.recovery.Entries, func(e journal.Entry) bool {
			return e.Kind == journal.KindInput && e.Envelope.ID == last.in.ID
		})
		if start < 0 {
			t.Fatalf("source lacks %s", last.in.ID)
		}
		assertEntries(t, prior, original.recovery.Entries[:start])
		assertEntries(t, before.recovery.Entries, prior)
		if sourceFault == dropState && fault == failBuilder {
			if dest.builds != len(steps)-1 {
				t.Fatalf("resume attempted %d state builds, want %d", dest.builds, len(steps)-1)
			}
			sourceGroup := original.recovery.Entries[start:]
			if !bytes.Equal(event.CanonicalEnvelopeBytes(dest.lastInput), event.CanonicalEnvelopeBytes(sourceGroup[0].Envelope)) {
				t.Fatalf("resume handler received a different input for %s", last.in.ID)
			}
			assertEntries(t, expectedGroup(stateStep{in: dest.lastInput}, prior, dest.emitted)[1:], sourceGroup[1:])
			dest.checkLog(t, prior)
		}
		var divergence *journal.ResumeDivergenceError
		if sourceFault == intact {
			missingID := original.recovery.Entries[len(original.recovery.Entries)-1].Envelope.ID
			if fault == dropMark {
				missingID = "input-refused:" + last.in.ID
			}
			if !errors.As(err, &divergence) || divergence.Input != last.in.ID || !strings.Contains(divergence.Reason, missingID) {
				t.Errorf("expected divergence naming %s: %v", missingID, err)
			}
		} else if errors.As(err, &divergence) {
			t.Errorf("matching omission reported as a divergence: %v", err)
		}
		if fault == badStateStamp && (err == nil || !strings.Contains(err.Error(), "emission 1") ||
			!strings.Contains(err.Error(), "event source is required")) {
			t.Errorf("lost state stamp failure: %v", err)
		}
		dest.checkRejected(t, last, before, prior, out, err, fault)
		return
	}
	stateCheck(t, err)
	dest.checkReproduced(t, original)
}

func (dest *stateRun) checkReproduced(t *testing.T, original stateSnapshot) {
	t.Helper()
	if dest.Failed() || dest.calls != len(original.commits) || !bytes.Equal(dest.disk.durable, original.durable) {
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

func markedInput(t *testing.T, base event.Envelope, kind, id string, seq uint64) event.Envelope {
	t.Helper()
	var in event.Envelope
	source := "adapter"
	switch kind {
	case "fill", "last_sell":
		p := event.TargetWeightFillPayload{AccountID: "synthetic-boost", ClientOrderID: "tw-1", FillID: "execution:" + id,
			InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, Price: 10, FilledAt: at(2)}
		if kind == "last_sell" {
			p.ClientOrderID, p.Side = "tw-sell", event.OrderSideSell
		}
		in = stateEnvelope(t, base, id, event.FillEventType, p.SchemaVersion(), p)
	case "lifecycle":
		p := event.LimitOrderLifecyclePayload{AccountID: "synthetic-boost", ClientOrderID: "tw-1", OrderID: "synthetic-venue",
			InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, LimitPrice: 10,
			Status: event.OrderLifecycleStatusSubmitted, OccurredAt: at(2)}
		in = stateEnvelope(t, base, id, event.OrderLifecycleEventType, p.SchemaVersion(), p)
	case "retirement":
		p := event.OrderRetiredPayload{AccountID: "synthetic-boost", ClientOrderID: "tw-1", InstrumentID: "SPY",
			Side: event.OrderSideBuy, Quantity: 3, LimitPrice: 10, Reason: event.OrderRetiredSessionOver,
			RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at(2), Detail: "synthetic retirement"}
		in = stateEnvelope(t, base, id, event.OrderRetiredEventType, p.SchemaVersion(), p)
	case "clearance":
		p := event.RebalanceClearedPayload{AccountID: "synthetic-boost", AsOf: at(2), DecisionID: "targets-decided:synthetic",
			ClientOrderIDs: []string{"tw-1"}, Operator: "synthetic", Detail: "synthetic clearance"}
		in = stateEnvelope(t, base, id, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, p)
		source = "operator"
	case "snapshot", "urgent_snapshot":
		p := event.BrokerSnapshotPayload{AccountID: "synthetic-boost", AsOf: at(2),
			Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
		if kind == "urgent_snapshot" {
			p.MarketOpen, p.NetLiquidation, p.ExcessLiquidity = true, 8530, 1500
			p.Positions = []event.BrokerPosition{{InstrumentID: "SPY", Quantity: 147, Mark: 90, MarkSet: true}}
		}
		in = stateEnvelope(t, base, id, event.BrokerSnapshotEventType, p.SchemaVersion(), p)
		source = "broker"
	case "reconciliation":
		in = stateSteps(t, "engine_state_last")[2].in
		in.ID, source = id, "broker"
	default:
		t.Fatalf("unknown report %q", kind)
	}
	in.Source, in.Sequence = source, seq
	in.EventTime = at(2).Add(time.Duration(seq) * time.Second)
	in.RecordedAt = in.EventTime.Add(time.Millisecond)
	stateCheck(t, in.Validate())
	return in
}

// Each refusal starts with its own complete pair of decisions. The handler
// drops emissions only after building them (ADR 0030 §§1–3).
func refusalStep(t *testing.T, base event.Envelope, kind, id, variant string, seq uint64) stateStep {
	t.Helper()
	in := markedInput(t, base, kind, id, seq)
	step := stateStep{in: in, err: errors.New("synthetic report error")}
	if variant == "stopping_text" {
		stoppingErr := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: step.err, Refused: true}
		step.err = errors.New(stoppingErr.Error())
	}
	if variant == "with_prefix" {
		step.prefix = []event.Envelope{stateEnvelope(t, in, "explanation", event.EngineStateEventType,
			event.EngineStateScopedVersion, event.EngineStatePayload{State: event.EngineStateDegraded,
				Reason: event.EngineStateReasonRiskLimitBreached, ScopeInstrumentIDs: []string{"SPY"}, Detail: "synthetic explanation"})}
	}
	mark := stateEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
		event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: step.err.Error()})
	step.prefix = append(step.prefix, mark)
	return step
}

func checkRefusalCase(t *testing.T, kind, position, variant string, fault stateFault) {
	t.Helper()
	steps := stateSteps(t, "quiet_first")
	base := steps[0].in
	if position == "first" {
		steps = steps[:1]
	} else if variant == "after_intact_refusal" {
		steps[1] = refusalStep(t, base, kind, "earlier", "plain", 2)
	}
	id := kind
	if variant == "stopping_text" {
		id = "retired"
	}
	steps = append(steps, refusalStep(t, base, kind, id, variant, uint64(len(steps)+1)))
	newStateRun(t, steps, true, intact).commit(t, steps, intact)
	switch variant {
	case "resume":
		checkStateResume(t, steps, true, intact, intact)
	case "resume_matching":
		checkStateResume(t, steps, true, fault, fault)
	case "resume_divergence":
		checkStateResume(t, steps, true, intact, fault)
	default:
		if fault != intact {
			rejectMissing(t, steps, fault, false)
			rejectMissing(t, steps, fault, true)
		}
	}
}

// Vary one requirement of the ordinary refusal mark at a time (ADR 0030 §3).
// Even the version 2 payload keeps the expected refusal ID. A wrong version
// or ID must still be reported when the final state is also missing (§1).
func checkInvalidRefusalMarks(t *testing.T) {
	for _, name := range []string{
		"processing_failed", "other_input_id", "envelope_type", "payload_input_id",
		"payload_input_type", "different_reason", "intervening_decision",
	} {
		t.Run(name, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")
			step := refusalStep(t, steps[0].in, "fill", "fill", "with_prefix", 2)
			in, mark := step.in, step.prefix[1]
			switch name {
			case "processing_failed":
				step.prefix[1] = stateEnvelope(t, in, mark.ID, mark.Type, event.InputProcessingFailedVersion,
					event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type,
						Outcome: event.OutcomeProcessingFailed, Reason: step.err.Error()})
			case "other_input_id":
				step.prefix[1].ID = "input-refused:other-fill"
			case "envelope_type":
				step.prefix[1].Type = event.EngineStateEventType
			case "payload_input_id":
				step.prefix[1] = stateEnvelope(t, in, mark.ID, mark.Type, mark.SchemaVersion,
					event.InputRefusedPayload{InputID: "other-fill", InputType: in.Type, Reason: step.err.Error()})
			case "payload_input_type":
				step.prefix[1] = stateEnvelope(t, in, mark.ID, mark.Type, mark.SchemaVersion,
					event.InputRefusedPayload{InputID: in.ID, InputType: event.OrderLifecycleEventType, Reason: step.err.Error()})
			case "different_reason":
				step.prefix[1] = stateEnvelope(t, in, mark.ID, mark.Type, mark.SchemaVersion,
					event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: "different synthetic error"})
			case "intervening_decision":
				step.prefix[0], step.prefix[1] = mark, step.prefix[0]
			}
			steps[1] = step
			rejectMissing(t, steps, invalidMark, false)
			if name == "processing_failed" || name == "other_input_id" || name == "envelope_type" {
				t.Run("without_state", func(t *testing.T) {
					rejectMissing(t, steps, invalidMarkWithoutState, false)
				})
			}
		})
	}
}

func checkOrdinaryRefusals(t *testing.T) {
	t.Run("incomplete_refusal/invalid_mark", checkInvalidRefusalMarks)
	for _, tc := range []struct {
		name     string
		fault    stateFault
		variants []string
	}{
		{"intact_refusal", intact, []string{"plain", "with_prefix", "resume"}},
		{"incomplete_refusal/missing_mark", dropMark, []string{"plain", "with_prefix", "after_intact_refusal", "resume_matching", "resume_divergence"}},
		{"incomplete_refusal/missing_state", dropState, []string{"plain", "with_prefix", "stopping_text", "resume_matching"}},
		{"incomplete_refusal/missing_both", dropBoth, []string{"plain", "with_prefix", "resume_matching"}},
		{"incomplete_refusal/state_builder", failBuilder, []string{"plain", "with_prefix"}},
	} {
		for _, variant := range tc.variants {
			for _, kind := range []string{"fill", "lifecycle", "retirement", "clearance"} {
				if variant == "stopping_text" && kind != "retirement" {
					continue
				}
				for _, position := range []string{"first", "later"} {
					if variant == "after_intact_refusal" && position == "first" {
						continue
					}
					t.Run(tc.name+"/"+variant+"/"+kind+"/"+position, func(t *testing.T) {
						checkRefusalCase(t, kind, position, variant, tc.fault)
					})
				}
			}
		}
	}
}

func stateFailure(t *testing.T, original event.ProcessingFailedError) *event.ProcessingFailedError {
	t.Helper()
	failed := original
	t.Cleanup(func() {
		if failed != original {
			t.Errorf("changed processing failure for %s: %+v", original.InputID, failed)
		}
	})
	return &failed
}

// The stub injects the outcome independently of the structural input.
// No strategy counts a report or refuses an observation here (ADR 0030 §3).
func fatalSteps(t *testing.T, kind, position, outcome string) []stateStep {
	t.Helper()
	steps := stateSteps(t, "quiet_first")
	if position == "first" {
		steps = steps[:1]
	}
	in := markedInput(t, steps[0].in, kind, kind, uint64(len(steps)+1))
	cause := errors.New("synthetic observation error")
	if !event.RefusalStopsRun(in.Type) {
		cause = errors.New("synthetic report error")
	}
	step := stateStep{in: in, err: cause}
	if outcome != "plain" {
		step.err = stateFailure(t, event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: cause, Refused: outcome == "stopping"})
	}
	var mark event.Envelope
	if outcome == "counted" {
		mark = stateEnvelope(t, in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, 2,
			event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: cause.Error()})
	} else {
		mark = stateEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
			event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: step.err.Error()})
	}
	step.prefix = []event.Envelope{mark}
	return append(steps, step)
}

func checkMissingFatalMark(t *testing.T, steps []stateStep) {
	t.Helper()
	newStateRun(t, steps, true, intact).commit(t, steps, intact)
	rejectMissing(t, steps, dropFatalMark, false)
	rejectMissing(t, steps, dropFatalMark, true)
	checkStateResume(t, steps, true, intact, dropFatalMark)
}

// These prefixes test recording order only. They make no claim about
// which inputs cause a real order release (ADR 0030 §§1, 3).
func fatalPrefix(t *testing.T, in event.Envelope, name string) []event.Envelope {
	t.Helper()
	switch name {
	case "release":
		d := stateSteps(t, "release")[1].prefix[0]
		d.EventTime, d.RecordedAt = in.EventTime, in.RecordedAt
		return []event.Envelope{d}
	case "margin_alarm":
		p := event.MarginAlarmPayload{AccountID: "synthetic-boost", SnapshotID: in.ID, AsOf: at(2),
			Level: event.MarginAlarmUrgent, Cause: event.MarginAlarmCauseRatio,
			ExcessLiquidity: 1500, NetLiquidation: 8530, Ratio: 1500.0 / 8530, ReadingSet: true,
			LastReadingAt: at(2), LastReadingSet: true, Warning: 0.4, Urgent: 0.2, StaleMinutes: 30,
			Detail: "synthetic margin alarm"}
		return []event.Envelope{stateEnvelope(t, in, "alarm", event.MarginAlarmEventType, event.MarginAlarmSchemaVersion, p)}
	}
	state := stateEnvelope(t, in, "degraded", event.EngineStateEventType, event.EngineStateScopedVersion,
		event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached,
			ScopeInstrumentIDs: []string{"SPY"}, Detail: "order tw-1 refused: margin-exposure"})
	if name == "engine_state" {
		return []event.Envelope{state}
	}
	if name != "multi" {
		t.Fatalf("unknown prefix %q", name)
	}
	order := event.OrderRefusedPayload{AccountID: "synthetic-boost", PlanID: "order-planned:tw-1", ClientOrderID: "tw-1",
		Tag: "targets-decided:synthetic", InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, LimitPrice: 10,
		Reason: event.RefusedMarginExposure, Detail: "synthetic exposure limit", Figures: event.RiskFigures{
			NetLiquidation: 100, ReferencePrice: 10, ExposureBefore: 1.3, ExposureAfter: 1.6, OrderFraction: 0.3,
			Mark: 10, MarkSet: true, OrdersInDecision: 1}}
	return []event.Envelope{stateEnvelope(t, in, "order-refused", event.OrderRefusedEventType, order.SchemaVersion(), order), state}
}

func checkFatalRefusals(t *testing.T) {
	for _, tc := range []struct{ name, kind, outcome string }{
		{"F_mark_only/fill", "fill", "counted"},
		{"F_mark_only/snapshot", "snapshot", "counted"},
		{"F_mark_only/reconciliation", "reconciliation", "counted"},
		{"S_mark_only/typed", "snapshot", "stopping"},
		{"S_mark_only/plain", "snapshot", "plain"},
		{"S_reconciliation/typed", "reconciliation", "stopping"},
		{"S_reconciliation/plain", "reconciliation", "plain"},
	} {
		for _, position := range []string{"first", "later"} {
			t.Run(tc.name+"/"+position, func(t *testing.T) {
				checkMissingFatalMark(t, fatalSteps(t, tc.kind, position, tc.outcome))
			})
		}
	}
	for _, kind := range []string{"fill", "lifecycle", "retirement", "clearance"} {
		t.Run("S_report/"+kind, func(t *testing.T) {
			checkMissingFatalMark(t, fatalSteps(t, kind, "later", "stopping"))
		})
		if kind != "fill" {
			t.Run("F_report/"+kind, func(t *testing.T) {
				checkMissingFatalMark(t, fatalSteps(t, kind, "later", "counted"))
			})
		}
	}
	for _, tc := range []struct{ name, kind, outcome string }{
		{"F", "fill", "counted"}, {"S", "snapshot", "stopping"}, {"S/plain", "snapshot", "plain"},
	} {
		prefixes := []string{"release", "engine_state", "multi"}
		if tc.outcome == "plain" {
			prefixes = []string{"margin_alarm"}
		}
		for _, prefix := range prefixes {
			t.Run(tc.name+"/"+prefix, func(t *testing.T) {
				steps := fatalSteps(t, tc.kind, "later", tc.outcome)
				last := &steps[len(steps)-1]
				last.in.CorrelationID = "synthetic-correlation"
				last.prefix = append(fatalPrefix(t, last.in, prefix), last.prefix...)
				checkMissingFatalMark(t, steps)
			})
		}
	}
}

func checkInvalidFatalGroups(t *testing.T) {
	for _, tc := range []struct{ name, stamp, missing string }{
		{"final_state", "", ""},
		{"bad_stamp_after_state",
			"journal: emission 1 of event snapshot cannot be journalled: invalid event envelope: event source is required\n",
			"\njournal: event snapshot at input 2 is missing final strategy.account.state decision"},
	} {
		t.Run("plain/"+tc.name, func(t *testing.T) {
			steps := fatalSteps(t, "snapshot", "first", "plain")
			step := &steps[1]
			state, err := buildState(t, steps[0].in.ID, stateStep{in: step.in}, false)
			stateCheck(t, err)
			step.prefix = []event.Envelope{state}
			if tc.stamp != "" {
				bad := fatalPrefix(t, step.in, "engine_state")[0]
				bad.Source = ""
				step.prefix = append(step.prefix, bad)
			}
			want := "synthetic observation error\n" + tc.stamp +
				"journal: event snapshot at input 2 has unexpected strategy.account.state decision account-state:2\n" +
				"journal: event snapshot at input 2 is missing final strategy.input.refused version 1 mark input-refused:snapshot with its original reason" + tc.missing
			for _, throughEngine := range []bool{false, true} {
				r := newStateRun(t, steps, true, intact)
				r.commit(t, steps[:1], intact)
				before, prior := r.snapshot(t), r.Entries()
				apply := r.Apply
				if throughEngine {
					apply = r.through.Apply
				}
				out, err := apply(t.Context(), step.in)
				if throughEngine {
					err = errors.Unwrap(err)
				}
				if out != nil || !r.Failed() || err == nil || err.Error() != want {
					t.Fatalf("through engine=%t: released %d, failed=%t, got %v\nwant %s", throughEngine, len(out), r.Failed(), err, want)
				}
				checkStateCause(t, *step, err, unexpectedState)
				held := joined(prior, expectedGroup(*step, prior, []event.Envelope{state}))
				r.checkRejectionEvidence(t, *step, before, held, unexpectedState, func(err error) bool {
					cause := errors.Unwrap(err)
					return cause != nil && cause.Error() == want
				})
			}
		})
	}
	for _, tc := range []struct{ kind, outcome string }{{"fill", "counted"}, {"snapshot", "stopping"}} {
		for _, defect := range []string{"id", "type", "version", "input_id", "reason", "state_before_mark",
			"duplicate_mark", "conflicting_mark", "engine_state_after_mark", "release_after_mark", "bad_stamp_after_mark",
			"opposite_version", "failure_input_id", "failure_input_type"} {
			t.Run(tc.outcome+"/"+defect, func(t *testing.T) {
				steps := fatalSteps(t, tc.kind, "later", tc.outcome)
				newStateRun(t, steps, true, intact).commit(t, steps, intact)
				step := &steps[len(steps)-1]
				mark := &step.prefix[0]
				fault := invalidFatalMark
				switch defect {
				case "id":
					mark.ID += "-other"
				case "type":
					mark.Type = event.EngineStateEventType
				case "version":
					mark.SchemaVersion = 3
				case "failure_input_id", "failure_input_type":
					var original *event.ProcessingFailedError
					if !errors.As(step.err, &original) {
						t.Fatal("expected a typed failure")
					}
					failed := *original
					if defect == "failure_input_id" {
						failed.InputID += "-other"
					} else {
						failed.InputType = event.OrderLifecycleEventType
					}
					step.err = stateFailure(t, failed)
					if failed.Refused {
						// Keep the refusal text exact so only the error's identity is wrong (ADR 0030 §3).
						*mark = stateEnvelope(t, step.in, mark.ID, mark.Type, mark.SchemaVersion,
							event.InputRefusedPayload{InputID: step.in.ID, InputType: step.in.Type, Reason: failed.Error()})
					}
					fault = wrongFailureInput
				case "opposite_version":
					id, version, reason := fatalMarkExpectation(*step)
					in := step.in
					if version == 2 {
						*mark = stateEnvelope(t, in, id, event.InputRefusedEventType, 1,
							event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason})
					} else {
						*mark = stateEnvelope(t, in, id, event.InputRefusedEventType, 2,
							event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: event.OutcomeProcessingFailed, Reason: reason})
					}
				case "engine_state_after_mark", "release_after_mark":
					step.prefix = append(step.prefix, fatalPrefix(t, step.in, strings.TrimSuffix(defect, "_after_mark"))...)
				case "bad_stamp_after_mark":
					bad := fatalPrefix(t, step.in, "engine_state")[0]
					bad.Source = ""
					step.prefix = append(step.prefix, bad)
					fault = badFatalStamp
				case "duplicate_mark":
					step.prefix = []event.Envelope{*mark, *mark}
					fault = extraFatalMark
				case "conflicting_mark":
					other := "stopping"
					if tc.outcome == "stopping" {
						other = "counted"
					}
					conflict := fatalSteps(t, tc.kind, "later", other)
					step.prefix = []event.Envelope{conflict[len(conflict)-1].prefix[0], *mark}
					fault = extraFatalMark
				case "input_id", "reason":
					var fields map[string]string
					stateCheck(t, json.Unmarshal(mark.Payload, &fields))
					fields[defect] = "different"
					raw, err := json.Marshal(fields)
					stateCheck(t, err)
					mark.Payload, mark.PayloadHash = raw, event.HashPayload(raw)
				case "state_before_mark":
					ordinary := *step
					if event.RefusalStopsRun(step.in.Type) {
						ordinary.err = nil
					}
					state, err := buildState(t, steps[0].in.ID, ordinary, false)
					stateCheck(t, err)
					step.prefix = []event.Envelope{state, *mark}
					fault = unexpectedState
				}
				rejectMissing(t, steps, fault, false)
				rejectMissing(t, steps, fault, true)
			})
		}
	}
}

// The validation error must be a cause of the indexed stamp failure,
// even when Apply and resume contribute other errors (ADR 0030 §1).
func hasStampCause(err error, location, detail string) bool {
	if err == nil {
		return false
	}
	if cause := errors.Unwrap(err); cause != nil {
		if location != "" && strings.HasPrefix(err.Error(), location) {
			location = ""
		}
		return hasStampCause(cause, location, detail)
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		for _, child := range joined.Unwrap() {
			if hasStampCause(child, location, detail) {
				return true
			}
		}
		return false
	}
	return location == "" && err.Error() == detail
}

// Start from a committed control. Only the faulty run can emit a decision
// beyond the intact group. Nothing from the first bad stamp onward belongs
// in the live journal, and none of the group belongs in the log (ADR 0030 §1).
func checkStampFailure(t *testing.T, steps []stateStep, index int, defect string, branches ...error) {
	t.Helper()
	source := newStateRun(t, steps, true, intact)
	source.commit(t, steps, intact)
	source.checkBadStamp(t, steps, index, defect, 0, branches...)
}

const matchingPrefix = -1

// A bad stamp stops resume even when the prefix matches (ADR 0027 §6).
// A positive position names the first missing or changed decision
// (ADR 0030 §4). Zero leaves divergence unchecked.
func (source *stateRun) checkBadStamp(t *testing.T, steps []stateStep, index int, defect string, position int, branches ...error) {
	t.Helper()
	last := len(steps) - 1
	steps = slices.Clone(steps)
	step := &steps[last]
	in := step.in
	decisions := slices.Clone(step.prefix)
	var failed *event.ProcessingFailedError
	fatal := errors.As(step.err, &failed) || step.err != nil && event.RefusalStopsRun(in.Type)
	hasState := last > 0 && !fatal
	if hasState {
		state, err := buildState(t, steps[0].in.ID, *step, false)
		stateCheck(t, err)
		decisions = append(decisions, state)
	}
	if index == len(decisions) {
		decisions = append(decisions, fatalPrefix(t, in, "engine_state")...)
	}
	detail := "event source is required"
	switch defect {
	case "source":
		decisions[index].Source = ""
	case "payload_hash":
		decisions[index].PayloadHash = event.HashPayload([]byte(`{}`))
		detail = "payload hash does not match payload"
	default:
		t.Fatalf("unknown stamp defect %q", defect)
	}
	// A fatal outcome returns the prefix as is. Otherwise the handler
	// builds the state before adding any trailing emission.
	fault := intact
	switch {
	case fatal:
		step.prefix, fault = decisions, badFatalStamp
	case index < len(step.prefix):
		step.prefix = decisions[:len(step.prefix)]
	case hasState && index == len(step.prefix):
		fault = badStateStamp
	default:
		fault = badTrailingStamp
	}
	recorded := source.Entries()
	prior := recorded[:slices.IndexFunc(recorded, func(e journal.Entry) bool {
		return e.Kind == journal.KindInput && e.Envelope.ID == in.ID
	})]
	group := expectedGroup(*step, prior, decisions)
	for i, e := range group[1:] {
		d := e.Envelope
		if d.Type == event.AccountStateEventType {
			_, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			stateCheck(t, err)
		}
		err := d.Validate()
		if i == index {
			if err == nil || err.Error() != "invalid event envelope: "+detail {
				t.Fatalf("wrong fault at emission %d: %v", i, err)
			}
		} else {
			stateCheck(t, err)
		}
	}
	location := fmt.Sprintf("journal: emission %d of event %s cannot be journalled: ", index, in.ID)
	diagnostic := func(err error, _ string) bool {
		for _, branch := range branches {
			if !errors.Is(err, branch) {
				t.Errorf("lost application error %v in %v", branch, err)
				return false
			}
		}
		return hasStampCause(err, location, detail) &&
			(!hasState || strings.Contains(err.Error(), "missing final strategy.account.state decision"))
	}
	source.checkRejectedEmissions(t, steps, fault, decisions, prior, group[:index+1], position, diagnostic, location+detail)
}

// A bad stamp leaves only the preceding entries. A state decode error
// leaves the entire stamped group as live evidence. Neither advances
// the log, and resume keeps only the prior groups (ADR 0030 §§1, 4).
func (source *stateRun) checkRejectedEmissions(t *testing.T, steps []stateStep, fault stateFault, decisions []event.Envelope,
	prior, surviving []journal.Entry, position int, diagnostic func(error, string) bool, want string, paths ...string) {
	t.Helper()
	last := len(steps) - 1
	step := steps[last]
	in := step.in
	checkPath := func(t *testing.T, path string) {
		t.Helper()
		r := newStateRunWithHeader(t, steps, true, fault, source.log.Header())
		var before stateSnapshot
		var held []journal.Entry
		var out []event.Envelope
		var err error
		var wantDivergence string
		if path == "resume" {
			before, held, out, err = resumeStateRun(t, source, r, step)
			assertEntries(t, held, prior)
			r.checkLog(t, prior)
			switch {
			case position == matchingPrefix:
				var divergence *journal.ResumeDivergenceError
				if errors.As(err, &divergence) {
					t.Fatalf("matching prefix reported as a divergence: %v", divergence)
				}
			case position > 0:
				recorded := source.Entries()[len(prior):]
				wantDivergence = checkStampDivergence(t, err, in.ID, position, recorded, surviving)
			}
		} else {
			r.commit(t, steps[:last], intact)
			before = r.snapshot(t)
			held = joined(r.Entries(), surviving)
			apply := r.Apply
			if path == "engine" {
				apply = r.through.Apply
			}
			input := in
			input.Payload = bytes.Clone(in.Payload)
			out, err = apply(t.Context(), input)
			input.Payload[0] = '!'
		}
		if !reflect.DeepEqual(r.emitted, decisions) {
			t.Fatalf("%s: handler did not supply the expected emissions for %s", path, in.ID)
		}
		for _, d := range r.emitted {
			d.Payload[0] = '!'
		}
		checkStateCause(t, step, err, fault)
		matches := func(err error) bool { return diagnostic(err, wantDivergence) }
		_, committed := r.Committed(in.ID)
		if committed || out != nil || !r.Failed() || !matches(err) {
			t.Fatalf("%s: committed=%t, released=%d, failed=%t, got %v, want %s", in.ID, committed, len(out), r.Failed(), err, want)
		}
		if r.builds != source.builds {
			t.Fatalf("%s: got %d state builds, want %d", path, r.builds, source.builds)
		}
		r.checkRejectionEvidence(t, step, before, held, fault, matches)
	}
	if len(paths) == 0 {
		paths = []string{"recorder", "engine", "resume"}
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) { checkPath(t, path) })
	}
}

func checkStamps(t *testing.T) {
	checkGroupStamps(t)
	afterMark := func(name string, steps []stateStep, index int) {
		t.Run("after_mark/"+name, func(t *testing.T) {
			checkStampFailure(t, steps, index, "source")
		})
		t.Run("after_mark/"+name+"/payload_hash", func(t *testing.T) {
			checkStampFailure(t, steps, index, "payload_hash")
		})
	}
	for _, tc := range []struct{ name, kind, outcome string }{
		{"F", "fill", "counted"}, {"S", "snapshot", "stopping"},
	} {
		for _, position := range []string{"first", "later"} {
			t.Run("mark_only/"+tc.name+"/"+position, func(t *testing.T) {
				checkStampFailure(t, fatalSteps(t, tc.kind, position, tc.outcome), 0, "source")
			})
			afterMark("mark_only/"+tc.name+"/"+position, fatalSteps(t, tc.kind, position, tc.outcome), 1)
		}
		for _, defect := range []string{"source", "payload_hash"} {
			t.Run("middle/"+tc.name+"/"+defect, func(t *testing.T) {
				steps := fatalSteps(t, tc.kind, "later", tc.outcome)
				step := &steps[len(steps)-1]
				prefix := append(fatalPrefix(t, step.in, "release"), fatalPrefix(t, step.in, "engine_state")...)
				step.prefix = append(prefix, step.prefix...)
				checkStampFailure(t, steps, 1, defect)
			})
		}
	}
	for _, tc := range []struct{ name, kind, outcome string }{
		{"F_fill", "fill", "counted"}, {"S_snapshot", "snapshot", "stopping"},
		{"S_retirement", "retirement", "stopping"}, {"F_reconciliation", "reconciliation", "counted"},
		{"F_lifecycle", "lifecycle", "counted"}, {"S_clearance", "clearance", "stopping"},
	} {
		steps := fatalSteps(t, tc.kind, "later", tc.outcome)
		step := &steps[len(steps)-1]
		step.in.CorrelationID = "synthetic-correlation"
		step.prefix = append(fatalPrefix(t, step.in, "release"), step.prefix...)
		afterMark(tc.name, steps, 2)
		if tc.kind != "lifecycle" && tc.kind != "clearance" {
			t.Run("final_mark/"+tc.name, func(t *testing.T) {
				checkStampFailure(t, steps, 1, "source")
			})
		}
	}
	t.Run("control/configuration", func(t *testing.T) {
		steps := stateSteps(t, "quiet_first")[:1]
		newStateRun(t, steps, true, intact).commit(t, steps, intact)
	})
	for _, name := range []string{"final_state", "middle_engine_state"} {
		t.Run("control/"+name, func(t *testing.T) {
			steps := stateSteps(t, "release_after_state")
			step := &steps[len(steps)-1]
			if name == "middle_engine_state" {
				step.prefix = append(step.prefix, fatalPrefix(t, step.in, "engine_state")...)
			}
			checkStampFailure(t, steps, 1, "source")
		})
	}
}

// A successful application reaches the state builder after its entire
// prefix. Only construction fails in the two fresh runs (ADR 0030 §1).
func checkBuilderFailure(t *testing.T, steps []stateStep) {
	t.Helper()
	newStateRun(t, steps, true, intact).commit(t, steps, intact)
	rejectMissing(t, steps, failBuilder, false)
	rejectMissing(t, steps, failBuilder, true)
}

func builderReport(t *testing.T, variant string) []stateStep {
	t.Helper()
	steps := stateSteps(t, "quiet_first")
	if variant == "quiet" {
		in := markedInput(t, steps[0].in, "lifecycle", "report", 3)
		return append(steps, stateStep{in: in})
	}
	// The last sell can start buy planning on the same input (ADR 0030 §1).
	// Exercise that ordering only, without running a strategy or gate.
	report := markedInput(t, steps[0].in, "last_sell", "last-sell", 3)
	prefix := fatalPrefix(t, report, "release")
	if variant == "plan_and_release" {
		var release event.OrderReleasedPayload
		stateCheck(t, event.DecodeStrict(prefix[0].Payload, &release))
		plan := event.OrderPlannedPayload{AccountID: release.AccountID, Tag: release.Tag, ClientOrderID: release.ClientOrderID,
			InstrumentID: release.InstrumentID, Side: event.OrderSideBuy, Phase: event.OrderSideBuy, OrderType: event.OrderTypeLimit,
			Quantity: release.Quantity, LimitPrice: release.LimitPrice, TargetWeight: 1.4, HeldQuantity: 7,
			NetLiquidation: release.Figures.NetLiquidation, ReferencePrice: release.Figures.ReferencePrice, PriceBand: 0.05}
		d := stateEnvelope(t, report, release.PlanID, event.OrderPlannedEventType, plan.SchemaVersion(), plan)
		prefix = []event.Envelope{d, prefix[0]}
	}
	return append(steps, stateStep{in: report, prefix: prefix})
}

func builderReconciliation(t *testing.T, variant, position string) []stateStep {
	t.Helper()
	steps := stateSteps(t, "engine_state_last")
	if position == "first" {
		steps = slices.Delete(steps, 1, 2)
		steps[1].in.Sequence = 2
	}
	if variant == "engine_state" {
		return steps
	}
	step := &steps[len(steps)-1]
	step.in = markedInput(t, steps[0].in, "reconciliation", "reconciliation", step.in.Sequence)
	in := step.in
	result := event.ReconciliationResultPayload{AccountID: "synthetic-boost", ReconciliationID: "morning",
		InputID: in.ID, AnchorID: "snapshot", Classification: event.ReconciliationMatched, Action: event.ReconciliationActionContinue,
		Detail: "synthetic position matches", Components: []event.ReconciliationComponent{{
			Component: event.ReconciliationComponentPosition, InstrumentID: "SPY", Book: 140, Expected: 140, Observed: 140, Explained: true,
		}}}
	step.prefix = []event.Envelope{stateEnvelope(t, in, "result", event.ReconciliationResultEventType, result.SchemaVersion(), result)}
	if variant == "stopping_text" {
		// Match the typed control byte for byte, but fail only in the
		// builder. Error text cannot establish a refusal (ADR 0030 §3).
		control := fatalSteps(t, "reconciliation", position, "stopping")
		stopping := control[len(control)-1]
		if !reflect.DeepEqual(stopping.in, in) {
			t.Fatal("stopping control has a different input")
		}
		step.builderErr = errors.New(stopping.err.Error())
	}
	return steps
}

// Use the sale figures from ADR 0019 (sale back to 98%) and the
// synthetic dry-run cancellation from ADR 0026 point 3, "Mode".
func builderSnapshot(t *testing.T, variant, position string) []stateStep {
	t.Helper()
	steps := stateSteps(t, "quiet_first")
	if position == "first" {
		steps = steps[:1]
	}
	seq := uint64(len(steps) + 1)
	if variant == "quiet" {
		in := markedInput(t, steps[0].in, "snapshot", "snapshot", seq)
		return append(steps, stateStep{in: in})
	}
	broker := markedInput(t, steps[0].in, "urgent_snapshot", "snapshot", seq)
	alarm := fatalPrefix(t, broker, "margin_alarm")[0]
	plan := event.OrderPlannedPayload{AccountID: "synthetic-boost", Tag: alarm.ID, ClientOrderID: "tw-sale",
		InstrumentID: "SPY", Side: event.OrderSideSell, Phase: event.OrderSideSell, OrderType: event.OrderTypeLimit,
		Quantity: 54, LimitPrice: 85.5, TargetWeight: 0.98, NetLiquidation: 8530, HeldQuantity: 147,
		ReferencePrice: 90, PriceBand: 0.05, Sale: event.SaleFigures{
			Kind: event.SaleKindUrgent, Trigger: event.SaleTriggerMarginUrgent, SnapshotID: broker.ID,
			KeepShares: 93, ToTarget: 54, WithinHolding: 147, NeverBelow: 54}}
	planned := stateEnvelope(t, broker, "order-planned:"+plan.ClientOrderID, event.OrderPlannedEventType, plan.SchemaVersion(), plan)
	sale := event.OrderReleasedPayload{AccountID: plan.AccountID, Tag: plan.Tag, PlanID: planned.ID, ClientOrderID: plan.ClientOrderID,
		InstrumentID: plan.InstrumentID, Side: plan.Side, Quantity: plan.Quantity, LimitPrice: plan.LimitPrice, Mode: event.TradingModeDryRun,
		Figures: event.RiskFigures{NetLiquidation: 8530, ReferencePrice: 90, ExposureBefore: 147 * 90.0 / 8530,
			ExposureAfter: 93 * 90.0 / 8530, OrderFraction: 54 * 90.0 / 8530, OrdersInDecision: 1,
			RiskReducing: true, BrokerSet: true, BrokerHolding: 147}}
	released := stateEnvelope(t, broker, "risk-order-released:"+sale.ClientOrderID, event.OrderReleasedEventType, sale.SchemaVersion(), sale)
	prefix := []event.Envelope{released}
	if variant == "urgent_sale_full" {
		cancel := event.LimitOrderLifecyclePayload{AccountID: sale.AccountID, ClientOrderID: sale.ClientOrderID,
			InstrumentID: sale.InstrumentID, Side: sale.Side, Quantity: sale.Quantity, LimitPrice: sale.LimitPrice,
			Synthetic: true, Status: event.OrderLifecycleStatusCanceled, Message: "dry-run: never sent", OccurredAt: at(2)}
		canceled := stateEnvelope(t, broker, "synthetic-lifecycle:"+sale.ClientOrderID, event.OrderLifecycleEventType, cancel.SchemaVersion(), cancel)
		prefix = []event.Envelope{alarm, planned, released, canceled}
	}
	return append(steps, stateStep{in: broker, prefix: prefix})
}

func checkBuilderFailures(t *testing.T) {
	t.Run("quiet_report", func(t *testing.T) {
		checkBuilderFailure(t, builderReport(t, "quiet"))
	})
	for _, kind := range []string{"retirement", "clearance"} {
		t.Run("quiet_"+kind, func(t *testing.T) {
			steps := stateSteps(t, "quiet_first")
			in := markedInput(t, steps[0].in, kind, kind, 3)
			checkBuilderFailure(t, append(steps, stateStep{in: in}))
		})
	}
	for _, variant := range []string{"release", "plan_and_release"} {
		t.Run("report_with_prefix/"+variant, func(t *testing.T) {
			checkBuilderFailure(t, builderReport(t, variant))
		})
	}
	for _, position := range []string{"first", "later"} {
		for _, variant := range []string{"engine_state", "result_only", "stopping_text"} {
			t.Run("reconciliation/"+variant+"/"+position, func(t *testing.T) {
				checkBuilderFailure(t, builderReconciliation(t, variant, position))
			})
		}
		for _, variant := range []string{"quiet", "urgent_sale", "urgent_sale_full"} {
			t.Run("broker_snapshot/"+variant+"/"+position, func(t *testing.T) {
				checkBuilderFailure(t, builderSnapshot(t, variant, position))
			})
		}
	}
	for _, tc := range []struct{ kind, outcome string }{
		{"reconciliation", "stopping"}, {"lifecycle", "counted"}, {"reconciliation", "counted"},
	} {
		t.Run("exempt_controls/"+tc.outcome+"_"+tc.kind, func(t *testing.T) {
			steps := fatalSteps(t, tc.kind, "later", tc.outcome)
			newStateRun(t, steps, true, intact).commit(t, steps, intact)
		})
	}
	for _, variant := range []string{"report", "reconciliation", "broker_snapshot"} {
		t.Run("resume_matching/"+variant, func(t *testing.T) {
			var steps []stateStep
			switch variant {
			case "report":
				steps = builderReport(t, "release")
			case "reconciliation":
				steps = builderReconciliation(t, "result_only", "later")
			case "broker_snapshot":
				steps = builderSnapshot(t, "quiet", "later")
			}
			newStateRun(t, steps, true, intact).commit(t, steps, intact)
			checkStateResume(t, steps, true, dropState, failBuilder)
		})
	}
}

// Every state in a completed group must decode at its own version, even
// before another decision or an ordinary refusal mark (ADR 0030 §§1–4).
func checkStateDecoding(t *testing.T) {
	checkStrictStateResume(t)
	t.Run("two_unreadable_states", func(t *testing.T) {
		steps := stateSteps(t, "release")
		control, decisions := stateReleaseControl(t, steps)
		prior := control.Entries()[:control.Len()-1-len(decisions)]
		decisions = append(decisions, decisions[1])
		changeStateKeys(t, &decisions[1], `,"report":null`, "")
		changeStateKeys(t, &decisions[2], `"approval_disposition":"dry","accepted_approval_id":null`, `"approval_disposition":"dry"`)
		step := &steps[len(steps)-1]
		step.prefix = decisions
		group := expectedGroup(*step, prior, decisions)
		source := newStateRun(t, steps, false, dropState)
		source.commit(t, steps, dropState)
		want := fmt.Sprintf("journal: event %s at input %d cannot decode strategy.account.state at emission 1: account state.report is required\n"+
			"journal: event %s at input %d cannot decode strategy.account.state at emission 2: account state.start.accepted_approval_id is required",
			step.in.ID, step.in.Sequence, step.in.ID, step.in.Sequence)
		diagnostic := func(err error, _ string) bool {
			for errors.Unwrap(err) != nil {
				err = errors.Unwrap(err)
			}
			return err != nil && err.Error() == want
		}
		source.checkRejectedEmissions(t, steps, dropState, decisions, prior, group, matchingPrefix, diagnostic, want)
	})
	refused := stateSteps(t, "quiet_first")
	status := refusalStep(t, refused[0].in, "lifecycle", "status", "plain", 3)
	plainRefused := append(slices.Clone(refused), status)
	status.prefix = append(fatalPrefix(t, status.in, "release"), status.prefix...)
	refused = append(refused, status)
	bar := stateSteps(t, "unmarked_bar_error")
	bar[2].prefix = fatalPrefix(t, bar[2].in, "release")
	config := stateSteps(t, "second_configuration")
	config[1].prefix = fatalPrefix(t, config[1].in, "release")

	release := stateSteps(t, "release_after_state")
	quiet := slices.Clone(release)
	quiet[2].prefix = nil
	explained := slices.Clone(release)
	explained[2].prefix = slices.Concat(release[2].prefix, fatalPrefix(t, release[2].in, "engine_state"))
	interleaved := slices.Clone(explained)
	var second event.OrderReleasedPayload
	stateCheck(t, event.DecodeStrict(release[2].prefix[0].Payload, &second))
	second.PlanID, second.ClientOrderID = "order-planned:tw-2", "tw-2"
	interleaved[2].prefix = append(slices.Clone(explained[2].prefix),
		stateEnvelope(t, release[2].in, "release-2", event.OrderReleasedEventType, second.SchemaVersion(), second))

	type decodeCase struct {
		name      string
		steps     []stateStep
		positions []int // All state emission indexes, including the final state.
		index     int   // The only state to corrupt.
		fault     stateFault
	}
	cases := []decodeCase{
		{"null_list/a", builderReport(t, "release"), []int{1}, 1, nullStateOrders},
		{"null_list/b", stateSteps(t, "quiet_first"), []int{0}, 0, nullStateOrders},
		{"null_list/c", builderSnapshot(t, "urgent_sale", "later"), []int{1}, 1, nullStateOrders},
		{"unsupported_v2", release, []int{1}, 1, unsupportedStateVersion},
		{"ordinary_refusal/a", refused, []int{2}, 2, nullStateOrders},
		{"ordinary_refusal/b", refused, []int{2}, 2, unsupportedStateVersion},
		{"unmarked_error/a", bar, []int{1}, 1, nullStateOrders},
		{"unmarked_error/b", config, []int{1}, 1, nullStateOrders},
		{"unmarked_error/a_earlier", bar, []int{1, 2}, 1, nullStateOrders},
		{"unmarked_error/b_earlier", config, []int{0, 2}, 0, nullStateOrders},
		{"earlier_state/a", release, []int{1, 2}, 1, nullStateOrders},
		{"earlier_state/b", explained, []int{1, 2, 4}, 2, nullStateOrders},
		{"earlier_state/c", release, []int{0, 2}, 0, nullStateOrders},
		{"earlier_state/c2", quiet, []int{0, 1}, 0, nullStateOrders},
		{"earlier_state/d", refused, []int{1, 3}, 1, nullStateOrders},
		{"middle_state_own_version/a", release, []int{1, 2, 3}, 2, unsupportedStateVersion},
		{"middle_state_own_version/b", explained, []int{1, 3, 4}, 3, unsupportedStateVersion},
		{"middle_state_own_version/c", plainRefused, []int{0, 2}, 0, unsupportedStateVersion},
	}
	// Release, S0, engine state, S1, S2, second release, S3.
	positions := []int{1, 3, 4, 6}
	for _, index := range positions {
		cases = append(cases,
			decodeCase{fmt.Sprintf("every_position/orders_null/%d", index), interleaved, positions, index, nullStateOrders},
			decodeCase{fmt.Sprintf("every_position/version_2/%d", index), interleaved, positions, index, unsupportedStateVersion})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			steps := slices.Clone(tc.steps)
			last := len(steps) - 1
			step := steps[last]
			in := step.in
			source := newStateRun(t, tc.steps, true, intact)
			source.commit(t, tc.steps, intact)
			recorded := source.Entries()
			prior := recorded[:len(recorded)-len(source.emitted)-1]
			decisions := slices.Clone(source.emitted)
			// Copies for one input keep its canonical account-state:<input sequence>
			// ID (ADR 0030 §2). All inputs and unrelated decisions have distinct IDs.
			final := decisions[len(decisions)-1]
			for _, i := range tc.positions[:len(tc.positions)-1] {
				decisions = slices.Insert(decisions, i, final)
			}
			if end := tc.positions[len(tc.positions)-1]; len(decisions) != end+1 {
				t.Fatalf("expected final state at emission %d, got %d decisions", end, len(decisions))
			}
			if decisions[tc.index].Type != event.AccountStateEventType {
				t.Fatalf("expected account state at emission %d", tc.index)
			}
			state := &decisions[tc.index]
			p, err := event.DecodeAccountState(state.Payload, state.SchemaVersion)
			stateCheck(t, err)
			detail := "account state.orders must be a list"
			if tc.fault == unsupportedStateVersion {
				state.SchemaVersion = 2
				detail = "unsupported account state schema version 2"
			} else {
				p.Orders = nil
				state.Payload, err = json.Marshal(p)
				stateCheck(t, err)
				state.PayloadHash = event.HashPayload(state.Payload)
			}
			group := expectedGroup(step, prior, decisions)
			stateCheck(t, group[0].Envelope.Validate())
			for i, e := range group[1:] {
				d := e.Envelope
				stateCheck(t, d.Validate())
				if i == tc.index {
					_, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
					if err == nil || err.Error() != detail {
						t.Fatalf("emission %d: expected only %q, got %v", i, detail, err)
					}
				} else if d.Type == event.AccountStateEventType {
					source.checkState(t, step, d, prior)
				}
			}
			location := fmt.Sprintf("journal: event %s at input %d cannot decode strategy.account.state at emission %d: ", in.ID, in.Sequence, tc.index)
			diagnostic := func(err error, wantDivergence string) bool {
				// Only resume and its retries may report the checked
				// divergence alongside the decode failure (ADR 0030 §4).
				var divergence *journal.ResumeDivergenceError
				if errors.As(err, &divergence) != (wantDivergence != "") {
					return false
				}
				for errors.Unwrap(err) != nil {
					err = errors.Unwrap(err)
				}
				want := location + detail
				if step.err != nil {
					want = step.err.Error() + "\n" + want
				}
				if wantDivergence != "" {
					want = wantDivergence + "\n" + want
				}
				return hasStampCause(err, location, detail) && err.Error() == want
			}
			// The handler always builds the final state. Inject earlier faults
			// through the prefix, leaving that last build intact.
			fault := tc.fault
			if tc.index < len(decisions)-1 {
				fault = intact
			}
			steps[last].prefix = decisions[:len(decisions)-1]
			// The input occupies group position 1. If the first state matches
			// the recorded final state, the next decision is the first extra.
			position := tc.positions[0] + 2
			if reflect.DeepEqual(group[position-1], recorded[len(prior)+position-1]) {
				position++
			}
			source.checkRejectedEmissions(t, steps, fault, decisions, prior, group, position, diagnostic, location+detail)
		})
	}
}

func TestStateRecording(t *testing.T) {
	t.Run("conclusion", checkOrdinaryRefusals)
	t.Run("conclusion/duplicate", checkDuplicateStates)
	t.Run("conclusion/not_last", checkStateNotLast)
	t.Run("conclusion/wrong_mark", checkWrongMarks)
	t.Run("conclusion/duplicate_mark", checkDuplicateMarks)
	t.Run("conclusion/builder_failure", checkBuilderFailures)
	t.Run("conclusion/missing_fatal_mark", checkFatalRefusals)
	t.Run("conclusion/invalid_fatal_group", checkInvalidFatalGroups)
	t.Run("conclusion/stamp", checkStamps)
	t.Run("conclusion/decode", checkStateDecoding)
	t.Run("conclusion/history/configuration_id", checkConfigurationLink)
	t.Run("conclusion/history/predecessor", checkPredecessor)
	t.Run("conclusion/history/second_start", checkSecondStart)
	t.Run("conclusion/history/first_with_predecessor", checkFirstWithPredecessor)
	t.Run("conclusion/history/predecessor_on_resume", checkPredecessorOnResume)
	t.Run("conclusion/report/foreign_mark", checkForeignMark)
	t.Run("conclusion/report/refusal_reference_after_bad_stamp", checkRefusalReferenceAfterBadStamp)
	t.Run("conclusion/report/false_application", checkFalseApplication)
	t.Run("conclusion/report/false_refusal", checkFalseRefusal)
	t.Run("conclusion/report/false_repeat", checkFalseRepeat)
	t.Run("conclusion/report/repeated_control", checkRepeatedControl)
	t.Run("conclusion/report/foreign_mark_on_resume", checkForeignMarkOnResume)
	t.Run("conclusion/input", checkStateInputBinding)
	t.Run("conclusion/input/state_id", checkStateID)
	t.Run("conclusion/input/consistent_wrong_pair", checkConsistentWrongPair)
	t.Run("conclusion/input/resume_matching", checkMatchingInputResume)
	t.Run("conclusion/input/time", checkStateInputTime)
	t.Run("conclusion/run", func(t *testing.T) {
		checkStateRunIdentity(t)
		checkStateRunEnvelope(t)
		checkOpeningConfiguration(t)
	})
	t.Run("conclusion/run/exempt", checkExemptStateGroups)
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

// Stopping refusals keep their mark without account state (ADR 0030 §3).
func TestStateWriterRefusalExemptions(t *testing.T) {
	for _, kind := range []string{"broker_snapshot", "reconciliation"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "broker_snapshot" {
				kind = "snapshot"
			}
			steps := fatalSteps(t, kind, "later", "plain")
			newStateRun(t, steps, true, intact).commit(t, steps, intact)
		})
	}
	t.Run("wrapped_stopping", func(t *testing.T) {
		steps := stateSteps(t, "quiet_first")
		step := refusalStep(t, steps[0].in, "retirement", "retired", "stopping_text", 3)
		step.err = fmt.Errorf("%w", &event.ProcessingFailedError{InputID: step.in.ID, InputType: step.in.Type,
			Err: errors.New("synthetic report error"), Refused: true})
		steps = append(steps, step)
		newStateRun(t, steps, true, intact).commit(t, steps, intact)
	})
}

// Only the ordinary refusal requires state after its mark (ADR 0030 §3).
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
			if outcome == "ordinary" {
				rejectMissing(t, steps, dropState, false)
				rejectMissing(t, steps, dropState, true)
			}
		})
	}
}

// A valid prefix can itself end in state. That state was not the final
// emission and cannot make the prefix committable (ADR 0030 §1).
func TestStateWriterStateBeforeBadStamp(t *testing.T) {
	steps := stateSteps(t, "release")
	in := steps[1].in
	early, err := buildState(t, steps[0].in.ID, steps[1], false)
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
	r.checkRejected(t, steps[1], before, held, out, err, badStateStamp)
}
