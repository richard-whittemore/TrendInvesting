package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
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

// stubEnvelope is a minimal, individually-valid event.Envelope for a test
// handler to hand back as one of "the decisions" — its exact content is
// never inspected by newDecider, only carried through.
func stubEnvelope(id string) event.Envelope {
	payload := []byte(`{}`)
	return event.Envelope{
		ID:                id,
		Type:              "stub.decision",
		SchemaVersion:     1,
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		EventTime:         time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		RecordedAt:        time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Sequence:          1,
		Source:            "stub",
		StrategyVersion:   "stub/1.0.0+test",
		ConfigurationHash: "sha256:stub",
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}
}

func stubInput(t *testing.T, id string) event.Envelope {
	t.Helper()
	payload := []byte(`{}`)
	return event.Envelope{
		ID:                id,
		Type:              "stub.input",
		SchemaVersion:     1,
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		EventTime:         time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		RecordedAt:        time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		Sequence:          1,
		Source:            "test-client",
		StrategyVersion:   "stub/1.0.0+test",
		ConfigurationHash: "sha256:stub",
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}
}

// stubInputAt is stubInput with an explicit Sequence, for tests that must
// control contiguity (replay.Engine.Apply's own check) directly.
func stubInputAt(t *testing.T, id string, sequence uint64) event.Envelope {
	t.Helper()
	input := stubInput(t, id)
	input.Sequence = sequence
	return input
}

// newTestWiring composes handler exactly as run composes the real reducer —
// journal.Recorder, then the one *replay.Engine that persists its
// contiguity cursor across every call — plus a fresh *wireGuard, so a test
// can drive newDecider without repeating that composition inline.
func newTestWiring(t *testing.T, handler replay.Handler) (*wireGuard, *replay.Engine, *journal.Recorder) {
	t.Helper()
	recorder := journal.NewRecorder(handler)
	engine, err := replay.New(recorder)
	if err != nil {
		t.Fatalf("replay.New: %v", err)
	}
	return &wireGuard{}, engine, recorder
}

// TestNewDeciderBundlesEveryDecisionIntoOneEnvelope is decision 1's own
// test: a handler emitting several decisions for one input must have every
// one of them reach the wire, in order, inside the single envelope
// transport.Decider's contract allows — none of them picked as "the"
// decision, none summarised, none dropped.
func TestNewDeciderBundlesEveryDecisionIntoOneEnvelope(t *testing.T) {
	want := []event.Envelope{stubEnvelope("a"), stubEnvelope("b"), stubEnvelope("c")}
	handler := replay.HandlerFunc(func(_ context.Context, _ event.Envelope) ([]event.Envelope, error) {
		return want, nil
	})
	guard, engine, recorder := newTestWiring(t, handler)
	decide := newDecider(guard, engine, recorder, "stub/1.0.0+test", "sha256:stub", nil)

	input := stubInput(t, "input-1")
	reply, err := decide(context.Background(), input)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if reply.Type != decisionsEventType {
		t.Fatalf("reply type = %q, want %q", reply.Type, decisionsEventType)
	}
	if reply.CausationID != input.ID {
		t.Fatalf("reply causation id = %q, want %q", reply.CausationID, input.ID)
	}

	var payload decisionsPayload
	if err := json.Unmarshal(reply.Payload, &payload); err != nil {
		t.Fatalf("decode reply payload: %v", err)
	}
	if len(payload.Decisions) != len(want) {
		t.Fatalf("got %d decisions, want %d", len(payload.Decisions), len(want))
	}
	for i, decision := range payload.Decisions {
		if decision.ID != want[i].ID {
			t.Errorf("decision %d id = %q, want %q", i, decision.ID, want[i].ID)
		}
		// Stamped by replay.Engine.Apply now that decision 1 routes through
		// it (not the raw, unstamped values journal.Recorder.Apply alone
		// would have returned): CausationID is the wire's own proof of this,
		// checked exactly the way transport.Client.exchange checks a reply.
		if decision.CausationID != input.ID {
			t.Errorf("decision %d causation id = %q, want %q", i, decision.CausationID, input.ID)
		}
		if decision.Sequence == 0 {
			t.Errorf("decision %d sequence = 0, want it stamped", i)
		}
	}
}

// TestNewDeciderWritesAnEmptyArrayNeverNullForZeroDecisions is decision 1's
// wire-format half: json.Marshal of a nil Go slice writes `null`, and
// decisionsPayload's own doc comment states why that must never reach the
// wire — a Python consumer treats `null` and `[]` as different values, even
// though both decode to a zero-length Go slice, which is why this asserts
// the literal wire bytes rather than a decoded length.
func TestNewDeciderWritesAnEmptyArrayNeverNullForZeroDecisions(t *testing.T) {
	handler := replay.HandlerFunc(func(_ context.Context, _ event.Envelope) ([]event.Envelope, error) {
		return nil, nil
	})
	guard, engine, recorder := newTestWiring(t, handler)
	decide := newDecider(guard, engine, recorder, "stub/1.0.0+test", "sha256:stub", nil)

	reply, err := decide(context.Background(), stubInput(t, "input-1"))
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if !strings.Contains(string(reply.Payload), `"decisions":[]`) {
		t.Fatalf("payload = %s, want the literal bytes %q, not null", reply.Payload, `"decisions":[]`)
	}

	var payload decisionsPayload
	if err := json.Unmarshal(reply.Payload, &payload); err != nil {
		t.Fatalf("decode reply payload: %v", err)
	}
	if len(payload.Decisions) != 0 {
		t.Fatalf("got %d decisions, want 0", len(payload.Decisions))
	}
}

