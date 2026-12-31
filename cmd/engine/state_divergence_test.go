package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// TestStateOnlyDivergence requires replay to reproduce the canonical state
// before committing its group (ADR 0030 §4, docs/manual/restart.md).
func TestStateOnlyDivergence(t *testing.T) {
	for _, tc := range []struct {
		name, strategy, variant string
		position                int
	}{
		{"boost_dry", "boost", "config", 2},
		{"momentum_paper", "momentum", "empty", 3},
	} {
		t.Run("stub/"+tc.name, func(t *testing.T) {
			p := &replyPlan{startFixture: firstFixture(t, tc.strategy, tc.variant)}
			p.comp = p.compose(t)
			p.inputs = []event.Envelope{p.comp.configEnvelope}
			if tc.strategy == "boost" {
				quietReplies(t, p)
			} else {
				a, err := approvalEnvelope(p.approval, p.comp, mustAsOf(t, p.opts.asOf))
				startCheck(t, err)
				p.inputs = append(p.inputs, a)
				line := readMonth(t, momentumMonthPath)[0]
				in := p.comp.configEnvelope
				in.ID, in.Type, in.SchemaVersion = line.ID, line.Type, line.SchemaVersion
				in.EventTime, in.RecordedAt = line.EventTime, line.EventTime.Add(time.Millisecond)
				in.Payload, in.PayloadHash = line.Payload, event.HashPayload(line.Payload)
				p.request(t, in, false)
			}
			d := divergenceCase{replyPlan: p, position: tc.position}
			for _, in := range p.inputs {
				d.ids = append(d.ids, in.ID)
			}
			d.prepare(t)
			for _, driver := range []string{"socket", "direct"} {
				t.Run("control/"+driver, func(t *testing.T) {
					d.resume(t, d.original.raw, false, driver == "socket")
					d.resume(t, d.rewritten, false, driver == "socket")
				})
				t.Run("orders_unknown/"+driver, func(t *testing.T) {
					d.resume(t, d.flipped, true, driver == "socket")
				})
			}
		})
	}
}

type divergenceCase struct {
	*replyPlan
	position           int
	ids                []string
	original           conclusionSnapshot
	rewritten, flipped []byte
}

type divergenceProbe struct {
	handler        startProbe
	disk           conclusionDisk
	applied, built []string
}

// install opts the writer in through the test composition alone, since
// the writer stays off the installed path (ADR 0030 §6, slice 1), and
// records the probe's Apply and builder traces. The caller restores the
// package seams only after the run is joined, so no running engine sees
// another run's probe.
func (d *divergenceCase) install(o options, flip bool) (q *divergenceProbe, restore func()) {
	q = &divergenceProbe{disk: conclusionDisk{path: o.logPath}}
	original, factory, owner := liveStrategies, durableLogSink, fileOwner
	liveStrategies = slices.Clone(original)
	fileOwner = func(path string, info os.FileInfo) (int, int, bool) {
		if o.operatorDir != "" && filepath.Clean(path) == o.operatorDir {
			return operatorUID, os.Getegid(), true
		}
		return owner(path, info)
	}
	durableLogSink = func(file *os.File) journal.SyncWriter {
		q.disk.sink.SyncWriter = factory(file)
		return &q.disk.sink
	}
	for i, s := range original {
		if s.id != d.cfg.StrategyID {
			continue
		}
		liveStrategies[i].compose = func(path string, raw []byte, build string, at time.Time) (composition, error) {
			c, err := s.compose(path, raw, build, at)
			if err != nil {
				return c, err
			}
			q.handler.Handler = c.handler.(*targetweight.Handler)
			c.handler = targetweight.WithAccountState(&q.handler, func(r targetweight.StateResult) (event.AccountStatePayload, error) {
				q.built = append(q.built, r.Input.ID)
				state := d.stub(r.Input)
				if flip && r.Input.Sequence == 2 {
					state.Standing[0].OrdersUnknown = true
				}
				return state, nil
			})
			if _, ok := c.handler.(journal.AccountStateWriter); !ok {
				return c, errors.New("missing state writer declaration")
			}
			c.recorder = accountStateRecorder
			return c, nil
		}
	}
	return q, func() { liveStrategies, durableLogSink, fileOwner = original, factory, owner }
}

