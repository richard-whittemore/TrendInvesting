package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// CheckAccountStateForTest checks a detached copy of the held records.
// An opted-in recorder cannot commit an unreadable first state through
// Apply, and Entries never aliases the original evidence (ADR 0030 §§1, 4).
func CheckAccountStateForTest(prior, group []Entry) error {
	r := Recorder{entries: prior, writesAccountState: true}
	return r.missingAccountState(group, nil, nil, nil, &errorWalk{})
}

// aliasEnvelope is a valid input at the given sequence whose payload carries
// the word "held", which the test below rewrites in place.
func aliasEnvelope(sequence uint64) event.Envelope {
	payload := json.RawMessage(fmt.Sprintf(`{"n":%d,"tag":"held"}`, sequence))
	when := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(sequence))
	return event.Envelope{
		ID:                fmt.Sprintf("alias-%d", sequence),
		Type:              "test.event",
		EnvelopeVersion:   event.CurrentEnvelopeVersion,
		SchemaVersion:     1,
		EventTime:         when,
		RecordedAt:        when,
		Sequence:          sequence,
		Source:            "fixture",
		StrategyVersion:   "alias-test/1.0.0",
		ConfigurationHash: "sha256:alias",
		PayloadHash:       event.HashPayload(payload),
		Payload:           payload,
	}
}

// rewritingWriter keeps every chunk written to it, and on the first one
// calls rewrite, before any later chunk arrives.
type rewritingWriter struct {
	chunks  [][]byte
	rewrite func()
}

func (w *rewritingWriter) Write(p []byte) (int, error) {
	if len(w.chunks) == 0 {
		w.rewrite()
	}
	w.chunks = append(w.chunks, bytes.Clone(p))
	return len(p), nil
}

// TestWriteJournalWritesFromTheHeldPayloads: WriteJournal encodes each record
// from the payload bytes the Recorder holds, read when that record is
// written, not from a copy taken before writing began, so a run at ADR
// 0017's record bound holds its payloads once while its journal is written.
//
// The writer rewrites one byte of the last held payload on the journal's
// first flush, which comes before the last record is encoded; the journal
// shows the rewritten byte only if it was read from the held payload. It
// checks the bytes themselves rather than counting allocations, so the race
// detector's pool drops cannot change its result.
func TestWriteJournalWritesFromTheHeldPayloads(t *testing.T) {
	t.Parallel()

	recorder := NewRecorder(replay.HandlerFunc(func(context.Context, event.Envelope) ([]event.Envelope, error) {
		return nil, nil
	}))
	const inputs = 64
	for i := uint64(1); i <= inputs; i++ {
		if _, err := recorder.Apply(context.Background(), aliasEnvelope(i)); err != nil {
			t.Fatalf("Apply(%d) error = %v", i, err)
		}
	}
	header, err := recorder.Header("sha256:alias", "alias-test/1.0.0")
	if err != nil {
		t.Fatalf("Header() error = %v", err)
	}

	last := recorder.entries[len(recorder.entries)-1].Envelope
	held, rewritten := []byte(`"tag":"held"`), []byte(`"tag":"Held"`)
	at := bytes.Index(last.Payload, held)
	if at < 0 {
		t.Fatalf("last payload %s does not carry %s", last.Payload, held)
	}
	w := &rewritingWriter{rewrite: func() {
		last.Payload[at+len(`"tag":"`)] = 'H'
	}}
	if err := recorder.WriteJournal(w, header); err != nil {
		t.Fatalf("WriteJournal() error = %v", err)
	}

	lastID := []byte(`"id":"` + last.ID + `"`)
	if len(w.chunks) < 2 || bytes.Contains(w.chunks[0], lastID) {
		t.Fatalf("the journal reached the writer in %d chunk(s), the first holding the last record; the rewrite must come before the last record is encoded", len(w.chunks))
	}
	written := bytes.Join(w.chunks, nil)
	lines := bytes.Split(bytes.TrimSuffix(written, []byte("\n")), []byte("\n"))
	lastLine := lines[len(lines)-1]
	if !bytes.Contains(lastLine, lastID) {
		t.Fatalf("the journal's last line is not the last record:\n%s", lastLine)
	}
	if !bytes.Contains(lastLine, rewritten) {
		t.Fatalf("the last record was written as\n%s\nwant it to carry %s, rewritten in the held payload after writing began; a journal written from a copy of the payloads holds them twice", lastLine, rewritten)
	}
}
