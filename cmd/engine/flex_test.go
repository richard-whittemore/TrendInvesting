package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// The Flex ledger seam (ADR 0019, amended 2026-10-21): before each adapter
// input, the engine delivers every ledger record and the reader's latest
// status not yet journalled in this run, as inputs at the next sequences,
// each checked as the reader writes it.

const flexHash = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// ledgerRecord is a ledger line as the Flex reader writes it: a synthetic
// deposit, IBKR's transaction id, on a made-up day.
func ledgerRecord(id string) string {
	return `{"event_time": "2026-06-02T04:00:00Z", "id": "ibkr-flex:` + id + `", "payload": {"amount": 1000.0, "as_of": "2026-06-02T04:00:00Z", "currency": "USD", "equity_before": 20000.0, "transaction_id": "` + id + `"}, "schema_version": 2, "source": "ibkr-flex", "type": "account.cash-movement"}` + "\n"
}

const readStatus = `{"checked_at": "2026-06-03T01:30:00Z", "covered_to": "20260601", "state": "read", "written": 1}` + "\n"

// instanceDirs lays out a server's state for instance: its engine's state
// directory, holding the durable log at logPath, and its Flex directory,
// holding the ledger at ledgerPath.
func instanceDirs(t testing.TB, instance string) (logPath, ledgerPath string) {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{filepath.Join(root, "engines", instance), filepath.Join(root, "flex", instance)} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(root, "engines", instance, "run-1.log"), filepath.Join(root, "flex", instance, "cash-movements.jsonl")
}

func writeFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}

// flexWiring is a decider over an accepting handler with ledgerPath's
// ledger delivered before each adapter input, its output in out.
func flexWiring(t testing.TB, logPath, ledgerPath string, recovered *journal.Recovery, out *bytes.Buffer) (func(event.Envelope) (event.Envelope, error), *journal.Recorder) {
	t.Helper()
	accepting := replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) { return nil, nil })
	engine, recorder, err := durableWiring(t, logPath, flexHash, accepting, recovered)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, recovered, out)
	if err != nil {
		t.Fatal(err)
	}
	ledger.recorder = recorder
	if recovered == nil {
		// The run's own first input, as the configuration is: the
		// engine's cursor then names the next sequence.
		if _, err := engine.Apply(context.Background(), adapterInput(t, "configuration", 1, flexHash)); err != nil {
			t.Fatal(err)
		}
	}
	decide := newDecider(&wireGuard{ledger: ledger}, engine, recorder, "test", flexHash, nil)
	return func(in event.Envelope) (event.Envelope, error) { return decide(context.Background(), in) }, recorder
}

func inputIDs(recorder *journal.Recorder) []string {
	var ids []string
	for _, e := range recorder.Entries() {
		if e.Kind == journal.KindInput {
			ids = append(ids, e.Envelope.ID)
		}
	}
	return ids
}

func TestTheLedgerAndTheStatusAreDeliveredBeforeTheAdapterInput(t *testing.T) {
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	writeFile(t, ledgerPath, ledgerRecord("T1"))
	writeFile(t, ledgerPath+".status.json", readStatus)
	decide, recorder := flexWiring(t, logPath, ledgerPath, nil, &bytes.Buffer{})

	reply, err := decide(adapterInput(t, "adapter:1", 2, flexHash))
	if err != nil || reply.Sequence != 4 {
		t.Fatalf("reply at %d, %v; want the adapter's input at 4, after the record and the status", reply.Sequence, err)
	}
	ids := inputIDs(recorder)
	if len(ids) != 4 || ids[1] != "ibkr-flex:T1" || !strings.HasPrefix(ids[2], "ibkr-flex-status:") || ids[3] != "adapter:1" {
		t.Fatalf("inputs %v", ids)
	}
	movement := recorder.Entries()[1].Envelope
	if movement.Type != event.CashMovementEventType || movement.SchemaVersion != event.CashMovementTransferVersion || movement.Source != event.FlexSource {
		t.Errorf("the record's envelope: %+v", movement)
	}
	var p event.CashMovementPayload
	if err := json.Unmarshal(movement.Payload, &p); err != nil || p.Amount != 1000 || p.TransactionID != "T1" {
		t.Errorf("payload %+v, %v", p, err)
	}
	var status event.FlexStatusPayload
	if err := json.Unmarshal(recorder.Entries()[2].Envelope.Payload, &status); err != nil || status.AccountID != "joint" || status.CoveredTo != "20260601" {
		t.Errorf("status %+v, %v", status, err)
	}

	// Nothing new: the next input is recorded where it was sent.
	if reply, err := decide(adapterInput(t, "adapter:2", 5, flexHash)); err != nil || reply.Sequence != 5 {
		t.Fatalf("reply at %d, %v", reply.Sequence, err)
	}
	// The reader writes another transfer, and a new status: both go next.
	appendFile(t, ledgerPath, ledgerRecord("T2"))
	writeFile(t, ledgerPath+".status.json", strings.Replace(readStatus, "01:30", "01:31", 1))
	if reply, err := decide(adapterInput(t, "adapter:3", 6, flexHash)); err != nil || reply.Sequence != 8 {
		t.Fatalf("reply at %d, %v", reply.Sequence, err)
	}
	if ids := inputIDs(recorder); len(ids) != 8 || ids[5] != "ibkr-flex:T2" {
		t.Errorf("inputs %v", ids)
	}
}

