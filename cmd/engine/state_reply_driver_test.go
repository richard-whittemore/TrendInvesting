package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

type replyProbe struct {
	*targetweight.Handler
	plan           *replyPlan
	enabled, armed bool
	results        []replyResult
	causes         []error
	builds         []string
	defect         error
	sink           replySink
}

func (q *replyProbe) AwaitApproval() {
	q.armed = true
	q.Handler.AwaitApproval()
}

func (q *replyProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	if q.sink.completed.Load() != in.Sequence || q.armed != (q.plan.opts.approvalPath != "") {
		q.defect = fmt.Errorf("wrong arming or prior Sync count at %s", in.ID)
	}
	out, err := q.Handler.Apply(ctx, in)
	q.results = append(q.results, captureReply(in, out, err))
	q.causes = append(q.causes, err)
	return out, err
}

func (q *replyProbe) wrap(c composition) replay.Handler {
	q.Handler = c.handler.(*targetweight.Handler)
	var h replay.Handler = q
	if q.enabled {
		h = targetweight.WithAccountState(q, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
			q.builds = append(q.builds, r.Input.ID)
			if !reflect.DeepEqual(q.results[len(q.results)-1], captureReply(r.Input, r.Decisions, r.Err)) || !sameConclusionError(r.Err, q.causes[len(q.causes)-1]) {
				q.defect = fmt.Errorf("builder did not receive original result for %s", r.Input.ID)
			}
			return q.plan.stub(r.Input), nil
		})
	}
	if _, ok := h.(journal.AccountStateWriter); ok != q.enabled {
		q.defect = errors.New("wrong writer declaration before Apply")
	}
	return h
}

// The stub exercises only the structure of the per-strategy stream
// (ADR 0030 §2). It makes no claim about the underlying books.
func (p *replyPlan) stub(in event.Envelope) event.AccountStatePayload {
	s := p.initialState(in)
	if in.Sequence > 2 {
		s.PreviousStateID = new(fmt.Sprintf("account-state:%d", in.Sequence-1))
		s.Book = []event.StateBook{}
		s.Standing = []event.StateStanding{}
	}
	if p.cfg.StrategyID == "boost" {
		s.Strategy.Boost = &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
	} else {
		s.Strategy.Momentum = &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}
		s.Releases = []event.StateRelease{}
		s.CashAccount = []event.StateCashAccount{}
		if in.Sequence == 2 {
			s.CashAccount = append(s.CashAccount, event.StateCashAccount{AccountID: p.cfg.AccountID, CashRule: p.cfg.Execution.CashRule})
		}
	}
	if in.Type == event.OrderLifecycleEventType || in.Type == event.RebalanceClearedEventType {
		id := "tw-unknown"
		if in.Type == event.RebalanceClearedEventType {
			id = "order-1"
		}
		s.Report = &event.StateReport{Outcome: "refused", RefusalDecisionID: new("input-refused:" + in.ID), ClientOrderIDs: []string{id}, PossibleVenueOrderIDs: []string{}}
	}
	return s
}

// replySink records each write once, publishing the end of each flushed
// range only after its Sync returns: after the file Sync succeeds, or, with
// recordOnly set, after the simulated Sync is recorded (ADR 0027 §3).
// During serving only the completed count is read concurrently.
type replySink struct {
	journal.SyncWriter
	writes     [][]byte
	calls      []string
	ends       []int
	size       int
	completed  atomic.Uint64
	beforeSync func()
	// recordOnly keeps the Write and Sync calls in order and counted but
	// skips the kernel flush. The run reads its log back from the page cache
	// either way, so the recorded call order and counts are unchanged. One
	// limit: with an instant Sync, a timing check that a reply waits for its
	// flush (the redelivery socket run's first-byte check) becomes a count
	// check only. The reply driver's serve and hold runs keep the real fsync
	// and still hold that ordering (ADR 0027 §§3-4).
	recordOnly bool
}

func (s *replySink) Write(b []byte) (int, error) {
	n, err := s.SyncWriter.Write(b)
	s.calls = append(s.calls, "write")
	s.writes = append(s.writes, bytes.Clone(b[:n]))
	s.size += n
	return n, err
}

