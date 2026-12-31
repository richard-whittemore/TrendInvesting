package targetweight_test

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
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

func ambOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ambClone(in event.Envelope) event.Envelope {
	in.Payload = bytes.Clone(in.Payload)
	return in
}

type ambFixture struct {
	cfg       event.TargetWeightConfigurationPayload
	header    journal.LogHeader
	inputs    []event.Envelope
	decisions [][]event.Envelope
	orders    []event.OrderReleasedPayload
	ids       []string
	clean     event.Envelope
}

func (f *ambFixture) handler(t *testing.T) *targetweight.Handler {
	h, err := targetweight.New(f.header.StrategyVersion, f.cfg, targetweight.Options{DecideFrom: sessionEnd(0)})
	ambOK(t, err)
	if h.ConfigurationHash() != f.header.ConfigurationHash {
		t.Fatal("handler configuration differs")
	}
	if _, ok := any(h).(journal.AccountStateWriter); ok {
		t.Fatal("ordinary handler opted in")
	}
	h.AwaitApproval()
	return h
}

// Rebuild the engine opening after selecting paper mode and the current
// quantity rule. Only input shapes come from the simulators (ADRs 0016,
// 0026 point 2 and 0030 §1).
func ambSetup(t *testing.T, strategy, kind string) *ambFixture {
	var borrowed []event.Envelope
	cfg, rules, cash := testConfiguration(), targetweight.BoostRulesVersion, 4000.0
	cfg.AccountID, cfg.Mode = "DUfixture", event.TradingModePaper
	if strategy == "momentum" {
		cfg, rules, cash = momentumConfiguration(), targetweight.MomentumRulesVersion, 10000
		fractional(&cfg)
	}
	observation := kind == "snapshot" || kind == "reconciliation"
	if !observation {
		if strategy == "momentum" {
			borrowed = simulateMomentum(t, momentumOptions{mutate: fractional, silentVenue: true, stopAfter: "2025-01-31"}).inputs[1:]
		} else {
			borrowed = simulate(t, options{closes: syntheticCloses()[:1]}).inputs[1:]
		}
	}
	ambOK(t, cfg.Validate())
	ambOK(t, cfg.ValidateSchema(cfg.SchemaVersion()))
	hash := event.TargetWeightConfigurationHash(cfg)
	version := event.ComposeStrategyVersion(strategy, rules, "synthetic")
	id, v, build, err := event.DecomposeStrategyVersion(version)
	ambOK(t, err)
	if id != cfg.StrategyID || v != rules || build != "synthetic" {
		t.Fatal(version)
	}
	f := &ambFixture{cfg: cfg, header: journal.NewLogHeader(hash, version)}
	at := sessionEnd(0).Add(-12 * time.Hour)
	a := event.OperatorRunApprovedPayload{AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: at.Add(-time.Minute),
		StartingBook: &event.StartingBook{Currency: "USD", TotalCash: cash, Positions: []event.AccountPosition{}}}
	if strategy == "momentum" {
		a.Momentum = &event.MomentumStateInForce{}
	} else {
		a.Boost.Latched = new(false)
	}
	if observation {
		a.StartingBook.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: 10}}
	}
	ambOK(t, a.Validate())
	ambOK(t, a.ValidateSchema(event.OperatorRunApprovedSchemaVersion))
	s := &stream{hash: hash}
	opening := s.envelope(t, event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), "configuration:"+hash, at, cfg)
	approval := s.envelope(t, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approval", at, a)
	opening.Source, approval.Source = "engine", "engine"
	prefix := []event.Envelope{opening, approval}
	if observation {
		p := event.AccountCashSnapshotPayload{AccountPositionsSnapshotPayload: event.AccountPositionsSnapshotPayload{AccountID: cfg.AccountID, AsOf: sessionEnd(0), Currency: "USD", NetLiquidation: cash + 1000, Positions: a.StartingBook.Positions}, SettledCash: new(cash), TotalCash: cash}
		prefix = append(prefix, s.envelope(t, event.AccountSnapshotEventType, 4, "book", p.AsOf, p))
	}
	h := f.handler(t)
	for _, in := range append(prefix, borrowed...) {
		in.StrategyVersion, in.ConfigurationHash, in.Sequence = version, hash, uint64(len(f.inputs)+1)
		if strategy == "boost" {
			in.Payload = bytes.ReplaceAll(in.Payload, []byte(`"account_id":"joint"`), []byte(`"account_id":"DUfixture"`))
		}
		in.PayloadHash = event.HashPayload(in.Payload)
		ambOK(t, in.Validate())
		if event.RecordsRefusal(in.Type) {
			t.Fatalf("unexpected earlier report %s", in.ID)
		}
		out := mustApply(t, h, ambClone(in))
		if in.Sequence == 2 && strategy == "momentum" && (len(out) != 1 || out[0].Type != event.RunApprovalAcceptedEventType) {
			t.Fatal("missing Momentum acceptance")
		}
		f.inputs = append(f.inputs, in)
		f.decisions = append(f.decisions, out)
		f.orders = released(t, out)
		if len(f.orders) > 0 {
			break
		}
	}
	if !observation && (len(f.orders) == 0 || strategy == "momentum" && len(f.orders) < 2) {
		t.Fatalf("insufficient releases: %d", len(f.orders))
	}
	for _, o := range f.orders {
		if !o.Send || o.Mode != event.TradingModePaper || o.AccountID != cfg.AccountID || o.Side != event.OrderSideBuy || o.QuantityScale != cfg.Execution.QuantityScale() ||
			strategy == "momentum" && o.QuantityScale != event.FractionalQuantityScale || o.Tag != f.orders[0].Tag || slices.Contains(f.ids, o.ClientOrderID) {
			t.Fatalf("wrong paper buy: %+v", o)
		}
		f.ids = append(f.ids, o.ClientOrderID)
	}
	slices.Sort(f.ids)
	s.sequence = uint64(len(f.inputs))
	at = f.inputs[len(f.inputs)-1].EventTime.Add(time.Minute)
	var o event.OrderReleasedPayload
	if !observation {
		o = f.orders[0]
	}
	switch kind {
	case "fill":
		p := event.TargetWeightFillPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "execution:first", InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, Price: o.LimitPrice, FilledAt: at}
		ambOK(t, p.ValidateSchema(p.SchemaVersion()))
		f.clean = s.envelope(t, event.FillEventType, p.SchemaVersion(), kind, at, p)
	case "lifecycle":
		p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-1", InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, Status: event.OrderLifecycleStatusCanceled, OccurredAt: at}
		ambOK(t, p.ValidateSchema(p.SchemaVersion()))
		f.clean = s.envelope(t, event.OrderLifecycleEventType, p.SchemaVersion(), kind, at, p)
	case "retirement":
		p := event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver, Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
		ambOK(t, p.ValidateSchema(p.SchemaVersion()))
		f.clean = s.envelope(t, event.OrderRetiredEventType, p.SchemaVersion(), kind, at, p)
	case "clearance":
		rec, err := operator.RebalanceCleared(event.RebalanceClearedPayload{AccountID: cfg.AccountID, AsOf: at, DecisionID: o.Tag, ClientOrderIDs: f.ids, Operator: "owner", Detail: "cancelled"})
		ambOK(t, err)
		f.clean = rec.Envelope(s.sequence+1, version, hash)
	case "snapshot":
		p := event.BrokerSnapshotPayload{AccountID: cfg.AccountID, AsOf: at, MarketOpen: true, Unreadable: []string{}, NetLiquidation: cash, ExcessLiquidity: cash, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
		f.clean = s.envelope(t, event.BrokerSnapshotEventType, 1, kind, at, p)
	case "reconciliation":
		p := event.ReconciliationPayload{AccountID: cfg.AccountID, ReconciliationID: "morning", Trigger: event.ReconciliationTriggerMorning, AsOf: at, Unreadable: []string{}, Positions: a.StartingBook.Positions, TotalCash: cash, Currency: "USD"}
		f.clean = s.envelope(t, event.ReconciliationEventType, p.SchemaVersion(), kind, at, p)
	}
	f.clean.StrategyVersion = version
	if strategy == "momentum" {
		f.clean.CorrelationID = "explicit"
	}
	ambOK(t, f.clean.Validate())
	ambOK(t, event.RefuseAmbiguousPayload(f.clean.Type, f.clean.Payload))
	f.unnamed(t, h)
	mustApply(t, h, ambClone(f.clean))
	if kind == "fill" && h.GateFilled(o.ClientOrderID) != o.Quantity {
		t.Fatal("clean buy did not credit gate")
	}
	return f
}

