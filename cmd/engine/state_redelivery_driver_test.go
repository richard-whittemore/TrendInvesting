package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

type redeliveryRun struct {
	*replyRun
	p        *redeliveryPlan
	want     []journal.Entry
	sent     map[string]uint64
	exchange func(*testing.T, event.Envelope, []byte, uint64) []byte
	frames   [][]byte
}

func (p *redeliveryPlan) runRedelivery(t *testing.T, socket, enabled bool) [][]byte {
	o := p.isolated(t)
	if p.clearance.ID != "" {
		o.logPath, o.cashLedger = instanceDirs(t, "joint")
		o.operatorDir = filepath.Join(t.TempDir(), "operator")
		if socket {
			startCheck(t, os.Mkdir(o.operatorDir, 0o750))
		} else {
			makeOperatorInbox(t, o.operatorDir)
		}
	}
	q := &replyProbe{plan: p.replyPlan, enabled: enabled}
	r := &redeliveryRun{replyRun: &replyRun{replyProbe: q, opts: o, parsed: &parsedLog{}}, p: p, want: p.predicted(t, enabled), sent: map[string]uint64{}}
	r.sink.recordOnly = true
	for _, req := range p.requests {
		r.sent[req.sent.ID] = req.sent.Sequence
	}
	if socket {
		r.socket(t)
	} else {
		r.directGuard(t)
	}
	r.checkRun(t, socket)
	return r.frames
}

func (p *redeliveryPlan) writerRun(t *testing.T) *redeliveryRun {
	q := &replyProbe{plan: p.replyPlan, enabled: true}
	return &redeliveryRun{replyRun: &replyRun{replyProbe: q, opts: p.isolated(t)}, p: p}
}

func (r *redeliveryRun) directGuard(t *testing.T) {
	r.withGuard(t, nil, func(t *testing.T) {
		for _, in := range r.p.inputs[:r.p.requests[0].sent.Sequence-1] {
			_, err := r.engine.Apply(t.Context(), in)
			startCheck(t, err)
		}
		r.drive(t)
		x := r.evidence(t)
		cp := conclusionPlan{comp: r.p.comp}
		cp.journal(t, x.rendered, r.want)
	})
}

// withGuard opens a fresh durable engine. The driver supplies the startup
// inputs or resumes a recovered log before making requests (ADR 0027 §§4–5).
func (r *redeliveryRun) withGuard(t *testing.T, recovery *journal.Recovery, drive func(*testing.T)) {
	p, o := r.p, r.opts
	c := p.compose(t)
	r.guard.identity = servingIdentity(c)
	defer r.guard.close()
	var err error
	if o.operatorDir != "" {
		r.inbox, err = openOperatorInbox(o, c, io.Discard)
		startCheck(t, err)
		r.guard.ledger, err = openFlexLedger(o, c, recovery, io.Discard)
		startCheck(t, err)
	}
	h := r.handler(c)
	if o.approvalPath != "" {
		startCheck(t, armApproval(h, &p.approval))
	}
	file, err := os.OpenFile(o.logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	startCheck(t, err)
	defer func() { _ = file.Close() }()
	r.sink.SyncWriter = durableLogSink(file)
	r.log, err = journal.CreateLog(&r.sink, logHeader(c))
	startCheck(t, err)
	r.rec = testRecorder(t, r.enabled, h, r.log)
	if r.inbox != nil {
		r.inbox.recorder = r.rec
		r.guard.ledger.recorder = r.rec
	}
	r.engine, err = replay.New(r.rec)
	startCheck(t, err)
	decide := newDecider(&r.guard, r.engine, r.rec, c.strategyVersion, c.configurationHash, r.inbox)
	r.exchange = func(t *testing.T, in event.Envelope, _ []byte, next uint64) []byte {
		reply, cause := decide(t.Context(), in)
		if n, ok := r.engine.Next(); !ok || n != next || r.guard.failure() != nil || r.guard.poisoned != nil || r.rec.Failed() {
			t.Fatalf("%s: next %d want %d, stop %v poison %v failure %t, error %v", in.ID, n, next, r.guard.failure(), r.guard.poisoned, r.rec.Failed(), cause)
		}
		response := transport.Response{Envelope: &reply}
		if cause != nil {
			if !reflect.DeepEqual(reply, event.Envelope{}) {
				t.Fatal("decisions beside an error")
			}
			e := &transport.ProtocolError{Code: "decider_failed", Message: cause.Error(), CausationID: in.ID}
			var moved *transport.SequencedError
			if errors.As(cause, &moved) {
				if moved.Sequence == 0 {
					t.Fatal("unexpected sequenced error")
				}
				e.Sequence = moved.Sequence
			}
			response = transport.Response{Error: e}
		}
		return append(startJSON(t, response), '\n')
	}
	drive(t)
}

// Only the atomic completed count is read from the sink while serving.
// Join before restoring any global even on a failed exchange (ADR 0027 §4).
func (r *redeliveryRun) socket(t *testing.T) {
	restore := r.installRun()
	signal := newReadySignal()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	bound := testWaitBound(t)
	var exit error
	defer func() {
		cancel()
		if !joinConclusion(done, bound, restore) {
			// Ending just this subtest would let the next mode wrap a
			// registry and sink the unjoined engine may still be using.
			panic(fmt.Sprintf("%s: engine did not exit within %s, globals still in use", t.Name(), bound))
		}
		if !t.Failed() {
			startCheck(t, exit)
		}
	}()
	go func() { defer close(done); exit = run(ctx, r.opts, signal) }()
	select {
	case <-signal.ready:
	case <-done:
		t.Fatalf("early exit: %v", exit)
	case <-time.After(bound):
		t.Fatal("engine not ready")
	}
	conn, err := net.DialTimeout("unix", r.opts.socketPath, bound)
	startCheck(t, err)
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	r.exchange = func(t *testing.T, in event.Envelope, raw []byte, next uint64) []byte {
		startCheck(t, conn.SetDeadline(time.Now().Add(bound)))
		n, err := conn.Write(raw)
		startCheck(t, err)
		if n != len(raw) {
			t.Fatal("short request")
		}
		_, err = reader.Peek(1)
		startCheck(t, err)
		if r.sink.completed.Load() != next {
			t.Fatalf("%s: expected %d flushes before first byte", in.ID, next)
		}
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		return line
	}
	r.drive(t)
	startCheck(t, conn.(*net.UnixConn).CloseWrite())
	if b, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %q, %v", b, err)
	}
}

