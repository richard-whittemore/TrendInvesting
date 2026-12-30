package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

const duplicateFrameReason = "duplicate top-level JSON key"

type shutdownProbe struct {
	*fsProbe
	target chan context.Context
}

func (p shutdownProbe) Apply(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
	if in.ID == p.c.target().ID && p.applies.Load() == 2 {
		p.target <- ctx
	}
	return p.fsProbe.Apply(ctx, in)
}

type syncEntry struct {
	deadline         time.Time
	live             bool
	offered, written []byte
	result           logIOReturn
}

type shutdownRun struct {
	*fsRun
	c                 *ambCase
	enabled           bool
	abandoned         bool
	fault, syncResult error
	want              []journal.Entry
	o                 options
	bound             time.Duration
	target            chan context.Context
	entered           chan syncEntry
	release           chan struct{}
	ended             chan error
	attempts          atomic.Int64
	offered           [][]byte
	returns           []logIOReturn
	boundaryErr       error
	mu                sync.Mutex
	events            []string
	report            bytes.Buffer
	snapshot          []byte
	reportErr         error
	atReturn          fsCounts
}

func newShutdownRun(t *testing.T, c *ambCase, enabled bool, want []journal.Entry, variant string) *shutdownRun {
	o := c.isolated(t)
	bound := testWaitBound(t)
	o.decisionTimeout = bound / 2
	var fault error
	if variant == "abandoned_failure" {
		fault = errors.New("synthetic broker snapshot flush failure")
	}
	abandoned := variant != "held"
	if abandoned {
		o.decisionTimeout = min(time.Second, bound/3)
	}
	return &shutdownRun{fault: fault, abandoned: abandoned, fsRun: c.newRun(t), c: c, enabled: enabled, want: want, o: o, bound: bound,
		target: make(chan context.Context, 1), entered: make(chan syncEntry, 1), release: make(chan struct{}), ended: make(chan error, 1)}
}

func (r *shutdownRun) Write(b []byte) (int, error) {
	r.offered = append(r.offered, bytes.Clone(b))
	n, err := r.sink.Write(b)
	r.returns = append(r.returns, logIOReturn{n, err})
	return n, err
}

// Hold the fourth Sync after its complete Write. The probe forwards the
// real Apply deadline, independent of the client's clock (ADR 0027 §4).
func (r *shutdownRun) Sync() error {
	if r.attempts.Add(1) != 4 {
		return r.sink.Sync()
	}
	var ctx context.Context
	select {
	case ctx = <-r.target:
	default:
		return errors.New("target Sync without target Apply")
	}
	if len(r.returns) != 4 {
		return fmt.Errorf("target Sync after %d Writes", len(r.returns))
	}
	deadline, ok := ctx.Deadline()
	r.entered <- syncEntry{deadline, ok && deadline.After(time.Now()) && ctx.Err() == nil,
		bytes.Clone(r.offered[3]), bytes.Clone(r.sink.writes[3]), r.returns[3]}
	select {
	case <-r.release:
	case <-time.After(r.bound):
		return errors.New("target Sync was never released")
	}
	err := r.fault
	if err == nil {
		err = r.sink.Sync()
	} else {
		// The full Write remains visible, but only earlier groups
		// completed a real flush (ADR 0027 §§4–5).
		r.sink.calls = append(r.sink.calls, "sync")
	}
	r.syncResult = err
	r.boundaryErr = r.noJournal()
	r.mu.Lock()
	r.events = append(r.events, "sync")
	r.mu.Unlock()
	return err
}

func (r *shutdownRun) noJournal() error {
	if _, err := os.Lstat(r.o.outPath); err == nil {
		return errors.New("journal appeared before Sync returned")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check for installed journal: %w", err)
	}
	entries, err := os.ReadDir(filepath.Dir(r.o.outPath))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".journal-") && strings.HasSuffix(e.Name(), ".partial") {
			return fmt.Errorf("early journal %s", e.Name())
		}
	}
	return nil
}

