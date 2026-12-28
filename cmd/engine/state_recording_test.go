package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// ADR 0030 §§1–4. The same input must stop delivery even when replay
// reproduces every surviving decision. Each case has its own intact twin.
func TestStateRecording(t *testing.T) {
	for _, tc := range []conclusionCase{
		{"missing_state/release", "close", 2, missingState},
		{"incomplete_refusal/missing_mark", "refusal", 3, invalidOrdinaryMark},
		{"incomplete_refusal/missing_state", "refusal", 3, missingState},
		{"incomplete_refusal/state_builder", "refusal", 3, missingState},
		{"missing_state/quiet_first", "bar", 2, missingState},
		{"missing_state/release_builder", "close", 2, missingState},
		{"missing_state/unmarked_bar_error", "bar", 3, missingState},
		{"stamp/middle_success", "close", 3, missingState},
		{"stamp/middle_F", "F", 3, missingMark},
		{"stamp/middle_S", "S", 3, missingMark},
		{"stamp/final_state", "close", 3, missingState},
		{"missing_fatal_mark/F", "F", 3, missingMark},
		{"missing_fatal_mark/S", "S", 3, missingMark},
		{"decode/null_list", "close", 3, "account state.orders must be a list"},
		{"decode/unsupported_v2", "close", 3, "unsupported account state schema version 2"},
		{"input/id", "close", 3, "input ID mismatch"},
		{"input/type", "close", 3, "input type mismatch"},
		{"input/sequence", "close", 3, "input sequence mismatch"},
		{"input/state_id", "close", 3, "state ID mismatch"},
		{"input/consistent_wrong_pair", "close", 3, "input sequence mismatch"},
		{"run/account", "close", 3, "account mismatch"},
		{"run/strategy", "close", 3, "strategy mismatch"},
		{"run/configuration_hash", "close", 3, "configuration hash mismatch"},
		{"run/strategy_version", "close", 3, "strategy version mismatch"},
		{"run/source", "close", 3, "source mismatch"},
		{"history/configuration_id", "close", 2, "configuration input ID mismatch"},
		{"history/predecessor", "close", 4, "predecessor mismatch"},
		{"history/second_start", "close", 3, "second start"},
		{"history/first_with_predecessor", "close", 2, "missing first start"},
		{"report/foreign_mark", "refusal", 4, "report refusal decision ID mismatch"},
		{"report/false_application", "refusal", 3, "report claims applied on refusal"},
		{"report/false_refusal", "applied", 3, "report claims refusal on success"},
	} {
		t.Run("conclusion/"+tc.name, tc.exercise)
	}
}

const (
	invalidOrdinaryMark = "has no valid strategy.input.refused mark"
	missingState        = "is missing final strategy.account.state decision"
	missingMark         = "is missing final strategy.input.refused"
)

type conclusionCase struct {
	name, kind string
	seq        uint64
	detail     string
}

func (c conclusionCase) fatal() bool { return c.kind == "F" || c.kind == "S" }
func (c conclusionCase) badStamp() bool {
	return strings.HasPrefix(c.name, "stamp/") || strings.HasSuffix(c.name, "/stamp")
}
func (c conclusionCase) markBuild() bool  { return strings.HasSuffix(c.name, "/build") }
func (c conclusionCase) stateBuild() bool { return strings.HasSuffix(c.name, "_builder") }

// The fixture names each decision before Apply. Only structural results
// (close, applied status and fatal outcomes) replace the inner handler.
// The real handler classifies bars and dry-run refusals (ADR 0026 §3).
type conclusionStep struct {
	in               event.Envelope
	kind             string
	reason           string
	prefix, complete []event.Envelope
	wire             []event.Envelope
}

type conclusionPlan struct {
	startFixture
	conclusionCase
	comp                composition
	steps               []conclusionStep
	next                event.Envelope
	prior, intact, held []journal.Entry
	faulty              []event.Envelope
}