func TestAnAdapterInputMovedByFlexInputsIsAnsweredAgain(t *testing.T) {
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	writeFile(t, ledgerPath, ledgerRecord("T1"))
	decide, recorder := flexWiring(t, logPath, ledgerPath, nil, &bytes.Buffer{})
	first, err := decide(adapterInput(t, "adapter:1", 2, flexHash))
	if err != nil || first.Sequence != 3 {
		t.Fatalf("reply at %d, %v", first.Sequence, err)
	}
	again, err := decide(adapterInput(t, "adapter:1", 2, flexHash))
	if err != nil || !bytes.Equal(event.CanonicalEnvelopeBytes(first), event.CanonicalEnvelopeBytes(again)) {
		t.Fatalf("sent again: %v", err)
	}
	if len(recorder.Entries()) != 3 {
		t.Errorf("nothing is recorded twice: %v", inputIDs(recorder))
	}
	// Resumed, the log's Flex inputs moved the adapter's input, so it is
	// answered at the sequence it was sent with.
	recovery := recoverFile(t, logPath)
	nextLog := filepath.Join(filepath.Dir(logPath), "run-2.log")
	resumed, recorder := flexWiring(t, nextLog, ledgerPath, &recovery, &bytes.Buffer{})
	if _, err := resumed(adapterInput(t, "adapter:1", 2, flexHash)); err != nil {
		t.Fatalf("after a restart: %v", err)
	}
	if ids := inputIDs(recorder); len(ids) != 3 {
		t.Errorf("a resumed run delivers nothing it holds: %v", ids)
	}
}

func TestALedgerLineNotAsTheReaderWritesItDeliversNothingFromTheLedger(t *testing.T) {
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	writeFile(t, ledgerPath, ledgerRecord("T1")+"not a record\n")
	writeFile(t, ledgerPath+".status.json", readStatus)
	out := &bytes.Buffer{}
	decide, recorder := flexWiring(t, logPath, ledgerPath, nil, out)
	if _, err := decide(adapterInput(t, "adapter:1", 2, flexHash)); err != nil {
		t.Fatal(err)
	}
	if _, err := decide(adapterInput(t, "adapter:2", 4, flexHash)); err != nil {
		t.Fatal(err)
	}
	for _, id := range inputIDs(recorder) {
		if strings.HasPrefix(id, "ibkr-flex:") {
			t.Errorf("a record of a refused ledger was delivered: %s", id)
		}
	}
	if got := strings.Count(out.String(), "line 2"); got != 1 {
		t.Errorf("the refusal is said once, naming the line: %q", out.String())
	}
}

func TestInexactFlexLedgerDeliversCostsButNoTransfers(t *testing.T) {
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	inexact := strings.Replace(ledgerRecord("T2"), "1000.0", "1.0049999999999999", 1)
	writeFile(t, ledgerPath, ledgerRecord("T1")+inexact)
	writeFile(t, filepath.Join(filepath.Dir(ledgerPath), "costs.jsonl"), costRecord("C1", false))
	out := &bytes.Buffer{}
	decide, recorder := flexWiring(t, logPath, ledgerPath, nil, out)
	if _, err := decide(adapterInput(t, "adapter:1", 2, flexHash)); err != nil {
		t.Fatal(err)
	}
	if ids := inputIDs(recorder); !slices.Equal(ids, []string{"configuration", "ibkr-flex:C1", "adapter:1"}) {
		t.Errorf("want the cost and neither transfer, got %q", ids)
	}
	if !strings.Contains(out.String(), "the Flex ledger line 2") {
		t.Errorf("refusal does not name the inexact line: %q", out.String())
	}
}