func (f *ambFixture) unnamed(t *testing.T, h *targetweight.Handler) {
	for _, id := range f.ids {
		if h.GateFilled(id) != 0 || h.BoostNamed(id) {
			t.Fatalf("already reported %s", id)
		}
		if f.cfg.StrategyID == "momentum" {
			if o, ok := h.MomentumOrder(id); !ok || o.Venue || o.Terminal || len(o.Fills) != 0 || o.Filled != 0 {
				t.Fatalf("not a silent order %s", id)
			}
		} else if !h.BoostUndecided(id) {
			t.Fatalf("already decided %s", id)
		}
	}
}

func (f *ambFixture) twin(t *testing.T) *targetweight.Handler {
	h := f.handler(t)
	for _, in := range f.inputs {
		mustApply(t, h, ambClone(in))
	}
	f.unnamed(t, h)
	return h
}

type ambProbe struct {
	*targetweight.Handler
	calls, builds int
	input         event.Envelope
	out           []event.Envelope
	err           error
}

func (p *ambProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	p.calls++
	p.input = ambClone(in)
	out, err := p.Handler.Apply(ctx, in)
	p.err = err
	p.out = nil
	for _, d := range out {
		p.out = append(p.out, ambClone(d))
	}
	return out, err
}

func (f *ambFixture) state(in event.Envelope) event.AccountStatePayload {
	p := startPayload(in)
	p.AccountID, p.StrategyID = f.cfg.AccountID, f.cfg.StrategyID
	p.Standing[0].AccountID = p.AccountID
	if p.StrategyID == "momentum" {
		p.Strategy = event.StateStrategy{Momentum: &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}}
		p.Releases = []event.StateRelease{}
		p.CashAccount = []event.StateCashAccount{{AccountID: p.AccountID, CashRule: f.cfg.Execution.CashRule}}
	}
	if in.Sequence > 2 {
		p.PreviousStateID = new(fmt.Sprintf("account-state:%d", in.Sequence-1))
		p.Standing = []event.StateStanding{}
		p.Book = []event.StateBook{}
		if p.Strategy.Momentum != nil {
			p.CashAccount = []event.StateCashAccount{}
		}
	}
	return p
}

