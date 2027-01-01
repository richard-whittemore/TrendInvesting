// Package shadow re-decides a recorded run with a candidate build and
// compares every decision record with the one the run recorded: the shadow
// replay (docs/manual/shadow-replay.md).
//
// A durable log holds every input a run read, each followed by the decisions
// it caused, in the order the engine committed them (ADR 0027), and the
// engine decides from its inputs alone (ADR 0016; AGENTS.md, determinism).
// So a candidate handler given the log's inputs, through the same Recorder
// and replay.Engine the engine composes, must make the same records; any
// record it makes differently is a change in what the candidate decides.
package shadow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// The kinds of difference a replay names.
const (
	// KindChanged is a record both made, with different content.
	KindChanged = "changed"
	// KindMissing is a record the log holds that the candidate did not make.
	KindMissing = "not re-decided"
	// KindNew is a record the candidate made that the log does not hold.
	KindNew = "new"
	// KindReordered is a group whose records match but in another order.
	KindReordered = "reordered"
	// KindConfiguration is a configuration input the candidate composes
	// differently from the one the log opens with.
	KindConfiguration = "configuration"
	// KindIdentity is a candidate record that cannot show it belongs to
	// the composed strategy and rules (ADR 0016). It is never declarable.
	KindIdentity = "strategy identity"
	// KindNotRecorded is a recorded input the candidate's engine refused
	// before its handler read it, after which nothing can be compared. It is
	// never declarable: it is a replay that could not be made.
	KindNotRecorded = "input not recorded"
)

// Difference is one record the candidate made differently, named by the
// session and the log record it falls in.
type Difference struct {
	Kind string
	// Session is the New York date of the input that caused the record.
	Session string
	// Record is the record's position in the log, from 1; for a record
	// only the candidate made, the position of the last record of its
	// input's group, which it would follow.
	Record int
	// Input and InputType name the input whose group holds the record.
	Input, InputType string
	// Type and ID name the record.
	Type, ID string
	// Detail says what differs.
	Detail string
	// Declared is the declaration that expected this difference, or nil.
	Declared *Declaration
}

// Run is one log's replay: what it holds and every difference found.
type Run struct {
	Records, Inputs, Decisions int
	// Sessions lists, in log order, the New York dates of session closes the
	// candidate recorded and accepted (docs/manual/shadow-replay.md, "Reading the result").
	Sessions    []string
	Differences []Difference
	// Refusals counts every input the candidate refused, even when its
	// decisions match (docs/manual/shadow-replay.md, "Reading the result").
	Refusals int
	// RefusedCloses lists, in log order, the New York dates of session
	// closes the candidate refused, which are not sessions compared and
	// which the report names (docs/manual/shadow-replay.md, "Reading the result").
	RefusedCloses []string
	// UnmatchedRefusedCloses lists, in log order, the refused closes that
	// production's log does not record as refused with the same reason: the
	// candidate never re-decided them, so each fails the log
	// (docs/manual/shadow-replay.md, "Reading the result").
	UnmatchedRefusedCloses []string
	// UnmatchedRefusedInputs lists all other refusals without sufficient
	// evidence, in log order. Detail holds the reason. Keep these outside
	// Differences so no declaration covers the refusal itself
	// (docs/manual/shadow-replay.md, "Reading the result").
	UnmatchedRefusedInputs []Difference
	// Stopped says why the replay stopped at an input; any later inputs were
	// not compared, and a stopped log fails (docs/manual/shadow-replay.md,
	// "Reading the result").
	Stopped string
}

// group is one committed input with its decisions, and where it starts in
// the log (from 0).
type group struct {
	start   int
	entries []journal.Entry
}

// ErrComposedIdentity marks a candidate whose composed strategy version
// cannot be read, or whose rules version is not dot-separated numbers: a
// defect of the candidate's identity (ADR 0016), never explained by a rules
// change.
var ErrComposedIdentity = errors.New("the candidate's composed strategy identity is refused")