func TestALedgerOrCostsLineNotUTF8DeliversNothingFromItsLedger(t *testing.T) {
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	writeFile(t, ledgerPath, ledgerRecord("T1")+ledgerRecord("T\xff2"))
	writeFile(t, filepath.Join(filepath.Dir(ledgerPath), "costs.jsonl"), costRecord("C1", false)+costRecord("C\xff2", false))
	out := &bytes.Buffer{}
	decide, recorder := flexWiring(t, logPath, ledgerPath, nil, out)
	if _, err := decide(adapterInput(t, "adapter:1", 2, flexHash)); err != nil {
		t.Fatal(err)
	}
	if ids := inputIDs(recorder); !slices.Equal(ids, []string{"configuration", "adapter:1"}) {
		t.Errorf("no record of either ledger is delivered: %q", ids)
	}
	for _, said := range []string{"the Flex ledger line 2", "costs ledger line 2"} {
		if !strings.Contains(out.String(), said) {
			t.Errorf("the refusal names the line (%s): %q", said, out.String())
		}
	}
}

func TestTheLedgerMustBeTheInstances(t *testing.T) {
	logPath, _ := instanceDirs(t, "trad-ira")
	_, other := instanceDirs(t, "roth-ira")
	comp := composition{accountID: "ira", strategyVersion: "test", configurationHash: flexHash}
	if _, err := openFlexLedger(options{logPath: logPath, cashLedger: other, mode: modePaper}, comp, nil, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "roth-ira") {
		t.Errorf("another instance's ledger: %v", err)
	}
	if _, err := openFlexLedger(options{logPath: logPath, cashLedger: filepath.Join(t.TempDir(), "missing", "cash-movements.jsonl"), mode: modePaper}, comp, nil, &bytes.Buffer{}); err == nil {
		t.Errorf("a ledger whose folder is missing is refused")
	}
	if _, err := openFlexLedger(options{logPath: logPath, cashLedger: other, mode: modePaper}, composition{strategyVersion: "test"}, nil, &bytes.Buffer{}); err == nil {
		t.Errorf("a composition naming no account reads no ledger")
	}
	mine := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(logPath))), "flex", "trad-ira", "cash-movements.jsonl")
	if _, err := openFlexLedger(options{logPath: logPath, cashLedger: mine, mode: modePaper}, comp, nil, &bytes.Buffer{}); err != nil {
		t.Errorf("the instance's own ledger, not yet written: %v", err)
	}
}

func TestAStatusIsNeverNewerThanTheLedgerItIsDeliveredWith(t *testing.T) {
	// The reader writes its ledger, then its status saying "read", under
	// its own lock, which the engine does not take. The engine reads the
	// status first and the ledger after it, so a reading that finishes
	// between the two reads can only add records, never deliver a status
	// covering a day whose transfers the ledger read lacked (ADR 0019,
	// amended 2026-10-21).
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	old := strings.Replace(readStatus, "20260601", "20260531", 1)
	writeFile(t, ledgerPath, ledgerRecord("T1"))
	writeFile(t, ledgerPath+".status.json", old)
	l, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	finished := false
	l.readFile = func(path string) ([]byte, error) {
		raw, err := os.ReadFile(path) // #nosec G304 -- the test's own temporary files.
		if !finished {
			// The reader finishes a reading the moment the engine has read
			// its first file: a new transfer, then the status covering it.
			finished = true
			appendFile(t, ledgerPath, ledgerRecord("T2"))
			writeFile(t, ledgerPath+".status.json", readStatus)
		}
		return raw, err
	}
	var covered string
	var transfers []string
	pending := l.pending()
	for _, e := range pending {
		switch e.Type {
		case event.FlexStatusEventType:
			var p event.FlexStatusPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			covered = p.CoveredTo
		case event.CashMovementEventType:
			transfers = append(transfers, e.ID)
		}
	}
	if covered == "20260601" && len(transfers) != 2 {
		t.Fatalf("a status covering 20260601 was delivered with the ledger before its transfer: %v", transfers)
	}
	if covered == "" || len(transfers) == 0 {
		t.Fatalf("both are delivered: status %q, transfers %v", covered, transfers)
	}
}

