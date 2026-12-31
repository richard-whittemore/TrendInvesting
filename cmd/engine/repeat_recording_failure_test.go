package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// A failed flush releases nothing, stops the run on the recording error
// and leaves the refused input and its mark in the end-of-run journal
// only as unconfirmed evidence (ADR 0027 §§4–5, docs/manual/engine.md,
// "An input that repeats a key").
func TestRepeatRecordingFailureStopsRun(t *testing.T) {
	failRepeatRecording(t, repeatFault{})
}

type repeatFault struct {
	operatorFirst bool
	caseVariant   bool
	zeroWrite     bool
	depth         int
	deepFirst     bool
}

// Capture the last confirmed boundary before the refused group's single
// write, including any operator delivery in this exchange (ADR 0027 §4).
type repeatDisk struct {
	failingRecordingLog
	zeroWrite         bool
	before, attempted []byte
}

func (d *repeatDisk) Write(p []byte) (int, error) {
	if d.fail && d.passes == 0 {
		d.before, d.attempted = bytes.Clone(d.Bytes()), bytes.Clone(p)
		if d.zeroWrite {
			return 0, errors.New("write failed")
		}
	}
	return d.memoryLog.Write(p)
}

type failedRepeat struct {
	*ambCase
	sent  event.Envelope
	prior journal.Recovery
	disk  *repeatDisk
	veto  journal.RepeatedKeyError
}

// Keep the position's two quantities in wire order. A deep extension
// can precede or follow the second key (ADR 0027, "How it is read").
func (fault repeatFault) snapshot(t *testing.T, c *fsCase, at time.Time) (clean, in event.Envelope, cause string) {
	t.Helper()
	snapshot := event.BrokerSnapshotPayload{AccountID: c.cfg.AccountID, AsOf: at, MarketOpen: true,
		Unreadable: []string{}, NetLiquidation: 10000, ExcessLiquidity: 10000, OpenOrders: []event.BrokerOrder{},
		Positions: []event.BrokerPosition{{InstrumentID: "AAA", Quantity: 1}}}
	clean = c.envelope(t, "broker:repeat", event.BrokerSnapshotEventType, 1, at, fsPayload(t, 1, snapshot))

	pair := `"quantity":1,"quantity":2`
	cause = clean.Type + ` payload: key "quantity" is stated more than once, at positions[0].quantity`
	if fault.caseVariant {
		pair = `"quantity":1,"Quantity":2`
		cause = clean.Type + " payload: a key is stated more than once, at positions[0].<a key>"
	}
	raw := strings.Replace(string(clean.Payload), `"quantity":1`, pair, 1)
	if fault.depth != 0 {
		child := `"x":` + strings.Repeat("[", fault.depth-1) + strings.Repeat("]", fault.depth-1)
		if fault.deepFirst {
			raw = "{" + child + "," + raw[1:]
			if fault.depth > 9997 {
				cause = clean.Type + " payload cannot be walked for repeated keys, so it is refused whole"
			}
		} else {
			raw = raw[:len(raw)-1] + "," + child + "}"
		}
	}
	if !strings.Contains(raw, pair) {
		t.Fatal("missing repeated position quantity")
	}
	in = clean
	in.Payload = []byte(raw)
	in.PayloadHash = event.HashPayload(in.Payload)
	startCheck(t, in.Validate())
	return clean, in, cause
}

