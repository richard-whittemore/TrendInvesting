package main

import (
	"bufio"
	"bytes"
	"context"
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
	"github.com/richard-whittemore/TrendInvesting/transport"
)

type crashRun struct {
	*redeliveryRun
	plan crashPlan
}

func (p crashPlan) newRun(t *testing.T, enabled bool) *crashRun {
	o := p.isolated(t)
	if p.clearance.ID != "" {
		o.logPath, o.cashLedger = instanceDirs(t, "joint")
		o.operatorDir = filepath.Join(filepath.Dir(o.logPath), "operator")
		makeOperatorInbox(t, o.operatorDir)
	}
	q := &replyProbe{plan: p.replyPlan, enabled: enabled}
	run := &replyRun{replyProbe: q, opts: o, parsed: &parsedLog{}}
	return &crashRun{redeliveryRun: &redeliveryRun{replyRun: run, p: p.redeliveryPlan}, plan: p}
}

// crashSink observes the target's real flush while the decider still holds
// the guard. The final Write alone can already contain the entire commit
// (ADR 0027 §3, ADR 0030 §4).
type crashSink struct {
	*replySink
	target   uint64
	trace    []string
	snapshot func()
}

func (s *crashSink) Write(b []byte) (int, error) {
	n, err := s.replySink.Write(b)
	if s.completed.Load() == s.target {
		s.trace = append(s.trace, "write")
	}
	return n, err
}

func (s *crashSink) Sync() error {
	if err := s.replySink.Sync(); err != nil {
		return err
	}
	if s.completed.Load() == s.target+1 {
		s.trace = append(s.trace, "sync_done")
		s.snapshot()
	}
	return nil
}

// Use relative keys so that the isolated copy can be checked against
// the source and later against the restored files (ADR 0027 §4).
func crashFiles(t *testing.T, o options) map[string]string {
	if o.operatorDir == "" {
		return nil
	}
	files := map[string]string{"ledger": string(readFile(t, o.cashLedger))}
	for _, dir := range []string{o.operatorDir, operatorNotesDir(o.operatorDir)} {
		names, err := os.ReadDir(dir)
		startCheck(t, err)
		for _, f := range names {
			files[filepath.Join(filepath.Base(dir), f.Name())] = string(readFile(t, filepath.Join(dir, f.Name())))
		}
	}
	return files
}

type crashCopy struct {
	raw, first []byte
	files      map[string]string
}

func (p crashPlan) capture(t *testing.T, destinations []options, enabled bool) crashCopy {
	source := p.newRun(t, enabled)
	s := &crashSink{replySink: &source.sink, target: p.target.at}
	var copyAtSync crashCopy
	s.snapshot = func() {
		copyAtSync.raw = bytes.Join(s.writes, nil)
		copyAtSync.files = crashFiles(t, source.opts)
		for _, dest := range destinations {
			startCheck(t, os.WriteFile(dest.resumePath, copyAtSync.raw, 0o600))
			if dest.operatorDir != "" {
				startCheck(t, os.Mkdir(operatorNotesDir(dest.operatorDir), 0o700))
				for name, data := range copyAtSync.files {
					path := filepath.Join(filepath.Dir(dest.operatorDir), name)
					if name == "ledger" {
						path = dest.cashLedger
					}
					startCheck(t, os.WriteFile(path, []byte(data), 0o600))
				}
			}
		}
		s.trace = append(s.trace, "copy")
	}
	source.direct(t, s, func() {
		for _, req := range p.requests[:p.cut] {
			p.queue(t, source.opts, req)
			got := source.sendCrash(t, req.sent, req.frame, req.at+1)
			if req.at == s.target {
				s.trace = append(s.trace, "return")
				copyAtSync.first = bytes.Clone(got)
			}
		}
	})
	if s.recordOnly || !slices.Equal(s.trace, []string{"write", "sync_done", "copy", "return"}) {
		t.Fatalf("wrong crash order %v", s.trace)
	}
	startCheck(t, source.defect)
	if p.clearance.ID != "" {
		source.checkNotes(t, p.clearance)
	}
	if !reflect.DeepEqual(source.results, p.original[:s.target]) || !bytes.Equal(copyAtSync.raw, readFile(t, source.opts.logPath)) ||
		!maps.Equal(copyAtSync.files, crashFiles(t, source.opts)) {
		t.Fatal("source changed after snapshot or copy incomplete")
	}
	for _, dest := range destinations {
		if !maps.Equal(copyAtSync.files, crashFiles(t, dest)) || !bytes.Equal(copyAtSync.raw, readFile(t, dest.resumePath)) {
			t.Fatal("incomplete crash copy")
		}
	}
	return copyAtSync
}