func conclusionEnvelope(t *testing.T, base event.Envelope, id, typ string, v uint32, p interface{ Validate() error }) event.Envelope {
	t.Helper()
	startCheck(t, p.Validate())
	if schema, ok := p.(interface{ ValidateSchema(uint32) error }); ok {
		startCheck(t, schema.ValidateSchema(v))
	}
	raw := startJSON(t, p)
	return event.Envelope{ID: id, Type: typ, SchemaVersion: v, EnvelopeVersion: event.CurrentEnvelopeVersion,
		EventTime: base.EventTime, RecordedAt: base.RecordedAt, Source: "target-weight", ConfigurationHash: base.ConfigurationHash,
		StrategyVersion: base.StrategyVersion, Payload: raw, PayloadHash: event.HashPayload(raw)}
}

func (p *conclusionPlan) request(t *testing.T, kind string, seq uint64) event.Envelope {
	base := p.comp.configEnvelope
	at := boostSession(0)
	base.EventTime, base.RecordedAt = at, at.Add(time.Millisecond)
	id := fmt.Sprintf("input:%d", seq)
	var in event.Envelope
	switch kind {
	case "bar":
		bar := flatBar("SPY", 0)
		bar.PeriodEnd = at
		adjusted := bar.Raw
		adjusted.View = event.ViewAdjusted
		in = conclusionEnvelope(t, base, id, event.CompletedBarEventType, event.CompletedBarAdjustedVersion,
			event.CompletedBarAdjustedPayload{CompletedBarPayload: bar, Adjusted: adjusted, AdjustedBase: "2024-01-02"})
	case "close":
		in = conclusionEnvelope(t, base, id, event.SessionClosedEventType, event.SessionClosedSchemaVersion,
			event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
		in.CorrelationID = "synthetic-session"
	case "refusal", "applied":
		status := event.LimitOrderLifecyclePayload{AccountID: p.cfg.AccountID, ClientOrderID: "tw-unknown", OrderID: "order:11:7",
			InstrumentID: "SPY", Side: event.OrderSideBuy,
			Status: event.OrderLifecycleStatusCanceled, Quantity: 1, LimitPrice: 100, OccurredAt: at}
		in = conclusionEnvelope(t, base, id, event.OrderLifecycleEventType, status.SchemaVersion(), status)
	case "F":
		fill := event.TargetWeightFillPayload{AccountID: p.cfg.AccountID, ClientOrderID: "tw-1", FillID: "execution:" + id,
			InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, Price: 10, FilledAt: at}
		in = conclusionEnvelope(t, base, id, event.FillEventType, fill.SchemaVersion(), fill)
	case "S":
		snapshot := event.BrokerSnapshotPayload{AccountID: p.cfg.AccountID, AsOf: at, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
		in = conclusionEnvelope(t, base, id, event.BrokerSnapshotEventType, snapshot.SchemaVersion(), snapshot)
	default:
		t.Fatal(kind)
	}
	in.Sequence, in.Source = seq, p.comp.adapter
	if kind == "bar" || kind == "close" {
		in.Source = sourceMarketData
	}
	startCheck(t, in.Validate())
	startCheck(t, servingIdentity(p.comp).check(in))
	return in
}

// No venue or strategy claim. The dry release and scoped decision exercise
// preservation of an ordered prefix (ADR 0030 §§1, 3).
func (p *conclusionPlan) step(t *testing.T, kind string, seq uint64) conclusionStep {
	in := p.request(t, kind, seq)
	s := conclusionStep{in: in, kind: kind}
	switch kind {
	case "bar":
		if seq == 3 {
			s.reason = "targetweight: a second bar for SPY before its session closed"
		}
	case "refusal":
		s.reason = fmt.Sprintf("targetweight: %s %s reports order tw-unknown in a dry-run, which sends no order, so no venue can report on one: find what fed it before going on", in.Type, in.ID)
	case "close", "F", "S":
		release := event.OrderReleasedPayload{AccountID: p.cfg.AccountID, PlanID: "order-planned:tw-1", ClientOrderID: "tw-1", Tag: "targets-decided:synthetic",
			InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, LimitPrice: 588.26, Mode: event.TradingModeDryRun, Send: false,
			Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 560.25, ExposureBefore: 0.98, ExposureAfter: 1.4,
				OrderFraction: 0.42, Mark: 560, MarkSet: true, MarkDeviation: 0.0004, OrdersInDecision: 1}}
		s.prefix = []event.Envelope{conclusionEnvelope(t, in, "release", event.OrderReleasedEventType, release.SchemaVersion(), release)}
		if strings.HasPrefix(p.name, "stamp/middle_") {
			state := event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached,
				ScopeInstrumentIDs: []string{"SPY"}, Detail: "order tw-1 refused: margin-exposure"}
			s.prefix = append(s.prefix, conclusionEnvelope(t, in, "degraded", event.EngineStateEventType, event.EngineStateScopedVersion, state))
		}
	}
	if kind == "F" || kind == "S" {
		failure := newConclusionFailure(in, kind)
		s.reason = failure.Error()
		if kind == "F" {
			s.prefix = append(s.prefix, conclusionEnvelope(t, in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, 2,
				event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: "processing_failed", Reason: failure.Err.Error()}))
		}
	}
	if kind == "refusal" || kind == "S" {
		s.prefix = append(s.prefix, conclusionEnvelope(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, 1,
			event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: s.reason}))
	}
	s.complete = s.prefix
	if kind != "F" && kind != "S" {
		state := p.dryState(in, kind == "refusal")
		if seq == 2 {
			state.Start = &event.StateStart{ApprovalDisposition: "dry", ConfigurationInputID: p.comp.configEnvelope.ID}
		}
		s.complete = append(slices.Clone(s.prefix), conclusionEnvelope(t, in, fmt.Sprintf("account-state:%d", seq), event.AccountStateEventType, 1, state))
	}
	return s
}