// Drive an approved paper run through the guarded decider. The original
// request keeps its sent sequence even when the inbox spends it first
// (ADR 0027, "re-delivery on request").
func failRepeatRecording(t *testing.T, fault repeatFault) failedRepeat {
	t.Helper()
	c := fsOpen(t, firstFixture(t, "momentum", "empty"))
	at := time.Date(2025, 2, 3, 15, 1, 0, 0, time.UTC)
	clean, in, cause := fault.snapshot(t, c, at)

	comp := c.comp
	startCheck(t, armApproval(comp.handler, &c.approval))
	disk := &repeatDisk{zeroWrite: fault.zeroWrite}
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
	if fault.operatorFirst {
		op := writeKillSwitch(t, inbox.dir, c.cfg.AccountID, at.Add(-time.Minute), true)
		c.inputs = append(c.inputs, op.Envelope(in.Sequence, comp.strategyVersion, comp.configurationHash))
		recorded.Sequence++
		disk.passes = 1
	}
	// A fresh handler accepts the clean snapshot after exactly this
	// prefix, including the operator input when it precedes the snapshot.
	control := clean
	control.Sequence = recorded.Sequence
	twin, _ := c.control(t, append(slices.Clone(c.inputs), control))
	i := slices.IndexFunc(twin.Entries, func(e journal.Entry) bool {
		return e.Kind == journal.KindInput && e.Envelope.ID == control.ID
	})
	if i < 0 {
		t.Fatal("control did not commit the clean snapshot")
	}
	c.inputs = append(c.inputs, recorded)
	a := &ambCase{fsCase: c, clean: clean, cause: cause}
	prior := journal.Recovery{Header: log.Header(), Entries: twin.Entries[:i]}
	run, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	guard := &wireGuard{identity: servingIdentity(comp), stop: stop}
	decide := newDecider(guard, engine, rec, comp.strategyVersion, comp.configurationHash, inbox)
	disk.fail = true
	reply, err := decide(t.Context(), in)
	guard.afterReply(nil)
	var recording *recordingFailed
	var durability *journal.DurabilityError
	var refused *event.ProcessingFailedError
	if !reflect.DeepEqual(reply, event.Envelope{}) || len(forward.out) != 0 {
		t.Fatalf("released reply %q or %d recorder decisions", reply.ID, len(forward.out))
	}
	if !errors.As(err, &recording) || !errors.As(recording, &durability) || durability.Input != in.ID ||
		!errors.Is(forward.err, durability) || !rec.Failed() {
		t.Fatalf("want recording failure for %s, got %v", in.ID, err)
	}
	if !errors.As(err, &refused) || !refused.Refused || refused.InputID != in.ID || refused.InputType != in.Type || refused.Error() != a.reason() {
		t.Fatalf("want stopping refusal %q, got %v", a.reason(), err)
	}
	saysOnlyRecordingFailed(t, "decider", err)
	if !errors.Is(guard.failure(), recording) || !errors.Is(context.Cause(run), recording) {
		t.Fatalf("guard=%v, run=%v, want the recording failure", guard.failure(), context.Cause(run))
	}
	var seq *transport.SequencedError
	if errors.As(err, &seq) != fault.operatorFirst || seq != nil && seq.Sequence != in.Sequence {
		t.Fatalf("wrong confirmed sequence on %v", err)
	}
	if _, ok := rec.Committed(in.ID); ok {
		t.Fatal("recorder committed the unconfirmed refusal")
	}
	later := clean
	later.ID, later.Sequence = "broker:later", recorded.Sequence+1
	if _, err := decide(t.Context(), later); !errors.Is(err, recording) {
		t.Fatalf("later input lost the recording stop: %v", err)
	}
	guard.close()

	result := failedRepeat{ambCase: a, sent: in, prior: prior, disk: disk}
	result.checkEvidence(t, fault, rec, durability)
	return result
}