func (r *crashRun) exerciseCrash(t *testing.T, socket bool, original crashCopy) [][]byte {
	p := r.plan
	// The long paper fixtures count resumed Sync calls to bound the
	// matrix runtime. Only the source defines the crash point and it
	// always flushes the real file (ADR 0027 §3).
	r.sink.recordOnly = p.target.at > 100
	r.want = p.predicted(t, r.enabled)
	r.sent = map[string]uint64{}
	for _, q := range p.requests[p.cut:] {
		r.sent[q.sent.ID] = q.sent.Sequence
	}

	// Pending work is written before the engine opens its inbox and
	// ledger. It must stay undelivered until a request (ADR 0030 §4).
	files := original.files
	if p.pending {
		r.writePending(t)
		files = crashFiles(t, r.opts)
		if len(files) != len(original.files)+1 || files["ledger"] != original.files["ledger"]+ledgerRecord("T2") {
			t.Fatal("pending clearance and T2 not written")
		}
	}
	var final []byte
	drive := func() {
		t.Run("resume", func(t *testing.T) {
			raw := readFile(t, r.opts.logPath)
			if !bytes.Equal(original.raw, raw) {
				t.Fatal("destination differs from the crash copy")
			}
			if r.sink.completed.Load() != p.target.at+1 || !maps.Equal(files, crashFiles(t, r.opts)) {
				t.Fatal("unexpected writes or deliveries on resume")
			}
		})
		t.Run("no_push", func(t *testing.T) {
			before := r.crashEvidence(t)
			if socket {
				conn := r.connect(t)
				defer func() { _ = conn.Close() }()
				crashEOF(t, conn, bufio.NewReader(conn))
			}
			before.unchanged(t, r.crashEvidence(t), p.target.sent)
		})
		if t.Failed() {
			return
		}
		if socket {
			r.socketRequests(t, original.first)
		} else {
			r.driveCrash(t, original.first)
		}
		x := r.crashEvidence(t)
		final = x.raw
		if !bytes.HasPrefix(final, original.raw) {
			t.Fatal("recovered prefix changed")
		}
		if !socket {
			cp := conclusionPlan{comp: p.comp}
			cp.journal(t, x.rendered, r.want)
		}
	}
	if socket {
		r.serveCrash(t, drive)
	} else {
		r.direct(t, &r.sink, drive)
	}
	if t.Failed() {
		return nil
	}
	if !bytes.Equal(readFile(t, r.opts.resumePath), original.raw) {
		t.Fatal("resume changed the source copy")
	}
	beforeStop := len(p.inputs) + 1
	if len(r.sink.writes) < beforeStop || !bytes.Equal(final, bytes.Join(r.sink.writes[:beforeStop], nil)) {
		t.Fatal("destination changed before stop")
	}
	r.checkRun(t, socket)
	r.checkExecutions(t, r.recovered(t, final, false).Entries)
	return r.frames
}