type shutdownOutput struct {
	r     *shutdownRun
	out   io.Writer
	ready bool
}

// The first byte after readiness observes the installed journal. It
// cannot date the link itself (ADR 0017, ADR 0027 §4).
func (w *shutdownOutput) Write(b []byte) (int, error) {
	r := w.r
	if !w.ready {
		w.ready = bytes.Contains(b, []byte("\n"))
		return w.out.Write(b)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.report.Len() == 0 && len(b) > 0 {
		r.events = append(r.events, "report")
		r.snapshot, r.reportErr = os.ReadFile(r.o.outPath)
	}
	n, err := w.out.Write(b)
	r.report.Write(b[:n])
	if bytes.Contains(b[:n], []byte("\n")) {
		r.events = append(r.events, "reported")
	}
	return n, err
}

func (r *shutdownRun) install(t *testing.T, done <-chan struct{}) func() {
	original, oldSink := liveStrategies, durableLogSink
	stillRunning := false
	join := sync.OnceFunc(func() {
		stillRunning = !joinConclusion(done, r.bound, func() { liveStrategies, durableLogSink = original, oldSink })
	})
	// Fail outside the OnceFunc, which would turn t.Fatal into a panic.
	restore := func() {
		t.Helper()
		join()
		if stillRunning {
			stillRunning = false // report once: the cleanup calls restore again
			t.Fatal("engine still running, shared globals left installed")
		}
	}
	t.Cleanup(restore)
	liveStrategies = slices.Clone(original)
	for i, s := range original {
		if s.id != r.c.cfg.StrategyID {
			continue
		}
		liveStrategies[i].compose = func(path string, raw []byte, build string, at time.Time) (composition, error) {
			c, err := s.compose(path, raw, build, at)
			if err != nil {
				return c, err
			}
			if _, ok := c.handler.(journal.AccountStateWriter); ok {
				return c, errors.New("installed handler opted in")
			}
			r.probe.Handler = c.handler.(*targetweight.Handler)
			p := shutdownProbe{&r.probe, r.target}
			c.handler = p
			c.newRecorder = testRecorderConstructor(r.enabled)
			if r.enabled {
				c.handler = targetweight.WithAccountState(p, p.build)
			}
			if _, ok := c.handler.(journal.AccountStateWriter); ok != r.enabled {
				return c, errors.New("wrong recorder opt-in")
			}
			return c, nil
		}
	}
	durableLogSink = func(f *os.File) journal.SyncWriter { r.sink.SyncWriter = oldSink(f); return r }
	return restore
}

func (r *shutdownRun) pending(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.ended:
		t.Fatalf("run returned with Sync held: %v", err)
	default:
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if (!r.abandoned && len(r.events) != 0) || (r.abandoned && !slices.Equal(r.events, []string{"parked"})) {
		t.Fatalf("early shutdown with Sync held: %v", r.events)
	}
	startCheck(t, r.noJournal())
}

func (r *shutdownRun) serve(t *testing.T, frame []byte, later event.Envelope) {
	done := make(chan struct{})
	restore := r.install(t, done)
	runID := make(chan goroutineIDResult, 1)
	stop := startEngineInvocation(t, func(ctx context.Context, out io.Writer) error {
		defer close(done)
		output := &shutdownOutput{r: r, out: out}
		runID <- goroutineID()
		err := run(ctx, r.o, output)
		r.mu.Lock()
		r.atReturn = r.counts()
		r.events = append(r.events, "return")
		r.mu.Unlock()
		r.ended <- err
		return err
	})
	release := sync.OnceFunc(func() { close(r.release) })
	t.Cleanup(release)
	conn, err := net.DialTimeout("unix", r.o.socketPath, r.bound)
	startCheck(t, err)
	defer func() { _ = conn.Close() }()
	defer release()
	deadline := time.Now().Add(r.bound)
	startCheck(t, conn.SetDeadline(deadline))
	reader := bufio.NewReader(conn)
	send := func(b []byte) {
		t.Helper()
		_, err := conn.Write(append(b, '\n'))
		startCheck(t, err)
	}
	send(wireBytes(t, r.c.inputs[1]))
	line, err := reader.ReadBytes('\n')
	startCheck(t, err)
	if !bytes.Equal(line, expectedFrame(t, r.c.inputs[1], 2, nil, "")) {
		t.Fatalf("book response %s", line)
	}
	r.prefix(t)
	send(frame)
	entry := r.awaitSync(t)
	if r.abandoned {
		r.frame = shutdownFrame(t, reader, transport.CodeTimeout, "transport: decision abandoned: context deadline exceeded", "broker:amb")
		send([]byte(`{"id":"a","id":"b"}`))
		r.frame = append(r.frame, shutdownFrame(t, reader, transport.CodeInvalidFrame, duplicateFrameReason, "")...)
	} else {
		r.withinDeadline(t, conn, reader, entry.deadline, deadline, release)
	}

	_, _ = conn.Write(append(wireBytes(t, later), '\n'))
	if b, err := reader.ReadByte(); err == nil || !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("after stop got %x, %v, want EOF or reset", b, err)
	}
	if r.abandoned {
		// Only the run goroutine waiting on its own guard proves shutdown
		// reached the recorder barrier (ADR 0027 §4, ADR 0030 §1).
		awaitBlockedOnMutex(t, awaitGoroutineID(t, runID), "(*wireGuard).close")
		r.mu.Lock()
		r.events = append(r.events, "parked")
		r.mu.Unlock()
		r.pending(t)
		release()
	}
	r.exit = awaitRunEnd(t, r.ended)
	_ = stop()
	restore()
}

