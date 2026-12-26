package journal_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// shortDisk accepts every write but reports one byte fewer than it was
// given, with no error: io.Writer's contract makes that a failure.
type shortDisk struct{ disk }

func (d *shortDisk) Write(p []byte) (int, error) {
	n, err := d.disk.Write(p)
	return n - 1, err
}

func TestCreateLogReportsAFailureToWriteOrFlushTheHeader(t *testing.T) {
	t.Parallel()

	if _, err := journal.CreateLog(&disk{failWriteAt: 3}, testLogHeader()); !errors.Is(err, errWrite) {
		t.Fatalf("CreateLog() on a failing write = %v, want the write failure", err)
	}
	if _, err := journal.CreateLog(&disk{failSync: true}, testLogHeader()); !errors.Is(err, errSync) {
		t.Fatalf("CreateLog() on a failing flush = %v, want the flush failure", err)
	}
	header := testLogHeader()
	header.LogVersion = 2
	if _, err := journal.CreateLog(&disk{}, header); err == nil || !strings.Contains(err.Error(), "log version 2") {
		t.Fatalf("CreateLog() with another version = %v, want it named", err)
	}
}

func TestAShortWriteFailsTheLog(t *testing.T) {
	t.Parallel()

	if _, err := journal.CreateLog(&shortDisk{}, testLogHeader()); err == nil {
		t.Fatal("CreateLog() accepted a short write")
	}
}

func TestAppendReturnsTimestampEncodingErrorsWithoutWriting(t *testing.T) {
	t.Parallel()

	d := &disk{}
	log := createLog(t, d)
	before := d.written.Len()
	g := group(1, 2)
	g[1].Envelope.RecordedAt = time.Date(10000, 1, 2, 0, 0, 0, 0, time.UTC)
	err := log.Append(g)
	var marshalErr *json.MarshalerError
	if !errors.As(err, &marshalErr) {
		t.Fatalf("Append() error = %v, want the timestamp encoding error", err)
	}
	if d.written.Len() != before {
		t.Fatal("Append() wrote part of a group it could not encode")
	}
	appendGroups(t, log, group(1, 2))
}

func TestDurabilityErrorsSayWhatTheyMean(t *testing.T) {
	t.Parallel()

	failing := &disk{}
	recorder := durableRecorder(t, emittingHandler(), failing)
	failing.failSync = true
	_, err := recorder.Apply(context.Background(), testEnvelope(1))
	for _, want := range []string{"evt-1", "not durable", "none of its decisions is released", "accepts nothing further", errSync.Error()} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("durability error %q does not say %q", err, want)
		}
	}
	var failed *journal.LogFailedError
	if !errors.As(err, &failed) || !errors.Is(err, errSync) {
		t.Fatalf("durability error %v does not unwrap to the log's failure", err)
	}

	damage := (&journal.LogDamageError{Line: 4, Offset: 99, Reason: "why"}).Error()
	for _, want := range []string{"line 4", "byte 99", "why", "not the torn tail", "nothing is replayed from it", "a person must decide what it holds"} {
		if !strings.Contains(damage, want) {
			t.Fatalf("damage error %q does not say %q", damage, want)
		}
	}
	// Beside a final fragment past the line bound the committed records are
	// returned for refusal detection, so "recovered" would mis-state it
	// (ADR 0027, note of 2026-12-25, second).
	if strings.Contains(damage, "nothing is recovered") {
		t.Fatalf("damage error %q says nothing is recovered", damage)
	}
	divergence := (&journal.ResumeDivergenceError{Input: "evt-3", Reason: "why"}).Error()
	for _, want := range []string{"evt-3", "why", "cannot continue"} {
		if !strings.Contains(divergence, want) {
			t.Fatalf("divergence error %q does not say %q", divergence, want)
		}
	}
}

func TestRecoverLogReportsAReadFailure(t *testing.T) {
	t.Parallel()

	whole := logBytes(t, group(1, 2))
	header := bytes.SplitAfter(whole, []byte("\n"))[0]
	for name, reader := range map[string]*errReader{
		"header":  {},
		"records": {prefix: append([]byte(nil), header...)},
	} {
		_, err := journal.RecoverLog(reader)
		var fault *journal.LogReadError
		if !errors.As(err, &fault) || !errors.Is(err, errWrite) {
			t.Fatalf("%s: RecoverLog() error = %v, want the read failure", name, err)
		}
	}
}

