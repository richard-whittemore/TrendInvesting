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
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// A fresh ordinary recorder establishes release and good-reading
// preconditions without any injected outcome (ADR 0030 §1).
func (c *fsCase) control(t *testing.T, inputs []event.Envelope) (recovery journal.Recovery, raw []byte) {
	comp, err := compose(c.opts.configPath, c.opts.build, mustAsOf(t, c.opts.asOf))
	startCheck(t, err)
	approval, err := freshRunApproval(c.isolated(t), comp)
	startCheck(t, err)
	startCheck(t, armApproval(comp.handler, approval))
	var dest memoryLog
	log, err := journal.CreateLog(&dest, logHeader(comp))
	startCheck(t, err)
	rec := journal.NewDurableRecorder(comp.handler, log, durableRecordLimit)
	engine, err := replay.New(rec)
	startCheck(t, err)
	for _, in := range inputs {
		_, err = engine.Apply(t.Context(), in)
		startCheck(t, err)
	}
	startCheck(t, log.MarkStopped())
	return readStart(t, dest.Bytes(), true, false), dest.Bytes()
}

type fsResult struct {
	input event.Envelope
	out   []event.Envelope
	err   error
	cause error
}

// Embed the handler to forward arming and stamping. Capture the
// original Apply outcome before WithAccountState sees it (ADR 0030 §3).
type fsProbe struct {
	*targetweight.Handler
	c               *fsCase
	injected        []event.Envelope
	cause           error
	results         []fsResult
	builds          []targetweight.StateResult
	applies, called atomic.Int64
}

func fsCopy(es []event.Envelope) []event.Envelope {
	copyOf := slices.Clone(es)
	for i := range copyOf {
		copyOf[i].Payload = bytes.Clone(copyOf[i].Payload)
	}
	return copyOf
}

func (p *fsProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	p.applies.Add(1)
	var out []event.Envelope
	var err error
	if p.cause != nil && reflect.DeepEqual(in, p.c.target()) {
		out = fsCopy(p.injected)
		err = &event.ProcessingFailedError{InputID: in.ID, InputType: in.Type, Err: p.cause}
	} else {
		out, err = p.Handler.Apply(ctx, in)
	}
	var failed *event.ProcessingFailedError
	var cause error
	if errors.As(err, &failed) {
		cause = failed.Err
	}
	in.Payload = bytes.Clone(in.Payload)
	p.results = append(p.results, fsResult{input: in, out: fsCopy(out), err: err, cause: cause})
	return out, err
}

func (p *fsProbe) build(r targetweight.StateResult) (event.AccountStatePayload, error) {
	p.called.Add(1)
	p.builds = append(p.builds, r)
	s, err := p.c.state(r.Input, r.Err != nil)
	// The writer alone supplies both approval references and the start.
	s.Start = nil
	if len(s.Standing) > 0 {
		s.Standing[0].AcceptedApprovalID = nil
	}
	return s, err
}

// Keep the Write buffers and the extent of each successful flush
// separately. Publish completion only after the underlying file Sync
// returns (ADR 0027 §§2–5). Read the slices only after joining the run.
type fsSink struct {
	startSink
	synced  atomic.Int64
	written atomic.Int64
}

func (s *fsSink) Write(raw []byte) (int, error) {
	n, err := s.startSink.Write(raw)
	s.written.Add(1)
	return n, err
}

func (s *fsSink) Sync() error {
	if err := s.SyncWriter.Sync(); err != nil {
		return err
	}
	s.calls = append(s.calls, "sync")
	s.flushed = append(s.flushed, bytes.Clone(s.writes[len(s.writes)-1]))
	s.synced.Add(1)
	return nil
}

type fsRun struct {
	probe               fsProbe
	sink                fsSink
	raw, journal, frame []byte
	prior               []byte
	exit                error
	rec                 *journal.Recorder
}

