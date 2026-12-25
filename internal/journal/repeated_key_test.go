package journal_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// withPayload is testEnvelope(sequence) holding payload, its hash correct,
// so the writer, which is unchanged, records it as given.
func withPayload(sequence uint64, payload string) event.Envelope {
	e := testEnvelope(sequence)
	e.Payload = json.RawMessage(payload)
	e.PayloadHash = event.HashPayload(e.Payload)
	return e
}

// logHolding is a durable log of group 1, plain, then group 2, whose input
// holds payload.
func logHolding(t *testing.T, payload string) []byte {
	t.Helper()
	d := &disk{}
	appendGroups(t, createLog(t, d), group(1, 2), []journal.Entry{
		{Kind: journal.KindInput, Envelope: withPayload(3, payload)},
		{Kind: journal.KindDecision, Envelope: testEnvelope(4)},
	})
	return d.durable
}

func wantRepeated(t *testing.T, err error) *journal.RepeatedKeyError {
	t.Helper()
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) {
		t.Fatalf("error = %v, want a *journal.RepeatedKeyError", err)
	}
	return repeated
}

// replaceLine is data with old replaced by new once in its 1-based line.
func replaceLine(t *testing.T, data []byte, line int, old, replacement string) []byte {
	t.Helper()
	lines := bytes.SplitAfter(data, []byte("\n"))
	changed := bytes.Replace(lines[line-1], []byte(old), []byte(replacement), 1)
	if bytes.Equal(changed, lines[line-1]) {
		t.Fatalf("line %d holds no %s", line, old)
	}
	lines[line-1] = changed
	return bytes.Join(lines, nil)
}

// A complete line stating a key twice in one object, at any depth and in
// any spelling encoding/json would match, refuses the whole log, with no
// entries returned (ADR 0027, "How it is read"; docs/runbooks/durable-log.md,
// "A log that repeats a key").
func TestRecoverLogRefusesARepeatedKeyAtAnyDepth(t *testing.T) {
	raw, err := os.ReadFile("testdata/repeated-keys.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Name, Payload, Key, Path string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			recovery, err := journal.RecoverLog(bytes.NewReader(logHolding(t, c.Payload)))
			repeated := wantRepeated(t, err)
			if len(recovery.Entries) != 0 {
				t.Errorf("returned %d entries beside the refusal", len(recovery.Entries))
			}
			if repeated.Line != 5 || repeated.Key != c.Key || repeated.Path != c.Path {
				t.Errorf("refusal = line %d, key %q, path %q; want line 5, %q, %q", repeated.Line, repeated.Key, repeated.Path, c.Key, c.Path)
			}
		})
	}
	plain := logHolding(t, `{"n":3}`)
	for _, test := range []struct {
		name      string
		line      int
		old, new  string
		key, path string
	}{
		{"id twice in an envelope", 2, `"envelope":{"id":"evt-1"`, `"envelope":{"id":"x","id":"evt-1"`, "id", "record.envelope.id"},
		{"record_hash twice in a commit", 4, `{"commit":{`, `{"commit":{"record_hash":"x",`, "record_hash", "commit.record_hash"},
		{"log_version twice in the header", 1, `"log_version":1`, `"log_version":1,"log_version":1`, "log_version", "log_version"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := journal.RecoverLog(bytes.NewReader(replaceLine(t, plain, test.line, test.old, test.new)))
			repeated := wantRepeated(t, err)
			if repeated.Line != test.line || repeated.Key != test.key || repeated.Path != test.path {
				t.Errorf("refusal = line %d, key %q, path %q; want %d, %q, %q", repeated.Line, repeated.Key, repeated.Path, test.line, test.key, test.path)
			}
		})
	}
}

// UseNumber keeps the walk going past a number no float64 holds, so a
// repeat after it is still found by both readers.
func TestTheWalkKeepsGoingPastAnOverflowingNumber(t *testing.T) {
	payload := `{"n":1e999,"quantity":1,"quantity":2}`
	_, err := journal.RecoverLog(bytes.NewReader(logHolding(t, payload)))
	_ = wantRepeated(t, err)
	var buf bytes.Buffer
	if err := journal.Write(&buf, testHeader(), []journal.Entry{{Kind: journal.KindInput, Envelope: testEnvelope(1)}, {Kind: journal.KindInput, Envelope: withPayload(3, payload)}}); err != nil {
		t.Fatal(err)
	}
	_, _, err = journal.Read(bytes.NewReader(buf.Bytes()))
	_ = wantRepeated(t, err)
}

func TestAnOverflowingNumberAloneIsRead(t *testing.T) {
	payload := `{"n":1e999,"quantity":1}`
	if recovery := recoverLog(t, logHolding(t, payload)); len(recovery.Entries) != 4 {
		t.Errorf("recovered %d entries, want 4", len(recovery.Entries))
	}
	var buf bytes.Buffer
	if err := journal.Write(&buf, testHeader(), []journal.Entry{{Kind: journal.KindInput, Envelope: testEnvelope(1)}, {Kind: journal.KindInput, Envelope: withPayload(3, payload)}}); err != nil {
		t.Fatal(err)
	}
	if _, records, err := journal.Read(bytes.NewReader(buf.Bytes())); err != nil || len(records) != 2 {
		t.Errorf("Read = %d records, %v", len(records), err)
	}
}

