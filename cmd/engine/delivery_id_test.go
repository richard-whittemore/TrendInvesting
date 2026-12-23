package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/operator"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/transport"
)

// deliveryRun observes the handler as well as the durable log. A conflicting
// input must reach neither (ADR 0027, "re-delivery on request").
type deliveryRun struct {
	opts     options
	inbox    *operatorInbox
	guard    *wireGuard
	engine   *replay.Engine
	recorder *journal.Recorder
	decide   transport.Decider
	applied  []string
	out      bytes.Buffer
}

func deliveryOptions(t *testing.T) options {
	t.Helper()
	log, ledger := instanceDirs(t, "joint")
	dir := filepath.Join(filepath.Dir(log), "operator")
	makeOperatorInbox(t, dir)
	return options{logPath: log, cashLedger: ledger, operatorDir: dir, mode: modePaper}
}

func startDeliveryRun(t *testing.T, opts options) *deliveryRun {
	t.Helper()
	d := &deliveryRun{opts: opts}
	comp := composition{accountID: "joint", strategyVersion: "test", configurationHash: flexHash}
	var recovery *journal.Recovery
	if opts.resumePath != "" {
		r := recoverFile(t, opts.resumePath)
		recovery = &r
	}
	inbox, err := openOperatorInbox(opts, comp, &d.out)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := openFlexLedger(opts, comp, recovery, &d.out)
	if err != nil {
		t.Fatal(err)
	}
	handler := replay.HandlerFunc(func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
		d.applied = append(d.applied, in.ID)
		return nil, nil
	})
	d.engine, d.recorder, err = durableWiring(t, opts.logPath, flexHash, handler, recovery)
	if err != nil {
		t.Fatal(err)
	}
	inbox.recorder, ledger.recorder = d.recorder, d.recorder
	d.inbox, d.guard = inbox, &wireGuard{ledger: ledger}
	d.decide = newDecider(d.guard, d.engine, d.recorder, "test", flexHash, inbox)
	if recovery == nil {
		if _, err := d.engine.Apply(t.Context(), adapterInput(t, "configuration", 1, flexHash)); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func (d *deliveryRun) resume(t *testing.T) *deliveryRun {
	t.Helper()
	opts := d.opts
	opts.resumePath, opts.logPath = opts.logPath, filepath.Join(filepath.Dir(opts.logPath), "run-2.log")
	return startDeliveryRun(t, opts)
}

// exchange always sends a new, contiguous adapter input, even after a
// stop partway through delivery. Only want may reach the handler and log.
func (d *deliveryRun) exchange(t *testing.T, adapter string, want ...string) {
	t.Helper()
	before := inputIDs(d.recorder)
	calls := len(d.applied)
	next := uint64(len(before)) + 1
	reply, err := d.decide(t.Context(), adapterInput(t, adapter, next, flexHash))
	d.guard.awaitIdle()
	expected := slices.Concat(before, want)
	if got := inputIDs(d.recorder); !slices.Equal(got, expected) || !slices.Equal(d.applied[calls:], want) {
		t.Errorf("recorded %v, applied this exchange %v, want %v after %v", got, d.applied[calls:], want, before)
	}
	after := uint64(len(expected)) + 1
	if n, ok := d.engine.Next(); !ok || n != after {
		t.Errorf("next = %d, %t, want %d", n, ok, after)
	}
	if len(want) > 0 && want[len(want)-1] == adapter {
		if err != nil || reply.Sequence != after-1 || d.guard.failure() != nil {
			t.Fatalf("expected adapter at %d, got %d, error %v, stop %v", after-1, reply.Sequence, err, d.guard.failure())
		}
		return
	}
	if err == nil || d.guard.failure() == nil || reply.ID != "" {
		t.Fatalf("expected stop before %s, got reply %q, error %v, stop %v", adapter, reply.ID, err, d.guard.failure())
	}
	if next == after {
		requireText(t, err, fmt.Sprintf("log ends at sequence %d", after-1))
	} else {
		requireText(t, err, fmt.Sprintf("through sequence %d", after-1))
	}
}

func checkOriginal(t *testing.T, index deliveredInputs, log string, want event.Envelope) {
	t.Helper()
	got, ok := index[want.ID]
	if !ok || got.log != log || !bytes.Equal(event.CanonicalEnvelopeBytes(got.input), event.CanonicalEnvelopeBytes(want)) {
		t.Errorf("delivery index for %s: got %+v, want original in %s at sequence %d", want.ID, got, log, want.Sequence)
	}
}

func requireText(t *testing.T, err error, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("want %q in %v", part, err)
		}
	}
}