func (r *redeliveryRun) queueSecond(t *testing.T) {
	p, o := r.p, r.opts
	if p.second.ID != "" {
		startCheck(t, os.WriteFile(filepath.Join(o.operatorDir, p.second.FileName()), p.second.Encode(), 0o600))
		appendFile(t, o.cashLedger, ledgerRecord("T2"))
	}
}

func (r *redeliveryRun) drive(t *testing.T) {
	p, o := r.p, r.opts
	send := func(t *testing.T, in event.Envelope, want []byte, next uint64) []byte {
		t.Helper()
		raw := append(startJSON(t, in), '\n')
		var decoded event.Envelope
		startCheck(t, event.DecodeStrict(raw, &decoded))
		startCheck(t, decoded.Validate())
		startCheck(t, servingIdentity(p.comp).check(decoded))
		switch {
		case p.dual && decoded.ID == p.target.sent.ID:
			validateDualClose(t, decoded)
		case decoded.Type == event.FillEventType:
			decodeReplyPayload(t, decoded, &event.TargetWeightFillPayload{})
		default:
			checkRecordedInput(t, decoded)
		}
		if !reflect.DeepEqual(in, decoded) {
			t.Fatalf("framing changed %s", in.ID)
		}
		got := r.exchange(t, decoded, raw, next)
		if r.sink.completed.Load() != next {
			t.Fatalf("%s: wrong completed Sync count", in.ID)
		}
		startCheck(t, frameMismatch(want, got))
		r.frames = append(r.frames, got)
		return got
	}
	var first []byte
	for _, req := range p.requests[:p.checkpoint] {
		p.queue(t, o, req)
		got := send(t, req.sent, req.frame, req.at+1)
		if p.original[req.at-1].reason != "" {
			checkRedeliveryError(t, got, req.sent.Sequence, req.at)
		}
		if req.at == p.target.at {
			first = got
		}
	}
	if len(first) == 0 {
		t.Fatal("missing first response for target")
	}
	fresh := p.requests[p.checkpoint]
	next := fresh.sent.Sequence
	r.queueSecond(t)
	// Between probes no other work runs. Each after-snapshot is also
	// the next probe's before-snapshot, including for the long paper month.
	before := r.evidence(t)
	checked := func(t *testing.T, in event.Envelope, want []byte, n uint64) []byte {
		got := send(t, in, want, n)
		after := r.evidence(t)
		before.unchanged(t, after, in)
		before = after
		return got
	}
	p.probe(t, checked, next, first, false)
	for _, req := range p.requests[p.checkpoint:] {
		send(t, req.sent, req.frame, req.at+1)
	}
	if p.second.ID != "" {
		for _, op := range []operator.Record{p.clearance, p.second} {
			seq := p.target.sent.Sequence
			if op.ID == p.second.ID {
				seq = next
			}
			if string(readFile(t, noteFor(o.operatorDir, op.FileName(), deliveredSuffix))) != fmt.Sprintf("delivered: it is journalled at sequence %d\n", seq) ||
				string(readFile(t, noteFor(o.operatorDir, op.FileName(), refusedSuffix))) != fmt.Sprintf("apply event %s at sequence %d: %s\n", op.ID, seq, p.original[seq-1].reason) {
				t.Fatal("missing clearance delivery or refusal")
			}
		}
		before = r.evidence(t)
		checked(t, p.target.sent, first, fresh.at+1)
	}
}

