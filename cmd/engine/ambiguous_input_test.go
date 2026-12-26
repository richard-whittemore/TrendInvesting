package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// A paper IRA's account.broker.snapshot that repeats a key below its top
// level is refused before it is read: the engine commits it with one
// version 1 mark, applies no later input, and stops; the next start, a
// resume or a fresh run, refuses the log for a person and keeps it in
// place (ADR 0027, "How it is read"; docs/manual/restart.md, "The stop
// sentence").
func TestAnAmbiguousBrokerSnapshotStopsTheRunAndBothStarts(t *testing.T) {
	dir := t.TempDir()
	opts, cfg := paperMomentumOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	at := time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC)
	ambiguous := json.RawMessage(`{"account_id":"` + cfg.AccountID + `","as_of":"2025-02-03T15:01:00Z","market_open":true,"unreadable":[],` +
		`"net_liquidation":10000,"excess_liquidity":10000,"positions":[{"instrument_id":"SPY","quantity":1,"quantity":2}],"open_orders":[]}`)
	err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:ambiguous", at.Add(time.Minute), ambiguous)
	if want := `account.broker.snapshot payload: key "quantity" is stated more than once, at positions[0].quantity`; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("the snapshot = %v, want %s", err, want)
	}
	later := event.BrokerSnapshotPayload{AccountID: cfg.AccountID, AsOf: at.Add(2 * time.Minute), MarketOpen: true, Unreadable: []string{},
		NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	// The refused snapshot spent its sequence, so the later input is sent at
	// the next one: a refusal of it as out of order would prove nothing.
	feed.sequence++
	if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:later", at.Add(2*time.Minute), later); err == nil || strings.Contains(err.Error(), "non-contiguous sequence") {
		t.Errorf("the input after the refused snapshot = %v, want it refused because the run stopped", err)
	}
	_ = feed.client.Close()
	var failed *event.ProcessingFailedError
	if err := stop(); !errors.As(err, &failed) || !failed.Refused {
		t.Fatalf("run = %v, want the refusal to stop it", err)
	}
	assertCommittedRefusal(t, opts.logPath, "broker:ambiguous", `"quantity":1,"quantity":2`, "broker:later")

	// The committed input repeats its key, so the reader refuses the log
	// whole, before any mark is read: stop for a person, keep it in place.
	_, err = recoverLogFile(opts.logPath)
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) || repeated.Key != "quantity" {
		t.Fatalf("the log reads back as %v, want the repeated key refused", err)
	}
	for name, start := range map[string]options{"resume": momentumOptions(t, dir), "fresh run": momentumOptions(t, dir)} {
		start.mode, start.configPath = modePaper, opts.configPath
		start.outPath, start.logPath = filepath.Join(dir, "next.journal"), filepath.Join(dir, "next.log")
		if name == "resume" {
			start.resumePath = opts.logPath
		} else {
			start.asOf = "2025-02-03T21:00:00Z"
			start.approvalPath = writeJSON(t, "fresh-approval.json", event.OperatorRunApprovedPayload{
				AccountID: cfg.AccountID, PreviousLog: filepath.Base(opts.logPath), PreviousLogFinalHash: strings.Repeat("0", 64),
				ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC), Momentum: &event.MomentumStateInForce{},
			})
		}
		refuse(t, name, start, "stop for a person, keep the log unchanged")
	}
}

// A paper IRA's account.broker.snapshot or execution.fill that nests one
// level deeper than event.LivePayloadKeyDepth cannot be encoded into a log
// line, so its refusal and mark are never durable: the run stops on the
// recording failure, the log reads clean to its previous commit with no byte
// of the input, and the stop sentence, the adapter's pending input and the
// end-of-run journal, which holds the input and its version 1 mark, are the
// evidence. A resume from that log, sent the same input at its original
// sequence, stops the same way and leaves the log unchanged (ADR 0027, "How
// it is read"; docs/manual/engine.md, "An input that repeats a key"; fail
// closed, AGENTS.md).
func TestATooDeepBrokerSnapshotStopsTheRunOnTheRecordingFailure(t *testing.T) {
	testTooDeepInputStops(t, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:deep", func(cfg event.TargetWeightConfigurationPayload) string {
		return `{"account_id":"` + cfg.AccountID + `","as_of":"2025-02-03T15:01:00Z","market_open":true,"unreadable":[],` +
			`"net_liquidation":10000,"excess_liquidity":10000,"positions":[],"open_orders":[],"x":`
	})
}

