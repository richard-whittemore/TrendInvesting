package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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

// A failed builder cannot exempt an accepted approval from its required
// state, even if the builder reports a processing failure (ADR 0030 §§1, 3).
func TestAccountStateBuilderFailureStopsBeforeCommit(t *testing.T) {
	f := firstFixture(t, "momentum", "empty")
	at := mustAsOf(t, f.opts.asOf)
	plain := errors.New("cannot build standing")
	var nilFailure *event.ProcessingFailedError
	for _, tc := range []string{"plain", "wrapped", "joined", "wrapped nil"} {
		t.Run(tc, func(t *testing.T) {
			comp, err := compose(f.opts.configPath, f.opts.build, at)
			startCheck(t, err)
			in, err := approvalEnvelope(f.approval, comp, at)
			startCheck(t, err)
			failure := &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: plain}
			cause := plain
			switch tc {
			case "wrapped":
				cause = fmt.Errorf("building: %w", failure)
			case "joined":
				cause = errors.Join(plain, nil, failure)
			case "wrapped nil":
				cause = errors.Join(plain, fmt.Errorf("building: %w", nilFailure))
			}
			w := targetweight.WithAccountState(comp.handler.(*targetweight.Handler), func(r targetweight.StateResult) (event.AccountStatePayload, error) {
				if r.Err != nil || r.ApprovalDisposition != "accepted" || len(r.Decisions) != 1 || r.Decisions[0].Type != event.RunApprovalAcceptedEventType {
					t.Fatal("builder did not receive a successful Momentum approval")
				}
				return event.AccountStatePayload{}, cause
			})
			w.AwaitApproval()
			var dest memoryLog
			log, err := journal.CreateLog(&dest, logHeader(comp))
			startCheck(t, err)
			rec := journal.NewAccountStateRecorder(w, log, durableRecordLimit)
			_, err = rec.Apply(t.Context(), comp.configEnvelope)
			startCheck(t, err)
			before := bytes.Clone(dest.Bytes())
			out, err := rec.Apply(t.Context(), in)
			if _, committed := rec.Committed(in.ID); committed || !rec.Failed() || len(out) != 0 || !bytes.Equal(before, dest.Bytes()) {
				t.Errorf("committed=%t failed=%t released=%d log changed=%t", committed, rec.Failed(), len(out), !bytes.Equal(before, dest.Bytes()))
			}
			var failed *event.ProcessingFailedError
			if err == nil || errors.As(err, &failed) || !strings.Contains(err.Error(), cause.Error()) ||
				!strings.Contains(err.Error(), "missing final "+event.AccountStateEventType) {
				t.Errorf("want construction error and missing state, got %v", err)
			}
		})
	}
}

// The refused start commits its state. A later input has no usable start
// and stops the durable recorder before release or commit (ADR 0030 §§1–3).
func TestDurableRecorderStopsAfterUnacceptedStart(t *testing.T) {
	f := firstFixture(t, "boost", "empty")
	for _, kind := range []string{event.OperatorRunApprovedEventType, event.CompletedBarEventType, event.BrokerSnapshotEventType} {
		t.Run(kind, func(t *testing.T) {
			c := fsOpen(t, f)
			p, w := f.instrument(t, c.comp, true, true)
			startCheck(t, armApproval(w, &f.approval))
			var dest memoryLog
			log, err := journal.CreateLog(&dest, logHeader(c.comp))
			startCheck(t, err)
			rec := journal.NewAccountStateRecorder(w.(journal.AccountStateWriter), log, durableRecordLimit)
			_, err = rec.Apply(t.Context(), c.comp.configEnvelope)
			startCheck(t, err)
			start := c.last()
			out, err := rec.Apply(t.Context(), start)
			if _, ok := rec.Committed(start.ID); !ok || rec.Failed() || p.cause == nil || !errors.Is(err, p.cause) ||
				len(out) != 1 || out[0].Type != event.AccountStateEventType {
				t.Fatalf("want a committed refused approval and its state, got %d decisions, %v", len(out), err)
			}
			state, err := event.DecodeAccountState(out[0].Payload, out[0].SchemaVersion)
			startCheck(t, err)
			if state.Start == nil || state.Start.ApprovalDisposition != "required-approval-not-accepted" {
				t.Fatalf("unexpected start: %+v", state.Start)
			}
			before := bytes.Clone(dest.Bytes())
			p.reject = false
			var later event.Envelope
			switch kind {
			case event.OperatorRunApprovedEventType:
				later = start
				later.ID, later.Sequence = "later-approval", start.Sequence+1
			case event.CompletedBarEventType:
				c.bar(t)
				later = c.last()
			case event.BrokerSnapshotEventType:
				later = c.broker(t, "later-snapshot", f.cfg.AccountID, start.EventTime.Add(time.Minute))
			}
			startCheck(t, later.Validate())
			out, err = rec.Apply(t.Context(), later)
			requireText(t, err, later.ID, "no usable starting state", "missing final "+event.AccountStateEventType)
			if kind == event.BrokerSnapshotEventType {
				requireText(t, err, "missing final "+event.InputRefusedEventType)
			}
			if _, committed := rec.Committed(later.ID); committed || !rec.Failed() || len(out) != 0 || !bytes.Equal(before, dest.Bytes()) {
				t.Errorf("committed=%t failed=%t released=%d log changed=%t", committed, rec.Failed(), len(out), !bytes.Equal(before, dest.Bytes()))
			}
		})
	}
}

