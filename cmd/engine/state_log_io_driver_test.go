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
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// Only earlier confirmed deliveries advance the adapter's reply.
// The adapter's own failure carries that progress once (ADR 0027 §4).
func TestStatePreludeLogIO(t *testing.T) {
	for _, row := range []struct {
		name                        string
		switches, transfers, failed int
		progress                    uint64
	}{
		{"operator/first", 2, 1, 3, 0},
		{"flex/first", 0, 2, 3, 0},
		{"operator/later", 2, 1, 4, 3},
		{"flex/later", 1, 3, 5, 4},
		{"adapter/shifted_flush", 1, 1, 5, 4},
	} {
		t.Run(row.name, func(t *testing.T) {
			c := fsOpen(t, firstFixture(t, "boost", "config"))
			c.bar(t)
			c.inputs = append(c.inputs, c.broker(t, "broker", c.cfg.AccountID, c.last().EventTime.Add(time.Minute)))
			logIOCase{fsCase: c, fault: "flush", failed: row.failed, switches: row.switches, transfers: row.transfers, progress: row.progress}.exerciseIO(t)
		})
	}
}

type logIORun struct {
	logIOCase
	*fsRun
	enabled      bool
	o            options
	disk         logIOSink
	log          *journal.LogWriter
	engine       *replay.Engine
	inbox        *operatorInbox
	ledger       *flexLedger
	output       bytes.Buffer
	ops          []operator.Record
	transfersRaw string
	applied      []event.Envelope
	want         []journal.Entry
	bundle       decisionsPayload
	twin         *logIORun
}

func (p logIOCase) newIO(t *testing.T, enabled bool) *logIORun {
	o := p.isolated(t)
	if p.transfers > 0 {
		o.logPath, o.cashLedger = instanceDirs(t, "boost")
		o.operatorDir = filepath.Join(t.TempDir(), "operator")
		makeOperatorInbox(t, o.operatorDir)
	}
	return &logIORun{logIOCase: p, fsRun: p.newRun(t), enabled: enabled, o: o}
}

// Queue only after the last ordinary reply. Keep the request's sent
// sequence separate from the position occupied after delivery (ADR 0027 §4).
func (r *logIORun) beforeIO(t *testing.T) {
	at := r.last().Sequence
	counts := r.countsIO()
	fsFlushed(t, "before exchange", counts.fsCounts, at-1)
	builds := int64(0)
	if r.enabled {
		builds = int64(at) - 2
	}
	if counts.applies != int64(at)-1 || counts.builds != builds || counts.attempts != counts.syncs {
		t.Fatalf("before exchange: %+v", counts)
	}
	r.prior = readFile(t, r.o.logPath)
	prefix := readStart(t, r.prior, false, false)
	if r.log != nil && r.log.FinalRecordHash() != prefix.FinalRecordHash {
		t.Fatal("wrong hash before exchange")
	}
	for _, e := range prefix.Entries {
		if e.Envelope.Type == event.OrderReleasedEventType {
			t.Fatal("release before target")
		}
	}
	if r.enabled && prefix.Entries[len(prefix.Entries)-1].Envelope.ID != fmt.Sprintf("account-state:%d", at-1) {
		t.Fatal("missing preceding state")
	}
	r.applied = fsCopy(r.inputs[:at-1])
	for i := range r.switches {
		// The guard's synthetic clock starts in 2000.
		k := writeKillSwitch(t, r.o.operatorDir, r.cfg.AccountID, time.Date(1999, 12, 31, 12, i, 0, 0, time.UTC), i == 0)
		if i > 0 && r.ops[i-1].FileName() >= k.FileName() {
			t.Fatal("kill switches out of order")
		}
		r.ops = append(r.ops, k)
		r.applied = append(r.applied, k.Envelope(uint64(len(r.applied)+1), r.comp.strategyVersion, r.comp.configurationHash))
	}
	for i := range r.transfers {
		id := fmt.Sprintf("T%d", i+1)
		line := ledgerRecord(id)
		r.transfersRaw += line
		item, err := event.DecodeFlexLedgerLine([]byte(strings.TrimSuffix(line, "\n")))
		startCheck(t, err)
		raw := startJSON(t, item.Payload)
		r.applied = append(r.applied, event.Envelope{ID: "ibkr-flex:" + id, Type: event.CashMovementEventType, SchemaVersion: event.CashMovementTransferVersion,
			EnvelopeVersion: event.CurrentEnvelopeVersion, Source: event.FlexSource, EventTime: item.Payload.AsOf, RecordedAt: item.Payload.AsOf, Sequence: uint64(len(r.applied) + 1),
			StrategyVersion: r.comp.strategyVersion, ConfigurationHash: r.comp.configurationHash, Payload: raw, PayloadHash: event.HashPayload(raw)})
	}
	if r.transfers > 0 {
		writeFile(t, r.o.cashLedger, r.transfersRaw)
	}
	adapter := r.last()
	adapter.Sequence = uint64(len(r.applied) + 1)
	r.applied = append(r.applied, adapter)
	seen := map[string]bool{}
	for i, in := range r.applied {
		startCheck(t, in.Validate())
		if in.Sequence != uint64(i+1) || seen[in.ID] {
			t.Fatalf("bad input at %d: %s", i+1, in.ID)
		}
		seen[in.ID] = true
	}
	for _, in := range r.inputs[r.startup():] {
		startCheck(t, servingIdentity(r.comp).check(in))
	}
}