func TestATooDeepFillStopsTheRunOnTheRecordingFailure(t *testing.T) {
	testTooDeepInputStops(t, event.FillEventType, event.FillTargetWeightVersion, "fill:deep", func(cfg event.TargetWeightConfigurationPayload) string {
		return `{"account_id":"` + cfg.AccountID + `","fill_id":"fill-deep","client_order_id":"tw-deep","instrument_id":"SPY",` +
			`"side":"buy","quantity":1,"price":100,"commission":0,"executed_at":"2025-02-03T15:01:00Z","x":`
	})
}

// testTooDeepInputStops sends, after the synthetic month, one input of the
// given type whose payload is head's fields and then a key nested to one
// level past event.LivePayloadKeyDepth, and checks the recording-failure
// stop, the unchanged log, and the same stop on a resume from that log.
func testTooDeepInputStops(t *testing.T, eventType string, version uint32, id string, head func(event.TargetWeightConfigurationPayload) string) {
	t.Helper()
	dir := t.TempDir()
	opts, cfg := paperMomentumOptions(t, dir)
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	before, err := recoverLogFile(opts.logPath)
	if err != nil {
		t.Fatalf("the log before the deep input reads back as %v", err)
	}
	if before.Torn != nil {
		t.Fatalf("the log before the deep input ends in a torn fragment %+v, want it to end on a commit", *before.Torn)
	}
	// The bytes, not only the recovered entries: RecoverLog returns the
	// previous commit's entries and hash even when a partial final group
	// follows it, so only the bytes show that the failed input left none.
	baseline, err := os.ReadFile(opts.logPath)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC)
	depth := event.LivePayloadKeyDepth + 1
	deep := json.RawMessage(head(cfg) + strings.Repeat("[", depth-1) + strings.Repeat("]", depth-1) + `}`)
	const sentence = "engine: recording failed, so the run stops; recover the log to see where it ends"
	// The refusal's reason is in the stop error only, never in a mark.
	reason := eventType + " payload cannot be walked for repeated keys, so it is refused whole"
	sequence := feed.sequence
	if err := feed.trySend(eventType, version, id, at.Add(time.Minute), deep); err == nil {
		t.Fatal("the too-deep input was answered, want the run stopped")
	}
	later := event.BrokerSnapshotPayload{AccountID: cfg.AccountID, AsOf: at.Add(2 * time.Minute), MarketOpen: true, Unreadable: []string{},
		NetLiquidation: 10000, ExcessLiquidity: 10000, Positions: []event.BrokerPosition{}, OpenOrders: []event.BrokerOrder{}}
	if err := feed.trySend(event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:later", at.Add(2*time.Minute), later); err == nil {
		t.Error("an input after the too-deep input was applied")
	}
	_ = feed.client.Close()
	if err := stop(); err == nil || !strings.Contains(err.Error(), sentence) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("run = %v, want it stopped with %q, giving %q", err, sentence, reason)
	}
	assertCleanTo := func(name, path string) {
		t.Helper()
		after, err := recoverLogFile(path)
		if err != nil {
			t.Fatalf("%s: the log after the deep input reads back as %v, want it clean", name, err)
		}
		if after.Torn != nil {
			t.Fatalf("%s: the log after the deep input ends in a torn fragment %+v, want no byte of the input", name, *after.Torn)
		}
		if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, baseline) {
			t.Fatalf("%s: the log after the deep input is not byte for byte the log before it (%v), want no byte of the input", name, err)
		}
		if len(after.Entries) != len(before.Entries) || after.FinalRecordHash != before.FinalRecordHash {
			t.Fatalf("%s: the log holds %d entries ending %s after the deep input, want the %d before it ending %s",
				name, len(after.Entries), after.FinalRecordHash, len(before.Entries), before.FinalRecordHash)
		}
		for _, entry := range after.Entries {
			if entry.Envelope.ID == id || entry.Envelope.Type == event.InputRefusedEventType {
				t.Fatalf("%s: the log holds %s %s, want nothing of the deep input durable", name, entry.Envelope.Type, entry.Envelope.ID)
			}
		}
	}
	assertCleanTo("first run", opts.logPath)
	assertJournalHoldsRefusal(t, "first run", opts.outPath, id, deep)
	stopped, err := os.ReadFile(opts.logPath)
	if err != nil {
		t.Fatal(err)
	}

	// The log reads clean, so a resume starts on it; the adapter's pending
	// input, resent at its original sequence, stops the resumed run the same
	// way, and neither log gains a byte of it.
	resume := momentumOptions(t, dir)
	resume.mode, resume.configPath, resume.resumePath = modePaper, opts.configPath, opts.logPath
	resume.outPath, resume.logPath = filepath.Join(dir, "resume.journal"), filepath.Join(dir, "resume.log")
	stop = startEngine(t, resume)
	feed = newMomentumFeed(t, resume.socketPath, cfg, "test-build", sequence)
	if err := feed.trySend(eventType, version, id, at.Add(time.Minute), deep); err == nil {
		t.Fatal("the resumed run answered the too-deep input, want it stopped")
	}
	_ = feed.client.Close()
	if err := stop(); err == nil || !strings.Contains(err.Error(), sentence) || !strings.Contains(err.Error(), reason) {
		t.Fatalf("resumed run = %v, want it stopped with %q, giving %q", err, sentence, reason)
	}
	if now, err := os.ReadFile(opts.logPath); err != nil || !bytes.Equal(now, stopped) {
		t.Errorf("the resumed run changed the stopped log (%v), want it byte-identical", err)
	}
	assertCleanTo("resume", resume.logPath)
	assertJournalHoldsRefusal(t, "resume", resume.outPath, id, deep)
}

