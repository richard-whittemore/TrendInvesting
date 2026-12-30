package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// An operator.rebalance.cleared in the operator inbox that repeats a field,
// at the record's top level or in its payload, spelled plainly or with an
// escape, is refused by the inbox before it is recorded, as is one whose
// field differs from the tool's only in letter case: the run stops at that
// file with its diagnostic, neither it nor any later file is noted or
// passed, and nothing is committed, so the durable log is byte for byte the
// log before it (ADR 0027, amendment "re-delivery on request";
// docs/manual/engine.md, "An input that repeats a key"; docs/manual/operator.md,
// "After the tool has written it").
func TestAnAmbiguousClearanceInTheInboxStopsTheDeliveryWithNothingCommitted(t *testing.T) {
	for _, c := range []struct{ name, field, replacement, want string }{
		{"RepeatedRecordField", `"type":`, `"type":"operator.unknown","type":`, `duplicate field "type"`},
		{"EscapedRepeatedRecordField", `"type":`, `"t\u0079pe":"operator.unknown","type":`, `duplicate field "type"`},
		{"RepeatedPayloadField", `"decision_id":`, `"decision_id":"decision-other","decision_id":`, `duplicate field "decision_id"`},
		{"CaseVariantPayloadField", `"decision_id":`, `"Decision_id":`, `unknown field "Decision_id"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			opts := inboxOptions(t, dir)
			stop := startEngine(t, opts)
			feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
			feed.sessions(0, 1)
			before := readFile(t, opts.logPath)

			cleared, err := operator.RebalanceCleared(event.RebalanceClearedPayload{
				AccountID: "joint", AsOf: boostSession(1).Add(-2 * time.Hour), DecisionID: "decision-synthetic",
				ClientOrderIDs: []string{"tw-A"}, Operator: "owner", Detail: "test",
			})
			if err != nil {
				t.Fatal(err)
			}
			raw := string(cleared.Encode())
			if strings.Count(raw, c.field) != 1 {
				t.Fatalf("the clearance %s does not state %s once", raw, c.field)
			}
			writeFile(t, filepath.Join(opts.operatorDir, cleared.FileName()), strings.Replace(raw, c.field, c.replacement, 1))
			later := writeKillSwitch(t, opts.operatorDir, "joint", boostSession(1).Add(-time.Hour), true)
			if later.FileName() <= cleared.FileName() {
				t.Fatalf("the later record %s does not sort after the clearance %s", later.FileName(), cleared.FileName())
			}

			at := boostSession(1)
			if err := feed.trySend(event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, "mark:after", at,
				event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: boostClose(1), Source: event.AdapterIBKR}); err == nil {
				t.Fatal("the adapter's input after the ambiguous clearance was answered, want the run stopped")
			}
			_ = feed.client.Close()
			err = stop()
			requireText(t, err, "engine: operator record "+cleared.FileName()+" cannot be decoded", cleared.ID, c.want,
				"so it is not settled and the run stops for a person to investigate")

			if !bytes.Equal(readFile(t, opts.logPath), before) {
				t.Fatal("the durable log changed after the ambiguous clearance, want nothing committed")
			}
			for _, name := range []string{cleared.FileName(), later.FileName()} {
				for _, suffix := range []string{deliveredSuffix, refusedSuffix} {
					if _, err := os.Stat(noteFor(opts.operatorDir, name, suffix)); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("a %s note was written for %s (%v), want every file from the ambiguous one on left pending", suffix, name, err)
					}
				}
			}
		})
	}
}

// oversizedIDFrame encodes one request as rawFrame does, except that every
// '<' stays a literal byte, as an adapter that does not escape it would send
// it: json.Marshal escapes it, which would put the request past the frame
// limit before it reached the engine.
func oversizedIDFrame(t *testing.T, feed *momentumFeed, id string, at time.Time, payload json.RawMessage) []byte {
	t.Helper()
	frame := bytes.ReplaceAll(rawFrame(t, feed, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, id, at, payload), []byte(`\u003c`), []byte("<"))
	if len(frame) > transport.DefaultMaxFrameBytes {
		t.Fatalf("the request is %d bytes, want it within the %d-byte frame limit", len(frame), transport.DefaultMaxFrameBytes)
	}
	return frame
}

// requireBriefText fails t unless err's text holds every part, quoting only
// the start of an error that may echo an ID hundreds of kilobytes long.
func requireBriefText(t *testing.T, err error, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("want %q in %.300v", part, err)
		}
	}
}

// A paper IRA's account.broker.snapshot that repeats a key, sent on the raw
// socket under an ID of about 600,000 bytes, is refused and stops the run,
// but its error reply, which echoes the ID, is past the reply frame limit,
// so no error frame is delivered and the connection ends. What else
// survives depends on the ID's bytes (ADR 0014; ADR 0018; ADR 0027, "How it
// is read"; docs/manual/restart.md, "The stop sentence"):
//
//   - plain ASCII: the refusal group, the input and its one version 1 mark,
//     is committed, the end-of-run journal is installed, and the next start,
//     a resume or a fresh run, refuses the log for a person;
//   - literal '<': the mark's payload is encoded escaping each '<' six bytes
//     long, so its line is past the durable log's 8 MiB line and the group is
//     refused before any byte is written, and the end-of-run journal, whose
//     line is as long, is not installed. The run's error joins the recording
//     failure and the journal-write failure, and the log reads clean to the
//     previous commit with no refusal mark: the stop error and the adapter's
//     pending input are the only evidence.
//
// No decision is released in either.
func TestAnAmbiguousBrokerSnapshotUnderAnOversizedIDStopsWithNoReply(t *testing.T) {
	const idBytes = 600_000
	for _, c := range []struct {
		name      string
		fill      string
		committed bool
	}{
		{"PlainASCII", "a", true},
		{"LiteralLessThan", "<", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := startDeepRun(t)
			opts, cfg, feed, conn, replies, stop := run.opts, run.cfg, run.feed, run.conn, run.replies, run.stop
			before, err := recoverLogFile(opts.logPath)
			if err != nil || before.Torn != nil {
				t.Fatalf("the log before the snapshot reads back as torn %v (%v), want it to end on a commit", before.Torn, err)
			}
			baseline := readFile(t, opts.logPath)

			id := "broker:" + strings.Repeat(c.fill, idBytes)
			at := time.Date(2025, time.February, 3, 15, 1, 0, 0, time.UTC)
			ambiguous := json.RawMessage(`{"account_id":"` + cfg.AccountID + `","as_of":"2025-02-03T15:01:00Z","market_open":true,"unreadable":[],` +
				`"net_liquidation":10000,"excess_liquidity":10000,"positions":[{"instrument_id":"SPY","quantity":1,"quantity":2}],"open_orders":[]}`)
			if _, err := conn.Write(oversizedIDFrame(t, feed, id, at, ambiguous)); err != nil {
				t.Fatalf("send the snapshot: %v", err)
			}
			// A later input follows on the same connection. The write may
			// fail once the connection has ended; only a reply, or a commit
			// of the later input, would prove the stopped run read it.
			later := json.RawMessage(`{"account_id":"` + cfg.AccountID + `","as_of":"2025-02-03T15:02:00Z","market_open":true,"unreadable":[],` +
				`"net_liquidation":10000,"excess_liquidity":10000,"positions":[],"open_orders":[]}`)
			feed.sequence++
			_, _ = conn.Write(rawFrame(t, feed, event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, "broker:later", at.Add(2*time.Minute), later))
			// The connection must end by the server closing it: EOF, or a
			// reset when the close drops the unread later input (Linux Unix
			// sockets). A read deadline timeout, or any other error, would
			// mean it was kept open without a reply.
			if line, err := replies.ReadBytes('\n'); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) || len(line) != 0 {
				t.Fatalf("the snapshot was answered %.300s (%v), want no frame and the connection ended by the server", line, err)
			}
			_ = conn.Close()
			err = stop()

			if !c.committed {
				const recording = "engine: recording failed, so the run stops; recover the log to see where it ends"
				unwritten := "engine: the journal was not written; the durable log " + opts.logPath + " holds the decisions committed before the failure"
				requireBriefText(t, err, recording, "durable log group", unwritten, "Read scans at most")
				if _, err := os.Stat(opts.outPath); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("the end-of-run journal: stat = %v, want none installed", err)
				}
				if !bytes.Equal(readFile(t, opts.logPath), baseline) {
					t.Fatal("the log after the refused group is not byte for byte the log before it, want no byte of the group")
				}
				after, err := recoverLogFile(opts.logPath)
				if err != nil || after.Torn != nil || len(after.Entries) != len(before.Entries) || after.FinalRecordHash != before.FinalRecordHash {
					t.Fatalf("the log after the refused group recovers %d entries ending %s, torn %v (%.300v), want the %d before it ending %s",
						len(after.Entries), after.FinalRecordHash, after.Torn, err, len(before.Entries), before.FinalRecordHash)
				}
				for _, entry := range after.Entries {
					if entry.Envelope.ID == id || entry.Envelope.Type == event.InputRefusedEventType {
						t.Fatalf("the recovered log holds %s, want neither the snapshot nor a refusal mark", entry.Envelope.Type)
					}
				}
				return
			}

			var failed *event.ProcessingFailedError
			if !errors.As(err, &failed) || !failed.Refused {
				t.Fatalf("run = %.300v, want the refusal to stop it", err)
			}
			// The refused group is the input then its one mark: no decision
			// between them, and none after.
			assertCommittedRefusal(t, opts.logPath, id, `"quantity":1,"quantity":2`, "broker:later")
			written := readFile(t, opts.outPath)
			if _, _, err := journal.Read(bytes.NewReader(written)); !errors.As(err, new(*journal.RepeatedKeyError)) {
				t.Errorf("the end-of-run journal reads back as %.300v, want it installed and its repeated key refused", err)
			}
			if !bytes.Contains(written, ambiguous) || !bytes.Contains(written, []byte(`"type":"`+event.InputRefusedEventType+`"`)) {
				t.Error("the end-of-run journal lacks the snapshot's bytes or its refusal mark, want both kept")
			}
			stopped := readFile(t, opts.logPath)
			_, err = recoverLogFile(opts.logPath)
			var repeated *journal.RepeatedKeyError
			if !errors.As(err, &repeated) || repeated.Key != "quantity" {
				t.Fatalf("the log reads back as %.300v, want the repeated key refused", err)
			}
			assertBothStartsRefuse(t, opts, momentumOptions, "2025-02-03T21:00:00Z", event.OperatorRunApprovedPayload{
				AccountID: cfg.AccountID, ApprovedBy: "owner", ApprovedAt: time.Date(2025, time.February, 4, 13, 0, 0, 0, time.UTC),
				Momentum: &event.MomentumStateInForce{},
			})
			if !bytes.Equal(readFile(t, opts.logPath), stopped) {
				t.Error("a start changed the stopped log, want it byte-identical")
			}
		})
	}
}
