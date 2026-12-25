package journal_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// recordedRun drives a fresh in-memory recorder over n inputs, each causing
// two decisions, and returns it with the header for what it recorded.
func recordedRun(t *testing.T, n int) (*journal.Recorder, journal.Header) {
	t.Helper()
	recorder := journal.NewRecorder(emittingHandler())
	driveRecorder(t, recorder, testInputs(n))
	header, err := recorder.Header(testConfigurationHash, testStrategyVersion)
	if err != nil {
		t.Fatalf("Header() error = %v", err)
	}
	return recorder, header
}

// TestWriteJournalWritesTheJournalWriteComposesFromEntries: a journal written
// from the recorder's own records is the same journal, byte for byte, as the
// one Write composes from a copy of them (ADR 0017's chain).
func TestWriteJournalWritesTheJournalWriteComposesFromEntries(t *testing.T) {
	t.Parallel()

	recorder, header := recordedRun(t, 5)
	var want bytes.Buffer
	if err := journal.Write(&want, header, recorder.Entries()); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	var got bytes.Buffer
	if err := recorder.WriteJournal(&got, header); err != nil {
		t.Fatalf("WriteJournal() error = %v", err)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("WriteJournal wrote\n%s\nwant what Write composes from Entries\n%s", got.Bytes(), want.Bytes())
	}
	if got, want := recorder.Len(), len(recorder.Entries()); got != want {
		t.Fatalf("Len() = %d, want %d, the records Entries returns", got, want)
	}
}

// TestWriteJournalRefusesWhatWriteRefuses: the header is checked against the
// records exactly as Write checks it, so a span stated wrongly is refused.
func TestWriteJournalRefusesWhatWriteRefuses(t *testing.T) {
	t.Parallel()

	recorder, header := recordedRun(t, 3)
	header.SpanEnd = header.SpanEnd.AddDate(0, 0, 1)
	if err := journal.Write(io.Discard, header, recorder.Entries()); err == nil {
		t.Fatal("Write accepted a header whose span the records do not cover")
	}
	if err := recorder.WriteJournal(io.Discard, header); err == nil {
		t.Fatal("WriteJournal accepted a header whose span the records do not cover")
	}
}
