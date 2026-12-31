// Package journalquery answers questions about what a run did, from the
// journals it left behind: the orders planned, released and refused, the
// fills with their quantities, prices and commissions, the positions those
// fills build, and the refusals and engine-state changes along the way.
//
// It is read-only by construction: every function takes bytes already read,
// or a reader it only reads (LoadFrom), and returns a table, so
// nothing here can write to a journal or reach an engine. A journal is
// trusted only after journal.VerifyRecords accepts it; a file whose hash chain does
// not verify is refused whole, naming the record where it breaks, and no
// figure from it is reported (ADR 0017). Any index a caller builds from
// these tables is a disposable copy, never a second source of truth.
package journalquery

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// Journal is one verified journal: its name (shown beside every row it
// contributes), its header, and its records in sequence order. A durable log
// (ADR 0027) has no journal header, so Header stays zero and LogHeader holds
// the run identity its header names; for an end-of-run journal LogHeader is
// zero. Use Load or LoadFrom and keep the verified records in order so
// their file positions remain valid (docs/manual/journal-query.md, "Refused reports").
type Journal struct {
	Name      string
	Header    journal.Header
	LogHeader journal.LogHeader
	Records   []journal.Record
	// markedLines holds physical line numbers for files with a refusal mark
	// or a misplaced fill. Load and LoadFrom set it before selecting or
	// validating report payloads (docs/manual/journal-query.md, "Refused reports").
	markedLines []int
	// Recovery is a durable log's recovery, nil for an end-of-run journal,
	// so a reader that needs the log's final record hash does not recover
	// the log a second time.
	Recovery *journal.Recovery
	// Verification is what journal.Verify reported about an end-of-run
	// journal (stop, completeness, final record hash); nil for a durable
	// log, whose Recovery holds the equivalent.
	Verification *journal.Verification
}

// needsLines identifies files requiring line-only diagnostics before any
// payload is interpreted (docs/manual/journal-query.md, "Refused reports").
func (j Journal) needsLines() bool {
	for i := range j.Records {
		r := &j.Records[i]
		if r.Envelope.Type == event.InputRefusedEventType || misplacedFill(r) {
			return true
		}
	}
	return false
}

// journalLines skips the header and the blank lines journal.Read ignores
// (ADR 0017). Sequence numbers alone cannot locate a record in the file.
func journalLines(data []byte) []int {
	var lines []int
	n := 0
	for line := range bytes.Lines(data) {
		n++
		if n > 1 && len(bytes.TrimSpace(line)) != 0 {
			lines = append(lines, n)
		}
	}
	return lines
}

// markAmbiguousLines sets each record's Envelope.Ambiguity, as the durable
// log's reader does, when its line or its envelope states a key twice in any
// case: journal.Read keeps the last copy, and the chain verifies the decoded
// values, so an earlier copy could say otherwise (ADR 0015, fail closed).
// records are data's lines after the header, blank lines skipped, as
// journal.Read reads them and journalLines counts them; when the two
// disagree no record can be matched to its line, so the file is refused.
func markAmbiguousLines(data []byte, records []journal.Record) error {
	var lines [][]byte
	n := 0
	for line := range bytes.Lines(data) {
		n++
		if n > 1 && len(bytes.TrimSpace(line)) != 0 {
			lines = append(lines, line)
		}
	}
	if len(lines) != len(records) {
		return fmt.Errorf("the journal's %d lines do not match its %d records", len(lines), len(records))
	}
	for i := range records {
		records[i].Envelope.Ambiguity = repeatedKey(lines[i])
	}
	return nil
}

// headerAmbiguity refuses a file whose first line, its header, states a key
// twice at any depth: the header names the rules the file is read under, and
// the decoder keeps the last copy (ADR 0015, fail closed). It quotes nothing
// recorded. A first line that is not JSON is left to the format's reader.
func headerAmbiguity(name string, data []byte) error {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	if !json.Valid(first) || refuseRepeatedKeys(first, "header") == nil {
		return nil
	}
	return fmt.Errorf("%s: refused, the header states a key twice", name)
}

// repeatedKey is why line, one decoded record, is ambiguous, or "": a key
// stated twice in the line or in its envelope.
func repeatedKey(line []byte) string {
	if err := refuseRepeatedTopLevelKeys(line, "journal line"); err != nil {
		return err.Error()
	}
	// journal.Read decoded line as a record, so it is a valid object.
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(line, &fields)
	for key, value := range fields {
		if strings.EqualFold(key, "envelope") {
			if err := refuseRepeatedTopLevelKeys(value, "envelope"); err != nil {
				return err.Error()
			}
		}
	}
	return ""
}

