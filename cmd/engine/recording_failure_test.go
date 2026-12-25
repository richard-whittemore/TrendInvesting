package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// Every recording failure of the adapter's input stops the run, releases
// nothing and refuses every later input with the same cause: an emission
// that cannot be journalled, a counted-then-failed input, a failed append,
// the emission ceiling and the record bound (ADR 0017; ADR 0027, "What
// counts as a clean stop").
func TestRecordingFailureStopsTheGuard(t *testing.T) {
	for _, kind := range []string{"invalid", "counted", "append", "ceiling", "bound"} {
		for _, cancelDuring := range []bool{false, true} {
			for _, prior := range []bool{false, true} {
				// The record bound refuses the input before the handler
				// runs, so nothing can cancel during it.
				if kind == "bound" && cancelDuring {
					continue
				}
				t.Run(fmt.Sprintf("%s/cancel=%t/prior=%t", kind, cancelDuring, prior), func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
					id := "adapter:2"
					disk := &failingRecordingLog{}
					handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
						if in.ID != id || in.Source != "test-adapter" {
							return nil, nil
						}
						if cancelDuring {
							cancel()
						}
						if kind == "ceiling" {
							return make([]event.Envelope, journal.MaxEmissionsPerInput+1), nil
						}
						var err error
						if kind == "append" {
							disk.fail = true
						}
						if kind == "counted" {
							err = &event.ProcessingFailedError{InputID: id, InputType: in.Type, Err: errors.New("counted")}
						}
						return []event.Envelope{stubEnvelope("valid"), {}}, err
					})
					log, err := journal.CreateLog(disk, journal.NewLogHeader(flexHash, "test"))
					if err != nil {
						t.Fatal(err)
					}
					maxRecords := journal.DefaultMaxRecords
					if kind == "bound" {
						// Room for adapter:1 and the prior record only.
						maxRecords = 1
						if prior {
							maxRecords = 2
						}
					}
					r := journal.NewDurableRecorder(handler, log, maxRecords)
					engine, err := replay.New(r)
					if err != nil {
						t.Fatal(err)
					}
					inbox := directInbox(t, r, flexHash)
					guard := &wireGuard{}
					decide := newDecider(guard, engine, r, "test", flexHash, inbox)
					if _, err := decide(ctx, adapterInput(t, "adapter:1", 1, flexHash)); err != nil {
						t.Fatal(err)
					}
					last := uint64(1)
					if prior {
						writeOperatorRecord(t, inbox.dir, at)
						last++
					}
					reply, err := decide(ctx, adapterInput(t, id, 2, flexHash))
					guard.close()
					cause := guard.failure()
					if reply.ID != "" || err == nil || cause == nil || !strings.Contains(cause.Error(), "the run stops") {
						t.Fatalf("reply=%q, err=%v, stop=%v", reply.ID, err, cause)
					}
					var ceiling *journal.EmissionLimitError
					var bound *journal.RecordLimitError
					var counted *event.ProcessingFailedError
					for _, e := range []error{err, cause} {
						var durability *journal.DurabilityError
						if errors.As(e, &durability) != (kind == "append") {
							t.Errorf("durability cause: %v", e)
						}
						if errors.Is(e, context.Canceled) != cancelDuring || errors.As(e, &counted) != (kind == "counted") {
							t.Errorf("lost causes: %v", e)
						}
						switch kind {
						case "ceiling":
							if !errors.As(e, &ceiling) {
								t.Errorf("lost ceiling: %v", e)
							}
						case "bound":
							if !errors.As(e, &bound) {
								t.Errorf("lost record bound: %v", e)
							}
						default:
							if !strings.Contains(e.Error(), "emission 1") {
								t.Errorf("lost stamp failure: %v", e)
							}
						}
					}
					if kind == "invalid" || kind == "counted" {
						last++
					}
					var seq *transport.SequencedError
					if prior && (!errors.As(err, &seq) || seq.Sequence != last) {
						t.Errorf("reply error = %v, want sequence %d", err, last)
					}
					if _, err := decide(t.Context(), adapterInput(t, "later", last+1, flexHash)); !errors.Is(err, cause) {
						t.Errorf("later input: %v", err)
					}
					// The end-of-run journal retains an unflushed group (ADR 0027).
					if kind == "append" {
						last++
					}
					if got := len(inputIDs(r)); uint64(got) != last {
						t.Errorf("recorded %d inputs, want %d", got, last)
					}
				})
			}
		}
	}
}