func (c *fsCase) newRun(t *testing.T) *fsRun {
	r := &fsRun{}
	r.probe.c = c
	if c.counted != "" {
		r.probe.cause = errors.New(c.counted)
		r.probe.injected = append(fsCopy(c.prefix), c.mark(t, c.counted))
	}
	return r
}

func (r *fsRun) handler(comp composition, enabled bool) (replay.Handler, error) {
	if _, ok := comp.handler.(journal.AccountStateWriter); ok {
		return nil, errors.New("installed handler opted in")
	}
	p := &r.probe
	p.Handler = comp.handler.(*targetweight.Handler)
	var outer replay.Handler = p
	if enabled {
		outer = targetweight.WithAccountState(p, p.build)
	}
	if _, ok := outer.(journal.AccountStateWriter); ok != enabled {
		return nil, errors.New("wrong recorder opt-in before opening")
	}
	return outer, nil
}

func (r *fsRun) install(t *testing.T, enabled bool) func() {
	original, oldSink := liveStrategies, durableLogSink
	restore := func() { liveStrategies, durableLogSink = original, oldSink }
	t.Cleanup(restore)
	liveStrategies = slices.Clone(original)
	durableLogSink = func(f *os.File) journal.SyncWriter { r.sink.SyncWriter = oldSink(f); return &r.sink }
	for i, s := range original {
		if s.id != r.probe.c.cfg.StrategyID {
			continue
		}
		liveStrategies[i].compose = func(path string, raw []byte, build string, at time.Time) (composition, error) {
			comp, err := s.compose(path, raw, build, at)
			if err == nil {
				comp.handler, err = r.handler(comp, enabled)
				comp.newRecorder = testRecorderConstructor(enabled)
			}
			return comp, err
		}
	}
	return restore
}

type fsCounts struct{ applies, builds, writes, syncs int64 }

func (r *fsRun) counts() fsCounts {
	return fsCounts{r.probe.applies.Load(), r.probe.called.Load(), r.sink.written.Load(), r.sink.synced.Load()}
}

func fsFlushed(t *testing.T, where string, counts fsCounts, seq uint64) {
	t.Helper()
	if counts.syncs != int64(seq)+1 || counts.writes != counts.syncs {
		t.Fatalf("%s at input %d: %d Writes, %d completed Syncs, want header and every group flushed", where, seq, counts.writes, counts.syncs)
	}
}

// Freeze the completed history before sending the target. In particular,
// compare the paper releases with the separate successful setup, and
// require an empty local release set on a carried start (ADR 0030 §2).
func (r *fsRun) before(t *testing.T, path string, enabled bool) {
	c := r.probe.c
	seq := c.target().Sequence - 1
	counts := r.counts()
	fsFlushed(t, "before refusal", counts, seq)
	builds := int64(0)
	if enabled {
		builds = int64(seq) - 1
	}
	if counts.applies != int64(seq) || counts.builds != builds {
		t.Fatalf("before refusal at %d: %+v", seq, counts)
	}
	r.prior = readFile(t, path)
	history := readStart(t, r.prior, false, false)
	n := 0
	for _, e := range history.Entries {
		d := e.Envelope
		if d.Type != event.OrderReleasedEventType {
			continue
		}
		if e.Kind != journal.KindDecision || n >= len(c.releases) {
			t.Fatalf("unexpected local release %s", d.ID)
		}
		want := c.releases[n]
		want.Sequence = d.Sequence // States shift the sequence. The full stream is checked separately.
		compareStartEnvelope(t, d, want)
		n++
	}
	if n != len(c.releases) {
		t.Fatalf("committed %d releases, want %d", n, len(c.releases))
	}
	if c.counted != "" && n != 0 {
		sell := fsOrder(t, c.releases[0], c.cfg.AccountID)
		fsUnreported(t, history.Entries, sell.ClientOrderID)
	}
	if enabled && history.Entries[len(history.Entries)-1].Envelope.ID != fmt.Sprintf("account-state:%d", seq) {
		t.Fatal("last successful group has no final state")
	}
}