func (d *deliveryRun) checkNotes(t *testing.T, name string, delivered bool) {
	t.Helper()
	for _, suffix := range []string{deliveredSuffix, refusedSuffix} {
		_, err := os.Stat(noteFor(d.inbox.dir, name, suffix))
		want := delivered && suffix == deliveredSuffix
		if (err == nil) != want || (err != nil && !errors.Is(err, os.ErrNotExist)) {
			t.Errorf("%s%s: want present=%t, stat: %v", name, suffix, want, err)
		}
	}
	if d.inbox.settled[name] != delivered {
		t.Errorf("%s settled = %t", name, d.inbox.settled[name])
	}
}

func switchPair(t *testing.T) (on, off operator.Record) {
	t.Helper()
	at := time.Date(2024, time.January, 2, 16, 0, 0, 0, time.UTC)
	on = operatorRecord(t, at)
	off, err := operator.KillSwitch(event.KillSwitchPayload{AccountID: "joint", AsOf: at, Engaged: false, Operator: "owner", Detail: "test"})
	if err != nil || on.ID != off.ID {
		t.Fatalf("switch IDs %q and %q: %v", on.ID, off.ID, err)
	}
	return on, off
}

// An earlier, independent run can have different build and configuration
// stamps. A resume always uses the original header (ADR 0027).
func earlierSwitch(t *testing.T, path string, r operator.Record) {
	t.Helper()
	recordedLog(t, path, boostOptions(t, t.TempDir()), func(comp composition, _ time.Time) event.Envelope {
		return r.Envelope(2, comp.strategyVersion, comp.configurationHash)
	})
}

func TestOperatorID(t *testing.T) {
	on, off := switchPair(t)
	for _, when := range []string{"Within", "Later", "Restart"} {
		for _, change := range []string{"Same", "Changed"} {
			t.Run(when+"/"+change, func(t *testing.T) {
				// Restart also covers a log outside the current recorder.
				if when == "Restart" {
					t.Run("EarlierLog", func(t *testing.T) {
						opts := deliveryOptions(t)
						earlierSwitch(t, filepath.Join(filepath.Dir(opts.logPath), "old.log"), on)
						d := startDeliveryRun(t, opts)
						checkSwitchCopy(t, d, on, off, change, "old.log", false)
						old := recoverFile(t, filepath.Join(filepath.Dir(opts.logPath), "old.log"))
						checkOriginal(t, d.inbox.delivered, "old.log", on.Envelope(2, old.Header.StrategyVersion, old.Header.ConfigurationHash))
					})
				}
				d := startDeliveryRun(t, deliveryOptions(t))
				writeFile(t, filepath.Join(d.inbox.dir, "a.json"), string(on.Encode()))
				if when != "Within" {
					d.exchange(t, "first", on.ID, "first")
					if when == "Restart" {
						d = d.resume(t)
					}
				}
				checkSwitchCopy(t, d, on, off, change, "run-1.log", when == "Within")
				d.checkNotes(t, "a.json", true)
				checkOriginal(t, d.inbox.delivered, "run-1.log", on.Envelope(2, "test", flexHash))
				original, ok := d.recorder.Committed(on.ID)
				if !ok || !bytes.Equal(original.Input.Payload, on.Payload) || original.Input.Sequence != 2 {
					t.Errorf("original switch changed: %+v", original.Input)
				}
			})
		}
	}
}

