package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// The tests in this file pin how shadow replay refuses a log whose bytes
// change while it is read: recovery's bytes are read a second time from the
// same open file and must be the same, and the log's size and modification
// time must still be the listed ones (fail closed, AGENTS.md rule 5; the
// shadow-replay manual, "Running it").

// listedCopy writes content to dir/name and returns its path and the
// listing a replay would find it with.
func listedCopy(t *testing.T, dir, name string, content []byte) (path string, info os.FileInfo) {
	t.Helper()
	path = writeListed(t, dir, name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, info
}

// putBack writes content to path and sets its modification time to the
// listed one, reporting whether the size and modification time are then
// exactly the listed ones, so a test knows only the bytes differ.
func putBack(t *testing.T, path string, content []byte, info os.FileInfo) bool {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Error(err)
		return false
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Error(err)
		return false
	}
	now, err := os.Stat(path)
	if err != nil {
		t.Error(err)
		return false
	}
	return now.Size() == info.Size() && now.ModTime().Equal(info.ModTime())
}

// onLog sets the replay hooks for the log at target only, and clears them
// when the test ends.
func onLog(t *testing.T, target string, opened, recovered func()) {
	t.Helper()
	if opened != nil {
		shadowLogOpened = func(p string) {
			if p == target {
				opened()
			}
		}
	}
	if recovered != nil {
		shadowLogRecovered = func(p string) {
			if p == target {
				recovered()
			}
		}
	}
	t.Cleanup(func() { shadowLogOpened, shadowLogRecovered = nil, nil })
}

// cutAndZeroExtend cuts the log at path to cut bytes and grows it back to
// size with zeros, which hold no newline and so read as a torn tail.
func cutAndZeroExtend(t *testing.T, path string, cut, size int) {
	t.Helper()
	if err := os.Truncate(path, int64(cut)); err != nil {
		t.Error(err)
		return
	}
	if err := os.Truncate(path, int64(size)); err != nil {
		t.Error(err)
	}
}

const differAgain = "the log changed while it was read (its bytes differ when read again)"

// TestALogCutZeroExtendedAndRestoredWhileItIsReadIsRefused: a log cut to a
// committed prefix and grown back to its size with zeros while recovery
// reads it, then restored, contents and modification time, before it is
// read again, reads its listed size with the zeros taken as a torn tail; the
// second read gets the restored bytes, so the log is refused.
func TestALogCutZeroExtendedAndRestoredWhileItIsReadIsRefused(t *testing.T) {
	recorded := readFile(t, boostDryRunLog(t))
	prefix := shadowCommittedPrefix(t, recorded)
	path, info := listedCopy(t, filepath.Join(t.TempDir(), "logs"), "run.log", recorded)
	restored := false
	onLog(t, path,
		func() { cutAndZeroExtend(t, path, prefix, len(recorded)) },
		func() { restored = putBack(t, path, recorded, info) })
	report, err := shadowReplayOf(t, path)
	if !restored {
		t.Fatalf("the log was not restored to its listed size and modification time before it was read again")
	}
	if err == nil || strings.Contains(report, "PASS") || !strings.Contains(report, differAgain) {
		t.Fatalf("replay = %v, want the log refused with %q, never PASS:\n%s", err, differAgain, report)
	}
}

// TestARunCutToItsHeaderZeroExtendedAndRestoredIsRefused: the same change
// with the cut at the end of the header reads as an abandoned start with a
// torn tail; the second read runs before abandonment is classified, so the
// log is refused and fails the replay beside an untouched run.
func TestARunCutToItsHeaderZeroExtendedAndRestoredIsRefused(t *testing.T) {
	recorded := readFile(t, boostDryRunLog(t))
	header := bytes.IndexByte(recorded, '\n') + 1
	dir := t.TempDir()
	good, _ := listedCopy(t, dir, "good.log", recorded)
	path, info := listedCopy(t, dir, "run.log", recorded)
	restored := false
	onLog(t, path,
		func() { cutAndZeroExtend(t, path, header, len(recorded)) },
		func() { restored = putBack(t, path, recorded, info) })
	report, err := shadowReplayOf(t, good, path)
	if !restored {
		t.Fatalf("the log was not restored to its listed size and modification time before it was read again")
	}
	if err == nil || strings.Contains(report, "PASS") || !strings.Contains(report, differAgain) ||
		strings.Contains(report, "log "+path+": abandoned start") {
		t.Fatalf("replay = %v, want %s refused with %q, never an abandoned start or PASS:\n%s", err, path, differAgain, report)
	}
}

