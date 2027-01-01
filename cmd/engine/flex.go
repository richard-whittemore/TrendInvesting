package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// flexStatusSuffix names the Flex reader's status file beside its ledger
// (adapter/ibkr/flex.py STATUS_SUFFIX).
const flexStatusSuffix = ".status.json"

// flexCostsName is the Flex reader's costs ledger, in the cash ledger's
// folder (adapter/ibkr/flex.py COSTS_NAME).
const flexCostsName = "costs.jsonl"

// flexLedger is -cash-ledger, the Flex reader's ledger of the instance's
// deposits and withdrawals (/var/lib/trend-investing/flex/<instance>/
// cash-movements.jsonl), and its status file beside it. Before each adapter
// input, under the wire guard's lock and after the operator inbox's records,
// every ledger record, every record of the costs ledger beside it
// (costs.jsonl) and the reader's current status not yet journalled in this
// run are delivered as inputs at the next sequences of the run's one input
// sequence: the records in the ledger's order, as account.cash-movement
// version 2, then the costs in theirs, as account.cost version 1, each
// restatement its own input, then the status, as account.flex-status, so a
// status that read is journalled after the records it covers. The handler
// bridges the reconciliation's cash with them (ADR 0019, amended 2026-10-21
// and 2026-12-04).
//
// The engine reads the files and never writes them: the reader writes them
// (ti-flex@<instance>), and nothing the reader writes can place an order. A
// record is journalled once in a run, its ID being the reader's; a run's own
// log, a resumed one included, says which are journalled. A later record
// under a journalled ID is skipped only when its content is identical; a
// different one stops the run at its turn, after the records ordered before
// it, and is left in the files untouched (ADR 0027, amendment "re-delivery
// on request"). A fresh run gets
// every record again: those dated before its book are not applied.
//
// Each line is checked as the reader writes it (event.DecodeFlexLedger). A
// ledger with a line that is not is refused whole: none of its records is
// delivered, the refusal is said once on the engine's output, and a cash
// difference a refused record would have explained is a difference, never
// passed over. The costs ledger is checked and refused alike
// (event.DecodeFlexCosts), on its own: a refused costs ledger stops no
// transfer being delivered, as the reader's costs step stops none being
// recorded. A status the engine cannot read is not delivered, and said
// likewise; the last status journalled stands. A ledger or status not yet
// written delivers nothing. A record or status whose input the recorder did
// not take (a failed write or flush, which ends the log, or its record bound
// or emission ceiling) stops the run, as an operator record does. After a
// failed flush it may or may not be in the log (ADR 0027 §§4-5), so the log
// is recovered to see where it ends; otherwise the next start delivers it.
type flexLedger struct {
	path      string
	accountID string
	// Transfers, costs and statuses share one ID space in this run.
	delivered deliveredInputs
	logName   string
	// said is the last refusal said for the ledger and for the status, so
	// each is said once until it changes.
	saidLedger, saidCosts, saidStatus string
	recorder                          *journal.Recorder
	out                               io.Writer
	// readFile reads a file; nil is os.ReadFile.
	readFile          func(string) ([]byte, error)
	strategyVersion   string
	configurationHash string
}

