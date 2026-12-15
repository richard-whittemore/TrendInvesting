package journal_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// stoppedMark is the mark a clean stop leaves after a log's last commit
// (ADR 0027, amended 2026-12-15, "The marker"), written out here so a change
// to its bytes fails.
func stoppedMark(sequence int, hash string) string {
	return fmt.Sprintf(`{"stopped":{"sequence":%d,"record_hash":%q}}`, sequence, hash)
}

// markedLog is a log of two groups, three records, stopped cleanly, and the
// bytes it held before its mark.
func markedLog(t *testing.T) (d *disk, log *journal.LogWriter, committed []byte) {
	t.Helper()
	d = &disk{}
	log = createLog(t, d)
	appendGroups(t, log, group(1), group(2, 3))
	committed = bytes.Clone(d.durable)
	d.calls = nil
	if err := log.MarkStopped(); err != nil {
		t.Fatalf("MarkStopped() error = %v", err)
	}
	return d, log, committed
}

// TestACleanStopMarksTheLog: the mark is one fragment with no newline naming
// the last commit, in one write and one flush, and recovery reports it as a
// fact of its own: the records, the final hash and the journal's span are
// those of the log without it, and there is no torn tail.
func TestACleanStopMarksTheLog(t *testing.T) {
	d, log, committed := markedLog(t)
	if want := string(committed) + stoppedMark(3, log.FinalRecordHash()); string(d.durable) != want {
		t.Fatalf("the marked log is\n%s\nwant\n%s", d.durable, want)
	}
	if want := []string{"write", "sync"}; !slices.Equal(d.calls, want) {
		t.Fatalf("the mark took %v, want %v", d.calls, want)
	}
	before, after := recoverLog(t, committed), recoverLog(t, d.durable)
	if before.Stopped || before.Torn != nil {
		t.Fatalf("a log with no mark: Stopped = %t, Torn = %+v", before.Stopped, before.Torn)
	}
	if !after.Stopped || after.Torn != nil {
		t.Fatalf("a marked log: Stopped = %t, Torn = %+v, want stopped with no torn tail", after.Stopped, after.Torn)
	}
	assertEntries(t, after.Entries, before.Entries)
	if after.FinalRecordHash != before.FinalRecordHash {
		t.Fatalf("the mark changed the final record hash from %s to %s", before.FinalRecordHash, after.FinalRecordHash)
	}
}

// TestAMarkCutShortReadsAsACrash: a crash part way through the mark leaves a
// torn tail with every committed group intact (ADR 0027, amended 2026-12-15,
// "How it is read").
func TestAMarkCutShortReadsAsACrash(t *testing.T) {
	d, _, committed := markedLog(t)
	if len(d.durable) == len(committed) {
		t.Fatal("the log took no mark")
	}
	for end := len(committed) + 1; end < len(d.durable); end++ {
		got := recoverLog(t, d.durable[:end])
		if got.Stopped || got.Torn == nil || got.Torn.Length != int64(end-len(committed)) || len(got.Entries) != 3 {
			t.Fatalf("%d byte(s) of the mark: Stopped = %t, Torn = %+v, %d records; want a torn tail after 3", end-len(committed), got.Stopped, got.Torn, len(got.Entries))
		}
	}
}

// TestOnlyTheExactMarkOfTheLastCommitIsACleanStop: any other final fragment
// is a torn tail, and any byte after the whole mark, a newline included, is
// damage: the run was stopped cleanly, so its log never reads as a crash's.
func TestOnlyTheExactMarkOfTheLastCommitIsACleanStop(t *testing.T) {
	_, log, committed := markedLog(t)
	hash := log.FinalRecordHash()
	mark := stoppedMark(3, hash)
	lines := bytes.SplitAfter(committed, []byte("\n"))
	header := string(lines[0])
	uncommitted := string(bytes.Join(lines[:len(lines)-2], nil)) // all but the last commit
	for name, log := range map[string]string{
		"another sequence":       string(committed) + stoppedMark(2, hash),
		"another hash":           string(committed) + stoppedMark(3, "sha256:"+strings.Repeat("0", 64)),
		"other spacing":          string(committed) + strings.Replace(mark, ":{", ": {", 1),
		"an uncommitted group":   uncommitted + mark,
		"a log with no commit":   header + stoppedMark(0, ""),
		"a mark of the first of": string(bytes.Join(lines[:3], nil)) + mark,
	} {
		if got := recoverLog(t, []byte(log)); got.Stopped || got.Torn == nil {
			t.Errorf("%s: Stopped = %t, Torn = %+v, want a torn tail", name, got.Stopped, got.Torn)
		}
	}
	var damage *journal.LogDamageError
	for _, after := range []string{"\n", "\n" + mark, " ", "x", "\x00", mark, strings.Repeat("x", 2<<20)} {
		if _, err := journal.RecoverLog(strings.NewReader(string(committed) + mark + after)); !errors.As(err, &damage) {
			t.Errorf("%.20q (%d bytes) after the mark: err = %v, want damage", after, len(after), err)
		}
	}
}