func (c *fsCase) next(t *testing.T) event.Envelope {
	return c.broker(t, "broker:later", c.cfg.AccountID, c.last().EventTime.Add(time.Minute))
}

// No reconnect or retry. Deadlines bound a broken run, never establish
// ordering. The first byte and the return from run each observe the
// completed flushes directly (ADR 0027 §4, ADR 0030 §3).
func (c *fsCase) socket(t *testing.T, enabled bool) *fsRun {
	o := c.isolated(t)
	r := c.newRun(t)
	restore := r.install(t, enabled)
	ended := make(chan error, 1)
	var atReturn fsCounts
	stop := startEngineInvocation(t, func(ctx context.Context, out io.Writer) error {
		err := run(ctx, o, out)
		atReturn = r.counts()
		ended <- err
		return err
	})
	conn, err := net.DialTimeout("unix", o.socketPath, testWaitBound(t))
	startCheck(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	bound, cancel := context.WithTimeout(t.Context(), testWaitBound(t))
	defer cancel()
	deadline, _ := bound.Deadline()
	startCheck(t, conn.SetDeadline(deadline))
	reader := bufio.NewReader(conn)
	send := func(in event.Envelope) []byte {
		t.Helper()
		_, err := conn.Write(append(wireBytes(t, in), '\n'))
		startCheck(t, err)
		_, err = reader.Peek(1)
		first := r.counts()
		startCheck(t, err)
		fsFlushed(t, "first response byte", first, in.Sequence)
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		return line
	}
	for _, in := range c.inputs[c.startup():] {
		if in.ID == c.target().ID {
			r.before(t, o.logPath, enabled)
		}
		line := send(in)
		if in.ID != c.target().ID {
			var response transport.Response
			startCheck(t, event.DecodeStrict(line, &response))
			if response.Error != nil || response.Envelope == nil || response.Envelope.Sequence != in.Sequence {
				t.Fatalf("reply to %s: %s", in.ID, line)
			}
			continue
		}
		r.frame = line
		if c.plain {
			before, raw := r.counts(), readFile(t, o.logPath)
			if !bytes.Equal(send(in), line) || before != r.counts() || !bytes.Equal(raw, readFile(t, o.logPath)) {
				t.Fatal("plain repeat changed reply, calls or log")
			}
		}
	}
	if c.plain {
		startCheck(t, conn.Close())
		startCheck(t, stop())
	} else {
		// A closed write is also a possible end of this connection. The
		// server's close ends it as EOF, or as a reset when the close drops
		// the unread next input (Linux Unix sockets). A byte, a timeout or
		// any other error means the stopped run kept serving.
		_, _ = conn.Write(append(wireBytes(t, c.next(t)), '\n'))
		if b, err := reader.ReadByte(); err == nil || !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("after refusal got byte %x, error %v, want EOF or a reset", b, err)
		}
		r.exit = awaitRunEnd(t, ended)
		fsFlushed(t, "run return", atReturn, c.last().Sequence)
		if r.exit == nil {
			t.Fatal("fatal run returned success")
		}
		_ = stop()
	}
	restore()
	r.raw, r.journal = readFile(t, o.logPath), readFile(t, o.outPath)
	return r
}

func (c *fsCase) startup() int {
	if c.opts.approvalPath != "" {
		return 2
	}
	return 1
}

func fsSameFailure(t *testing.T, err error, want *event.ProcessingFailedError, cause error) {
	t.Helper()
	var got *event.ProcessingFailedError
	var recording *journal.DurabilityError
	if !errors.As(err, &got) || got != want || !errors.Is(err, cause) || errors.As(err, &recording) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Fatalf("lost original typed stop or cause: %v", err)
	}
}