// TestRecoverLogTakesOnlyABareEOFAsTheEnd: the io.Reader contract returns
// io.EOF itself at the end, so an error that wraps io.EOF beside a fault is a
// read fault, and recovery refuses it rather than reporting what it read
// (ADR 0027).
func TestRecoverLogTakesOnlyABareEOFAsTheEnd(t *testing.T) {
	t.Parallel()

	whole := logBytes(t, group(1, 2))
	// RecoverLogStart is asked for more groups than the log holds, so it
	// reads to the end.
	recoverers := map[string]func(io.Reader) (journal.Recovery, error){
		"RecoverLog":      journal.RecoverLog,
		"RecoverLogStart": func(r io.Reader) (journal.Recovery, error) { return journal.RecoverLogStart(r, 2) },
	}
	// A fault joined with bufio.ErrBufferFull, the sentinel a line longer
	// than the buffer is read past, is a fault too.
	joins := map[string]error{
		"with io.EOF":                         errors.Join(io.EOF, errWrite),
		"with io.EOF and bufio.ErrBufferFull": errors.Join(io.EOF, bufio.ErrBufferFull, errWrite),
	}
	for name, recoverer := range recoverers {
		if _, err := recoverer(bytes.NewReader(whole)); err != nil {
			t.Fatalf("%s refuses the whole log: %v", name, err)
		}
		for join, joined := range joins {
			got, err := recoverer(&joinedEOFReader{rest: append([]byte(nil), whole...), joined: joined})
			if !errors.Is(err, errWrite) {
				t.Fatalf("%s() of a fault joined %s: error = %v, want the read fault", name, join, err)
			}
			if got.Header != (journal.LogHeader{}) || len(got.Entries) != 0 {
				t.Fatalf("%s() of a fault joined %s refused with %+v, want an empty recovery", name, join, got)
			}
		}
	}
}

// TestRecoverLogRefusesAReadThatMakesNoProgress: reads that return neither
// bytes nor an error are a fault bufio reports as io.ErrNoProgress, never the
// end of the log, so recovery refuses it (ADR 0027).
func TestRecoverLogRefusesAReadThatMakesNoProgress(t *testing.T) {
	t.Parallel()

	whole := logBytes(t, group(1, 2))
	got, err := journal.RecoverLog(&stallingReader{rest: whole, empty: 100})
	var fault *journal.LogReadError
	if !errors.As(err, &fault) || !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("RecoverLog() error = %v, want io.ErrNoProgress", err)
	}
	if got.Header != (journal.LogHeader{}) || len(got.Entries) != 0 {
		t.Fatalf("RecoverLog() refused with %+v, want an empty recovery", got)
	}
}

// stallingReader reads rest, then returns (0, nil) empty times, then a bare
// io.EOF.
type stallingReader struct {
	rest  []byte
	empty int
}

func (r *stallingReader) Read(p []byte) (int, error) {
	if len(r.rest) > 0 {
		n := copy(p, r.rest)
		r.rest = r.rest[n:]
		return n, nil
	}
	if r.empty > 0 {
		r.empty--
		return 0, nil
	}
	return 0, io.EOF
}

// joinedEOFReader reads rest, then returns joined once, then a bare io.EOF.
type joinedEOFReader struct {
	rest   []byte
	joined error
	done   bool
}

func (r *joinedEOFReader) Read(p []byte) (int, error) {
	if len(r.rest) > 0 {
		n := copy(p, r.rest)
		r.rest = r.rest[n:]
		return n, nil
	}
	if !r.done {
		r.done = true
		return 0, r.joined
	}
	return 0, io.EOF
}