func (q *divergenceProbe) trace(t *testing.T, armed bool) {
	if q.handler.armedAtOpening != armed || q.handler.armed != armed {
		t.Fatalf("arming at configuration = %t, final = %t, want %t", q.handler.armedAtOpening, q.handler.armed, armed)
	}
	for _, in := range q.handler.applied {
		q.applied = append(q.applied, in.ID)
	}
}

func divergenceRecorder(t *testing.T, o options, c composition) (*journal.Recorder, *replay.Engine) {
	file, err := createLogFile(o.logPath)
	startCheck(t, err)
	t.Cleanup(func() { startCheck(t, file.Close()) })
	log, err := journal.CreateLog(durableLogSink(file), logHeader(c))
	startCheck(t, err)
	newRecorder, err := c.recorder.constructor(c.handler)
	startCheck(t, err)
	rec := newRecorder(log)
	engine, err := replay.New(rec)
	startCheck(t, err)
	return rec, engine
}

func preserveDivergenceLog(t *testing.T, path string, raw []byte) {
	t.Cleanup(func() {
		if !bytes.Equal(readFile(t, path), raw) {
			t.Errorf("source %s changed", path)
		}
	})
}

func (d *divergenceCase) record(t *testing.T, flip bool) conclusionSnapshot {
	o := d.isolated(t)
	q, restore := d.install(o, flip)
	defer restore()
	c, err := compose(o.configPath, o.build, mustAsOf(t, o.asOf))
	startCheck(t, err)
	if o.approvalPath != "" {
		startCheck(t, armApproval(c.handler, &d.approval))
	}
	rec, engine := divergenceRecorder(t, o, c)
	for _, in := range d.inputs {
		_, err := engine.Apply(t.Context(), in)
		startCheck(t, err)
	}
	q.trace(t, o.approvalPath != "")
	startCheck(t, d.traces(q.applied, q.built, 3))
	x := q.disk.snapshot(t)
	x.check(t, &conclusionPlan{comp: c}, rec.Entries(), false)
	preserveDivergenceLog(t, o.logPath, x.raw)
	return x
}

func divergenceState(t *testing.T, e event.Envelope) event.AccountStatePayload {
	s, err := event.DecodeAccountState(e.Payload, e.SchemaVersion)
	startCheck(t, err)
	if e.ID != "account-state:2" || e.Type != event.AccountStateEventType || s.Start == nil || len(s.Standing) != 1 {
		t.Fatal("missing start state at specified position")
	}
	return s
}

func (d *divergenceCase) rewrite(t *testing.T, payload []byte) []byte {
	r := d.original.recovery
	path := rewriteLog(t, "copy.log", r, r.Header, nil, func(g []journal.Entry) {
		if payload != nil && g[0].Envelope.Sequence == 2 {
			e := &g[d.position-1].Envelope
			e.Payload, e.PayloadHash = payload, event.HashPayload(payload)
		}
	})
	raw := readFile(t, path)
	preserveDivergenceLog(t, path, raw)
	return raw
}

