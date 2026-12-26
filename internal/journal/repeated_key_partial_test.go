package journal_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// lineBound is the reader's bound on one durable log line before its
// newline (ADR 0027: the 8 MiB line bound).
const lineBound = 8 << 20

// firstGroup is the header and the first group of logHolding's log, and the
// number of lines it takes.
func firstGroup(t *testing.T) (committed []byte, lines int) {
	t.Helper()
	all := bytes.SplitAfter(logHolding(t, `{"n":3}`), []byte("\n"))
	return bytes.Join(all[:4], nil), 4
}

// wantRepeatAt asserts data is refused whole as a repeat at line and offset:
// no entries, no torn tail, no clean stop (ADR 0027, "How it is read").
func wantRepeatAt(t *testing.T, name string, data []byte, line int, offset int64) {
	t.Helper()
	recovery, err := journal.RecoverLog(bytes.NewReader(data))
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) {
		t.Errorf("%s: err = %v, want a *journal.RepeatedKeyError", name, err)
		return
	}
	if repeated.Line != line || repeated.Offset != offset {
		t.Errorf("%s: repeat at line %d offset %d, want line %d offset %d", name, repeated.Line, repeated.Offset, line, offset)
	}
	if len(recovery.Entries) != 0 || recovery.Torn != nil || recovery.Stopped {
		t.Errorf("%s: recovery = %+v, want nothing recovered", name, recovery)
	}
}

// Bytes the reader keeps but does not decode in full, an incomplete or
// oversized header, an oversized line and a final fragment, are walked for a
// repeated key, which refuses the log ahead of the outcome those bytes have
// without one (ADR 0027, "How it is read", note of 2026-12-25, second).
func TestBytesTheReaderDoesNotDecodeAreCheckedForARepeat(t *testing.T) {
	header, _, _ := bytes.Cut(logHolding(t, `{"n":3}`), []byte("\n"))
	for name, h := range map[string][]byte{
		"incomplete, cut after the key":   []byte(`{"log_version":1,"log_version"`),
		"incomplete, cut later":           bytes.Replace(header, []byte(`"log_version":1`), []byte(`"log_version":1,"log_version":1`), 1)[:len(header)-5],
		"incomplete and oversized":        []byte(`{"log_version":1,"log_version":1,"pad":"` + strings.Repeat("x", 9<<20)),
		"oversized and complete":          []byte(`{"log_version":1,"log_version":1,"pad":"` + strings.Repeat("x", 9<<20) + "\"}\n"),
		"a second value after the header": append(append([]byte(nil), header...), []byte(`{"a":1,"a":2}`+"\n")...),
	} {
		wantRepeatAt(t, "header "+name, h, 1, 0)
	}

	committed, n := firstGroup(t)
	at := int64(len(committed))
	for name, tail := range map[string]string{
		"an oversized line":              `{"a":1,"a":2,"pad":"` + strings.Repeat("x", 9<<20) + "\"}\n",
		"a second value on a line":       `{"commit":{}}{"a":1,"a":2}` + "\n",
		"a fragment cut after the key":   `{"record":{"sequence":7,"sequence"`,
		"a fragment cut after the value": `{"record":{"a":1,"a":2`,
		"a whole object with no newline": `{"record":{"a":1,"a":2}}`,
		"a second value in a fragment":   `{}{"a":1,"a":2}`,
		"a key outside ASCII":            `{"record":{"é":1`,
		"an oversized fragment":          `{"a":1,"a":2,"pad":"` + strings.Repeat("x", 9<<20),
	} {
		wantRepeatAt(t, name, append(append([]byte(nil), committed...), tail...), n+1, at)
	}
	// Pending records: the walk does not wait on a commit.
	lines := bytes.SplitAfter(logHolding(t, `{"n":3}`), []byte("\n"))
	pending := bytes.Join(lines[:5], nil)
	wantRepeatAt(t, "a fragment after a pending record", append(append([]byte(nil), pending...), `{"a":1,"a":2`...), 6, int64(len(pending)))
	// No commit yet: a fragment straight after the header.
	wantRepeatAt(t, "a fragment before any commit", append(append([]byte(nil), lines[0]...), `{"a":1,"a":2`...), 2, int64(len(lines[0])))
}

