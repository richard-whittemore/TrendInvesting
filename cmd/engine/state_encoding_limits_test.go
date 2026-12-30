package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// The socket, log and journal enclose the same payload in one, three
// and two objects respectively (ADR 0030 §§1, 3, restart manual,
// "When the engine refuses a broker snapshot or reconciliation").
func TestStateEncodingLimits(t *testing.T) {
	t.Run("S/depth/journal/snapshot", func(t *testing.T) { encodingSnapshot(t, 9998).exerciseLimits(t) })
	t.Run("S/depth/journal/fill", func(t *testing.T) {
		c, o := fsReleased(t, "momentum", false)
		at := c.last().EventTime.Add(time.Minute)
		p := fillOf(o, "execution:deep", o.Quantity, 0, at)
		clean := c.envelope(t, "fill:deep", event.FillEventType, p.SchemaVersion(), at, fsPayload(t, p.SchemaVersion(), p))
		x := encodingTarget(t, c, clean, 9998)
		for _, d := range c.releases {
			buy := fsOrder(t, d, c.cfg.AccountID)
			if buy.Tag != o.Tag || buy.Side != event.OrderSideBuy || buy.QuantityScale != event.FractionalQuantityScale || slices.Contains(x.ids, buy.ClientOrderID) {
				t.Fatal("wrong release set")
			}
			fsUnreported(t, x.prefix, buy.ClientOrderID)
			x.ids = append(x.ids, buy.ClientOrderID)
		}
		x.stated = o.ClientOrderID
		ambNames(t, clean, x.target(), x.ids, x.stated)
		t.Logf("paper buys %v, stated %s", x.ids, x.stated)
		x.exerciseLimits(t)
	})
	t.Run("S/depth/no_journal", func(t *testing.T) { encodingSnapshot(t, 9999).exerciseLimits(t) })
	t.Run("S/depth/frame", func(t *testing.T) {
		x := encodingSnapshot(t, 10000)
		var unused event.Envelope
		err := json.Unmarshal(x.request, &unused)
		if err == nil || !strings.Contains(err.Error(), "exceeded max depth") {
			t.Fatal("expected invalid envelope depth")
		}
		invalid := append(startJSON(t, transport.Response{Error: &transport.ProtocolError{Code: transport.CodeInvalidFrame, Message: err.Error()}}), '\n')
		for _, on := range []bool{false, true} {
			x.socketLimits(t, on, encodingEvidence{})
			x.socketLimits(t, on, encodingEvidence{invalid: invalid})
		}
	})
	t.Run("S/no_reply", func(t *testing.T) { encodingLongID(t, "a").exerciseLimits(t) })
	t.Run("S/oversize", func(t *testing.T) { encodingLongID(t, "<").exerciseLimits(t) })
}

type encodingCase struct {
	*ambCase
	depth     int
	committed bool
	request   []byte
	prefix    []journal.Entry
	frames    map[string][]byte
}

func encodingSnapshot(t *testing.T, depth int) *encodingCase {
	c := fsOpen(t, firstFixture(t, "momentum", "empty"))
	at := time.Date(2025, 2, 3, 15, 1, 0, 0, time.UTC)
	clean := c.broker(t, "broker:deep", c.cfg.AccountID, at)
	x := encodingTarget(t, c, clean, depth)
	if !bytes.Equal(x.target().Payload, nestedPayload(c.cfg, depth)) {
		t.Fatal("snapshot differs from depth boundary fixture")
	}
	return x
}

func encodingLongID(t *testing.T, suffix string) *encodingCase {
	c := fsOpen(t, firstFixture(t, "momentum", "empty"))
	raw := []byte(`{"account_id":"` + c.cfg.AccountID + `","as_of":"2025-02-03T15:01:00Z","market_open":true,"unreadable":[],"net_liquidation":10000,"excess_liquidity":10000,"positions":[{"instrument_id":"SPY","quantity":1}],"open_orders":[]}`)
	var p event.BrokerSnapshotPayload
	startCheck(t, event.DecodeStrict(raw, &p))
	startCheck(t, p.ValidateSchema(1))
	startCheck(t, p.Validate())
	clean := c.envelope(t, "broker:"+strings.Repeat(suffix, 600000), event.BrokerSnapshotEventType, 1, p.AsOf, raw)
	x := encodingTarget(t, c, clean, 0)
	x.committed = suffix == "a"
	if bytes.Count(x.request, []byte(clean.ID)) != 1 || clean.CorrelationID != "" || suffix == "<" && bytes.Count(x.request, []byte("<")) != 600000 {
		t.Fatal("long ID was escaped or repeated on ingress")
	}
	return x
}