func TestRecordingFailureRejectsMismatchedCommit(t *testing.T) {
	for _, field := range []string{"sequence", "content"} {
		t.Run(field, func(t *testing.T) {
			r := journal.NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) { return nil, nil }))
			engine, err := replay.New(replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				if field == "sequence" {
					in.Sequence++
				} else {
					in.Source = "different"
				}
				return r.Apply(ctx, in)
			}))
			if err != nil {
				t.Fatal(err)
			}
			guard := &wireGuard{}
			decide := newDecider(guard, engine, r, "test", flexHash, nil)
			if reply, err := decide(t.Context(), adapterInput(t, "adapter:1", 1, flexHash)); err == nil || guard.failure() == nil || reply.ID != "" {
				t.Errorf("reply=%q, err=%v, stop=%v", reply.ID, err, guard.failure())
			}
		})
	}
}

// An operator, transfer, cost or status input whose recording fails earns
// no delivery count and no delivered note, whether a stampable prefix
// committed or the emission ceiling recorded nothing of it, and the reply
// states the last sequence committed (ADR 0017; ADR 0027, "What counts as a
// clean stop").
func TestRecordingFailureDoesNotCountDelivery(t *testing.T) {
	for i, kind := range []string{"operator", "transfer", "cost", "status"} {
		for _, failure := range []string{"prefix", "ceiling"} {
			for _, cancelDuring := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/cancel=%t", kind, failure, cancelDuring), func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					logPath, ledgerPath := instanceDirs(t, "joint")
					failAt := uint64(i + 2)
					handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
						if in.Sequence == failAt {
							if cancelDuring {
								cancel()
							}
							if failure == "ceiling" {
								return make([]event.Envelope, journal.MaxEmissionsPerInput+1), nil
							}
							return []event.Envelope{stubEnvelope("prefix"), {}}, nil
						}
						return nil, nil
					})
					engine, r, err := durableWiring(t, logPath, flexHash, handler, nil)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := engine.Apply(t.Context(), adapterInput(t, "configuration", 1, flexHash)); err != nil {
						t.Fatal(err)
					}
					inbox := directInbox(t, r, flexHash)
					writeOperatorRecord(t, inbox.dir, time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC))
					writeFile(t, ledgerPath, ledgerRecord("T1"))
					writeFile(t, filepath.Join(filepath.Dir(ledgerPath), "costs.jsonl"), costRecord("C1", false))
					writeFile(t, ledgerPath+".status.json", readStatus)
					ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, io.Discard)
					if err != nil {
						t.Fatal(err)
					}
					ledger.recorder = r
					guard := &wireGuard{ledger: ledger}
					decide := newDecider(guard, engine, r, "test", flexHash, inbox)
					_, err = decide(ctx, adapterInput(t, "adapter:2", 2, flexHash))
					if errors.Is(err, context.Canceled) != cancelDuring || errors.Is(guard.failure(), context.Canceled) != cancelDuring {
						t.Errorf("cancellation missing: reply=%v, stop=%v", err, guard.failure())
					}
					var seq *transport.SequencedError
					recorded := i + 2
					if failure == "ceiling" {
						// Nothing of the failed input is committed, so the reply
						// states the sequence before it: as the sequence it
						// carries once an earlier record committed in this
						// exchange, and in its text either way.
						recorded = i + 1
						var ceiling *journal.EmissionLimitError
						if errors.As(err, &seq) != (i > 0) || i > 0 && seq.Sequence != failAt-1 || !strings.Contains(err.Error(), fmt.Sprintf("sequence %d", failAt-1)) {
							t.Errorf("err=%v, want it to state sequence %d as the last committed", err, failAt-1)
						}
						if guard.failure() == nil || !errors.As(guard.failure(), &ceiling) {
							t.Errorf("stop=%v, want the emission ceiling", guard.failure())
						}
					} else if !errors.As(err, &seq) || seq.Sequence != failAt || guard.failure() == nil || !strings.Contains(guard.failure().Error(), "emission 1") {
						t.Errorf("err=%v, stop=%v, want stop through sequence %d", err, guard.failure(), failAt)
					}
					if len(inbox.delivered)+len(ledger.delivered) != i || len(inputIDs(r)) != recorded {
						t.Errorf("inbox=%v, ledger=%v, inputs=%v", inbox.delivered, ledger.delivered, inputIDs(r))
					}
					if notes, err := os.ReadDir(inbox.notes); err != nil || len(notes) != min(i, 1) {
						t.Errorf("notes=%v, err=%v", notes, err)
					}
				})
			}
		}
	}
}