func checkSwitchCopy(t *testing.T, d *deliveryRun, on, off operator.Record, change, log string, within bool) {
	t.Helper()
	var want []string
	if within {
		want = append(want, on.ID)
	}
	path := filepath.Join(d.inbox.dir, "b.json")
	if change == "Same" {
		writeFile(t, path, string(on.Encode()))
		d.exchange(t, "next", append(want, "next")...)
		d.checkNotes(t, "b.json", true)
		return
	}
	writeFile(t, path, string(off.Encode()))
	writeFile(t, filepath.Join(d.inbox.dir, "c.json"), string(operatorRecord(t, on.At.Add(time.Hour)).Encode()))
	d.exchange(t, "next", want...)
	requireText(t, d.guard.failure(), "b.json", on.ID, log+" at sequence 2")
	d.checkNotes(t, "b.json", false)
	d.checkNotes(t, "c.json", false)
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, off.Encode()) {
		t.Errorf("pending switch changed: %s, %v", got, err)
	}
}

func TestHistoricalOperatorCopyConflictsWithCurrentAdapter(t *testing.T) {
	on, _ := switchPair(t)
	opts := deliveryOptions(t)
	earlierSwitch(t, filepath.Join(filepath.Dir(opts.logPath), "old.log"), on)
	d := startDeliveryRun(t, opts)
	d.exchange(t, on.ID, on.ID)
	writeFile(t, filepath.Join(d.inbox.dir, "copy.json"), string(on.Encode()))
	d.exchange(t, "adapter")
	requireText(t, d.guard.failure(), "copy.json", on.ID, "run-1.log at sequence 2")
	d.checkNotes(t, "copy.json", false)
}

func TestContradictoryRecoveredInputs(t *testing.T) {
	t.Run("Operator", func(t *testing.T) {
		opts := deliveryOptions(t)
		on, off := switchPair(t)
		earlierSwitch(t, opts.logPath, on)
		earlierSwitch(t, filepath.Join(filepath.Dir(opts.logPath), "other.log"), off)
		_, err := openOperatorInbox(opts, composition{}, &bytes.Buffer{})
		requireText(t, err, on.ID, "run-1.log", "other.log", "sequence 2")
	})
	t.Run("Flex", func(t *testing.T) {
		d := startDeliveryRun(t, deliveryOptions(t))
		writeFile(t, d.opts.cashLedger, ledgerRecord("A"))
		d.exchange(t, "first", "ibkr-flex:A", "first")
		r := recoverFile(t, d.opts.logPath)
		second := r.Entries[1]
		second.Envelope.Sequence = 4
		second.Envelope.SchemaVersion++
		r.Entries = append(r.Entries, second)
		opts := d.opts
		opts.resumePath = opts.logPath
		_, err := openFlexLedger(opts, composition{accountID: "joint"}, &r, &bytes.Buffer{})
		requireText(t, err, "ibkr-flex:A", "run-1.log", "sequence 2", "sequence 4")
	})
}

const (
	flexID   = "ibkr-flex:A"
	statusID = "ibkr-flex-status:2026-06-03T01:30:00Z:read:20260601"
)

func costPath(opts options) string {
	return filepath.Join(filepath.Dir(opts.cashLedger), flexCostsName)
}

func TestTransferID(t *testing.T) {
	line := ledgerRecord("A")
	noted := strings.Replace(line, `"type"`, `"note": "a later transfer in the same interval was written first; its equity_before omits this one and is not revised", "type"`, 1)
	amount := strings.Replace(line, "1000.0", "1100.0", 1)
	basis := strings.Replace(line, `"currency"`, `"equity_before_basis": "next-snapshot-less-amount", "currency"`, 1)
	testLedgerDuplicates(t, false, line, amount)
	testFlexRepeats(t, "transfer", flexID, line, noted, amount, basis)
}

func TestCostID(t *testing.T) {
	line := costRecord("A", false)
	amount := strings.Replace(line, "12.34", "12.35", 1)
	kind := strings.Replace(line, "interest-received", "commission", 1)
	testLedgerDuplicates(t, true, line, amount)
	testFlexRepeats(t, "cost", flexID, line, line, amount, kind)
}