// Without a repeat the walk reaches, the same bytes keep their outcome: an
// incomplete header is refused as incomplete, an oversized complete line as
// damage, and a fragment within the bound is a torn tail, a key cut
// mid-token and bytes after a malformed one included (ADR 0027).
func TestBytesWithNoRepeatTheWalkReachesKeepTheirOutcome(t *testing.T) {
	var repeated *journal.RepeatedKeyError
	for name, h := range map[string][]byte{
		"incomplete":                []byte(`{"log_version":1,"conf`),
		"incomplete and oversized":  []byte(`{"log_version":1,"pad":"` + strings.Repeat("x", 9<<20)),
		"malformed before a repeat": []byte(`{"log_version":1,x,"log_version"`),
	} {
		_, err := journal.RecoverLog(bytes.NewReader(h))
		if err == nil || errors.As(err, &repeated) || !strings.Contains(err.Error(), "incomplete") {
			t.Errorf("header %s: %v, want it refused as incomplete", name, err)
		}
	}
	committed, _ := firstGroup(t)
	var damage *journal.LogDamageError
	for name, tail := range map[string]string{
		"an oversized line":           `{"pad":"` + strings.Repeat("x", 9<<20) + "\"}\n",
		"a repeat past the kept part": `{"pad":"` + strings.Repeat("x", 9<<20) + `","a":1,"a":2}` + "\n",
		"a malformed second value":    `{"commit":{}}x{"a":1,"a":2}` + "\n",
	} {
		_, err := journal.RecoverLog(bytes.NewReader(append(append([]byte(nil), committed...), tail...)))
		if !errors.As(err, &damage) || errors.As(err, &repeated) {
			t.Errorf("%s: %v, want damage", name, err)
		}
	}
	for name, tail := range map[string]string{
		"part of a record":          `{"record":{"sequence":3,"ki`,
		"a key cut mid-token":       `{"a":1,"a`,
		"a cut escape":              `{"a":1,"\u00`,
		"malformed before a repeat": `{"a":1,x"a":2`,
		"malformed between values":  `{}x{"a":1,"a":2}`,
		"a whole object":            `{"record":{"a":1}}`,
		"NUL bytes":                 strings.Repeat("\x00", 4096),
		"exactly the bound":         strings.Repeat("x", lineBound),
	} {
		recovery, err := journal.RecoverLog(bytes.NewReader(append(append([]byte(nil), committed...), tail...)))
		if err != nil || recovery.Torn == nil || len(recovery.Entries) != 2 {
			t.Errorf("%s: %+v, %v; want the first group and a torn tail", name, recovery.Torn, err)
		}
	}
}