// CheckComposedVersion returns the candidate's strategy ID and rules version
// (ADR 0016). An unreadable version or rules other than dot-separated numbers
// yield ErrComposedIdentity. Check before any comparison so an early stop
// cannot skip the refusal.
func CheckComposedVersion(composedVersion string) (strategy, rules string, err error) {
	strategy, rules, _, err = event.DecomposeStrategyVersion(composedVersion)
	if err != nil {
		return "", "", fmt.Errorf("shadow: cannot read the candidate's composed strategy version: %w (%w)", err, ErrComposedIdentity)
	}
	if _, ok := rulesNumbers(rules); !ok {
		return "", "", fmt.Errorf("shadow: the candidate's composed rules version %q is not dot-separated numbers (%w)", rules, ErrComposedIdentity)
	}
	return strategy, rules, nil
}

// ErrRecordedIdentity marks a recorded log whose header's strategy version
// cannot be read, or one of whose committed records, input or decision, does
// not carry the header's strategy ID and rules version (ADR 0016;
// docs/manual/shadow-replay.md, "What can go wrong"). The candidate is
// compared with the recorded version, so a log whose records disagree with
// its header proves nothing, whatever rules it records.
var ErrRecordedIdentity = errors.New("the recorded log's strategy identity is refused")

// CheckRecordedIdentity checks the identity recovery records, before
// anything takes a recorded version (ADR 0016): the header's version must
// decompose with dot-separated numbers for its rules, and every committed
// record must carry the header's exact strategy ID and rules version: the
// opening input, a run's configuration; every later input, the engine's run
// approval and Flex inputs and the adapter's alike, since each is stamped
// with the run's own strategy version; and every decision, refusal marks
// included. Only the build may differ. Only committed records are checked:
// a torn tail is never replayed (ADR 0027). The first record refused is
// named by its position, from 1.
func CheckRecordedIdentity(recovery journal.Recovery) error {
	strategy, rules, _, err := event.DecomposeStrategyVersion(recovery.Header.StrategyVersion)
	if err != nil {
		return fmt.Errorf("shadow: the log's header records a strategy version that cannot be read: %w (%w)", err, ErrRecordedIdentity)
	}
	if _, ok := rulesNumbers(rules); !ok {
		return fmt.Errorf("shadow: the log's header records rules version %q, which is not dot-separated numbers (%w)", Mask(rules), ErrRecordedIdentity)
	}
	for i, entry := range recovery.Entries {
		e := entry.Envelope
		id, recordedRules, _, err := event.DecomposeStrategyVersion(e.StrategyVersion)
		if err != nil {
			return fmt.Errorf("shadow: record %d (%s %q) does not carry its header's strategy identity %s/%s: its strategy version cannot be read: %v (%w)",
				i+1, Mask(e.Type), Mask(e.ID), Mask(strategy), Mask(rules), Mask(err.Error()), ErrRecordedIdentity)
		}
		if id != strategy || recordedRules != rules {
			return fmt.Errorf("shadow: record %d (%s %q) does not carry its header's strategy identity: the header records %s/%s, the record %s/%s (%w)",
				i+1, Mask(e.Type), Mask(e.ID), Mask(strategy), Mask(rules), Mask(id), Mask(recordedRules), ErrRecordedIdentity)
		}
	}
	return nil
}