// TestNewDeciderFailsClosedOnAReducerError is "an envelope the reducer
// rejects returns a protocol error, never a fabricated decision", exercised
// directly against the Decider this command builds: a handler error must
// reach the caller as an error, with the returned envelope left at its zero
// value, never populated with a guessed or partial decision.
func TestNewDeciderFailsClosedOnAReducerError(t *testing.T) {
	wantErr := errors.New("risk controller is not ready")
	handler := replay.HandlerFunc(func(_ context.Context, _ event.Envelope) ([]event.Envelope, error) {
		return nil, wantErr
	})
	guard, engine, recorder := newTestWiring(t, handler)
	decide := newDecider(guard, engine, recorder, "stub/1.0.0+test", "sha256:stub", nil)

	reply, err := decide(context.Background(), stubInput(t, "input-1"))
	if !errors.Is(err, wantErr) {
		t.Fatalf("decide error = %v, want it to wrap %v", err, wantErr)
	}
	if reply.ID != "" || reply.Type != "" || reply.Payload != nil {
		t.Fatalf("decide returned a non-empty envelope alongside an error: %+v", reply)
	}
}

// TestNewDeciderRejectsADuplicatedInput and
// TestNewDeciderRejectsAGappedInput are the routing this composition added
// specifically because journal.Recorder.Apply performs no contiguity check
// of its own (decision 1's "continued" section, decider.go): calling it
// directly, as an earlier version of this command did, let a duplicated or
// gapped Sequence reach the reducer and be journalled as though the input
// stream were well-formed. Routing through replay.Engine (engine, below) is
// what closes it, and both tests confirm the journal is still replayable
// afterwards: the refused input was never recorded at all, so there is
// nothing in it for a later replay to disagree with.
func TestNewDeciderRejectsADuplicatedInput(t *testing.T) {
	handler := replay.HandlerFunc(func(_ context.Context, _ event.Envelope) ([]event.Envelope, error) { return nil, nil })
	guard, engine, recorder := newTestWiring(t, handler)
	decide := newDecider(guard, engine, recorder, "stub/1.0.0+test", "sha256:stub", nil)

	if _, err := decide(context.Background(), stubInputAt(t, "bar-1", 1)); err != nil {
		t.Fatalf("first bar: decide: %v", err)
	}
	_, err := decide(context.Background(), stubInputAt(t, "bar-1-again", 1))
	if err == nil || !strings.Contains(err.Error(), "non-contiguous sequence") {
		t.Fatalf("duplicated sequence: decide error = %v, want non-contiguous sequence", err)
	}

	assertRecorderReplayable(t, recorder, "sha256:stub", "stub/1.0.0+test")
	if len(recorder.Entries()) != 1 {
		t.Fatalf("recorder holds %d entries, want exactly the first bar's own input", len(recorder.Entries()))
	}

	// The refused input spent no sequence (the engine's cursor did not
	// move), so the run does not stop: the guard records no failure and the
	// correctly numbered next bar is still accepted.
	if strings.Contains(err.Error(), "the run stops") {
		t.Errorf("duplicated sequence: decide error = %v, want no claim that the run stops", err)
	}
	if failure := guard.failure(); failure != nil {
		t.Fatalf("the guard recorded %v, want no failure for a sequence the engine refused unmoved", failure)
	}
	if _, err := decide(context.Background(), stubInputAt(t, "bar-2", 2)); err != nil {
		t.Fatalf("the correctly-numbered next bar was refused: %v", err)
	}
}

func TestNewDeciderRejectsAGappedInput(t *testing.T) {
	handler := replay.HandlerFunc(func(_ context.Context, _ event.Envelope) ([]event.Envelope, error) { return nil, nil })
	guard, engine, recorder := newTestWiring(t, handler)
	decide := newDecider(guard, engine, recorder, "stub/1.0.0+test", "sha256:stub", nil)

	if _, err := decide(context.Background(), stubInputAt(t, "bar-1", 1)); err != nil {
		t.Fatalf("first bar: decide: %v", err)
	}
	// Sequence 3 skips 2: a gap, not a duplicate.
	_, err := decide(context.Background(), stubInputAt(t, "bar-3", 3))
	if err == nil || !strings.Contains(err.Error(), "non-contiguous sequence") {
		t.Fatalf("gapped sequence: decide error = %v, want non-contiguous sequence", err)
	}

	assertRecorderReplayable(t, recorder, "sha256:stub", "stub/1.0.0+test")
	if len(recorder.Entries()) != 1 {
		t.Fatalf("recorder holds %d entries, want exactly the first bar's own input", len(recorder.Entries()))
	}

	// The engine's own cursor is unmoved by the refusal: sequence 2, the one
	// that was actually missing, is still accepted next.
	if _, err := decide(context.Background(), stubInputAt(t, "bar-2", 2)); err != nil {
		t.Fatalf("the correctly-numbered next bar was refused: %v", err)
	}
}

// assertRecorderReplayable writes recorder's entries as a journal and
// checks journal.Verify accepts it — the brief's own ask, "with the journal
// still replayable afterwards", for a recorder that has just refused an
// input.
func assertRecorderReplayable(t *testing.T, recorder *journal.Recorder, configurationHash, strategyVersion string) {
	t.Helper()
	header, err := recorder.Header(configurationHash, strategyVersion)
	if err != nil {
		t.Fatalf("recorder.Header: %v", err)
	}
	var buf strings.Builder
	if err := journal.Write(&buf, header, recorder.Entries()); err != nil {
		t.Fatalf("journal.Write: %v", err)
	}
	if _, err := journal.Verify(strings.NewReader(buf.String())); err != nil {
		t.Fatalf("journal.Verify: %v", err)
	}
}