func ambEmission(t *testing.T, in event.Envelope, id, kind string, p any) event.Envelope {
	raw, err := json.Marshal(p)
	ambOK(t, err)
	return event.Envelope{ID: id, Type: kind, SchemaVersion: 1, EnvelopeVersion: event.CurrentEnvelopeVersion, Source: "target-weight", StrategyVersion: in.StrategyVersion, ConfigurationHash: in.ConfigurationHash, EventTime: in.EventTime, RecordedAt: in.RecordedAt, Payload: raw, PayloadHash: event.HashPayload(raw)}
}

type ambFile struct {
	*os.File
	writes [][]byte
	syncs  int
}

func (f *ambFile) Write(b []byte) (int, error) {
	if len(f.writes) != f.syncs {
		return 0, errors.New("write without preceding sync")
	}
	f.writes = append(f.writes, bytes.Clone(b))
	return f.File.Write(b)
}
func (f *ambFile) Sync() error {
	if err := f.File.Sync(); err != nil {
		return err
	}
	f.syncs++
	return nil
}

type ambRecorder struct {
	*journal.Recorder
	out []event.Envelope
	err error
}

func (r *ambRecorder) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	r.out, r.err = r.Recorder.Apply(ctx, in)
	return r.out, r.err
}

type ambRun struct {
	probe  *ambProbe
	file   *ambFile
	rec    *ambRecorder
	engine *replay.Engine
	want   []journal.Entry
	seq    uint64
}