type redeliveryEvidence struct {
	replySnapshot
	rendered             []byte
	trace                []replyResult
	files                map[string]string
	operators, transfers deliveredInputs
	settled              map[string]bool
	hashes               map[string]settledBytes
}

func copyDelivered(d deliveredInputs) deliveredInputs {
	copied := maps.Clone(d)
	for id, v := range copied {
		v.input.Payload = bytes.Clone(v.input.Payload)
		copied[id] = v
	}
	return copied
}

// Snapshot after each complete response. Only the direct driver reads
// the recorder and delivery maps at quiescence (ADR 0027 §§2–4).
func (r *redeliveryRun) evidence(t *testing.T) redeliveryEvidence {
	var x redeliveryEvidence
	o := r.opts
	if o.operatorDir != "" {
		x.files = map[string]string{o.cashLedger: string(readFile(t, o.cashLedger))}
		for _, dir := range []string{o.operatorDir, operatorNotesDir(o.operatorDir)} {
			files, err := os.ReadDir(dir)
			startCheck(t, err)
			for _, f := range files {
				path := filepath.Join(dir, f.Name())
				x.files[path] = string(readFile(t, path))
			}
		}
	}
	if r.rec == nil {
		x.raw = readFile(t, o.logPath)
		x.completed = r.sink.completed.Load()
		return x
	}
	if r.inbox != nil {
		x.operators = copyDelivered(r.inbox.delivered)
		x.transfers = copyDelivered(r.guard.ledger.delivered)
		x.settled = maps.Clone(r.inbox.settled)
		x.hashes = maps.Clone(r.inbox.hashes)
	}
	x.replySnapshot = r.snapshot(t, journal.Committed{})
	if r.inbox != nil {
		pairs := 1
		if o.resumePath == "" && x.next > r.p.requests[r.p.checkpoint].sent.Sequence {
			pairs++
		}
		if len(x.operators) != pairs || len(x.transfers) != pairs {
			t.Fatalf("want %d delivered clearances and transfers", pairs)
		}
	}
	header, err := r.rec.Header(r.p.comp.configurationHash, r.p.comp.strategyVersion)
	startCheck(t, err)
	var b bytes.Buffer
	startCheck(t, r.rec.WriteJournal(&b, header))
	x.rendered = b.Bytes()
	for _, v := range r.results {
		v.input.Payload = bytes.Clone(v.input.Payload)
		v.out = cloneConclusion(v.out)
		x.trace = append(x.trace, v)
	}
	if x.next != uint64(len(x.groups)+1) || x.completed != x.next || x.applies != len(x.groups) {
		t.Fatal("cursor, commits, Apply and Sync disagree")
	}
	i := 0
	for j, g := range x.groups {
		v := r.p.original[j]
		var prior uint64
		if r.enabled && j > 0 {
			prior = uint64(j - 1)
		}
		if g.Sent != r.sent[v.input.ID] || g.Refusal != v.reason || g.AccountStatesBefore != prior || g.WritesAccountState != r.enabled || !reflect.DeepEqual(g.Input, v.input) {
			t.Fatalf("wrong lookup or sent note at %s", v.input.ID)
		}
		if v.input.Type == event.RebalanceClearedEventType || v.input.Source == event.FlexSource {
			delivered := x.operators
			if v.input.Source == event.FlexSource {
				delivered = x.transfers
			}
			if !reflect.DeepEqual(delivered[v.input.ID], loggedInput{input: v.input, log: filepath.Base(cmp.Or(o.resumePath, o.logPath))}) {
				t.Fatalf("wrong delivery for %s", v.input.ID)
			}
		}
		i++
		for _, d := range g.Decisions {
			if i >= len(r.want) || r.want[i].Kind != journal.KindDecision || !reflect.DeepEqual(d, r.want[i].Envelope) {
				t.Fatalf("unexpected decision %s", d.ID)
			}
			i++
		}
		if i < len(r.want) && r.want[i].Kind != journal.KindInput {
			t.Fatalf("incomplete lookup for %s", v.input.ID)
		}
	}
	if !reflect.DeepEqual(x.entries, r.want[:i]) {
		t.Fatal("held records differ from the frozen stream")
	}
	return x
}