// goroutineIDResult carries a goroutine's ID, or the reason it could not be
// read, from the goroutine that looked it up to the test that waits on it.
type goroutineIDResult struct {
	id  int
	err error
}

// goroutineID returns the calling goroutine's ID, read from the first line of
// its own stack. It reports a parse failure instead of failing the test so it
// is safe to call from a goroutine the test spawned.
func goroutineID() goroutineIDResult {
	var buf [128]byte
	id, err := parseGoroutineID(string(buf[:runtime.Stack(buf[:], false)]))
	return goroutineIDResult{id: id, err: err}
}

// parseGoroutineID reads N from a stack header of the form
// "goroutine N [running]:", tolerating extra fields between N and the state.
func parseGoroutineID(head string) (int, error) {
	fields := strings.Fields(head)
	if len(fields) < 2 || fields[0] != "goroutine" {
		return 0, fmt.Errorf("stack header %q does not start with \"goroutine N\"", head)
	}
	id, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, fmt.Errorf("goroutine ID in %q: %w", head, err)
	}
	return id, nil
}

// awaitGoroutineID returns the ID sent on ch, failing the test if the lookup
// failed or nothing arrives within testWaitBound.
func awaitGoroutineID(t *testing.T, ch <-chan goroutineIDResult) int {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("read the goroutine ID: %v", r.err)
		}
		return r.id
	case <-time.After(testWaitBound(t)):
		t.Fatal("timed out waiting for the spawned goroutine to report its ID")
		return 0
	}
}

// isBlockedOnMutexHeader reports whether a goroutine-dump header line belongs
// to goroutine id and names a sync.Mutex.Lock wait state. The ID is parsed
// rather than matched as a literal prefix because the runtime prints
// "goroutine N gp=... m=... [" instead of "goroutine N [" at traceback levels
// of 2 and above (GOTRACEBACK=system or crash).
func isBlockedOnMutexHeader(header string, id int) bool {
	got, err := parseGoroutineID(header)
	return err == nil && got == id && strings.Contains(header, " [") && strings.Contains(header, "sync.Mutex.Lock")
}

// awaitBlockedOnMutex returns once the goroutine with the given ID is parked
// acquiring a sync.Mutex and the first frame below the sync and runtime
// frames is one whose function name contains frame. Tying the match to the
// goroutine the test started, and to the lock acquired directly by the named
// function, keeps a leftover goroutine from an earlier test or iteration, or a
// different mutex acquired deeper in a call, from satisfying it. Parking is
// the synchronisation point a "this call must be blocked" assertion needs:
// without it a goroutine that has merely not been scheduled yet would pass the
// same check. The deadline only detects a stalled test; it is never the proof
// of blocking.
func awaitBlockedOnMutex(t *testing.T, id int, frame string) {
	t.Helper()
	deadline := time.Now().Add(testWaitBound(t))
	for {
		var dump strings.Builder
		if err := pprof.Lookup("goroutine").WriteTo(&dump, 2); err != nil {
			t.Fatalf("read the goroutine dump: %v", err)
		}
		for _, stack := range strings.Split(dump.String(), "\n\n") {
			lines := strings.Split(stack, "\n")
			if !isBlockedOnMutexHeader(lines[0], id) {
				continue
			}
			for _, line := range lines[1:] {
				if strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "sync.") || strings.HasPrefix(line, "internal/sync.") || strings.HasPrefix(line, "runtime.") {
					continue
				}
				if strings.Contains(line, frame) {
					return
				}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutine %d did not reach a blocked mutex acquisition directly in %s", id, frame)
		}
		time.Sleep(time.Millisecond)
	}
}

// requireNotDone fails if done is already closed. Call it only after
// awaitBlockedOnMutex, so the check follows the blocking boundary.
func requireNotDone(t *testing.T, done <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-done:
		t.Fatal(msg)
	default:
	}
}