func (p *conclusionPlan) dryState(in event.Envelope, refused bool) event.AccountStatePayload {
	state := p.initialState(in)
	state.Strategy.Boost = &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
	if in.Sequence > 2 {
		state.PreviousStateID = new(fmt.Sprintf("account-state:%d", in.Sequence-1))
		state.Book = []event.StateBook{}
		state.Standing = []event.StateStanding{}
	}
	if in.Type == event.OrderLifecycleEventType {
		state.Report = &event.StateReport{Outcome: "applied", ClientOrderIDs: []string{"tw-unknown"}, PossibleVenueOrderIDs: []string{}}
		if refused {
			state.Report.Outcome = "refused"
			state.Report.RefusalDecisionID = new("input-refused:" + in.ID)
		}
	}
	return state
}

func (c conclusionCase) plan(t *testing.T) *conclusionPlan {
	p := &conclusionPlan{startFixture: firstFixture(t, "boost", "config"), conclusionCase: c}
	p.comp = p.compose(t)
	startCheck(t, p.comp.configEnvelope.Validate())
	p.steps = []conclusionStep{{in: p.comp.configEnvelope, kind: "configuration"}}
	for seq := uint64(2); seq <= c.seq; seq++ {
		kind := c.kind
		if seq < c.seq {
			kind = "bar"
			if seq == 3 {
				kind = "refusal"
			}
		}
		p.steps = append(p.steps, p.step(t, kind, seq))
	}
	p.next = p.request(t, "close", c.seq+1)
	for i, s := range p.steps {
		p.prior = p.intact
		p.intact = p.predict(t, s, s.complete, false)
		for _, entry := range p.intact[len(p.prior)+1:] {
			if entry.Envelope.Type != event.AccountStateEventType {
				p.steps[i].wire = append(p.steps[i].wire, entry.Envelope)
			}
		}
	}
	s := p.target()
	p.faulty = p.change(t, s.complete)
	p.held = p.predict(t, s, p.faulty, true)
	return p
}