// refuseRepeatedTopLevelKeys refuses raw when it states a top-level key twice
// in any case, as encoding/json matches keys, with the durable log reader's
// refusal and wording (ADR 0015, fail closed). Keys are looked up by their
// folded spelling (foldKey), so the check is linear in the object's keys and
// one long line of an end-of-run journal cannot stall a view
// (docs/manual/journal-query.md, "Refused reports"). A durable log's record
// lines are checked by internal/journal instead, whose key comparison is
// quadratic but bounded there: strict decoding refuses an unknown field before
// it, and it stops at the first repeated key. raw is a record line or its
// envelope, which journal.Read has decoded, so it is valid JSON; anything but
// an object holds no keys.
func refuseRepeatedTopLevelKeys(raw []byte, what string) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	_, _ = decoder.Token()
	seen := map[string]string{}
	for decoder.More() {
		token, _ := decoder.Token()
		key, _ := token.(string)
		folded := foldKey(key)
		if earlier, ok := seen[folded]; ok {
			return fmt.Errorf("%s: key %q is stated more than once (first as %q); a duplicated key is ambiguous evidence", what, key, earlier)
		}
		seen[folded] = key
		var value json.RawMessage
		_ = decoder.Decode(&value)
	}
	return nil
}

// withheldError keeps the cause for errors.Is and errors.As without printing
// unverified file contents (docs/manual/journal-query.md, "Refused reports").
type withheldError struct {
	message string
	err     error
}

func (w withheldError) Error() string { return w.message }
func (w withheldError) Unwrap() error { return w.err }

// ErrDoesNotVerify is matched, by errors.Is, by every refusal of a file
// whose chain, commits or records do not verify (ADR 0017; ADR 0027), and by
// no other error, so a reader names a verification failure by its type and
// never by text a record could also hold (docs/manual/alerts-and-dashboard.md,
// "The history across restarts").
var ErrDoesNotVerify = errors.New("journalquery: the file does not verify")

// unverifiedError is a withheldError refusing a file that does not verify.
type unverifiedError struct{ withheldError }

// Is matches ErrDoesNotVerify; the cause is still reached by Unwrap.
func (unverifiedError) Is(target error) bool { return target == ErrDoesNotVerify }

// Load verifies data as a journal and returns it. The chain is checked before
// anything else is trusted, so a tampered or truncated-in-the-middle file is
// refused with the record at which it breaks.
func Load(name string, data []byte) (Journal, error) {
	if err := headerAmbiguity(name, data); err != nil {
		return Journal{}, err
	}
	if isDurableLog(data) {
		return loadDurableLog(name, data)
	}
	header, records, err := journal.Read(bytes.NewReader(data))
	if err == nil {
		var verification journal.Verification
		verification, err = journal.VerifyRecords(header, records)
		if err == nil {
			// A mismatch is refused below as a journal that does not verify.
			err = markAmbiguousLines(data, records)
		}
		if err == nil {
			j := Journal{Name: name, Header: header, Records: records, Verification: &verification}
			if j.needsLines() {
				j.markedLines = journalLines(data)
			}
			return j, nil
		}
	}
	if refusal, ok := repeatedKeyRefusal(name, err); ok {
		return Journal{}, refusal
	}
	var broken *journal.ChainBrokenError
	if errors.As(err, &broken) {
		location := chainBreakLocation(broken.Sequence, records, journalLines(data))
		return Journal{}, unverifiedError{withheldError{fmt.Sprintf("%s: refused, the hash chain does not verify: broken at %s", name, location), err}}
	}
	return Journal{}, unverifiedError{withheldError{name + ": refused, the journal does not verify", err}}
}

// repeatedKeyRefusal is the refusal of a file the shared reader refused for
// a repeated key or a key outside ASCII: its line and a fixed explanation
// of which, nothing it records
// (ADR 0027, "How it is read"; docs/manual/journal-query.md, "Refused
// reports").
func repeatedKeyRefusal(name string, err error) (error, bool) {
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) {
		return nil, false
	}
	what := "a key twice"
	if repeated.NonASCII {
		what = "a key outside ASCII"
	}
	return withheldError{fmt.Sprintf("%s: refused, line %d states %s (withheld)", name, repeated.Line, what), err}, true
}

// chainBreakLocation adds a physical line only when it can match the
// reported sequence to that record in the damaged journal (ADR 0017).
func chainBreakLocation(sequence uint64, records []journal.Record, lines []int) string {
	if sequence == 0 || sequence > uint64(len(lines)) || sequence > uint64(len(records)) || records[sequence-1].Sequence != sequence {
		return fmt.Sprintf("record %d", sequence)
	}
	return fmt.Sprintf("record %d (line %d)", sequence, lines[sequence-1])
}