// TestWireGuardSerialisesAnAbandonedDecisionAgainstTheNextOne: a cancelled
// decision can outlive the transport wait, and the next call must wait for
// it and observe the poisoned guard (ADR 0014).
//
// transport.Server.decideWithTimeout gives up waiting on a Decider
// call the moment its ctx is done, in a goroutine transport's own
// Server.wg never tracks — so that call can still be running, inside
// the handler's Apply (which discards its own ctx and so never notices),
// when a LATER call starts. ADR 0014's own documented behaviour has the
// adapter carry on over the SAME connection after a rejected timeout ("the
// session survives"), so a later call arriving while the first is still
// live is the real shape of the race, not a contrived one.
//
// This drives that shape directly against wireGuard with an explicitly
// cancelled context standing in for decideWithTimeout's own ctx.Done()
// firing, so the ordering it proves is exact rather than a hope about
// wall-clock timing against a real transport.Server.
func TestWireGuardSerialisesAnAbandonedDecisionAgainstTheNextOne(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	handler := replay.HandlerFunc(func(_ context.Context, _ event.Envelope) ([]event.Envelope, error) {
		close(entered)
		<-release
		close(finished)
		return nil, nil
	})
	guard, engine, recorder := newTestWiring(t, handler)
	decide := newDecider(guard, engine, recorder, "stub/1.0.0+test", "sha256:stub", nil)

	abandonedCtx, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, err := decide(abandonedCtx, stubInputAt(t, "bar-1", 1))
		firstErr <- err
	}()

	select {
	case <-entered:
	case <-time.After(testWaitBound(t)):
		t.Fatal("timed out waiting for the first call to enter the handler")
	}

	// The wire gives up on this decision without waiting for the goroutine
	// running it — exactly what Server.decideWithTimeout's own ctx.Done()
	// firing does, modelled here by cancelling this call's own context
	// while it is still inside the handler.
	cancel()

	// A second call for the next bar on the same connection arrives before
	// the first has actually finished — it can only be blocked acquiring
	// guard's lock, never running its own handler call concurrently with
	// the first's.
	secondDone := make(chan struct{})
	var secondErr error
	secondID := make(chan goroutineIDResult, 1)
	go func() {
		secondID <- goroutineID()
		_, secondErr = decide(context.Background(), stubInputAt(t, "bar-2", 2))
		close(secondDone)
	}()

	// The first call is still deliberately blocked on release, so the second
	// can only be parked acquiring guard's lock. Waiting until it is parked
	// there, rather than for elapsed time, means a goroutine that has not yet
	// run cannot satisfy the check below.
	awaitBlockedOnMutex(t, awaitGoroutineID(t, secondID), "(*wireGuard).answer")
	requireNotDone(t, secondDone, "the second call completed while the first was still blocked; it must be serialised behind it, not run concurrently with it")

	// Only now does the first call's own handler body actually finish —
	// still holding guard's lock (decide's mu.Unlock is deferred past this
	// point) — so the second call could not have raced it even once
	// release closes.
	close(release)
	select {
	case <-finished:
	case <-time.After(testWaitBound(t)):
		t.Fatal("timed out waiting for the abandoned first call's handler body to finish")
	}

	if err := <-firstErr; err == nil {
		t.Fatal("the abandoned call returned no error; want it to report its own context having been cancelled")
	}
	select {
	case <-secondDone:
	case <-time.After(testWaitBound(t)):
		t.Fatal("timed out waiting for the second call to finish")
	}
	if secondErr == nil {
		t.Fatal("the second call succeeded; want it poisoned by the first call's abandonment")
	}

	// close must return promptly now that both calls are done — proving
	// it is not itself what was blocking, only what waits for a call
	// already in flight.
	idleDone := make(chan struct{})
	go func() { guard.close(); close(idleDone) }()
	select {
	case <-idleDone:
	case <-time.After(testWaitBound(t)):
		t.Fatal("close did not return once every call had finished")
	}

	// The abandoned call's own input still reached the recorder: no data
	// was lost by the wire having given up on it, because it was allowed to
	// run to completion under the same lock rather than raced or discarded.
	found := false
	for _, entry := range recorder.Entries() {
		if entry.Envelope.ID == "bar-1" {
			found = true
		}
	}
	if !found {
		t.Fatal("the abandoned decision's own input never reached the recorder")
	}
}

// A repeated key stops serving (ADR 0025, point 3) without hiding why the
// guard was already refusing decisions, even before a stop was armed.
func TestDuplicateKeyKeepsEarlierFailure(t *testing.T) {
	for _, abandoned := range []bool{false, true} {
		name := "stop already armed"
		if abandoned {
			name = "abandoned decision"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				cancel()
				return nil, nil
			}))
			serving, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			guard.stop, guard.stopGrace = stop, time.Hour
			decide := newDecider(guard, engine, recorder, "test", "sha256:stub", nil)
			earlier := errors.New("delivery failed")
			if abandoned {
				_, earlier = decide(ctx, stubInput(t, "first"))
				if !errors.Is(earlier, context.Canceled) || guard.failure() != nil {
					t.Fatalf("want an abandoned decision without a stop, got %v, stop %v", earlier, guard.failure())
				}
			} else {
				_ = guard.stopWith(earlier)
			}

			guard.afterReply(errors.New("duplicate top-level JSON key"))
			_, later := decide(t.Context(), stubInputAt(t, "later", 2))
			for what, got := range map[string]error{"failure": guard.failure(), "cancellation": context.Cause(serving), "later decision": later} {
				if !errors.Is(got, earlier) {
					t.Errorf("%s = %v, want earlier cause %v", what, got, earlier)
				}
			}
		})
	}
}

func TestDuplicateKeyRefusesDecisionsBeforeReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
			t.Fatal("decision reached the handler after the stop was recorded")
			return nil, nil
		}))
		serving, stop := context.WithCancelCause(t.Context())
		defer stop(nil)
		guard.stop = stop
		cfg := guard.serverConfig(0)
		if cfg.BeforeRefusal == nil {
			t.Fatal("no stop armed before writing a duplicate-key refusal")
		}
		refusal := errors.New("duplicate top-level JSON key")
		cfg.BeforeRefusal(refusal)
		if !errors.Is(guard.failure(), refusal) || serving.Err() != nil {
			t.Fatalf("before write: failure %v, cancellation %v", guard.failure(), context.Cause(serving))
		}
		decide := newDecider(guard, engine, recorder, "test", "sha256:stub", nil)
		if _, err := decide(t.Context(), stubInput(t, "later")); !errors.Is(err, refusal) {
			t.Fatalf("later decision = %v, want %v", err, refusal)
		}
		select {
		case <-serving.Done():
			if !errors.Is(context.Cause(serving), refusal) {
				t.Fatalf("stop cause = %v, want %v", context.Cause(serving), refusal)
			}
		case <-time.After(2 * defaultStopGrace):
			t.Fatal("the run did not stop when the reply stayed blocked")
		}
	})
}