func (s *replySink) Sync() error {
	if s.beforeSync != nil {
		s.beforeSync()
	}
	if !s.recordOnly {
		if err := s.SyncWriter.Sync(); err != nil {
			return err
		}
	}
	s.calls = append(s.calls, "sync")
	s.ends = append(s.ends, s.size)
	s.completed.Add(1)
	return nil
}

// install confines the writer and file probes to one socket run (ADR 0030 §1).
// Restore the registry, sink and simulated inbox ownership only after joining.
func (q *replyProbe) install(o options) func() {
	owner := fileOwner
	if dir := o.operatorDir; dir != "" {
		fileOwner = func(path string, info os.FileInfo) (int, int, bool) {
			if filepath.Clean(path) == dir {
				return operatorUID, os.Getegid(), true
			}
			return owner(path, info)
		}
	}
	original, factory := liveStrategies, durableLogSink
	liveStrategies = slices.Clone(original)
	durableLogSink = func(file *os.File) journal.SyncWriter { q.sink.SyncWriter = factory(file); return &q.sink }
	for i, s := range original {
		if s.id == q.plan.cfg.StrategyID {
			liveStrategies[i].compose = func(path string, raw []byte, build string, at time.Time) (composition, error) {
				c, err := s.compose(path, raw, build, at)
				if err == nil {
					c.handler = q.wrap(c)
					c.recorder = testRecorderKind(q.enabled)
				}
				return c, err
			}
		}
	}
	return func() { liveStrategies, durableLogSink, fileOwner = original, factory, owner }
}

func (q *replyProbe) check(t *testing.T, o options, stopped bool) {
	startCheck(t, q.defect)
	p, s := q.plan, &q.sink
	if !reflect.DeepEqual(q.results, p.original) {
		t.Fatalf("Apply trace differs from control (%d inputs)", len(q.results))
	}
	var builds []string
	if q.enabled {
		for _, in := range p.inputs[1:] {
			builds = append(builds, in.ID)
		}
	}
	if !slices.Equal(q.builds, builds) {
		t.Fatal("wrong builder calls")
	}
	raw := readFile(t, o.logPath)
	r := readStart(t, raw, stopped, false)
	want := p.entries(t, q.enabled)
	p.checkEvidence(t, r.Entries, want, q.enabled)
	count := len(p.inputs) + 1
	if stopped {
		count++
	}
	if r.Header != logHeader(p.comp) || len(s.writes) != count || len(s.ends) != count || len(s.calls) != 2*count || s.completed.Load() != uint64(count) {
		t.Fatal("wrong header or write/Sync count")
	}
	start := 0
	for i, end := range s.ends {
		if s.calls[2*i] != "write" || s.calls[2*i+1] != "sync" || end > len(raw) || !bytes.Equal(raw[start:end], s.writes[i]) {
			t.Fatalf("wrong flushed range %d", i)
		}
		start = end
	}
	if start != len(raw) {
		t.Fatal("unflushed tail")
	}
	checkStartWrites(t, &startSink{writes: s.writes}, r)
	h := r.Header
	seed := sha256.Sum256(event.CanonicalBytes(map[string]any{"log_version": h.LogVersion, "chain_algorithm": h.ChainAlgorithm, "configuration_hash": h.ConfigurationHash, "strategy_version": h.StrategyVersion}))
	i := 0
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if bytes.HasPrefix(line, []byte(`{"record":`)) {
			var l startLine
			startCheck(t, event.DecodeStrict(line, &l))
			seed = checkConclusionHash(t, seed, want[i], l.Record.RecordHash)
			i++
		}
	}
	if i != len(want) || r.FinalRecordHash != fmt.Sprintf("sha256:%x", seed) {
		t.Fatal("wrong log hash")
	}
	if stopped {
		cp := conclusionPlan{comp: p.comp}
		cp.journal(t, readFile(t, o.outPath), want)
	}
}