// openFlexLedger checks -cash-ledger names a ledger of this engine's own
// instance and gathers the Flex inputs recovered, which this run already
// holds. The ledger's records carry no account: the reader writes each
// instance's ledger in its own folder, named for the instance as the
// engine's state folder is (flex/<instance>/ and engines/<instance>/), so a
// ledger in a folder named for another instance is another account's and is
// refused, as is a folder that does not exist. run requires -log and a
// configuration that names an account before it calls this; both are checked
// again here, so a later caller that skips them is refused (fail closed,
// docs/development.md, principle 4).
func openFlexLedger(opts options, comp composition, recovered *journal.Recovery, out io.Writer) (*flexLedger, error) {
	if comp.accountID == "" {
		return nil, errors.New("engine: -cash-ledger requires a configuration that names an account")
	}
	if opts.logPath == "" {
		return nil, errors.New("engine: -cash-ledger requires -log: the Flex inputs are journalled in the run's durable log, which says which are delivered")
	}
	folder := filepath.Dir(filepath.Clean(opts.cashLedger))
	info, err := os.Stat(folder)
	if err != nil {
		return nil, fmt.Errorf("engine: the Flex ledger's folder: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("engine: the Flex ledger's folder %s is not a directory", folder)
	}
	instance, state := filepath.Base(folder), filepath.Base(filepath.Dir(filepath.Clean(opts.logPath)))
	if instance != state {
		return nil, fmt.Errorf("engine: the Flex ledger %s is instance %s's, but this engine's state folder is %s's: a ledger is read only by its own instance's engine (docs/manual/reconciliation.md)", opts.cashLedger, instance, state)
	}
	l := &flexLedger{
		path: opts.cashLedger, accountID: comp.accountID, logName: filepath.Base(opts.logPath),
		delivered: deliveredInputs{}, out: out,
		strategyVersion: comp.strategyVersion, configurationHash: comp.configurationHash,
	}
	if recovered != nil {
		if err := l.delivered.restore(filepath.Base(opts.resumePath), event.FlexSource, recovered.Entries); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// pending returns every decoded Flex input in delivery order: the ledger's
// records, the costs, then the status, including those already journalled,
// whose copy and conflict checks deliver makes at their turn (ADR 0027,
// amendment "re-delivery on request"). The status is read first:
// the reader writes its ledger and its costs before the status saying
// "read" (adapter/ibkr/flex.py, read_once), so a ledger and a costs ledger
// read after the status hold every transfer and cost that status covers,
// and a reading that finishes between the reads only adds records, never a
// coverage the delivered records lack (ADR 0019, amended 2026-10-21 and
// 2026-12-04).
func (l *flexLedger) pending() []event.Envelope {
	var out []event.Envelope
	// A record the run already holds is checked at its turn in deliver, so
	// a conflict stops delivery after the records ordered before it (ADR
	// 0027, amendment "re-delivery on request").
	queue := func(in event.Envelope) { out = append(out, in) }
	rawStatus, statusRead := l.read(l.path+flexStatusSuffix, &l.saidStatus)
	if raw, ok := l.read(l.path, &l.saidLedger); ok {
		records, err := event.DecodeFlexLedger(raw)
		if err != nil {
			l.say(&l.saidLedger, fmt.Sprintf("engine: the Flex ledger %s is refused, so none of its transfers is delivered: %v", l.path, err))
		} else {
			l.saidLedger = ""
			for _, r := range records {
				queue(l.envelope(r.ID, event.CashMovementEventType, event.CashMovementTransferVersion, r.Payload.AsOf, r.Payload))
			}
		}
	}
	if raw, ok := l.read(filepath.Join(filepath.Dir(l.path), flexCostsName), &l.saidCosts); ok {
		records, err := event.DecodeFlexCosts(raw)
		if err != nil {
			l.say(&l.saidCosts, fmt.Sprintf("engine: the Flex costs ledger beside %s is refused, so none of its costs is delivered: %v", l.path, err))
		} else {
			l.saidCosts = ""
			for _, r := range records {
				queue(l.envelope(r.ID, event.CostEventType, event.CostSchemaVersion, r.Payload.AsOf, r.Payload))
			}
		}
	}
	if statusRead {
		status, err := event.DecodeFlexStatus(rawStatus, l.accountID)
		if err != nil {
			l.say(&l.saidStatus, fmt.Sprintf("engine: the Flex status %s%s is not delivered: %v", l.path, flexStatusSuffix, err))
		} else {
			l.saidStatus = ""
			id := "ibkr-flex-status:" + status.CheckedAt.UTC().Format(time.RFC3339) + ":" + status.State + ":" + status.CoveredTo
			queue(l.envelope(id, event.FlexStatusEventType, event.FlexStatusSchemaVersion, status.CheckedAt, status))
		}
	}
	return out
}

// skipCopy reports whether in is an identical copy of an input this run
// holds, which is skipped; a different input under its ID is an error
// naming the file that supplied it, since transfers and costs can carry
// the same ID and the ID alone is ambiguous (ADR 0027, amendment
// "re-delivery on request").
func (l *flexLedger) skipCopy(in event.Envelope) (bool, error) {
	_, found, err := l.delivered.lookup(in, l.recorder, l.logName)
	if err == nil {
		return found, nil
	}
	path := l.path
	switch in.Type {
	case event.CostEventType:
		path = filepath.Join(filepath.Dir(l.path), flexCostsName)
	case event.FlexStatusEventType:
		path += flexStatusSuffix
	}
	return false, fmt.Errorf("engine: Flex input %s in %s: %w, so it is not applied and the run stops", in.Type, path, err)
}

// read returns the file at path, or false when it is not there yet or
// cannot be read, which is said once.
func (l *flexLedger) read(path string, said *string) ([]byte, bool) {
	readFile := l.readFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	raw, err := readFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false
	case err != nil:
		l.say(said, fmt.Sprintf("engine: read %s: %v", path, err))
		return nil, false
	}
	return raw, true
}

func (l *flexLedger) say(said *string, text string) {
	if *said == text {
		return
	}
	*said = text
	_ = servicePrintf(l.out, "%s\n", text)
}

func (l *flexLedger) envelope(id, eventType string, version uint32, at time.Time, payload any) event.Envelope {
	raw, err := json.Marshal(payload)
	if err != nil {
		// Unreachable: both payloads are plain structs of strings, numbers
		// and times already validated.
		panic(fmt.Sprintf("engine: encode %s: %v", id, err))
	}
	return event.Envelope{
		ID: id, Type: eventType, SchemaVersion: version, EnvelopeVersion: event.CurrentEnvelopeVersion,
		EventTime: at, RecordedAt: at, Source: event.FlexSource,
		StrategyVersion: l.strategyVersion, ConfigurationHash: l.configurationHash,
		PayloadHash: event.HashPayload(raw), Payload: raw,
	}
}

// deliver applies every pending Flex input through engine at the sequence
// the adapter's input names, returning the sequence the adapter's input is
// recorded at, as operatorInbox.deliver does. An input the handler refused
// was journalled, is said, and is not delivered again. An identical copy of
// a held input is skipped; a different input under a held ID stops
// delivery at its turn, after the inputs before it (ADR 0027, amendment
// "re-delivery on request"). A recording failure stops delivery even if a
// prefix committed and spent the sequence (ADR 0027).
func (l *flexLedger) deliver(ctx context.Context, engine *replay.Engine, input event.Envelope) (sequence uint64, failed error) {
	next, ok := engine.Next()
	if !ok || next != input.Sequence {
		return input.Sequence, nil
	}
	pending := l.pending()
	for _, in := range pending {
		select {
		case <-ctx.Done():
			return next, nil
		default:
		}
		in.Sequence = next
		if skip, err := l.skipCopy(in); err != nil {
			return next, err
		} else if skip {
			continue
		}
		_, err := engine.Apply(ctx, in)
		committed, ok := l.recorder.Committed(in.ID)
		if !ok || committed.Input.Sequence != next {
			if err == nil {
				err = errors.New("the recorder did not take it")
			}
			if durability := new(journal.DurabilityError); errors.As(err, &durability) {
				// It may or may not be in the log (ADR 0027 §§4-5), so no
				// delivery is promised.
				return next, &namedRecording{what: "Flex input " + in.ID, err: err}
			}
			if ceiling := new(journal.EmissionLimitError); errors.As(err, &ceiling) {
				// The input is not recorded and the run stops; no future
				// delivery is promised (ADR 0017; docs/manual/operator.md,
				// troubleshooting).
				return next, fmt.Errorf("engine: Flex input %s was not delivered and the run stops; it caused more decisions than one input may (the emission ceiling), so a later run may stop on it again: %w", in.ID, err)
			}
			return next, fmt.Errorf("engine: Flex input %s was not delivered, so it is delivered at the next start: %w", in.ID, err)
		}
		if l.recorder.Failed() {
			return next + 1, fmt.Errorf("engine: Flex input %s was recorded at sequence %d with incomplete decisions, so the run stops: %w", in.ID, next, err)
		}
		l.delivered[in.ID] = loggedInput{input: committed.Input, log: l.logName}
		_ = servicePrintf(l.out, "engine: recorded Flex input %s at sequence %d\n", in.ID, next)
		if err != nil {
			_ = servicePrintf(l.out, "engine: the run refused Flex input %s: %v\n", in.ID, err)
		}
		next++
	}
	return next, nil
}
