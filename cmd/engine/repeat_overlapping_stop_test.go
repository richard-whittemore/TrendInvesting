package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// Hold the refused group's single write after any operator commit.
// The test chooses how many input bytes survive (ADR 0027 §§4–5).
type blockedRepeatLog struct {
	failingRecordingLog
	entered chan []byte
	release chan int
	fault   error
}

func (d *blockedRepeatLog) Write(p []byte) (int, error) {
	if !d.fail || d.passes > 0 {
		return d.memoryLog.Write(p)
	}
	d.entered <- bytes.Clone(p)
	n := <-d.release
	_, _ = d.memoryLog.Write(p[:n])
	return n, d.fault
}

// The duplicate frame decides the stop even when the repeated payload's
// refusal then fails to record. Only the end-of-run journal holds the
// whole group (docs/manual/engine.md, "An input that repeats a key" and
// "What can go wrong, and what the program does then", ADR 0027 §§4–5).
func TestRepeatOverlappingStop(t *testing.T) {
	for _, loss := range []string{"operator-first-torn-input", "zero-write"} {
		for _, timing := range []string{"no-deadline", "abandoned"} {
			t.Run(loss+"/"+timing, func(t *testing.T) {
				overlapRepeat(t, loss == "operator-first-torn-input", timing == "abandoned")
			})
		}
	}
}

func overlapRepeat(t *testing.T, operatorFirst, abandoned bool) {
	c := fsOpen(t, firstFixture(t, "momentum", "empty"))
	at := time.Date(2025, 2, 3, 15, 1, 0, 0, time.UTC)
	clean, in, cause := (repeatFault{}).snapshot(t, c, at)
	comp := c.comp
	startCheck(t, armApproval(comp.handler, &c.approval))
	disk := &blockedRepeatLog{entered: make(chan []byte, 1), release: make(chan int, 1), fault: errors.New("write failed")}
	log, err := journal.CreateLog(disk, logHeader(comp))
	startCheck(t, err)
	rec := testRecorder(t, false, comp.handler, log)
	forward := &ambForward{Recorder: rec}
	engine, err := replay.New(forward)
	startCheck(t, err)
	for _, opening := range c.inputs {
		_, err = engine.Apply(t.Context(), opening)
		startCheck(t, err)
	}
	inbox := directInbox(t, rec, comp.configurationHash)
	inbox.strategyVersion = comp.strategyVersion
	recorded := in
	if operatorFirst {
		op := writeKillSwitch(t, inbox.dir, c.cfg.AccountID, at.Add(-time.Minute), true)
		c.inputs = append(c.inputs, op.Envelope(in.Sequence, comp.strategyVersion, comp.configurationHash))
		recorded.Sequence++
		disk.passes = 1
	}
	prior, _ := c.control(t, c.inputs)
	prior.Stopped = false // the failed run has no clean stop marker
	c.inputs = append(c.inputs, recorded)
	a := &ambCase{fsCase: c, clean: clean, cause: cause}
	expected := encodingCase{ambCase: a, prefix: prior.Entries}
	held := expected.entries(t, false)

	run, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	guard := &wireGuard{identity: servingIdentity(comp), stop: stop}
	decide := newDecider(guard, engine, rec, comp.strategyVersion, comp.configurationHash, inbox)
	disk.fail = true
	defer close(disk.release)
	reader := sendOverlappingRepeat(t, guard, decide, in, abandoned)
	before, tail := disk.awaitWrite(t, prior, held, operatorFirst)
	if abandoned {
		shutdownFrame(t, reader, transport.CodeTimeout, "transport: decision abandoned: context deadline exceeded", in.ID)
	}
	first := stopDuringRepeat(t, guard, run)
	disk.release <- len(tail)
	if !abandoned {
		// Only the earlier operator commit can confirm a sequence in
		// the recording-failure reply (ADR 0027 §§4–5, docs/manual/engine.md).
		durability := &journal.DurabilityError{Input: in.ID, Err: &journal.LogFailedError{Err: fmt.Errorf("write: %w", disk.fault)}}
		message := "engine: recording failed, so the run stops; recover the log to see where it ends: " + durability.Error() + "; " + a.reason()
		refusal := &transport.ProtocolError{Code: transport.CodeDeciderFailed, Message: message, CausationID: in.ID}
		if operatorFirst {
			refusal.Sequence = in.Sequence
		}
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		if want := append(startJSON(t, transport.Response{Error: refusal}), '\n'); !bytes.Equal(line, want) {
			t.Fatalf("got %s, want %s", line, want)
		}
	}
	guard.close()

	var recording *recordingFailed
	var durability *journal.DurabilityError
	var refused *event.ProcessingFailedError
	if !rec.Failed() || len(forward.out) != 0 || !errors.As(forward.err, &durability) ||
		durability.Input != in.ID || !errors.Is(durability, disk.fault) ||
		!errors.As(forward.err, &refused) || !refused.Refused || refused.Error() != a.reason() {
		t.Fatalf("recorder released %d decisions, error = %v, want failed write and stopping refusal", len(forward.out), forward.err)
	}
	if _, ok := rec.Committed(in.ID); ok {
		t.Fatal("recorder committed the failed refusal")
	}
	final := guard.runFailure()
	if !sameStop(guard.failure(), first) || !sameStop(context.Cause(run), first) || !errors.Is(final, first) ||
		!strings.HasPrefix(final.Error(), first.Error()+"\n") || !errors.As(final, &recording) ||
		!errors.Is(recording, durability) || !errors.Is(recording, refused) {
		t.Fatalf("stop = %v, run = %v, want first cause followed by the failed recording", guard.failure(), final)
	}
	saysOnlyRecordingFailed(t, "late failure", recording)
	clean.ID, clean.Sequence = "broker:later", recorded.Sequence+1
	for _, later := range []event.Envelope{clean, in} {
		reply, err := decide(t.Context(), later)
		if !sameStop(err, first) || !reflect.DeepEqual(reply, event.Envelope{}) {
			t.Fatalf("later %s returned %q, %v, want only the first stop", later.ID, reply.ID, err)
		}
	}
	if next, ok := engine.Next(); !ok || next != clean.Sequence {
		t.Fatalf("later decision moved the cursor to %d, want %d", next, clean.Sequence)
	}
	if operatorFirst {
		prior.Torn = &journal.TornTail{Offset: int64(len(before)), Length: int64(len(tail))}
	}
	if !bytes.Equal(disk.Bytes(), append(before, tail...)) {
		t.Fatal("surviving bytes differ from the previous commit and specified fragment")
	}
	got, err := journal.RecoverLog(bytes.NewReader(disk.Bytes()))
	startCheck(t, err)
	if !reflect.DeepEqual(got, prior) || logHoldsInput(got, in.ID) || len(journal.Refusals(got.Entries)) != 0 {
		t.Fatalf("recovered %s tail %+v, want previous commit %s tail %+v without refusal", got.FinalRecordHash, got.Torn, prior.FinalRecordHash, prior.Torn)
	}
	compareStartEntries(t, rec.Entries(), held)
	header, err := rec.Header(comp.configurationHash, comp.strategyVersion)
	startCheck(t, err)
	var written bytes.Buffer
	startCheck(t, rec.WriteJournal(&written, header))
	ambRaw(t, prior.Header, held, written.Bytes(), false, event.KeyFinding{})
}