func (x *encodingCase) journalFails() bool {
	return x.depth == 9999 || x.depth == 0 && !x.committed
}

func encodingTarget(t *testing.T, c *fsCase, clean event.Envelope, depth int) *encodingCase {
	control, _ := c.control(t, c.inputs)
	x := &encodingCase{ambCase: &ambCase{fsCase: c, clean: clean}, depth: depth, prefix: control.Entries, frames: map[string][]byte{}}
	in := clean
	if depth == 0 {
		in.Payload = bytes.Replace(clean.Payload, []byte(`"quantity":1`), []byte(`"quantity":1,"quantity":2`), 1)
		in.PayloadHash = event.HashPayload(in.Payload)
		startCheck(t, in.Validate())
		x.a.finding = event.KeyFinding{Quoted: true, Key: "quantity", Path: "positions[0].quantity"}
		finding, err := event.WalkKeys(in.Payload, 9997)
		startCheck(t, err)
		if finding == nil || *finding != x.a.finding {
			t.Fatal("wrong key finding")
		}
		x.cause = in.Type + ` payload: key "quantity" is stated more than once, at positions[0].quantity`
	} else {
		in.Payload = append(bytes.Clone(clean.Payload[:len(clean.Payload)-1]), []byte(`,"x":`+strings.Repeat("[", depth-1)+strings.Repeat("]", depth-1)+"}")...)
		in.PayloadHash = event.HashPayload(in.Payload)
		startCheck(t, in.Validate())
		if !json.Valid(in.Payload) || !json.Valid(clean.Payload) || bytes.Count(in.Payload, []byte("["))-bytes.Count(clean.Payload, []byte("[")) != depth-1 {
			t.Fatal("wrong depth extension")
		}
		if finding, err := event.WalkKeys(in.Payload, 10000); err != nil || finding != nil {
			t.Fatal("standalone walk failed")
		}
		if finding, err := event.WalkKeys(in.Payload, 9997); finding != nil || err == nil || err.Error() != "the line nests deeper than the 9997 levels a line may take" {
			t.Fatal("wrong live walk failure")
		}
		x.cause = in.Type + " payload cannot be walked for repeated keys, so it is refused whole"
	}
	c.diagnostic = x.cause
	x.request = encodingFrame(t, in)
	c.inputs = append(c.inputs, in)
	var wireSequence uint64
	for i := 0; i < len(x.prefix); {
		input := x.prefix[i].Envelope
		compareStartEnvelope(t, input, c.inputs[input.Sequence-1])
		i++
		var ds []event.Envelope
		for i < len(x.prefix) && x.prefix[i].Kind == journal.KindDecision {
			ds = append(ds, x.prefix[i].Envelope)
			i++
		}
		if _, ok := x.frames[input.ID]; ok || input.ID == in.ID {
			t.Fatal("duplicate input ID")
		}
		if input.Sequence == 2 && (len(ds) != 1 || ds[0].Type != event.RunApprovalAcceptedEventType || ds[0].Sequence != 1) {
			t.Fatal("missing Momentum acceptance")
		}
		x.frames[input.ID] = expectedFrame(t, input, input.Sequence, stampOriginal(t, input, ds, &wireSequence), "")
	}
	return x
}