// headerPeek is how much of a file LoadFrom looks at to tell a durable log
// from an end-of-run journal by its first line, as Load does.
const headerPeek = 64 << 10

// LoadFrom is Load reading the file from r. A durable log is recovered as it
// streams (ADR 0027), so a long run's log is never held whole beside its
// records: the reader's memory follows the records it keeps, not the file's
// size. An end-of-run journal, whose records are verified together
// (journal.VerifyRecords), and a file whose first line does not end within
// headerPeek bytes, are read whole and given to Load. Either way the result,
// and the refusal of a file that does not verify, is exactly Load's of the
// same bytes.
func LoadFrom(name string, r io.Reader) (Journal, error) {
	// Only a bare io.EOF is the end of the file, as the io.Reader contract
	// states: faultReader keeps any other read error, one that wraps io.EOF
	// beside a fault included, and the file is refused
	// (docs/manual/journal-query.md, "What can go wrong, and what the tool does").
	reader := &faultReader{r: r}
	br := bufio.NewReaderSize(reader, headerPeek)
	// A fault that fills the peek can be deferred by Peek. A fault that
	// wraps io.EOF passes the first check too. faultReader keeps both.
	head, err := br.Peek(headerPeek)
	if err != nil && !errors.Is(err, io.EOF) {
		return Journal{}, fmt.Errorf("%s: read: %w", name, readCause(name, err))
	}
	if reader.fault != nil {
		return Journal{}, fmt.Errorf("%s: read: %w", name, readCause(name, reader.fault))
	}
	if (bytes.IndexByte(head, '\n') >= 0 || len(head) < headerPeek) && isDurableLog(head) {
		if err := headerAmbiguity(name, head); err != nil {
			return Journal{}, err
		}
		loaded, err := loadDurableLogFrom(name, br)
		// bufio can deliver a complete invalid line before exposing the
		// read fault that came with it (io.Reader); the read fault is reported
		// (docs/manual/journal-query.md, "What can go wrong, and what the tool
		// does").
		if reader.fault != nil {
			fault := &journal.LogReadError{Err: reader.fault}
			return Journal{}, fmt.Errorf("%s: refused, the durable log cannot be read: %w", name, readCause(name, fault))
		}
		return loaded, err
	}
	data, err := io.ReadAll(br)
	if err != nil {
		return Journal{}, fmt.Errorf("%s: read: %w", name, readCause(name, err))
	}
	return Load(name, data)
}

// readCause shortens a read error whose whole message is a read path error
// naming the file being read, so the refusal names the path once; an error that
// adds context of its own (a wrapper with text, a join of several), states
// another operation or names another path is kept whole. The original error stays
// reachable through errors.Is and errors.As (docs/manual/journal-query.md,
// "What can go wrong, and what the tool does").
func readCause(name string, err error) error {
	var pathErr *fs.PathError
	// The messages match only when err adds no text of its own to the path
	// error, and the operation is the read the refusal already names, so
	// nothing but the repeated operation and path is dropped.
	if !errors.As(err, &pathErr) || pathErr.Op != "read" || pathErr.Path != name || pathErr.Err == nil || err.Error() != pathErr.Error() {
		return err
	}
	return withheldError{pathErr.Err.Error(), err}
}

// distinct refuses journals that hold one run's history twice, which a
// resumed run's log does (it begins with every committed record of the run it
// resumes) and so does a second copy of one journal. Counting both would
// report every fill twice, and the tool will not guess which copy to keep.
//
// The rule is about run history, not about records that merely look alike.
// Two journals are the same history when, over the sequence numbers both
// hold, every record is identical (same sequence, kind, envelope id, type,
// payload hash, event and recorded times, strategy version and configuration
// hash) and at least one such record is not a configuration record.
// Configuration records are left out of the test because independent runs of
// one configuration all begin with the same one, so sharing it says nothing
// about history. Requiring the whole overlap to match, not one record, keeps
// two independent runs apart when a record or two happens to coincide, and
// the times keep apart records that repeat an id and payload at another
// moment. Records one journal holds past the other's end are the new part of
// a resumed run and are not compared.
func distinct(journals []Journal) error {
	for i, a := range journals {
		for _, b := range journals[i+1:] {
			if sameHistory(a, b) {
				return fmt.Errorf("%s and %s overlap: over the sequences both hold they record the same history, as a resumed run's log and the run it resumed do, or two copies of one journal; name one file per run so no record is counted twice", a.Name, b.Name)
			}
		}
	}
	return nil
}