// Replay applies every input of recovery to candidate, composed exactly as
// the engine composes its handler (a journal.Recorder behind a
// replay.Engine, cmd/engine's run), and compares the group each input
// commits with the group the log holds for it. Records are paired by ID
// within the group. Each decision must name the strategy and rules of
// composedVersion (ADR 0016), even on a log recorded under older rules
// (docs/manual/shadow-replay.md, "Logs recorded under older rules").
// The build and the output sequence are ignored so an earlier change
// does not cause a difference in every record after it.
//
// A log whose records do not carry its header's identity
// (CheckRecordedIdentity) is refused before any input is applied. A log that
// commits nothing, or opens with a decision, is refused: it is not a run,
// and is never read as one with no sessions. After the candidate's engine
// returns event.ProcessingFailedError the replay stops: a driver
// applies nothing further (ADR 0027, note of 2026-12-17).
func Replay(ctx context.Context, recovery journal.Recovery, candidate replay.Handler, composedVersion string) (Run, error) {
	strategy, rules, err := CheckComposedVersion(composedVersion)
	if err != nil {
		return Run{}, err
	}
	// Before any input is applied, so a bad record in a later group refuses
	// the whole log and no session of it is counted.
	if err := CheckRecordedIdentity(recovery); err != nil {
		return Run{}, err
	}
	groups, err := groupsOf(recovery.Entries)
	if err != nil {
		return Run{}, err
	}
	recorder := journal.NewRecorder(candidate)
	// New refuses only a nil handler, and recorder is not nil.
	engine, _ := replay.New(recorder)
	run := Run{Records: len(recovery.Entries)}
	// The recorder keeps an input ID's first group (journal.Recorder), and
	// the engine answers an input it has committed from that group rather
	// than applying it again, so it never commits one ID twice. A log that
	// does cannot have its later group compared, and the replay stops there
	// rather than compare it with the first.
	firstRecord := map[string]int{}
	// Production's refusal marks by input position (sameRecordedRefusal).
	marks := journal.Refusals(recovery.Entries)
	for i, g := range groups {
		if err := ctx.Err(); err != nil {
			return Run{}, err
		}
		input := g.entries[0].Envelope
		session := SessionOf(input.EventTime)
		if first, seen := firstRecord[input.ID]; seen {
			run.Stopped = fmt.Sprintf("input %s is recorded more than once in this log (records %d and %d), which the engine never does, so its later group cannot be told from the first and the %d input(s) from it on were not compared", input.ID, first, g.start+1, len(groups)-i)
			return run, nil
		}
		firstRecord[input.ID] = g.start + 1
		run.Inputs++
		run.Decisions += len(g.entries) - 1
		_, applyErr := engine.Apply(ctx, input)
		committed, ok := recorder.Committed(input.ID)
		if !ok || !bytes.Equal(event.CanonicalEnvelopeBytes(committed.Input), event.CanonicalEnvelopeBytes(input)) {
			reason := "the candidate's engine refused it"
			if applyErr != nil {
				reason += ": " + applyErr.Error()
			}
			run.Differences = append(run.Differences, Difference{
				Kind: KindNotRecorded, Session: session, Record: g.start + 1, Input: input.ID, InputType: input.Type,
				Type: input.Type, ID: input.ID, Detail: reason,
			})
			run.Stopped = fmt.Sprintf("the candidate did not record input %s (record %d), so the %d input(s) after it were not compared", input.ID, g.start+1, len(groups)-i-1)
			return run, nil
		}
		if applyErr != nil || committed.Refusal != "" {
			run.Refusals++
			// The recorder commits no refusal without text, so the committed
			// text is the reason; an empty one never matches production's
			// (docs/manual/engine.md, "Apply error inspection").
			reason := committed.Refusal
			evidenced := refusalEvidenced(committed, marks, g.start, reason, g.entries)
			if input.Type == event.SessionClosedEventType {
				run.RefusedCloses = append(run.RefusedCloses, session)
				if !evidenced {
					run.UnmatchedRefusedCloses = append(run.UnmatchedRefusedCloses, session)
				}
			} else if !evidenced {
				run.UnmatchedRefusedInputs = append(run.UnmatchedRefusedInputs, Difference{
					Session: session, Record: g.start + 1, Input: input.ID, InputType: input.Type, Detail: reason,
				})
			}
		} else if input.Type == event.SessionClosedEventType {
			run.Sessions = append(run.Sessions, session)
		}
		run.Differences = append(run.Differences, compareGroup(g, committed.Decisions, committed.Refusal, session, strategy, rules)...)
		// The candidate's books now hold a report and not what should follow
		// from it, so it is given nothing further and the log fails (ADR 0027,
		// note of 2026-12-17).
		// A processing failure's mark in the candidate's group stops it too,
		// whatever error the handler returned: the mark says the run counted
		// the input and then failed (fail closed, AGENTS.md).
		if failed := new(event.ProcessingFailedError); errors.As(applyErr, &failed) || marksProcessingFailure(committed.Decisions) {
			if after := len(groups) - i - 1; after > 0 {
				run.Stopped = fmt.Sprintf("the candidate's engine failed processing input %q at record %d, so the %d input(s) after it were not compared", Mask(input.ID), g.start+1, after)
			} else {
				run.Stopped = fmt.Sprintf("the candidate's engine failed processing input %q at record %d, the log's last input", Mask(input.ID), g.start+1)
			}
			return run, nil
		}
	}
	return run, nil
}