// Splice compact bytes without asking the encoder to accept the extra
// envelope level or escape a literal ID (ADR 0014).
func encodingFrame(t *testing.T, in event.Envelope) []byte {
	raw := in.Payload
	in.Payload = json.RawMessage("0")
	header := bytes.ReplaceAll(wireBytes(t, in), []byte(`\u003c`), []byte("<"))
	key := []byte(`"payload":0`)
	if bytes.Count(header, key) != 1 {
		t.Fatal("missing payload slot")
	}
	frame := append(bytes.Replace(header, key, append([]byte(`"payload":`), raw...), 1), '\n')
	if len(frame) > transport.DefaultMaxFrameBytes || bytes.Count(frame, raw) != 1 || bytes.Count(frame, []byte("\n")) != 1 {
		t.Fatal("invalid request size or splice")
	}
	t.Logf("request %d bytes including LF", len(frame))
	return frame
}

type encodingSink struct {
	journal.SyncWriter
	attempts atomic.Int64
}

func (s *encodingSink) Sync() error {
	s.attempts.Add(1)
	return s.SyncWriter.Sync()
}

type encodingRun struct {
	*fsRun
	sinkAttempts encodingSink
	journalError string
	on           bool
	path         string
	want         []journal.Entry
}

func (x *encodingCase) openLimits(t *testing.T, on bool) *encodingRun {
	return &encodingRun{fsRun: x.newRun(t), on: on, want: x.entries(t, on)}
}

func (x *encodingCase) exerciseLimits(t *testing.T) {
	var results [2]encodingEvidence
	t.Run("replay", func(t *testing.T) {
		for i, on := range []bool{false, true} {
			results[i] = x.direct(t, on, throughReplay)
		}
	})
	t.Run("guard", func(t *testing.T) {
		for i, on := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				var healthy encodingEvidence
				if x.stated != "" {
					healthy = x.direct(t, on, healthyGuard)
				}
				got := x.direct(t, on, stoppingGuard)
				if x.stated != "" && !bytes.Equal(healthy.release, got.release) {
					t.Fatal("release differs between guards")
				}
				if results[i].journal != nil && !bytes.Equal(results[i].journal, got.journal) {
					t.Fatal("replay and guard journals differ")
				}
				results[i] = got
			})
		}
	})
	t.Run("socket", func(t *testing.T) {
		for i, on := range []bool{false, true} {
			if results[i].message == "" {
				results[i] = x.direct(t, on, throughReplay)
			}
			x.socketLimits(t, on, results[i])
		}
	})
}

// ADR 0014 allows one reply per request. Keep the read deadline and
// drain buffered and later bytes before requesting engine shutdown.
func checkEncodingEOF(t *testing.T, conn *net.UnixConn, reader *bufio.Reader) {
	t.Helper()
	startCheck(t, conn.CloseWrite())
	n, err := io.Copy(io.Discard, reader)
	if err != nil || n != 0 {
		t.Fatalf("after success: got %d extra bytes, end %v, want immediate EOF", n, err)
	}
}