// costRecord is a costs ledger line as the Flex reader writes it: synthetic
// broker interest, IBKR's transaction id, on a made-up day; with restated,
// its first restatement, to 12.0.
func costRecord(id string, restated bool) string {
	recordID, amount, note := "ibkr-flex:"+id, "12.34", ""
	if restated {
		recordID, amount, note = recordID+":restated:1", "12.0", `"note": "restated: was interest-received 12.34 USD on 2026-06-02T04:00:00Z, now interest-received 12.0 USD on 2026-06-02T04:00:00Z", `
	}
	return `{"event_time": "2026-06-02T04:00:00Z", "id": "` + recordID + `", ` + note + `"payload": {"amount": ` + amount + `, "as_of": "2026-06-02T04:00:00Z", "currency": "USD", "kind": "interest-received", "transaction_id": "` + id + `"}, "schema_version": 1, "source": "ibkr-flex", "type": "account.cost"}` + "\n"
}

func TestTheCostsAreDeliveredAfterTheTransfersAndBeforeTheStatus(t *testing.T) {
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	costsPath := filepath.Join(filepath.Dir(ledgerPath), "costs.jsonl")
	writeFile(t, ledgerPath, ledgerRecord("T1"))
	writeFile(t, costsPath, costRecord("C1", false)+costRecord("C1", true))
	writeFile(t, ledgerPath+".status.json", readStatus)
	decide, recorder := flexWiring(t, logPath, ledgerPath, nil, &bytes.Buffer{})
	if reply, err := decide(adapterInput(t, "adapter:1", 2, flexHash)); err != nil || reply.Sequence != 6 {
		t.Fatalf("reply at %d, %v; want the adapter's input at 6", reply.Sequence, err)
	}
	ids := inputIDs(recorder)
	if len(ids) != 6 || ids[1] != "ibkr-flex:T1" || ids[2] != "ibkr-flex:C1" || ids[3] != "ibkr-flex:C1:restated:1" || !strings.HasPrefix(ids[4], "ibkr-flex-status:") {
		t.Fatalf("inputs %v", ids)
	}
	cost := recorder.Entries()[3].Envelope
	if cost.Type != event.CostEventType || cost.SchemaVersion != event.CostSchemaVersion || cost.Source != event.FlexSource {
		t.Errorf("the cost's envelope: %+v", cost)
	}
	var p event.CostPayload
	if err := json.Unmarshal(cost.Payload, &p); err != nil || p.Amount != 12 || p.Kind != event.CostInterestReceived || p.TransactionID != "C1" {
		t.Errorf("payload %+v, %v", p, err)
	}
	// Resumed, nothing is delivered twice.
	recovery := recoverFile(t, logPath)
	resumed, again := flexWiring(t, filepath.Join(filepath.Dir(logPath), "run-2.log"), ledgerPath, &recovery, &bytes.Buffer{})
	if _, err := resumed(adapterInput(t, "adapter:2", 7, flexHash)); err != nil {
		t.Fatal(err)
	}
	if ids := inputIDs(again); len(ids) != 7 {
		t.Errorf("a resumed run delivers nothing it holds: %v", ids)
	}
}

func TestACostsLineNotAsTheReaderWritesItDeliversNoCostButTheTransfers(t *testing.T) {
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	writeFile(t, ledgerPath, ledgerRecord("T1"))
	writeFile(t, filepath.Join(filepath.Dir(ledgerPath), "costs.jsonl"), costRecord("C1", false)+"not a record\n")
	out := &bytes.Buffer{}
	decide, recorder := flexWiring(t, logPath, ledgerPath, nil, out)
	if _, err := decide(adapterInput(t, "adapter:1", 2, flexHash)); err != nil {
		t.Fatal(err)
	}
	if _, err := decide(adapterInput(t, "adapter:2", 4, flexHash)); err != nil {
		t.Fatal(err)
	}
	ids := inputIDs(recorder)
	if len(ids) != 4 || ids[1] != "ibkr-flex:T1" {
		t.Errorf("the transfer alone is delivered: %v", ids)
	}
	if got := strings.Count(out.String(), "costs ledger line 2"); got != 1 {
		t.Errorf("the refusal is said once, naming the line: %q", out.String())
	}
}