type failingRecordingLog struct {
	memoryLog
	fail bool
	// passes is how many flushes still succeed once fail is set.
	passes int
}

func (l *failingRecordingLog) Sync() error {
	if l.fail {
		if l.passes > 0 {
			l.passes--
			return nil
		}
		return errors.New("flush failed")
	}
	return nil
}

// An operator record delivered in the same exchange that takes the adapter
// input's ID stops the run before the adapter input is applied, so the log
// never holds two groups with one ID (ADR 0027, amendment "re-delivery on
// request").
func TestDeliveredRecordTakingTheAdapterIDStopsBeforeApply(t *testing.T) {
	for _, emission := range []string{"valid", "unstampable"} {
		t.Run(emission, func(t *testing.T) {
			at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
			id := operatorRecord(t, at).ID
			applied := false
			handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.ID != id || in.Source != "test-adapter" {
					return nil, nil
				}
				applied = true
				if emission == "valid" {
					return []event.Envelope{stubEnvelope("valid")}, nil
				}
				return []event.Envelope{stubEnvelope("valid"), {}}, nil
			})
			log, err := journal.CreateLog(&failingRecordingLog{}, journal.NewLogHeader(flexHash, "test"))
			if err != nil {
				t.Fatal(err)
			}
			r := journal.NewDurableRecorder(handler, log, journal.DefaultMaxRecords)
			engine, err := replay.New(r)
			if err != nil {
				t.Fatal(err)
			}
			inbox := directInbox(t, r, flexHash)
			guard := &wireGuard{}
			decide := newDecider(guard, engine, r, "test", flexHash, inbox)
			if _, err := decide(t.Context(), adapterInput(t, "adapter:1", 1, flexHash)); err != nil {
				t.Fatal(err)
			}
			writeOperatorRecord(t, inbox.dir, at)
			reply, err := decide(t.Context(), adapterInput(t, id, 2, flexHash))
			guard.close()
			if reply.ID != "" || err == nil || guard.failure() == nil {
				t.Fatalf("reply=%q, err=%v, stop=%v", reply.ID, err, guard.failure())
			}
			if applied {
				t.Error("the adapter input was applied after a delivered record took its ID")
			}
			var seq *transport.SequencedError
			if !errors.As(err, &seq) || seq.Sequence != 2 {
				t.Errorf("reply error = %v, want sequence 2", err)
			}
			if !strings.Contains(err.Error(), "through sequence 2") {
				t.Errorf("reply error does not state the last committed sequence: %v", err)
			}
			n := 0
			for _, got := range inputIDs(r) {
				if got == id {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%d groups with ID %s, want 1 (inputs %v)", n, id, inputIDs(r))
			}
		})
	}
}