// Validate the successful twin through the adapter, including any work
// that the fault must prevent (ADR 0030 §§1, 3).
func (p logIOCase) controlIO(t *testing.T, enabled bool, off *logIORun) *logIORun {
	r := p.newIO(t, enabled)
	r.driveIO(t, "guard")
	if off == nil {
		off = r
	}
	r.checkProbe(t, off, len(r.applied))
	r.want = r.predict(t, off)
	r.checkTrace(t)
	raw := readFile(t, r.o.logPath)
	got := readStart(t, raw, false, false)
	s := &r.disk.file
	x := conclusionSnapshot{s.calls, r.disk.offered, s.flushed, raw, got}
	x.check(t, &conclusionPlan{comp: r.comp}, r.want, false)
	if r.rec.Failed() || r.log.FinalRecordHash() != got.FinalRecordHash {
		t.Fatal("control did not flush target")
	}
	compareStartEntries(t, r.rec.Entries(), r.want)
	// The state checker indexes by actual input sequence, including preludes.
	applied := *r.fsCase
	applied.inputs = r.applied
	applied.checkStates(t, got.Entries)
	if r.diagnostic != "" {
		r.checkMark(t, got.Entries, r.probe.results[r.failed-1].err.Error())
	} else {
		r.checkBundle(t, off)
	}
	if len(r.releases) > 0 {
		var releases []event.Envelope
		for _, e := range got.Entries {
			if e.Envelope.Type == event.OrderReleasedEventType {
				releases = append(releases, e.Envelope)
			}
		}
		if len(releases) != 1 {
			t.Fatal("control lost paper release")
		}
		want := r.releases[0]
		want.Sequence = releases[0].Sequence
		compareStartEnvelope(t, releases[0], want)
		fsOrder(t, releases[0], r.cfg.AccountID)
	}
	r.checkDelivery(t, len(r.applied))
	return r
}

// Compare the adapter input's stamped decisions in order with the
// writer-off stream: the reply keeps its original bytes, numbering
// included, and carries no account state (ADR 0027 §4, ADR 0030 §1).
func (r *logIORun) checkBundle(t *testing.T, off *logIORun) {
	t.Helper()
	id := r.last().ID
	enabled := r.enabled
	r.enabled = false
	original := r.predict(t, off)
	r.enabled = enabled
	var want []event.Envelope
	for _, e := range original {
		d := e.Envelope
		if e.Kind == journal.KindDecision && d.CausationID == id {
			want = append(want, d)
		}
	}
	i, releases := 0, 0
	for _, d := range r.bundle.Decisions {
		if d.Type == event.AccountStateEventType {
			t.Fatalf("reply for %s carries account state %s", id, d.ID)
		}
		if i >= len(want) {
			t.Fatalf("unexpected decision %s for %s", d.ID, id)
		}
		compareStartEnvelope(t, d, want[i])
		i++
		if d.Type == event.OrderReleasedEventType {
			fsOrder(t, d, r.cfg.AccountID)
			releases++
		}
	}
	if i != len(want) || releases != len(r.releases) {
		t.Fatalf("reply for %s kept %d of %d non-account-state decisions and %d of %d paper releases", id, i, len(want), releases, len(r.releases))
	}
}