func (p *replyPlan) exercise(t *testing.T) {
	t.Run("controls", p.controls)
	for _, path := range []string{"direct", "projection", "socket"} {
		t.Run(path, func(t *testing.T) {
			var frames [2][][]byte
			for i, enabled := range []bool{false, true} {
				q := &replyProbe{plan: p, enabled: enabled}
				o := p.isolated(t)
				if p.clearance.ID != "" {
					o.logPath, o.cashLedger = instanceDirs(t, "joint")
					o.operatorDir = filepath.Join(t.TempDir(), "operator")
					if path == "socket" {
						startCheck(t, os.Mkdir(o.operatorDir, 0o750))
					} else {
						makeOperatorInbox(t, o.operatorDir)
					}
				}
				if path == "socket" {
					frames[i] = q.serve(t, o)
				} else {
					frames[i] = q.direct(t, o, path == "projection")
				}
				q.check(t, o, path == "socket")
			}
			p.compare(t, frames[0], frames[1], path == "projection")
		})
	}
}

func (q *replyProbe) serve(t *testing.T, o options) [][]byte {
	restore := q.install(o)
	signal := newReadySignal()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	bound := testWaitBound(t)
	var exit error
	defer func() {
		cancel()
		if !joinConclusion(done, bound, restore) {
			t.Fatal("engine cleanup timed out, globals left installed")
		}
		if !t.Failed() {
			startCheck(t, exit)
		}
	}()
	go func() { defer close(done); exit = run(ctx, o, signal) }()
	select {
	case <-signal.ready:
	case <-done:
		t.Fatalf("exit before readiness: %v", exit)
	case <-time.After(bound):
		t.Fatal("engine never became ready")
	}
	conn, err := net.DialTimeout("unix", o.socketPath, bound)
	startCheck(t, err)
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	var frames [][]byte
	for _, req := range q.plan.requests {
		q.plan.queue(t, o, req)
		startCheck(t, conn.SetDeadline(time.Now().Add(bound)))
		n, err := conn.Write(req.raw)
		startCheck(t, err)
		if n != len(req.raw) {
			t.Fatal("short frame write")
		}
		_, err = reader.Peek(1)
		startCheck(t, err)
		if got := q.sink.completed.Load(); got != req.at+1 {
			t.Fatalf("%s: %d flushes at first byte, want %d", req.sent.ID, got, req.at+1)
		}
		frame, err := reader.ReadBytes('\n')
		startCheck(t, err)
		frames = append(frames, frame)
	}
	startCheck(t, conn.(*net.UnixConn).CloseWrite())
	if extra, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF after final reply, got byte %q, error %v", extra, err)
	}
	return frames
}

type replyRun struct {
	*replyProbe
	opts   options
	log    *journal.LogWriter
	rec    *journal.Recorder
	engine *replay.Engine
	guard  wireGuard
	inbox  *operatorInbox
	// parsed, when set, keeps the last durable log read by snapshot.
	parsed *parsedLog
}

// parsedLog is one durable log already recovered and matched against the
// recorder's entries. Recovery is a pure function of the log bytes, so
// identical bytes and identical entries need neither step again (ADR 0027
// §§2 and 5). Its fields are never changed after they are stored: a cached
// value stands only for the exact bytes and entries it was built from.
type parsedLog struct {
	raw      []byte
	entries  []journal.Entry
	recovery journal.Recovery
}