// When an earlier adapter input holds a pending record's ID, the run
// stops before that record and reports the last sequence committed.
// Nothing after it is applied, so the log holds one group per ID
// (ADR 0027, amendment "re-delivery on request").
func TestAPendingRecordWhoseIDIsCommittedStopsBeforeApply(t *testing.T) {
	first := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
	second, third := first.Add(time.Hour), first.Add(2*time.Hour)
	for _, kind := range []string{"operator", "flex"} {
		t.Run(kind, func(t *testing.T) {
			logPath, ledgerPath := instanceDirs(t, "joint")
			applied := false
			handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
				if in.ID == "adapter:2" {
					applied = true
				}
				return nil, nil
			})
			engine, r, err := durableWiring(t, logPath, flexHash, handler, nil)
			if err != nil {
				t.Fatal(err)
			}
			inbox := directInbox(t, r, flexHash)
			guard := &wireGuard{}
			// taken is the ID the colliding record carries; the earliest
			// record is delivered first, at sequence 2.
			var taken string
			switch kind {
			case "operator":
				taken = operatorRecord(t, second).ID
				writeOperatorRecord(t, inbox.dir, second)
				writeOperatorRecord(t, inbox.dir, third)
			case "flex":
				taken = "ibkr-flex:T1"
				writeFile(t, ledgerPath, ledgerRecord("T1"))
				ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				ledger.recorder = r
				guard.ledger = ledger
			}
			writeOperatorRecord(t, inbox.dir, first)
			firstID := operatorRecord(t, first).ID
			decide := newDecider(guard, engine, r, "test", flexHash, inbox)
			if _, err := engine.Apply(t.Context(), adapterInput(t, taken, 1, flexHash)); err != nil {
				t.Fatal(err)
			}
			reply, err := decide(t.Context(), adapterInput(t, "adapter:2", 2, flexHash))
			guard.close()
			if reply.ID != "" || err == nil || guard.failure() == nil {
				t.Fatalf("reply=%q, err=%v, stop=%v", reply.ID, err, guard.failure())
			}
			if applied {
				t.Error("the adapter input was applied after a pending record collided")
			}
			var seq *transport.SequencedError
			if !errors.As(err, &seq) || seq.Sequence != 2 || !strings.Contains(err.Error(), "through sequence 2") {
				t.Errorf("reply error = %v, want it to state sequence 2 as the last committed", err)
			}
			want := []string{taken, firstID}
			if got := inputIDs(r); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Errorf("inputs = %v, want %v", got, want)
			}
			if _, delivered := inbox.delivered[operatorRecord(t, third).ID]; kind == "operator" && delivered {
				t.Error("a record after the collision was delivered")
			}
			// The colliding record stays pending: no delivered marker
			// beside it, and the refused file adds nothing to the inbox's
			// delivered set (docs/manual/operator.md).
			if kind == "operator" {
				marker := filepath.Join(inbox.notes, operatorRecord(t, second).FileName()+deliveredSuffix)
				if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the colliding record has a delivered marker (stat: %v)", err)
				}
				if _, delivered := inbox.delivered[taken]; delivered {
					t.Error("the refused file was counted delivered")
				}
			}
		})
	}
}

