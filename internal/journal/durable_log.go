package journal

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// LogFormatVersion is the durable log format this build writes and can
// read. RecoverLog rejects any other value in both directions, for the same
// reason Read does (ADR 0015's rule, applied to the log format).
const LogFormatVersion uint32 = 1

// LogChainAlgorithm names how a durable log's record hashes are computed.
// The record formula is the journal's (ADR 0017); only the seed differs,
// because a log's header states no span (ADR 0027).
const LogChainAlgorithm = "seed=sha256(canonical_log_header_bytes); record=sha256(previous_record_hash||kind||canonical_envelope_bytes)"

// SyncWriter is what a durable log is written to: an io.Writer whose Sync
// returns only once everything written is on stable storage, as *os.File's
// does. Opening the file is the composition root's job; this package never
// opens a path.
type SyncWriter interface {
	io.Writer
	Sync() error
}

// LogHeader is a durable log's first line: which run it records. It states
// the run's identity and no span, which is what lets it be written before
// the first input arrives (ADR 0027).
type LogHeader struct {
	LogVersion        uint32 `json:"log_version"`
	ChainAlgorithm    string `json:"chain_algorithm"`
	ConfigurationHash string `json:"configuration_hash"`
	StrategyVersion   string `json:"strategy_version"`
}

// NewLogHeader returns the durable log header for a run, filling in the
// format version and chain algorithm this build writes.
func NewLogHeader(configurationHash, strategyVersion string) LogHeader {
	return LogHeader{
		LogVersion:        LogFormatVersion,
		ChainAlgorithm:    LogChainAlgorithm,
		ConfigurationHash: configurationHash,
		StrategyVersion:   strategyVersion,
	}
}

func (h LogHeader) validate() error {
	var errs []error
	if h.LogVersion != LogFormatVersion {
		errs = append(errs, fmt.Errorf("log version %d is not the version %d this build writes", h.LogVersion, LogFormatVersion))
	}
	if h.ChainAlgorithm != LogChainAlgorithm {
		errs = append(errs, fmt.Errorf("chain algorithm %q is not the algorithm %q this build computes", h.ChainAlgorithm, LogChainAlgorithm))
	}
	if h.ConfigurationHash == "" {
		errs = append(errs, errors.New("configuration hash is required"))
	}
	if h.StrategyVersion == "" {
		errs = append(errs, errors.New("strategy version is required"))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("journal: invalid durable log header: %w", err)
	}
	return nil
}

// newLogChain seeds a chain with the log header's own hash, so an edit to
// the run a log claims to record breaks record 1, exactly as ADR 0017's seed
// does for a journal.
func newLogChain(header LogHeader) *Chain {
	return &Chain{previous: sha256.Sum256(canonicalLogHeaderBytes(header))}
}

// canonicalLogHeaderBytes renders the log header through the project's one
// canonical encoder (event.CanonicalBytes; ADR 0016).
func canonicalLogHeaderBytes(header LogHeader) []byte {
	return event.CanonicalBytes(map[string]any{
		"log_version":        header.LogVersion,
		"chain_algorithm":    header.ChainAlgorithm,
		"configuration_hash": header.ConfigurationHash,
		"strategy_version":   header.StrategyVersion,
	})
}

// logLine is one line of a durable log after its header: exactly one of a
// record, chained as a journal record is, or the commit that closes the
// group of records one input caused (ADR 0027).
type logLine struct {
	Record *Record    `json:"record,omitempty"`
	Commit *logCommit `json:"commit,omitempty"`

	ambiguity string // why the line read back is ambiguous (UnmarshalJSON)
}

// logCommit closes a group by naming its last record and that record's
// hash. A group without one was never made durable as a whole, so none of
// its decisions was released.
type logCommit struct {
	Sequence   uint64 `json:"sequence"`
	RecordHash string `json:"record_hash"`
}

// stoppedMark is the mark a clean stop leaves after a log's last commit,
// naming that commit's sequence and hash, so it is fully determined by the
// log before it (ADR 0027, amended 2026-12-15, "The marker"). It has no
// newline: a reader that does not know it takes it for a torn tail, and a
// complete line holding it is damage.
func stoppedMark(sequence uint64, hash string) []byte {
	return fmt.Appendf(nil, `{"stopped":{"sequence":%d,"record_hash":%q}}`, sequence, hash)
}