func (d *divergenceCase) prepare(t *testing.T) {
	x := d.record(t, false)
	d.original = x
	// Configuration occupies exactly one record, so the one-based
	// position within group 2 is also the zero-based index in Entries.
	r, i := x.recovery, d.position
	if len(x.flushed) != 4 || len(r.Entries) != i+3 || r.Entries[i].Kind != journal.KindDecision || r.Entries[i+2].Envelope.ID != "account-state:3" {
		t.Fatal("expected configuration, start group and quiet third input")
	}
	for n, index := range []int{0, 1, i + 1} {
		if r.Entries[index].Kind != journal.KindInput || r.Entries[index].Envelope.Sequence != uint64(n+1) {
			t.Fatalf("missing input %d", n+1)
		}
		compareStartEnvelope(t, r.Entries[index].Envelope, d.inputs[n])
	}
	if i == 2 && r.Entries[1].Envelope.Type != event.CompletedBarEventType {
		t.Fatal("expected the first bar at input 2")
	}
	if i == 3 && (r.Entries[1].Envelope.Type != event.OperatorRunApprovedEventType || r.Entries[2].Kind != journal.KindDecision || r.Entries[2].Envelope.Type != event.RunApprovalAcceptedEventType) {
		t.Fatal("missing approval acceptance before state")
	}
	old := r.Entries[i].Envelope
	state := divergenceState(t, old)
	if state.Standing[0].OrdersUnknown {
		t.Fatal("expected orders_unknown false")
	}
	state.Standing[0].OrdersUnknown = true
	expected := startJSON(t, state)
	d.rewritten = d.rewrite(t, nil)
	if !bytes.Equal(d.rewritten, x.raw) {
		t.Fatal("unchanged rewrite differs")
	}
	d.flipped = d.rewrite(t, expected)
	got := readStart(t, d.flipped, false, false)
	if len(got.Entries) != len(r.Entries) || got.Header != r.Header {
		t.Fatal("rewrite changed header or record count")
	}
	changed := got.Entries[i].Envelope
	startCheck(t, changed.Validate())
	if got.Entries[i].Kind != r.Entries[i].Kind || bytes.Equal(event.CanonicalEnvelopeBytes(old), event.CanonicalEnvelopeBytes(changed)) {
		t.Fatal("expected equal kinds and different canonical state")
	}
	compareStartEntries(t, got.Entries[:i], r.Entries[:i])
	compareStartEntries(t, got.Entries[i+1:], r.Entries[i+1:])
	want := old
	want.Payload, want.PayloadHash = expected, event.HashPayload(expected)
	compareStartEnvelope(t, changed, want)
	startCheck(t, divergenceValue(t, old, changed, expected))
	if !bytes.Equal(d.record(t, true).raw, d.flipped) {
		t.Fatal("writer-produced flipped log differs from rewrite")
	}
	d.mutations(t, old, changed, expected)
}

var (
	errDivergencePayload     = errors.New("payload differs from independent orders_unknown flip")
	errDivergenceReversal    = errors.New("reversal did not reproduce original payload and hash")
	errDivergenceMissing     = errors.New("missing *journal.ResumeDivergenceError")
	errDivergenceDestination = errors.New("destination differs from configuration prefix")
)

func divergenceValue(t *testing.T, old, changed event.Envelope, expected []byte) error {
	s := divergenceState(t, changed)
	var defects []error
	if !bytes.Equal(changed.Payload, expected) {
		defects = append(defects, errDivergencePayload)
	}
	s.Standing[0].OrdersUnknown = false
	raw := startJSON(t, s)
	if !bytes.Equal(raw, old.Payload) || event.HashPayload(raw) != old.PayloadHash {
		defects = append(defects, errDivergenceReversal)
	}
	return errors.Join(defects...)
}

func (d *divergenceCase) traces(applied, built []string, n int) error {
	if !slices.Equal(applied, d.ids[:n]) || !slices.Equal(built, d.ids[1:n]) {
		return fmt.Errorf("Apply %v, builder %v, want %v and %v", applied, built, d.ids[:n], d.ids[1:n])
	}
	return nil
}

func (d *divergenceCase) destination(raw []byte) error {
	if !bytes.Equal(raw, d.original.flushed[1]) {
		return errDivergenceDestination
	}
	return nil
}

func (d *divergenceCase) refusal(exit error, applied, built []string, raw []byte) error {
	var div *journal.ResumeDivergenceError
	if exit == nil {
		return errDivergenceMissing
	}
	if !errors.As(exit, &div) {
		return fmt.Errorf("%w: got %w", errDivergenceMissing, exit)
	}
	reason := fmt.Sprintf("position %d of the group: the log records decision account-state:2", d.position)
	if div.Input != d.ids[1] || !strings.Contains(div.Reason, reason) {
		return fmt.Errorf("want input %s and %q, got %w", d.ids[1], reason, exit)
	}
	return errors.Join(d.traces(applied, built, 2), d.destination(raw))
}