// A final fragment longer than the line bound is damage, not a torn tail:
// the writer refuses any line past the bound, so the fragment cannot be part
// of one it wrote (ADR 0027, note of 2026-12-25, second). The bound counts
// the fragment's own bytes, so one byte past it is refused, whether records
// are pending or nothing is committed yet. The damage comes with what was
// committed before it, so a caller that stops on a committed refusal still
// sees it.
func TestAFragmentPastTheLineBoundIsDamage(t *testing.T) {
	lines := bytes.SplitAfter(logHolding(t, `{"n":3}`), []byte("\n"))
	committed := bytes.Join(lines[:4], nil)
	for name, prefix := range map[string][]byte{
		"after a commit":    committed,
		"a pending record":  bytes.Join(lines[:5], nil),
		"before any commit": lines[0],
	} {
		for _, size := range []int{lineBound + 1, lineBound + 2, 9 << 20} {
			for fill, b := range map[string]byte{"x": 'x', "NUL": 0} {
				data := append(append([]byte(nil), prefix...), bytes.Repeat([]byte{b}, size)...)
				recovery, err := journal.RecoverLog(bytes.NewReader(data))
				var damage *journal.LogDamageError
				if !errors.As(err, &damage) {
					t.Errorf("%s, %d %s bytes: err = %v, want damage", name, size, fill, err)
					continue
				}
				if damage.Offset != int64(len(prefix)) || !strings.Contains(damage.Reason, "longer than") {
					t.Errorf("%s, %d bytes: damage = %+v, want the fragment's offset %d and the bound", name, size, damage, len(prefix))
				}
				if recovery.Stopped || recovery.Torn == nil {
					t.Errorf("%s, %d bytes: recovery = %+v, want the part read before the fragment", name, size, recovery)
				}
			}
		}
	}
	recovery, _ := journal.RecoverLog(bytes.NewReader(append(append([]byte(nil), committed...), bytes.Repeat([]byte("x"), lineBound+1)...)))
	if len(recovery.Entries) != 2 {
		t.Errorf("recovered %d entries beside the damage, want the first group's 2", len(recovery.Entries))
	}
}

// A marker-shaped fragment that repeats a key is refused as a repeat, never
// read as a torn tail a resume goes on from, and a repeat in bytes after
// the exact mark is refused as a repeat, not as damage to set aside
// (ADR 0027, note of 2026-12-25, second).
func TestAMarkThatRepeatsAKeyIsRefusedNotTorn(t *testing.T) {
	_, log, committed := markedLog(t)
	hash := log.FinalRecordHash()
	lines := bytes.Count(committed, []byte("\n"))
	at := int64(len(committed))
	for name, fragment := range map[string]string{
		"sequence twice, equal":     `{"stopped":{"sequence":3,"sequence":3,"record_hash":"` + hash + `"}}`,
		"sequence twice, differing": `{"stopped":{"sequence":2,"sequence":3,"record_hash":"` + hash + `"}}`,
		"record_hash twice":         `{"stopped":{"sequence":3,"record_hash":"` + hash + `","record_hash":"` + hash + `"}}`,
		"stopped twice":             `{"stopped":{},"stopped":{"sequence":3,"record_hash":"` + hash + `"}}`,
		"a case variant":            `{"stopped":{"sequence":3,"Sequence":3,"record_hash":"` + hash + `"}}`,
		"a key outside ASCII":       `{"stopped":{"séquence":3,"record_hash":"` + hash + `"}}`,
		"cut after the repeat":      `{"stopped":{"sequence":3,"sequence"`,
	} {
		wantRepeatAt(t, name, append(bytes.Clone(committed), fragment...), lines+1, at)
	}
	mark := stoppedMark(3, hash)
	for name, after := range map[string]string{
		"a repeat":                 `{"a":1,"a":2}`,
		"a second value repeating": `{}{"a":1,"a":2}`,
		"an oversized suffix":      `{"a":1,"a":2,"pad":"` + strings.Repeat("x", 9<<20),
	} {
		wantRepeatAt(t, "the mark then "+name, []byte(string(committed)+mark+after), lines+1, at)
	}
}

