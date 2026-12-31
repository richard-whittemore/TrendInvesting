package journalquery

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// isDurableLog reports whether data begins with a durable-log header, which
// names a log_version where a journal header names a journal_version.
func isDurableLog(data []byte) bool {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	return bytes.Contains(first, []byte(`"log_version"`))
}

// loadDurableLog reads the live engine's durable log (ADR 0027) with the
// journal package's own reader, journal.RecoverLog, which verifies the chain
// and every commit. Only committed groups are reported: a torn tail is the
// uncommitted end of a crashed run and holds no figure to trust. The result
// is the Journal the same entries would make, so every report treats the two
// forms alike. A log that is damaged (not merely torn) is refused whole.
func loadDurableLog(name string, data []byte) (Journal, error) {
	return loadDurableLogFrom(name, bytes.NewReader(data))
}

// loadDurableLogFrom is loadDurableLog reading the log from r as a stream:
// journal.RecoverLog holds one line at a time beyond the records it keeps,
// so the file is never held whole.
func loadDurableLogFrom(name string, r io.Reader) (Journal, error) {
	reader := &faultReader{r: r}
	recovery, err := journal.RecoverLog(reader)
	if err != nil {
		// A file that cannot be read is inaccessible evidence, not damaged
		// evidence: the refusal names the read fault, which holds no
		// recorded content (docs/manual/journal-query.md, "What can go wrong, and what the tool does").
		fault := reader.fault
		var readErr *journal.LogReadError
		if errors.As(err, &readErr) {
			fault = readErr
		}
		if fault != nil {
			return Journal{}, fmt.Errorf("%s: refused, the durable log cannot be read: %w", name, readCause(name, fault))
		}
		if refusal, ok := repeatedKeyRefusal(name, err); ok {
			return Journal{}, refusal
		}
		message := name + ": refused, the durable log does not verify"
		var damage *journal.LogDamageError
		if errors.As(err, &damage) {
			message += fmt.Sprintf(" at line %d", damage.Line)
		}
		return Journal{}, unverifiedError{withheldError{message, err}}
	}
	// A log's header states no span (ADR 0027), so Header stays zero.
	loaded := Journal{Name: name, LogHeader: recovery.Header, Recovery: &recovery}
	if len(recovery.Entries) > 0 {
		loaded.Records = make([]journal.Record, 0, len(recovery.Entries))
	}
	// A log's sequence is contiguous from 1 and RecoverLog has checked it.
	for i, entry := range recovery.Entries {
		loaded.Records = append(loaded.Records, journal.Record{Sequence: uint64(i + 1), Kind: entry.Kind, Envelope: entry.Envelope})
	}
	if loaded.needsLines() {
		// The header and each preceding group's commit occupy one line
		// apiece (ADR 0027). Only committed inputs start groups.
		line := 2
		loaded.markedLines = make([]int, len(loaded.Records))
		for i, r := range loaded.Records {
			if i > 0 && r.Kind == journal.KindInput {
				line++
			}
			loaded.markedLines[i] = line
			line++
		}
	}
	return loaded, nil
}

// faultReader passes reads through and keeps the first read error other
// than a bare io.EOF (an error wrapping io.EOF beside a fault is a fault), so
// a refusal can tell a failing file from a damaged log: an observed read
// fault is reported as a read fault, never as a log that does not verify
// (ADR 0027; docs/manual/journal-query.md, "What can go wrong, and what the
// tool does").
type faultReader struct {
	r     io.Reader
	fault error
	empty int
}

func (f *faultReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	// Match bufio's limit even when io.ReadAll reads past the header peek
	// (docs/manual/journal-query.md, "What can go wrong, and what the tool does").
	if n == 0 && err == nil {
		f.empty++
		if f.empty >= 100 {
			err = io.ErrNoProgress
		}
	} else {
		f.empty = 0
	}
	if err != nil && err != io.EOF && f.fault == nil {
		f.fault = err
	}
	return n, err
}