func (x redeliveryEvidence) unchanged(t *testing.T, y redeliveryEvidence, in event.Envelope) {
	t.Helper()
	switch {
	case x.applies != y.applies || !reflect.DeepEqual(x.trace, y.trace):
		t.Fatalf("%s repeated Apply", in.ID)
	case !reflect.DeepEqual(x.builds, y.builds):
		t.Fatalf("%s repeated state build", in.ID)
	case !reflect.DeepEqual(x.operators, y.operators) || !reflect.DeepEqual(x.transfers, y.transfers) || !reflect.DeepEqual(x.files, y.files):
		t.Fatalf("%s changed pending delivery", in.ID)
	case !reflect.DeepEqual(x.calls, y.calls):
		t.Fatalf("%s changed Write/Sync calls", in.ID)
	case x.completed != y.completed:
		t.Fatalf("%s changed completed Sync count", in.ID)
	case x.next != y.next:
		t.Fatalf("%s consumed a sequence", in.ID)
	case !reflect.DeepEqual(x.groups, y.groups):
		t.Fatalf("%s changed a committed group or sent note", in.ID)
	case !reflect.DeepEqual(x, y):
		t.Fatalf("%s at %d changed recording or delivery evidence", in.ID, in.Sequence)
	}
}

// The fill-aware builder preserves accepted executions and refused
// reports separately, including on an approved Boost start (ADR 0030 §§2–3).
func (r *redeliveryRun) handler(c composition) replay.Handler {
	if r.p.fill == nil {
		return r.wrap(c)
	}
	r.Handler = c.handler.(*targetweight.Handler)
	var h replay.Handler = r.replyProbe
	if r.enabled {
		probe := fsProbe{c: r.p.fill}
		original := make(map[string]string)
		h = targetweight.WithAccountState(r.replyProbe, func(s targetweight.StateResult) (event.AccountStatePayload, error) {
			r.builds = append(r.builds, s.Input.ID)
			state, err := probe.build(s)
			if err != nil || len(state.Fills) == 0 {
				return state, err
			}
			// Each fixture has one account. Only accepted executions can
			// supply the original input for a repeat (ADR 0030 §2).
			fill := state.Fills[0]
			if id, ok := original[fill.FillID]; ok {
				state.Report.Outcome = "repeated"
				state.Report.OriginalInputID = &id
				state.Fills = []event.StateFill{}
			} else {
				original[fill.FillID] = fill.InputID
			}
			return state, nil
		})
	}
	if _, ok := h.(journal.AccountStateWriter); ok != r.enabled {
		r.defect = errors.New("wrong writer opt-in")
	}
	return h
}

func (r *redeliveryRun) installRun() func() {
	if r.p.fill == nil {
		return r.install(r.opts)
	}
	original, factory := liveStrategies, durableLogSink
	liveStrategies = slices.Clone(original)
	durableLogSink = func(file *os.File) journal.SyncWriter { r.sink.SyncWriter = factory(file); return &r.sink }
	for i, strategy := range original {
		if strategy.id == r.p.cfg.StrategyID {
			liveStrategies[i].compose = func(path string, raw []byte, build string, at time.Time) (composition, error) {
				c, err := strategy.compose(path, raw, build, at)
				if err == nil {
					c.handler = r.handler(c)
					c.recorder = testRecorderKind(r.enabled)
				}
				return c, err
			}
		}
	}
	return func() { liveStrategies, durableLogSink = original, factory }
}