// Repeated base IDs in one file invalidate that whole file before
// delivery. The other ledger is still read (docs/manual/engine.md).
func testLedgerDuplicates(t *testing.T, costs bool, line, changed string) {
	t.Helper()
	for _, tc := range []struct{ name, second string }{{"Same", line}, {"Changed", changed}} {
		t.Run("Within/"+tc.name, func(t *testing.T) {
			d := startDeliveryRun(t, deliveryOptions(t))
			cash, cost := d.opts.cashLedger, costPath(d.opts)
			if costs {
				writeFile(t, cost, line+tc.second)
				writeFile(t, cash, ledgerRecord("B"))
			} else {
				writeFile(t, cash, line+tc.second)
				writeFile(t, cost, costRecord("B", false))
			}
			d.exchange(t, "adapter", "ibkr-flex:B", "adapter")
			if !strings.Contains(d.out.String(), "ledger line 2") || !strings.Contains(d.out.String(), flexID) {
				t.Errorf("missing duplicate refusal: %s", d.out.String())
			}
		})
	}
}

func TestStatusID(t *testing.T) {
	t.Run("Within/SingleRead", func(t *testing.T) {
		d := startDeliveryRun(t, deliveryOptions(t))
		path := d.opts.cashLedger + flexStatusSuffix
		writeFile(t, path, readStatus)
		writeFile(t, d.opts.cashLedger, ledgerRecord("A"))
		reads := 0
		d.guard.ledger.readFile = func(name string) ([]byte, error) {
			raw, err := os.ReadFile(name)
			if name == path {
				reads++
				writeFile(t, path, strings.Replace(readStatus, "01:30", "01:31", 1))
			}
			return raw, err
		}
		d.exchange(t, "adapter", flexID, statusID, "adapter")
		if reads != 1 {
			t.Errorf("status read %d times", reads)
		}
	})
	count := strings.Replace(readStatus, `"written": 1`, `"written": 2`, 1)
	// The UTC instant in the ID is unchanged, but checked_at in the
	// journalled payload carries the offset (ADR 0027).
	offset := strings.Replace(readStatus, "01:30:00Z", "02:30:00+01:00", 1)
	testFlexRepeats(t, "status", statusID, readStatus, count, offset, offset)
}

func testFlexRepeats(t *testing.T, kind, id, line, same, later, resumed string) {
	t.Helper()
	for _, tc := range []struct {
		name, replacement string
		stop              bool
	}{
		{"Later/Same", same, false},
		{"Later/Changed", later, true},
		{"Resume/Same", line, false},
		{"Resume/Changed", resumed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := startDeliveryRun(t, deliveryOptions(t))
			path := d.opts.cashLedger
			switch kind {
			case "cost":
				path = costPath(d.opts)
			case "status":
				path += flexStatusSuffix
			}
			writeFile(t, path, line)
			d.exchange(t, "first", id, "first")
			original, _ := d.recorder.Committed(id)
			writeFile(t, path, tc.replacement)
			if strings.HasPrefix(tc.name, "Resume/") {
				d = d.resume(t)
			}
			if tc.stop {
				if kind != "status" {
					writeFile(t, d.opts.cashLedger+flexStatusSuffix, readStatus)
				}
				d.exchange(t, "next")
				requireText(t, d.guard.failure(), filepath.Base(path), id, "run-1.log at sequence 2")
			} else {
				d.exchange(t, "next", "next")
			}
			if strings.Contains(d.out.String(), "not delivered") || strings.Contains(d.out.String(), "is refused") {
				t.Errorf("invalid fixture: %s", d.out.String())
			}
			if got, ok := d.recorder.Committed(id); !ok || !bytes.Equal(event.CanonicalEnvelopeBytes(got.Input), event.CanonicalEnvelopeBytes(original.Input)) {
				t.Errorf("original %s changed: %+v", id, got.Input)
			}
			checkOriginal(t, d.guard.ledger.delivered, "run-1.log", original.Input)
			checkFlexFile(t, path, tc.replacement)
		})
	}
}

func checkFlexFile(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Errorf("Flex file %s changed: %s, %v", path, got, err)
	}
}