// Verify the held group and the attempted write independently of the
// restart reader, which may reject the input before seeing a mark
// (ADR 0017, ADR 0027 §§4–5).
func (f *failedRepeat) checkEvidence(t *testing.T, fault repeatFault, rec *journal.Recorder, durability *journal.DurabilityError) {
	t.Helper()
	expected := encodingCase{ambCase: f.ambCase, prefix: f.prior.Entries}
	held := expected.entries(t, false)
	compareStartEntries(t, rec.Entries(), held)
	h, err := rec.Header(f.comp.configurationHash, f.comp.strategyVersion)
	startCheck(t, err)
	var written bytes.Buffer
	startCheck(t, rec.WriteJournal(&written, h))
	ambRaw(t, f.prior.Header, held, written.Bytes(), false, event.KeyFinding{})

	disk := f.disk
	if fault.depth > 9997 {
		if !strings.Contains(durability.Error(), "exceeded max depth") || disk.attempted != nil {
			t.Fatalf("expected encoding failure before the write, got %v", durability)
		}
		_, f.prior.FinalRecordHash = ambRaw(t, f.prior.Header, f.prior.Entries, disk.Bytes(), true, event.KeyFinding{})
		return
	}
	failure := "flush: flush failed"
	if fault.zeroWrite {
		failure = "write: write failed"
	}
	var logFailure *journal.LogFailedError
	if !errors.As(durability, &logFailure) || logFailure.Err.Error() != failure {
		t.Fatalf("want %s, got %v", failure, durability)
	}
	// Independently check every line, record hash and commit before any
	// recovery. The attempted group is distinct from what survives.
	key := event.KeyFinding{Key: "quantity", Path: "positions[0].quantity", Quoted: true}
	if fault.caseVariant {
		key = event.KeyFinding{Path: "positions[0].<a key>"}
	}
	_, f.prior.FinalRecordHash = ambRaw(t, f.prior.Header, f.prior.Entries, disk.before, true, event.KeyFinding{})
	wantDisk := bytes.Join([][]byte{disk.before, disk.attempted}, nil)
	f.veto, _ = ambRaw(t, f.prior.Header, held, wantDisk, true, key)
	if fault.zeroWrite {
		wantDisk = disk.before
	}
	if !bytes.Equal(disk.Bytes(), wantDisk) {
		t.Fatal("sink bytes differ from the expected write")
	}
	if f.veto.Offset != int64(len(disk.before)) {
		t.Fatal("failed write did not start at the refused input")
	}
}

// A repeat on the input line stops restart in either order, even after
// the reader leaves a child at the durable line's depth limit (ADR 0027,
// "How it is read", docs/runbooks/durable-log.md, "A log that repeats a key").
func TestRepeatRecordingFailureRestart(t *testing.T) {
	for _, order := range []string{"repeat-first", "deep-first"} {
		t.Run(order, func(t *testing.T) {
			f := failRepeatRecording(t, repeatFault{depth: 9997, deepFirst: order == "deep-first"})
			f.checkRestart(t)
		})
	}
}

// The reader refuses a complete input before reaching the mark or commit.
// A fragment also stops the reader if it already shows the repeat
// (ADR 0027, "How it is read").
func (f failedRepeat) checkRestart(t *testing.T) {
	t.Helper()
	d := f.disk
	lines := bytes.SplitAfter(d.attempted, []byte("\n"))
	if len(lines) != 4 || len(lines[3]) != 0 {
		t.Fatal("want three complete lines in the failed flush")
	}
	input, mark, commit := lines[0], lines[1], lines[2]
	// Cut each incomplete line inside its final object, before the
	// closing brace and LF.
	for _, tc := range []struct {
		name string
		tail []byte
	}{
		{"complete-flush-bytes", d.attempted},
		{"partial-mark", bytes.Join([][]byte{input, mark[:len(mark)-2]}, nil)},
		{"partial-commit", bytes.Join([][]byte{input, mark, commit[:len(commit)-2]}, nil)},
		{"partial-input-after-repeat", input[:len(input)-2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := f.survivingLog(t, tc.tail)
			_, _, err := readLogs(opts)
			ambVeto(t, err, f.veto)
			if !strings.Contains(err.Error(), "stop for a person") || !strings.Contains(err.Error(), "do not quarantine") {
				t.Fatalf("wrong restart instruction: %v", err)
			}
		})
	}
}