func (r *ambRun) group(t *testing.T, in event.Envelope, out []event.Envelope) []event.Envelope {
	r.want = append(r.want, journal.Entry{Kind: journal.KindInput, Envelope: in})
	var stamped []event.Envelope
	for _, d := range out {
		r.seq++
		d.Sequence, d.CausationID, d.CorrelationID = r.seq, in.ID, in.CorrelationID
		if d.CorrelationID == "" {
			d.CorrelationID = in.ID
		}
		ambOK(t, d.Validate())
		r.want = append(r.want, journal.Entry{Kind: journal.KindDecision, Envelope: d})
		stamped = append(stamped, d)
	}
	return stamped
}

func (r *ambRun) lookup(t *testing.T, in event.Envelope, out []event.Envelope, reason string) {
	got, ok := r.rec.Committed(in.ID)
	// The reply numbering fields are covered by the recorder tests (ADR
	// 0030 §1); this compares the committed group itself.
	got.WritesAccountState, got.AccountStatesBefore = false, 0
	if !ok || r.rec.Failed() || !reflect.DeepEqual(got, journal.Committed{Input: in, Decisions: out, Refusal: reason}) {
		t.Fatalf("wrong held group for %s", in.ID)
	}
}

func (f *ambFixture) recorder(p *ambProbe, log *journal.LogWriter, on bool) *ambRecorder {
	if !on {
		return &ambRecorder{Recorder: journal.NewDurableRecorder(p, log, journal.DefaultMaxRecords)}
	}
	writer := targetweight.WithAccountState(p, func(result targetweight.StateResult) (event.AccountStatePayload, error) {
		p.builds++
		return f.state(result.Input), nil
	})
	return &ambRecorder{Recorder: journal.NewAccountStateRecorder(writer, log, journal.DefaultMaxRecords)}
}

func (f *ambFixture) open(t *testing.T, on bool) *ambRun {
	p := &ambProbe{Handler: f.handler(t)}
	file, err := os.CreateTemp(t.TempDir(), "run-*.log")
	ambOK(t, err)
	t.Cleanup(func() { _ = file.Close() })
	r := &ambRun{probe: p, file: &ambFile{File: file}}
	log, err := journal.CreateLog(r.file, f.header)
	ambOK(t, err)
	r.rec = f.recorder(p, log, on)
	r.engine, err = replay.New(r.rec)
	ambOK(t, err)
	for i, in := range f.inputs {
		ds := slices.Clone(f.decisions[i])
		if on && i > 0 {
			state := f.state(in)
			if i == 1 {
				state.Start = &event.StateStart{ConfigurationInputID: f.inputs[0].ID, ApprovalDisposition: "accepted", AcceptedApprovalID: &in.ID}
				state.Standing[0].AcceptedApprovalID = &in.ID
			}
			ds = append(ds, ambEmission(t, in, fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, state))
		}
		want := r.group(t, in, ds)
		got, err := r.engine.Apply(t.Context(), ambClone(in))
		ambOK(t, err)
		if !slices.EqualFunc(got, want, func(a, b event.Envelope) bool { return reflect.DeepEqual(a, b) }) {
			t.Fatalf("wrong decisions at %s", in.ID)
		}
		r.lookup(t, in, want, "")
	}
	return r
}

func (r *ambRun) recordings(t *testing.T, h journal.LogHeader) (logBytes, journalBytes []byte) {
	raw, err := os.ReadFile(r.file.Name())
	ambOK(t, err)
	if len(r.file.writes) != r.file.syncs || r.file.syncs != r.probe.calls+1 || !bytes.Equal(raw, bytes.Join(r.file.writes, nil)) || !reflect.DeepEqual(r.rec.Entries(), r.want) {
		t.Fatal("held entries, writes or syncs differ")
	}
	header, err := r.rec.Header(h.ConfigurationHash, h.StrategyVersion)
	ambOK(t, err)
	var buf bytes.Buffer
	ambOK(t, r.rec.WriteJournal(&buf, header))
	return raw, buf.Bytes()
}

