package journal_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// maxJournalLineBytes mirrors the bound Read scans a journal under: a line
// and the newline that ends it may take at most this many bytes together.
const maxJournalLineBytes = 8 << 20

// singleEntryHeader is the journal header for a run of one input at at(1).
func singleEntryHeader(strategyVersion string) journal.Header {
	return journal.NewHeader(testConfigurationHash, strategyVersion, at(1), at(1))
}

// journalLines writes a journal of header and entry and returns its lines,
// each without its newline; it fails the test if Write refuses.
func journalLines(t *testing.T, header journal.Header, entry journal.Entry) [][]byte {
	t.Helper()
	var buf bytes.Buffer
	if err := journal.Write(&buf, header, []journal.Entry{entry}); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	return bytes.Split(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), []byte{'\n'})
}

// sized returns pad(length - overhead), where overhead is what lineOf adds
// to a padding of n bytes, after checking that it does not depend on n.
func sized[T any](t *testing.T, length int, pad func(int) T, lineOf func(T) int) T {
	t.Helper()
	const probe = 16
	overhead := lineOf(pad(probe)) - probe
	if longer := lineOf(pad(2*probe)) - 2*probe; longer != overhead {
		t.Fatalf("line overhead is %d bytes for one padding and %d for another", overhead, longer)
	}
	return pad(length - overhead)
}

// journalInputWithRecordLine is an input whose journal record line takes
// exactly length bytes without its newline.
func journalInputWithRecordLine(t *testing.T, length int) journal.Entry {
	t.Helper()
	return sized(t, length, paddedInput, func(entry journal.Entry) int {
		return len(journalLines(t, singleEntryHeader(testStrategyVersion), entry)[1])
	})
}

// journalHeaderWithLine is a header for testEnvelope(1) alone whose line
// takes exactly length bytes without its newline.
func journalHeaderWithLine(t *testing.T, length int) journal.Header {
	t.Helper()
	pad := func(n int) journal.Header { return singleEntryHeader(strings.Repeat("v", n)) }
	return sized(t, length, pad, func(header journal.Header) int {
		return len(journalLines(t, header, journal.Entry{Kind: journal.KindInput, Envelope: testEnvelope(1)})[0])
	})
}

// TestAJournalLineAtTheReadBoundIsWrittenAndRead: whatever Write writes,
// Read must read back. A record line whose newline brings it exactly to the
// bound is both.
func TestAJournalLineAtTheReadBoundIsWrittenAndRead(t *testing.T) {
	t.Parallel()

	entry := journalInputWithRecordLine(t, maxJournalLineBytes-1)
	var buf bytes.Buffer
	if err := journal.Write(&buf, singleEntryHeader(testStrategyVersion), []journal.Entry{entry}); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if _, err := journal.Verify(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
}

// TestWriteRefusesARecordLineReadCannotRead: a record line one byte past
// the bound, counting its newline, would be written as evidence no reader
// accepts. Write refuses it.
func TestWriteRefusesARecordLineReadCannotRead(t *testing.T) {
	t.Parallel()

	entry := journalInputWithRecordLine(t, maxJournalLineBytes)
	var buf bytes.Buffer
	if err := journal.Write(&buf, singleEntryHeader(testStrategyVersion), []journal.Entry{entry}); err == nil {
		_, verifyErr := journal.Verify(bytes.NewReader(buf.Bytes()))
		t.Fatalf("Write() accepted a record line Verify refuses with %v", verifyErr)
	}
}

// TestAJournalHeaderAtTheReadBoundIsWrittenAndRead and
// TestWriteRefusesAHeaderLineReadCannotRead hold the header line to the
// same bound as a record line.
func TestAJournalHeaderAtTheReadBoundIsWrittenAndRead(t *testing.T) {
	t.Parallel()

	header := journalHeaderWithLine(t, maxJournalLineBytes-1)
	var buf bytes.Buffer
	if err := journal.Write(&buf, header, []journal.Entry{{Kind: journal.KindInput, Envelope: testEnvelope(1)}}); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	got, records, err := journal.Read(bytes.NewReader(buf.Bytes()))
	if err != nil || got != header || len(records) != 1 {
		t.Fatalf("Read() = %d records, err = %v; want the header and one record", len(records), err)
	}
}

func TestWriteRefusesAHeaderLineReadCannotRead(t *testing.T) {
	t.Parallel()

	header := journalHeaderWithLine(t, maxJournalLineBytes)
	var buf bytes.Buffer
	if err := journal.Write(&buf, header, []journal.Entry{{Kind: journal.KindInput, Envelope: testEnvelope(1)}}); err == nil {
		_, _, readErr := journal.Read(bytes.NewReader(buf.Bytes()))
		t.Fatalf("Write() accepted a header line Read refuses with %v", readErr)
	}
}