// At payload depth 9998 the first finding determines the held refusal,
// but the durable line exceeds the encoder's limit in either order.
// No bytes reach the sink (docs/manual/engine.md, "An input that repeats a key").
func TestRepeatRecordingFailureDepth(t *testing.T) {
	for _, order := range []string{"repeat-first", "deep-first"} {
		t.Run(order, func(t *testing.T) {
			f := failRepeatRecording(t, repeatFault{depth: 9998, deepFirst: order == "deep-first"})
			r := readStart(t, f.disk.Bytes(), false, false)
			if !reflect.DeepEqual(r, f.prior) {
				t.Fatal("depth failure changed the last recoverable commit")
			}
		})
	}
}

// Model the bytes left after the failed write or flush. Check the whole
// file against the independently verified lines before a restart reader
// interprets any of it (ADR 0027 §§4–5).
func (f failedRepeat) survivingLog(t *testing.T, tail []byte) options {
	t.Helper()
	d := f.disk
	want := bytes.Join([][]byte{d.before, tail}, nil)
	if len(want) > d.Len() || !bytes.Equal(d.Bytes()[:len(want)], want) {
		t.Fatal("surviving bytes differ from the specified prefix")
	}
	o := f.opts
	o.logPath = filepath.Join(t.TempDir(), "previous.log")
	startCheck(t, os.WriteFile(o.logPath, d.Bytes()[:len(want)], 0o600))
	if !bytes.Equal(readFile(t, o.logPath), want) {
		t.Fatal("restart fixture differs from the verified bytes")
	}
	return o
}

// Before a second key is visible a torn input leaves only the prior
// commit recoverable. A zero-byte write leaves no tail. These retries
// describe engine behaviour only (docs/manual/restart.md, "The stop
// sentence" and "A stale sequence can leave the engine running").
func TestRepeatRecordingFailureRetry(t *testing.T) {
	for _, loss := range []string{"zero-write", "torn-input"} {
		for _, cursor := range []string{"unchanged", "operator-first"} {
			for _, source := range []string{"raw", "adapter"} {
				t.Run(loss+"/"+cursor+"/"+source, func(t *testing.T) {
					fault := repeatFault{zeroWrite: loss == "zero-write", operatorFirst: cursor == "operator-first", caseVariant: source == "adapter"}
					f := failRepeatRecording(t, fault)
					var tail []byte
					var torn *journal.TornTail
					if !fault.zeroWrite {
						first := []byte(`"quantity":1,`)
						before, _, ok := bytes.Cut(f.disk.attempted, first)
						if !ok || bytes.Contains(before, []byte("\n")) {
							t.Fatal("missing first quantity in the input line")
						}
						tail = append(bytes.Clone(before), first...)
						torn = &journal.TornTail{Offset: int64(len(f.disk.before)), Length: int64(len(tail))}
					}
					opts := f.survivingLog(t, tail)
					previous := f.prior
					previous.Torn = torn
					recovered, err := recoverLogFile(opts.logPath)
					startCheck(t, err)
					if !reflect.DeepEqual(recovered, previous) || len(journal.Refusals(recovered.Entries)) != 0 {
						t.Fatalf("want previous commit %s with tail %+v, got %s with tail %+v", previous.FinalRecordHash, torn, recovered.FinalRecordHash, recovered.Torn)
					}
					f.retry(t, recovered, fault)
				})
			}
		}
	}
}

