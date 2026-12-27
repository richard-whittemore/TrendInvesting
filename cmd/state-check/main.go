// Command state-check reads a synthetic recording for the adapter tests
// (ADR 0030 §§4–5). It has no installed reader.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, out, diagnostic io.Writer) int {
	var path string
	refuse := func(err error) int {
		_ = json.NewEncoder(diagnostic).Encode(struct {
			File  string `json:"file"`
			Error string `json:"error"`
		}{path, err.Error()})
		return 1
	}
	if len(args) != 3 {
		return refuse(fmt.Errorf("usage: state-check log|journal PATH INPUT_SEQUENCE"))
	}
	path = args[1]
	want, err := strconv.ParseUint(args[2], 10, 64)
	if err != nil {
		return refuse(err)
	}
	f, err := os.Open(path) // #nosec G703 -- this test command only reads the recording its caller names (ADR 0030 §5).
	if err != nil {
		return refuse(err)
	}
	entries, err := readEntries(args[0], f)
	closeErr := f.Close()
	if err != nil {
		return refuse(err)
	}
	if closeErr != nil {
		return refuse(closeErr)
	}
	state, err := stateAt(entries, want)
	if err != nil {
		return refuse(err)
	}
	if err := json.NewEncoder(out).Encode(state); err != nil {
		return refuse(err)
	}
	return 0
}

// stateAt checks input order across the recording so a later group cannot
// repeat the requested sequence (ADR 0030 §§4–5), and refuses any record
// before the first input (ADR 0030 §4). Through the requested input, a state
// decision must end its group (ADR 0030 §1).
func stateAt(entries []journal.Entry, want uint64) (*event.AccountStatePayload, error) {
	var input uint64
	var seenState bool
	var selected *event.AccountStatePayload
	for i, entry := range entries {
		e := entry.Envelope
		if e.Type == event.AccountStateEventType && entry.Kind != journal.KindDecision {
			return nil, fmt.Errorf("record %d: account state must be a decision", i+1)
		}
		if entry.Kind == journal.KindInput {
			if e.Sequence <= input {
				return nil, fmt.Errorf("record %d: input sequence %d must be greater than %d", i+1, e.Sequence, input)
			}
			input = e.Sequence
			seenState = false
			continue
		}
		if input == 0 {
			return nil, fmt.Errorf("record %d: decision before the first input", i+1)
		}
		if input > want {
			continue
		}
		if seenState {
			if e.Type == event.AccountStateEventType {
				return nil, fmt.Errorf("record %d: duplicate account state", i+1)
			}
			return nil, fmt.Errorf("record %d: account state must be last in its group", i+1)
		}
		if e.Type != event.AccountStateEventType {
			continue
		}
		state, err := event.DecodeAccountState(e.Payload, e.SchemaVersion)
		if err != nil {
			return nil, fmt.Errorf("record %d: %w", i+1, err)
		}
		seenState = true
		if input == want {
			selected = &state
		}
	}
	if selected == nil {
		return nil, fmt.Errorf("no state for input %d", want)
	}
	return selected, nil
}

// readEntries keeps the interleaved order and record kinds in both formats
// (ADR 0030 §4). Only a durable log has commits.
func readEntries(format string, f io.Reader) ([]journal.Entry, error) {
	switch format {
	case "log":
		recovery, err := journal.RecoverLog(f)
		return recovery.Entries, err
	case "journal":
		header, records, err := journal.Read(f)
		if err != nil {
			return nil, err
		}
		if _, err := journal.VerifyRecords(header, records); err != nil {
			return nil, err
		}
		entries := make([]journal.Entry, len(records))
		for i, r := range records {
			entries[i] = journal.Entry{Kind: r.Kind, Envelope: r.Envelope}
		}
		return entries, nil
	default:
		return nil, fmt.Errorf("unknown recording format %q", format)
	}
}