func (p *conclusionPlan) compose(t *testing.T) composition {
	c, err := compose(p.opts.configPath, p.opts.build, mustAsOf(t, p.opts.asOf))
	startCheck(t, err)
	if _, ok := c.handler.(journal.AccountStateWriter); ok || c.adapter != "ibkr" ||
		c.strategyVersion != event.ComposeStrategyVersion("boost", targetweight.BoostRulesVersion, p.opts.build) ||
		c.configurationHash != event.TargetWeightConfigurationHash(p.cfg) {
		t.Fatal("unexpected installed Boost composition")
	}
	return c
}

func (p *conclusionPlan) target() conclusionStep { return p.steps[len(p.steps)-1] }

// Predict decision numbering independently of the input and log counters.
// Validate even the suffix that the recorder must discard (ADR 0030 §1).
func (p *conclusionPlan) predict(t *testing.T, s conclusionStep, out []event.Envelope, fault bool) []journal.Entry {
	entries := append(slices.Clone(p.prior), journal.Entry{Kind: journal.KindInput, Envelope: s.in})
	sequence := uint64(len(entries)) - s.in.Sequence
	keep := true
	for i, d := range out {
		d.Sequence = sequence + uint64(i) + 1
		d.CausationID, d.CorrelationID = s.in.ID, s.in.CorrelationID
		if d.CorrelationID == "" {
			d.CorrelationID = s.in.ID
		}
		err := d.Validate()
		if fault && p.badStamp() && i == 1 {
			if err == nil || err.Error() != "invalid event envelope: event source is required" {
				t.Fatalf("stamp fault: %v", err)
			}
			keep = false
		} else {
			startCheck(t, err)
		}
		switch d.Type {
		case event.AccountStateEventType:
			state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			if fault && strings.HasPrefix(p.name, "decode/") {
				if err == nil || err.Error() != p.detail {
					t.Fatalf("wrong decode failure: %v", err)
				}
				if d.SchemaVersion == 2 {
					_, err = event.DecodeAccountState(d.Payload, 1)
					startCheck(t, err)
				}
			} else {
				startCheck(t, err)
				if !fault {
					p.checkState(t, s, d, state)
				}
			}
		case event.InputRefusedEventType:
			reason, err := event.RefusalMarkReason(s.in, d)
			startCheck(t, err)
			want := s.reason
			if s.kind == "F" {
				want = newConclusionFailure(s.in, "F").Err.Error()
			}
			if reason != want {
				t.Fatalf("mark reason = %q, want %q", reason, want)
			}
		}
		if keep {
			entries = append(entries, journal.Entry{Kind: journal.KindDecision, Envelope: d})
		}
	}
	return entries
}

func (p *conclusionPlan) checkState(t *testing.T, s conclusionStep, d event.Envelope, state event.AccountStatePayload) {
	in := s.in
	if state.AccountID != p.cfg.AccountID || state.StrategyID != "boost" || state.Strategy.Boost == nil ||
		state.InputID != in.ID || state.InputType != in.Type || state.InputSequence != in.Sequence ||
		d.ID != fmt.Sprintf("account-state:%d", in.Sequence) || d.SchemaVersion != 1 || d.Source != "target-weight" ||
		d.EventTime != in.EventTime || d.RecordedAt != in.RecordedAt ||
		d.ConfigurationHash != p.comp.configurationHash || d.StrategyVersion != p.comp.strategyVersion {
		t.Fatal("incorrect state binding")
	}
	if in.Sequence == 2 {
		if state.Start == nil || state.Start.ApprovalDisposition != "dry" || state.Start.ConfigurationInputID != p.steps[0].in.ID ||
			state.PreviousStateID != nil || len(state.Standing) != 1 || !emptyStartBooks(state.Book) {
			t.Fatal("incomplete dry start")
		}
	} else if state.Start != nil || state.PreviousStateID == nil || *state.PreviousStateID != p.prior[len(p.prior)-1].Envelope.ID {
		t.Fatal("wrong state predecessor")
	}
	r := state.Report
	switch s.kind {
	case "refusal":
		if r == nil || r.Outcome != "refused" || r.RefusalDecisionID == nil || *r.RefusalDecisionID != "input-refused:"+in.ID {
			t.Fatal("expected linked refusal")
		}
	case "applied":
		if r == nil || r.Outcome != "applied" || r.RefusalDecisionID != nil {
			t.Fatal("expected applied report")
		}
	default:
		if r != nil {
			t.Fatal("unexpected report")
		}
	}
}