// LogFailedError reports a durable log that a write or a flush failed on.
// The log refuses every later append: after a failed fsync the kernel may
// already have dropped the unflushed pages, so a retry that succeeds proves
// nothing about them (ADR 0027).
type LogFailedError struct {
	Err error
}

func (e *LogFailedError) Error() string {
	if e == nil {
		return "journal: nil log failure"
	}
	return fmt.Sprintf("journal: the durable log failed and accepts nothing further; restart from it to recover what it holds: %v", e.Err)
}

func (e *LogFailedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// LogWriter streams a run's records to stable storage as they are decided:
// a header, then for each input one group (the input, the decisions it
// caused, and a commit), flushed before Append returns (ADR 0027).
type LogWriter struct {
	w         SyncWriter
	header    LogHeader
	chain     *Chain
	sequence  uint64
	finalHash string
	failed    error
}

// CreateLog writes header to w and flushes it, so a log exists on disk
// before any input is recorded in it. w must be empty: a log is evidence,
// and is never appended to by a second process (ADR 0018). A header whose
// line is longer than RecoverLog reads is refused before anything is
// written.
func CreateLog(w SyncWriter, header LogHeader) (*LogWriter, error) {
	if err := header.validate(); err != nil {
		return nil, err
	}
	encoded, err := encodeLine(header)
	if err != nil {
		return nil, err
	}
	if err := checkLogLine(encoded, "the durable log header"); err != nil {
		return nil, err
	}
	if err := writeAll(w, encoded); err != nil {
		return nil, fmt.Errorf("journal: write the durable log header: %w", err)
	}
	if err := w.Sync(); err != nil {
		return nil, fmt.Errorf("journal: flush the durable log header: %w", err)
	}
	return &LogWriter{w: w, header: header, chain: newLogChain(header)}, nil
}

// Header returns the header this log was created under.
func (l *LogWriter) Header() LogHeader { return l.header }

// FinalRecordHash returns the hash of the last committed record, or "" for
// a log with none.
func (l *LogWriter) FinalRecordHash() string { return l.finalHash }

// Append writes one group — an input followed by the decisions it caused —
// and its commit in a single write, then flushes, and returns only once the
// group is durable. This is the fsync policy: one flush per input, after the
// whole group and before any of its decisions may be released (ADR 0027).
//
// A group that is not one valid input and its valid decisions, or that has
// a line longer than RecoverLog reads, is refused before anything is
// written, and the log stays usable. A write or flush
// that fails returns a *LogFailedError, and every later Append returns it
// again without touching w.
func (l *LogWriter) Append(group []Entry) error {
	if l.failed != nil {
		return l.failed
	}
	if err := validateGroup(group); err != nil {
		return err
	}
	chain := *l.chain
	sequence := l.sequence
	var lastHash string
	var buf bytes.Buffer
	for _, entry := range group {
		sequence++
		lastHash = chain.Next(entry.Kind, entry.Envelope)
		encoded, err := encodeLine(logLine{Record: &Record{Sequence: sequence, Kind: entry.Kind, Envelope: entry.Envelope, RecordHash: lastHash}})
		if err != nil {
			return err
		}
		// A line longer than RecoverLog reads (maxLineBytes before its
		// newline) would be committed and its decisions released, then the
		// log refused as damaged on restart.
		if err := checkLogLine(encoded, fmt.Sprintf("entry %d of a durable log group", sequence-l.sequence)); err != nil {
			return err
		}
		buf.Write(encoded)
	}
	encoded, err := encodeLine(logLine{Commit: &logCommit{Sequence: sequence, RecordHash: lastHash}})
	if err != nil {
		return err
	}
	buf.Write(encoded)

	if err := writeAll(l.w, buf.Bytes()); err != nil {
		l.failed = &LogFailedError{Err: fmt.Errorf("write: %w", err)}
		return l.failed
	}
	if err := l.w.Sync(); err != nil {
		l.failed = &LogFailedError{Err: fmt.Errorf("flush: %w", err)}
		return l.failed
	}
	l.chain = &chain
	l.sequence = sequence
	l.finalHash = lastHash
	return nil
}

// errLogStopped refuses anything after a clean stop's mark: bytes after it
// would read as damage (ADR 0027, amended 2026-12-15).
var errLogStopped = errors.New("journal: the durable log is marked as stopped cleanly, and nothing follows that mark")

// MarkStopped ends the log with the mark of a clean stop, in one write and
// one flush (ADR 0027, amended 2026-12-15). Call it last, once the run has
// ended with no error: no later group is accepted. A log that has failed, or
// that commits nothing, takes no mark, and a mark whose write or flush failed
// is never retried: the log then reads by what reached the disk.
func (l *LogWriter) MarkStopped() error {
	if l.failed != nil {
		return l.failed
	}
	if l.sequence == 0 {
		return errors.New("journal: the durable log commits nothing, so there is no commit for a clean stop's mark to name")
	}
	l.failed = errLogStopped
	if err := writeAll(l.w, stoppedMark(l.sequence, l.finalHash)); err != nil {
		return fmt.Errorf("journal: write the clean stop's mark: %w", err)
	}
	if err := l.w.Sync(); err != nil {
		return fmt.Errorf("journal: flush the clean stop's mark: %w", err)
	}
	return nil
}

// validateGroup applies the writer's validators to one group: exactly one
// input, first, then only decisions, every envelope valid (ADR 0017).
func validateGroup(group []Entry) error {
	if len(group) == 0 {
		return errors.New("journal: a durable log group records one input; this one is empty")
	}
	for i, entry := range group {
		want := KindDecision
		if i == 0 {
			want = KindInput
		}
		if entry.Kind != want {
			return fmt.Errorf("journal: entry %d of a durable log group is %q; a group is one input followed by its decisions", i+1, entry.Kind)
		}
		if err := entry.Envelope.Validate(); err != nil {
			return fmt.Errorf("journal: entry %d of a durable log group: %w", i+1, err)
		}
	}
	return nil
}

// checkLogLine refuses an encoded durable log line, newline included, that
// RecoverLog would read as damage: one whose bytes before the newline exceed
// maxLineBytes (readLogLine). The writer refuses at the reader's bound, never
// past it, so whatever is flushed is recoverable (ADR 0027, fail closed).
func checkLogLine(encoded []byte, what string) error {
	if length := len(encoded) - 1; length > maxLineBytes {
		return fmt.Errorf("journal: %s encodes to a %d-byte line; recovery reads at most %d bytes a line, so it is not written", what, length, maxLineBytes)
	}
	return nil
}

func encodeLine(v any) ([]byte, error) {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, fmt.Errorf("journal: encode line: %w", err)
	}
	return encoded.Bytes(), nil
}