// Keep the test socket open independently of the run's cancellation so
// the injected hook cannot cancel the decision or race its reply. A real
// connection processes frames serially (ADR 0014, ADR 0025 point 3).
func sendOverlappingRepeat(t *testing.T, guard *wireGuard, decide transport.Decider, in event.Envelope, abandoned bool) *bufio.Reader {
	t.Helper()
	bound := testWaitBound(t)
	var timeout time.Duration
	if abandoned {
		timeout = min(time.Second, bound/3)
	}
	socket := filepath.Join(shortSocketDir(t), "e.sock")
	server, err := transport.Listen(socket, decide, guard.serverConfig(timeout))
	startCheck(t, err)
	served := make(chan error, 1)
	go func() { served <- server.Serve() }()
	t.Cleanup(func() {
		startCheck(t, server.Close())
		startCheck(t, awaitRunEnd(t, served))
	})
	conn, err := net.DialTimeout("unix", socket, bound)
	startCheck(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	startCheck(t, conn.SetDeadline(time.Now().Add(bound)))
	_, err = conn.Write(append(wireBytes(t, in), '\n'))
	startCheck(t, err)
	return bufio.NewReader(conn)
}

// Check the committed prefix and the attempted group independently of
// recovery. Even a fragment is checked for repeats, so the torn write
// ends before the second key (ADR 0027, "How it is read").
func (disk *blockedRepeatLog) awaitWrite(t *testing.T, prior journal.Recovery, held []journal.Entry, torn bool) (before, tail []byte) {
	t.Helper()
	var attempted []byte
	select {
	case attempted = <-disk.entered:
	case <-time.After(testWaitBound(t)):
		t.Fatal("refusal never reached the log write")
	}
	before = bytes.Clone(disk.Bytes())
	ambRaw(t, prior.Header, prior.Entries, before, true, event.KeyFinding{})
	ambRaw(t, prior.Header, held, bytes.Join([][]byte{before, attempted}, nil), true, event.KeyFinding{})
	if torn {
		first := []byte(`"quantity":1,`)
		prefix, _, ok := bytes.Cut(attempted, first)
		if !ok || bytes.Contains(prefix, []byte("\n")) {
			t.Fatal("missing first quantity in the input line")
		}
		tail = attempted[:len(prefix)+len(first)]
	}
	return before, tail
}

// A duplicate-frame refusal must stop the run without waiting for the
// decision holding the guard (ADR 0014, ADR 0025 point 3).
func stopDuringRepeat(t *testing.T, guard *wireGuard, run context.Context) error {
	t.Helper()
	duplicate := errors.New(duplicateFrameReason)
	replied := make(chan struct{})
	go func() {
		guard.serverConfig(0).AfterReply(duplicate)
		close(replied)
	}()
	select {
	case <-replied:
	case <-time.After(testWaitBound(t)):
		t.Fatal("duplicate-frame hook waited for the blocked write")
	}
	first := guard.failure()
	if !sameStop(context.Cause(run), first) || !errors.Is(first, errRefusedDuringDecision) || !errors.Is(first, duplicate) {
		t.Fatalf("stop while blocked = %v, want the overlapping duplicate-frame refusal", first)
	}
	return first
}

// sameStop reports whether got is the run's first stopping cause itself,
// not a later cause that merely wraps it (ADR 0027).
func sameStop(got, first error) bool {
	return errors.Is(got, first) && got.Error() == first.Error()
}