func (r *logIORun) driveIO(t *testing.T, path string) {
	synctest.Test(t, func(t *testing.T) {
		o := r.o
		c, err := compose(o.configPath, o.build, mustAsOf(t, o.asOf))
		startCheck(t, err)
		h, err := r.handler(c, r.enabled)
		startCheck(t, err)
		approval, err := freshRunApproval(o, c)
		startCheck(t, err)
		startCheck(t, armApproval(h, approval))
		if r.transfers > 0 {
			r.inbox, err = openOperatorInbox(o, c, &r.output)
			startCheck(t, err)
			r.ledger, err = openFlexLedger(o, c, nil, &r.output)
			startCheck(t, err)
		}
		f, err := createLogFile(o.logPath)
		startCheck(t, err)
		defer func() { _ = f.Close() }()
		r.disk.file.SyncWriter = f
		r.log, err = journal.CreateLog(&r.disk, logHeader(c))
		startCheck(t, err)
		r.rec = testRecorderConstructor(r.enabled)(h, r.log, durableRecordLimit)
		if r.inbox != nil {
			r.inbox.recorder, r.ledger.recorder = r.rec, r.rec
		}
		r.engine, err = replay.New(r.rec)
		startCheck(t, err)
		stopped := make(chan error, 2)
		g := &wireGuard{identity: servingIdentity(c), ledger: r.ledger, stopGrace: time.Hour, stop: func(e error) { stopped <- e }}
		defer g.close()
		decide := newDecider(g, r.engine, r.rec, c.strategyVersion, c.configurationHash, r.inbox)
		for i, in := range r.inputs[:len(r.inputs)-1] {
			if i < r.startup() {
				_, err = r.engine.Apply(t.Context(), in)
			} else {
				var reply event.Envelope
				reply, err = decide(t.Context(), in)
				if reply.Sequence != in.Sequence || reply.CausationID != in.ID {
					t.Fatalf("setup reply %s: %v", in.ID, err)
				}
			}
			startCheck(t, err)
		}
		r.beforeIO(t)
		prior := r.commitsIO(t, r.rec.Entries())
		in := r.last()
		var out []event.Envelope
		var reply event.Envelope
		switch path {
		case "recorder":
			out, err = r.rec.Apply(t.Context(), in)
		case "engine":
			out, err = r.engine.Apply(t.Context(), in)
		case "guard":
			reply, err = decide(t.Context(), in)
		}
		if r.twin == nil {
			if r.diagnostic != "" {
				var refused *refusalError
				if !errors.As(err, &refused) || !reflect.DeepEqual(reply, event.Envelope{}) {
					t.Fatalf("expected committed stopping refusal: %v", err)
				}
				if !errors.Is(refused, r.checkCause(t, r.probe.results[r.failed-1].err)) {
					t.Fatal("control lost original handler error")
				}
			} else {
				startCheck(t, err)
				startCheck(t, reply.Validate())
				if reply.Type != decisionsEventType || reply.Sequence != uint64(len(r.applied)) || reply.CausationID != in.ID || g.failure() != nil {
					t.Fatalf("control did not answer %s at %d", in.ID, len(r.applied))
				}
				startCheck(t, event.DecodeStrict(reply.Payload, &r.bundle))
				if r.bundle.Decisions == nil {
					t.Fatalf("reply for %s missing decisions array", in.ID)
				}
			}
			committed, ok := r.rec.Committed(in.ID)
			if !ok || committed.Sent != in.Sequence || committed.Input.Sequence != uint64(len(r.applied)) {
				t.Fatal("control lost sent or applied sequence")
			}
			return
		}
		r.evidence(t)
		if out != nil || !reflect.DeepEqual(reply, event.Envelope{}) {
			t.Fatalf("%s leaked %d decisions or a reply after failed append", path, len(out))
		}
		failed := r.failure(t, err, path == "guard", r.progress)
		r.exit = err
		var retryGuard func()
		if path == "guard" {
			r.exit = g.failure()
			progress := r.progress
			if r.applied[r.failed-1].ID == in.ID {
				progress = 0
			}
			if r.failure(t, r.exit, true, progress) != failed || !errors.Is(err, r.exit) || len(stopped) != 0 {
				t.Fatal("guard lost stop or stopped before reply")
			}
			g.afterReply(nil)
			select {
			case cause := <-stopped:
				if !sameConclusionError(cause, r.exit) || r.failure(t, cause, true, progress) != failed {
					t.Fatal("stop callback lost failure")
				}
			default:
				t.Fatal("no stop after reply")
			}
			if r.failure(t, g.runFailure(), true, progress) != failed {
				t.Fatal("run lost guard failure")
			}
			retryGuard = func() {
				checkLatched(t, func(ctx context.Context, input event.Envelope) (event.Envelope, error) {
					answer, cause := decide(ctx, input)
					if r.failure(t, cause, true, progress) != failed {
						t.Fatal("guard retry lost the latched log failure")
					}
					return answer, cause
				}, r.exit, in, r.nextIO(t), r.inputs[r.startup()])
			}
		}
		r.probeStopped(t, path, failed, prior, retryGuard)
	})
}