// A complete line no commit closes is still a line the reader decodes, so
// a repeat in it refuses the log (stricter than reporting it torn).
func TestRecoverLogRefusesARepeatInAnUncommittedLine(t *testing.T) {
	data := logHolding(t, `{"o":{"a":1,"a":2}}`)
	lines := bytes.SplitAfter(data, []byte("\n"))
	uncommitted := bytes.Join(lines[:len(lines)-2], nil) // drop the closing commit and the empty tail
	repeated := wantRepeated(t, func() error { _, err := journal.RecoverLog(bytes.NewReader(uncommitted)); return err }())
	if repeated.Line != 5 {
		t.Errorf("refused line %d, want 5", repeated.Line)
	}
}

// A prefix read stops at its last commit, so a later repeat is not read by
// it: a stated exception, since every engine start reads every log whole.
func TestRecoverLogStartStopsBeforeALaterRepeat(t *testing.T) {
	data := logHolding(t, `{"a":1,"a":2}`)
	recovery, err := journal.RecoverLogStart(bytes.NewReader(data), 1)
	if err != nil || len(recovery.Entries) != 2 {
		t.Errorf("RecoverLogStart(1) = %d entries, %v; want the first group", len(recovery.Entries), err)
	}
	_, err = journal.RecoverLog(bytes.NewReader(data))
	_ = wantRepeated(t, err)
}

// An end-of-run journal is refused by Read, and so by Verify, for a repeat
// in its header or in a record.
func TestReadAndVerifyRefuseARepeatedKey(t *testing.T) {
	var buf bytes.Buffer
	if err := journal.Write(&buf, testHeader(), []journal.Entry{
		{Kind: journal.KindInput, Envelope: testEnvelope(1)},
		{Kind: journal.KindInput, Envelope: withPayload(3, `{"rows":[{"q":1,"q":2}]}`)},
	}); err != nil {
		t.Fatal(err)
	}
	record := buf.Bytes()
	header := replaceLine(t, record, 1, `"journal_version":1`, `"journal_version":1,"journal_version":1`)
	for name, test := range map[string]struct {
		data       []byte
		line       int
		key, path  string
		hasRecords bool
	}{
		"record": {record, 3, "q", "envelope.payload.rows[0].q", false},
		"header": {header, 1, "journal_version", "journal_version", false},
	} {
		t.Run(name, func(t *testing.T) {
			_, records, err := journal.Read(bytes.NewReader(test.data))
			repeated := wantRepeated(t, err)
			if len(records) != 0 {
				t.Errorf("Read returned %d records beside the refusal", len(records))
			}
			if repeated.Line != test.line || repeated.Key != test.key || repeated.Path != test.path {
				t.Errorf("refusal = line %d, key %q, path %q; want %d, %q, %q", repeated.Line, repeated.Key, repeated.Path, test.line, test.key, test.path)
			}
			_, err = journal.Verify(bytes.NewReader(test.data))
			_ = wantRepeated(t, err)
		})
	}
}

// A read that fails part-way through a line holding a repeat is reported
// as the read failure, the cause a caller needs.
func TestReadKeepsAReadFailureOverARepeat(t *testing.T) {
	cause := errors.New("the underlying read failed")
	raw := []byte(`{"journal_version":1,"journal_version":1,"configuration_hash":"x"}` + "\n")
	_, _, err := journal.Read(&failingAfter{r: bytes.NewReader(raw), n: 45, err: cause})
	if !errors.Is(err, cause) {
		t.Fatalf("Read error = %v, want the read failure", err)
	}
}

// Bytes the reader never decodes keep today's outcome: an incomplete header
// and an oversized line are refused as before, a torn final fragment is
// reported torn. Their repeats are not inspected.
func TestUninspectedBytesKeepTheirOutcome(t *testing.T) {
	plain := logHolding(t, `{"n":3}`)
	header, _, _ := bytes.Cut(plain, []byte("\n"))
	incomplete := bytes.Replace(header, []byte(`"log_version":1`), []byte(`"log_version":1,"log_version":1`), 1)
	_, err := journal.RecoverLog(bytes.NewReader(incomplete))
	var repeated *journal.RepeatedKeyError
	if err == nil || errors.As(err, &repeated) || !strings.Contains(err.Error(), "incomplete") {
		t.Errorf("incomplete header: %v, want it refused as incomplete", err)
	}

	committed := bytes.SplitAfter(plain, []byte("\n"))
	oversized := append(bytes.Join(committed[:4], nil), []byte(`{"a":1,"a":2,"pad":"`+strings.Repeat("x", 9<<20)+`"}`+"\n")...)
	_, err = journal.RecoverLog(bytes.NewReader(oversized))
	var damage *journal.LogDamageError
	if !errors.As(err, &damage) || errors.As(err, &repeated) {
		t.Errorf("oversized line: %v, want damage", err)
	}

	torn := append(bytes.Join(committed[:4], nil), []byte(`{"record":{"a":1,"a":2`)...)
	recovery, err := journal.RecoverLog(bytes.NewReader(torn))
	if err != nil || recovery.Torn == nil || len(recovery.Entries) != 2 {
		t.Errorf("torn fragment: %+v, %v; want the first group and a torn tail", recovery, err)
	}
}

