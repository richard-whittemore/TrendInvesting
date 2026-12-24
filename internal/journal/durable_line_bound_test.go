package journal_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// maxLogLineBytes mirrors the bound RecoverLog reads a line under: a line's
// bytes, without its newline, may take at most this many.
const maxLogLineBytes = 8 << 20

// paddedInput is an input whose payload is a JSON string of n bytes, so a
// test can size a record line exactly.
func paddedInput(n int) journal.Entry {
	envelope := testEnvelope(1)
	envelope.Payload = json.RawMessage(`"` + strings.Repeat("a", n) + `"`)
	envelope.PayloadHash = event.HashPayload(envelope.Payload)
	return journal.Entry{Kind: journal.KindInput, Envelope: envelope}
}

// recordLineLength is how many bytes, without its newline, the first record
// line of a log holding only entry takes.
func recordLineLength(t *testing.T, entry journal.Entry) int {
	t.Helper()
	d := &disk{}
	log := createLog(t, d)
	appendGroups(t, log, []journal.Entry{entry})
	lines := bytes.SplitN(d.written.Bytes(), []byte{'\n'}, 3)
	return len(lines[1])
}

// inputWithRecordLine is an input whose record line takes exactly length
// bytes without its newline.
func inputWithRecordLine(t *testing.T, length int) journal.Entry {
	t.Helper()
	const probe = 16
	overhead := recordLineLength(t, paddedInput(probe)) - probe
	// The overhead does not depend on the payload's length, so the probe
	// sizes a line Append would refuse as exactly as one it takes.
	if longer := recordLineLength(t, paddedInput(2*probe)) - 2*probe; longer != overhead {
		t.Fatalf("record line overhead is %d bytes for one payload and %d for another", overhead, longer)
	}
	return paddedInput(length - overhead)
}

// TestALogLineAtTheReadBoundIsWrittenAndRecovered: whatever Append makes
// durable, RecoverLog must read back. A line exactly at the bound is both.
func TestALogLineAtTheReadBoundIsWrittenAndRecovered(t *testing.T) {
	t.Parallel()

	entry := inputWithRecordLine(t, maxLogLineBytes)
	if got := recordLineLength(t, entry); got != maxLogLineBytes {
		t.Fatalf("sized a record line at %d bytes, want %d", got, maxLogLineBytes)
	}
	d := &disk{}
	log := createLog(t, d)
	appendGroups(t, log, []journal.Entry{entry})

	recovery := recoverLog(t, d.durable)
	assertEntries(t, recovery.Entries, []journal.Entry{entry})
	if recovery.Torn != nil {
		t.Fatalf("Torn = %+v, want none", recovery.Torn)
	}

	// The journal composed from it at shutdown must verify too.
	header, err := recovery.JournalHeader()
	if err != nil {
		t.Fatalf("JournalHeader() error = %v", err)
	}
	var buf bytes.Buffer
	if err := journal.Write(&buf, header, recovery.Entries); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if _, err := journal.Verify(bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
}

// TestAppendRefusesALineRecoveryWouldReject: a group with a line one byte
// past the bound would be committed, its decisions released, and the log
// then refused as damaged on restart. Append refuses it before writing, and
// the refusal is the caller's, so the log stays usable.
func TestAppendRefusesALineRecoveryWouldReject(t *testing.T) {
	t.Parallel()

	oversized := inputWithRecordLine(t, maxLogLineBytes+1)
	d := &disk{}
	log := createLog(t, d)
	before := d.written.Len()

	err := log.Append([]journal.Entry{oversized})
	if err == nil {
		t.Fatal("Append() accepted a line RecoverLog would refuse")
	}
	var failed *journal.LogFailedError
	if errors.As(err, &failed) {
		t.Fatalf("Append() error = %v, want a refusal that leaves the log usable", err)
	}
	if d.written.Len() != before {
		t.Fatal("Append() wrote before refusing")
	}
	appendGroups(t, log, group(1, 2))
	assertEntries(t, recoverLog(t, d.durable).Entries, group(1, 2))
}

// TestRecoverLogRefusesAHeaderLineLongerThanTheReadBound: only the first
// maxLogLineBytes of a line are kept, so a header past the bound would be
// read from its start alone, whatever follows on the line. It is damage.
func TestRecoverLogRefusesAHeaderLineLongerThanTheReadBound(t *testing.T) {
	t.Parallel()

	header, groups, _ := bytes.Cut(logBytes(t, group(1, 2)), []byte{'\n'})
	data := append([]byte(nil), header...)
	data = append(data, strings.Repeat(" ", maxLogLineBytes)...)
	data = append(data, "not JSON\n"...)
	data = append(data, groups...)

	_, err := journal.RecoverLog(bytes.NewReader(data))
	var damage *journal.LogDamageError
	if !errors.As(err, &damage) {
		t.Fatalf("RecoverLog() error = %v, want *LogDamageError", err)
	}
	if damage.Line != 1 || damage.Offset != 0 {
		t.Fatalf("damage at line %d, byte %d, want line 1, byte 0", damage.Line, damage.Offset)
	}
}

// logHeaderWithLine is a durable log header whose line takes exactly length
// bytes without its newline, padded through its strategy version.
func logHeaderWithLine(t *testing.T, length int) journal.LogHeader {
	t.Helper()
	pad := func(n int) journal.LogHeader {
		return journal.NewLogHeader(testConfigurationHash, strings.Repeat("v", n))
	}
	return sized(t, length, pad, func(header journal.LogHeader) int {
		d := &disk{}
		if _, err := journal.CreateLog(d, header); err != nil {
			t.Fatalf("CreateLog() error = %v", err)
		}
		line, _, _ := bytes.Cut(d.written.Bytes(), []byte{'\n'})
		return len(line)
	})
}

// TestALogHeaderAtTheReadBoundIsWrittenAndRecovered: RecoverLog reads a
// header line under the bound it reads every line under, so a header line
// exactly at it is created and recovered.
func TestALogHeaderAtTheReadBoundIsWrittenAndRecovered(t *testing.T) {
	t.Parallel()

	header := logHeaderWithLine(t, maxLogLineBytes)
	d := &disk{}
	log, err := journal.CreateLog(d, header)
	if err != nil {
		t.Fatalf("CreateLog() error = %v", err)
	}
	if line, _, _ := bytes.Cut(d.durable, []byte{'\n'}); len(line) != maxLogLineBytes {
		t.Fatalf("sized a header line at %d bytes, want %d", len(line), maxLogLineBytes)
	}
	entries := []journal.Entry{{Kind: journal.KindInput, Envelope: testEnvelope(1)}}
	appendGroups(t, log, entries)
	recovery := recoverLog(t, d.durable)
	if recovery.Header != header {
		t.Fatal("recovered a different header from the one created")
	}
	assertEntries(t, recovery.Entries, entries)
}

// TestCreateLogRefusesAHeaderLineRecoveryWouldReject: a header line one byte
// past the bound would be flushed and the run's inputs recorded after it,
// then the whole log refused as damaged on restart. CreateLog refuses it
// before anything is written.
func TestCreateLogRefusesAHeaderLineRecoveryWouldReject(t *testing.T) {
	t.Parallel()

	header := logHeaderWithLine(t, maxLogLineBytes+1)
	d := &disk{}
	if _, err := journal.CreateLog(d, header); err == nil {
		_, recoverErr := journal.RecoverLog(bytes.NewReader(d.durable))
		t.Fatalf("CreateLog() accepted a header line RecoverLog refuses with %v", recoverErr)
	}
	if len(d.calls) != 0 {
		t.Fatalf("CreateLog() called %v before refusing", d.calls)
	}
}