// assertCommittedRefusal reads the durable log at path line by line, apart
// from the reader that refuses it, and checks that the log's last group is
// the input id, holding payload's bytes, then exactly one version 1
// strategy.input.refused mark for it, then the commit naming that mark's
// sequence and record hash, and that no input named later is in the log
// (ADR 0027, "How it is read").
func assertCommittedRefusal(t *testing.T, path, id, payload, later string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the log: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if strings.Contains(string(raw), `"id":"`+later+`"`) {
		t.Fatalf("the log holds %s, want nothing after the refused input", later)
	}
	if len(lines) < 4 {
		t.Fatalf("the log has %d lines, want a header and the refused group", len(lines))
	}
	input, mark, commit := lines[len(lines)-3], lines[len(lines)-2], lines[len(lines)-1]
	if !strings.Contains(input, `"kind":"input"`) || !strings.Contains(input, `"id":"`+id+`"`) || !strings.Contains(input, payload) {
		t.Fatalf("the third-last line is %.300s, want the input %s with its bytes %s", input, id, payload)
	}
	var m struct {
		Record *struct {
			Sequence uint64 `json:"sequence"`
			Kind     string `json:"kind"`
			Envelope struct {
				Type          string          `json:"type"`
				SchemaVersion uint32          `json:"schema_version"`
				Payload       json.RawMessage `json:"payload"`
			} `json:"envelope"`
			RecordHash string `json:"record_hash"`
		} `json:"record"`
	}
	var refused event.InputRefusedPayload
	if err := json.Unmarshal([]byte(mark), &m); err != nil || m.Record == nil || m.Record.Kind != journal.KindDecision ||
		m.Record.Envelope.Type != event.InputRefusedEventType || m.Record.Envelope.SchemaVersion != 1 ||
		json.Unmarshal(m.Record.Envelope.Payload, &refused) != nil || refused.InputID != id {
		t.Fatalf("the second-last line is %.300s (%v), want one version 1 refusal mark for %s", mark, err, id)
	}
	var c struct {
		Commit *struct {
			Sequence   uint64 `json:"sequence"`
			RecordHash string `json:"record_hash"`
		} `json:"commit"`
	}
	if err := json.Unmarshal([]byte(commit), &c); err != nil || c.Commit == nil || c.Commit.Sequence != m.Record.Sequence || c.Commit.RecordHash != m.Record.RecordHash {
		t.Fatalf("the last line is %.300s (%v), want the commit of the mark at sequence %d", commit, err, m.Record.Sequence)
	}
}