// Follow run's admission order for both recordings. Only the recovered
// approval can arm the resumed handler (ADR 0027 §6, ADR 0030 §4).
func (r *crashRun) direct(t *testing.T, sink journal.SyncWriter, drive func()) {
	o, p := r.opts, r.p
	c := p.compose(t)
	c.handler = r.handler(c)
	startCheck(t, checkModeBinding(o.mode, c))
	startCheck(t, checkSendingGate(o.mode))
	approval, err := freshRunApproval(o, c)
	startCheck(t, err)
	if o.resumePath != "" && approval != nil {
		t.Fatal("fresh approval on resume")
	}
	startCheck(t, armApproval(c.handler, approval))
	if o.operatorDir != "" {
		r.inbox, err = openOperatorInbox(o, c, io.Discard)
		startCheck(t, err)
	}
	var recovery journal.Recovery
	if o.resumePath != "" {
		recovery, err = recoverLogFile(o.resumePath)
		startCheck(t, err)
		startCheck(t, checkResumable(recovery, logHeader(c), c.configEnvelope))
		startCheck(t, checkRecoveredInputs(o.resumePath, recovery.Entries))
		recorded, err := checkRecordedApproval(o, c, recovery)
		startCheck(t, err)
		startCheck(t, armApproval(c.handler, recorded))
	}
	if o.cashLedger != "" {
		r.guard.ledger, err = openFlexLedger(o, c, &recovery, io.Discard)
		startCheck(t, err)
	}
	momentum := c.strategyID == event.TargetWeightStrategyMomentum
	if o.resumePath != "" {
		startCheck(t, refuseSetAsideContinuation(o.logPath, o.resumePath, recovery, momentum))
	}
	if !momentum {
		startCheck(t, admitBoostStart(o.logPath))
	}
	file, err := createLogFile(o.logPath)
	startCheck(t, err)
	defer func() { _ = file.Close() }()
	r.sink.SyncWriter = durableLogSink(file)
	r.log, err = journal.CreateLog(sink, logHeader(c))
	startCheck(t, err)
	if _, ok := c.handler.(journal.AccountStateWriter); ok != r.enabled {
		t.Fatal("wrong writer before recorder creation")
	}
	r.rec = journal.NewDurableRecorder(c.handler, r.log, durableRecordLimit)
	if r.inbox != nil {
		r.inbox.recorder = r.rec
	}
	if r.guard.ledger != nil {
		r.guard.ledger.recorder = r.rec
	}
	r.engine, err = replay.New(r.rec)
	startCheck(t, err)
	if o.resumePath != "" {
		startCheck(t, resumeRun(t.Context(), r.engine, r.rec, recovery))
	} else {
		for _, in := range p.inputs[:p.requests[0].sent.Sequence-1] {
			_, err = r.engine.Apply(t.Context(), in)
			startCheck(t, err)
		}
	}
	r.guard.identity = servingIdentity(c)
	defer r.guard.close()
	decide := newDecider(&r.guard, r.engine, r.rec, c.strategyVersion, c.configurationHash, r.inbox)
	r.exchange = func(t *testing.T, in event.Envelope, _ []byte, next uint64) []byte {
		reply, cause := decide(t.Context(), in)
		if n, ok := r.engine.Next(); !ok || n != next || r.guard.failure() != nil || r.guard.poisoned != nil || r.rec.Failed() {
			t.Fatalf("%s: next %d want %d, stop %v poison %v failure %t, error %v", in.ID, n, next, r.guard.failure(), r.guard.poisoned, r.rec.Failed(), cause)
		}
		response := transport.Response{Envelope: &reply}
		if cause != nil {
			if !reflect.DeepEqual(reply, event.Envelope{}) {
				t.Fatal("decisions beside error")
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
	drive()
}

// Only the completed counter is read concurrently. Join before inspecting
// the traces or restoring the registry and sink (ADR 0027 §§3–4).
func (r *crashRun) serveCrash(t *testing.T, drive func()) {
	restore := r.installRun()
	signal := newReadySignal()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	bound := testWaitBound(t)
	var exit error
	defer func() {
		cancel()
		if !joinConclusion(done, bound, restore) {
			panic(fmt.Sprintf("%s: engine still using globals after %s", t.Name(), bound))
		}
		if !t.Failed() {
			startCheck(t, exit)
		}
	}()
	go func() { defer close(done); exit = run(ctx, r.opts, signal) }()
	select {
	case <-signal.ready:
	case <-done:
		t.Fatalf("exit before readiness: %v", exit)
	case <-time.After(bound):
		t.Fatal("engine not ready")
	}
	drive()
}

func (r *crashRun) connect(t *testing.T) *net.UnixConn {
	bound := testWaitBound(t)
	conn, err := net.DialTimeout("unix", r.opts.socketPath, bound)
	startCheck(t, err)
	startCheck(t, conn.SetDeadline(time.Now().Add(bound)))
	return conn.(*net.UnixConn)
}

func crashEOF(t *testing.T, conn *net.UnixConn, reader *bufio.Reader) {
	startCheck(t, conn.CloseWrite())
	if b, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected silent EOF, got %q, %v", b, err)
	}
}

func (r *crashRun) socketRequests(t *testing.T, first []byte) {
	conn := r.connect(t)
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	bound := testWaitBound(t)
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
			t.Fatalf("%s: expected %d Syncs before first byte", in.ID, next)
		}
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		return line
	}
	r.driveCrash(t, first)
	crashEOF(t, conn, reader)
}

func (r *crashRun) sendCrash(t *testing.T, in event.Envelope, want []byte, next uint64) []byte {
	t.Helper()
	raw := append(startJSON(t, in), '\n')
	var decoded event.Envelope
	startCheck(t, event.DecodeStrict(raw, &decoded))
	startCheck(t, decoded.Validate())
	startCheck(t, servingIdentity(r.p.comp).check(decoded))
	switch {
	case r.p.dual && decoded.ID == r.p.target.sent.ID:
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
		t.Fatalf("%s: expected %d Syncs", in.ID, next)
	}
	startCheck(t, frameMismatch(want, got))
	r.frames = append(r.frames, got)
	return got
}