// Make a private copy before changing one finished emission. Construction
// faults stop the producer before it returns that emission (ADR 0030 §§1, 3).
func (p *conclusionPlan) change(t *testing.T, complete []event.Envelope) []event.Envelope {
	out := cloneConclusion(complete)
	last := len(out) - 1
	switch {
	case p.badStamp():
		out[1].Source = ""
	case p.name == "incomplete_refusal/missing_mark":
		out = out[1:]
	case strings.HasPrefix(p.name, "missing_") || strings.HasPrefix(p.name, "incomplete_refusal/") || p.markBuild():
		out = out[:last]
	default:
		d := &out[last]
		state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		startCheck(t, err)
		switch p.name {
		case "decode/unsupported_v2":
			d.SchemaVersion = 2
		case "input/state_id":
			d.ID = "account-state:4"
		case "run/configuration_hash":
			cfg := p.cfg
			cfg.AccountID = "another-account"
			d.ConfigurationHash = event.TargetWeightConfigurationHash(cfg)
		case "run/strategy_version":
			d.StrategyVersion = event.ComposeStrategyVersion("boost", targetweight.BoostRulesVersion, "another-build")
		case "run/source":
			d.Source = "another-source"
		default:
			switch p.name {
			case "decode/null_list":
				state.Orders = nil
			case "input/id":
				state.InputID = "another-input"
			case "input/type":
				state.InputType = event.CompletedBarEventType
			case "input/sequence":
				state.InputSequence = 4
			case "input/consistent_wrong_pair":
				state.InputSequence, d.ID = 4, "account-state:4"
			case "run/account":
				state.AccountID = "another-account"
			case "run/strategy":
				state.StrategyID = "momentum"
				state.Strategy = event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}}
				state.Releases = []event.StateRelease{}
				state.CashAccount = []event.StateCashAccount{}
			case "history/configuration_id":
				state.Start.ConfigurationInputID = "another-opening"
			case "history/predecessor":
				state.PreviousStateID = new("account-state:2")
			case "history/second_start":
				first, err := event.DecodeAccountState(p.prior[2].Envelope.Payload, 1)
				startCheck(t, err)
				state.PreviousStateID, state.Start, state.Book, state.Standing = nil, first.Start, first.Book, first.Standing
			case "history/first_with_predecessor":
				state.Start = nil
				state.PreviousStateID = new("account-state:1")
			case "report/foreign_mark":
				state.Report.RefusalDecisionID = new(p.prior[len(p.prior)-2].Envelope.ID)
			case "report/false_application":
				state.Report.Outcome, state.Report.RefusalDecisionID = "applied", nil
			case "report/false_refusal":
				state.Report.Outcome, state.Report.RefusalDecisionID = "refused", new("input-refused:"+state.InputID)
			default:
				t.Fatal(p.name)
			}
			d.Payload = startJSON(t, state)
			d.PayloadHash = event.HashPayload(d.Payload)
		}
	}
	if reflect.DeepEqual(out, complete) {
		t.Fatal("fault changed nothing")
	}
	return out
}