// On a run that did not require approval, the first state records what the
// handler did with the approval: one it accepted is never a dry start, and
// one it refused is never a usable dry start (ADR 0030 §2).
func TestFirstStateUnarmedApprovalOutcome(t *testing.T) {
	for _, tc := range []struct {
		strategy string
		reject   bool
	}{{"boost", false}, {"momentum", false}, {"boost", true}, {"momentum", true}} {
		name := tc.strategy
		if tc.reject {
			name = "rejected/" + name
		}
		t.Run(name, func(t *testing.T) {
			f := firstFixture(t, tc.strategy, "empty")
			f.realBoost = tc.strategy == "boost"
			at := mustAsOf(t, f.opts.asOf)
			comp, err := compose(f.opts.configPath, f.opts.build, at)
			startCheck(t, err)
			in, err := approvalEnvelope(f.approval, comp, at)
			startCheck(t, err)
			p, w := f.instrument(t, comp, true, tc.reject)
			_, err = w.Apply(t.Context(), comp.configEnvelope)
			startCheck(t, err)
			out, err := w.Apply(t.Context(), in)
			// Every case must take the unarmed branch, so a refusal here is
			// not the armed run's unaccepted start (ADR 0027, amended
			// 2026-10-17).
			if p.armed || p.armedAtOpening {
				t.Fatal("the handler was armed; this test covers a run that did not require approval")
			}
			if tc.reject {
				// A refused approval is never a usable dry start, armed or
				// not (ADR 0030 §2).
				if err == nil {
					t.Fatal("refused approval returned no error")
				}
			} else {
				startCheck(t, err)
			}
			d := out[len(out)-1]
			if d.Type != event.AccountStateEventType {
				t.Fatalf("last decision %s, want an account state", d.Type)
			}
			s, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			startCheck(t, err)
			f.checkFacts(t, s, in.ID, tc.reject)
		})
	}
}

// TestFirstState checks the startup group against a separate run without
// the writer (ADR 0030 §1). Keep these registry and sink overrides serial.
func TestFirstState(t *testing.T) {
	t.Run("dry/boost", testDryBoostState)
	for _, tc := range []struct{ name, strategy, variant string }{
		{"rejected/boost", "boost", "empty"},
		{"rejected/momentum", "momentum", "empty"},
		{"rejected/boost-latched", "boost", "latched"},
		{"rejected/boost-attempted", "boost", "attempted"},
		{"rejected/boost-retired", "boost", "retired"},
		{"rejected/momentum-carried", "momentum", "carried-later-input"},
		{"boost/latched", "boost", "latched"},
		{"boost/attempted", "boost", "attempted"},
		{"boost/retired", "boost", "retired"},
		{"momentum/empty", "momentum", "empty"},
		{"momentum/carried", "momentum", "carried"},
		{"momentum/carried-later-input", "momentum", "carried-later-input"},
		{"config/boost", "boost", "config"},
		{"config/momentum", "momentum", "config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := firstFixture(t, tc.strategy, tc.variant)
			reject := strings.HasPrefix(tc.name, "rejected/")
			intact := f.drive(t, false, false)
			control := intact
			if reject {
				// Inherited bases and sales still use the synthetic encoding control.
				f.realBoost = tc.strategy == "boost" && tc.variant == "empty"
				approved := f.drive(t, true, false)
				f.realBoost = tc.strategy == "boost"
				compareStartEntries(t, approved.entries[:len(intact.entries)], intact.entries)
				control = f.drive(t, false, true)
				compareStartEntries(t, control.entries, intact.entries[:2])
			}
			got := f.drive(t, true, reject)
			compareStartEntries(t, got.entries[:len(control.entries)], control.entries)
			if got.refusal != control.refusal {
				t.Fatalf("Apply outcome %q, want %q", got.refusal, control.refusal)
			}
			if tc.variant != "config" {
				f.reproduce(t, got, reject)
			}
		})
	}
}