func (c *fsCase) guardRun(t *testing.T, enabled bool) *fsRun {
	r := c.newRun(t)
	// Confine the fallback stop timer to this run (ADR 0014, ADR 0025 point 3).
	synctest.Test(t, func(t *testing.T) { r.driveGuard(t, enabled) })
	return r
}

func (r *fsRun) driveGuard(t *testing.T, enabled bool) {
	c := r.probe.c
	comp, err := compose(c.opts.configPath, c.opts.build, mustAsOf(t, c.opts.asOf))
	startCheck(t, err)
	handler, err := r.handler(comp, enabled)
	startCheck(t, err)
	o := c.isolated(t)
	approval, err := freshRunApproval(o, comp)
	startCheck(t, err)
	startCheck(t, armApproval(handler, approval))
	file, err := os.CreateTemp(t.TempDir(), "guard-*.log")
	startCheck(t, err)
	t.Cleanup(func() { _ = file.Close() })
	r.sink.SyncWriter = file
	log, err := journal.CreateLog(&r.sink, logHeader(comp))
	startCheck(t, err)
	rec := testRecorderConstructor(enabled)(handler, log, durableRecordLimit)
	r.rec = rec
	engine, err := replay.New(rec)
	startCheck(t, err)
	stopped := make(chan error, 2)
	g := &wireGuard{identity: servingIdentity(comp), stopGrace: time.Hour, stop: func(err error) { stopped <- err }}
	defer g.close()
	decide := newDecider(g, engine, rec, comp.strategyVersion, comp.configurationHash, nil)
	for i, in := range c.inputs {
		if i < c.startup() {
			_, err = engine.Apply(t.Context(), in)
			startCheck(t, err)
			continue
		}
		if in.ID == c.target().ID {
			r.before(t, file.Name(), enabled)
		}
		reply, err := decide(t.Context(), in)
		fsFlushed(t, "decider return", r.counts(), in.Sequence)
		if in.ID != c.target().ID {
			startCheck(t, err)
			if reply.Sequence != in.Sequence || g.failure() != nil {
				t.Fatalf("failed successful input %s", in.ID)
			}
			continue
		}
		result := r.probe.results[i]
		original := result.err
		failed := c.checkCause(t, original)
		if !reflect.DeepEqual(reply, event.Envelope{}) || err == nil || err.Error() != original.Error() || !errors.Is(err, original) {
			t.Errorf("first answer lost committed error or delivered decisions: %v, %v", reply.ID, err)
		}
		if len(stopped) != 0 {
			t.Fatal("stop callback before reply")
		}
		r.exit = g.failure()
		if c.plain {
			startCheck(t, r.exit)
		} else {
			fsSameFailure(t, err, failed, result.cause)
			fsSameFailure(t, r.exit, failed, result.cause)
			if !strings.Contains(r.exit.Error(), "the run stops for a person to investigate") {
				t.Fatal(r.exit)
			}
			g.afterReply(nil)
			select {
			case cause := <-stopped:
				if !errors.Is(cause, r.exit) {
					t.Fatal("stop callback lost guard cause")
				}
			default:
				t.Fatal("no stop after reply")
			}
		}
		r.probeRetries(t, engine, decide, file.Name(), in)
	}
	r.raw = readFile(t, file.Name())
	h, err := rec.Header(comp.configurationHash, comp.strategyVersion)
	startCheck(t, err)
	var buf bytes.Buffer
	startCheck(t, rec.WriteJournal(&buf, h))
	r.journal = buf.Bytes()
}