// ADR 0014 allows the next frame while a timed-out decision still holds mu.
func TestDuplicateKeyStopsServingDuringAbandonedDecision(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		close(entered)
		<-release
		return nil, nil
	}))
	serving, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	guard.stop, guard.stopGrace = stop, time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	decide := newDecider(guard, engine, recorder, "test", "sha256:stub", nil)
	input := stubInput(t, "first")
	done := make(chan error, 1)
	go func() {
		_, err := decide(ctx, input)
		done <- err
	}()
	<-entered
	cancel()
	refusal := errors.New("duplicate top-level JSON key")
	go guard.afterReply(refusal)
	select {
	case <-serving.Done():
		cause := context.Cause(serving)
		if !errors.Is(cause, refusal) {
			t.Errorf("stop cause = %v, want %v", cause, refusal)
		}
		// The decision still running may yet fail to record, so the cause
		// must send the operator to the stop sentence first, never a resume
		// (docs/manual/restart.md, "The stop sentence"; ADR 0027).
		if !errors.Is(cause, errRefusedDuringDecision) {
			t.Errorf("stop cause = %v, want it to name the decision still running", cause)
		}
	case <-time.After(5 * time.Second):
		t.Error("duplicate-key stop waited for the abandoned decision")
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned decision = %v, want cancellation", err)
	}
}

// refusedDuringDecision runs one decision whose deadline passes while it is
// still running, has the wire refuse a repeated key during it, and then lets
// the decision end as finish says. It checks that the refusal is the stop
// cause, that the cause is kept and that only it arms the stop, and returns
// that cause and the run's final error (runFailure).
func refusedDuringDecision(t *testing.T, newRecorder func(replay.Handler) *journal.Recorder, finish func() ([]event.Envelope, error)) (first, run error) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	gate := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		close(entered)
		<-release
		return finish()
	})
	recorder := newRecorder(gate)
	engine, err := replay.New(recorder)
	if err != nil {
		t.Fatal(err)
	}
	guard := &wireGuard{}
	serving, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	guard.stop, guard.stopGrace = stop, time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	decide := newDecider(guard, engine, recorder, "test", "sha256:stub", nil)
	done := make(chan error, 1)
	go func() {
		_, err := decide(ctx, stubInput(t, "first"))
		done <- err
	}()
	<-entered
	cancel()
	refusal := errors.New("duplicate top-level JSON key")
	guard.beforeRefusal(refusal)
	first = guard.failure()
	if !errors.Is(first, errRefusedDuringDecision) || !errors.Is(first, refusal) {
		t.Fatalf("first cause = %v, want the refusal naming the decision still running", first)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("the abandoned decision succeeded; want its error")
	}
	guard.close()
	if got := guard.failure(); !errors.Is(got, first) || got.Error() != first.Error() {
		t.Fatalf("stop cause = %v, want it kept as %v", got, first)
	}
	if serving.Err() != nil {
		t.Fatalf("serving cancelled with %v before the grace; only the first cause arms the stop", context.Cause(serving))
	}
	run = guard.runFailure()
	if !strings.HasPrefix(run.Error(), first.Error()) || !errors.Is(run, errRefusedDuringDecision) {
		t.Fatalf("run = %v, want it to start with the first cause %v", run, first)
	}
	return first, run
}

// TestTheRunNamesALaterRecordingFailureOfTheAbandonedDecision checks that
// when a repeated key stops the run while an abandoned decision still runs,
// and that decision then fails to record, the run's final error names both:
// the refusal stays first and still sends the operator to the stop sentence,
// never a resume (docs/manual/restart.md, "The stop sentence"; ADR 0027), and
// the recording failure follows it in the words the manual quotes
// (docs/manual/engine.md, "What can go wrong, and what the program does
// then").
func TestTheRunNamesALaterRecordingFailureOfTheAbandonedDecision(t *testing.T) {
	_, err := refusedDuringDecision(t, journal.NewRecorder, func() ([]event.Envelope, error) {
		// More decisions than one input may journal: recording fails.
		return make([]event.Envelope, journal.MaxEmissionsPerInput+1), nil
	})
	if !errors.As(err, new(*journal.EmissionLimitError)) || !strings.Contains(err.Error(), "the decision still running then failed to record: ") {
		t.Fatalf("run = %v, want it to name the abandoned decision's recording failure", err)
	}
}

// TestTheRunNamesAnyLaterFailureOfTheAbandonedDecision checks that a later
// failure of the abandoned decision other than a recording failure, here a
// handler that counted a report and then failed, is named after the refusal
// too, without the recording failure's words, and changes neither the stop
// cause nor when the run stops (docs/manual/engine.md, "What can go wrong,
// and what the program does then").
func TestTheRunNamesAnyLaterFailureOfTheAbandonedDecision(t *testing.T) {
	_, err := refusedDuringDecision(t, journal.NewRecorder, func() ([]event.Envelope, error) {
		return nil, &event.ProcessingFailedError{InputID: "first", InputType: "stub.input", Err: errors.New("counted, then failed")}
	})
	if !errors.As(err, new(*event.ProcessingFailedError)) || !strings.Contains(err.Error(), "the decision still running then failed: ") {
		t.Fatalf("run = %v, want it to name the abandoned decision's failure", err)
	}
}