// identity is what must agree for two records to be the same record.
type identity struct {
	kind, id, typ, hash, strategy, configuration string
	eventTime, recordedAt                        int64
}

func identify(r journal.Record) identity {
	e := r.Envelope
	return identity{r.Kind, e.ID, e.Type, e.PayloadHash, e.StrategyVersion, e.ConfigurationHash, e.EventTime.UnixNano(), e.RecordedAt.UnixNano()}
}

func isConfiguration(r journal.Record) bool {
	return r.Envelope.Type == event.ConfigurationEventType || r.Envelope.Type == event.TargetWeightConfigurationEventType
}

// sameHistory reports whether a and b agree on every sequence both hold and
// share at least one record that is not configuration.
func sameHistory(a, b Journal) bool {
	held := map[uint64]journal.Record{}
	for _, r := range b.Records {
		held[r.Sequence] = r
	}
	shared := false
	for _, r := range a.Records {
		other, ok := held[r.Sequence]
		if !ok {
			continue
		}
		if isConfiguration(r) && isConfiguration(other) {
			continue
		}
		if identify(r) != identify(other) {
			return false
		}
		shared = true
	}
	return shared
}

// FinalRecordHash is the hash of an end-of-run journal's last record, or empty
// for a journal that holds no record and for a durable log. Only an end-of-run
// journal's final hash is what a run registry anchors (ADR 0017); a durable
// log's chain is its own (ADR 0027).
func (j Journal) FinalRecordHash() string {
	if j.Verification != nil {
		return j.Verification.FinalRecordHash
	}
	return ""
}

// CheckFinalHash compares an end-of-run journal's final record hash with the
// one a run registry recorded, and refuses a durable log, whose chain the
// registry never anchors (ADR 0017, ADR 0027). A journal that has lost records from its end still
// verifies by chain alone, so this comparison is what detects it (ADR 0017).
func (j Journal) CheckFinalHash(want string) error {
	if want == "" {
		return fmt.Errorf("%s: no anchor given: an absent registry entry is not agreement with a final record hash", j.Name)
	}
	if j.Verification == nil {
		return fmt.Errorf("%s: the registry anchors the end-of-run journal's final record hash; this file is a durable log", j.Name)
	}
	if got := j.FinalRecordHash(); got != want {
		if j.markedLines != nil {
			return fmt.Errorf("%s: final record hash mismatch at line %d, so this is not the registered run's complete end-of-run journal", j.Name, j.markedLines[len(j.markedLines)-1])
		}
		return fmt.Errorf("%s: the end-of-run journal's final record hash is %q but the registry recorded %q, so this is not the registered run's complete end-of-run journal", j.Name, got, want)
	}
	return nil
}

// Incomplete says in words why the journal cannot stand as the whole of a
// run, or returns "" when nothing shows it cut short: a journal or log that
// holds no committed record, a durable log whose uncommitted tail a crash
// or a read in mid-write left behind (ADR 0027), or input recorded after the
// adapter stopped the run (ADR 0012).
func (j Journal) Incomplete() string {
	if len(j.Records) == 0 {
		return fmt.Sprintf("%s holds no committed record", j.Name)
	}
	if j.Recovery != nil && j.Recovery.Torn != nil {
		return fmt.Sprintf("%s ends after record %d (byte %d), followed by %d bytes not committed (yet): if the engine is still writing, read it again once it has finished; otherwise the log was cut short", j.Name, len(j.Records), j.Recovery.Torn.Offset, j.Recovery.Torn.Length)
	}
	if after := j.inputAfterStop(); after != "" {
		return fmt.Sprintf("%s records input (%s) after the run was stopped, so it is not one run's complete history", j.Name, after)
	}
	return ""
}

// inputAfterStop names the first input recorded after the adapter stopped the
// run, other than the one run-completed record the reducer allows (ADR 0012),
// or returns "". For marked files locate the input by line instead of
// quoting the type (docs/manual/journal-query.md, "Refused reports").
func (j Journal) inputAfterStop() string {
	if j.Verification != nil && j.markedLines == nil {
		return j.Verification.InputAfterStop
	}
	stopped, completed := false, false
	for i, r := range j.Records {
		if r.Kind != journal.KindInput {
			continue
		}
		switch {
		case stopped && r.Envelope.Type == event.RunCompletedEventType && !completed:
			completed = true
		case stopped:
			if j.markedLines != nil {
				return fmt.Sprintf("line %d", j.markedLines[i])
			}
			return r.Envelope.Type
		case r.Envelope.Type == event.AdapterRunStoppedEventType:
			stopped = true
		}
	}
	return ""
}