// Exercise the still-open guard, never the recorder past a stopping
// refusal. A plain repeat spends no sequence (ADR 0027 §§4, 6).
func (r *fsRun) probeRetries(t *testing.T, engine *replay.Engine, decide transport.Decider, path string, in event.Envelope) {
	c := r.probe.c
	rec := r.rec
	attempts := []event.Envelope{in}
	if !c.plain {
		attempts = append(attempts, c.next(t))
	}
	snapshot := func() []journal.Committed {
		var commits []journal.Committed
		for _, e := range c.inputs[:in.Sequence] {
			got, ok := rec.Committed(e.ID)
			if !ok {
				t.Fatalf("missing commit for %s", e.ID)
			}
			commits = append(commits, got)
		}
		return commits
	}
	prior, held, counts, raw := snapshot(), rec.Entries(), r.counts(), readFile(t, path)
	recovery := readStart(t, raw, false, false)
	for _, probe := range attempts {
		reply, err := decide(t.Context(), probe)
		if !reflect.DeepEqual(reply, event.Envelope{}) || err == nil || c.plain && err.Error() != prior[len(prior)-1].Refusal ||
			!c.plain && (!errors.Is(err, r.exit) || !errors.Is(r.exit, err)) {
			t.Errorf("probe %s did not return the saved error: %v", probe.ID, err)
		}
		if next, _ := engine.Next(); next != in.Sequence+1 || counts != r.counts() {
			t.Fatalf("probe %s advanced cursor or calls: %+v -> %+v", probe.ID, counts, r.counts())
		}
		if _, ok := rec.Committed(attempts[len(attempts)-1].ID); ok && !c.plain {
			t.Fatal("committed next input after fatal stop")
		}
		now := readFile(t, path)
		if rec.Failed() || !reflect.DeepEqual(prior, snapshot()) || !bytes.Equal(raw, now) || !reflect.DeepEqual(recovery, readStart(t, now, false, false)) {
			t.Fatal("retry changed commits or durable evidence")
		}
		compareStartEntries(t, rec.Entries(), held)
	}
}

func (r *fsRun) check(t *testing.T, c *fsCase, off *fsRun, enabled bool) {
	p := &r.probe
	if len(p.results) != len(c.inputs) || len(off.probe.results) != len(c.inputs) {
		t.Fatalf("Apply calls = %d, want %d", len(p.results), len(c.inputs))
	}
	target := p.results[c.target().Sequence-1]
	original := target.err
	failed := c.checkCause(t, original)
	if failed != nil {
		fsSameFailure(t, r.exit, failed, target.cause)
		if p.cause != nil && !errors.Is(original, p.cause) {
			t.Fatal("lost injected cause")
		}
	} else {
		startCheck(t, r.exit)
	}
	if r.rec == nil {
		want := transport.Response{Error: &transport.ProtocolError{Code: transport.CodeDeciderFailed, Message: original.Error(), CausationID: c.target().ID}}
		if !bytes.Equal(r.frame, append(startJSON(t, want), '\n')) {
			t.Fatalf("unexpected refusal frame %s", r.frame)
		}
	}
	got := readStart(t, r.raw, c.plain && r.rec == nil, false)
	if !bytes.HasPrefix(r.raw, r.prior) {
		t.Fatal("refusal changed earlier committed bytes")
	}
	if got.Header != logHeader(c.comp) {
		t.Fatal("wrong run identity")
	}
	if enabled {
		first := 2
		if c.startup() == 2 && c.cfg.StrategyID == "momentum" {
			first++
		}
		if len(got.Entries) <= first || got.Entries[first].Envelope.ID != "account-state:2" {
			t.Fatal("missing preceding account-state:2 before refusal")
		}
	}
	builds := 0
	for i, in := range c.inputs {
		result, twin := p.results[i], off.probe.results[i]
		compareStartEnvelope(t, result.input, in)
		if !reflect.DeepEqual(result.out, twin.out) || fmt.Sprint(result.err) != fmt.Sprint(twin.err) {
			t.Fatalf("original Apply differs at %s", in.ID)
		}
		if in.ID != c.target().ID {
			startCheck(t, result.err)
		}
		if !enabled || i == 0 || failed != nil && in.ID == c.target().ID {
			continue
		}
		if builds >= len(p.builds) {
			t.Fatalf("missing state build for %s", in.ID)
		}
		b := p.builds[builds]
		builds++
		compareStartEnvelope(t, b.Opening, c.inputs[0])
		compareStartEnvelope(t, b.Input, in)
		if !reflect.DeepEqual(b.Decisions, result.out) || !errors.Is(b.Err, result.err) {
			t.Fatalf("builder lost outer outcome for %s", in.ID)
		}
	}
	if len(p.builds) != builds {
		t.Fatalf("state builder called %d times, want %d (no fatal build)", len(p.builds), builds)
	}
	want := c.expected(t, off.probe.results, enabled)
	compareStartEntries(t, got.Entries, want)
	if enabled {
		c.checkStates(t, got.Entries)
	}
	if r.rec != nil {
		r.checkHeld(t, c, want, original.Error())
	}
	checkStartJournal(t, r.journal, got)
	_, records, err := journal.Read(bytes.NewReader(r.journal))
	startCheck(t, err)
	var entries []journal.Entry
	for _, rec := range records {
		entries = append(entries, journal.Entry{Kind: rec.Kind, Envelope: rec.Envelope})
	}
	c.checkMark(t, entries, original.Error())
	c.checkMark(t, got.Entries, original.Error())
	if c.plain {
		startCheck(t, resumeRefusal(got.Entries))
		if got.Stopped {
			o := c.isolated(t)
			o.approvalPath = ""
			o.resumePath = filepath.Join(filepath.Dir(o.logPath), "clean.log")
			startCheck(t, os.WriteFile(o.resumePath, r.raw, 0o600))
			if _, err := resumeApproval(o, c.comp); err == nil || err.Error() != stoppedRefusal(o).Error() {
				t.Fatalf("expected the clean marker to block resume: %v", err)
			}
		}
	}
	r.checkWrites(t, got, len(c.inputs))
}