// TestTheRunNamesALaterDurabilityFailureAsARecordingFailure checks that when
// the abandoned decision's records cannot be made durable, the run's final
// error states that failure as the ordinary path does: recording failed, the
// run stops and the log is to be recovered, with no sequence named (ADR
// 0027, sections 4 and 5; docs/manual/engine.md, "What can go wrong, and
// what the program does then").
func TestTheRunNamesALaterDurabilityFailureAsARecordingFailure(t *testing.T) {
	disk := &failingRecordingLog{}
	log, err := journal.CreateLog(disk, journal.NewLogHeader(flexHash, "test"))
	if err != nil {
		t.Fatal(err)
	}
	durable := func(h replay.Handler) *journal.Recorder {
		return journal.NewDurableRecorder(h, log, journal.DefaultMaxRecords)
	}
	_, err = refusedDuringDecision(t, durable, func() ([]event.Envelope, error) {
		disk.fail = true
		return []event.Envelope{stubEnvelope("decided")}, nil
	})
	if !errors.As(err, new(*journal.DurabilityError)) {
		t.Fatalf("run = %v, want it to name the abandoned decision's durability failure", err)
	}
	if text := err.Error(); !strings.Contains(text, "the decision still running then failed to record: engine: recording failed, so the run stops; recover the log to see where it ends") || strings.Contains(text, "at sequence") {
		t.Fatalf("run = %v, want the recording failure in the manual's words, naming no sequence", err)
	}
}

// TestTheRunNamesALaterFailureWhenTheRefusalMetThePoisonedGuard checks the
// window after the abandoned decision's engine.Apply has returned and
// poisoned the guard, and before the decision lets go of the guard: a
// refusal then takes the poisoned cause as its own, and the decision's
// failure, which carries more than that cause, is still named after it.
// The guard is held here as that decision holds it.
func TestTheRunNamesALaterFailureWhenTheRefusalMetThePoisonedGuard(t *testing.T) {
	guard := &wireGuard{}
	guard.mu.Lock()
	guard.poisoned = errors.New("engine: this decision's deadline passed while it was still running against the reducer")
	guard.beforeRefusal(errors.New("duplicate top-level JSON key"))
	if got := guard.failure(); !errors.Is(got, guard.poisoned) || got.Error() != guard.poisoned.Error() {
		t.Fatalf("stop cause = %v, want the poisoned cause", guard.failure())
	}
	ceiling := &journal.EmissionLimitError{Input: "first", Emitted: journal.MaxEmissionsPerInput + 1, Limit: journal.MaxEmissionsPerInput}
	guard.noteLateFailure(guard.poisoned, true)
	guard.noteLateFailure(fmt.Errorf("%w; applying it returned: %w", guard.poisoned, ceiling), true)
	guard.mu.Unlock()
	err := guard.runFailure()
	if !strings.HasPrefix(err.Error(), guard.poisoned.Error()) || !errors.As(err, new(*journal.EmissionLimitError)) || !strings.Contains(err.Error(), "the decision still running then failed to record: ") {
		t.Fatalf("run = %v, want the poisoned cause first and the recording failure after it", err)
	}
}

// TestTheRunNamesNoLaterFailureWithoutARefusalDuringADecision checks that
// the run's final error is its stop cause alone when that cause is not the
// wire's refusal during a decision, and that a failure that is the stop
// cause itself is never joined to it.
func TestTheRunNamesNoLaterFailureWithoutARefusalDuringADecision(t *testing.T) {
	refusal := errors.New("duplicate top-level JSON key")
	later := errors.New("a later failure")
	for name, arm := range map[string]func(g *wireGuard) error{
		"a stop of the decision's own": func(g *wireGuard) error {
			g.mu.Lock()
			cause := g.stopWith(errors.New("delivery failed"))
			g.noteLateFailure(later, true)
			g.mu.Unlock()
			return cause
		},
		"a refusal with no decision running": func(g *wireGuard) error {
			g.beforeRefusal(refusal)
			g.mu.Lock()
			g.noteLateFailure(later, true)
			g.mu.Unlock()
			return g.failure()
		},
		"the stop cause itself": func(g *wireGuard) error {
			g.mu.Lock()
			g.beforeRefusal(refusal)
			g.noteLateFailure(g.failure(), true)
			g.mu.Unlock()
			return g.failure()
		},
		"no failure": func(g *wireGuard) error {
			g.mu.Lock()
			g.beforeRefusal(refusal)
			g.noteLateFailure(nil, false)
			g.mu.Unlock()
			return g.failure()
		},
	} {
		t.Run(name, func(t *testing.T) {
			guard := &wireGuard{}
			cause := arm(guard)
			if got := guard.runFailure(); !errors.Is(got, cause) || got.Error() != cause.Error() {
				t.Fatalf("run = %v, want the stop cause %v alone", got, cause)
			}
		})
	}
}

// TestDuplicateKeyStopsAnIdleRunWithThePlainRefusal checks that with no
// decision running, a repeated key stops the run with the refusal alone, and
// that the transport's AfterReply hook cancels serving before it returns
// rather than leaving the stop to the grace timer (ADR 0025, point 3).
func TestDuplicateKeyStopsAnIdleRunWithThePlainRefusal(t *testing.T) {
	guard, _, _ := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, nil
	}))
	serving, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	guard.stop, guard.stopGrace = stop, time.Hour
	refusal := errors.New("duplicate top-level JSON key")
	guard.serverConfig(0).AfterReply(refusal)
	if serving.Err() == nil {
		t.Fatal("AfterReply returned without cancelling serving")
	}
	if cause := context.Cause(serving); !errors.Is(cause, refusal) || errors.Is(cause, errRefusedDuringDecision) {
		t.Errorf("stop cause = %v, want the plain refusal", cause)
	}
}