func (f *ambFixture) intact(t *testing.T, r *ambRun, on bool) []byte {
	raw, j := r.recordings(t, f.header)
	got, err := journal.RecoverLog(bytes.NewReader(raw))
	ambOK(t, err)
	if got.Header != f.header || got.Stopped || got.Torn != nil || !reflect.DeepEqual(got.Entries, r.want) {
		t.Fatal("wrong recovered prefix")
	}
	_, err = journal.Verify(bytes.NewReader(j))
	ambOK(t, err)
	_, records, err := journal.Read(bytes.NewReader(j))
	ambOK(t, err)
	if len(records) != len(r.want) {
		t.Fatal("incomplete journal")
	}
	states := 0
	for i, e := range r.want {
		d := e.Envelope
		if records[i].Kind != e.Kind || !reflect.DeepEqual(records[i].Envelope, d) {
			t.Fatalf("journal differs at %s", d.ID)
		}
		if d.Type == event.AccountStateEventType {
			states++
			_, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			ambOK(t, err)
		}
	}
	n := 0
	if on {
		n = len(f.inputs) - 1
	}
	if states != n || r.probe.builds != n || r.probe.calls != len(f.inputs) {
		t.Fatalf("prefix states=%d builds=%d want %d", states, r.probe.builds, n)
	}
	return raw
}

// The second decoded key determines whether a repeat can name the key.
// Keep the raw member separate from that finding (ADR 0027, How it is read).
type ambFault struct {
	name, member string
	finding      event.KeyFinding
}

func ambCases(t *testing.T, run func(*testing.T, string, string, ambFault)) {
	for _, strategy := range []string{"boost", "momentum"} {
		for _, kind := range []string{"fill", "lifecycle", "retirement", "clearance", "snapshot", "reconciliation"} {
			add := func(fault, depth, member, key, path string) {
				name := fault + "/" + strategy + "/" + kind + "/" + depth
				a := ambFault{name, member, event.KeyFinding{Path: path, Key: key, Quoted: key != "", NonASCII: fault == "non_ascii"}}
				t.Run(name, func(t *testing.T) { run(t, strategy, kind, a) })
			}
			add("repeat", "top", `"account_id":"other-account"`, "account_id", "account_id")
			add("repeat", "nested", `"x":{"a":1,"a":2}`, "a", "x.a")
			add("non_ascii", "top", `"ſide":1`, "", "<a key>")
			add("non_ascii", "nested", `"x":{"ſide":1}`, "", "x.<a key>")
			if kind == "fill" {
				for _, v := range []struct{ name, root, inner string }{
					{"case", "ACCOUNT_ID", "A"},
					{"escape", `account_\u0069d`, `\u0061`},
					{"folded_escaped", `ACCOUNT_\u0049D`, `\u0041`},
				} {
					add("repeat", "top/"+v.name, `"`+v.root+`":"other-account"`, "account_id", "account_id")
					add("repeat", "nested/"+v.name, `"x":{"`+v.inner+`":1,"a":2}`, "a", "x.a")
				}
				add("repeat", "top/case_reversed", `"account_id":"other-account"`, "", "<a key>")
				add("non_ascii", "top/escaped", `"\u017fide":"sell"`, "", "<a key>")
				add("non_ascii", "nested/escaped", `"x":{"\u017fide":"sell"}`, "", "x.<a key>")
			}
			if kind == "reconciliation" {
				add("repeat", "array", `"quantity":99`, "quantity", "positions[0].quantity")
				add("non_ascii", "array", `"\u017fnstrument_id":"other"`, "", "positions[0].<a key>")
			}
		}
	}
}