// TestALogEditedOnlyForTheSecondReadIsRefused: one committed byte changed
// after recovery, at the same size and with the modification time put back,
// is seen only by the second read, and the log is refused.
func TestALogEditedOnlyForTheSecondReadIsRefused(t *testing.T) {
	recorded := readFile(t, boostDryRunLog(t))
	dir := t.TempDir()
	good, _ := listedCopy(t, dir, "good.log", recorded)
	path, info := listedCopy(t, dir, "run.log", recorded)
	edited := bytes.Clone(recorded)
	at := shadowCommittedPrefix(t, recorded) - 2
	edited[at] ^= 0x01
	if edited[at] == '\n' || recorded[at] == '\n' {
		t.Fatalf("the edited byte at %d touches a line end", at)
	}
	restored := false
	onLog(t, path, nil, func() { restored = putBack(t, path, edited, info) })
	report, err := shadowReplayOf(t, good, path)
	if !restored {
		t.Fatalf("the edit did not keep the listed size and modification time")
	}
	if err == nil || strings.Contains(report, "PASS") || !strings.Contains(report, differAgain) {
		t.Fatalf("replay = %v, want %s refused with %q, never PASS:\n%s", err, path, differAgain, report)
	}
}

// TestAnUntouchedCrashedLogWithATornTailStillPasses: a crashed log ending in
// a fragment is read twice with the same bytes and passes with its torn
// tail reported (ADR 0027).
func TestAnUntouchedCrashedLogWithATornTailStillPasses(t *testing.T) {
	crashed := readFile(t, asCrashed(t, boostDryRunLog(t)))
	path, _ := listedCopy(t, t.TempDir(), "run.log", append(crashed, []byte(`{"input":{"seq`)...))
	report, err := shadowReplayOf(t, path)
	if err != nil || !strings.Contains(report, "PASS") || !strings.Contains(report, "left out a torn tail") {
		t.Fatalf("an untouched crashed log: %v\n%s", err, report)
	}
}

// TestAHeaderOnlyLogWithATornTailIsStillAnAbandonedStart: a header and a
// fragment, untouched, is still an abandoned start with its torn tail
// reported, beside a run that passes.
func TestAHeaderOnlyLogWithATornTailIsStillAnAbandonedStart(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	headerOnly := rewriteLog(t, "start.log", recovery, recovery.Header, func(int) bool { return false }, nil)
	content := append(readFile(t, headerOnly), []byte(`{"input":{"seq`)...)
	if err := os.WriteFile(headerOnly, content, 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := shadowReplayOf(t, current, headerOnly)
	if err != nil || !strings.Contains(report, "log "+headerOnly+": abandoned start, nothing to compare") ||
		!strings.Contains(report, "left out a torn tail") || !strings.Contains(report, "PASS") {
		t.Fatalf("a header-only log with a torn tail beside a run: %v\n%s", err, report)
	}
}

// TestALogGrownWhileItIsReadAndRestoredIsRefusedByItsCount: a crashed log
// grown with more fragment bytes while recovery reads it, then cut back to
// its listed size with its modification time put back, is refused by the
// count of bytes recovery read, which is above the size listed.
func TestALogGrownWhileItIsReadAndRestoredIsRefusedByItsCount(t *testing.T) {
	crashed := readFile(t, asCrashed(t, boostDryRunLog(t)))
	path, info := listedCopy(t, filepath.Join(t.TempDir(), "logs"), "run.log", crashed)
	grown := append(bytes.Clone(crashed), []byte(`{"input":{"seq`)...)
	restored := false
	onLog(t, path,
		func() {
			if err := os.WriteFile(path, grown, 0o600); err != nil {
				t.Error(err)
			}
		},
		func() { restored = putBack(t, path, crashed, info) })
	report, err := shadowReplayOf(t, path)
	if !restored {
		t.Fatalf("the log was not restored to its listed size and modification time before its end was checked")
	}
	want := fmt.Sprintf("the log changed while it was read (listed at %d byte(s), %d byte(s) read)", len(crashed), len(grown))
	if err == nil || strings.Contains(report, "PASS") || !strings.Contains(report, want) {
		t.Fatalf("replay = %v, want the log refused with %q:\n%s", err, want, report)
	}
}

// TestALogGrownAfterRecoveryIsRefused: a log grown after recovery and left
// grown is refused by its size at the final check, though the second read
// stops at the listed size.
func TestALogGrownAfterRecoveryIsRefused(t *testing.T) {
	recorded := readFile(t, boostDryRunLog(t))
	path, _ := listedCopy(t, t.TempDir(), "run.log", recorded)
	onLog(t, path, nil, func() {
		if err := os.WriteFile(path, append(bytes.Clone(recorded), '{'), 0o600); err != nil {
			t.Error(err)
		}
	})
	report, err := shadowReplayOf(t, path)
	want := fmt.Sprintf("listed at %d byte(s), %d byte(s) when read", len(recorded), len(recorded)+1)
	if err == nil || strings.Contains(report, "PASS") || !strings.Contains(report, want) {
		t.Fatalf("replay = %v, want the log refused with %q:\n%s", err, want, report)
	}
}

// TestALogTouchedAfterRecoveryIsRefused: a log whose modification time
// changes after recovery, its bytes unchanged, is refused.
func TestALogTouchedAfterRecoveryIsRefused(t *testing.T) {
	recorded := readFile(t, boostDryRunLog(t))
	path, info := listedCopy(t, t.TempDir(), "run.log", recorded)
	onLog(t, path, nil, func() {
		later := info.ModTime().Add(time.Hour)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Error(err)
		}
	})
	report, err := shadowReplayOf(t, path)
	if err == nil || strings.Contains(report, "PASS") || !strings.Contains(report, "the log changed while it was read") {
		t.Fatalf("replay = %v, want the touched log refused:\n%s", err, report)
	}
}