// TestDuplicateKeyExchangeStopsServingBeforeTheGrace drives a repeated key
// through the transport's own refusal sequence (BeforeRefusal, the reply,
// then AfterReply) over a real socket, with a grace far longer than the
// test's bound, so only the AfterReply stop can end serving in time
// (ADR 0025, point 3).
func TestDuplicateKeyExchangeStopsServingBeforeTheGrace(t *testing.T) {
	guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		t.Error("a repeated key reached the handler")
		return nil, nil
	}))
	serving, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	guard.stop, guard.stopGrace = stop, time.Hour
	socket := filepath.Join(shortSocketDir(t), "e.sock")
	server, err := transport.Listen(socket, newDecider(guard, engine, recorder, "test", "sha256:stub", nil), guard.serverConfig(0))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- server.ServeContext(serving) }()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte(`{"id":"a","id":"b"}` + "\n")); err != nil {
		t.Fatalf("write the frame: %v", err)
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.Contains(reply, "duplicate top-level JSON key") {
		t.Fatalf("reply = %q (%v), want the duplicate-key refusal", reply, err)
	}
	select {
	case <-serving.Done():
		if cause := context.Cause(serving); cause == nil || cause.Error() != "duplicate top-level JSON key" {
			t.Errorf("stop cause = %v, want the plain refusal", cause)
		}
	case <-time.After(testWaitBound(t)):
		t.Fatal("serving was not cancelled before the grace: the exchange left the stop to the timer")
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serve = %v, want a clean shutdown", err)
		}
	case <-time.After(testWaitBound(t)):
		t.Fatal("the server did not return once serving was cancelled")
	}
}

// TestAStoppedRunReadsNoInputAfterItsStoppingReply checks that once the
// reply stating a stop is written, the connection ends before another
// request is read, however late the server's shutdown follows the stop:
// the cancelled context closes the server on another goroutine, so a
// request sent straight after the reply would otherwise be read and
// answered by the stopped run (ADR 0025, point 3; docs/manual/engine.md,
// "An input that repeats a key": the run applies no later input). Here the
// stop never reaches the server at all, the slowest such shutdown.
func TestAStoppedRunReadsNoInputAfterItsStoppingReply(t *testing.T) {
	guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		t.Error("an input reached the handler")
		return nil, nil
	}))
	stopped := make(chan struct{})
	var once sync.Once
	guard.stop = func(error) { once.Do(func() { close(stopped) }) }
	guard.stopGrace = time.Hour
	socket := filepath.Join(shortSocketDir(t), "e.sock")
	server, err := transport.Listen(socket, newDecider(guard, engine, recorder, "test", "sha256:stub", nil), guard.serverConfig(0))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	serving, endServing := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- server.ServeContext(serving) }()
	defer func() {
		endServing()
		if err := <-served; err != nil {
			t.Errorf("serve = %v, want a clean shutdown", err)
		}
	}()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(testWaitBound(t))); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := conn.Write([]byte(`{"id":"a","id":"b"}` + "\n")); err != nil {
		t.Fatalf("write the frame: %v", err)
	}
	replies := bufio.NewReader(conn)
	if reply, err := replies.ReadString('\n'); err != nil || !strings.Contains(reply, "duplicate top-level JSON key") {
		t.Fatalf("reply = %q (%v), want the duplicate-key refusal", reply, err)
	}
	select {
	case <-stopped:
	case <-time.After(testWaitBound(t)):
		t.Fatal("the refusal did not stop the run")
	}
	later, err := json.Marshal(stubInputAt(t, "later", 1))
	if err != nil {
		t.Fatal(err)
	}
	// The write may fail once the connection has ended; only a reply would
	// prove the stopped run read the input.
	_, _ = conn.Write(append(later, '\n'))
	// Only the connection ending (EOF, or reset or closed by the server)
	// shows the input went unread; a read deadline would only show that no
	// reply came in time.
	reply, err := replies.ReadString('\n')
	var timeout net.Error
	switch {
	case err == nil || reply != "":
		t.Fatalf("the input after the stop was answered %q (%v), want the connection ended unread", reply, err)
	case errors.As(err, &timeout) && timeout.Timeout():
		t.Fatalf("the connection was still open at the deadline (%v), want it ended unread", err)
	case !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && !errors.Is(err, syscall.ECONNRESET):
		t.Fatalf("read after the stop = %v, want the connection ended", err)
	}
}

// TestWireGuardCloseWaitsForAnInFlightCall is close's own contract,
// isolated from poisoning: called while a decision is still running (not
// necessarily an abandoned one), it must not return until that call is
// done — the property run relies on before it ever reads recorder.Entries()
// or recorder.Header().
func TestWireGuardCloseWaitsForAnInFlightCall(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	handler := replay.HandlerFunc(func(_ context.Context, _ event.Envelope) ([]event.Envelope, error) {
		close(entered)
		<-release
		return nil, nil
	})
	guard, engine, recorder := newTestWiring(t, handler)
	decide := newDecider(guard, engine, recorder, "stub/1.0.0+test", "sha256:stub", nil)

	go func() {
		_, _ = decide(context.Background(), stubInputAt(t, "bar-1", 1))
	}()
	select {
	case <-entered:
	case <-time.After(testWaitBound(t)):
		t.Fatal("timed out waiting for the call to enter the handler")
	}

	idleDone := make(chan struct{})
	closeID := make(chan goroutineIDResult, 1)
	go func() { closeID <- goroutineID(); guard.close(); close(idleDone) }()

	awaitBlockedOnMutex(t, awaitGoroutineID(t, closeID), "(*wireGuard).close")
	requireNotDone(t, idleDone, "close returned while a call was still in flight")

	close(release)
	select {
	case <-idleDone:
	case <-time.After(testWaitBound(t)):
		t.Fatal("close did not return once the in-flight call finished")
	}
}