func (a ambFault) mutate(t *testing.T, clean event.Envelope, account string) (in event.Envelope, cause string) {
	in = ambClone(clean)
	raw := string(in.Payload)
	if strings.Count(raw, `"account_id":`) != 1 || !strings.Contains(raw, `"account_id":"`+account+`"`) || account == "other-account" || strings.Contains(raw, `"x":`) {
		t.Fatal("wrong clean object")
	}
	start := "{"
	if strings.HasSuffix(a.name, "/case_reversed") {
		raw = strings.Replace(raw, `"account_id":`, `"ACCOUNT_ID":`, 1)
	}
	if strings.HasSuffix(a.name, "/array") {
		start = `"positions":[{`
		if strings.Count(raw, start) != 1 || !strings.Contains(raw, `"quantity":10`) || !strings.Contains(raw, `"instrument_id":`) {
			t.Fatal("missing first position")
		}
	}
	in.Payload = []byte(strings.Replace(raw, start, start+a.member+",", 1))
	in.PayloadHash = event.HashPayload(in.Payload)
	ambOK(t, in.Validate())
	if strings.HasSuffix(a.name, "/escaped") {
		if bytes.Count(clean.Payload, []byte(`"side":"buy"`)) != 1 || bytes.Contains(in.Payload, []byte(`\\u017f`)) || !bytes.Contains(in.Payload, []byte(`"\u017fide":"sell"`)) {
			t.Fatal("wrong escaped buy")
		}
		for _, b := range in.Payload {
			if b >= 128 {
				t.Fatal("escaped payload has high byte")
			}
		}
		var before, after event.TargetWeightFillPayload
		ambOK(t, json.Unmarshal(clean.Payload, &before))
		ambOK(t, json.Unmarshal(bytes.Clone(in.Payload), &after))
		ambOK(t, after.ValidateSchema(in.SchemaVersion))
		ambOK(t, after.Validate())
		if !reflect.DeepEqual(before, after) || after.Side != event.OrderSideBuy {
			t.Fatal("ordinary decode changed buy")
		}
	}
	got, err := event.WalkKeys(in.Payload, event.LivePayloadKeyDepth)
	ambOK(t, err)
	if got == nil || *got != a.finding {
		t.Fatalf("finding %+v, want %+v", got, a.finding)
	}
	what := "a key is stated more than once"
	if a.finding.NonASCII {
		what = "a key outside ASCII, which encoding/json can match to another key"
	} else if a.finding.Quoted {
		what = fmt.Sprintf("key %q is stated more than once", a.finding.Key)
	}
	return in, in.Type + " payload: " + what + ", at " + a.finding.Path
}

func ambNames(t *testing.T, clean, in event.Envelope, ids []string, stated string) {
	released := func(id string) bool { return slices.Contains(ids, id) }
	single, ok := event.VenueReportNames(clean, released)
	all, named := event.VenueReportNames(in, released)
	if !ok || !named || !released(stated) || !bytes.Contains(in.Payload, []byte(`"client_order_id":"`+stated+`"`)) {
		t.Fatal("lost stated release")
	}
	for _, id := range ids {
		if single(id) != (id == stated) || !all(id) {
			t.Fatalf("wrong possible naming for %s", id)
		}
	}
}

func ambVeto(t *testing.T, err error, want journal.RepeatedKeyError) {
	t.Helper()
	var got *journal.RepeatedKeyError
	if !errors.As(err, &got) || got == nil || *got != want {
		t.Fatalf("reader returned %v, want %+v", err, want)
	}
}