// A collision on the first pending record of an exchange records nothing,
// so the refusal carries no sequence (transport.SequencedError), and its
// text still states the log's last committed sequence (ADR 0027).
func TestAFirstPendingRecordCollisionStatesTheLastCommittedSequence(t *testing.T) {
	at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
	logPath, _ := instanceDirs(t, "joint")
	engine, r, err := durableWiring(t, logPath, flexHash, replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, nil
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	inbox := directInbox(t, r, flexHash)
	guard := &wireGuard{}
	taken := operatorRecord(t, at).ID
	writeOperatorRecord(t, inbox.dir, at)
	for i, id := range []string{taken, "adapter:2", "adapter:3"} {
		if _, err := engine.Apply(t.Context(), adapterInput(t, id, uint64(i+1), flexHash)); err != nil {
			t.Fatal(err)
		}
	}
	decide := newDecider(guard, engine, r, "test", flexHash, inbox)
	_, err = decide(t.Context(), adapterInput(t, "adapter:4", 4, flexHash))
	guard.close()
	if err == nil || guard.failure() == nil {
		t.Fatalf("err=%v, stop=%v", err, guard.failure())
	}
	var seq *transport.SequencedError
	if errors.As(err, &seq) {
		t.Errorf("reply error carries sequence %d, want none since nothing was recorded", seq.Sequence)
	}
	if !strings.Contains(err.Error(), "log ends at sequence 3") {
		t.Errorf("reply error = %v, want it to state sequence 3 as the last committed", err)
	}
}

// A first pending operator or Flex record the recorder refuses (its record
// bound, ADR 0017) records nothing in the exchange, though the engine's
// cursor has moved past it. The refusal and the cause the run stops with
// state the sequence the recovered log actually ends at, not the one the
// refused record was given, and the run stops (ADR 0027).
func TestAFirstPendingRecordRefusedByTheRecorderStatesTheLogsLastSequence(t *testing.T) {
	at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
	for _, kind := range []string{"operator", "flex"} {
		t.Run(kind, func(t *testing.T) {
			logPath, ledgerPath := instanceDirs(t, "joint")
			file, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = file.Close() })
			log, err := journal.CreateLog(file, journal.NewLogHeader(flexHash, "test"))
			if err != nil {
				t.Fatal(err)
			}
			r := journal.NewDurableRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
				return nil, nil
			}), log, 3)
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
			switch kind {
			case "operator":
				writeOperatorRecord(t, inbox.dir, at)
			case "flex":
				inbox = nil
				writeFile(t, ledgerPath, ledgerRecord("T1"))
				ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				ledger.recorder = r
				guard.ledger = ledger
			}
			decide := newDecider(guard, engine, r, "test", flexHash, inbox)
			_, refusal := decide(t.Context(), adapterInput(t, "adapter:4", 4, flexHash))
			guard.close()
			stop := guard.failure()
			if refusal == nil || stop == nil {
				t.Fatalf("refusal=%v, stop=%v", refusal, stop)
			}
			var bound *journal.RecordLimitError
			if !errors.As(stop, &bound) {
				t.Errorf("the run stops with %v, want the recorder's record bound", stop)
			}
			if !r.Failed() {
				t.Error("the recorder did not refuse the pending record")
			}
			raw, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			recovered, err := journal.RecoverLog(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			var last uint64
			for _, e := range recovered.Entries {
				if e.Kind == journal.KindInput {
					last = e.Envelope.Sequence
				}
			}
			if last != 3 {
				t.Fatalf("the recovered log ends at sequence %d, want 3", last)
			}
			var seq *transport.SequencedError
			if errors.As(refusal, &seq) {
				t.Errorf("reply error carries sequence %d, want none since nothing was recorded", seq.Sequence)
			}
			want := fmt.Sprintf("log ends at sequence %d", last)
			for name, got := range map[string]error{"reply error": refusal, "stop cause": stop} {
				if !strings.Contains(got.Error(), want) {
					t.Errorf("%s = %v, want it to state %q", name, got, want)
				}
			}
		})
	}
}