// recovered reads the finished log. The direct driver's last snapshot
// already recovered these exact bytes, and recovery depends on the bytes
// alone, so that result stands for an unchanged log (ADR 0027 §§2 and 5).
func (r *redeliveryRun) recovered(t *testing.T, raw []byte, stopped bool) journal.Recovery {
	if m := r.parsed; !stopped && m != nil && m.raw != nil && bytes.Equal(m.raw, raw) {
		return m.recovery
	}
	return readStart(t, raw, stopped, false)
}

func (r *redeliveryRun) checkRun(t *testing.T, stopped bool) {
	p, s := r.p, &r.sink
	startCheck(t, r.defect)
	if !reflect.DeepEqual(r.results, p.original) {
		t.Fatal("Apply trace differs from control")
	}
	var builds []string
	if r.enabled {
		for _, in := range p.inputs[1:] {
			builds = append(builds, in.ID)
		}
	}
	if !slices.Equal(r.builds, builds) {
		t.Fatal("wrong state builder calls")
	}
	raw := readFile(t, r.opts.logPath)
	history := r.recovered(t, raw, stopped)
	switch {
	case p.dual:
		compareStartEntries(t, history.Entries, r.want)
		cut := slices.IndexFunc(history.Entries, func(e journal.Entry) bool { return e.Kind == journal.KindInput && e.Envelope.ID == p.target.sent.ID })
		p.checkEvidence(t, history.Entries[:cut], r.want[:cut], r.enabled)
		for _, e := range history.Entries[cut:] {
			if e.Envelope.Type == event.AccountStateEventType {
				state, err := event.DecodeAccountState(e.Envelope.Payload, e.Envelope.SchemaVersion)
				startCheck(t, err)
				if state.Report != nil || state.PreviousStateID == nil || *state.PreviousStateID != fmt.Sprintf("account-state:%d", state.InputSequence-1) {
					t.Fatal("bad state following calendar-compatible close")
				}
			}
		}
	case p.fill == nil:
		p.checkEvidence(t, history.Entries, r.want, r.enabled)
	default:
		compareStartEntries(t, history.Entries, r.want)
		p.fill.checkMark(t, history.Entries, p.fill.diagnostic)
		if r.enabled {
			marks := len(p.inputs) - len(p.fill.inputs)
			p.fill.checkStates(t, history.Entries[:len(history.Entries)-2*marks])
			last := history.Entries[len(history.Entries)-1].Envelope
			state, err := event.DecodeAccountState(last.Payload, last.SchemaVersion)
			startCheck(t, err)
			if state.Report != nil || len(state.Fills) != 0 {
				t.Fatal("fresh mark credited another execution")
			}
		}
	}
	count := len(p.inputs) + 1
	if stopped {
		count++
	}
	h := history.Header
	if h != logHeader(p.comp) || len(s.writes) != count || len(s.ends) != count || len(s.calls) != 2*count || s.completed.Load() != uint64(count) {
		t.Fatal("wrong run or flush counts")
	}
	start := 0
	for i, end := range s.ends {
		if s.calls[2*i] != "write" || s.calls[2*i+1] != "sync" || end > len(raw) || !bytes.Equal(s.writes[i], raw[start:end]) {
			t.Fatalf("wrong flushed range %d", i)
		}
		start = end
	}
	if start != len(raw) {
		t.Fatal("unflushed tail")
	}
	checkStartWrites(t, &startSink{writes: s.writes}, history)
	seed := sha256.Sum256(event.CanonicalBytes(map[string]any{"log_version": h.LogVersion, "chain_algorithm": h.ChainAlgorithm, "configuration_hash": h.ConfigurationHash, "strategy_version": h.StrategyVersion}))
	i := 0
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if bytes.HasPrefix(line, []byte(`{"record":`)) {
			var l startLine
			startCheck(t, event.DecodeStrict(line, &l))
			seed = checkConclusionHash(t, seed, r.want[i], l.Record.RecordHash)
			i++
		}
	}
	if i != len(r.want) || history.FinalRecordHash != fmt.Sprintf("sha256:%x", seed) {
		t.Fatal("wrong durable chain")
	}
	if stopped {
		cp := conclusionPlan{comp: p.comp}
		cp.journal(t, readFile(t, r.opts.outPath), r.want)
	}
}
