package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// assertJournalHoldsRefusal reads the end-of-run journal at path and checks
// that it ends in the input id, holding payload's bytes, then exactly one
// version 1 strategy.input.refused mark for that input: a journal record
// encloses a payload in two objects, so a payload the durable log could not
// take, three objects deep, can still be journalled with its mark (ADR 0018;
// docs/manual/engine.md, "An input that repeats a key").
func assertJournalHoldsRefusal(t *testing.T, name, path, id string, payload json.RawMessage) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: read the end-of-run journal: %v", name, err)
	}
	_, records, err := journal.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("%s: the end-of-run journal reads back as %v, want it whole", name, err)
	}
	if len(records) < 2 {
		t.Fatalf("%s: the end-of-run journal holds %d records, want the input and its mark last", name, len(records))
	}
	input, mark := records[len(records)-2], records[len(records)-1]
	if input.Kind != journal.KindInput || input.Envelope.ID != id || !bytes.Equal(input.Envelope.Payload, payload) {
		t.Fatalf("%s: the journal's second-last record is %s %s %s (%d payload bytes), want the input %s with its %d bytes",
			name, input.Kind, input.Envelope.Type, input.Envelope.ID, len(input.Envelope.Payload), id, len(payload))
	}
	var refused event.InputRefusedPayload
	if mark.Kind != journal.KindDecision || mark.Envelope.Type != event.InputRefusedEventType || mark.Envelope.SchemaVersion != 1 ||
		json.Unmarshal(mark.Envelope.Payload, &refused) != nil || refused.InputID != id {
		t.Fatalf("%s: the journal's last record is %s %s v%d %.300s, want one version 1 refusal mark for %s",
			name, mark.Kind, mark.Envelope.Type, mark.Envelope.SchemaVersion, mark.Envelope.Payload, id)
	}
}

// nestedPayload is a synthetic broker snapshot for the run's account whose
// payload nests to exactly depth levels: its own object, then depth-1 arrays.
func nestedPayload(cfg event.TargetWeightConfigurationPayload, depth int) json.RawMessage {
	return json.RawMessage(`{"account_id":"` + cfg.AccountID + `","as_of":"2025-02-03T15:01:00Z","market_open":true,"unreadable":[],` +
		`"net_liquidation":10000,"excess_liquidity":10000,"positions":[],"open_orders":[],"x":` +
		strings.Repeat("[", depth-1) + strings.Repeat("]", depth-1) + `}`)
}

// rawFrame encodes one request as the adapter would put it on the socket,
// newline included, at the feed's next sequence, bypassing the client so the
// reply is read as the wire carries it and a request deeper than the client
// would encode can still be sent.
func rawFrame(t *testing.T, feed *momentumFeed, eventType string, version uint32, id string, at time.Time, payload json.RawMessage) []byte {
	t.Helper()
	env := event.Envelope{
		ID: id, Type: eventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: version,
		EventTime: at, RecordedAt: at, Sequence: feed.sequence, Source: feedSource(t, eventType),
		StrategyVersion: feed.version, ConfigurationHash: feed.hash, PayloadHash: event.HashPayload(payload), Payload: json.RawMessage(`0`),
	}
	// The encoder refuses to nest a payload this deep inside the envelope,
	// so the envelope is encoded around a placeholder and the payload's
	// bytes are spliced in where it stood.
	frame, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("encode %s: %v", id, err)
	}
	const placeholder = `"payload":0`
	if bytes.Count(frame, []byte(placeholder)) != 1 {
		t.Fatalf("encode %s: the envelope %s does not hold the payload placeholder once", id, frame)
	}
	frame = bytes.Replace(frame, []byte(placeholder), append([]byte(`"payload":`), payload...), 1)
	return append(frame, '\n')
}

// deepRun is a running paper IRA past the synthetic month, with a raw
// connection to its socket in place of the feed's client.
type deepRun struct {
	opts    options
	cfg     event.TargetWeightConfigurationPayload
	feed    *momentumFeed
	conn    net.Conn
	replies *bufio.Reader
	stop    func() error
}