func TestFlexCollision(t *testing.T) {
	for _, name := range []string{"Within/TransferFirst", "Later/TransferFirst", "Later/CostFirst", "Resume/TransferFirst", "Resume/CostFirst"} {
		t.Run(name, func(t *testing.T) {
			d := startDeliveryRun(t, deliveryOptions(t))
			first, second := d.opts.cashLedger, costPath(d.opts)
			a, b := ledgerRecord("A"), costRecord("A", false)
			originalType := event.CashMovementEventType
			if strings.HasSuffix(name, "CostFirst") {
				first, second, a, b = second, first, b, a
				originalType = event.CostEventType
			}
			writeFile(t, first, a)
			var want []string
			switch name {
			case "Within/TransferFirst":
				want = []string{flexID}
			case "Resume/TransferFirst":
				// Both files remain after the transfer committed and the
				// cost stopped delivery. Resume continues at sequence 3.
				writeFile(t, second, b)
				d.exchange(t, "first", flexID)
			default:
				d.exchange(t, "first", flexID, "first")
			}
			if strings.HasPrefix(name, "Resume/") {
				d = d.resume(t)
			}
			if name != "Resume/TransferFirst" {
				writeFile(t, second, b)
			}
			writeFile(t, d.opts.cashLedger+flexStatusSuffix, readStatus)
			d.exchange(t, "next", want...)
			requireText(t, d.guard.failure(), filepath.Base(second), flexID, "run-1.log at sequence 2")
			got, ok := d.recorder.Committed(flexID)
			if !ok || got.Input.Type != originalType || got.Input.Sequence != 2 {
				t.Errorf("original %s changed: %+v", flexID, got.Input)
			}
			checkOriginal(t, d.guard.ledger.delivered, "run-1.log", got.Input)
			checkFlexFile(t, first, a)
			checkFlexFile(t, second, b)
		})
	}
}

// A future-dated record whose ID the run already holds is a conflict, not
// a clock refusal: it stays pending with no note (ADR 0027).
func TestFutureOperatorRecordConflictsBeforeClockRefusal(t *testing.T) {
	future := operatorRecord(t, time.Now().Add(time.Hour).Truncate(time.Second))
	d := startDeliveryRun(t, deliveryOptions(t))
	d.exchange(t, future.ID, future.ID)
	writeFile(t, filepath.Join(d.inbox.dir, "f.json"), string(future.Encode()))
	d.exchange(t, "adapter")
	requireText(t, d.guard.failure(), "f.json", future.ID, "run-1.log at sequence 2")
	d.checkNotes(t, "f.json", false)
}