func (r *fsRun) checkHeld(t *testing.T, c *fsCase, want []journal.Entry, reason string) {
	rec := r.rec
	if rec.Failed() {
		t.Fatal("recorder failed on an application error")
	}
	compareStartEntries(t, rec.Entries(), want)
	c.checkMark(t, rec.Entries(), reason)
	for i := 0; i < len(want); {
		in := want[i].Envelope
		i++
		commit, ok := rec.Committed(in.ID)
		var sent uint64
		if in.Sequence > uint64(c.startup()) {
			sent = in.Sequence
		}
		refusal := ""
		if in.ID == c.target().ID {
			refusal = reason
		}
		if !ok || commit.Refusal != refusal || commit.Sent != sent {
			t.Fatalf("wrong commit, refusal or sent sequence for %s", in.ID)
		}
		compareStartEnvelope(t, commit.Input, in)
		for _, d := range commit.Decisions {
			if i >= len(want) || want[i].Kind != journal.KindDecision {
				t.Fatalf("extra decision on %s", in.ID)
			}
			compareStartEnvelope(t, d, want[i].Envelope)
			i++
		}
		if i < len(want) && want[i].Kind != journal.KindInput {
			t.Fatalf("incomplete commit for %s", in.ID)
		}
	}
}

func (r *fsRun) checkWrites(t *testing.T, got journal.Recovery, groups int) {
	s := &r.sink
	n := 1 + groups
	if got.Stopped {
		n++
	}
	if len(s.calls) != 2*n || !bytes.Equal(bytes.Join(s.writes, nil), r.raw) || !reflect.DeepEqual(s.writes, s.flushed) {
		t.Fatal("writes, completed flushes and final log disagree")
	}
	for i := 0; i < n; i++ {
		if s.calls[2*i] != "write" || s.calls[2*i+1] != "sync" {
			t.Fatalf("wrong Write/Sync order at %d", i)
		}
	}
	checkStartWrites(t, &s.startSink, got)
	// The durable header seeds a different chain from the journal's
	// span-bearing header (ADRs 0017 and 0027 §2).
	h := got.Header
	hash := sha256.Sum256(event.CanonicalBytes(map[string]any{"log_version": h.LogVersion, "chain_algorithm": h.ChainAlgorithm,
		"configuration_hash": h.ConfigurationHash, "strategy_version": h.StrategyVersion}))
	for _, e := range got.Entries {
		data := append(hash[:], e.Kind...)
		hash = sha256.Sum256(append(data, event.CanonicalEnvelopeBytes(e.Envelope)...))
	}
	if got.FinalRecordHash != fmt.Sprintf("sha256:%x", hash) {
		t.Fatal("wrong final record hash")
	}
}