func cloneConclusion(out []event.Envelope) []event.Envelope {
	copyOut := slices.Clone(out)
	for i := range copyOut {
		copyOut[i].Payload = bytes.Clone(out[i].Payload)
	}
	return copyOut
}

// Start from the writer's saved emission, independently of the injection.
// Allow only the named differences and their derived hash (ADR 0030 §§1–3).
func (p *conclusionPlan) matchesFault(t *testing.T, intact, got []event.Envelope) bool {
	t.Helper()
	if len(intact) == 0 {
		return false
	}
	last := len(intact) - 1
	switch {
	case p.badStamp():
		if len(intact) < 2 {
			return false
		}
		want := slices.Clone(intact)
		want[1].Source = ""
		return reflect.DeepEqual(got, want)
	case p.name == "incomplete_refusal/missing_mark":
		return reflect.DeepEqual(got, intact[1:])
	case p.detail == missingState || p.detail == missingMark:
		return reflect.DeepEqual(got, intact[:last])
	}
	if len(got) != len(intact) || !reflect.DeepEqual(got[:last], intact[:last]) {
		return false
	}
	want, actual := intact[last], got[last]
	state, err := event.DecodeAccountState(want.Payload, want.SchemaVersion)
	startCheck(t, err)
	switch p.name {
	case "decode/unsupported_v2":
		want.SchemaVersion = 2
	case "decode/null_list":
		state.Orders = nil
	case "input/id":
		state.InputID = "another-input"
	case "input/type":
		state.InputType = event.CompletedBarEventType
	case "input/sequence", "input/state_id", "input/consistent_wrong_pair":
		if p.name != "input/state_id" {
			state.InputSequence = p.next.Sequence
		}
		if p.name != "input/sequence" {
			want.ID = fmt.Sprintf("account-state:%d", p.next.Sequence)
		}
	case "run/account":
		state.AccountID = "another-account"
	case "run/strategy":
		state.StrategyID = "momentum"
		state.Strategy.Boost = nil
		state.Strategy.Momentum = &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}
		state.Releases, state.CashAccount = []event.StateRelease{}, []event.StateCashAccount{}
	case "run/configuration_hash":
		other := p.cfg
		other.AccountID = "another-account"
		want.ConfigurationHash = event.TargetWeightConfigurationHash(other)
	case "run/strategy_version":
		want.StrategyVersion = event.ComposeStrategyVersion(p.cfg.StrategyID, targetweight.BoostRulesVersion, "another-build")
	case "run/source":
		want.Source = "another-source"
	case "history/configuration_id":
		state.Start.ConfigurationInputID = "another-opening"
	case "history/predecessor":
		state.PreviousStateID = new(p.steps[1].complete[0].ID)
	case "history/second_start":
		opening := p.initialState(p.target().in)
		state.Book, state.Standing = opening.Book, opening.Standing
		state.Start = &event.StateStart{ApprovalDisposition: "dry", ConfigurationInputID: p.steps[0].in.ID}
		state.PreviousStateID = nil
	case "history/first_with_predecessor":
		state.Start, state.PreviousStateID = nil, new("account-state:1")
	case "report/foreign_mark":
		state.Report.RefusalDecisionID = new("input-refused:" + p.steps[2].in.ID)
	case "report/false_application":
		state.Report.Outcome, state.Report.RefusalDecisionID = "applied", nil
	case "report/false_refusal":
		state.Report.Outcome, state.Report.RefusalDecisionID = "refused", new("input-refused:"+p.target().in.ID)
	default:
		return false
	}
	want.Payload = startJSON(t, state)
	want.PayloadHash = event.HashPayload(want.Payload)
	return reflect.DeepEqual(actual, want)
}