// Each file is settled only at its turn in file-name order, so a conflict
// stops the run with the earlier files delivered and the later ones
// untouched (ADR 0027, "re-delivery on request").
func TestOperatorConflictSettlesInFileOrder(t *testing.T) {
	old := operatorRecord(t, time.Date(2024, time.January, 2, 15, 0, 0, 0, time.UTC))
	oldOff, err := operator.KillSwitch(event.KillSwitchPayload{AccountID: "joint", AsOf: old.At, Engaged: false, Operator: "owner", Detail: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("LaterFilesUnsettled", func(t *testing.T) {
		on, off := switchPair(t)
		d := startDeliveryRun(t, deliveryOptions(t))
		writeFile(t, filepath.Join(d.inbox.dir, "0.json"), string(old.Encode()))
		d.exchange(t, "first", old.ID, "first")
		writeFile(t, filepath.Join(d.inbox.dir, "a.json"), string(on.Encode()))
		writeFile(t, filepath.Join(d.inbox.dir, "b.json"), string(off.Encode()))
		writeFile(t, filepath.Join(d.inbox.dir, "c.json"), string(old.Encode()))
		writeFile(t, filepath.Join(d.inbox.dir, "d.json"), "not a record")
		d.exchange(t, "next", on.ID)
		requireText(t, d.guard.failure(), "b.json", on.ID)
		d.checkNotes(t, "a.json", true)
		d.checkNotes(t, "b.json", false)
		d.checkNotes(t, "c.json", false)
		d.checkNotes(t, "d.json", false)
	})
	t.Run("EarlierFilesDelivered", func(t *testing.T) {
		later := operatorRecord(t, old.At.Add(2*time.Hour))
		d := startDeliveryRun(t, deliveryOptions(t))
		writeFile(t, filepath.Join(d.inbox.dir, "0.json"), string(old.Encode()))
		d.exchange(t, "first", old.ID, "first")
		writeFile(t, filepath.Join(d.inbox.dir, "a.json"), string(later.Encode()))
		writeFile(t, filepath.Join(d.inbox.dir, "b.json"), string(oldOff.Encode()))
		d.exchange(t, "next", later.ID)
		requireText(t, d.guard.failure(), "b.json", old.ID, "run-1.log at sequence 2")
		d.checkNotes(t, "a.json", true)
		d.checkNotes(t, "b.json", false)
	})
}

// A new Flex record ordered before a conflicting one is delivered before
// the run stops, as an operator record is.
func TestFlexConflictKeepsEarlierRecords(t *testing.T) {
	d := startDeliveryRun(t, deliveryOptions(t))
	writeFile(t, d.opts.cashLedger, ledgerRecord("A"))
	d.exchange(t, "first", flexID, "first")
	writeFile(t, d.opts.cashLedger, ledgerRecord("A")+ledgerRecord("B"))
	writeFile(t, costPath(d.opts), costRecord("A", false))
	d.exchange(t, "next", "ibkr-flex:B")
	requireText(t, d.guard.failure(), flexCostsName, flexID, "run-1.log at sequence 2")
}

// A resumed log naming two different inputs under one ID is refused
// whatever their sources, and whether or not a delivery flag is set
// (ADR 0027). One log never holds two groups for an ID, so an identical
// copy within it is refused too: the resume would apply it twice.
func TestRecoveredInputsConflictAcrossSources(t *testing.T) {
	adapter := adapterInput(t, "shared", 2, flexHash)
	flex := adapter
	flex.Source, flex.Sequence = event.FlexSource, 3
	copied := adapter
	copied.Sequence = 3
	entry := func(in event.Envelope) journal.Entry { return journal.Entry{Kind: journal.KindInput, Envelope: in} }
	err := checkRecoveredInputs("run-1.log", []journal.Entry{entry(adapter), entry(flex)})
	requireText(t, err, "shared", "run-1.log", "sequence 2", "sequence 3")
	err = checkRecoveredInputs("run-1.log", []journal.Entry{entry(adapter), entry(copied)})
	requireText(t, err, "shared", "run-1.log", "sequence 3", "repeats")
}

// The resume refuses the contradictory log before it creates anything,
// with neither -operator nor -cash-ledger set (ADR 0027).
func TestAResumeRefusesContradictoryInputsWithoutDeliveryFlags(t *testing.T) {
	dir := t.TempDir()
	crashed := boostOptions(t, dir)
	crashed.logPath = filepath.Join(dir, "run-1.log")
	on, off := switchPair(t)
	recovery := recordedLog(t, crashed.logPath, crashed,
		func(comp composition, _ time.Time) event.Envelope {
			return on.Envelope(2, comp.strategyVersion, comp.configurationHash)
		},
		func(comp composition, _ time.Time) event.Envelope {
			in := off.Envelope(3, comp.strategyVersion, comp.configurationHash)
			in.Source = event.FlexSource
			return in
		})
	if inputs := len(slices.DeleteFunc(slices.Clone(recovery.Entries), func(e journal.Entry) bool { return e.Kind != journal.KindInput })); inputs != 3 {
		t.Fatalf("the crafted log holds %d inputs, want the configuration and both switches", inputs)
	}
	resumed := boostOptions(t, dir)
	resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	resumed.resumePath = crashed.logPath
	refuse(t, "a contradictory resumed log", resumed, on.ID)
	if _, err := os.Stat(resumed.logPath); !os.IsNotExist(err) {
		t.Error("the refused resume left a durable log behind")
	}
}

// A file the engine cannot decode stops the run at its turn with no note,
// whatever ID it claims: whether it repeats or contradicts an input the
// run holds cannot be established, so it may not settle and let later
// records run (ADR 0027, "re-delivery on request"; AGENTS.md rule 5).
func TestUndecodableRecordStops(t *testing.T) {
	on, off := switchPair(t)
	later := operatorRecord(t, on.At.Add(time.Hour))
	unrelated := operatorRecord(t, on.At.Add(2*time.Hour))
	var fields map[string]any
	if err := json.Unmarshal(on.Encode(), &fields); err != nil {
		t.Fatal(err)
	}
	fields["schema_version"] = 99
	changed, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, file string }{
		{"ChangedSchemaUnderAHeldID", string(changed)},
		{"SecondRecordUnderAHeldID", string(unrelated.Encode()) + string(off.Encode())},
		{"NotARecord", "not a record"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := startDeliveryRun(t, deliveryOptions(t))
			writeFile(t, filepath.Join(d.inbox.dir, "0.json"), string(on.Encode()))
			d.exchange(t, "first", on.ID, "first")
			writeFile(t, filepath.Join(d.inbox.dir, "a.json"), c.file)
			writeFile(t, filepath.Join(d.inbox.dir, "b.json"), string(later.Encode()))
			d.exchange(t, "next")
			requireText(t, d.guard.failure(), "a.json", "cannot be decoded")
			d.checkNotes(t, "a.json", false)
			d.checkNotes(t, "b.json", false)
		})
	}
}