type startEvidence struct {
	entries []journal.Entry
	crash   []byte
	refusal string
}

func (f startFixture) drive(t *testing.T, enabled, reject bool) startEvidence {
	t.Helper()
	o := f.isolated(t)
	var runTrace startTrace
	restore := f.install(t, enabled, reject, &runTrace)
	if _, err := os.Stat(filepath.Dir(o.socketPath)); !os.IsNotExist(err) {
		t.Fatalf("socket parent already present: %v", err)
	}
	var err error
	if reject {
		ctx, cancel := context.WithTimeout(t.Context(), testWaitBound(t))
		err = run(ctx, o, &runTrace)
		cancel()
	} else {
		successfulStart(t, o, &runTrace)
	}
	restore()
	p := runTrace.probe
	sink := &runTrace.sink
	armed := o.approvalPath != ""
	if p == nil || p.armed != armed || p.armedAtOpening != armed {
		t.Fatalf("wrong arming for %s", o.configPath)
	}
	var refusal string
	if reject {
		checkStartRefusal(t, err, p)
		refusal = p.cause.Error()
		if strings.Contains(runTrace.output.String(), "recorded the owner") || strings.Contains(runTrace.output.String(), "listening on ") {
			t.Fatalf("failed start reported success: %s", runTrace.output.String())
		}
		for _, path := range []string{filepath.Dir(o.socketPath), o.outPath} {
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("refused run left %s: %v", path, statErr)
			}
		}
	} else {
		startCheck(t, p.cause)
	}
	calls := []string{"write", "sync", "write", "sync"}
	if armed {
		calls = append(calls, "write", "sync")
	}
	if !reject {
		if armed {
			calls = append(calls, "approval")
			want := fmt.Sprintf("recorded the owner's approval of a fresh run after %s at sequence 2; the adapter's first input carries sequence 3\n", f.approval.PreviousLog)
			if f.approval.FirstRun() {
				want = "recorded the owner's approval of the account's first run at sequence 2; the adapter's first input carries sequence 3\n"
			}
			if !strings.Contains(runTrace.output.String(), want) {
				t.Fatalf("missing startup report %q: %s", want, runTrace.output.String())
			}
		}
		calls = append(calls, "ready")
		if armed {
			calls = append(calls, "write", "sync")
		}
	}
	if !slices.Equal(sink.calls, calls) {
		t.Fatalf("write, flush and startup order: %v, want %v", sink.calls, calls)
	}
	raw := readFile(t, o.logPath)
	if !bytes.Equal(raw, sink.flushed[len(sink.flushed)-1]) {
		t.Fatal("on-disk log differs from flushed bytes")
	}
	groups := 1
	if armed {
		groups++
	}
	crash := sink.flushed[groups]
	rec := readStart(t, raw, armed && !reject, !armed)
	beforeStop := readStart(t, crash, false, !armed)
	compareStartEntries(t, rec.Entries, beforeStop.Entries)
	if !reject {
		checkStartJournal(t, readFile(t, o.outPath), rec)
	}
	checkStartWrites(t, sink, rec)
	f.checkStart(t, rec, p, enabled, reject)
	return startEvidence{rec.Entries, crash, refusal}
}