// Compare complete lines with independent record numbers, links and group
// boundaries before asking either reader to interpret them (ADRs 0017 and 0027).
func (r *ambRun) raw(t *testing.T, h journal.LogHeader, raw []byte, log bool, k event.KeyFinding) journal.RepeatedKeyError {
	start, end := r.want[0].Envelope.EventTime, r.want[0].Envelope.EventTime
	for _, e := range r.want {
		if e.Kind == journal.KindInput {
			if e.Envelope.EventTime.Before(start) {
				start = e.Envelope.EventTime
			}
			if e.Envelope.EventTime.After(end) {
				end = e.Envelope.EventTime
			}
		}
	}
	var header any = journal.NewHeader(h.ConfigurationHash, h.StrategyVersion, start, end)
	prefix := "envelope.payload."
	if log {
		header = h
		prefix = "record." + prefix
	}
	var fields map[string]any
	data, err := json.Marshal(header)
	ambOK(t, err)
	ambOK(t, json.Unmarshal(data, &fields))
	hash := sha256.Sum256(event.CanonicalBytes(fields))
	lines := bytes.Split(raw, []byte("\n"))
	line, offset := 0, 0
	check := func(v any) {
		var expected bytes.Buffer
		enc := json.NewEncoder(&expected)
		enc.SetEscapeHTML(false)
		ambOK(t, enc.Encode(v))
		if line >= len(lines) || !bytes.Equal(lines[line], bytes.TrimSuffix(expected.Bytes(), []byte("\n"))) {
			t.Fatalf("wrong raw line %d (log=%t)", line+1, log)
		}
		offset += len(lines[line]) + 1
		line++
	}
	check(header)
	var veto journal.RepeatedKeyError
	for i, e := range r.want {
		if e.Kind == journal.KindInput {
			veto = journal.RepeatedKeyError{Line: line + 1, Offset: int64(offset), Path: prefix + k.Path, Key: k.Key, Quoted: k.Quoted, NonASCII: k.NonASCII}
		}
		hash = sha256.Sum256(append(append(hash[:], e.Kind...), event.CanonicalEnvelopeBytes(e.Envelope)...))
		rec := journal.Record{Sequence: uint64(i + 1), Kind: e.Kind, Envelope: e.Envelope, RecordHash: fmt.Sprintf("sha256:%x", hash)}
		if log {
			check(struct {
				Record journal.Record `json:"record"`
			}{rec})
			if i+1 == len(r.want) || r.want[i+1].Kind == journal.KindInput {
				check(map[string]any{"commit": struct {
					Sequence uint64 `json:"sequence"`
					Hash     string `json:"record_hash"`
				}{rec.Sequence, rec.RecordHash}})
			}
		} else {
			check(rec)
		}
	}
	if line != len(lines)-1 || offset != len(raw) {
		t.Fatal("extra or torn bytes")
	}
	return veto
}