// A paper IRA's account.broker.snapshot that repeats a key, caught while its
// group is still being written to the durable log, overlaps three stops: the
// decision passes its deadline and the wire abandons it, and the next frame
// on the same connection repeats a top-level key while that decision still
// runs. The run reads no later input, the abandoned decision still commits
// the snapshot with its one version 1 mark, the end-of-run journal keeps
// both, and the run's stop cause names the frame refused while a decision
// ran. The next start, a resume or a fresh run, refuses the log for a person
// and keeps it in place, never starting on it (ADR 0014; ADR 0025, point 3;
// ADR 0027, "How it is read"; docs/manual/restart.md, "The stop sentence").
func TestAnAmbiguousBrokerSnapshotOverlappingAStopStopsForAPerson(t *testing.T) {
	sink := holdingSink{hold: &atomic.Bool{}, entered: make(chan struct{}), release: make(chan struct{})}
	original := durableLogSink
	durableLogSink = func(file *os.File) journal.SyncWriter { sink.SyncWriter = file; return sink }
	t.Cleanup(func() { durableLogSink = original })
	var once sync.Once
	release := func() { once.Do(func() { close(sink.release) }) }
	t.Cleanup(release)

	dir := t.TempDir()
	opts, cfg := paperMomentumOptions(t, dir)
	// Long enough for every input of the month on a loaded machine; only the
	// held snapshot is meant to pass it.
	opts.decisionTimeout = 3 * time.Second
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	_ = feed.client.Close()
	conn, replies := dialAfterClose(t, opts.socketPath)
	exchange := func(what string, frame []byte) transport.Response {
		t.Helper()
		if _, err := conn.Write(frame); err != nil {
			t.Fatalf("write %s: %v", what, err)
		}
		line, err := replies.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read the reply to %s: %v", what, err)
		}
		var reply transport.Response
		if err := json.Unmarshal(line, &reply); err != nil || reply.Error == nil {
			t.Fatalf("the reply to %s is %.300s (%v), want an error", what, line, err)
		}
		return reply
	}

	at := time.Date(2025, time.February, 3, 15, 0, 0, 0, time.UTC)
	ambiguous := json.RawMessage(`{"account_id":"` + cfg.AccountID + `","as_of":"2025-02-03T15:01:00Z","market_open":true,"unreadable":[],` +
		`"net_liquidation":10000,"excess_liquidity":10000,"positions":[{"instrument_id":"SPY","quantity":1,"quantity":2}],"open_orders":[]}`)
	held := rawFrame(t, feed, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:ambiguous", at.Add(time.Minute), ambiguous)
	sink.hold.Store(true)
	timedOut := make(chan transport.Response, 1)
	go func() {
		// Only this goroutine touches the connection until its reply arrives.
		_, _ = conn.Write(held)
		line, err := replies.ReadBytes('\n')
		var reply transport.Response
		if err != nil || json.Unmarshal(line, &reply) != nil {
			reply = transport.Response{}
		}
		timedOut <- reply
	}()
	select {
	case <-sink.entered:
	case <-time.After(testWaitBound(t)):
		t.Fatal("the ambiguous snapshot never reached the durable log")
	}
	// The wire gives the decision up at its deadline while its group is still
	// being written.
	select {
	case reply := <-timedOut:
		if reply.Error == nil || reply.Error.Code != transport.CodeTimeout || reply.Error.CausationID != "broker:ambiguous" {
			t.Fatalf("the reply to the held snapshot is %+v, want its timeout", reply.Error)
		}
	case <-time.After(testWaitBound(t)):
		t.Fatal("the held snapshot was never given up")
	}
	// The next frame on that connection repeats a top-level key while the
	// abandoned decision still holds the guard.
	if reply := exchange("the duplicate frame", []byte(`{"id":"a","id":"b"}`+"\n")); reply.Error.Code != transport.CodeInvalidFrame || reply.Error.Message != "duplicate top-level JSON key" {
		t.Fatalf("the duplicate frame was answered %+v, want the duplicate-key refusal", reply.Error)
	}
	later := json.RawMessage(`{"account_id":"` + cfg.AccountID + `","as_of":"2025-02-03T15:02:00Z","market_open":true,"unreadable":[],` +
		`"net_liquidation":10000,"excess_liquidity":10000,"positions":[],"open_orders":[]}`)
	feed.sequence++
	// The write may fail once the connection has ended; only a reply would
	// prove the stopped run read the input.
	_, _ = conn.Write(rawFrame(t, feed, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:later", at.Add(2*time.Minute), later))
	if line, err := replies.ReadBytes('\n'); err == nil || len(line) != 0 {
		t.Fatalf("the input after the duplicate frame was answered %.300s (%v), want the connection ended unread", line, err)
	}
	_ = conn.Close()

	// Released, the abandoned decision finishes recording the snapshot and
	// its refusal before the run ends.
	release()
	err := stop()
	if !errors.Is(err, errRefusedDuringDecision) || !strings.Contains(err.Error(), "duplicate top-level JSON key") {
		t.Fatalf("run = %v, want it stopped by the frame refused while the snapshot's decision ran", err)
	}
	assertCommittedRefusal(t, opts.logPath, "broker:ambiguous", `"quantity":1,"quantity":2`, "broker:later")
	// The end-of-run journal is written and keeps the snapshot's bytes and its
	// mark, and its reader refuses it for the same repeated key.
	written, err := os.ReadFile(opts.outPath)
	if err != nil {
		t.Fatalf("read the end-of-run journal: %v", err)
	}
	if _, _, err := journal.Read(bytes.NewReader(written)); !errors.As(err, new(*journal.RepeatedKeyError)) {
		t.Errorf("the end-of-run journal reads back as %v, want the repeated key refused", err)
	}
	if !bytes.Contains(written, ambiguous) || !bytes.Contains(written, []byte(`"type":"`+event.InputRefusedEventType+`"`)) {
		t.Errorf("the end-of-run journal lacks the snapshot's bytes or its refusal mark, want both kept")
	}
	stopped, err := os.ReadFile(opts.logPath)
	if err != nil {
		t.Fatal(err)
	}

	// The committed snapshot repeats its key, so the reader refuses the log
	// whole: stop for a person, keep it in place, and neither start may begin.
	_, err = recoverLogFile(opts.logPath)
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) || repeated.Key != "quantity" {
		t.Fatalf("the log reads back as %v, want the repeated key refused", err)
	}
	for name, start := range map[string]options{"resume": momentumOptions(t, dir), "fresh run": momentumOptions(t, dir)} {
		start.mode, start.configPath = modePaper, opts.configPath
		start.outPath, start.logPath = filepath.Join(dir, "next.journal"), filepath.Join(dir, "next.log")
		if name == "resume" {
			start.resumePath = opts.logPath
		} else {
			start.asOf = "2025-02-03T21:00:00Z"
			start.approvalPath = writeJSON(t, "fresh-approval.json", event.OperatorRunApprovedPayload{
				AccountID: cfg.AccountID, PreviousLog: filepath.Base(opts.logPath), PreviousLogFinalHash: strings.Repeat("0", 64),
				ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC), Momentum: &event.MomentumStateInForce{},
			})
		}
		refuse(t, name, start, "stop for a person, keep the log unchanged")
	}
	if now, err := os.ReadFile(opts.logPath); err != nil || !bytes.Equal(now, stopped) {
		t.Errorf("a start changed the stopped log (%v), want it byte-identical", err)
	}
}