// The reader keeps one byte past the line bound of a final fragment, room
// for the newline it looks for, and walks that byte too: a repeated key
// whose closing quote is that byte is refused as a repeat, not as damage
// (docs/manual/restart.md, "the prefix the reader keeps"; ADR 0027, note of
// 2026-12-25, second).
func TestARepeatClosedOnTheByteKeptPastTheBoundIsARepeat(t *testing.T) {
	lines := bytes.SplitAfter(logHolding(t, `{"n":3}`), []byte("\n"))
	committed := bytes.Join(lines[:4], nil)
	tail := []byte(`"k":1,"k"`)
	pad := bytes.Repeat([]byte(" "), lineBound+1-1-len(tail))
	fragment := append(append([]byte("{"), pad...), tail...)
	if len(fragment) != lineBound+1 {
		t.Fatalf("fragment is %d bytes, want %d", len(fragment), lineBound+1)
	}
	// Bytes after the fragment arrive in the same read as its last byte,
	// and the kept byte is kept from that read too.
	for name, suffix := range map[string][]byte{
		"nothing after":    nil,
		"a byte after":     []byte(":"),
		"a buffer after":   bytes.Repeat([]byte(":"), 4096),
		"a megabyte after": bytes.Repeat([]byte(" "), 1<<20),
	} {
		data := append(append(append([]byte(nil), committed...), fragment...), suffix...)
		var repeated *journal.RepeatedKeyError
		if _, err := journal.RecoverLog(bytes.NewReader(data)); !errors.As(err, &repeated) {
			t.Errorf("%s: err = %v, want the repeat closed on the kept byte", name, err)
		}
	}
}

// The exact mark of a clean stop followed by bytes that take the fragment
// past the line bound is damage, returned beside what was committed before
// it, the same as any other overlong fragment, so a caller that stops on a
// committed refusal still sees it (ADR 0027, note of 2026-12-25, second).
func TestAMarkThenAnOverlongRegionKeepsTheCommittedRecords(t *testing.T) {
	_, log, committed := markedLog(t)
	data := append(append(bytes.Clone(committed), stoppedMark(3, log.FinalRecordHash())...), make([]byte, 9<<20)...)
	recovery, err := journal.RecoverLog(bytes.NewReader(data))
	var damage *journal.LogDamageError
	if !errors.As(err, &damage) {
		t.Fatalf("err = %v, want damage", err)
	}
	if recovery.Stopped || recovery.Torn == nil || len(recovery.Entries) != 3 {
		t.Errorf("recovery = Stopped %t, Torn %+v, %d entries; want the 3 committed records and a torn tail", recovery.Stopped, recovery.Torn, len(recovery.Entries))
	}
}

// A complete line ended by a newline is kept to the same prefix as a final
// fragment, the line bound and one byte more, newline excluded, and that
// prefix is walked: a repeated key whose closing quote is byte bound or byte
// bound+1 of the line is refused as a repeat; one closed on byte bound+2,
// past the kept prefix, is not inspected, and the line is damage (ADR 0027,
// note of 2026-12-25, second; docs/runbooks/durable-log.md, "A log that
// repeats a key").
func TestACompleteLineIsWalkedToTheBoundAndOneByteMore(t *testing.T) {
	committed, lines := firstGroup(t)
	tail := []byte(`"k":1,"k"`)
	for _, c := range []struct {
		closedOn int
		repeat   bool
	}{
		{lineBound, true},
		{lineBound + 1, true},
		{lineBound + 2, false},
	} {
		pad := bytes.Repeat([]byte(" "), c.closedOn-1-len(tail))
		line := append(append([]byte("{"), pad...), tail...)
		if len(line) != c.closedOn {
			t.Fatalf("line is %d bytes, want %d", len(line), c.closedOn)
		}
		data := append(append(bytes.Clone(committed), line...), '\n')
		recovery, err := journal.RecoverLog(bytes.NewReader(data))
		var repeated *journal.RepeatedKeyError
		var damage *journal.LogDamageError
		switch {
		case c.repeat && (!errors.As(err, &repeated) || repeated.Line != lines+1 || repeated.Offset != int64(len(committed))):
			t.Errorf("closed on byte %d: err = %v, want a repeat at line %d", c.closedOn, err, lines+1)
		case !c.repeat && (!errors.As(err, &damage) || errors.As(err, &repeated)):
			t.Errorf("closed on byte %d: err = %v, want damage, not a repeat", c.closedOn, err)
		case len(recovery.Entries) != 0:
			t.Errorf("closed on byte %d: recovery = %+v, want nothing recovered", c.closedOn, recovery)
		}
	}
}