// All confirmed inputs preceding the failure had successful outcomes.
// Only adapter requests carry Sent, even across a shift (ADR 0027 §4).
func (r *logIORun) commitsIO(t *testing.T, entries []journal.Entry) []journal.Committed {
	plan := &conclusionPlan{steps: make([]conclusionStep, len(r.applied))}
	run := conclusionRun{rec: r.rec, conclusionProbe: &conclusionProbe{plan: plan}}
	groups := run.lookups(t, entries)
	for i, c := range groups {
		var sent uint64
		if i >= r.startup() && i < len(r.inputs)-1 {
			sent = uint64(i + 1)
		}
		if c.Sent != sent {
			t.Fatalf("Sent for %s = %d, want %d", c.Input.ID, c.Sent, sent)
		}
	}
	return groups
}

func (r *logIORun) nextIO(t *testing.T) event.Envelope {
	in := r.next(t)
	in.Sequence = uint64(r.failed + 1)
	startCheck(t, in.Validate())
	startCheck(t, servingIdentity(r.comp).check(in))
	return in
}

// Probe the recorder and the writer independently. The recorder's
// latch must not mask a writer that accepts a retry (ADR 0027 §§2–5).
func (r *logIORun) probeStopped(t *testing.T, path string, failed *journal.LogFailedError, prior []journal.Committed, retryGuard func()) {
	target, next := r.applied[r.failed-1], r.nextIO(t)
	start := slices.IndexFunc(r.want, func(e journal.Entry) bool { return e.Kind == journal.KindInput && e.Envelope.ID == target.ID })
	confirmed := r.want[:start]
	before := r.commitsIO(t, confirmed)
	if !reflect.DeepEqual(before[:len(prior)], prior) {
		t.Fatal("earlier commits changed")
	}
	raw, hash := readFile(t, r.o.logPath), r.log.FinalRecordHash()
	check := func() {
		t.Helper()
		cursor := uint64(r.failed + 1)
		if path == "recorder" {
			cursor--
		}
		if n, ok := r.engine.Next(); !ok || n != cursor {
			t.Fatalf("cursor %d, want %d", n, cursor)
		}
		r.checkCounts(t, "latched failure", r.countsIO())
		if !r.rec.Failed() || r.log.FinalRecordHash() != hash || !bytes.Equal(readFile(t, r.o.logPath), raw) || !reflect.DeepEqual(before, r.commitsIO(t, confirmed)) {
			t.Fatal("latched failure changed evidence or earlier credit")
		}
		compareStartEntries(t, r.rec.Entries(), r.want)
		for _, in := range append(slices.Clone(r.applied[r.failed-1:]), next) {
			if _, ok := r.rec.Committed(in.ID); ok {
				t.Fatalf("lookup credited failed or skipped input %s", in.ID)
			}
		}
	}
	check()
	if retryGuard != nil {
		retryGuard()
		check()
	}
	r.rec.NoteSent(target.ID, r.last().Sequence)
	check()
	for _, in := range []event.Envelope{target, next} {
		out, err := r.rec.Apply(t.Context(), in)
		var d *journal.DurabilityError
		if out != nil || !errors.As(err, &d) || d.Input != in.ID || !errors.Is(r.exit, d.Err) || r.failure(t, d.Err, false, 0) != failed {
			t.Fatalf("recorder retry %s lost original failure: %v", in.ID, err)
		}
		check()
	}
	if err := r.log.Append(r.want[start:]); !sameConclusionError(err, failed) {
		t.Fatalf("Append after failure = %v, want original LogFailedError", err)
	}
	check()
	if err := r.log.MarkStopped(); !sameConclusionError(err, failed) {
		t.Fatalf("MarkStopped after failure = %v, want original LogFailedError", err)
	}
	check()
	r.checkDelivery(t, r.failed-1)
}