// Each after-snapshot also stands before the next probe. No other
// request or pending file may intervene (ADR 0027 §4).
func (r *crashRun) probes(t *testing.T, next uint64) redeliverySend {
	before := r.crashEvidence(t)
	if before.completed != next {
		t.Fatalf("probe at %d, want %d", before.completed, next)
	}
	return func(t *testing.T, in event.Envelope, want []byte, n uint64) []byte {
		got := r.sendCrash(t, in, want, n)
		after := r.crashEvidence(t)
		before.unchanged(t, after, in)
		before = after
		return got
	}
}

// Recovered operator and Flex deliveries name the crash copy. The
// operator pending scan skips noted files and Flex skips an identical
// transfer. Only a fresh delivery names the new log (ADR 0027 §4).
func (r *crashRun) crashEvidence(t *testing.T) redeliveryEvidence {
	var x redeliveryEvidence
	o := r.opts
	x.files = crashFiles(t, o)
	if r.rec == nil {
		x.raw = readFile(t, o.logPath)
		x.completed = r.sink.completed.Load()
		return x
	}
	if r.rec.Failed() || r.guard.failure() != nil || r.guard.poisoned != nil {
		t.Fatal("resumed run stopped")
	}
	x.replySnapshot = r.snapshot(t, journal.Committed{})
	if r.inbox != nil {
		x.operators = copyDelivered(r.inbox.delivered)
		x.transfers = copyDelivered(r.guard.ledger.delivered)
		x.settled = maps.Clone(r.inbox.settled)
		x.hashes = maps.Clone(r.inbox.hashes)
		pairs := 1
		if x.next > r.plan.f {
			pairs++
		}
		if len(x.operators) != pairs || len(x.transfers) != pairs {
			t.Fatalf("want %d delivered pairs", pairs)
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
	if x.next != uint64(len(x.groups)+1) || x.completed != x.next || len(x.calls) != 2*(len(x.groups)+1) {
		t.Fatal("cursor, commits and flushes disagree")
	}
	for i := 0; i < len(x.calls); i += 2 {
		if x.calls[i] != "write" || x.calls[i+1] != "sync" {
			t.Fatal("expected Write then Sync for header and each group")
		}
	}
	i := 0
	for j, g := range x.groups {
		v := r.p.original[j]
		prior := uint64(0)
		if r.enabled && j > 0 {
			prior = uint64(j - 1)
		}
		if g.Sent != r.sent[v.input.ID] || g.Refusal != v.reason || g.AccountStatesBefore != prior || g.WritesAccountState != r.enabled || !reflect.DeepEqual(g.Input, v.input) {
			t.Fatalf("wrong lookup for %s: sent %d want %d, prior states %d want %d", v.input.ID, g.Sent, r.sent[v.input.ID], g.AccountStatesBefore, prior)
		}
		if v.input.Type == event.RebalanceClearedEventType || v.input.Source == event.FlexSource {
			delivered := x.operators
			if v.input.Source == event.FlexSource {
				delivered = x.transfers
			}
			path := o.resumePath
			if v.input.Sequence > r.p.target.at {
				path = o.logPath
			}
			if !reflect.DeepEqual(delivered[v.input.ID], loggedInput{input: v.input, log: filepath.Base(path)}) {
				t.Fatalf("wrong delivery for %s: expected %s", v.input.ID, filepath.Base(path))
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
			t.Fatalf("incomplete group for %s", v.input.ID)
		}
	}
	if !reflect.DeepEqual(x.entries, r.want[:i]) {
		t.Fatal("held entries differ from frozen stream")
	}
	return x
}

func (r *crashRun) checkNotes(t *testing.T, clearances ...operator.Record) {
	dir := r.opts.operatorDir
	files, err := os.ReadDir(operatorNotesDir(dir))
	startCheck(t, err)
	if len(files) != 2*len(clearances) {
		t.Fatalf("expected two notes per clearance, got %d", len(files))
	}
	for _, op := range clearances {
		seq := r.p.target.sent.Sequence
		if op.ID == r.p.second.ID {
			seq = r.plan.f
		}
		if string(readFile(t, noteFor(dir, op.FileName(), deliveredSuffix))) != fmt.Sprintf("delivered: it is journalled at sequence %d\n", seq) ||
			string(readFile(t, noteFor(dir, op.FileName(), refusedSuffix))) != fmt.Sprintf("apply event %s at sequence %d: %s\n", op.ID, seq, r.p.original[seq-1].reason) {
			t.Fatalf("wrong delivery or refusal note for %s", op.ID)
		}
	}
}