func TestAStatusIsNeverNewerThanTheCostsItIsDeliveredWith(t *testing.T) {
	// The reader writes its costs before the status saying "read"
	// (adapter/ibkr/flex.py, read_once). The engine reads the status first
	// and the costs ledger after it, so a reading that finishes between the
	// two reads can only add costs, never deliver a status covering a day
	// whose costs the delivery lacked (ADR 0019, amended 2026-12-04).
	logPath, ledgerPath := instanceDirs(t, "trad-ira")
	costsPath := filepath.Join(filepath.Dir(ledgerPath), "costs.jsonl")
	writeFile(t, ledgerPath+".status.json", strings.Replace(readStatus, "20260601", "20260531", 1))
	l, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	finished := false
	l.readFile = func(path string) ([]byte, error) {
		raw, err := os.ReadFile(path) // #nosec G304 -- the test's own temporary files.
		if !finished {
			finished = true
			writeFile(t, costsPath, costRecord("C1", false))
			writeFile(t, ledgerPath+".status.json", readStatus)
		}
		return raw, err
	}
	var covered string
	var costs []string
	pending := l.pending()
	for _, e := range pending {
		switch e.Type {
		case event.FlexStatusEventType:
			var p event.FlexStatusPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				t.Fatal(err)
			}
			covered = p.CoveredTo
		case event.CostEventType:
			costs = append(costs, e.ID)
		}
	}
	if covered != "20260531" || len(costs) != 1 {
		t.Fatalf("the earlier status with the cost written after it: status %q, costs %v", covered, costs)
	}
}

// TestTheEngineReadsTheStatusFileTheFlexReaderWrites: the engine journals,
// as an input, the state, time and day covered of the status file the Flex
// reader's test writes (adapter/ibkr/tests/test_flex.py; ADR 0019, amended
// 2026-10-21; ADR 0015).
func TestTheEngineReadsTheStatusFileTheFlexReaderWrites(t *testing.T) {
	raw, err := os.ReadFile("../../adapter/ibkr/tests/testdata/flex/status.json")
	if err != nil {
		t.Fatal(err)
	}
	logPath, ledgerPath := instanceDirs(t, "boost")
	writeFile(t, ledgerPath+flexStatusSuffix, string(raw))
	var out bytes.Buffer
	decide, recorder := flexWiring(t, logPath, ledgerPath, nil, &out)
	if _, err := decide(adapterInput(t, "adapter:1", 2, flexHash)); err != nil {
		t.Fatal(err)
	}
	var journalled []event.FlexStatusPayload
	for _, e := range recorder.Entries() {
		if e.Envelope.Type == event.FlexStatusEventType {
			var p event.FlexStatusPayload
			if err := json.Unmarshal(e.Envelope.Payload, &p); err != nil {
				t.Fatal(err)
			}
			journalled = append(journalled, p)
		}
	}
	want := event.FlexStatusPayload{AccountID: "joint", State: event.FlexStateRead, CheckedAt: time.Date(2027, time.January, 16, 2, 30, 0, 0, time.UTC), CoveredTo: "20270114"}
	if len(journalled) != 1 || journalled[0] != want {
		t.Errorf("journalled %+v, want %+v; the engine said %q", journalled, want, out.String())
	}
}