// Check both the in-memory delivery indexes and the evidence visible
// after the engine exits (ADR 0027, re-delivery on request).
func (r *logIORun) checkDelivery(t *testing.T, through int) {
	if r.transfers == 0 {
		return
	}
	op, flex := deliveredInputs{}, deliveredInputs{}
	settled := map[string]bool{}
	hashes := map[string]settledBytes{}
	var notes, reports []string
	for i, k := range r.ops {
		name := k.FileName()
		raw := readFile(t, filepath.Join(r.o.operatorDir, name))
		if !bytes.Equal(raw, k.Encode()) {
			t.Fatalf("source %s changed", name)
		}
		if i+3 > through {
			if r.inbox != nil && len(notes) == 0 {
				pendingOperatorStaysPending(t, r.inbox, name, k.ID)
			}
			continue
		}
		settled[name] = true
		hashes[name] = settledBytes{hash: fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), size: int64(len(raw))}
		notes = append(notes, name+deliveredSuffix)
		if got := string(readFile(t, noteFor(r.o.operatorDir, name, deliveredSuffix))); got != fmt.Sprintf("delivered: it is journalled at sequence %d\n", i+3) {
			t.Fatalf("delivery note for %s: %s", name, got)
		}
	}
	files, err := os.ReadDir(operatorNotesDir(r.o.operatorDir))
	startCheck(t, err)
	var names []string
	for _, file := range files {
		names = append(names, file.Name())
	}
	if !slices.Equal(names, notes) {
		t.Fatalf("operator notes %v, want %v", names, notes)
	}
	if string(readFile(t, r.o.cashLedger)) != r.transfersRaw {
		t.Fatal("ledger changed")
	}
	for _, in := range r.applied[2:min(through, len(r.applied)-1)] {
		dest, kind := flex, "Flex"
		if in.Source == operator.Source {
			dest, kind = op, "operator"
		}
		dest[in.ID] = loggedInput{input: in, log: filepath.Base(r.o.logPath)}
		reports = append(reports, fmt.Sprintf("engine: recorded %s input %s at sequence %d", kind, in.ID, in.Sequence))
	}
	var got []string
	for line := range strings.SplitSeq(r.output.String(), "\n") {
		if strings.HasPrefix(line, "engine: recorded ") || strings.Contains(line, "refused Flex input") || strings.Contains(line, "refused operator") {
			got = append(got, line)
		}
	}
	if !slices.Equal(got, reports) {
		t.Fatalf("progress %v, want %v", got, reports)
	}
	if r.inbox != nil {
		if !reflect.DeepEqual(r.inbox.settled, settled) || !reflect.DeepEqual(r.inbox.hashes, hashes) || !reflect.DeepEqual(r.inbox.delivered, op) {
			t.Fatalf("wrong operator settlement through %d", through)
		}
		if !reflect.DeepEqual(r.ledger.delivered, flex) {
			t.Fatalf("wrong Flex delivery credit through %d: got %d, want %d", through, len(r.ledger.delivered), len(flex))
		}
	}
}