// refusalEvidenced checks the evidence required for this input type
// (docs/manual/shadow-replay.md, "Reading the result"). A venue refusal needs
// one readable version 1 mark in the candidate's own group, read strictly
// (strictMarks). Version 2 means
// the engine counted the report and then failed, which blocks restart
// (ADR 0027, "Note (2026-12-17): a report counted before the engine failed is not a refusal").
func refusalEvidenced(committed journal.Committed, marks map[int]journal.Refusal, position int, reason string, recorded []journal.Entry) bool {
	if !event.RecordsRefusal(committed.Input.Type) {
		return sameRecordedRefusal(marks, position, reason, recorded)
	}
	entries := make([]journal.Entry, 1, 1+len(committed.Decisions))
	entries[0] = journal.Entry{Kind: journal.KindInput, Envelope: committed.Input}
	for _, decision := range committed.Decisions {
		entries = append(entries, journal.Entry{Kind: journal.KindDecision, Envelope: decision})
	}
	mark, ok := journal.Refusals(entries)[0]
	return ok && mark.Damaged == nil && strictMarks(entries)
}

// strictMarks reports whether every version 1 refusal mark among entries
// decodes strictly and states exactly the mark's own fields, each once.
// journal.Refusals already refuses a repeated field; this also refuses an
// unknown or missing one. Such a mark is ambiguous and never evidence
// (ADR 0015; fail closed, AGENTS.md).
func strictMarks(entries []journal.Entry) bool {
	for _, entry := range entries {
		e := entry.Envelope
		if entry.Kind != journal.KindDecision || e.Type != event.InputRefusedEventType || e.SchemaVersion != event.InputRefusedSchemaVersion {
			continue
		}
		var p event.InputRefusedPayload
		if event.DecodeStrict(e.Payload, &p) != nil || statesAKeyTwice(e.Payload) || !statesExactly(e.Payload, refusalMarkKeys) {
			return false
		}
	}
	return true
}

// refusalMarkKeys are the fields a version 1 refusal mark states, in their
// recorded case (event.InputRefusedPayload).
var refusalMarkKeys = []string{"input_id", "input_type", "reason"}

// statesExactly reports whether raw, a JSON object, states each of keys, in
// that exact case, and no other key. encoding/json matches keys
// case-insensitively, so INPUT_TYPE would otherwise read as input_type
// (ADR 0015, fail closed).
func statesExactly(raw []byte, keys []string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := fields[key]; !ok {
			return false
		}
	}
	return true
}

// marksProcessingFailure reports whether decisions hold a refusal mark at
// the processing-failure version, readable or not (ADR 0027, note of
// 2026-12-17).
func marksProcessingFailure(decisions []event.Envelope) bool {
	for _, d := range decisions {
		if d.Type == event.InputRefusedEventType && d.SchemaVersion == event.InputProcessingFailedVersion {
			return true
		}
	}
	return false
}