func (r *shutdownRun) awaitSync(t *testing.T) syncEntry {
	t.Helper()
	var entry syncEntry
	select {
	case entry = <-r.entered:
	case err := <-r.ended:
		t.Fatalf("run ended before Sync: %v", err)
	case <-time.After(r.bound):
		t.Fatal("target Sync never entered")
	}
	if !entry.live || entry.result.err != nil || entry.result.n != len(entry.offered) || !bytes.Equal(entry.offered, entry.written) ||
		r.sink.written.Load() != 4 || r.sink.synced.Load() != 3 || r.attempts.Load() != 4 {
		t.Fatalf("target did not enter Sync with a live deadline and a full Write: %+v", entry.result)
	}
	ambRaw(t, logHeader(r.c.comp), r.want, bytes.Join([][]byte{r.prior, entry.written}, nil), true, r.c.a.finding)
	return entry
}

func (r *shutdownRun) withinDeadline(t *testing.T, conn net.Conn, reader *bufio.Reader, decision, deadline time.Time, release func()) {
	t.Helper()
	r.pending(t)
	startCheck(t, conn.SetReadDeadline(time.Now().Add(30*time.Millisecond)))
	b, err := reader.Peek(1)
	if len(b) != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("premature response while Sync held: %x, %v", b, err)
	}
	startCheck(t, conn.SetReadDeadline(deadline))
	r.pending(t)
	if time.Until(decision) < r.o.decisionTimeout/2 {
		t.Fatal("too little decision budget to release Sync")
	}
	release()
	_, err = reader.Peek(1)
	first := r.counts()
	startCheck(t, err)
	fsFlushed(t, "first refusal byte", first, 3)
	r.frame = shutdownFrame(t, reader, transport.CodeDeciderFailed, shutdownReason, "broker:amb")
}

func shutdownFrame(t *testing.T, reader *bufio.Reader, code, message, id string) []byte {
	t.Helper()
	line, err := reader.ReadBytes('\n')
	startCheck(t, err)
	want := transport.Response{Error: &transport.ProtocolError{Code: code, Message: message, CausationID: id}}
	if !bytes.Equal(line, append(startJSON(t, want), '\n')) {
		t.Fatalf("got %s, want only %v", line, want.Error)
	}
	return line
}