// Replay into a new recorder and retry the saved envelope without
// resequencing. Only a contiguous retry can enter the handler (ADR 0027
// section 6, docs/manual/restart.md, "Resuming after a crash").
func (f failedRepeat) retry(t *testing.T, recovered journal.Recovery, fault repeatFault) {
	t.Helper()
	comp, err := compose(f.opts.configPath, f.opts.build, mustAsOf(t, f.opts.asOf))
	startCheck(t, err)
	startCheck(t, checkResumable(recovered, logHeader(comp), comp.configEnvelope))
	approval, err := checkRecordedApproval(f.opts, comp, recovered)
	startCheck(t, err)
	startCheck(t, armApproval(comp.handler, approval))
	var disk memoryLog
	log, err := journal.CreateLog(&disk, logHeader(comp))
	startCheck(t, err)
	rec := testRecorder(t, false, comp.handler, log)
	engine, err := replay.New(rec)
	startCheck(t, err)
	startCheck(t, resumeRun(t.Context(), engine, rec, recovered))
	next, ok := engine.Next()
	if !ok || next != f.target().Sequence || !bytes.Equal(disk.Bytes(), f.disk.before) {
		t.Fatalf("resume did not restore the committed prefix and cursor %d, got %d", f.target().Sequence, next)
	}
	in := f.sent
	if fault.caseVariant {
		in = f.adapterRetry(t, disk.Bytes())
	}
	guard := &wireGuard{identity: servingIdentity(comp)}
	defer guard.close()
	decide := newDecider(guard, engine, rec, comp.strategyVersion, comp.configurationHash, nil)
	reply, err := decide(t.Context(), in)
	if !reflect.DeepEqual(reply, event.Envelope{}) || err == nil || rec.Failed() {
		t.Fatalf("retry reply=%q error=%v recording failed=%t", reply.ID, err, rec.Failed())
	}
	committed, found := rec.Committed(in.ID)
	if fault.operatorFirst {
		want := fmt.Sprintf("non-contiguous sequence: got %d after %d", in.Sequence, in.Sequence)
		if err.Error() != want || guard.failure() != nil || found || !bytes.Equal(disk.Bytes(), f.disk.before) {
			t.Fatalf("want stale retry with no recording or stop, got %v, committed=%t, stop=%v", err, found, guard.failure())
		}
		compareStartEntries(t, rec.Entries(), f.prior.Entries)
		later := f.clean
		later.ID, later.Sequence = "broker:next", next
		if _, err := decide(t.Context(), later); err != nil || guard.failure() != nil {
			t.Fatalf("next input after stale retry: %v, stop=%v", err, guard.failure())
		}
		if len(journal.Refusals(readStart(t, disk.Bytes(), false, false).Entries)) != 0 {
			t.Fatal("durable refusal after stale retry")
		}
		return
	}
	var refused *event.ProcessingFailedError
	if !errors.As(err, &refused) || !refused.Refused || err.Error() != f.reason() || !errors.Is(guard.failure(), refused) {
		t.Fatalf("retry did not stop on the repeated key: %v, stop=%v", err, guard.failure())
	}
	if !found || committed.Refusal != f.reason() || len(committed.Decisions) != 1 ||
		!bytes.Equal(disk.Bytes(), bytes.Join([][]byte{f.disk.before, f.disk.attempted}, nil)) {
		t.Fatal("retry did not commit the original refused group byte for byte")
	}
	compareStartEnvelope(t, committed.Input, in)
	f.checkMark(t, rec.Entries(), f.reason())
}

// The adapter can save both letter cases. Its pending file and run
// evidence must pass earlier_run, and the compact retry must retain the
// hash of the original bytes (ADR 0027 section 4, docs/manual/redelivery.md).
func (f failedRepeat) adapterRetry(t *testing.T, resumed []byte) event.Envelope {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "resumed.log")
	startCheck(t, os.WriteFile(path, resumed, 0o600))
	const script = `
import json, sys
from relay import PendingInput, earlier_run
path, approval = sys.argv[1:]
pending = PendingInput(path + ".pending")
request = json.load(sys.stdin)
pending.save(request)
pending.record_run(request["id"], approval, "previous.log")
if earlier_run(pending, path) is not None:
    raise ValueError("pending input belongs to a different run")
print(json.dumps(pending.load(), separators=(",", ":"), allow_nan=False))
`
	cmd := exec.CommandContext(t.Context(), "python3", "-B", "-c", script, path, f.inputs[1].ID)
	cmd.Dir = filepath.Join("..", "..", "adapter", "ibkr")
	cmd.Stdin = bytes.NewReader(startJSON(t, f.sent))
	frame, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("adapter retry: %v: %s", err, frame)
	}
	var in event.Envelope
	startCheck(t, json.Unmarshal(frame, &in))
	compareStartEnvelope(t, in, f.sent)
	return in
}