// TestAMarkedLogTakesNothingMore: the mark is the last thing written, so a
// later group, or a second mark, is refused and writes nothing.
func TestAMarkedLogTakesNothingMore(t *testing.T) {
	d, log, _ := markedLog(t)
	marked := bytes.Clone(d.written.Bytes())
	if err := log.Append(group(4)); err == nil {
		t.Error("a marked log took another group")
	}
	if err := log.MarkStopped(); err == nil {
		t.Error("a marked log took a second mark")
	}
	if !bytes.Equal(d.written.Bytes(), marked) {
		t.Fatal("a refused write reached the marked log")
	}
}

// TestALogThatFailedOrHoldsNoCommitTakesNoMark: the mark names a commit and
// follows the log's own rule: after a failed write or flush nothing more is
// written (ADR 0027 §3).
func TestALogThatFailedOrHoldsNoCommitTakesNoMark(t *testing.T) {
	empty := &disk{}
	if err := createLog(t, empty).MarkStopped(); err == nil || strings.Contains(empty.written.String(), "stopped") {
		t.Errorf("a log with no commit: MarkStopped() = %v, want a refusal that writes nothing", err)
	}

	d := &disk{}
	log := createLog(t, d)
	appendGroups(t, log, group(1))
	d.failSync = true
	if err := log.Append(group(2)); err == nil {
		t.Fatal("the failed flush was not reported")
	}
	d.failSync = false
	d.calls = nil
	if err := log.MarkStopped(); !errors.Is(err, errSync) || len(d.calls) != 0 {
		t.Errorf("a failed log: MarkStopped() = %v after %v, want the log's failure and no write", err, d.calls)
	}
}

// TestAFailedMarkIsReportedAndNeverRetried: a failed write or flush of the
// mark is returned, and a second attempt writes nothing.
func TestAFailedMarkIsReportedAndNeverRetried(t *testing.T) {
	for name, fail := range map[string]func(*disk) error{
		"write": func(d *disk) error { d.failWriteAt = d.written.Len() + 10; return errWrite },
		"flush": func(d *disk) error { d.failSync = true; return errSync },
	} {
		d := &disk{}
		log := createLog(t, d)
		appendGroups(t, log, group(1), group(2))
		want := fail(d)
		if err := log.MarkStopped(); !errors.Is(err, want) {
			t.Errorf("a failed %s: MarkStopped() = %v, want %v", name, err, want)
		}
		d.failSync, d.failWriteAt, d.calls = false, 0, nil
		if err := log.MarkStopped(); err == nil || len(d.calls) != 0 {
			t.Errorf("after a failed %s: MarkStopped() = %v after %v, want a refusal and no write", name, err, d.calls)
		}
	}
}

// TestAPartialReadReportsACleanStopOnlyAtTheEnd: a log shorter than the
// groups asked for is read to its end and reports its mark; one read no
// further than the groups asked for reports neither a mark nor a tail.
func TestAPartialReadReportsACleanStopOnlyAtTheEnd(t *testing.T) {
	d, _, _ := markedLog(t)
	for groups, stopped := range map[int]bool{1: false, 2: false, 3: true} {
		got, err := journal.RecoverLogStart(bytes.NewReader(d.durable), groups)
		if err != nil || got.Stopped != stopped || got.Torn != nil {
			t.Errorf("%d groups: Stopped = %t, Torn = %+v, err = %v; want Stopped = %t and no tail", groups, got.Stopped, got.Torn, err, stopped)
		}
	}
}