func (d *divergenceCase) mutations(t *testing.T, old, changed event.Envelope, expected []byte) {
	stale := changed
	stale.PayloadHash = old.PayloadHash
	err := stale.Validate()
	if err == nil || !strings.Contains(err.Error(), "payload hash does not match payload") {
		t.Fatalf("stale hash: %v", err)
	}
	t.Logf("stale hash: %v", err)
	second := divergenceState(t, changed)
	second.Standing[0].KillSwitchEngaged = true
	second.Standing[0].EngagementID = new("engagement-1")
	raw := d.rewrite(t, startJSON(t, second))
	e := readStart(t, raw, false, false).Entries[d.position].Envelope
	startCheck(t, e.Validate())
	err = divergenceValue(t, old, e, expected)
	if !errors.Is(err, errDivergencePayload) || !errors.Is(err, errDivergenceReversal) {
		t.Fatalf("second value escaped control: %v", err)
	}
	t.Logf("second value: %v", err)
	// A kinds-only comparer would accept the regenerated group, and the
	// recorder appends what it regenerates, not what the log records. With
	// the false-valued stub that is the unchanged log: no error, traces
	// [1,2,3] and [2,3], all three groups. This control checks only that
	// the divergence error is missing (ADR 0027 §6: kind and canonical
	// envelope bytes); it never reaches the trace and destination checks.
	err = d.refusal(nil, d.ids, d.ids[1:], d.original.raw)
	if !errors.Is(err, errDivergenceMissing) {
		t.Fatalf("kinds-only escaped control: %v", err)
	}
	t.Logf("kinds-only: %v", err)
	extra := d.original.flushed[2]
	readStart(t, extra, false, false)
	err = d.destination(extra)
	if !errors.Is(err, errDivergenceDestination) {
		t.Fatalf("wrong destination escaped control: %v", err)
	}
	t.Logf("wrong destination: %v", err)
}

// Each copy is the only candidate for latest log in its own folder
// (ADR 0027). Resume gets approval exclusively from that copy.
func (d *divergenceCase) resume(t *testing.T, source []byte, flip, socket bool) {
	o := d.isolated(t)
	o.approvalPath = ""
	o.logPath, o.cashLedger = instanceDirs(t, d.cfg.AccountID)
	o.operatorDir = filepath.Join(t.TempDir(), "operator")
	startCheck(t, os.Mkdir(o.operatorDir, 0o750))
	// Mkdir's mode is masked by the umask; the inbox check needs group
	// read and search, as provision.sh sets it (0750).
	startCheck(t, os.Chmod(o.operatorDir, 0o750))
	writeFile(t, o.cashLedger, "")
	o.resumePath = filepath.Join(filepath.Dir(o.logPath), "source.log")
	startCheck(t, os.WriteFile(o.resumePath, source, 0o600))
	preserveDivergenceLog(t, o.resumePath, source)
	r, err := recoverLogFile(o.resumePath)
	startCheck(t, err)
	if r.Torn != nil || r.Stopped {
		t.Fatal("expected complete crash copy")
	}
	startCheck(t, checkResumable(r, logHeader(d.comp), d.comp.configEnvelope))
	startCheck(t, checkRecoveredInputs(o.resumePath, r.Entries))
	recorded, err := checkRecordedApproval(o, d.comp, r)
	startCheck(t, err)
	if (recorded != nil) != (d.position == 3) {
		t.Fatal("unexpected recovered approval")
	}
	q, restore := d.install(o, false)
	var exit error
	if socket {
		exit = divergenceSocketResume(t, o, source, flip, restore)
	} else {
		defer restore()
		exit = d.directResume(t, o, r, q, flip)
	}
	q.trace(t, recorded != nil)
	if flip {
		// The traces show only that input 3 never reached the handler or
		// the builder. That resume did not go on to input 3 is shown by the
		// direct driver's cursor check.
		raw := readFile(t, o.logPath)
		startCheck(t, d.refusal(exit, q.applied, q.built, raw))
		readStart(t, raw, false, true)
		for _, path := range []string{o.outPath, filepath.Dir(o.socketPath)} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("expected %s absent, got %v", path, err)
			}
		}
		return
	}
	startCheck(t, exit)
	startCheck(t, d.traces(q.applied, q.built, 3))
	if socket {
		cp := conclusionPlan{comp: d.comp}
		cp.journal(t, readFile(t, o.outPath), r.Entries)
		stopped := q.disk.snapshot(t)
		stopped.check(t, &cp, r.Entries, true)
		if !bytes.Equal(stopped.flushed[3], source) {
			t.Fatal("stop changed resumed prefix")
		}
	}
}