// startDeepRun starts a paper IRA, feeds it the synthetic month, and hands
// back a raw connection to its socket in place of the feed's client.
func startDeepRun(t *testing.T) deepRun {
	t.Helper()
	opts, cfg := paperMomentumOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	_ = feed.client.Close()
	conn, replies := dialAfterClose(t, opts.socketPath)
	return deepRun{opts: opts, cfg: cfg, feed: feed, conn: conn, replies: replies, stop: stop}
}

// dialAfterClose dials the engine's socket once the server has let go of the
// feed's closed connection. The engine admits one connection at a time
// (transport.ServerConfig.MaxConnections) and drops a connection beyond that
// bound unread, so admission is proven by a reply, never by a wait: each dial
// sends one frame that is not JSON, which an admitted connection answers
// invalid_frame, recording nothing and arming no stop (ADR 0014). A dropped
// dial ends in EOF or a broken pipe and is retried until the test's own wait
// bound (testWaitBound) runs out, so a slow release on a loaded machine is
// waited for rather than failed.
func dialAfterClose(t *testing.T, socketPath string) (net.Conn, *bufio.Reader) {
	t.Helper()
	const pause = 10 * time.Millisecond
	bound := testWaitBound(t)
	start := time.Now()
	deadline := start.Add(bound)
	attempts := 0
	var last error
	for attempts == 0 || time.Now().Before(deadline) {
		attempts++
		conn, err := net.Dial("unix", socketPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.SetDeadline(time.Now().Add(testWaitBound(t))); err != nil {
			t.Fatal(err)
		}
		replies := bufio.NewReader(conn)
		var line []byte
		if _, last = conn.Write([]byte("admission probe\n")); last == nil {
			line, last = replies.ReadBytes('\n')
		}
		if last == nil {
			var reply transport.Response
			if err := json.Unmarshal(line, &reply); err != nil || reply.Error == nil || reply.Error.Code != transport.CodeInvalidFrame {
				t.Fatalf("the engine answered the admission probe with %.300s (%v), want %q", line, err, transport.CodeInvalidFrame)
			}
			t.Cleanup(func() { _ = conn.Close() })
			return conn, replies
		}
		_ = conn.Close()
		if !errors.Is(last, io.EOF) && !errors.Is(last, syscall.EPIPE) && !errors.Is(last, syscall.ECONNRESET) {
			t.Fatalf("the admission probe failed: %v, want a reply or a dropped dial", last)
		}
		time.Sleep(pause)
	}
	t.Fatalf("the engine admitted none of %d dials in %v after the feed closed (wait bound %v; last: %v)", attempts, time.Since(start).Round(time.Millisecond), bound, last)
	return nil, nil
}

// A broker snapshot whose payload nests 9999 levels is the deepest the
// socket admits: the request encloses it in one object, 10000 levels, within
// encoding/json's limit, so it is not an invalid_frame. Neither the durable
// log (three objects deeper) nor the journal (two deeper) can encode it, so
// the run stops on the recording failure, installs no journal, and its stop
// error points to the durable log (ADR 0018; ADR 0027, "How
// it is read"; docs/manual/engine.md, "An input that repeats a key"; fail
// closed, AGENTS.md).
func TestAPayloadTheSocketAdmitsButNoJournalCanHoldStopsWithNoJournal(t *testing.T) {
	run := startDeepRun(t)
	opts, cfg, feed, conn, replies, stop := run.opts, run.cfg, run.feed, run.conn, run.replies, run.stop
	at := time.Date(2025, time.February, 3, 15, 1, 0, 0, time.UTC)
	frame := rawFrame(t, feed, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:deep9999", at, nestedPayload(cfg, event.LivePayloadKeyDepth+2))
	if _, err := conn.Write(frame); err != nil {
		t.Fatalf("send the 9999-level snapshot: %v", err)
	}
	// The run stops rather than answer; a reply, if one is written, is no
	// decision and is not the transport's invalid_frame.
	if line, err := replies.ReadBytes('\n'); err == nil {
		var reply transport.Response
		if json.Unmarshal(line, &reply) != nil || reply.Envelope != nil || reply.Error == nil || reply.Error.Code == transport.CodeInvalidFrame {
			t.Fatalf("the reply to a 9999-level payload is %.300s, want no decision and no invalid_frame", line)
		}
	}
	_ = conn.Close()
	const recording = "engine: recording failed, so the run stops; recover the log to see where it ends"
	unwritten := "the journal was not written; the durable log " + opts.logPath + " holds the decisions committed before the failure"
	if err := stop(); err == nil || !strings.Contains(err.Error(), recording) || !strings.Contains(err.Error(), unwritten) {
		t.Fatalf("run = %v, want it stopped with %q and %q", err, recording, unwritten)
	}
	if _, err := os.Stat(opts.outPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the journal path after a 9999-level payload: stat = %v, want no journal installed", err)
	}
}

// A broker snapshot whose payload nests 10000 levels or more makes the
// request deeper than encoding/json decodes, so the transport replies
// invalid_frame before the engine sees it: no stop is armed, nothing is
// recorded, and the engine goes on serving the same connection. Stopping it
// then is a clean stop: it returns no error, writes the journal, and leaves
// the durable log marked as stopped cleanly (ADR 0014; ADR 0025, point 3;
// docs/manual/engine.md, "An input that repeats a key").
func TestAPayloadTooDeepForTheSocketIsAnInvalidFrameAndTheRunGoesOn(t *testing.T) {
	run := startDeepRun(t)
	opts, cfg, feed, conn, replies, stop := run.opts, run.cfg, run.feed, run.conn, run.replies, run.stop
	before := readFile(t, opts.logPath)
	at := time.Date(2025, time.February, 3, 15, 1, 0, 0, time.UTC)
	for _, depth := range []int{event.LivePayloadKeyDepth + 3, event.LivePayloadKeyDepth + 4} {
		frame := rawFrame(t, feed, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:deep", at, nestedPayload(cfg, depth))
		if _, err := conn.Write(frame); err != nil {
			t.Fatalf("send the %d-level snapshot: %v", depth, err)
		}
		line, err := replies.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read the reply to the %d-level snapshot: %v", depth, err)
		}
		var reply transport.Response
		if err := json.Unmarshal(line, &reply); err != nil || reply.Error == nil || reply.Error.Code != transport.CodeInvalidFrame {
			t.Fatalf("the reply to a %d-level payload is %.300s (%v), want code %q", depth, line, err, transport.CodeInvalidFrame)
		}
	}
	if !bytes.Equal(readFile(t, opts.logPath), before) {
		t.Fatal("the durable log changed on an invalid_frame, want nothing recorded")
	}
	// The run is still serving: the next input, at the same sequence, is
	// decided on the same connection.
	later := event.BrokerSnapshotPayload{AccountID: cfg.AccountID, AsOf: at.Add(time.Minute), MarketOpen: true, Unreadable: []string{},
		NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	payload, err := json.Marshal(later)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(rawFrame(t, feed, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:later", at.Add(time.Minute), payload)); err != nil {
		t.Fatalf("send the later snapshot: %v", err)
	}
	line, err := replies.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read the reply to the later snapshot: %v", err)
	}
	var reply transport.Response
	if err := json.Unmarshal(line, &reply); err != nil || reply.Error != nil || reply.Envelope == nil {
		t.Fatalf("the reply to the snapshot after an invalid_frame is %.300s (%v), want a decision", line, err)
	}
	_ = conn.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop after an invalid_frame = %v, want a clean stop", err)
	}
	if _, _, err := journal.Read(bytes.NewReader(readFile(t, opts.outPath))); err != nil {
		t.Fatalf("the journal after a clean stop reads back as %v, want it written", err)
	}
	recovered, err := recoverLogFile(opts.logPath)
	if err != nil || !recovered.Stopped {
		t.Fatalf("the durable log after a clean stop: stopped = %v (%v), want it marked as stopped cleanly", recovered.Stopped, err)
	}
}