// A silent adapter gets no startup decision, even on a successful approval (ADR 0027 §4).
func successfulStart(t *testing.T, o options, trace *startTrace) {
	stop := startEngineInvocation(t, func(ctx context.Context, out io.Writer) error {
		return run(ctx, o, io.MultiWriter(trace, out))
	})
	if _, err := os.Stat(filepath.Dir(o.socketPath)); err != nil {
		t.Fatalf("missing listener directory: %v", err)
	}
	if o.approvalPath == "" {
		startCheck(t, stop())
		return
	}
	conn, err := net.DialTimeout("unix", o.socketPath, testWaitBound(t))
	startCheck(t, err)
	defer func() { _ = conn.Close() }()
	startCheck(t, conn.SetDeadline(time.Now().Add(testWaitBound(t))))
	startCheck(t, conn.(*net.UnixConn).CloseWrite())
	raw, err := io.ReadAll(conn)
	startCheck(t, err)
	if len(raw) != 0 {
		t.Fatalf("idle socket received %d bytes", len(raw))
	}
	startCheck(t, stop())
}

func checkStartRefusal(t *testing.T, err error, p *startProbe) {
	t.Helper()
	if len(p.applied) != 2 || p.cause == nil || len(p.prefix) != 0 {
		t.Fatalf("want only configuration and refused approval, got %d inputs, %d emissions, %v", len(p.applied), len(p.prefix), p.cause)
	}
	id := p.applied[1].ID
	want := "targetweight: approval " + id + " belongs to another configuration"
	var failed *event.ProcessingFailedError
	var recording *journal.DurabilityError
	if p.cause.Error() != want || err == nil || !errors.Is(err, p.cause) || errors.As(err, &failed) || errors.As(err, &recording) ||
		err.Error() != "engine: apply the approval input: apply event "+id+" at sequence 2: "+want {
		t.Fatalf("want the original plain approval refusal %q at sequence 2, got %v", want, err)
	}
}

func readStart(t *testing.T, raw []byte, stopped, cutShort bool) journal.Recovery {
	t.Helper()
	r, err := journal.RecoverLog(bytes.NewReader(raw))
	startCheck(t, err)
	if r.Torn != nil || r.Stopped != stopped || restart.CutShort(r) != cutShort {
		t.Fatalf("torn=%v stopped=%t cut short=%t", r.Torn, r.Stopped, restart.CutShort(r))
	}
	return r
}

func checkStartWrites(t *testing.T, s *startSink, r journal.Recovery) {
	t.Helper()
	if !bytes.Equal(s.writes[0], append(startJSON(t, r.Header), '\n')) {
		t.Fatal("first write must contain the header alone")
	}
	n := 0
	for i, group := range s.writes[1:] {
		if r.Stopped && i == len(s.writes)-2 {
			want := fmt.Sprintf(`{"stopped":{"sequence":%d,"record_hash":%q}}`, n, r.FinalRecordHash)
			if string(group) != want {
				t.Fatalf("stop marker = %s, want %s", group, want)
			}
			break
		}
		lines := bytes.Split(bytes.TrimSuffix(group, []byte("\n")), []byte("\n"))
		if !bytes.HasSuffix(group, []byte("\n")) || len(lines) < 2 {
			t.Fatalf("incomplete group write %d", i+1)
		}
		var last string
		for j, raw := range lines {
			var line startLine
			startCheck(t, event.DecodeStrict(raw, &line))
			if j == len(lines)-1 {
				if line.Record != nil || line.Commit == nil || line.Commit.Sequence != uint64(n) || line.Commit.RecordHash != last {
					t.Fatalf("write %d does not commit record %d with its hash", i+1, n)
				}
				break
			}
			if line.Record == nil || line.Commit != nil || n >= len(r.Entries) || (line.Record.Kind == journal.KindInput) != (j == 0) {
				t.Fatalf("unexpected record in group %d at %d", i+1, j)
			}
			compareStartRecord(t, line.Record, n, r.Entries[n])
			n++
			last = line.Record.RecordHash
		}
		if n == len(r.Entries) && last != r.FinalRecordHash {
			t.Fatal("final commit hash differs from recovery")
		}
	}
	if n != len(r.Entries) {
		t.Fatalf("%d written records but recovered %d", n, len(r.Entries))
	}
}

