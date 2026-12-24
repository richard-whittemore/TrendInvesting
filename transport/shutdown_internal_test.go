package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

type refusalConn struct {
	net.Conn
	input *strings.Reader
	write func([]byte) (int, error)
}

func (c refusalConn) Read(p []byte) (int, error)  { return c.input.Read(p) }
func (c refusalConn) Write(p []byte) (int, error) { return c.write(p) }

// A repeated key must reach the stop hooks on both sides of the write
// (ADR 0025, point 3). An ordinary disconnect carries no cause (ADR 0014).
func TestDuplicateKeyReplyHooks(t *testing.T) {
	const duplicate = "{\"id\":1,\"id\":2}\n"
	for _, tc := range []struct {
		name, frame string
		writeErr    error
	}{
		{"written", duplicate, nil},
		{"write failed", duplicate, io.ErrClosedPipe},
		{"disconnect", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var armed, wrote bool
			var after []error
			server := &Server{cfg: ServerConfig{
				BeforeRefusal: func(cause error) {
					if !errors.Is(cause, errDuplicateFrameKey) || wrote || armed {
						t.Fatalf("before refusal: cause %v, wrote %t, armed %t", cause, wrote, armed)
					}
					armed = true
				},
				AfterReply: func(cause error) {
					if !wrote && tc.frame != "" {
						t.Fatal("stop before write")
					}
					after = append(after, cause)
				},
			}}
			server.handle(refusalConn{input: strings.NewReader(tc.frame), write: func(p []byte) (int, error) {
				if !armed {
					t.Error("duplicate-key refusal write began before the stop was armed")
				}
				wrote = true
				if tc.writeErr != nil {
					return 0, tc.writeErr
				}
				return len(p), nil
			}})
			if tc.frame == "" {
				if armed || wrote || len(after) != 1 || after[0] != nil {
					t.Fatalf("disconnect: armed %t, wrote %t, hooks %v", armed, wrote, after)
				}
				return
			}
			if !wrote || len(after) == 0 || !errors.Is(after[0], errDuplicateFrameKey) {
				t.Fatalf("wrote %t, hooks %v, want duplicate-key cause", wrote, after)
			}
		})
	}
}

// With no reader on the pipe, only the stop armed before the reply can
// release the blocked write (ADR 0025, point 3).
func TestDuplicateKeyBlockedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		ctx, stop := context.WithCancelCause(t.Context())
		defer stop(nil)
		context.AfterFunc(ctx, func() { _ = conn.Close() })
		server := &Server{cfg: ServerConfig{
			BeforeRefusal: func(cause error) {
				time.AfterFunc(time.Second, func() { stop(cause) })
			},
			AfterReply: stop,
		}}
		done := make(chan struct{})
		go func() {
			server.handle(conn)
			close(done)
		}()
		if _, err := io.WriteString(peer, "{\"id\":1,\"id\":2}\n"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("serving stopped before the blocked reply had its grace")
		}
		select {
		case <-done:
			if !errors.Is(context.Cause(ctx), errDuplicateFrameKey) {
				t.Fatalf("stop cause = %v", context.Cause(ctx))
			}
		case <-time.After(internalTestTimeout):
			t.Fatal("blocked duplicate-key write prevented shutdown")
		}
	})
}

// shutdownRace is a lifetime context whose cancellation is already visible
// through Err when the decision's result wakes decideWithTimeout, while its
// Done channel has not yet closed. That is the ordering a shutdown can produce: Close had
// begun, the decision was in the result channel, and the select took the
// result. With a real context the select picks at random when both are
// ready, which is why the integration test only flaked.
type shutdownRace struct {
	context.Context
	done chan struct{}
	mu   sync.Mutex
	err  error
}

func (c *shutdownRace) Done() <-chan struct{} { return c.done }

func (c *shutdownRace) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *shutdownRace) cancel() {
	c.mu.Lock()
	c.err = context.Canceled
	c.mu.Unlock()
}

// A decision that completes while the server is shutting down must not be
// delivered: the reply is CodeUnavailable, so the adapter refuses to trade
// instead of acting on a decision from an engine that was going away (fail
// closed, ADR 0014).
func TestADecisionFinishedDuringShutdownIsNotDelivered(t *testing.T) {
	t.Parallel()
	ctx := &shutdownRace{Context: context.Background(), done: make(chan struct{})}
	defer close(ctx.done)
	s := &Server{lifetime: ctx, stop: ctx.cancel}
	s.decide = func(_ context.Context, bar event.Envelope) (event.Envelope, error) {
		s.stop() // Close begins as the decision finishes
		return shutdownTestDecision(bar), nil
	}
	resp, _ := s.respond(shutdownTestFrame(t))
	if resp.Error == nil || resp.Error.Code != CodeUnavailable {
		t.Fatalf("response %+v, want error code %s", resp, CodeUnavailable)
	}
	if resp.Envelope != nil {
		t.Fatal("a decision was delivered during shutdown")
	}
}

// Before shutdown, a decision is delivered as before.
func TestADecisionBeforeShutdownIsDelivered(t *testing.T) {
	t.Parallel()
	lifetime, stop := context.WithCancel(context.Background())
	defer stop()
	s := &Server{lifetime: lifetime, stop: stop}
	s.decide = func(_ context.Context, bar event.Envelope) (event.Envelope, error) {
		return shutdownTestDecision(bar), nil
	}
	resp, _ := s.respond(shutdownTestFrame(t))
	if resp.Error != nil || resp.Envelope == nil {
		t.Fatalf("response %+v, want a decision", resp)
	}
}

func shutdownTestFrame(t *testing.T) []byte {
	t.Helper()
	payload := json.RawMessage(`{"symbol":"AAPL","close":1}`)
	bar := event.Envelope{
		ID:                "bar-1",
		Type:              "market.bar.completed",
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		SchemaVersion:     1,
		EventTime:         time.Date(2026, 9, 9, 20, 0, 0, 0, time.UTC),
		RecordedAt:        time.Date(2026, 9, 9, 20, 0, 1, 0, time.UTC),
		Sequence:          1,
		CorrelationID:     "run-1",
		Source:            "lean-adapter",
		StrategyVersion:   "test-strategy-v1",
		ConfigurationHash: "cfg-abc",
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}
	frame, err := json.Marshal(bar)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

func shutdownTestDecision(bar event.Envelope) event.Envelope {
	d := bar
	d.ID = "decision-" + bar.ID
	d.Type = "decision.proposed"
	d.CausationID = bar.ID
	d.Source = "decision-engine"
	d.Payload = json.RawMessage(`{"action":"hold"}`)
	d.PayloadHash = event.HashPayload(d.Payload)
	return d
}