func (x *encodingCase) socketLimits(t *testing.T, on bool, control encodingEvidence) {
	r := x.openLimits(t, on)
	o := x.isolated(t)
	r.path = o.logPath
	restore := r.install(t, on)
	installed := durableLogSink
	durableLogSink = func(f *os.File) journal.SyncWriter {
		r.sinkAttempts.SyncWriter = installed(f)
		return &r.sinkAttempts
	}
	ended := make(chan error, 1)
	var output bytes.Buffer
	var atReturn fsCounts
	stop := startEngineInvocation(t, func(ctx context.Context, out io.Writer) error {
		err := run(ctx, o, io.MultiWriter(out, &output))
		atReturn = r.counts()
		ended <- err
		return err
	})
	conn, err := net.DialTimeout("unix", o.socketPath, testWaitBound(t))
	startCheck(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	reader := bufio.NewReader(conn)
	write := func(frame []byte) {
		t.Helper()
		startCheck(t, conn.SetDeadline(time.Now().Add(testWaitBound(t))))
		n, err := conn.Write(frame)
		startCheck(t, err)
		if n != len(frame) {
			t.Fatalf("short request %d/%d", n, len(frame))
		}
	}
	for _, in := range x.inputs[x.startup() : len(x.inputs)-1] {
		write(append(wireBytes(t, in), '\n'))
		_, err := reader.Peek(1)
		startCheck(t, err)
		fsFlushed(t, "first byte", r.counts(), in.Sequence)
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		if !bytes.Equal(line, x.frames[in.ID]) {
			t.Fatalf("changed prefix frame at %d", in.Sequence)
		}
	}
	r.checkPrefix(t, x)
	if x.depth == 10000 {
		if control.invalid != nil {
			before := r.counts()
			write(x.request)
			line, err := reader.ReadBytes('\n')
			startCheck(t, err)
			if !bytes.Equal(line, control.invalid) || r.counts() != before || r.sinkAttempts.attempts.Load() != before.syncs || !bytes.Equal(r.prior, readFile(t, r.path)) {
				t.Fatal("invalid frame consumed input or changed evidence")
			}
			t.Logf("writer=%t invalid_frame=%d bytes", on, len(line))
		}
		later := x.next(t)
		later.Sequence = x.target().Sequence
		startCheck(t, later.Validate())
		write(encodingFrame(t, later))
		_, err := reader.Peek(1)
		startCheck(t, err)
		fsFlushed(t, "first success byte", r.counts(), later.Sequence)
		line, err := reader.ReadBytes('\n')
		startCheck(t, err)
		t.Logf("writer=%t success=%d bytes", on, len(line))
		if !bytes.Equal(line, expectedFrame(t, later, later.Sequence, nil, "")) {
			t.Fatal("wrong success after sequence reuse")
		}
		checkEncodingEOF(t, conn.(*net.UnixConn), reader)
		select {
		case err := <-ended:
			t.Fatalf("stopped before request: %v", err)
		default:
		}
		startCheck(t, conn.Close())
		startCheck(t, stop())
		restore()
		r.cleanFrameStop(t, x, later, o)
		return
	}
	write(x.request)
	var line []byte
	if x.depth != 0 {
		line, err = reader.ReadBytes('\n')
		startCheck(t, err)
		if !bytes.Equal(line, expectedFrame(t, x.target(), x.target().Sequence, nil, control.message)) {
			t.Fatalf("wrong recording error: %.350s", line)
		}
	}
	_, _ = conn.Write(append(wireBytes(t, x.next(t)), '\n'))
	extra, end := reader.ReadBytes('\n')
	if len(extra) != 0 || !errors.Is(end, io.EOF) && !errors.Is(end, syscall.ECONNRESET) {
		t.Fatalf("got %d unexpected bytes, end %v", len(extra), end)
	}
	t.Logf("writer=%t reply=%d bytes, then %v", on, len(line), end)
	r.exit = awaitRunEnd(t, ended)
	_ = stop()
	restore()
	if r.exit == nil || atReturn != r.counts() {
		t.Fatal("run did not exit on the refusal")
	}
	failed := r.checkTarget(t, x)
	if x.committed {
		fsSameFailure(t, r.exit, failed, failed.Err)
		if !strings.Contains(r.exit.Error(), "the run stops for a person to investigate") || strings.Contains(r.exit.Error(), "journal was not written") {
			t.Fatal("wrong investigation stop")
		}
	} else {
		_ = x.recording(t, r.exit, failed)
		var stopErr *recordingFailed
		if !errors.As(r.exit, &stopErr) || stopErr.Error() != control.message {
			t.Fatal("socket run lost recording stop")
		}
		if x.journalFails() {
			x.checkJoined(t, r.exit, o.logPath, control.journalError)
			names, err := os.ReadDir(filepath.Dir(o.outPath))
			startCheck(t, err)
			if len(names) != 0 || strings.Contains(output.String(), "wrote ") {
				t.Fatal("installed, retained or reported a partial journal")
			}
			return
		}
	}
	r.journal = readFile(t, o.outPath)
	x.checkJournal(t, r)
	if !bytes.Equal(r.journal, control.journal) {
		t.Fatal("installed journal differs from direct rendering")
	}
	if !strings.Contains(output.String(), fmt.Sprintf("wrote %s: %d record(s)", o.outPath, len(r.want))) || strings.Contains(r.exit.Error(), "journal was not written") {
		t.Fatal("wrong journal outcome")
	}
}