// TestALogCutAfterRecoveryIsRefusedByItsSize: a log cut after recovery and
// left cut is refused by its size at the final check, which comes before
// the short second read's own refusal.
func TestALogCutAfterRecoveryIsRefusedByItsSize(t *testing.T) {
	recorded := readFile(t, boostDryRunLog(t))
	prefix := shadowCommittedPrefix(t, recorded)
	path, _ := listedCopy(t, t.TempDir(), "run.log", recorded)
	onLog(t, path, nil, func() {
		if err := os.Truncate(path, int64(prefix)); err != nil {
			t.Error(err)
		}
	})
	report, err := shadowReplayOf(t, path)
	want := fmt.Sprintf("listed at %d byte(s), %d byte(s) when read)", len(recorded), prefix)
	if err == nil || strings.Contains(report, "PASS") || !strings.Contains(report, want) {
		t.Fatalf("replay = %v, want the log refused with %q:\n%s", err, want, report)
	}
}

// TestALogDamagedEarlyIsRefusedAsDamaged: damage early in a large log stops
// recovery with bytes unread, which the test first checks by recovering the
// same bytes through a counting reader; it is refused as damaged, never as a
// log that changed while it was read, since neither the byte count nor the
// second read applies when recovery fails.
func TestALogDamagedEarlyIsRefusedAsDamaged(t *testing.T) {
	recorded := readFile(t, boostDryRunLog(t))
	damaged := bytes.Clone(recorded)
	first := bytes.IndexByte(damaged, '\n') + 1
	second := first + bytes.IndexByte(damaged[first:], '\n')
	at := (first + second) / 2
	damaged[at] ^= 0x01
	if damaged[at] == '\n' {
		t.Fatalf("the damaged byte at %d is a line end", at)
	}
	counted := &countingReader{r: bytes.NewReader(damaged)}
	var damage *journal.LogDamageError
	if _, err := journal.RecoverLog(counted); !errors.As(err, &damage) || counted.read >= int64(len(damaged)) {
		t.Fatalf("recovery of the damaged log = %v after %d of %d byte(s), want a damage error with bytes unread", err, counted.read, len(damaged))
	}
	path, _ := listedCopy(t, t.TempDir(), "run.log", damaged)
	report, err := shadowReplayOf(t, path)
	if err == nil || !strings.Contains(report, "it is damaged") || strings.Contains(report, "changed while it was read") {
		t.Fatalf("replay = %v, want the log refused as damaged only:\n%s", err, report)
	}
}