// A first pending operator or Flex record written completely whose flush
// then fails is not confirmed durable, yet its complete commit may survive
// and be recovered (ADR 0027 §§4-5). The refusal and the cause the run stops
// with say only that recording failed, the run stops and the log is
// recovered to see where it ends, and the run stops (ADR 0027). So does the
// first adapter input of a run that had applied nothing before, with an
// operator record and a Flex record pending: pending records are delivered
// only after an input the run applied, so that input is the first record of
// the exchange and neither pending record is recorded or delivered.
func TestAFirstPendingRecordWhoseFlushFailsSaysOnlyThatRecordingFailed(t *testing.T) {
	at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
	for _, kind := range []string{"operator", "flex", "first-adapter-input"} {
		t.Run(kind, func(t *testing.T) {
			fresh := kind == "first-adapter-input"
			adapterID, adapterAt, wantLast := "adapter:4", uint64(4), uint64(4)
			if fresh {
				adapterID, adapterAt, wantLast = "adapter:1", 1, 1
			}
			wantFailed := map[string]string{"operator": operatorRecord(t, at).ID, "flex": "ibkr-flex:T1", "first-adapter-input": adapterID}[kind]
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
				if fresh {
					break
				}
				if _, err := engine.Apply(t.Context(), adapterInput(t, id, uint64(i+1), flexHash)); err != nil {
					t.Fatal(err)
				}
			}
			inbox := directInbox(t, r, flexHash)
			guard := &wireGuard{}
			switch kind {
			case "operator":
				writeOperatorRecord(t, inbox.dir, at)
			case "flex":
				inbox = nil
				writeFile(t, ledgerPath, ledgerRecord("T1"))
				ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				ledger.recorder = r
				guard.ledger = ledger
			case "first-adapter-input":
				writeOperatorRecord(t, inbox.dir, at)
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
			_, refusal := decide(t.Context(), adapterInput(t, adapterID, adapterAt, flexHash))
			guard.close()
			stop := guard.failure()
			if refusal == nil || stop == nil {
				t.Fatalf("refusal=%v, stop=%v", refusal, stop)
			}
			var durability *journal.DurabilityError
			if !errors.As(stop, &durability) {
				t.Errorf("the run stops with %v, want the recorder's durability failure", stop)
			} else if durability.Input != wantFailed {
				t.Errorf("the flush that failed is %s's, want %s's", durability.Input, wantFailed)
			}
			recovered, err := journal.RecoverLog(bytes.NewReader(disk.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			var last uint64
			for _, e := range recovered.Entries {
				if e.Kind == journal.KindInput {
					last = e.Envelope.Sequence
					if fresh && e.Envelope.ID != adapterID {
						t.Errorf("the recovered log holds %s at sequence %d, want only %s: a pending record waits for an input the run applied", e.Envelope.ID, e.Envelope.Sequence, adapterID)
					}
				}
			}
			if last != wantLast {
				t.Fatalf("the recovered log ends at sequence %d, want %d (the complete commit whose flush failed)", last, wantLast)
			}
			if fresh {
				r := operatorRecord(t, at)
				pendingOperatorStaysPending(t, inbox, r.FileName(), r.ID)
			}
			var seq *transport.SequencedError
			if errors.As(refusal, &seq) {
				t.Errorf("reply error carries sequence %d, want none since nothing was confirmed in this exchange", seq.Sequence)
			}
			for name, got := range map[string]error{"reply error": refusal, "stop cause": stop} {
				saysOnlyRecordingFailed(t, name, got)
			}
		})
	}
}

// pendingOperatorStaysPending asserts that the record id, in file, is still in the inbox and that
// the engine wrote no note for it: it was neither delivered nor refused.
func pendingOperatorStaysPending(t *testing.T, inbox *operatorInbox, file, id string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(inbox.dir, file)); err != nil {
		t.Errorf("the pending operator record left the inbox: %v", err)
	}
	notes, err := os.ReadDir(inbox.notes)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		t.Errorf("the engine wrote the note %s, want none for a record still pending", n.Name())
	}
	if _, ok := inbox.delivered[id]; ok {
		t.Errorf("the operator record %s is held as delivered, want it pending", id)
	}
}

// saysOnlyRecordingFailed asserts that err, the refusal or stop cause of an
// exchange whose record could not be made durable, says only that recording
// failed, that the run stops and that the log is recovered to see where it
// ends. A record written completely before its flush failed may or may not
// survive recovery (ADR 0027 §§4-5), so the text names no sequence and
// promises no delivery (docs/manual/engine.md, "What can go wrong, and
// what the program does then").
func saysOnlyRecordingFailed(t *testing.T, name string, err error) {
	t.Helper()
	text := err.Error()
	for _, claim := range []string{
		"sequence", "nothing was recorded", "log ends at", "was not recorded", "recorded through",
		"next start", "was not delivered", "stays in the inbox",
	} {
		if strings.Contains(text, claim) {
			t.Errorf("%s = %v, want no claim %q", name, err, claim)
		}
	}
	for _, want := range []string{"recording failed", "the run stops", "recover the log to see where it ends"} {
		if !strings.Contains(text, want) {
			t.Errorf("%s = %v, want it to state %q", name, err, want)
		}
	}
}