// TestDeciderRefusesABarBeforeConfiguration checks that an unconfigured
// target-weight handler fails closed through the wire (ADR 0026).
func TestDeciderRefusesABarBeforeConfiguration(t *testing.T) {
	cfg := boostConfiguration(t, boostConfigPath)
	strategyVersion := event.ComposeStrategyVersion(cfg.StrategyID, targetweight.BoostRulesVersion, "test-build")
	reducer, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: mustTestAsOf(t)})
	if err != nil {
		t.Fatalf("construct the reducer: %v", err)
	}
	guard, engine, recorder := newTestWiring(t, reducer)
	decide := newDecider(guard, engine, recorder, strategyVersion, event.TargetWeightConfigurationHash(cfg), nil)

	envelope := boostBarEnvelope(t, 0, 1, strategyVersion, event.TargetWeightConfigurationHash(cfg))

	reply, err := decide(context.Background(), envelope)
	if err == nil {
		t.Fatal("decide succeeded against an unconfigured reducer; want an error")
	}
	if !strings.Contains(err.Error(), "before the configuration") {
		t.Errorf("error = %v, want it to name the missing configuration event", err)
	}
	if reply.ID != "" || reply.Type != "" || reply.Payload != nil {
		t.Fatalf("decide returned a non-empty envelope alongside an error: %+v", reply)
	}
}

// A duplicate key can stop serving while a decision has taken mu but not
// yet reached the reducer (the identity check and the committed lookup run
// first). The run's shutdown wait must still hold for that decision, since
// mu is the barrier answer holds for its whole call, and the stop cause
// still sends the operator to the stop sentence first, never a resume
// (docs/manual/restart.md, "The stop sentence"; ADR 0027).
func TestCloseWaitsForADecisionHoldingTheLockAfterADuplicateKeyStop(t *testing.T) {
	guard, engine, recorder := newTestWiring(t, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		t.Error("a decision reached the handler after the run closed")
		return nil, nil
	}))
	serving, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	guard.stop, guard.stopGrace = stop, time.Hour

	guard.mu.Lock() // a decision admitted, before the reducer
	var unlock sync.Once
	release := func() { unlock.Do(guard.mu.Unlock) }
	defer release()
	refusal := errors.New("duplicate top-level JSON key")
	// The refusal hook must not wait for mu; run it apart so a regression
	// fails within the bound instead of hanging the package.
	replied := make(chan struct{})
	go func() {
		guard.serverConfig(0).AfterReply(refusal)
		close(replied)
	}()
	select {
	case <-replied:
	case <-time.After(testWaitBound(t)):
		t.Fatal("AfterReply waited for the decision holding the lock")
	}
	if cause := context.Cause(serving); !errors.Is(cause, refusal) || !errors.Is(cause, errRefusedDuringDecision) {
		t.Fatalf("stop cause = %v, want the refusal naming the decision still running", cause)
	}

	idle := make(chan struct{})
	closeID := make(chan goroutineIDResult, 1)
	go func() {
		closeID <- goroutineID()
		guard.close()
		close(idle)
	}()
	awaitBlockedOnMutex(t, awaitGoroutineID(t, closeID), "(*wireGuard).close")
	requireNotDone(t, idle, "close returned while a decision still held the lock")
	release()
	select {
	case <-idle:
	case <-time.After(testWaitBound(t)):
		t.Fatal("close did not return once the decision released the lock")
	}
	decide := newDecider(guard, engine, recorder, "test", "sha256:stub", nil)
	if _, err := decide(t.Context(), stubInput(t, "later")); !errors.Is(err, errRefusedDuringDecision) {
		t.Fatalf("later decision = %v, want the run's stop cause", err)
	}
}

func TestParseGoroutineIDToleratesExtraHeaderFields(t *testing.T) {
	for _, head := range []string{
		"goroutine 42 [running]:\nmain.f()",
		"goroutine 42 gp=0xc000102000 m=nil [running]:\nmain.f()",
	} {
		id, err := parseGoroutineID(head)
		if err != nil || id != 42 {
			t.Errorf("parseGoroutineID(%q) = %d, %v; want 42, nil", head, id, err)
		}
	}
	if _, err := parseGoroutineID("not a stack"); err == nil {
		t.Error("parseGoroutineID accepted a header that is not a goroutine line")
	}
}

func TestIsBlockedOnMutexHeaderToleratesExtraHeaderFields(t *testing.T) {
	for _, tc := range []struct {
		header string
		id     int
		want   bool
	}{
		{"goroutine 42 [sync.Mutex.Lock]:", 42, true},
		{"goroutine 42 [sync.Mutex.Lock, 2 minutes]:", 42, true},
		{"goroutine 42 gp=0xc000102000 m=nil [sync.Mutex.Lock]:", 42, true},
		{"goroutine 42 gp=0xc000102000 m=3 mp=0xc000100008 [sync.Mutex.Lock, 1 minutes]:", 42, true},
		{"goroutine 42 [running]:", 42, false},
		{"goroutine 42 gp=0xc000102000 m=nil [chan receive]:", 42, false},
		{"goroutine 4 [sync.Mutex.Lock]:", 42, false},
		{"goroutine 421 gp=0xc000102000 m=nil [sync.Mutex.Lock]:", 42, false},
		{"not a stack", 42, false},
	} {
		if got := isBlockedOnMutexHeader(tc.header, tc.id); got != tc.want {
			t.Errorf("isBlockedOnMutexHeader(%q, %d) = %v, want %v", tc.header, tc.id, got, tc.want)
		}
	}
}