// A counted failure vetoes resume. A marked observation vetoes both
// starts, even with an owner-stated book (docs/manual/restart.md,
// "When the engine refuses a broker snapshot or reconciliation").
func (c *fsCase) restart(t *testing.T, raw []byte) {
	r := readStart(t, raw, false, false)
	veto := resumeRefusal(r.Entries)
	stop := refusalStop(r.Entries)
	if veto == nil {
		t.Fatal("missing resume veto")
	}
	modes := []string{"resume"}
	if c.counted != "" {
		if stop != nil || !errors.Is(veto, journal.ErrProcessingFailed) || !strings.Contains(veto.Error(), "A report counted before the engine failed") ||
			!strings.HasSuffix(veto.Error(), c.counted) {
			t.Fatalf("wrong counted veto: %v, %v", stop, veto)
		}
	} else {
		in := c.target()
		reason := journal.Refusals(r.Entries)[len(r.Entries)-2].Reason
		want := fmt.Sprintf("the run stopped for a person at %s %s: %s. Do not start on this log. Do not quarantine the log. See docs/manual/restart.md", in.Type, in.ID, reason)
		if stop == nil || stop.Error() != want || veto.Error() != "engine: -resume refuses this log: "+want {
			t.Fatalf("wrong observation veto: %v, %v", stop, veto)
		}
		modes = append(modes, "fresh", "book")
	}
	if err := checkResumable(r, logHeader(c.comp), c.inputs[0]); err == nil || err.Error() != veto.Error() {
		t.Fatalf("resumability: %v", err)
	}
	for _, mode := range modes {
		o := c.isolated(t)
		name := "latest.log"
		src := filepath.Join(filepath.Dir(o.logPath), name)
		startCheck(t, os.WriteFile(src, raw, 0o600))
		o.resumePath, o.approvalPath = src, ""
		want := veto.Error()
		if mode != "resume" {
			at := c.last().EventTime.AddDate(0, 0, 1)
			o.resumePath, o.asOf = "", at.Format(time.RFC3339)
			a := event.OperatorRunApprovedPayload{AccountID: c.cfg.AccountID, ApprovedAt: at.Add(-time.Minute), ApprovedBy: "owner",
				PreviousLog: name, PreviousLogFinalHash: r.FinalRecordHash}
			if c.cfg.StrategyID == "momentum" {
				a.Momentum = &event.MomentumStateInForce{}
			} else {
				a.Boost.Latched = new(false)
			}
			if mode == "book" {
				a.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, Currency: "USD", TotalCash: 1000}
			}
			o.approvalPath = writeJSON(t, "fresh.json", a)
			want = "engine: -approval refuses " + name + ": " + stop.Error()
		}
		var output bytes.Buffer
		ctx, cancel := context.WithTimeout(t.Context(), testWaitBound(t))
		err := run(ctx, o, &output)
		cancel()
		if err == nil || err.Error() != want || c.counted != "" && !errors.Is(err, journal.ErrProcessingFailed) ||
			strings.Contains(output.String(), "listening on ") || !bytes.Equal(readFile(t, src), raw) {
			t.Fatalf("%s on intact log: %v, want %s", mode, err, want)
		}
		for _, path := range []string{o.logPath, o.outPath, filepath.Dir(o.socketPath)} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%s created %s", mode, path)
			}
		}
	}
}
