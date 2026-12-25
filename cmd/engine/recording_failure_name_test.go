package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// A recording failure's text still names the operator record's file or the
// Flex input it was about, so a person can tell which one it was, while it
// names no sequence and promises no delivery (ADR 0027 §§4-5).
func TestRecordingFailureNamesTheInstructionOrFlexInput(t *testing.T) {
	at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
	for _, kind := range []string{"operator", "flex"} {
		t.Run(kind, func(t *testing.T) {
			logPath, ledgerPath := instanceDirs(t, "joint")
			disk := &failingRecordingLog{}
			log, err := journal.CreateLog(disk, journal.NewLogHeader(flexHash, "test"))
			if err != nil {
				t.Fatal(err)
			}
			r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return nil, nil
			}), log, journal.DefaultMaxRecords)
			engine, err := replay.New(r)
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range []string{"adapter:1", "adapter:2", "adapter:3"} {
				if _, err := engine.Apply(t.Context(), adapterInput(t, id, uint64(i+1), flexHash)); err != nil {
					t.Fatal(err)
				}
			}
			inbox := directInbox(t, r, flexHash)
			guard := &wireGuard{}
			want := "ibkr-flex:T1"
			if kind == "operator" {
				writeOperatorRecord(t, inbox.dir, at)
				want = operatorRecord(t, at).FileName()
			} else {
				inbox = nil
				writeFile(t, ledgerPath, ledgerRecord("T1"))
				ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				ledger.recorder = r
				guard.ledger = ledger
			}
			disk.fail = true
			decide := newDecider(guard, engine, r, "test", flexHash, inbox)
			_, refusal := decide(t.Context(), adapterInput(t, "adapter:4", 4, flexHash))
			guard.close()
			stop := guard.failure()
			if refusal == nil || stop == nil {
				t.Fatalf("refusal=%v, stop=%v", refusal, stop)
			}
			for name, got := range map[string]error{"reply error": refusal, "stop cause": stop} {
				saysOnlyRecordingFailed(t, name, got)
				if !strings.Contains(got.Error(), want) {
					t.Errorf("%s = %v, want it to name %s", name, got, want)
				}
			}
		})
	}
}

// A record that stops the run on the emission ceiling is not delivered at
// the next start: the next run applies it again and trips the ceiling
// again, so the text says it stays pending and the run stops, and does not
// promise delivery (ADR 0017; docs/manual/operator.md, troubleshooting).
func TestTheEmissionCeilingPromisesNoDeliveryAtTheNextStart(t *testing.T) {
	at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
	for _, kind := range []string{"operator", "flex"} {
		t.Run(kind, func(t *testing.T) {
			_, ledgerPath := instanceDirs(t, "joint")
			id := "ibkr-flex:T1"
			if kind == "operator" {
				id = operatorRecord(t, at).ID
			}
			engine, recorder, err := durableWiring(t, t.TempDir()+"/run-1.log", flexHash, burstHandler(id), nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Apply(t.Context(), adapterInput(t, "adapter:1", 1, flexHash)); err != nil {
				t.Fatal(err)
			}
			var failed error
			if kind == "operator" {
				inbox := directInbox(t, recorder, flexHash)
				writeOperatorRecord(t, inbox.dir, at)
				_, failed = inbox.deliver(t.Context(), engine, adapterInput(t, "adapter:2", 2, flexHash))
			} else {
				logPath, _ := instanceDirs(t, "joint")
				writeFile(t, ledgerPath, ledgerRecord("T1"))
				ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				ledger.recorder = recorder
				_, failed = ledger.deliver(t.Context(), engine, adapterInput(t, "adapter:2", 2, flexHash))
			}
			var ceiling *journal.EmissionLimitError
			if !errors.As(failed, &ceiling) {
				t.Fatalf("delivery error = %v, want the emission ceiling", failed)
			}
			for _, claim := range []string{"delivered at the next start", "is delivered"} {
				if strings.Contains(failed.Error(), claim) {
					t.Errorf("delivery error = %v, want no claim %q", failed, claim)
				}
			}
			for _, want := range []string{"the run stops", "emission ceiling"} {
				if !strings.Contains(failed.Error(), want) {
					t.Errorf("delivery error = %v, want it to state %q", failed, want)
				}
			}
		})
	}
}