// statesAKeyTwice reports whether raw, a JSON object, states a top-level key
// twice, matched as encoding/json matches keys (case-insensitively), or
// cannot be scanned. DecodeStrict keeps the last copy of a duplicated key, so
// it does not refuse one itself.
func statesAKeyTwice(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return true
	}
	var seen []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return true
		}
		key, _ := token.(string)
		for _, earlier := range seen {
			if strings.EqualFold(earlier, key) {
				return true
			}
		}
		seen = append(seen, key)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return true
		}
	}
	return false
}

// sameRecordedRefusal reports whether production's log records the input at
// position as refused with reason, read as journal.Refusals reads a mark and
// then strictly (strictMarks) from recorded, that input's group. A mark it
// cannot read, or one with another reason, is not the same refusal (fail
// closed, AGENTS.md). A run records a refusal only for the input types
// event.RecordsRefusal names, and a session close is not one, so no close in
// a log written today is recorded as refused, and every close the candidate
// refuses fails its log (docs/manual/shadow-replay.md, "Reading the result").
func sameRecordedRefusal(marks map[int]journal.Refusal, position int, reason string, recorded []journal.Entry) bool {
	m, ok := marks[position]
	return ok && m.Damaged == nil && reason != "" && m.Reason == reason && strictMarks(recorded)
}

// groupsOf splits a log's committed entries into its groups.
func groupsOf(entries []journal.Entry) ([]group, error) {
	if len(entries) == 0 {
		return nil, errors.New("shadow: the durable log commits no record, so it holds no run to replay")
	}
	var groups []group
	for i, entry := range entries {
		switch {
		case entry.Kind == journal.KindInput:
			groups = append(groups, group{start: i, entries: []journal.Entry{entry}})
		case len(groups) == 0:
			return nil, fmt.Errorf("shadow: record %d of the durable log is a decision before any input", i+1)
		default:
			last := &groups[len(groups)-1]
			last.entries = append(last.entries, entry)
		}
	}
	return groups, nil
}

// IdentityDifference checks a candidate envelope's version against the
// strategy and rules from composition, ignoring only the build (ADR 0016).
func IdentityDifference(strategy, rules, version string) string {
	id, actualRules, _, err := event.DecomposeStrategyVersion(version)
	if err != nil {
		return fmt.Sprintf("expected %s/%s, cannot read the candidate's strategy version: %v", strategy, rules, err)
	}
	if id != strategy || actualRules != rules {
		return fmt.Sprintf("expected %s/%s, candidate emitted %s/%s", strategy, rules, id, actualRules)
	}
	return ""
}

// compareGroup names every difference between the decisions a log recorded
// for one input and the ones the candidate made for it.
func compareGroup(g group, candidate []event.Envelope, refusal, session, strategy, rules string) []Difference {
	input := g.entries[0].Envelope
	refused := ""
	if refusal != "" {
		refused = "; the candidate refused the input: " + refusal
	}
	at := func(kind string, record int, e event.Envelope, detail string) Difference {
		return Difference{Kind: kind, Session: session, Record: record, Input: input.ID, InputType: input.Type, Type: e.Type, ID: e.ID, Detail: detail}
	}
	var out []Difference
	checkIdentity := func(record int, got event.Envelope) {
		if detail := IdentityDifference(strategy, rules, got.StrategyVersion); detail != "" {
			out = append(out, at(KindIdentity, record, got, detail))
		}
	}
	used := make([]bool, len(candidate))
	var order []int
	for i, entry := range g.entries[1:] {
		want, record := entry.Envelope, g.start+i+2
		match := -1
		for j, got := range candidate {
			if !used[j] && got.ID == want.ID {
				match = j
				break
			}
		}
		if match < 0 {
			out = append(out, at(KindMissing, record, want, "the log records it and the candidate did not decide it"+refused))
			continue
		}
		used[match] = true
		order = append(order, match)
		got := candidate[match]
		checkIdentity(record, got)
		got.StrategyVersion, got.Sequence = want.StrategyVersion, want.Sequence
		if detail := FirstDifference(want, got); detail != "" {
			out = append(out, at(KindChanged, record, want, detail))
		}
	}
	last := g.start + len(g.entries)
	for j, got := range candidate {
		if !used[j] {
			checkIdentity(last, got)
			out = append(out, at(KindNew, last, got, fmt.Sprintf("the candidate decided it after record %d and the log does not record it%s", last, refused)))
		}
	}
	// Order is checked whatever else differs, so a declared change never
	// hides records the candidate made in another order.
	if !sort.IntsAreSorted(order) {
		out = append(out, at(KindReordered, g.start+2, g.entries[1].Envelope, "the candidate made the same records in another order"))
	}
	return out
}