func checkStartJournal(t *testing.T, raw []byte, r journal.Recovery) {
	t.Helper()
	h, records, err := journal.Read(bytes.NewReader(raw))
	startCheck(t, err)
	_, err = journal.VerifyRecords(h, records)
	startCheck(t, err)
	want, err := r.JournalHeader()
	startCheck(t, err)
	if h != want || len(records) != len(r.Entries) {
		t.Fatalf("journal identity, span or count differs from log: %+v, %d", h, len(records))
	}
	chain := journal.NewChain(h)
	for i, e := range r.Entries {
		compareStartRecord(t, &records[i], i, e)
		if records[i].RecordHash != chain.Next(e.Kind, e.Envelope) {
			t.Fatalf("journal hash mismatch at record %d", i+1)
		}
	}
}

func compareStartRecord(t *testing.T, rec *journal.Record, i int, want journal.Entry) {
	t.Helper()
	if rec.Sequence != uint64(i+1) || rec.Kind != want.Kind {
		t.Fatalf("record %d is %s at sequence %d", i+1, rec.Kind, rec.Sequence)
	}
	compareStartEnvelope(t, rec.Envelope, want.Envelope)
}

func compareStartEntries(t *testing.T, got, want []journal.Entry) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d", len(got), len(want))
	}
	for i, e := range got {
		if e.Kind != want[i].Kind {
			t.Fatalf("record %d kind = %s, want %s", i+1, e.Kind, want[i].Kind)
		}
		compareStartEnvelope(t, e.Envelope, want[i].Envelope)
	}
}

func compareStartEnvelope(t *testing.T, got, want event.Envelope) {
	t.Helper()
	startCheck(t, got.Validate())
	if !bytes.Equal(event.CanonicalEnvelopeBytes(got), event.CanonicalEnvelopeBytes(want)) || !bytes.Equal(got.Payload, want.Payload) {
		t.Fatalf("envelope %s differs from %s", got.ID, want.ID)
	}
}