func writeAll(w io.Writer, p []byte) error {
	n, err := w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	return err
}

// TornTail is the part of a durable log after its last commit that a crash
// part way through an Append left behind. It was never committed, so none
// of its decisions was released, and it is excluded from what a restart
// recovers. The file itself is never modified.
type TornTail struct {
	// Offset is where the tail begins: the byte after the last commit line.
	Offset int64
	// Length is how many bytes it holds, to the end of the file.
	Length int64
	// Records is how many complete, valid record lines of the uncommitted
	// group it holds before its final fragment, if any.
	Records int
}

// LogReadError reports a failed read during recovery, including a stalled
// read. The log may be intact (docs/runbooks/durable-log.md, "A log that
// cannot be read").
type LogReadError struct {
	Err error
}

func (e *LogReadError) Error() string {
	if e == nil {
		return "journal: nil log read error"
	}
	if e.Err == nil {
		return "journal: log read error with nil cause"
	}
	return e.Err.Error()
}

func (e *LogReadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// LogDamageError reports a durable log that is damaged in a way a crash
// during an Append cannot cause, or that is refused as damage to fail closed.
// Nothing is replayed from it: the bytes a repair would drop may hold a
// committed group whose orders were sent. Beside a final fragment past the
// line bound, the committed records read before it are still returned, only
// so a caller can stop on a committed refusal (ADR 0027, note of 2026-12-25,
// second).
type LogDamageError struct {
	Line   int
	Offset int64
	Reason string
}

func (e *LogDamageError) Error() string {
	return fmt.Sprintf("journal: the durable log is damaged at line %d (byte %d): %s; that is not the torn tail a crash leaves, so nothing is replayed from it and a person must decide what it holds", e.Line, e.Offset, e.Reason)
}

// Recovery is what a durable log holds: every committed group, in order,
// and the torn tail after them if a crash left one.
type Recovery struct {
	Header          LogHeader
	Entries         []Entry
	FinalRecordHash string
	Torn            *TornTail
	// Stopped reports that the log ends in the mark a clean stop leaves
	// (LogWriter.MarkStopped), and so has no torn tail. It is false for a
	// log read only in part (RecoverLogStart).
	Stopped bool
}

// JournalHeader returns the ADR 0017 journal header for the recovered
// entries, with the span derived from their inputs exactly as Recorder
// derives it, so the entries can be written as a journal that verifies.
func (r Recovery) JournalHeader() (Header, error) {
	start, end, ok := inputSpan(r.Entries, entrySpanOf)
	if !ok {
		return Header{}, errors.New("journal: the durable log commits no input, so there is no span to state")
	}
	header := NewHeader(r.Header.ConfigurationHash, r.Header.StrategyVersion, start, end)
	if err := header.validate(); err != nil {
		return Header{}, err
	}
	return header, nil
}

// RecoverLog reads a durable log and returns every committed group in it.
//
// The truncated-tail rule (ADR 0027): a log is recoverable when it is a
// complete valid header, then committed groups whose every line is complete
// and valid and whose chain is intact, then optionally a torn tail of
// complete valid record lines of one uncommitted group followed by at most
// one final fragment with no newline. The torn tail is reported, not
// recovered. A failed read returns a *LogReadError. A complete header line
// longer than maxLineBytes, and damage after a valid header, return a
// *LogDamageError.
//
// One final fragment is no torn tail: exactly the mark of a clean stop for
// the last commit, with no record after that commit, is reported as Stopped,
// and bytes after that mark are damage (ADR 0027, amended 2026-12-15). A
// final fragment longer than maxLineBytes is damage too, returned beside the
// recovery read before it (finalFragment).
//
// Every line is checked for a repeated key before anything else is decided
// about it: a complete line in full, and the bytes kept of an incomplete or
// oversized header or line, or of a final fragment, up to the walk's first
// failure. A repeat returns a *RepeatedKeyError ahead of a torn tail, a clean
// stop and damage (ADR 0027, "How it is read", note of 2026-12-25, second).
func RecoverLog(r io.Reader) (Recovery, error) {
	return recoverLog(r, -1)
}

// RecoverLogStart is RecoverLog of a log's first groups committed groups
// alone, checked as RecoverLog checks them: it stops reading at the commit
// that closes the last of them, so a reader that needs only a run's first
// records (its configuration and approval, ADR 0027) never reads the rest of
// a long log. FinalRecordHash is then the hash of the last group read, not
// the log's, and a damaged or torn part, or a clean stop's mark, past those
// groups is not seen. A log holding fewer groups is recovered whole. No
// groups recovers the validated header alone.
func RecoverLogStart(r io.Reader, groups int) (Recovery, error) {
	return recoverLog(r, groups)
}

// decodeLogHeader decodes line, the durable log's header line, given its
// repeated-key walk: a repeat is refused whole; a line the walk cannot read
// is refused as an undecodable header when the strict decoder refuses it
// too, so a caller tells a bad header from line damage as before, and as
// line 1 damage when the decoder would accept it, so a line the walk
// refused is never read (ADR 0027, "How it is read", fail closed).
func decodeLogHeader(line []byte, repeated *RepeatedKeyError, walkErr error) (LogHeader, error) {
	if repeated != nil {
		repeated.Line, repeated.Offset = 1, 0
		return LogHeader{}, repeated
	}
	var header LogHeader
	if err := event.DecodeStrict(line, &header); err != nil {
		return LogHeader{}, fmt.Errorf("journal: decode the durable log header: %w", err)
	}
	if walkErr != nil {
		return LogHeader{}, &LogDamageError{Line: 1, Offset: 0, Reason: fmt.Sprintf("the line is not a durable log line: %v", walkErr)}
	}
	return header, nil
}

// recoverLog is RecoverLog stopping after groups committed groups, or at the
// end of the log when groups is negative.
func recoverLog(r io.Reader, groups int) (Recovery, error) {
	guard := &readFaultGuard{r: r}
	reader := bufio.NewReader(guard)
	headerLine, err := readLogLine(reader, guard)
	if err != nil {
		return Recovery{}, fmt.Errorf("journal: read the durable log header: %w", err)
	}
	if headerLine.n == 0 {
		return Recovery{}, errors.New("journal: the durable log is empty; it begins with a header line, so nothing was ever recorded in it")
	}
	// A repeat in a header that is incomplete or too long refuses the log
	// ahead of either (ADR 0027, note of 2026-12-25, second).
	if !headerLine.complete || headerLine.tooLong {
		if err := refuseRepeatInPart(headerLine.bytes, 1, 0); err != nil {
			return Recovery{}, err
		}
	}
	if !headerLine.complete {
		return Recovery{}, errors.New("journal: the durable log's header line is incomplete; a log is created with its header flushed before any input, so nothing was ever recorded in it")
	}
	if headerLine.tooLong {
		// Only the line's start was kept, so decoding it would pass over
		// whatever follows (ADR 0027, fail closed).
		return Recovery{}, &LogDamageError{Line: 1, Offset: 0, Reason: fmt.Sprintf("the header line is longer than the %d bytes a line may take", maxLineBytes)}
	}
	repeated, walkErr := scanRepeatedKeys(headerLine.bytes)
	header, err := decodeLogHeader(headerLine.bytes, repeated, walkErr)
	if err != nil {
		return Recovery{}, err
	}
	if err := checkLogVersion(header.LogVersion); err != nil {
		return Recovery{}, err
	}
	if err := header.validate(); err != nil {
		return Recovery{}, err
	}

	if groups == 0 {
		// The count is compared only after a line is taken, so no groups
		// asked for would otherwise read the whole log.
		return Recovery{Header: header}, nil
	}

	scan := logScan{chain: newLogChain(header), offset: headerLine.n, committedOffset: headerLine.n}
	for line := 2; ; line++ {
		next, err := readLogLine(reader, guard)
		if err != nil {
			return Recovery{}, fmt.Errorf("journal: read the durable log at line %d: %w", line, err)
		}
		if next.n == 0 {
			break
		}
		if !next.complete {
			return scan.finalFragment(header, next, line)
		}
		// A complete line within the bound is checked for a repeated key
		// before it is decoded; an oversized one is checked in the part
		// kept of it, then refused by accept (ADR 0027, "How it is read").
		check := refuseRepeatedKeys
		if next.tooLong {
			check = refuseRepeatInPart
		}
		if err := check(next.bytes, line, scan.offset); err != nil {
			return Recovery{}, err
		}
		if reason := scan.accept(next, scan.offset+next.n); reason != "" {
			return Recovery{}, &LogDamageError{Line: line, Offset: scan.offset, Reason: reason}
		}
		scan.offset += next.n
		if groups >= 0 && scan.groups == groups && len(scan.pending) == 0 {
			break
		}
	}

	return scan.recovery(header, false), nil
}

// logScan is RecoverLog's position in a log: what is committed, and the
// group being read since the last commit.
type logScan struct {
	chain           *Chain
	sequence        uint64
	offset          int64
	committed       []Entry
	committedOffset int64
	committedHash   string
	groups          int
	pending         []Entry
	pendingHash     string
}

// recovery is what scan has read of a log with header, stopped cleanly or
// not: its committed groups, and a torn tail of anything read after them.
func (s *logScan) recovery(header LogHeader, stopped bool) Recovery {
	recovery := Recovery{Header: header, Entries: s.committed, FinalRecordHash: s.committedHash, Stopped: stopped}
	if !stopped && s.offset > s.committedOffset {
		recovery.Torn = &TornTail{Offset: s.committedOffset, Length: s.offset - s.committedOffset, Records: len(s.pending)}
	}
	return recovery
}

// finalFragment ends the read at fragment, the log's final bytes with no
// newline, at line. The exact mark of a clean stop is Stopped. Otherwise a
// repeat the walk reaches in it refuses the log first; then bytes after the
// mark, and a fragment longer than any line the writer writes, are damage;
// anything else is a torn tail (ADR 0027, amended 2026-12-15, note of
// 2026-12-25, second). The writer refuses any line past maxLineBytes
// (checkLogLine), so such a fragment cannot be part of a line it wrote and
// is refused rather than read as a crash. A power loss can still leave one,
// as a zero-filled region of a group's single write with no newline (ADR
// 0027 §5); it is refused as damage too, failing closed. That damage is returned beside the
// recovery read before the fragment, its torn tail included, so a caller
// that stops for a person on a committed refusal still sees it, and the
// fragment never turns that stop into advice to set the log aside
// (docs/manual/restart.md).
func (s *logScan) finalFragment(header LogHeader, fragment logLineRead, line int) (Recovery, error) {
	stopped, reason := s.stoppedBy(fragment)
	if stopped {
		return s.recovery(header, true), nil
	}
	if err := refuseRepeatInPart(fragment.bytes, line, s.offset); err != nil {
		return Recovery{}, err
	}
	offset := s.offset
	if fragment.n > maxLineBytes {
		// Checked before bytes after the mark, so a fragment that begins
		// with the mark keeps the committed recovery beside its damage too.
		s.offset += fragment.n
		return s.recovery(header, false), &LogDamageError{Line: line, Offset: offset, Reason: fmt.Sprintf("a final fragment of %d bytes is longer than the %d bytes the writer writes on a line", fragment.n, maxLineBytes)}
	}
	if reason != "" {
		return Recovery{}, &LogDamageError{Line: line, Offset: offset, Reason: reason}
	}
	s.offset += fragment.n
	return s.recovery(header, false), nil
}

// stoppedBy reports whether fragment, the log's final bytes with no newline,
// is exactly the mark of a clean stop for the last commit, with no record
// after that commit. Bytes after the whole mark are damage, and it returns
// why: the engine writes none, and the run did not crash, so its log must
// not read as a torn one (ADR 0027, amended 2026-12-15, "How it is read").
func (s *logScan) stoppedBy(fragment logLineRead) (stopped bool, damage string) {
	if len(s.committed) == 0 || len(s.pending) != 0 {
		return false, ""
	}
	after, marked := bytes.CutPrefix(fragment.bytes, stoppedMark(s.sequence, s.committedHash))
	switch {
	case !marked:
		return false, ""
	case len(after) != 0 || fragment.tooLong:
		return false, "bytes follow the mark of a clean stop, which is the last thing the engine writes"
	}
	return true, ""
}

// accept checks one complete line, ending at byte end, against everything
// before it and takes it, or returns why the log is damaged.
func (s *logScan) accept(line logLineRead, end int64) string {
	if line.tooLong {
		return fmt.Sprintf("a line is longer than the %d bytes a record may take", maxLineBytes)
	}
	// A durable log is read back only by the build family that wrote it, so a
	// field or value the line should not hold is damage.
	var parsed logLine
	if err := event.DecodeStrict(line.bytes, &parsed); err != nil {
		return fmt.Sprintf("the line is not a durable log line: %v", err)
	}
	switch {
	case parsed.Record != nil && parsed.Commit == nil:
		parsed.Record.Envelope.Ambiguity = parsed.ambiguity
		return s.acceptRecord(*parsed.Record)
	case parsed.Commit != nil && parsed.Record == nil:
		// An ambiguous commit marks the group's last record, so the
		// starts stop on it once it commits (docs/manual/restart.md).
		if last := len(s.pending) - 1; last >= 0 && s.pending[last].Envelope.Ambiguity == "" {
			s.pending[last].Envelope.Ambiguity = parsed.ambiguity
		}
		return s.acceptCommit(*parsed.Commit, end)
	default:
		return "a durable log line is exactly one of a record and a commit"
	}
}

func (s *logScan) acceptRecord(record Record) string {
	if record.Sequence != s.sequence+1 {
		return fmt.Sprintf("the record states sequence %d after %d; a log's sequence is contiguous from 1", record.Sequence, s.sequence)
	}
	want := KindDecision
	if len(s.pending) == 0 {
		want = KindInput
	}
	if record.Kind != want {
		return fmt.Sprintf("record %d is %q where the group needs %q: a group is one input followed by its decisions, closed by a commit", record.Sequence, record.Kind, want)
	}
	if err := record.Envelope.Validate(); err != nil {
		return fmt.Sprintf("record %d: %v", record.Sequence, err)
	}
	computed := s.chain.Next(record.Kind, record.Envelope)
	if computed != record.RecordHash {
		return fmt.Sprintf("the chain is broken at record %d: the record states %s, but its envelope following the previous record hashes to %s", record.Sequence, record.RecordHash, computed)
	}
	s.sequence = record.Sequence
	s.pending = append(s.pending, Entry{Kind: record.Kind, Envelope: record.Envelope})
	s.pendingHash = computed
	return ""
}

func (s *logScan) acceptCommit(commit logCommit, end int64) string {
	if len(s.pending) == 0 {
		return "a commit closes no group"
	}
	if commit.Sequence != s.sequence || commit.RecordHash != s.pendingHash {
		return fmt.Sprintf("the commit names record %d (%s), but the group ends at record %d (%s)", commit.Sequence, commit.RecordHash, s.sequence, s.pendingHash)
	}
	s.committed = append(s.committed, s.pending...)
	s.groups++
	s.pending = nil
	s.committedHash = s.pendingHash
	s.committedOffset = end
	return ""
}

// logLineRead is one line read from a durable log: its bytes without the
// newline, whether a newline ended it, whether it ran past maxLineBytes
// (its bytes are then cut to maxLineBytes+1), and how many bytes it took in
// the file.
type logLineRead struct {
	bytes    []byte
	complete bool
	tooLong  bool
	n        int64
}

// readLogLine reads up to and including the next newline, holding at most
// maxLineBytes+1 bytes of it, the bound and one byte more, so a damaged file
// cannot make recovery allocate without limit. That kept prefix is the same
// for a complete line and a final fragment, and it is what the repeated-key
// walk reads of an oversized line (docs/runbooks/durable-log.md, "A log that
// repeats a key"). A line not ended by a newline is the end of the file. Only a
// bare io.EOF is the end, as the io.Reader contract states: any other error
// guard has seen, one that wraps io.EOF or bufio.ErrBufferFull beside a fault
// included, is returned as a read fault, so no branch takes a fault for the
// end of the file or for a line longer than the buffer (ADR 0027).
func readLogLine(r *bufio.Reader, guard *readFaultGuard) (logLineRead, error) {
	var line logLineRead
	for {
		chunk, err := r.ReadSlice('\n')
		if guard.fault != nil {
			return logLineRead{}, &LogReadError{Err: guard.fault}
		}
		line.n += int64(len(chunk))
		if !line.tooLong {
			if room := maxLineBytes + 1 - len(line.bytes); len(chunk) > room {
				// The part of the chunk within the bound is kept, so a
				// fragment's walk sees every byte up to it (finalFragment).
				line.bytes = append(line.bytes, chunk[:room]...)
				line.tooLong = true
			} else {
				line.bytes = append(line.bytes, chunk...)
			}
		}
		switch {
		case err == nil:
			line.complete = true
			line.bytes = bytes.TrimSuffix(line.bytes, []byte("\n"))
			return line, nil
		case errors.Is(err, bufio.ErrBufferFull):
			// guard has refused any fault, so this is bufio's own sentinel
			// for a line longer than the buffer.
			continue
		case err == io.EOF:
			return line, nil
		default:
			return logLineRead{}, &LogReadError{Err: err}
		}
	}
}

// readFaultGuard passes reads through and keeps the first read error other
// than a bare io.EOF, so recovery refuses a fault whatever sentinel it wraps,
// bufio's own included, which bufio would pass on as its own (readLogLine).
type readFaultGuard struct {
	r     io.Reader
	fault error
}

func (g *readFaultGuard) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	if err != nil && err != io.EOF && g.fault == nil {
		g.fault = err
	}
	return n, err
}

// checkLogVersion fails closed in both directions, as checkFormatVersion
// does for a journal.
func checkLogVersion(version uint32) error {
	switch {
	case version > LogFormatVersion:
		return fmt.Errorf("journal: durable log version %d is newer than the version %d this build reads", version, LogFormatVersion)
	case version < LogFormatVersion:
		return fmt.Errorf("journal: durable log version %d is older than the version %d this build reads, and no upcaster is registered", version, LogFormatVersion)
	}
	return nil
}