// FirstDifference names the first field, in key order, at which got differs
// from want, as "path: recorded X, candidate Y", or "" when the two are the
// same envelope by canonical bytes (ADR 0016, the journal's definition).
func FirstDifference(want, got event.Envelope) string {
	if bytes.Equal(event.CanonicalEnvelopeBytes(want), event.CanonicalEnvelopeBytes(got)) {
		return ""
	}
	if d := firstDifference(decoded(want), decoded(got), ""); d != "" {
		return d
	}
	return "the canonical bytes differ"
}

// decoded is an envelope as generic JSON, numbers kept as written.
func decoded(e event.Envelope) any {
	raw, err := json.Marshal(e)
	if err != nil {
		// A payload that is not JSON: the envelope is compared by its
		// canonical bytes alone.
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var v any
	// raw is what json.Marshal has just written, so it decodes.
	_ = decoder.Decode(&v)
	return v
}

func firstDifference(want, got any, path string) string {
	join := func(key string) string {
		if path == "" {
			return key
		}
		return path + "." + key
	}
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			break
		}
		keys := make([]string, 0, len(w))
		for k := range w {
			keys = append(keys, k)
		}
		for k := range g {
			if _, seen := w[k]; !seen {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			wv, inWant := w[k]
			gv, inGot := g[k]
			switch {
			case !inWant:
				return join(k) + ": not recorded, candidate " + show(gv)
			case !inGot:
				return join(k) + ": recorded " + show(wv) + ", candidate has none"
			}
			if d := firstDifference(wv, gv, join(k)); d != "" {
				return d
			}
		}
		return ""
	case []any:
		g, ok := got.([]any)
		if !ok {
			break
		}
		for i := 0; i < len(w) && i < len(g); i++ {
			if d := firstDifference(w[i], g[i], fmt.Sprintf("%s[%d]", path, i)); d != "" {
				return d
			}
		}
		if len(w) != len(g) {
			return fmt.Sprintf("%s: recorded %d item(s), candidate %d", path, len(w), len(g))
		}
		return ""
	}
	// Leaves are compared as JSON before any masking, so two account IDs
	// that mask alike still differ; show renders them for display only.
	// Both were decoded from JSON, so both encode.
	wantRaw, _ := json.Marshal(want)
	gotRaw, _ := json.Marshal(got)
	if bytes.Equal(wantRaw, gotRaw) {
		return ""
	}
	if path == "" {
		path = "the record"
	}
	return path + ": recorded " + show(want) + ", candidate " + show(got)
}

// show masks the entire JSON value before cutting on a character boundary
// so a split account cannot show a false ending (docs/manual/shadow-replay.md,
// "What it never prints").
func show(v any) string {
	// v was decoded from JSON, so it encodes.
	raw, _ := json.Marshal(v)
	const most = 160
	s := MaskService(string(raw))
	if len(s) <= most {
		return s
	}
	cut := most
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// SessionOf is the New York date of an input's event time, the session a
// record it caused belongs to.
func SessionOf(at time.Time) string {
	return at.In(nysecalendar.NewYork).Format(time.DateOnly)
}