func (f startFixture) checkStart(t *testing.T, r journal.Recovery, p *startProbe, enabled, reject bool) {
	t.Helper()
	at := mustAsOf(t, f.opts.asOf)
	comp, err := compose(f.opts.configPath, f.opts.build, at)
	startCheck(t, err)
	entries := r.Entries
	if r.Header != logHeader(comp) || len(entries) == 0 || entries[0].Kind != journal.KindInput || len(p.applied) == 0 {
		t.Fatal("missing opening identity")
	}
	opening := entries[0].Envelope
	if opening.Type != event.TargetWeightConfigurationEventType || opening.Sequence != 1 {
		t.Fatal("configuration must be input 1")
	}
	compareStartEnvelope(t, opening, comp.configEnvelope)
	compareStartEnvelope(t, p.applied[0], opening)
	if f.opts.approvalPath == "" {
		if len(p.builds) != 0 || len(p.applied) != 1 || len(entries) != 1 {
			t.Fatalf("configuration alone: %d builds, %d inputs, %d records, want 0, 1, 1", len(p.builds), len(p.applied), len(entries))
		}
		return
	}
	if len(entries) < 2 || entries[1].Kind != journal.KindInput || len(p.applied) != 2 {
		t.Fatal("want configuration then approval only")
	}
	in := entries[1].Envelope
	want, err := approvalEnvelope(f.approval, comp, at)
	startCheck(t, err)
	compareStartEnvelope(t, in, want)
	compareStartEnvelope(t, p.applied[1], in)
	a, err := event.DecodeRecordedOperatorRunApproved(in.Payload, in.SchemaVersion)
	startCheck(t, err)
	if in.Type != event.OperatorRunApprovedEventType || in.Sequence != 2 || in.ID == opening.ID || !reflect.DeepEqual(a, f.approval) {
		t.Fatal("recorded approval differs from preflight")
	}
	n := 2
	if !reject && f.cfg.StrategyID == "momentum" {
		n++
		if len(entries) < 3 || entries[2].Kind != journal.KindDecision {
			t.Fatal("missing Momentum acceptance")
		}
		d := entries[2].Envelope
		if d.Type != event.RunApprovalAcceptedEventType || d.ID != "run-approval-accepted:"+in.ID ||
			d.SchemaVersion != 1 || d.Sequence != 1 ||
			d.CausationID != in.ID {
			t.Fatalf("wrong acceptance: %s at %d", d.ID, d.Sequence)
		}
		accepted, err := event.DecodeRunApprovalAccepted(d.Payload, d.SchemaVersion)
		startCheck(t, err)
		if accepted.AccountID != a.AccountID || accepted.ApprovalID != in.ID ||
			accepted.ApprovalSequence != 2 || !reflect.DeepEqual(accepted.RebalanceInProgress, a.Momentum.RebalanceInProgress) {
			t.Fatal("acceptance changed the approved rebalance or input identity")
		}
	}
	if len(p.prefix) != n-2 {
		t.Fatalf("real Apply emitted %d decisions, want %d", len(p.prefix), n-2)
	}
	for i, d := range p.prefix {
		compareStartEnvelope(t, entries[i+2].Envelope, replay.Stamp(in, d, uint64(i+1)))
	}
	if !enabled {
		if len(entries) != n || len(p.builds) != 0 {
			t.Fatal("unexpected state or decision with writer off")
		}
		return
	}
	if len(entries) != n+1 || entries[n].Kind != journal.KindDecision || entries[n].Envelope.Type != event.AccountStateEventType {
		t.Fatalf("missing final account-state:2 after %d records (refused=%t), got %d records", n, reject, len(entries))
	}
	if len(p.builds) != 1 {
		t.Fatalf("state builds = %d, want one", len(p.builds))
	}
	b := p.builds[0]
	compareStartEnvelope(t, b.Opening, opening)
	compareStartEnvelope(t, b.Input, in)
	if !errors.Is(b.Err, p.cause) || !errors.Is(p.cause, b.Err) || !reflect.DeepEqual(b.Decisions, p.prefix) {
		t.Fatal("builder did not see the original Apply result")
	}
	d := entries[n].Envelope
	correlation := in.CorrelationID
	if correlation == "" {
		correlation = in.ID
	}
	if d.ID != "account-state:2" || d.Sequence != uint64(n-1) ||
		d.SchemaVersion != 1 || d.Source != "target-weight" ||
		d.ConfigurationHash != comp.configurationHash || d.StrategyVersion != comp.strategyVersion ||
		d.PayloadHash != event.HashPayload(d.Payload) ||
		!d.EventTime.Equal(in.EventTime) || !d.RecordedAt.Equal(in.RecordedAt) ||
		d.CausationID != in.ID || d.CorrelationID != correlation {
		t.Fatalf("wrong state stamp for %s", in.ID)
	}
	state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
	startCheck(t, err)
	if state.AccountID != f.cfg.AccountID || state.StrategyID != f.cfg.StrategyID ||
		state.InputID != in.ID || state.InputType != in.Type || state.InputSequence != 2 ||
		state.PreviousStateID != nil || state.Start == nil || state.Start.ConfigurationInputID != opening.ID ||
		state.Report != nil || len(state.Standing) != 1 || len(state.Book) != 3 ||
		state.Book[0].Basis != "cumulative" || state.Book[1].Basis != "daily" || state.Book[2].Basis != "gate" {
		t.Fatal("wrong first state identity or opening bases")
	}
	if b.ApprovalDisposition != state.Start.ApprovalDisposition {
		t.Fatal("builder saw a different start disposition")
	}
	f.checkFacts(t, state, in.ID, reject)
}

// A refused approval leaves its starting book in the input alone (ADR 0030 §2).
func emptyStartBooks(books []event.StateBook) bool {
	if len(books) != 3 {
		return false
	}
	for i, basis := range []string{"cumulative", "daily", "gate"} {
		want := event.StateBook{Basis: basis, Positions: []event.StatePosition{},
			InterveningCashlessSnapshotIDs: []string{},
			FillsThroughBasis:              []event.StateFillReference{}, WindowFills: []event.StateFillReference{}}
		if !reflect.DeepEqual(books[i], want) {
			return false
		}
	}
	return true
}