func TestStateRecordingFaultNeedsIntactEmission(t *testing.T) {
	p := &conclusionPlan{conclusionCase: conclusionCase{name: "input/sequence"}}
	for _, empty := range [][]event.Envelope{nil, {}} {
		if p.matchesFault(t, empty, empty) || p.matchesFault(t, []event.Envelope{{}}, empty) {
			t.Fatal("accepted a substitution without both emissions")
		}
	}
	p.name = "stamp/final_state"
	if p.matchesFault(t, []event.Envelope{{}}, nil) {
		t.Fatal("accepted a stamp fault without the second emission")
	}
}

func newConclusionFailure(in event.Envelope, kind string) *event.ProcessingFailedError {
	return &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Refused: kind == "S", Err: errors.New("synthetic " + kind + " failure")}
}

// The probe is inside the writer. Validate the actual handler outcome
// before construction, including plain refusals with no mark (ADR 0030 §3).
type conclusionProbe struct {
	*targetweight.Handler
	plan                    *conclusionPlan
	fault                   bool
	calls, builds           []string
	original, construction  error
	fatal                   *event.ProcessingFailedError
	saved                   event.ProcessingFailedError
	before, after, returned []event.Envelope
	defect                  error
}

func (q *conclusionProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	p := q.plan
	i := len(q.calls)
	q.calls = append(q.calls, in.ID)
	if i >= len(p.steps) || !reflect.DeepEqual(in, p.steps[i].in) {
		q.defect = fmt.Errorf("unexpected Apply %s", in.ID)
		return nil, q.defect
	}
	s := p.steps[i]
	var out []event.Envelope
	var err error
	switch s.kind {
	case "close", "applied":
		out = cloneConclusion(s.prefix)
	case "F", "S":
		q.fatal = newConclusionFailure(in, s.kind)
		q.saved = *q.fatal
		out, err = q.fatalResult(s)
	default:
		out, err = q.Handler.Apply(ctx, in)
	}
	want := s.prefix
	original := err
	if q.fatal != nil {
		original = q.fatal
		if q.fault && p.markBuild() {
			want = want[:len(want)-1]
		}
	}
	if (original != nil) != (s.reason != "") || original != nil && original.Error() != s.reason ||
		!reflect.DeepEqual(out, want) || errors.As(err, new(*event.ProcessingFailedError)) != (q.fatal != nil) {
		q.defect = fmt.Errorf("unexpected inner result for %s: %w, %d emissions, want %q and %d", in.ID, err, len(out), s.reason, len(want))
	}
	if in.Sequence == p.seq {
		q.original = original
	}
	return out, err
}

