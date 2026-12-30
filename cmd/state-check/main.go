// Command state-check reads a synthetic recording for the adapter tests
// (ADR 0030 §§4–5). It has no installed reader.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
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

// stateAt returns the account state that concludes input want (ADR 0030 §§1–5).
// It checks run stamps and input and decision sequences across the recording
// so a later group cannot repeat the request. It checks group conclusions,
// marks and state links only through the requested input.
func stateAt(entries []journal.Entry, want uint64) (*event.AccountStatePayload, error) {
	var links stateLinks
	var input, output uint64
	for i, entry := range entries {
		e := entry.Envelope
		if i > 0 {
			if e.ConfigurationHash != links.hash {
				return nil, fmt.Errorf("record %d: configuration hash mismatch", i+1)
			}
			if e.StrategyVersion != links.version {
				return nil, fmt.Errorf("record %d: strategy version mismatch", i+1)
			}
		}
		if entry.Kind != journal.KindInput {
			if input == 0 {
				return nil, fmt.Errorf("record %d: decision before the first input", i+1)
			}
			output++
			if e.Sequence != output {
				return nil, fmt.Errorf("record %d: decision sequence %d, want %d", i+1, e.Sequence, output)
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
		if i > 0 && e.Sequence != input+1 {
			return nil, fmt.Errorf("record %d: input sequence %d, want %d", i+1, e.Sequence, input+1)
		}
		input = e.Sequence
		if i == 0 {
			if e.Sequence != 1 || e.Type != event.TargetWeightConfigurationEventType {
				return nil, fmt.Errorf("record 1: expected configuration at sequence 1")
			}
			if len(entries) > 1 && entries[1].Kind != journal.KindInput {
				return nil, fmt.Errorf("record 2: configuration must stand alone")
			}
			var err error
			links, err = openingLinks(e)
			if err != nil {
				return nil, fmt.Errorf("record 1: %w", err)
			}
		}
	}

	for start := 1; start < len(entries) && entries[start].Envelope.Sequence <= want; {
		end := start + 1
		for end < len(entries) && entries[end].Kind != journal.KindInput {
			end++
		}
		state, err := groupState(entries[start:end], start+1, links)
		if err != nil {
			return nil, err
		}
		if entries[start].Envelope.Sequence == want {
			return state, nil
		}
		links.previous = entries[end-1].Envelope.ID
		start = end
	}
	return nil, fmt.Errorf("no state for input %d", want)
}

// stateLinks holds the run identity read from the configuration record
// (its ID, hash, strategy version, account and strategy) and the state ID
// of the previous group. Every predecessor has already matched the same
// opening account and strategy, so only the state ID changes between
// groups (ADR 0030 §§1–2, 4).
type stateLinks struct {
	configurationID, hash, version string
	account, strategy, previous    string
}

// openingLinks derives the run identity without load-time defaults
// (ADR 0016, ADR 0030 §1). readEntries has checked the header stamp.
func openingLinks(in event.Envelope) (stateLinks, error) {
	if in.Source != "engine" {
		return stateLinks{}, fmt.Errorf("configuration source mismatch")
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := event.DecodeStrict(in.Payload, &cfg); err != nil {
		return stateLinks{}, fmt.Errorf("invalid configuration: %w", err)
	}
	// The file readers already reject repeated keys. Struct decoding
	// still folds case and repairs broken text (ADR 0030 §1, engine manual).
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(in.Payload, &fields); err != nil {
		return stateLinks{}, fmt.Errorf("invalid configuration: %w", err)
	}
	if fields["account_id"] == nil || cfg.AccountID == "" ||
		fields["strategy_id"] == nil || cfg.StrategyID == "" ||
		strings.TrimSpace(cfg.AccountID) != cfg.AccountID || strings.ContainsRune(cfg.AccountID, utf8.RuneError) {
		return stateLinks{}, fmt.Errorf("invalid configuration identity")
	}
	if err := cfg.ValidateSchema(in.SchemaVersion); err != nil {
		return stateLinks{}, fmt.Errorf("invalid configuration: %w", err)
	}
	if event.TargetWeightConfigurationHash(cfg) != in.ConfigurationHash {
		return stateLinks{}, fmt.Errorf("configuration hash mismatch")
	}
	id, _, _, err := event.DecomposeStrategyVersion(in.StrategyVersion)
	if err != nil || id != cfg.StrategyID {
		return stateLinks{}, fmt.Errorf("strategy version mismatch")
	}
	return stateLinks{
		configurationID: in.ID, hash: in.ConfigurationHash, version: in.StrategyVersion,
		account: cfg.AccountID, strategy: cfg.StrategyID,
	}, nil
}

// groupState requires one concluding replacement. A stopping mark blocks
// even a seemingly complete replacement (ADR 0030 §§1, 3–4).
// Stricter than the recorder under ADR 0030 §1, the helper refuses reads
// from a repeated configuration onward, even if it has a state
// (docs/manual/engine.md, "Account state in tests").
func groupState(group []journal.Entry, record int, links stateLinks) (*event.AccountStatePayload, error) {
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
			if field := stampMismatch(in, d); field != "" {
				return nil, fmt.Errorf("record %d: %s mismatch", record+i, field)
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
			if field := linkMismatch(in, d, &state, links, markID); field != "" {
				return nil, fmt.Errorf("record %d: %s mismatch", record+i, field)
			}
			return &state, nil
		}
	}
	return nil, fmt.Errorf("record %d: missing account state for input %d", record, in.Sequence)
}

// stampMismatch checks a refusal mark or account state against its input
// (ADR 0030 §§2–4). stateAt checks both sequences and the run identity.
func stampMismatch(in, d event.Envelope) string {
	stamp := replay.Stamp(in, d, d.Sequence)
	switch {
	case d.CausationID != stamp.CausationID:
		return "causation"
	case d.CorrelationID != stamp.CorrelationID:
		return "correlation"
	case d.Source != "target-weight":
		return "source"
	case d.ConfigurationHash != in.ConfigurationHash:
		return "configuration hash"
	case d.StrategyVersion != in.StrategyVersion:
		return "strategy version"
	case !d.EventTime.Equal(in.EventTime):
		return "event time"
	case !d.RecordedAt.Equal(in.RecordedAt):
		return "recorded at"
	}
	return ""
}

// linkMismatch checks the decoded replacement against recorded evidence.
// The codec requires exactly one of start and predecessor, and a refusal
// reference exactly for a refused report (ADR 0030 §§2–4).
func linkMismatch(in, d event.Envelope, state *event.AccountStatePayload, links stateLinks, markID string) string {
	switch {
	case state.InputID != in.ID:
		return "input ID"
	case state.InputType != in.Type:
		return "input type"
	case state.InputSequence != in.Sequence:
		return "input sequence"
	}
	if field := stampMismatch(in, d); field != "" {
		return field
	}
	switch {
	case state.AccountID != links.account:
		return "account"
	case state.StrategyID != links.strategy:
		return "strategy"
	case d.ID != fmt.Sprintf("account-state:%d", in.Sequence):
		return "state ID"
	case links.previous == "" && state.Start == nil:
		return "start"
	case state.Start != nil && (links.previous != "" || state.Start.ConfigurationInputID != links.configurationID):
		return "start"
	case state.PreviousStateID != nil && *state.PreviousStateID != links.previous:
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
	var entries []journal.Entry
	var hash, version string
	switch format {
	case "log":
		recovery, err := journal.RecoverLog(f)
		if err != nil {
			return nil, err
		}
		entries = recovery.Entries
		hash, version = recovery.Header.ConfigurationHash, recovery.Header.StrategyVersion
	case "journal":
		header, records, err := journal.Read(f)
		if err != nil {
			return nil, err
		}
		if _, err := journal.VerifyRecords(header, records); err != nil {
			return nil, err
		}
		hash, version = header.ConfigurationHash, header.StrategyVersion
		entries = make([]journal.Entry, len(records))
		for i, r := range records {
			entries[i] = journal.Entry{Kind: r.Kind, Envelope: r.Envelope}
		}
	default:
		return nil, fmt.Errorf("unknown recording format %q", format)
	}
	if len(entries) > 0 {
		first := entries[0].Envelope
		if first.ConfigurationHash != hash {
			return nil, fmt.Errorf("record 1: header configuration hash mismatch")
		}
		if first.StrategyVersion != version {
			return nil, fmt.Errorf("record 1: header strategy version mismatch")
		}
	}
	return entries, nil
}