func TestFirstStateDetectsRefusedStartingCash(t *testing.T) {
	for _, strategy := range []string{"boost", "momentum"} {
		t.Run(strategy, func(t *testing.T) {
			f := firstFixture(t, strategy, "empty")
			f.realBoost = strategy == "boost"
			got := f.drive(t, true, true)
			d := got.entries[2].Envelope
			s, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			startCheck(t, err)
			// Simulate a builder copying the owner's cash into the daily comparison.
			s.Book[1].TotalCashRead = true
			s.Book[1].TotalCash = &f.approval.StartingBook.TotalCash
			if emptyStartBooks(s.Book) {
				t.Fatal("daily basis adopted the refused starting cash undetected")
			}
		})
	}
}

func (f startFixture) checkFacts(t *testing.T, s event.AccountStatePayload, id string, reject bool) {
	t.Helper()
	standing := s.Standing[0]
	disposition := "accepted"
	accepted := &id
	if reject {
		disposition = "required-approval-not-accepted"
		accepted = nil
		if !emptyStartBooks(s.Book) {
			t.Errorf("adopted a book from a refused approval: %+v", s.Book)
		}
	}
	if f.realBoost {
		checkBoostOpeningFacts(t, f, s, accepted)
	}
	if s.Start.ApprovalDisposition != disposition {
		t.Errorf("approval disposition = %s, want %s", s.Start.ApprovalDisposition, disposition)
	}
	if !reflect.DeepEqual(s.Start.AcceptedApprovalID, accepted) {
		t.Errorf("wrong start approval ID for %s", disposition)
	}
	if !reflect.DeepEqual(standing.AcceptedApprovalID, accepted) {
		t.Errorf("wrong standing approval ID for %s", disposition)
	}
	if standing.AccountID != f.cfg.AccountID ||
		len(standing.ScopeInstrumentIDs)+len(standing.ScopeCashComponents) != 0 ||
		len(standing.ScopeOrderIDs)+len(standing.ScopeOrderInstruments) != 0 ||
		standing.OrdersUnknown || standing.StateRecordID != nil ||
		len(s.Orders)+len(s.WorkingSells)+len(s.Fills)+len(s.Releases) != 0 {
		t.Error("unexpected scope, order, fill or release at startup")
	}
	a := f.approval
	if inc := a.IncidentInForce; !reject && inc != nil {
		if standing.State != "halted" || standing.IncidentID == nil || *standing.IncidentID != inc.IncidentID || len(s.Sales) != 1 {
			t.Fatalf("missing approved incident %s and sale", inc.IncidentID)
		}
		sale := s.Sales[0]
		if sale.TagKind != "incident" || sale.TagID != inc.IncidentID || sale.InstrumentID != "SPY" ||
			sale.Trigger != "exit" || sale.Attempted != *inc.SaleAttempted ||
			sale.RetiredCount != uint64(inc.SaleRetiredAttempts) || sale.AttemptNumber != 1 ||
			sale.ClientOrderID != nil ||
			!slices.Equal(sale.Evidence, []event.StateSaleEvidence{{Kind: "approval", RecordID: id}}) {
			t.Errorf("wrong sale evidence: %+v", sale)
		}
	} else if standing.State != "normal" || standing.IncidentID != nil || len(s.Sales) != 0 {
		t.Error("adopted an unapproved incident or sale")
	}
	if f.cfg.StrategyID == "boost" {
		if s.Strategy.Boost == nil || s.Strategy.Momentum != nil || s.CashAccount != nil || s.Releases != nil ||
			s.Strategy.Boost.Latched != (!reject && *a.Boost.Latched) {
			t.Error("wrong Boost branch or latch for approval outcome")
		}
		return
	}
	if s.Strategy.Momentum == nil || s.Strategy.Boost != nil || s.Releases == nil ||
		len(s.CashAccount) != 1 || s.CashAccount[0].AccountID != a.AccountID ||
		s.CashAccount[0].CashRule != f.cfg.Execution.CashRule {
		t.Fatal("wrong Momentum branch, local releases or cash account")
	}
	b := a.Momentum.RebalanceInProgress
	got := s.Strategy.Momentum.Rebalance
	if reject || b == nil {
		if got != nil {
			t.Error("adopted an unapproved rebalance")
		}
		return
	}
	if got == nil || !got.Carried || got.FollowApproval == nil ||
		got.DecisionID != b.DecisionID || !got.DecisionTime.Equal(b.DecisionTime) ||
		got.Phase != b.Phase || !slices.Equal(got.WorkingOrderIDs, b.ClientOrderIDs) {
		t.Fatal("state did not carry the approved working buys")
	}
	origin := got.FollowApproval
	if origin.ApprovalLink.PreviousLog != a.PreviousLog || origin.ApprovalLink.PreviousLogFinalHash != a.PreviousLogFinalHash {
		t.Error("wrong approval link to prior final commit")
	}
	if origin.EarlierGroup != f.group {
		t.Errorf("earlier group = %+v, want rebalance commit %+v", origin.EarlierGroup, f.group)
	}
}