func TestRecoverLogRefusesMalformedLines(t *testing.T) {
	t.Parallel()

	whole := logBytes(t, group(1, 2))
	lines := bytes.SplitAfter(whole, []byte("\n"))
	header := lines[0]
	commit := lines[3]
	long := append(append([]byte(`{"record":"`), bytes.Repeat([]byte("x"), 9<<20)...), []byte("\"}\n")...)

	assertDamage(t, "neither a record nor a commit", append(append([]byte(nil), header...), []byte("{}\n")...))
	assertDamage(t, "both a record and a commit", append(append([]byte(nil), header...), []byte(`{"record":{},"commit":{}}`+"\n")...))
	assertDamage(t, "a commit closing no group", append(append([]byte(nil), header...), commit...))
	twoValues := bytes.Join(append(append([][]byte(nil), lines[:3]...), bytes.TrimSuffix(commit, []byte("\n")), []byte(" {}\n")), nil)
	assertDamage(t, "two values on one line", twoValues)
	assertDamage(t, "a line longer than a record may take", append(append([]byte(nil), header...), long...))
	assertDamage(t, "an unknown field", append(append([]byte(nil), header...), []byte(`{"record":{"sequence":1,"surprise":true}}`+"\n")...))
}

// A final fragment longer than any line the writer writes is damage, never
// a torn tail a resume goes on from (ADR 0027, note of 2026-12-25, second).
func TestRecoverLogRefusesAnOverlongFragment(t *testing.T) {
	t.Parallel()

	committed := logBytes(t, group(1, 2))
	assertDamage(t, "a 9 MiB final fragment", append(append([]byte(nil), committed...), bytes.Repeat([]byte("x"), 9<<20)...))
}

func TestRecoverLogRefusesAnOlderVersion(t *testing.T) {
	t.Parallel()

	whole := logBytes(t)
	_, err := journal.RecoverLog(bytes.NewReader(bytes.Replace(whole, []byte(`"log_version":1`), []byte(`"log_version":0`), 1)))
	if err == nil || !strings.Contains(err.Error(), "older") {
		t.Fatalf("RecoverLog() of an older version = %v, want it refused as older", err)
	}
}

func TestJournalHeaderRefusesARecoveryItCannotStateASpanFor(t *testing.T) {
	t.Parallel()

	if _, err := (journal.Recovery{Header: testLogHeader()}).JournalHeader(); err == nil {
		t.Fatal("JournalHeader() of a recovery with no input stated a span")
	}
	recovery := journal.Recovery{Header: journal.LogHeader{}, Entries: group(1)}
	if _, err := recovery.JournalHeader(); err == nil {
		t.Fatal("JournalHeader() of a recovery without its identity stated a header")
	}
}

func TestResumeRefusesRecoveredEntriesThatAreNotGroups(t *testing.T) {
	t.Parallel()

	resumed := durableRecorder(t, emittingHandler(), &disk{})
	recovery := journal.Recovery{Header: testLogHeader(), Entries: []journal.Entry{{Kind: journal.KindDecision, Envelope: testEnvelope(1)}}}
	if err := journal.Resume(context.Background(), resumed, resumed, recovery); err == nil {
		t.Fatal("Resume() accepted a decision before any input")
	}
}

// TestResumeNamesAGroupOfTheWrongLength: a resumed handler deciding fewer or
// more than the log records is a divergence, not a partial match.
func TestResumeNamesAGroupOfTheWrongLength(t *testing.T) {
	t.Parallel()

	recovery := recoverLog(t, func() []byte {
		d := &disk{}
		driveRecorder(t, durableRecorder(t, emittingHandler(), d), testInputs(1))
		return d.durable
	}())
	at := map[string]string{"fewer": "position 3", "more": "position 4"}
	for name, handler := range map[string]replay.Handler{
		"fewer": replay.HandlerFunc(func(_ context.Context, input event.Envelope) ([]event.Envelope, error) {
			return []event.Envelope{decisionFor(input.Sequence, 0)}, nil
		}),
		"more": replay.HandlerFunc(func(_ context.Context, input event.Envelope) ([]event.Envelope, error) {
			return []event.Envelope{decisionFor(input.Sequence, 0), decisionFor(input.Sequence, 1), decisionFor(input.Sequence, 2)}, nil
		}),
	} {
		resumed := durableRecorder(t, handler, &disk{})
		err := journal.Resume(context.Background(), resumed, resumed, recovery)
		var divergence *journal.ResumeDivergenceError
		if !errors.As(err, &divergence) || !strings.Contains(divergence.Reason, at[name]) {
			t.Fatalf("%s: Resume() error = %v, want a divergence at %s", name, err, at[name])
		}
	}
}
