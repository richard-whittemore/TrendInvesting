package transport_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

const testStrategyVersion = "spike-0"

// testTimeout bounds every wait in this package. No test here may block for
// ever: the server can always answer a bar with a protocol error instead of a
// decision, and a test that waits unconditionally for the decision path turns
// that answer into a hung package rather than a failure.
const testTimeout = 10 * time.Second

// bounded returns a context that expires, so a client call that never
// completes fails the test instead of stalling it.
func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

// awaitDecider blocks until the decider has been entered, and watches the
// exchange while it does.
//
// A test that waits only on the decider's own signal deadlocks whenever the
// server answers without calling the decider — which is exactly what happens
// when an envelope fails validation. Watching the exchange turns that into an
// immediate, self-explaining failure.
func awaitDecider(t *testing.T, entered <-chan struct{}, exchange <-chan error) {
	t.Helper()
	select {
	case <-entered:
	case err := <-exchange:
		t.Fatalf("the exchange completed before the decider ran (%v): the server answered without calling it", err)
	case <-time.After(testTimeout):
		t.Fatal("timed out waiting for the decider to be entered")
	}
}

// socketPath returns a short socket path. The default TMPDIR on macOS is a
// /var/folders/... path long enough to approach the 103-byte sun_path limit on
// its own, which would make these tests fail for a reason unrelated to what
// they assert.
func socketPath(t *testing.T) string {
	t.Helper()
	// The triage gate names its run's own socket folder (docs/development.md, "Ending processes").
	root, ok := os.LookupEnv("TI_TEST_SOCKET_DIR")
	if !ok || root == "" { // set but empty is unset
		root = "/tmp"
	}
	dir, err := os.MkdirTemp(root, "tt-")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func newBar(t *testing.T, id string, sequence uint64) event.Envelope {
	t.Helper()
	payload := json.RawMessage(fmt.Sprintf(`{"symbol":"AAPL","close":%d}`, sequence))
	return event.Envelope{
		ID:                id,
		Type:              "market.bar.completed",
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		SchemaVersion:     1,
		EventTime:         time.Date(2026, 9, 9, 20, 0, 0, 0, time.UTC),
		RecordedAt:        time.Date(2026, 9, 9, 20, 0, 1, 0, time.UTC),
		Sequence:          sequence,
		CorrelationID:     "run-1",
		Source:            "lean-adapter",
		StrategyVersion:   testStrategyVersion,
		ConfigurationHash: "cfg-abc",
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}
}

// echoDecider answers every bar with a decision that cites it.
func echoDecider(_ context.Context, bar event.Envelope) (event.Envelope, error) {
	payload := json.RawMessage(`{"action":"hold"}`)
	return event.Envelope{
		ID:                "decision-" + bar.ID,
		Type:              "decision.proposed",
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		SchemaVersion:     1,
		EventTime:         bar.EventTime,
		RecordedAt:        bar.RecordedAt,
		Sequence:          bar.Sequence,
		CorrelationID:     bar.CorrelationID,
		CausationID:       bar.ID,
		Source:            "decision-engine",
		StrategyVersion:   testStrategyVersion,
		ConfigurationHash: bar.ConfigurationHash,
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}, nil
}

// startServer runs a server and returns its socket path.
func startServer(t *testing.T, decide transport.Decider, cfg transport.ServerConfig) (server *transport.Server, path string) {
	t.Helper()
	path = socketPath(t)
	server, err := transport.Listen(path, decide, cfg)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := server.Serve(); err != nil {
			t.Errorf("serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		_ = server.Close()
		wg.Wait()
	})
	return server, path
}

func dial(t *testing.T, path string, cfg transport.ClientConfig) *transport.Client {
	t.Helper()
	client, err := transport.DialConfig(path, cfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// --- contract -------------------------------------------------------------

func TestBarProducesDecisionCitingIt(t *testing.T) {
	t.Parallel()
	_, path := startServer(t, echoDecider, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	bar := newBar(t, "bar-1", 1)
	decision, err := client.Decide(bounded(t), bar)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if decision.CausationID != bar.ID {
		t.Errorf("causation id = %q, want %q", decision.CausationID, bar.ID)
	}
	if decision.CorrelationID != bar.CorrelationID {
		t.Errorf("correlation id = %q, want %q", decision.CorrelationID, bar.CorrelationID)
	}
	if err := decision.Validate(); err != nil {
		t.Errorf("decision is not a valid envelope: %v", err)
	}
}

func TestConnectionCarriesManyBarsInOrder(t *testing.T) {
	t.Parallel()
	_, path := startServer(t, echoDecider, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	for sequence := uint64(1); sequence <= 50; sequence++ {
		bar := newBar(t, fmt.Sprintf("bar-%d", sequence), sequence)
		decision, err := client.Decide(bounded(t), bar)
		if err != nil {
			t.Fatalf("decide %d: %v", sequence, err)
		}
		if decision.CausationID != bar.ID {
			t.Fatalf("bar %d answered by %q", sequence, decision.CausationID)
		}
	}
}

func TestReplyForAnotherBarIsRejected(t *testing.T) {
	t.Parallel()
	misciting := func(ctx context.Context, bar event.Envelope) (event.Envelope, error) {
		decision, err := echoDecider(ctx, bar)
		decision.CausationID = "some-other-bar"
		return decision, err
	}
	_, path := startServer(t, misciting, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	if _, err := client.Decide(bounded(t), newBar(t, "bar-1", 1)); !errors.Is(err, transport.ErrOutOfOrder) {
		t.Fatalf("err = %v, want ErrOutOfOrder", err)
	}
	// A desynchronised connection must not be reused.
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("reuse after desync: err = %v, want ErrUnavailable", err)
	}
}

// --- fault: the Go side is absent, or dies -------------------------------

func TestDialFailsWhenEngineIsAbsent(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	_, err := transport.Dial(path)
	if !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestDecideFailsWhenEngineDiesMidExchange(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	blocking := func(ctx context.Context, bar event.Envelope) (event.Envelope, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return echoDecider(ctx, bar)
	}
	server, path := startServer(t, blocking, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	ctx := bounded(t)
	results := make(chan error, 1)
	go func() {
		_, err := client.Decide(ctx, newBar(t, "bar-1", 1))
		results <- err
	}()

	awaitDecider(t, entered, results)
	if err := server.Close(); err != nil {
		t.Fatalf("close server: %v", err)
	}
	close(release)

	select {
	case err := <-results:
		if !errors.Is(err, transport.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("the exchange never finished after the engine went away")
	}
}

func TestShutdownIsNotBlockedByAStuckDecider(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	forever := make(chan struct{})
	t.Cleanup(func() { close(forever) })
	stuck := func(_ context.Context, _ event.Envelope) (event.Envelope, error) {
		close(entered)
		<-forever // deliberately ignores cancellation
		return event.Envelope{}, errors.New("never")
	}
	server, path := startServer(t, stuck, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})
	ctx := bounded(t)
	results := make(chan error, 1)
	go func() {
		_, err := client.Decide(ctx, newBar(t, "bar-1", 1))
		results <- err
	}()
	awaitDecider(t, entered, results)

	closed := make(chan error, 1)
	go func() { closed <- server.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("Close blocked behind a decider that ignores cancellation")
	}
}

func TestDecideFailsFastOnAnAbandonedConnection(t *testing.T) {
	t.Parallel()
	server, path := startServer(t, echoDecider, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	if _, err := client.Decide(bounded(t), newBar(t, "bar-1", 1)); err != nil {
		t.Fatalf("first decide: %v", err)
	}
	if err := server.Close(); err != nil {
		t.Fatalf("close server: %v", err)
	}
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("after engine exit: err = %v, want ErrUnavailable", err)
	}
	if _, err := client.Decide(bounded(t), newBar(t, "bar-3", 3)); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("third decide: err = %v, want ErrUnavailable", err)
	}
}

// --- fault: slow consumer -------------------------------------------------

func TestSlowDeciderIsReportedAsTimeout(t *testing.T) {
	t.Parallel()
	slow := func(ctx context.Context, bar event.Envelope) (event.Envelope, error) {
		<-ctx.Done()
		return echoDecider(ctx, bar)
	}
	_, path := startServer(t, slow, transport.ServerConfig{DecisionTimeout: 20 * time.Millisecond})
	client := dial(t, path, transport.ClientConfig{})

	_, err := client.Decide(bounded(t), newBar(t, "bar-1", 1))
	var protocolErr *transport.ProtocolError
	if !errors.As(err, &protocolErr) {
		t.Fatalf("err = %v, want a ProtocolError", err)
	}
	if protocolErr.Code != transport.CodeTimeout {
		t.Errorf("code = %q, want %q", protocolErr.Code, transport.CodeTimeout)
	}
	// The engine is alive, so the session must survive its own timeout.
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); err == nil {
		t.Error("expected the second bar to time out too, got success")
	}
}

func TestClientDeadlineAbandonsTheConnection(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	slow := func(ctx context.Context, bar event.Envelope) (event.Envelope, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return echoDecider(ctx, bar)
	}
	_, path := startServer(t, slow, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := client.Decide(ctx, newBar(t, "bar-1", 1)); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("reuse after deadline: err = %v, want ErrUnavailable", err)
	}
}

// --- fault: bad and oversized frames -------------------------------------

func TestOversizedRequestIsRejectedAndTheSessionSurvives(t *testing.T) {
	t.Parallel()
	const serverLimit = 4096
	_, path := startServer(t, echoDecider, transport.ServerConfig{MaxFrameBytes: serverLimit})
	// The client is given a larger ceiling so the oversized frame is actually
	// put on the wire and the server's handling is what is under test.
	client := dial(t, path, transport.ClientConfig{MaxFrameBytes: 1 << 20})

	huge := newBar(t, "bar-1", 1)
	huge.Payload = json.RawMessage(`{"symbols":"` + strings.Repeat("A", 20000) + `"}`)
	huge.PayloadHash = event.HashPayload(huge.Payload)

	_, err := client.Decide(bounded(t), huge)
	var protocolErr *transport.ProtocolError
	if !errors.As(err, &protocolErr) {
		t.Fatalf("err = %v, want a ProtocolError", err)
	}
	if protocolErr.Code != transport.CodeOversized {
		t.Errorf("code = %q, want %q", protocolErr.Code, transport.CodeOversized)
	}
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); err != nil {
		t.Fatalf("session did not survive an oversized frame: %v", err)
	}
}

// TestAStoppedServerReadsNoRequestAfterItsOversizedReply: the reply to an
// oversized frame keeps the session reading, so it too asks Stopped, and a
// stopped server ends the connection before the next request is read.
func TestAStoppedServerReadsNoRequestAfterItsOversizedReply(t *testing.T) {
	t.Parallel()
	const serverLimit = 4096
	var calls atomic.Int32
	counting := func(ctx context.Context, in event.Envelope) (event.Envelope, error) {
		calls.Add(1)
		return echoDecider(ctx, in)
	}
	_, path := startServer(t, counting, transport.ServerConfig{
		MaxFrameBytes: serverLimit,
		Stopped:       func() bool { return true },
	})
	client := dial(t, path, transport.ClientConfig{MaxFrameBytes: 1 << 20})

	huge := newBar(t, "bar-1", 1)
	huge.Payload = json.RawMessage(`{"symbols":"` + strings.Repeat("A", 20000) + `"}`)
	huge.PayloadHash = event.HashPayload(huge.Payload)
	var protocolErr *transport.ProtocolError
	if _, err := client.Decide(bounded(t), huge); !errors.As(err, &protocolErr) || protocolErr.Code != transport.CodeOversized {
		t.Fatalf("err = %#v, want the oversized refusal", err)
	}
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("err = %v, want the engine unavailable", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("decider called %d times, want never", n)
	}
}

func TestClientRefusesToSendAnOversizedRequest(t *testing.T) {
	t.Parallel()
	_, path := startServer(t, echoDecider, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{MaxFrameBytes: 2048})

	huge := newBar(t, "bar-1", 1)
	huge.Payload = json.RawMessage(`{"symbols":"` + strings.Repeat("A", 8192) + `"}`)
	huge.PayloadHash = event.HashPayload(huge.Payload)

	if _, err := client.Decide(bounded(t), huge); !errors.Is(err, transport.ErrFrameTooLarge) {
		t.Fatalf("err = %v, want ErrFrameTooLarge", err)
	}
	// Nothing was written, so the connection is still usable.
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); err != nil {
		t.Fatalf("connection unusable after a refused send: %v", err)
	}
}

func TestUnreadableFrameIsRejected(t *testing.T) {
	t.Parallel()
	_, path := startServer(t, echoDecider, transport.ServerConfig{})

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.Write([]byte("this is not an envelope\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	reply := readResponse(t, conn)
	if reply.Error == nil || reply.Error.Code != transport.CodeInvalidFrame {
		t.Fatalf("reply = %+v, want %s", reply, transport.CodeInvalidFrame)
	}
}

func TestInvalidEnvelopeIsRejectedWithItsIdentifier(t *testing.T) {
	t.Parallel()
	_, path := startServer(t, echoDecider, transport.ServerConfig{})

	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	bar := newBar(t, "bar-1", 1)
	bar.PayloadHash = "0000"
	encoded, err := json.Marshal(bar)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := conn.Write(append(encoded, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}
	reply := readResponse(t, conn)
	if reply.Error == nil || reply.Error.Code != transport.CodeInvalidEnvelope {
		t.Fatalf("reply = %+v, want %s", reply, transport.CodeInvalidEnvelope)
	}
	if reply.Error.CausationID != bar.ID {
		t.Errorf("causation id = %q, want %q", reply.Error.CausationID, bar.ID)
	}
}

func TestEnvelopeOfAnOlderShapeIsRejected(t *testing.T) {
	t.Parallel()
	_, path := startServer(t, echoDecider, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	// An adapter built before ADR 0015 sends no envelope_version, which
	// decodes as zero. The engine must refuse it rather than guess, and must
	// say so as a rejection of one bar, not as a lost connection.
	stale := newBar(t, "bar-1", 1)
	stale.EnvelopeVersion = 0

	_, err := client.Decide(bounded(t), stale)
	var protocolErr *transport.ProtocolError
	if !errors.As(err, &protocolErr) {
		t.Fatalf("err = %v, want a ProtocolError", err)
	}
	if protocolErr.Code != transport.CodeInvalidEnvelope {
		t.Errorf("code = %q, want %q", protocolErr.Code, transport.CodeInvalidEnvelope)
	}
	if !strings.Contains(protocolErr.Message, "envelope version") {
		t.Errorf("message %q does not name the envelope version", protocolErr.Message)
	}
	// The engine is alive and rejected one bar, so a correctly versioned bar
	// must still be answered on the same connection.
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); err != nil {
		t.Fatalf("session lost after a version rejection: %v", err)
	}
}

func TestDeciderFailureIsReportedWithoutDroppingTheSession(t *testing.T) {
	t.Parallel()
	failing := func(_ context.Context, _ event.Envelope) (event.Envelope, error) {
		return event.Envelope{}, errors.New("risk controller is not ready")
	}
	_, path := startServer(t, failing, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	_, err := client.Decide(bounded(t), newBar(t, "bar-1", 1))
	var protocolErr *transport.ProtocolError
	if !errors.As(err, &protocolErr) {
		t.Fatalf("err = %v, want a ProtocolError", err)
	}
	if protocolErr.Code != transport.CodeDeciderFailed {
		t.Errorf("code = %q, want %q", protocolErr.Code, transport.CodeDeciderFailed)
	}
	if protocolErr.CausationID != "bar-1" {
		t.Errorf("causation id = %q, want %q", protocolErr.CausationID, "bar-1")
	}
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); !errors.As(err, &protocolErr) {
		t.Fatalf("session lost after a decider failure: %v", err)
	}
}

// TestARefusalRecordedAtAnotherSequenceStatesIt: a Decider that recorded a
// request at a later sequence than it carried, after inputs of its own,
// says so in the reply's Sequence, so the adapter continues from it without
// reading the message; any other refusal states none.
func TestARefusalRecordedAtAnotherSequenceStatesIt(t *testing.T) {
	t.Parallel()
	failing := func(_ context.Context, bar event.Envelope) (event.Envelope, error) {
		if bar.ID == "bar-1" {
			return event.Envelope{}, &transport.SequencedError{Sequence: 3, Err: errors.New("refused after two inputs of the engine's own")}
		}
		return event.Envelope{}, errors.New("refused at its own sequence")
	}
	_, path := startServer(t, failing, transport.ServerConfig{})
	client := dial(t, path, transport.ClientConfig{})

	_, err := client.Decide(bounded(t), newBar(t, "bar-1", 1))
	var protocolErr *transport.ProtocolError
	if !errors.As(err, &protocolErr) || protocolErr.Code != transport.CodeDeciderFailed || protocolErr.Sequence != 3 {
		t.Fatalf("err = %#v, want a decider_failed ProtocolError stating sequence 3", err)
	}
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 4)); !errors.As(err, &protocolErr) || protocolErr.Sequence != 0 {
		t.Fatalf("err = %#v, want a ProtocolError stating no sequence", err)
	}
}

// TestAfterReplyRunsOnceTheReplyIsWritten: a server stopped from its
// AfterReply hook has already written the reply that hook follows, so a
// refusal's Sequence reaches the adapter before serving ends.
func TestAfterReplyRunsOnceTheReplyIsWritten(t *testing.T) {
	t.Parallel()
	failing := func(context.Context, event.Envelope) (event.Envelope, error) {
		return event.Envelope{}, &transport.SequencedError{Sequence: 3, Err: errors.New("refused; the engine stops")}
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	path := socketPath(t)
	server, err := transport.Listen(path, failing, transport.ServerConfig{AfterReply: func(error) { stop() }})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- server.ServeContext(ctx) }()
	client := dial(t, path, transport.ClientConfig{})

	_, err = client.Decide(bounded(t), newBar(t, "bar-1", 1))
	var protocolErr *transport.ProtocolError
	if !errors.As(err, &protocolErr) || protocolErr.Sequence != 3 {
		t.Fatalf("err = %#v, want the refusal stating sequence 3", err)
	}
	select {
	case serveErr := <-served:
		// Only that serving ended is checked here, not how.
		_ = serveErr
	case <-time.After(testTimeout):
		t.Fatal("serving did not end after the hook stopped it")
	}
}

// TestAStoppedServerReadsNoRequestAfterItsReply: once Stopped reports
// true after a reply, the connection ends before another request is read,
// even while Close has not yet run, so a stopped engine answers nothing
// more and the client sees the engine unavailable.
func TestAStoppedServerReadsNoRequestAfterItsReply(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	failing := func(context.Context, event.Envelope) (event.Envelope, error) {
		calls.Add(1)
		return event.Envelope{}, errors.New("refused; the engine stops")
	}
	var stopped atomic.Bool
	path := socketPath(t)
	server, err := transport.Listen(path, failing, transport.ServerConfig{
		AfterReply: func(error) { stopped.Store(true) },
		Stopped:    stopped.Load,
	})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- server.ServeContext(ctx) }()
	defer func() {
		stop()
		if err := <-served; err != nil {
			t.Errorf("serve = %v, want a clean shutdown", err)
		}
	}()
	client := dial(t, path, transport.ClientConfig{})

	var protocolErr *transport.ProtocolError
	if _, err := client.Decide(bounded(t), newBar(t, "bar-1", 1)); !errors.As(err, &protocolErr) {
		t.Fatalf("err = %#v, want the refusal", err)
	}
	if _, err := client.Decide(bounded(t), newBar(t, "bar-2", 2)); !errors.Is(err, transport.ErrUnavailable) {
		t.Fatalf("err = %v, want the engine unavailable", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("decider called %d times, want once", n)
	}
}

// TestAfterReplyRunsWhenTheReplyCannotBeWritten: a client gone before its
// reply is written still has the hook run, so a server stopped from it
// stops serving.
func TestAfterReplyRunsWhenTheReplyCannotBeWritten(t *testing.T) {
	t.Parallel()
	reached, closed := make(chan struct{}), make(chan struct{})
	gated := func(context.Context, event.Envelope) (event.Envelope, error) {
		close(reached)
		<-closed
		return event.Envelope{}, errors.New("refused; the engine stops")
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	path := socketPath(t)
	server, err := transport.Listen(path, gated, transport.ServerConfig{AfterReply: func(error) { stop() }})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- server.ServeContext(ctx) }()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	frame, err := json.Marshal(newBar(t, "bar-1", 1))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := conn.Write(append(frame, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}
	<-reached
	_ = conn.Close()
	close(closed)
	select {
	case serveErr := <-served:
		// Only that serving ended is checked here, not how.
		_ = serveErr
	case <-time.After(testTimeout):
		t.Fatal("serving did not end after a reply that could not be written")
	}
}

func readResponse(t *testing.T, conn net.Conn) transport.Response {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 1024)
	for !strings.Contains(string(buf), "\n") {
		n, err := conn.Read(chunk)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		buf = append(buf, chunk[:n]...)
	}
	var reply transport.Response
	line, _, _ := strings.Cut(string(buf), "\n")
	if err := json.Unmarshal([]byte(line), &reply); err != nil {
		t.Fatalf("decode reply %q: %v", line, err)
	}
	return reply
}

// --- binding and startup ordering ----------------------------------------

func TestListenRejectsAnOverlongSocketPath(t *testing.T) {
	t.Parallel()
	path := "/tmp/" + strings.Repeat("x", transport.MaxSocketPathBytes)
	_, err := transport.Listen(path, echoDecider, transport.ServerConfig{})
	if err == nil {
		t.Fatal("expected an error for an overlong socket path")
	}
	if !strings.Contains(err.Error(), "limit is") {
		t.Errorf("err = %v, want it to name the limit", err)
	}
}

func TestListenRequiresADecider(t *testing.T) {
	t.Parallel()
	if _, err := transport.Listen(socketPath(t), nil, transport.ServerConfig{}); err == nil {
		t.Fatal("expected an error when no decider is supplied")
	}
}

func TestListenReclaimsASocketLeftByAKilledEngine(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	// A genuinely stale socket: bound, then closed without unlinking, which is
	// the state a SIGKILLed engine leaves behind. Writing a regular file here
	// would test a different thing entirely — see the refusal tests below.
	abandoned, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("bind the socket to be abandoned: %v", err)
	}
	abandoned.SetUnlinkOnClose(false)
	if err := abandoned.Close(); err != nil {
		t.Fatalf("abandon the socket: %v", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the abandoned socket file should still exist: %v", err)
	}

	server, err := transport.Listen(path, echoDecider, transport.ServerConfig{})
	if err != nil {
		t.Fatalf("listen over a stale socket file: %v", err)
	}
	if err := server.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func TestListenRefusesToDeleteARegularFile(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	// A misconfigured path can name anything. Removing whatever is there
	// because a probe failed would make a typo in a config file destroy data.
	const contents = "not a socket: somebody's data"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	_, err := transport.Listen(path, echoDecider, transport.ServerConfig{})
	if err == nil {
		t.Fatal("expected Listen to refuse a path that is not a socket")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("err = %v, want it to name the path", err)
	}
	survived, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("the file was removed: %v", readErr)
	}
	if string(survived) != contents {
		t.Errorf("file contents = %q, want %q", survived, contents)
	}
}

func TestListenRefusesToDeleteADirectory(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := transport.Listen(path, echoDecider, transport.ServerConfig{}); err == nil {
		t.Fatal("expected Listen to refuse a path that is a directory")
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		t.Errorf("the directory was removed or replaced: info=%v err=%v", info, err)
	}
}

func TestListenRefusesToDisplaceALiveEngine(t *testing.T) {
	t.Parallel()
	_, path := startServer(t, echoDecider, transport.ServerConfig{})
	_, err := transport.Listen(path, echoDecider, transport.ServerConfig{})
	if err == nil {
		t.Fatal("expected an error when another server is already listening")
	}
	if !strings.Contains(err.Error(), "already listening") {
		t.Errorf("err = %v, want it to say another server is listening", err)
	}
}

func TestServeContextStopsOnCancellation(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	server, err := transport.Listen(path, echoDecider, transport.ServerConfig{})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- server.ServeContext(ctx) }()

	client := dial(t, path, transport.ClientConfig{})
	if _, err := client.Decide(bounded(t), newBar(t, "bar-1", 1)); err != nil {
		t.Fatalf("decide: %v", err)
	}
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("ServeContext: %v", err)
		}
	case <-time.After(testTimeout):
		t.Fatal("ServeContext did not return after cancellation")
	}
}

func TestPathReportsTheBoundSocket(t *testing.T) {
	t.Parallel()
	server, path := startServer(t, echoDecider, transport.ServerConfig{})
	if server.Path() != path {
		t.Errorf("Path() = %q, want %q", server.Path(), path)
	}
}

// TestMaxConnectionsRefusesASecondConnectionWhoseCallsDoNotOverlap is the
// case a per-request guard inside a Decider cannot cover: the first
// connection is idle — no call of its own in flight — when the second
// dials, so nothing inside a Decider ever sees two calls overlap in time.
// The refusal has to come from the server admitting connections, not from
// anything a Decider could observe.
func TestMaxConnectionsRefusesASecondConnectionWhoseCallsDoNotOverlap(t *testing.T) {
	t.Parallel()
	_, path := startServer(t, echoDecider, transport.ServerConfig{MaxConnections: 1})

	first := dial(t, path, transport.ClientConfig{})
	if _, err := first.Decide(bounded(t), newBar(t, "bar-1", 1)); err != nil {
		t.Fatalf("first connection: decide: %v", err)
	}
	// first is now idle: no call of its own is in flight, and none will be
	// until this test issues one, below.

	second, err := transport.DialConfig(path, transport.ClientConfig{})
	if err != nil {
		t.Fatalf("dial the second connection: %v", err)
	}
	defer func() { _ = second.Close() }()
	if _, err := second.Decide(bounded(t), newBar(t, "bar-2", 1)); err == nil {
		t.Fatal("second connection: decide succeeded; want it refused while the first connection is still open, even though the two never overlapped a call in time")
	}

	// The first connection is unaffected by the second's refusal.
	if _, err := first.Decide(bounded(t), newBar(t, "bar-3", 2)); err != nil {
		t.Fatalf("first connection after the second was refused: decide: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close the first connection: %v", err)
	}

	// Once the first connection is gone, a new one is admitted normally: the
	// bound is on how many connections are open AT ONCE, not on how many a
	// server may ever serve. The server frees the slot from a goroutine of
	// its own, asynchronously with this test's own call to first.Close()
	// above, so admission is retried rather than asserted on the first
	// attempt: a third connection dialled in the narrow window before the
	// server has finished untracking the first is exactly as correctly
	// refused as second was, for the identical reason, and is not this
	// test's concern.
	deadline := time.Now().Add(testTimeout)
	for {
		third, dialErr := transport.DialConfig(path, transport.ClientConfig{})
		if dialErr == nil {
			_, decideErr := third.Decide(bounded(t), newBar(t, "bar-4", 1))
			_ = third.Close()
			if decideErr == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for a connection to be admitted after the first one closed")
		}
		time.Sleep(time.Millisecond)
	}
}

// Like TestSocketRejectsNonCompactPayloadBeforeDecider, splice members after
// marshaling so the wire retains duplicate names and exact payload bytes (ADR 0017).
func barFrame(t *testing.T, payload string) string {
	t.Helper()
	bar := newBar(t, "bar-1", 1)
	bar.Payload = nil
	bar.PayloadHash = event.HashPayload([]byte(payload))
	raw, err := json.Marshal(bar)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(string(raw), `"payload":null`, `"payload":`+payload, 1)
}

// A frame probe echoes precisely what reached the decider (ADR 0014).
type frameProbe struct {
	conn   net.Conn
	reader *bufio.Reader
	calls  atomic.Int32
	last   string
}

func newFrameProbe(t *testing.T) *frameProbe {
	t.Helper()
	return newFrameProbeConfig(t, transport.ServerConfig{})
}

func newFrameProbeConfig(t *testing.T, cfg transport.ServerConfig) *frameProbe {
	t.Helper()
	p := new(frameProbe)
	server, path := startServer(t, func(_ context.Context, in event.Envelope) (event.Envelope, error) {
		p.calls.Add(1)
		return in, nil
	}, cfg)
	t.Cleanup(func() {
		done := make(chan error, 1)
		go func() { done <- server.Close() }()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(testTimeout):
			t.Error("shutdown blocked on frame check")
		}
	})
	conn, err := net.DialTimeout("unix", path, testTimeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	p.conn, p.reader = conn, bufio.NewReader(conn)
	return p
}

func (p *frameProbe) exchange(t *testing.T, frame, code, id string) *event.Envelope {
	t.Helper()
	before := p.calls.Load()
	if err := p.conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(p.conn, frame+"\n"); err != nil {
		t.Fatal(err)
	}
	line, err := p.reader.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	p.last = strings.TrimSuffix(string(line), "\n")
	var r transport.Response
	if err := json.Unmarshal(line, &r); err != nil {
		t.Fatal(err)
	}
	calls := p.calls.Load() - before
	if code == "" {
		if calls != 1 || r.Error != nil || r.Envelope == nil || r.Envelope.ID != id {
			t.Fatalf("want one decision for %q, got %d calls and %.300s", id, calls, line)
		}
		return r.Envelope
	}
	if calls != 0 || r.Envelope != nil || r.Error == nil || r.Error.Code != code || r.Error.CausationID != id {
		t.Fatalf("want %s, id %q and no decision, got %d calls and %.300s", code, id, calls, line)
	}
	if id == "" && (strings.Contains(string(line), `"causation_id":`) || strings.Contains(string(line), `"sequence":`)) {
		t.Fatalf("unexpected identity or sequence: %s", line)
	}
	return nil
}

func (p *frameProbe) duplicate(t *testing.T, frame, clean string) {
	t.Helper()
	p.exchange(t, frame, transport.CodeInvalidFrame, "")
	const want = `{"error":{"code":"invalid_frame","message":"duplicate top-level JSON key"}}`
	if p.last != want {
		t.Fatalf("want only the fixed duplicate refusal, got %.300s", p.last)
	}
	p.exchange(t, clean, "", "bar-1")
}

// Each subtest dials its own server, so a reply left unread by one failed
// subtest can never be taken as the next subtest's answer.
func TestSocketRejectsRepeatedTopLevelKeys(t *testing.T) {
	payload := string(newBar(t, "bar-1", 1).Payload)
	clean := barFrame(t, payload)
	first := func(m string) string { return "{" + m + "," + clean[1:] }
	last := func(m string) string { return clean[:len(clean)-1] + "," + m + "}" }
	duplicate := func(name, frame string) {
		t.Run(name, func(t *testing.T) { newFrameProbe(t).duplicate(t, frame, clean) })
	}
	for _, tc := range []struct{ name, key, alias, value string }{
		{"ExactHash", "configuration_hash", "configuration_hash", "cfg-abc"},
		{"ExactVersion", "strategy_version", "strategy_version", testStrategyVersion},
		{"FoldedHash", "configuration_hash", "Configuration_Hash", "cfg-abc"},
		{"FoldedVersion", "strategy_version", "STRATEGY_VERSION", testStrategyVersion},
		{"Unicode", "strategy_version", "ſtrategy_version", testStrategyVersion},
		{"Escaped", "configuration_hash", `\u0063onfiguration_hash`, "cfg-abc"},
	} {
		key, alias := `"`+tc.key+`":`, `"`+tc.alias+`":`
		match := `"` + tc.value + `"`
		checkOrder := func(order, left, right string) {
			pair := func(a, b string) string {
				return strings.Replace(clean, key+match, left+a+","+right+b, 1)
			}
			duplicate(tc.name+"ForeignFirst/"+order, pair(`"foreign"`, match))
			duplicate(tc.name+"ForeignLast/"+order, pair(match, `"foreign"`))
			duplicate("EqualStamps/"+tc.name+"/"+order, pair(match, match))
		}
		checkOrder("canonical", key, alias)
		if key == alias {
			duplicate("MissingFirst/"+tc.name+"/empty", first(key+`""`))
			duplicate("MissingFirst/"+tc.name+"/null", first(key+"null"))
			duplicate("NullLast/"+tc.name, last(key+"null"))
			duplicate("EmptyLast/"+tc.name, last(key+`""`))
			duplicate("WrongType/"+tc.name+"/first", first(key+"42"))
			duplicate("WrongType/"+tc.name+"/last", last(key+"42"))
			continue
		}
		checkOrder("alias", alias, key)
		t.Run("SingleAlias/"+tc.name, func(t *testing.T) {
			got := newFrameProbe(t).exchange(t, strings.Replace(clean, key, alias, 1), "", "bar-1")
			if got.ConfigurationHash != "cfg-abc" || got.StrategyVersion != testStrategyVersion {
				t.Fatalf("alias lost: %+v", got)
			}
		})
	}
	for _, member := range []string{`"id":"old"`, `"sequence":2`, `"source":"old"`, `"sequence":"wrong"`} {
		duplicate("OtherEnvelopeField/"+member, first(member))
	}
	duplicate("OtherEnvelopeField/forbiddenSource", last(`"source":"engine"`))
	duplicate("OtherEnvelopeField/forbiddenType", last(`"type":"operator"`))
	duplicate("RepeatedPayload", first(`"payload":{"old":true}`))
	duplicate("UnknownRepeat/exact", last(`"extra":1,"extra":2`))
	duplicate("UnknownRepeat/empty", last(`"":0,"":0`))
	duplicate("UnknownRepeat/whitespace", " \t\r "+last(`"extra":1e400,"EXTRA":null`))
	duplicate("UnknownRepeat/deep", last(`"deep":`+strings.Repeat("[", 9998)+"0"+strings.Repeat("]", 9998)+`,"DEEP":0`))
	for _, pair := range []string{`"a\"b":0,"A\u0022b":0`, `"😀":0,"\ud83d\ude00":1`, `"�":0,"\ud800":0`, "\"\xff\":0,\"�\":0"} {
		duplicate("DecodedUnknownRepeat", last(pair))
	}
	// Two names filling the configured frame limit. The radix comparison is
	// linear but visits each symbol once per bit, so the full default limit
	// costs seconds under the race detector with atomic coverage and would
	// race this exchange's deadline on a slow runner. The scan's work bound
	// at default-limit name lengths is checked without a clock in
	// TestFrameKeyComparisonMatchesEqualFold (ADR 0014, point 6).
	t.Run("LongRepeat", func(t *testing.T) {
		const limit = 64 << 10
		name := strings.Repeat(`\"\\`, (limit-len(clean)-12)/8)
		frame := last(`"` + name + `":0,"` + name + `":1`)
		if len(frame)+1 > limit || len(frame)+1 < limit-16 {
			t.Fatalf("frame of %d bytes does not fill the %d-byte limit", len(frame)+1, limit)
		}
		newFrameProbeConfig(t, transport.ServerConfig{MaxFrameBytes: limit}).duplicate(t, frame, clean)
	})
	for _, nested := range []string{`{"a":0,"A":1}`, `[{"a":1,"a":2}]`} {
		t.Run("NestedRepeat", func(t *testing.T) {
			got := newFrameProbe(t).exchange(t, barFrame(t, nested), "", "bar-1")
			if string(got.Payload) != nested {
				t.Fatalf("payload changed to %s", got.Payload)
			}
		})
	}
	t.Run("SeparateScopes", func(t *testing.T) {
		newFrameProbe(t).exchange(t, last(`"symbol":{"id":"a\",\\},[\"id\":0","sequence":[1,2]},"ß":1,"ss":2,"extra":1e400,"extrb":0`), "", "bar-1")
	})
	for _, bad := range []string{
		strings.Replace(clean, `"configuration_hash":"cfg-abc",`, "", 1),
		strings.Replace(clean, `"cfg-abc"`, "null", 1),
		strings.Replace(clean, `"cfg-abc"`, `""`, 1),
		strings.Replace(clean, "AAPL", "MSFT", 1),
		barFrame(t, `{"a": 1}`),
	} {
		t.Run("InvalidEnvelope", func(t *testing.T) { newFrameProbe(t).exchange(t, bad, transport.CodeInvalidEnvelope, "bar-1") })
	}
	for _, bad := range []string{"", "{", `{"\q":0}`, `{"\u12zz":1}`, `{"a":"\`, clean[:len(clean)-1], clean + "junk", clean + " {}", "{" + strings.Repeat(`"",`, 300000) + "}"} {
		t.Run("Malformed", func(t *testing.T) { newFrameProbe(t).exchange(t, bad, transport.CodeInvalidFrame, "") })
	}
	for _, root := range []string{"[]", `"a"`, "false", "12"} {
		t.Run("NonObject", func(t *testing.T) { newFrameProbe(t).exchange(t, root, transport.CodeInvalidFrame, "") })
	}
	t.Run("NullRoot", func(t *testing.T) { newFrameProbe(t).exchange(t, "null", transport.CodeInvalidEnvelope, "") })
	t.Run("Oversized", func(t *testing.T) {
		p := newFrameProbe(t)
		frame := first(`"id":"old"`)
		p.exchange(t, frame+strings.Repeat(" ", transport.DefaultMaxFrameBytes-len(frame)), transport.CodeOversized, "")
		p.exchange(t, clean, "", "bar-1")
	})
	for _, body := range []string{clean, clean + strings.Repeat(" ", transport.DefaultMaxFrameBytes+65536)} {
		t.Run("BrokenStream", func(t *testing.T) {
			probe := newFrameProbe(t)
			conn := probe.conn.(*net.UnixConn)
			if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(conn, body); err != nil {
				t.Fatal(err)
			}
			if err := conn.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			if _, err := probe.reader.ReadByte(); !errors.Is(err, io.EOF) || probe.calls.Load() != 0 {
				t.Fatalf("want EOF without decision, got %v and %d calls", err, probe.calls.Load())
			}
		})
	}
}

// The repeated-name check reads the first string after a top-level comma as a
// field name without checking the syntax before it. A malformed frame it reads
// as repeating a name is refused as a repeat and supplies the stop cause; a
// valid frame whose value equals a field name is decided as usual
// (ADR 0025, point 3; docs/manual/engine.md).
func TestSocketRepeatedKeyScanIsStructural(t *testing.T) {
	clean := barFrame(t, string(newBar(t, "bar-1", 1).Payload))
	probe := func(t *testing.T) (*frameProbe, <-chan error) {
		causes := make(chan error, 2)
		cfg := transport.ServerConfig{BeforeRefusal: func(cause error) { causes <- cause }}
		return newFrameProbeConfig(t, cfg), causes
	}
	for name, frame := range map[string]string{
		"Short":    `{"source":"ibkr",id:"source"}`,
		"Envelope": clean[:len(clean)-1] + `,id:"source"}`,
	} {
		t.Run("UnquotedKey/"+name, func(t *testing.T) {
			p, causes := probe(t)
			p.duplicate(t, frame, clean)
			if len(causes) != 1 {
				t.Fatalf("want one stop cause, got %d", len(causes))
			}
		})
	}
	t.Run("ValueEqualsName", func(t *testing.T) {
		p, causes := probe(t)
		frame := strings.Replace(clean, `"id":"bar-1"`, `"id":"source"`, 1)
		if frame == clean {
			t.Fatalf("no id to replace in %s", clean)
		}
		p.exchange(t, frame, "", "source")
		p.exchange(t, `{"source":"ibkr","id":"source"}`, transport.CodeInvalidEnvelope, "source")
		if len(causes) != 0 {
			t.Fatalf("want no stop cause, got %d", len(causes))
		}
	})
}

// The socket test checks the end-to-end path at a configured limit filled
// with distinct names. The scan's linear work bound at the default limit's
// key count is checked without a clock in TestFrameKeyComparisonMatchesEqualFold
// (its ManyDistinct, LateRepeat and MaximumMembers subtests), so this test
// does not race a deadline (ADR 0014, point 6).
func TestSocketChecksManyTopLevelKeysWithinFrameLimit(t *testing.T) {
	const limit = 64 << 10
	clean := barFrame(t, `{"a":1}`)
	// Each added member, `,"00000":0`, takes ten bytes; one byte of the limit
	// is left for the newline.
	keys := (limit - len(clean) - 1) / 10
	var members strings.Builder
	members.WriteString(clean[:len(clean)-1])
	for i := range keys {
		fmt.Fprintf(&members, `,"%05d":0`, i)
	}
	members.WriteByte('}')
	if n := members.Len() + 1; n > limit || n < limit-16 {
		t.Fatalf("frame of %d bytes does not fill the %d-byte limit", n, limit)
	}
	frame := members.String() + strings.Repeat(" ", limit-1-members.Len())
	cfg := transport.ServerConfig{MaxFrameBytes: limit}
	// Each subtest dials its own server, so a reply left unread by one failed
	// subtest can never be taken as the next subtest's answer.
	t.Run("ManyDistinct", func(t *testing.T) { newFrameProbeConfig(t, cfg).exchange(t, frame, "", "bar-1") })
	t.Run("LateRepeat", func(t *testing.T) {
		repeat := strings.Replace(frame, fmt.Sprintf(`"%05d"`, keys-1), `"00000"`, 1)
		newFrameProbeConfig(t, cfg).duplicate(t, repeat, clean)
	})
}