// digestOf is the SHA-256 digest of b.
func digestOf(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

// TestSameBytesAgainAcceptsTheSameBytes: the same bytes read again give the
// same digest.
func TestSameBytesAgainAcceptsTheSameBytes(t *testing.T) {
	b := []byte("header\nrecord\n")
	if err := sameBytesAgain(bytes.NewReader(b), int64(len(b)), digestOf(b)); err != nil {
		t.Fatalf("sameBytesAgain = %v, want nil", err)
	}
}

// TestSameBytesAgainRefusesAShortRead: a second read that ends before the
// listed size is refused with both counts.
func TestSameBytesAgainRefusesAShortRead(t *testing.T) {
	b := []byte("header\nrecord\n")
	err := sameBytesAgain(bytes.NewReader(b[:5]), int64(len(b)), digestOf(b))
	want := fmt.Sprintf("the log changed while it was read (listed at %d byte(s), 5 byte(s) read again)", len(b))
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("sameBytesAgain = %v, want %q", err, want)
	}
}

// TestSameBytesAgainRefusesDifferentBytes: the same length with one byte
// changed is refused.
func TestSameBytesAgainRefusesDifferentBytes(t *testing.T) {
	b := []byte("header\nrecord\n")
	changed := bytes.Clone(b)
	changed[3] ^= 0x01
	err := sameBytesAgain(bytes.NewReader(changed), int64(len(b)), digestOf(b))
	if err == nil || err.Error() != differAgain+"; copy the logs again and re-run with nothing changing them" {
		t.Fatalf("sameBytesAgain = %v, want %q", err, differAgain)
	}
}

// boundedReaderAt records the furthest byte any read asked of it.
type boundedReaderAt struct {
	r        io.ReaderAt
	furthest int64
}

func (b *boundedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if end := off + int64(len(p)); end > b.furthest {
		b.furthest = end
	}
	return b.r.ReadAt(p, off)
}

// TestSameBytesAgainStopsAtTheListedSize: a file grown past its listed size
// is read again only up to that size, so the bytes after it neither change
// the digest nor are asked for.
func TestSameBytesAgainStopsAtTheListedSize(t *testing.T) {
	b := []byte("header\nrecord\n")
	grown := &boundedReaderAt{r: bytes.NewReader(append(bytes.Clone(b), []byte("more bytes after the listing")...))}
	if err := sameBytesAgain(grown, int64(len(b)), digestOf(b)); err != nil {
		t.Fatalf("sameBytesAgain = %v, want nil", err)
	}
	if grown.furthest > int64(len(b)) {
		t.Fatalf("the second read asked for bytes up to %d, past the listed size %d", grown.furthest, len(b))
	}
}

// failingReaderAt fails every read with err; with withLast, it returns the
// bytes of b and gives err together with the last of them.
type failingReaderAt struct {
	b        []byte
	err      error
	withLast bool
}

func (f failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if !f.withLast {
		return 0, f.err
	}
	if off >= int64(len(f.b)) {
		return 0, f.err
	}
	n := copy(p, f.b[off:])
	if off+int64(n) == int64(len(f.b)) {
		return n, f.err
	}
	return n, nil
}

// TestASecondReadErrorIsRefused: a second read that fails, or that returns
// its last bytes together with an error other than the end of the file, is
// refused as a log that cannot be read, wrapping the cause; the last bytes
// returned together with the end of the file are accepted.
func TestASecondReadErrorIsRefused(t *testing.T) {
	b := []byte("header\nrecord\n")
	cause := errors.New("input/output error")
	for name, r := range map[string]io.ReaderAt{
		"fails":           failingReaderAt{b: b, err: cause},
		"with last bytes": failingReaderAt{b: b, err: cause, withLast: true},
	} {
		err := sameBytesAgain(r, int64(len(b)), digestOf(b))
		if err == nil || !strings.HasPrefix(err.Error(), "the log cannot be read: ") || !errors.Is(err, cause) {
			t.Errorf("%s: sameBytesAgain = %v, want the log cannot be read, wrapping %v", name, err, cause)
		}
	}
	if err := sameBytesAgain(failingReaderAt{b: b, err: io.EOF, withLast: true}, int64(len(b)), digestOf(b)); err != nil {
		t.Errorf("the last bytes with the end of the file: sameBytesAgain = %v, want nil", err)
	}
}