// Join the run before reading the probe slices or restoring the registry.
// Only atomic counts are sampled at the first reply byte (ADR 0027 §4).
func (r *logIORun) socketIO(t *testing.T) {
	original, oldSink := liveStrategies, durableLogSink
	liveStrategies = slices.Clone(original)
	for i, s := range original {
		if s.id != r.cfg.StrategyID {
			continue
		}
		liveStrategies[i].compose = func(path string, raw []byte, build string, at time.Time) (composition, error) {
			c, err := s.compose(path, raw, build, at)
			if err == nil {
				c.handler, err = r.handler(c, r.enabled)
				c.newRecorder = testRecorderConstructor(r.enabled)
			}
			return c, err
		}
	}
	durableLogSink = func(f *os.File) journal.SyncWriter { r.disk.file.SyncWriter = oldSink(f); return &r.disk }
	done := make(chan struct{})
	ended := make(chan error, 1)
	t.Cleanup(func() {
		if !joinConclusion(done, testWaitBound(t), func() { liveStrategies, durableLogSink = original, oldSink }) {
			t.Fatal("engine cleanup timed out, shared globals left installed")
		}
	})
	var atReturn logIOCounts
	stop := startEngineInvocation(t, func(ctx context.Context, out io.Writer) error {
		defer close(done)
		err := run(ctx, r.o, io.MultiWriter(&r.output, out))
		atReturn = r.countsIO()
		ended <- err
		return err
	})
	conn, err := net.DialTimeout("unix", r.o.socketPath, testWaitBound(t))
	startCheck(t, err)
	defer func() { _ = conn.Close() }()
	startCheck(t, conn.SetDeadline(time.Now().Add(testWaitBound(t))))
	reader := bufio.NewReader(conn)
	for _, in := range r.inputs[r.startup():] {
		target := in.ID == r.last().ID
		if target {
			r.beforeIO(t)
		}
		_, err = conn.Write(append(wireBytes(t, in), '\n'))
		startCheck(t, err)
		_, err = reader.Peek(1)
		counts := r.countsIO()
		startCheck(t, err)
		if target {
			r.checkCounts(t, "first error byte", counts)
		} else {
			fsFlushed(t, "setup reply", counts.fsCounts, in.Sequence)
		}
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		if target {
			r.frame = line
			break
		}
		var response transport.Response
		startCheck(t, event.DecodeStrict(line, &response))
		if response.Error != nil || response.Envelope == nil || response.Envelope.Sequence != in.Sequence || response.Envelope.CausationID != in.ID {
			t.Fatalf("setup reply to %s: %s", in.ID, line)
		}
	}
	_, _ = conn.Write(append(wireBytes(t, r.nextIO(t)), '\n'))
	if b, err := reader.ReadByte(); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("after failure got byte %x, error %v, want EOF or reset", b, err)
	}
	r.exit = awaitRunEnd(t, ended)
	if r.exit == nil || !sameConclusionError(stop(), r.exit) {
		t.Fatal("run did not exit with its own failure")
	}
	r.checkCounts(t, "run return", atReturn)
	r.journal = readFile(t, r.o.outPath)
	r.evidence(t)
	progress := r.progress
	if r.applied[r.failed-1].ID == r.last().ID {
		progress = 0
	}
	_ = r.failure(t, r.exit, true, progress)
	var failed *recordingFailed
	if !errors.As(r.exit, &failed) {
		t.Fatal("missing guard diagnostic")
	}
	// No envelope on failure. Only confirmed progress adds a sequence
	// (ADR 0027 §4). Keep these tags independent of the transport.
	var want struct {
		Error struct {
			Code        string `json:"code"`
			Message     string `json:"message"`
			CausationID string `json:"causation_id"`
			Sequence    uint64 `json:"sequence,omitempty"`
		} `json:"error"`
	}
	want.Error.Code = transport.CodeDeciderFailed
	want.Error.Message = failed.Error()
	want.Error.CausationID = r.last().ID
	want.Error.Sequence = r.progress
	frame := append(startJSON(t, want), '\n')
	if !bytes.Equal(r.frame, frame) {
		t.Fatalf("wrong error frame %q, want %q", r.frame, frame)
	}
}
