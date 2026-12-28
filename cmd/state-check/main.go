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

// stateAt checks input order across the entire recording before selecting
// a prefix, so a later group cannot repeat the request (ADR 0030 §§4–5).
func stateAt(entries []journal.Entry, want uint64) (*event.AccountStatePayload, error) {
	var input uint64
	for i, entry := range entries {
		e := entry.Envelope
		if entry.Kind != journal.KindInput {
			if input == 0 {
				return nil, fmt.Errorf("record %d: decision before the first input", i+1)
			}
			continue
		}
		switch e.Type {
		case event.AccountStateEventType:
			return nil, fmt.Errorf("record %d: account state must be a decision", i+1)
		case event.InputRefusedEventType:
			return nil, fmt.Errorf("record %d: refusal mark must be a decision", i+1)
		}
		if e.Sequence <= input {
			return nil, fmt.Errorf("record %d: input sequence %d must be greater than %d", i+1, e.Sequence, input)
		}
		input = e.Sequence
	}

	var previous string
	for start := 0; start < len(entries) && entries[start].Envelope.Sequence <= want; {
		end := start + 1
		for end < len(entries) && entries[end].Kind != journal.KindInput {
			end++
		}
		in := entries[start].Envelope
		if start == 0 {
			if in.Sequence != 1 || in.Type != event.TargetWeightConfigurationEventType {
				return nil, fmt.Errorf("record 1: expected configuration at sequence 1")
			}
			if end != 1 {
				return nil, fmt.Errorf("record 2: configuration must stand alone")
			}
		} else {
			state, err := groupState(entries[start:end], start+1, entries[0].Envelope.ID, previous)
			if err != nil {
				return nil, err
			}
			if in.Sequence == want {
				return state, nil
			}
			previous = entries[end-1].Envelope.ID
		}
		start = end
	}
	return nil, fmt.Errorf("no state for input %d", want)
}

// groupState requires one concluding replacement. A stopping mark blocks
// even a seemingly complete replacement (ADR 0030 §§1, 3–4).
func groupState(group []journal.Entry, record int, configuration, previous string) (*event.AccountStatePayload, error) {
	in := group[0].Envelope
	if in.Type == event.TargetWeightConfigurationEventType {
		return nil, fmt.Errorf("record %d: repeated configuration", record)
	}
	refusal, marked := journal.Refusals(group)[0]
	if refusal.Damaged != nil {
		return nil, fmt.Errorf("record %d: %w", record, refusal.Damaged)
	}
	if marked && (event.RefusalStopsRun(in.Type) || event.RefuseAmbiguousPayload(in.Type, in.Payload) != nil) {
		return nil, fmt.Errorf("record %d: stopping refusal: state needs investigation", record)
	}
	last := len(group) - 1
	var markID string
	for i := 1; i <= last; i++ {
		d := group[i].Envelope
		switch d.Type {
		case event.InputRefusedEventType:
			if _, err := event.RefusalMarkReason(in, d); err != nil {
				return nil, fmt.Errorf("record %d: %w", record+i, err)
			}
			if i != last-1 || group[last].Envelope.Type != event.AccountStateEventType {
				return nil, fmt.Errorf("record %d: refusal mark must be immediately before account state", record+i)
			}
			markID = d.ID
		case event.AccountStateEventType:
			if i != last {
				if group[i+1].Envelope.Type == event.AccountStateEventType {
					return nil, fmt.Errorf("record %d: duplicate account state", record+i+1)
				}
				return nil, fmt.Errorf("record %d: account state must be last in its group", record+i+1)
			}
			state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
			if err != nil {
				return nil, fmt.Errorf("record %d: %w", record+i, err)
			}
			if field := linkMismatch(in, d, &state, configuration, previous, markID); field != "" {
				return nil, fmt.Errorf("record %d: %s mismatch", record+i, field)
			}
			return &state, nil
		}
	}
	return nil, fmt.Errorf("record %d: missing account state for input %d", record, in.Sequence)
}

// linkMismatch checks the decoded replacement against recorded evidence.
// The codec requires exactly one of start and predecessor, and a refusal
// reference exactly for a refused report (ADR 0030 §§2–4).
func linkMismatch(in, d event.Envelope, state *event.AccountStatePayload, configuration, previous, markID string) string {
	switch {
	case state.InputID != in.ID:
		return "input ID"
	case state.InputType != in.Type:
		return "input type"
	case state.InputSequence != in.Sequence:
		return "input sequence"
	case d.CausationID != in.ID:
		return "causation"
	case d.ID != fmt.Sprintf("account-state:%d", in.Sequence):
		return "state ID"
	case state.Start != nil && (previous != "" || state.Start.ConfigurationInputID != configuration):
		return "start"
	case state.PreviousStateID != nil && *state.PreviousStateID != previous:
		return "predecessor"
	}
	var reference string
	if report := state.Report; report != nil && report.RefusalDecisionID != nil {
		reference = *report.RefusalDecisionID
	}
	if reference != markID || (markID != "" && markID != "input-refused:"+in.ID) {
		return "refusal mark"
	}
	return ""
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