// BenchmarkAnAdapterInputOverHeldFlexLedgers measures what each adapter
// input costs once every record of both Flex ledgers is journalled. Before
// each adapter input every ledger record and the status are delivered
// (ADR 0019, amended 2026-10-21 and 2026-12-04), and each is checked
// against the copy the run holds, an identical copy skipped and a different
// one refused (ADR 0027, amendment "re-delivery on request"), so the
// ledgers are read, decoded, rebuilt and checked in full at every input,
// under the wire guard's lock. Each timed input also makes its own durable
// append and re-reads the status file, which records=0 measures with two
// empty ledgers: the difference to records=0 is the ledgers' records' cost.
// Run it with go test -run '^$' -bench AnAdapterInputOverHeldFlexLedgers
// -benchtime 20x ./cmd/engine.
func BenchmarkAnAdapterInputOverHeldFlexLedgers(b *testing.B) {
	for _, n := range []int{0, 100, 1_000} {
		b.Run(fmt.Sprintf("records=%d", n), func(b *testing.B) {
			logPath, ledgerPath := instanceDirs(b, "trad-ira")
			var transfers, costs strings.Builder
			for i := range n {
				transfers.WriteString(ledgerRecord(fmt.Sprintf("T%d", i)))
				costs.WriteString(costRecord(fmt.Sprintf("C%d", i), false))
			}
			writeFile(b, ledgerPath, transfers.String())
			writeFile(b, filepath.Join(filepath.Dir(ledgerPath), "costs.jsonl"), costs.String())
			writeFile(b, ledgerPath+".status.json", readStatus)
			decide, recorder := flexWiring(b, logPath, ledgerPath, nil, &bytes.Buffer{})
			// The first input journals every record and the status.
			sequence := uint64(2)
			reply, err := decide(adapterInput(b, "adapter:0", sequence, flexHash))
			if err != nil || reply.Sequence != sequence+uint64(2*n+1) {
				b.Fatalf("first reply at %d, %v; want %d", reply.Sequence, err, sequence+uint64(2*n+1))
			}
			sequence = reply.Sequence + 1
			// The recorder refuses an input past its record bound, which
			// would end a long -benchtime in a refusal that is not the
			// cost measured: an untimed input says how many records each
			// takes, and the run is refused up front if b.N would pass it.
			before := len(recorder.Entries())
			if reply, err := decide(adapterInput(b, "adapter:warm", sequence, flexHash)); err != nil || reply.Sequence != sequence {
				b.Fatalf("warm reply at %d, %v; want %d", reply.Sequence, err, sequence)
			}
			sequence++
			perInput := len(recorder.Entries()) - before
			if room := (journal.DefaultMaxRecords - len(recorder.Entries())) / perInput; b.N > room {
				b.Fatalf("b.N %d inputs of %d records each would pass the recorder's bound of %d records (journal.DefaultMaxRecords); use a -benchtime of at most %dx", b.N, perInput, journal.DefaultMaxRecords, room)
			}
			b.ResetTimer()
			for i := range b.N {
				reply, err := decide(adapterInput(b, fmt.Sprintf("adapter:%d", i+1), sequence, flexHash))
				if err != nil || reply.Sequence != sequence {
					b.Fatalf("reply at %d, %v; want %d: every Flex input is held", reply.Sequence, err, sequence)
				}
				sequence++
			}
		})
	}
}

func TestTheEngineNeverReadsTheDividendsFileYet(t *testing.T) {
	opts := deliveryOptions(t)
	ledger := opts.cashLedger
	costs := filepath.Join(filepath.Dir(ledger), "costs.jsonl")
	dividends := filepath.Join(filepath.Dir(ledger), "dividends.jsonl")
	writeFile(t, ledger, ledgerRecord("T-1001"))
	writeFile(t, costs, costRecord("T-1002", false))
	writeFile(t, ledger+".status.json", readStatus)
	writeFile(t, dividends, "unread\n")
	writeFile(t, dividends+".status.json", readStatus)
	d := startDeliveryRun(t, opts)
	var reads []string
	d.guard.ledger.readFile = func(path string) ([]byte, error) {
		reads = append(reads, path)
		return os.ReadFile(path)
	}
	reply, err := d.decide(t.Context(), adapterInput(t, "adapter:1", 2, flexHash))
	if err != nil || reply.Sequence != 5 || !slices.Equal(reads, []string{ledger + ".status.json", ledger, costs}) || strings.Contains(d.out.String(), "dividend") {
		t.Fatalf("reads %v, adapter sequence %d, %v, output %s", reads, reply.Sequence, err, d.out.String())
	}
	ids := inputIDs(d.recorder)
	if len(ids) != 5 || ids[1] != "ibkr-flex:T-1001" || ids[2] != "ibkr-flex:T-1002" || !strings.HasPrefix(ids[3], "ibkr-flex-status:") || ids[4] != "adapter:1" {
		t.Fatalf("queue %v", ids)
	}
}