func divergenceFiles(t *testing.T, o options) map[string]string {
	files := map[string]string{}
	for _, dir := range []string{o.operatorDir, operatorNotesDir(o.operatorDir), filepath.Dir(o.cashLedger)} {
		entries, err := os.ReadDir(dir)
		startCheck(t, err)
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			files[path] = string(readFile(t, path))
		}
	}
	return files
}

func (d *divergenceCase) directResume(t *testing.T, o options, r journal.Recovery, q *divergenceProbe, flip bool) error {
	c, err := compose(o.configPath, o.build, mustAsOf(t, o.asOf))
	startCheck(t, err)
	inbox, err := openOperatorInbox(o, c, io.Discard)
	startCheck(t, err)
	recorded, err := checkRecordedApproval(o, c, r)
	startCheck(t, err)
	startCheck(t, armApproval(c.handler, recorded))
	ledger, err := openFlexLedger(o, c, &r, io.Discard)
	startCheck(t, err)
	before := divergenceFiles(t, o)
	rec, engine := divergenceRecorder(t, o, c)
	inbox.recorder, ledger.recorder = rec, rec
	exit := resumeRun(t.Context(), engine, rec, r)
	raw := readFile(t, o.logPath)
	want := r.Entries
	count := 3
	if flip {
		want, count = r.Entries[:1], 1
		if _, ok := rec.Committed(d.ids[1]); ok || !rec.Failed() {
			t.Fatalf("expected failed recorder without input 2, got %v", exit)
		}
		// A failed recorder refuses a later input before its handler sees
		// it, so the traces cannot show that resume stopped trying. The
		// replay cursor moves even when Apply errors (replay.Engine.Apply),
		// so a cursor at 3 shows the resume loop stopped after input 2.
		if next, ok := engine.Next(); !ok || next != 3 {
			t.Fatalf("cursor after divergence = %d, want 3", next)
		}
	} else {
		startCheck(t, exit)
		if !bytes.Equal(raw, readFile(t, o.resumePath)) || rec.Failed() {
			t.Fatal("clean resume changed log or failed recorder")
		}
	}
	if !maps.Equal(before, divergenceFiles(t, o)) {
		t.Fatal("resume changed inbox, notes or ledger")
	}
	compareStartEntries(t, rec.Entries(), want)
	q.disk.snapshot(t).check(t, &conclusionPlan{comp: c}, want, false)
	for _, id := range d.ids[:count] {
		if g, ok := rec.Committed(id); !ok || g.Sent != 0 {
			t.Fatalf("%s committed=%t sent=%d", id, ok, g.Sent)
		}
	}
	return exit
}

// Observe the log at readiness, before even the silent client connects.
// Cancellation appends the clean stop marker (ADR 0027).
func divergenceSocketResume(t *testing.T, o options, source []byte, flip bool, restore func()) error {
	signal := newReadySignal()
	ctx, cancel := context.WithCancel(t.Context())
	bound := testWaitBound(t)
	done := make(chan struct{})
	var exit error
	func() {
		defer func() {
			cancel()
			if !joinConclusion(done, bound, restore) {
				panic(fmt.Sprintf("%s: engine did not join, globals still in use", t.Name()))
			}
		}()
		go func() { defer close(done); exit = run(ctx, o, signal) }()
		select {
		case <-signal.ready:
			if flip {
				t.Fatal("divergent resume opened the socket")
			}
		case <-done:
			if !flip {
				t.Fatalf("exit before readiness: %v", exit)
			}
			return
		case <-time.After(bound):
			t.Fatal("resume did not finish or listen")
		}
		if !bytes.Equal(readFile(t, o.logPath), source) {
			t.Fatal("destination differs from source at readiness")
		}
		conn, err := net.DialTimeout("unix", o.socketPath, bound)
		startCheck(t, err)
		defer func() { _ = conn.Close() }()
		startCheck(t, conn.SetDeadline(time.Now().Add(bound)))
		startCheck(t, conn.(*net.UnixConn).CloseWrite())
		var b [1]byte
		if n, err := conn.Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
			t.Fatalf("silent client read %d bytes, error %v, want EOF", n, err)
		}
	}()
	if flip && strings.Contains(signal.buf.String(), "listening on") {
		t.Fatal("divergent resume reported readiness")
	}
	return exit
}