// A file that cannot be opened stops the run at its turn: the file before
// it is delivered, and the file after it and the adapter's input are not.
func TestUnreadableRecordStopsTheDelivery(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	first := operatorRecord(t, time.Date(2024, time.January, 2, 15, 0, 0, 0, time.UTC))
	second := operatorRecord(t, first.At.Add(time.Hour))
	third := operatorRecord(t, first.At.Add(2*time.Hour))
	d := startDeliveryRun(t, deliveryOptions(t))
	writeFile(t, filepath.Join(d.inbox.dir, "a.json"), string(first.Encode()))
	unreadable := filepath.Join(d.inbox.dir, "b.json")
	writeFile(t, unreadable, string(second.Encode()))
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
	writeFile(t, filepath.Join(d.inbox.dir, "c.json"), string(third.Encode()))
	d.exchange(t, "adapter", first.ID)
	requireText(t, d.guard.failure(), "read the operator record b.json")
	d.checkNotes(t, "a.json", true)
	d.checkNotes(t, "b.json", false)
	d.checkNotes(t, "c.json", false)
}

// A record that cannot be read stops the run at its turn, so records
// before it are delivered and a conflict before it is reported first
// (ADR 0027, "re-delivery on request").
func TestUnreadableRecordStopsAtItsTurn(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	old := operatorRecord(t, time.Date(2024, time.January, 2, 15, 0, 0, 0, time.UTC))
	on, _ := switchPair(t)
	d := startDeliveryRun(t, deliveryOptions(t))
	writeFile(t, filepath.Join(d.inbox.dir, "0.json"), string(old.Encode()))
	d.exchange(t, "first", old.ID, "first")
	oldOff, err := operator.KillSwitch(event.KillSwitchPayload{AccountID: "joint", AsOf: old.At, Engaged: false, Operator: "owner", Detail: "test"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(d.inbox.dir, "a.json"), string(on.Encode()))
	writeFile(t, filepath.Join(d.inbox.dir, "b.json"), string(oldOff.Encode()))
	unreadable := filepath.Join(d.inbox.dir, "c.json")
	writeFile(t, unreadable, string(old.Encode()))
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
	d.exchange(t, "next", on.ID)
	requireText(t, d.guard.failure(), "b.json", old.ID)
	d.checkNotes(t, "a.json", true)
	d.checkNotes(t, "b.json", false)
	d.checkNotes(t, "c.json", false)
}

// The resume refuses a log repeating one input under its ID before it
// creates anything: applying both copies would count it twice (ADR 0027).
func TestAResumeRefusesARepeatedInput(t *testing.T) {
	dir := t.TempDir()
	crashed := boostOptions(t, dir)
	crashed.logPath = filepath.Join(dir, "run-1.log")
	on, _ := switchPair(t)
	recordedLog(t, crashed.logPath, crashed,
		func(comp composition, _ time.Time) event.Envelope {
			return on.Envelope(2, comp.strategyVersion, comp.configurationHash)
		},
		func(comp composition, _ time.Time) event.Envelope {
			return on.Envelope(3, comp.strategyVersion, comp.configurationHash)
		})
	resumed := boostOptions(t, dir)
	resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	resumed.resumePath = crashed.logPath
	refuse(t, "a resumed log repeating an input", resumed, "repeats")
	if _, err := os.Stat(resumed.logPath); !os.IsNotExist(err) {
		t.Error("the refused resume left a durable log behind")
	}
}