// Validate the private payload before encoding, as Handler.recorded does.
// Failed validation must leave both errors and only the earlier prefix
// (ADR 0030 §§1, 3).
func (q *conclusionProbe) fatalResult(s conclusionStep) ([]event.Envelope, error) {
	out := cloneConclusion(s.prefix[:len(s.prefix)-1])
	f := q.fatal
	bad := q.fault && q.plan.markBuild()
	var payload interface{ Validate() error }
	if f.Refused {
		mark := event.InputRefusedPayload{InputID: f.InputID, InputType: f.InputType, Reason: f.Error()}
		if bad {
			mark.Reason = ""
		}
		payload = mark
	} else {
		mark := event.InputProcessingFailedPayload{InputID: f.InputID, InputType: f.InputType, Outcome: event.OutcomeProcessingFailed, Reason: f.Err.Error()}
		if bad {
			mark.Reason = ""
		}
		payload = mark
	}
	d := s.prefix[len(out)]
	if err := payload.Validate(); err != nil {
		q.construction = err
		return out, fmt.Errorf("%w; the refusal could not be recorded: targetweight: %s %s: %w", f, d.Type, d.ID, err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		q.defect = err
		return out, err
	}
	d.Payload, d.PayloadHash = raw, event.HashPayload(raw)
	return append(out, d), f
}

func (q *conclusionProbe) build(r targetweight.StateResult) (event.AccountStatePayload, error) {
	p := q.plan
	q.builds = append(q.builds, r.Input.ID)
	s := p.steps[len(q.calls)-1]
	if !reflect.DeepEqual(r.Input, s.in) || !reflect.DeepEqual(r.Opening, p.steps[0].in) ||
		!reflect.DeepEqual(r.Decisions, s.prefix) || (r.Err != nil) != (s.reason != "") ||
		r.Err != nil && r.Err.Error() != s.reason || r.Input.Sequence == p.seq && !sameConclusionError(r.Err, q.original) {
		q.defect = fmt.Errorf("builder received wrong outer result for %s", r.Input.ID)
	}
	if q.fault && p.stateBuild() && r.Input.Sequence == p.seq {
		q.construction = errors.New("synthetic account state construction failure")
		return event.AccountStatePayload{}, q.construction
	}
	return p.dryState(r.Input, r.Err != nil), nil
}

// Both directions exclude a new wrapper around the expected cause.
func sameConclusionError(a, b error) bool { return errors.Is(a, b) && errors.Is(b, a) }

type armedStateWriter interface {
	journal.AccountStateWriter
	AwaitApproval()
}

type conclusionWriter struct {
	armedStateWriter
	probe *conclusionProbe
}

func (w conclusionWriter) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	out, err := w.armedStateWriter.Apply(ctx, in)
	q := w.probe
	p := q.plan
	if in.Sequence != p.seq {
		return out, err
	}
	q.before = cloneConclusion(out)
	if q.fault && !p.stateBuild() && !p.markBuild() && reflect.DeepEqual(out, p.target().complete) {
		// Apply the prepared change only to the named emission, preserving
		// the writer's actual prefix, suffix and error.
		switch {
		case p.badStamp():
			out[1].Source = ""
		case p.name == "incomplete_refusal/missing_mark":
			out = out[1:]
		case len(p.faulty) < len(out):
			out = out[:len(out)-1]
		default:
			out[len(out)-1] = cloneConclusion(p.faulty)[len(out)-1]
		}
	}
	q.after = cloneConclusion(out)
	q.returned = out
	if q.construction == nil && !sameConclusionError(err, q.original) {
		q.defect = fmt.Errorf("writer changed Apply error: %w", err)
	}
	return out, err
}

func (q *conclusionProbe) wrap(c composition) replay.Handler {
	q.Handler = c.handler.(*targetweight.Handler)
	writer := targetweight.WithAccountState(q, q.build)
	var outer replay.Handler = conclusionWriter{writer, q}
	if _, ok := outer.(journal.AccountStateWriter); !ok {
		q.defect = errors.New("missing writer declaration")
	}
	return outer
}

func (q *conclusionProbe) check(t *testing.T) {
	t.Helper()
	startCheck(t, q.defect)
	p := q.plan
	var calls, builds []string
	for _, s := range p.steps {
		calls = append(calls, s.in.ID)
		if s.in.Sequence > 1 && s.kind != "F" && s.kind != "S" {
			builds = append(builds, s.in.ID)
		}
	}
	before, after := p.target().complete, p.target().complete
	if q.fault {
		after = p.faulty
		intact := q.before
		if p.markBuild() || p.stateBuild() {
			intact = before
			before = after
		}
		if !p.matchesFault(t, intact, q.after) {
			t.Fatalf("%s changed emissions beyond the intended fault", p.name)
		}
	}
	if !slices.Equal(q.calls, calls) || !slices.Equal(q.builds, builds) || !reflect.DeepEqual(q.before, before) || !reflect.DeepEqual(q.after, after) {
		t.Fatalf("Apply %v builds %v, writer returned %d then %d emissions, want %d then %d", q.calls, q.builds, len(q.before), len(q.after), len(before), len(after))
	}
	if (q.construction != nil) != (q.fault && (p.stateBuild() || p.markBuild())) {
		t.Fatalf("unexpected construction outcome: %v", q.construction)
	}
}