// A later record whose flush fails after an earlier one in the exchange
// committed, or the adapter's own input whose flush fails, is not confirmed
// durable, yet a complete commit may survive and be recovered (ADR 0027
// §§4-5). The refusal and the cause the run stops with say only that
// recording failed, the run stops and the log is recovered to see where it
// ends; a refusal after a confirmed record still carries that record's
// sequence on the wire (transport.SequencedError), and the run stops (ADR
// 0027).
func TestALaterRecordWhoseFlushFailsSaysOnlyThatRecordingFailed(t *testing.T) {
	at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
	for _, kind := range []string{"operator", "flex", "adapter", "adapter-after-operator"} {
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
			confirmed, failedAt := uint64(4), uint64(5)
			switch kind {
			case "operator":
				writeOperatorRecord(t, inbox.dir, at)
				writeOperatorRecord(t, inbox.dir, at.Add(time.Minute))
				disk.passes = 1
			case "flex":
				writeOperatorRecord(t, inbox.dir, at)
				writeFile(t, ledgerPath, ledgerRecord("T1"))
				ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				ledger.recorder = r
				guard.ledger = ledger
				disk.passes = 1
			case "adapter":
				confirmed, failedAt = 3, 4
			case "adapter-after-operator":
				writeOperatorRecord(t, inbox.dir, at)
				disk.passes = 1
			}
			disk.fail = true
			decide := newDecider(guard, engine, r, "test", flexHash, inbox)
			_, refusal := decide(t.Context(), adapterInput(t, "adapter:4", 4, flexHash))
			guard.close()
			stop := guard.failure()
			if refusal == nil || stop == nil {
				t.Fatalf("refusal=%v, stop=%v", refusal, stop)
			}
			var durability *journal.DurabilityError
			if !errors.As(stop, &durability) {
				t.Errorf("the run stops with %v, want the recorder's durability failure", stop)
			}
			recovered, err := journal.RecoverLog(bytes.NewReader(disk.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			var last uint64
			for _, e := range recovered.Entries {
				if e.Kind == journal.KindInput {
					last = e.Envelope.Sequence
				}
			}
			if last != failedAt {
				t.Fatalf("the recovered log ends at sequence %d, want %d (the complete commit whose flush failed)", last, failedAt)
			}
			var seq *transport.SequencedError
			if got := errors.As(refusal, &seq); got != (confirmed > 3) || got && seq.Sequence != confirmed {
				t.Errorf("reply error = %v, want sequence %d only when this exchange confirmed a record", refusal, confirmed)
			}
			for name, got := range map[string]error{"reply error": refusal, "stop cause": stop} {
				saysOnlyRecordingFailed(t, name, got)
			}
		})
	}
}

// An operator record or Flex input whose flush fails may or may not be in
// the log (ADR 0027 §§4-5), so the inbox's and the ledger's own delivery
// error promises no delivery at the next start.
func TestADeliveryWhoseFlushFailsPromisesNoDelivery(t *testing.T) {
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
			if _, err := engine.Apply(t.Context(), adapterInput(t, "adapter:1", 1, flexHash)); err != nil {
				t.Fatal(err)
			}
			disk.fail = true
			var failed error
			switch kind {
			case "operator":
				inbox := directInbox(t, r, flexHash)
				writeOperatorRecord(t, inbox.dir, at)
				_, failed = inbox.deliver(t.Context(), engine, adapterInput(t, "adapter:2", 2, flexHash))
			case "flex":
				writeFile(t, ledgerPath, ledgerRecord("T1"))
				ledger, err := openFlexLedger(options{logPath: logPath, cashLedger: ledgerPath, mode: modePaper}, composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}, nil, io.Discard)
				if err != nil {
					t.Fatal(err)
				}
				ledger.recorder = r
				_, failed = ledger.deliver(t.Context(), engine, adapterInput(t, "adapter:2", 2, flexHash))
			}
			var durability *journal.DurabilityError
			if !errors.As(failed, &durability) {
				t.Fatalf("delivery error = %v, want the recorder's durability failure", failed)
			}
			for _, claim := range []string{"next start", "was not delivered", "stays in the inbox"} {
				if strings.Contains(failed.Error(), claim) {
					t.Errorf("delivery error = %v, want no claim %q", failed, claim)
				}
			}
		})
	}
}