func (f *ambFixture) refuse(t *testing.T, a ambFault, mode string) {
	actual, expected := f.twin(t), f.twin(t)
	var r *ambRun
	var prior []byte
	if mode != "direct" {
		on := mode == "on"
		r = f.open(t, on)
		prior = f.intact(t, r, on)
		actual = r.probe.Handler
	}
	if !targetweight.SameState(actual, expected) {
		t.Fatal("different prefix")
	}
	in, cause := a.mutate(t, f.clean, f.cfg.AccountID)
	var ids []string
	if in.Type == event.FillEventType || in.Type == event.OrderLifecycleEventType {
		ids = f.ids
		ambNames(t, f.clean, in, ids, f.orders[0].ClientOrderID)
	}
	expected.ExpectUncounted(ids)
	reason := fmt.Sprintf("the engine refused %s %s, so its state needs investigation: %s", in.Type, in.ID, cause)
	mark := ambEmission(t, in, "input-refused:"+in.ID, event.InputRefusedEventType, event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason})
	var out []event.Envelope
	var err error
	var stamped []event.Envelope
	var wrapped error
	if r == nil {
		out, err = actual.Apply(t.Context(), ambClone(in))
	} else {
		p := r.probe
		calls, builds, syncs := p.calls, p.builds, r.file.syncs
		stamped, wrapped = r.engine.Apply(t.Context(), ambClone(in))
		if p.calls != calls+1 || p.builds != builds || r.file.syncs != syncs+1 || !reflect.DeepEqual(p.input, in) {
			t.Fatal("wrong target calls, input or flush")
		}
		out, err = p.out, p.err
	}
	var failed *event.ProcessingFailedError
	if !errors.As(err, &failed) || failed == nil || !failed.Refused || failed.InputID != in.ID || failed.InputType != in.Type || failed.Err == nil || failed.Err.Error() != cause || err.Error() != reason || !errors.Is(err, failed.Err) || !reflect.DeepEqual(out, []event.Envelope{mark}) {
		t.Fatalf("wrong stopping refusal: %v, want %s", err, reason)
	}
	if actual.Counted() || !targetweight.SameState(actual, expected) {
		t.Fatal("counted or changed handler beside permitted naming")
	}
	for _, id := range ids {
		named := actual.BoostNamed(id)
		if f.cfg.StrategyID == "momentum" {
			o, _ := actual.MomentumOrder(id)
			named = o.Venue && !o.Terminal && o.Filled == 0 && len(o.Fills) == 0
		}
		if !named || actual.GateFilled(id) != 0 {
			t.Fatalf("lost naming or credited %s", id)
		}
	}
	if r == nil {
		return
	}
	want := r.group(t, in, []event.Envelope{mark})
	var got *event.ProcessingFailedError
	if !errors.As(wrapped, &got) || got != failed || !errors.Is(wrapped, failed.Err) || !errors.Is(r.rec.err, failed) || !reflect.DeepEqual(r.rec.out, out) || !reflect.DeepEqual(stamped, want) {
		t.Fatalf("recorder or replay lost mark or failure: %v", wrapped)
	}
	r.lookup(t, in, want, reason)
	raw, j := r.recordings(t, f.header)
	if !bytes.HasPrefix(raw, prior) {
		t.Fatal("prior log changed")
	}
	entries := r.rec.Entries()
	marks := journal.Refusals(entries)
	m, ok := marks[len(entries)-2]
	text, err := event.RefusalMarkReason(in, entries[len(entries)-1].Envelope)
	ambOK(t, err)
	if !ok || len(marks) != 1 || m.Reason != reason || m.Damaged != nil || text != reason {
		t.Fatal("wrong held mark")
	}
	lv := r.raw(t, f.header, raw, true, a.finding)
	jv := r.raw(t, f.header, j, false, a.finding)
	recovered, err := journal.RecoverLog(bytes.NewReader(raw))
	ambVeto(t, err, lv)
	_, records, err := journal.Read(bytes.NewReader(j))
	ambVeto(t, err, jv)
	verified, err := journal.Verify(bytes.NewReader(j))
	ambVeto(t, err, jv)
	if len(recovered.Entries) != 0 || len(records) != 0 || verified.RecordCount != 0 {
		t.Fatal("reader returned partial evidence")
	}
}

func TestAmbiguousPayloadAtApply(t *testing.T) {
	ambCases(t, func(t *testing.T, strategy, kind string, a ambFault) {
		f := ambSetup(t, strategy, kind)
		for _, mode := range []string{"direct", "off", "on"} {
			t.Run(mode, func(t *testing.T) { f.refuse(t, a, mode) })
		}
	})
}

// The negative control for the whole-handler comparison above: a disposable
// Momentum twin differs from its replayed copy only in the run-wide fill
// redelivery index, every order and its own fills restored from the
// untouched book. A per-order comparison and SameBooksBesideNames miss that;
// SameState must not (ADR 0026 point 5, ADR 0030 §3).
func TestSameStateSeesOnlyTheMomentumFillIndex(t *testing.T) {
	f := ambSetup(t, "momentum", "fill")
	staged, untouched := f.twin(t), f.twin(t)
	if !targetweight.SameState(staged, untouched) {
		t.Fatal("different prefix")
	}
	var fill event.TargetWeightFillPayload
	ambOK(t, event.DecodeStrict(f.clean.Payload, &fill))
	ambOK(t, staged.StageFillIndex(fill))
	for _, id := range f.ids {
		a, okA := staged.MomentumOrder(id)
		b, okB := untouched.MomentumOrder(id)
		if !okA || !okB || !reflect.DeepEqual(*a, *b) {
			t.Fatalf("staging changed order %s itself", id)
		}
	}
	if !targetweight.SameBooksBesideNames(staged, untouched) {
		t.Fatal("staging changed more than the report book")
	}
	if targetweight.SameState(staged, untouched) {
		t.Fatal("SameState missed a fill entering the run-wide redelivery index")
	}
}