// Resume only the approved starts. A refused start gets a separate fresh
// recording to inspect its held evidence without claiming a restart veto
// (ADR 0027, amended 2026-10-17).
func (f startFixture) reproduce(t *testing.T, src startEvidence, reject bool) {
	source := bytes.Clone(src.crash)
	r := readStart(t, source, false, false)
	comp, err := compose(f.opts.configPath, f.opts.build, mustAsOf(t, f.opts.asOf))
	startCheck(t, err)
	p, outer := f.instrument(t, comp, true, reject)
	startCheck(t, armApproval(outer, &f.approval))
	var dest memoryLog
	sink := &startSink{SyncWriter: &dest}
	log, err := journal.CreateLog(sink, logHeader(comp))
	startCheck(t, err)
	rec := journal.NewAccountStateRecorder(outer.(journal.AccountStateWriter), log, durableRecordLimit)
	engine, err := replay.New(rec)
	startCheck(t, err)
	if reject {
		out, err := engine.Apply(t.Context(), comp.configEnvelope)
		startCheck(t, err)
		if len(out) != 0 {
			t.Fatal("opening emitted a decision")
		}
		out, err = engine.Apply(t.Context(), r.Entries[1].Envelope)
		if p.cause == nil || !errors.Is(err, p.cause) || p.cause.Error() != src.refusal ||
			err.Error() != "apply event "+r.Entries[1].Envelope.ID+" at sequence 2: "+src.refusal || len(out) != 1 {
			t.Fatalf("fresh recorder lost approval refusal or state: %v", err)
		}
		compareStartEnvelope(t, out[0], r.Entries[2].Envelope)
	} else {
		startCheck(t, resumeRun(t.Context(), engine, rec, r))
	}
	if rec.Failed() || !p.armed || !p.armedAtOpening || !slices.Equal(sink.calls, []string{"write", "sync", "write", "sync", "write", "sync"}) {
		t.Fatal("recording failed, unarmed replay or incorrect flushes")
	}
	if !bytes.Equal(source, src.crash) || !bytes.Equal(dest.Bytes(), src.crash) {
		t.Fatal("source changed or destination differs from committed bytes")
	}
	compareStartEntries(t, r.Entries, src.entries)
	compareStartEntries(t, rec.Entries(), src.entries)
	got := readStart(t, dest.Bytes(), false, false)
	checkStartWrites(t, sink, got)
	f.checkStart(t, got, p, true, reject)
	for _, entry := range src.entries[:2] {
		c, ok := rec.Committed(entry.Envelope.ID)
		if !ok || c.Sent != 0 || (entry.Envelope.Sequence == 2 && c.Refusal != src.refusal) {
			t.Fatalf("wrong commit or delivery for %s: %q", entry.Envelope.ID, c.Refusal)
		}
		compareStartEnvelope(t, c.Input, entry.Envelope)
		want := src.entries[2:]
		if entry.Envelope.Sequence == 1 {
			want = nil
		}
		if len(c.Decisions) != len(want) {
			t.Fatalf("unexpected committed decision count for %s", entry.Envelope.ID)
		}
		for i, d := range c.Decisions {
			compareStartEnvelope(t, d, want[i].Envelope)
		}
	}
	h, err := rec.Header(comp.configurationHash, comp.strategyVersion)
	startCheck(t, err)
	var buf bytes.Buffer
	startCheck(t, rec.WriteJournal(&buf, h))
	checkStartJournal(t, buf.Bytes(), got)
}