// The same key in two sibling objects is no repeat.
func TestSiblingRowsAreNotRepeats(t *testing.T) {
	payload := `{"positions":[{"symbol":"AAA","quantity":1},{"symbol":"BBB","quantity":2}],"o":{"a":{"q":1},"b":{"q":1}}}`
	if recovery := recoverLog(t, logHolding(t, payload)); len(recovery.Entries) != 4 {
		t.Errorf("recovered %d entries, want 4", len(recovery.Entries))
	}
}

// The refusal names where the key is, never a value, and quotes a key only
// when it is a plain lower-case name of at most 64 letters.
func TestRepeatedKeyErrorQuotesNoValueAndNoOddKey(t *testing.T) {
	long := strings.Repeat("k", 10<<10)
	for name, test := range map[string]struct {
		payload string
		hidden  []string
	}{
		"account-number-like key": {`{"U1234567":"U7654321","U1234567":"U7654321"}`, []string{"U1234567", "U7654321"}},
		"10 KiB key":              {`{"` + long + `":"secret-value","` + long + `":"secret-value"}`, []string{long[:65], "secret-value"}},
		"plain key":               {`{"quantity":"U7654321","quantity":"U7654321"}`, []string{"U7654321"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := journal.RecoverLog(bytes.NewReader(logHolding(t, test.payload)))
			_ = wantRepeated(t, err)
			text := err.Error()
			for _, hidden := range test.hidden {
				if strings.Contains(text, hidden) {
					t.Errorf("the refusal quotes %.20q: %s", hidden, text)
				}
			}
			if len(text) > 1024 {
				t.Errorf("the refusal is %d bytes long", len(text))
			}
		})
	}
	_, err := journal.RecoverLog(bytes.NewReader(logHolding(t, `{"quantity":1,"quantity":2}`)))
	if !strings.Contains(err.Error(), `"quantity"`) {
		t.Errorf("a plain key is not named: %v", err)
	}
}

func BenchmarkRecoverLog(b *testing.B) {
	d := &disk{}
	log, err := journal.CreateLog(d, testLogHeader())
	if err != nil {
		b.Fatal(err)
	}
	for i := uint64(1); i <= 200; i += 2 {
		if err := log.Append([]journal.Entry{
			{Kind: journal.KindInput, Envelope: withPayload(i, `{"positions":[{"symbol":"AAA","quantity":10},{"symbol":"BBB","quantity":3}],"open_orders":[],"net_liquidation":1000,"excess_liquidity":500}`)},
			{Kind: journal.KindDecision, Envelope: testEnvelope(i + 1)},
		}); err != nil {
			b.Fatal(err)
		}
	}
	data := d.durable
	b.ReportAllocs()
	for b.Loop() {
		if _, err := journal.RecoverLog(bytes.NewReader(data)); err != nil {
			b.Fatal(err)
		}
	}
}

// A header line the walk cannot read and the strict decoder refuses too is
// refused as an undecodable header, as before the walk: a caller that tells
// a bad header from line damage keeps telling them apart.
func TestANonJSONHeaderKeepsTheHeaderError(t *testing.T) {
	for _, line := range []string{"private-data\n", `{"log_version":` + "\n"} {
		_, err := journal.RecoverLog(strings.NewReader(line))
		var damage *journal.LogDamageError
		if err == nil || errors.As(err, &damage) || !strings.Contains(err.Error(), "journal: decode the durable log header") {
			t.Errorf("%q: error = %v, want the header decode error", line, err)
		}
	}
}

// A refusal's offset is where its line starts in the file as read, counting
// the carriage return a CRLF line ends with, which the scanner strips.
func TestReadCountsCRLFInARefusalsOffset(t *testing.T) {
	var buf bytes.Buffer
	if err := journal.Write(&buf, testHeader(), []journal.Entry{
		{Kind: journal.KindInput, Envelope: testEnvelope(1)},
		{Kind: journal.KindInput, Envelope: withPayload(3, `{"q":1,"q":2}`)},
	}); err != nil {
		t.Fatal(err)
	}
	crlf := bytes.ReplaceAll(buf.Bytes(), []byte("\n"), []byte("\r\n"))
	lines := bytes.SplitAfter(crlf, []byte("\n"))
	_, _, err := journal.Read(bytes.NewReader(crlf))
	repeated := wantRepeated(t, err)
	if want := int64(len(lines[0]) + len(lines[1])); repeated.Line != 3 || repeated.Offset != want {
		t.Errorf("refusal = line %d at byte %d, want line 3 at byte %d", repeated.Line, repeated.Offset, want)
	}
}