func (q *replyProbe) direct(t *testing.T, o options, projection bool) [][]byte {
	p := q.plan
	c := p.compose(t)
	r := &replyRun{replyProbe: q, opts: o, guard: wireGuard{identity: servingIdentity(c)}}
	defer r.guard.close()
	var err error
	if o.operatorDir != "" {
		r.inbox, err = openOperatorInbox(o, c, io.Discard)
		startCheck(t, err)
		r.guard.ledger, err = openFlexLedger(o, c, nil, io.Discard)
		startCheck(t, err)
	}
	file, err := os.OpenFile(o.logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	startCheck(t, err)
	defer func() { _ = file.Close() }()
	q.sink.SyncWriter = durableLogSink(file)
	r.log, err = journal.CreateLog(&q.sink, logHeader(c))
	startCheck(t, err)
	h := q.wrap(c)
	if o.approvalPath != "" {
		startCheck(t, armApproval(h, &p.approval))
	}
	r.rec = testRecorder(t, q.enabled, h, r.log)
	if r.inbox != nil {
		r.inbox.recorder = r.rec
		r.guard.ledger.recorder = r.rec
	}
	r.engine, err = replay.New(r.rec)
	startCheck(t, err)
	for _, in := range p.inputs[:p.requests[0].sent.Sequence-1] {
		_, err = r.engine.Apply(t.Context(), in)
		startCheck(t, err)
	}
	decide := newDecider(&r.guard, r.engine, r.rec, c.strategyVersion, c.configurationHash, r.inbox)
	var frames [][]byte
	for _, req := range p.requests {
		p.queue(t, o, req)
		var reply event.Envelope
		var cause error
		switch {
		case projection:
			reply, cause = r.project(t, req)
		case req.target && !req.repeat:
			reply, cause = r.hold(t, req, decide)
		default:
			reply, cause = decide(t.Context(), req.sent)
		}
		next, ok := r.engine.Next()
		if !ok || next != req.at+1 || q.sink.completed.Load() != next || len(q.results) != int(req.at) || r.rec.Failed() || r.guard.failure() != nil {
			t.Fatalf("wrong progress after %s: next=%d, error=%v", req.sent.ID, next, cause)
		}
		result := p.original[req.at-1]
		response := transport.Response{Envelope: &reply}
		if result.reason != "" {
			if cause == nil || !reflect.DeepEqual(reply, event.Envelope{}) {
				t.Fatalf("expected only refusal for %s", req.sent.ID)
			}
			e := &transport.ProtocolError{Code: "decider_failed", Message: cause.Error(), CausationID: req.sent.ID}
			if projection {
				if e.Message != result.reason {
					t.Fatalf("changed plain refusal: %v", cause)
				}
				// The decider adds progress after committedReply returns.
				frames = append(frames, []byte(e.Message))
				continue
			}
			if !req.repeat && !errors.Is(cause, q.causes[req.at-1]) {
				t.Fatalf("first refusal lost Apply cause: %v", cause)
			}
			var moved *transport.SequencedError
			if errors.As(cause, &moved) {
				e.Sequence = moved.Sequence
			}
			response = transport.Response{Error: e}
		} else {
			startCheck(t, cause)
		}
		frames = append(frames, append(startJSON(t, response), '\n'))
	}
	want := p.entries(t, q.enabled)
	compareStartEntries(t, r.rec.Entries(), want)
	header, err := r.rec.Header(c.configurationHash, c.strategyVersion)
	startCheck(t, err)
	var held bytes.Buffer
	startCheck(t, r.rec.WriteJournal(&held, header))
	cp := conclusionPlan{comp: c}
	cp.journal(t, held.Bytes(), want)
	return frames
}

func (r *replyRun) hold(t *testing.T, req replyRequest, decide transport.Decider) (reply event.Envelope, cause error) {
	// Real I/O can stall both Wait and the bubble clock. Like go test's
	// timeout, abort on the real clock without unwinding the test under a
	// running recorder. Only the joined bubble may give the sink back.
	name, bound := t.Name(), testWaitBound(t)
	watchdog := time.AfterFunc(bound, func() {
		panic(fmt.Sprintf("%s: timed out after %s waiting for Sync entry, release and decider return for %s", name, bound, req.sent.ID))
	})
	defer watchdog.Stop()
	defer func() { r.sink.beforeSync = nil }()
	synctest.Test(t, func(t *testing.T) {
		release, returned := make(chan struct{}), make(chan struct{})
		entered := false
		r.sink.beforeSync = func() {
			if r.sink.completed.Load() == req.at {
				entered = true
				<-release
			}
		}
		go func() { reply, cause = decide(t.Context(), req.sent); close(returned) }()
		synctest.Wait()
		if !entered || r.sink.completed.Load() != req.at {
			t.Error("did not block at the target Sync")
		}
		select {
		case <-returned:
			t.Error("returned before Sync")
		default:
		}
		close(release)
		<-returned
		if r.sink.completed.Load() != req.at+1 {
			t.Fatal("target Sync did not complete")
		}
	})
	return reply, cause
}

type replySnapshot struct {
	passed          journal.Committed
	groups          []journal.Committed
	entries         []journal.Entry
	calls, builds   []string
	ends            []int
	raw, writes     []byte
	hash            string
	recovery        journal.Recovery
	next, completed uint64
	applies         int
}

func (r *replyRun) snapshot(t *testing.T, c journal.Committed) replySnapshot {
	c.Input.Payload = bytes.Clone(c.Input.Payload)
	c.Decisions = cloneConclusion(c.Decisions)
	entries := r.rec.Entries()
	var groups []journal.Committed
	for _, e := range entries {
		if e.Kind == journal.KindInput {
			g, ok := r.rec.Committed(e.Envelope.ID)
			if !ok {
				t.Fatalf("missing commit %s", e.Envelope.ID)
			}
			groups = append(groups, g)
		}
	}
	raw := readFile(t, r.opts.logPath)
	recovery := r.recover(t, raw, entries)
	if r.log.FinalRecordHash() != recovery.FinalRecordHash {
		t.Fatal("wrong recorder hash")
	}
	next, ok := r.engine.Next()
	if !ok {
		t.Fatal("no input cursor")
	}
	return replySnapshot{passed: c, groups: groups, entries: entries, calls: slices.Clone(r.sink.calls), builds: slices.Clone(r.builds),
		ends: slices.Clone(r.sink.ends), raw: raw, writes: bytes.Join(r.sink.writes, nil), hash: r.log.FinalRecordHash(), recovery: recovery,
		next: next, completed: r.sink.completed.Load(), applies: len(r.results)}
}

// recover reads the durable log and checks it holds the recorder's entries
// (ADR 0027 §§2 and 5). With parsed set, an unchanged log and unchanged entries
// reuse the last recovery: the result of both steps is already known.
func (r *replyRun) recover(t *testing.T, raw []byte, entries []journal.Entry) journal.Recovery {
	if m := r.parsed; m != nil && m.raw != nil && bytes.Equal(m.raw, raw) && reflect.DeepEqual(m.entries, entries) {
		return m.recovery
	}
	recovery := readStart(t, raw, false, false)
	compareStartEntries(t, entries, recovery.Entries)
	if r.parsed != nil {
		*r.parsed = parsedLog{raw: raw, entries: entries, recovery: recovery}
	}
	return recovery
}

func (r *replyRun) project(t *testing.T, req replyRequest) (event.Envelope, error) {
	var prior replySnapshot
	if req.repeat {
		prior = r.snapshot(t, journal.Committed{})
	}
	r.guard.mu.Lock()
	defer r.guard.mu.Unlock()
	c, sent, ok, err := r.guard.committedLocked(t.Context(), r.engine, r.rec, req.sent, r.inbox)
	original := r.plan.original[req.at-1]
	if !ok || !sent || c.Sent != req.sent.Sequence || c.Refusal != original.reason || (err != nil) != (original.reason != "" && !req.repeat) {
		t.Fatalf("wrong answer for %s: %v", req.sent.ID, err)
	}
	compareStartEnvelope(t, c.Input, original.input)
	if req.repeat && !reflect.DeepEqual(prior, r.snapshot(t, journal.Committed{})) {
		t.Fatal("repeat changed evidence or progress")
	}
	var before replySnapshot
	if req.target {
		before = r.snapshot(t, c)
		if !reflect.DeepEqual(c, before.groups[req.at-1]) {
			t.Fatal("answer differs from committed lookup")
		}
	}
	reply, cause := committedReply(c, req.sent, sent, r.plan.comp.strategyVersion, r.plan.comp.configurationHash)
	if req.target && !reflect.DeepEqual(before, r.snapshot(t, c)) {
		t.Fatal("projection changed caller, recorder, disk or progress")
	}
	return reply, cause
}
