package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// recoveryPhrases are the steps every refusal from the settled-record check
// names, in this order (docs/manual/operator.md, "When a settled record
// fails its check"): the record leaves the inbox before its notes do, and
// a note never leaves alone.
var recoveryPhrases = []string{
	"move the record first",
	"Confirm the record is no longer in the inbox",
	"Only then move its notes",
	"Never move a note alone",
}

func sha(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// An unchanged settled record is hashed again at each scan of the run and
// passes: nothing is decoded, refused or delivered twice (ADR 0026, note of
// 2026-12-26).
func TestAnUnchangedSettledRecordIsNotAppliedAgain(t *testing.T) {
	on := operatorRecord(t, time.Date(2024, time.January, 2, 15, 0, 0, 0, time.UTC))
	d := startDeliveryRun(t, deliveryOptions(t))
	writeFile(t, filepath.Join(d.inbox.dir, "a.json"), string(on.Encode()))
	d.exchange(t, "first", on.ID, "first")
	d.exchange(t, "second", "second")
	d.exchange(t, "third", "third")
	d.checkNotes(t, "a.json", true)
}

// A settled record edited by hand stops the run before anything in that
// scan is delivered, naming the file, both hashes and the recovery; the
// edit is never decoded or applied (ADR 0026, note of 2026-12-26).
func TestASettledRecordEditedByHandStopsTheRun(t *testing.T) {
	on, off := switchPair(t)
	later := operatorRecord(t, on.At.Add(time.Hour))
	d := startDeliveryRun(t, deliveryOptions(t))
	path := filepath.Join(d.inbox.dir, "a.json")
	writeFile(t, path, string(on.Encode()))
	d.exchange(t, "first", on.ID, "first")
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(off.Encode()))
	writeFile(t, filepath.Join(d.inbox.dir, "0.json"), string(later.Encode()))
	d.exchange(t, "next")
	err := d.guard.failure()
	requireText(t, err, "a.json", "changed since it settled", sha(string(on.Encode())), sha(string(off.Encode())),
		"record it again with operator", "Checking the switch")
	requireText(t, err, recoveryPhrases...)
	d.checkNotes(t, "0.json", false)
	if strings.Contains(d.out.String(), "refused operator record a.json") {
		t.Error("the edited record was decoded and refused")
	}
}

// settledThenLost delivers a.json, lets lose change what stands at its
// name, writes a new record 0.json that sorts before it, and sends the next
// adapter input. It returns the stop, after checking the refusal names the
// file, its recorded hash and the notes rule, and that nothing in that scan
// was delivered (docs/manual/operator.md, "When a settled record fails its
// check").
func settledThenLost(t *testing.T, lose func(t *testing.T, d *deliveryRun, path string)) (*deliveryRun, error) {
	t.Helper()
	on := operatorRecord(t, time.Date(2024, time.January, 2, 15, 0, 0, 0, time.UTC))
	later := operatorRecord(t, on.At.Add(time.Hour))
	d := startDeliveryRun(t, deliveryOptions(t))
	path := filepath.Join(d.inbox.dir, "a.json")
	writeFile(t, path, string(on.Encode()))
	d.exchange(t, "first", on.ID, "first")
	lose(t, d, path)
	writeFile(t, filepath.Join(d.inbox.dir, "0.json"), string(later.Encode()))
	d.exchange(t, "next")
	err := d.guard.failure()
	requireText(t, err, "a.json", sha(string(on.Encode())), "never decoded or applied again",
		"Checking the switch", "Never move a note alone", "When a settled record fails its check")
	if err != nil && (strings.Contains(err.Error(), "next check") || strings.Contains(err.Error(), "still fails its check")) {
		t.Errorf("the refusal promises a later check of the record that this build never makes (fail closed, ADR 0019): %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "Do not move its notes") {
		t.Errorf("the refusal leaves the notes in place, so a half-done recovery would stop for good: %v", err)
	}
	d.checkNotes(t, "0.json", false)
	return d, err
}

// A settled record removed from the inbox, or renamed within it, cannot be
// compared, so the run stops before anything in that scan is delivered
// (fail closed, ADR 0019). The record is already out of the inbox, so the
// recovery moves a copy renamed within it first and then the notes; the
// renamed copy is never delivered (docs/manual/operator.md, "When a settled
// record fails its check").
func TestARemovedSettledRecordStopsTheRun(t *testing.T) {
	want := []string{"is missing (recorded " + "sha256:", "now: missing)", "the record is already out of the inbox",
		"if it was renamed within the inbox, move that file into", "then move its notes"}
	t.Run("Removed", func(t *testing.T) {
		_, err := settledThenLost(t, func(t *testing.T, _ *deliveryRun, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		})
		requireText(t, err, want...)
	})
	t.Run("RenamedWithinTheInbox", func(t *testing.T) {
		d, err := settledThenLost(t, func(t *testing.T, _ *deliveryRun, path string) {
			if err := os.Rename(path, filepath.Join(filepath.Dir(path), "b.json")); err != nil {
				t.Fatal(err)
			}
		})
		requireText(t, err, want...)
		d.checkNotes(t, "b.json", false)
	})
}

// A settled name that no longer holds a regular file (a symbolic link, even
// to identical bytes, a directory or a named pipe) stops the run without
// following the link or blocking on the pipe: the check opens the name with
// O_NOFOLLOW|O_NONBLOCK and refuses what Fstat does not call regular (ADR
// 0026, note of 2026-12-26; docs/manual/operator.md, "When a settled record
// fails its check").
func TestASettledRecordReplacedByALinkStopsTheRun(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		replace    func(t *testing.T, path string)
	}{
		{"SymlinkToIdenticalBytes", "a symbolic link", func(t *testing.T, path string) {
			raw, err := os.ReadFile(path) // #nosec G304 -- a test file.
			if err != nil {
				t.Fatal(err)
			}
			twin := filepath.Join(t.TempDir(), "twin.json")
			writeFile(t, twin, string(raw))
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(twin, path); err != nil {
				t.Fatal(err)
			}
		}},
		{"Directory", "a directory", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"NamedPipe", "a named pipe", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			on := operatorRecord(t, time.Date(2024, time.January, 2, 15, 0, 0, 0, time.UTC))
			d := startDeliveryRun(t, deliveryOptions(t))
			path := filepath.Join(d.inbox.dir, "a.json")
			writeFile(t, path, string(on.Encode()))
			d.exchange(t, "first", on.ID, "first")
			tc.replace(t, path)
			input := adapterInput(t, "next", uint64(len(inputIDs(d.recorder)))+1, flexHash)
			done := make(chan error, 1)
			go func() {
				_, err := d.decide(t.Context(), input)
				done <- err
			}()
			select {
			case decided := <-done:
				if decided == nil {
					t.Error("the adapter's input was answered past a settled name that is not a regular file")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the check blocked on the settled name instead of refusing it")
			}
			err := d.guard.failure()
			requireText(t, err, "a.json", "is no longer a regular file ("+tc.kind+")",
				"(recorded "+sha(string(on.Encode()))+", now: not hashed)",
				"the entry itself, not what it points to", "never decoded or applied again", "When a settled record fails its check")
			requireText(t, err, recoveryPhrases...)
		})
	}
}

// A settled record the engine can no longer open or read cannot be
// compared, so the run stops (fail closed, ADR 0019). Its owner and mode
// come back first; since nothing checks it again, the person compares its
// bytes with the recorded hash by hand and, if they differ or it still
// cannot be read, moves it, record first (docs/manual/operator.md, "When a
// settled record fails its check").
func TestAnUnreadableSettledRecordStopsTheRun(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	_, err := settledThenLost(t, func(t *testing.T, _ *deliveryRun, path string) {
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	})
	requireText(t, err, "cannot be re-read to check it (", "now: unreadable)",
		"give it back its owner and mode without changing its bytes (ti-operator:ti-trader, 0440)",
		"the run stops for a person", "nothing checks this record again", "do not wait for a later check",
		"sha256sum ", "compare it with the recorded hash above", "if it differs, or the file still cannot be read, follow the recovery below for it",
		"each that could not be re-read and, compared by hand, differs from its recorded hash or still cannot be read")
	requireText(t, err, recoveryPhrases...)
}

// With several settled records, the stop names exactly those that changed,
// in file-name order, and the others are not named (ADR 0026, note of
// 2026-12-26).
func TestSeveralSettledRecordsStopNamingOnlyTheEditedOnes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edited []string
	}{
		{"OneEdited", []string{"b.json"}},
		{"TwoEdited", []string{"a.json", "c.json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2024, time.January, 2, 15, 0, 0, 0, time.UTC)
			d := startDeliveryRun(t, deliveryOptions(t))
			files := []string{"a.json", "b.json", "c.json"}
			var ids []string
			for i, file := range files {
				r := operatorRecord(t, at.Add(time.Duration(i)*time.Minute))
				writeFile(t, filepath.Join(d.inbox.dir, file), string(r.Encode()))
				ids = append(ids, r.ID)
			}
			d.exchange(t, "first", append(ids, "first")...)
			for _, file := range tc.edited {
				path := filepath.Join(d.inbox.dir, file)
				if err := os.Chmod(path, 0o600); err != nil {
					t.Fatal(err)
				}
				writeFile(t, path, "not json")
			}
			d.exchange(t, "next")
			err := d.guard.failure()
			requireText(t, err, recoveryPhrases...)
			if err == nil {
				return
			}
			text := err.Error()
			last := -1
			for _, file := range files {
				at := strings.Index(text, "record "+file+" changed since it settled")
				edited := false
				for _, e := range tc.edited {
					edited = edited || e == file
				}
				switch {
				case edited && at < 0:
					t.Errorf("the stop does not name the edited %s: %v", file, err)
				case !edited && strings.Contains(text, file):
					t.Errorf("the stop names %s, which was not edited: %v", file, err)
				case edited && at < last:
					t.Errorf("%s is named out of file-name order: %v", file, err)
				}
				if at >= 0 {
					last = at
				}
			}
			requireText(t, err, sha("not json"))
		})
	}
}

// A record settled by a refusal (stated more than the clocks may differ
// ahead of now, so never recorded) and then edited by hand stops the run
// like a delivered one: the edit is never decoded, so an edited time is
// never delivered (ADR 0026, note of 2026-12-26).
func TestARecordRefusedThenEditedByHandStopsTheRun(t *testing.T) {
	ahead := operatorRecord(t, time.Now().UTC().Truncate(time.Second).Add(time.Hour))
	now := operatorRecord(t, time.Now().UTC().Truncate(time.Second).Add(-time.Hour))
	d := startDeliveryRun(t, deliveryOptions(t))
	path := filepath.Join(d.inbox.dir, "a.json")
	writeFile(t, path, string(ahead.Encode()))
	d.exchange(t, "first", "first")
	if _, err := os.Stat(noteFor(d.inbox.dir, "a.json", refusedSuffix)); err != nil {
		t.Fatalf("the record ahead of the clock was not refused: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(now.Encode()))
	d.exchange(t, "next")
	err := d.guard.failure()
	requireText(t, err, "a.json", "changed since it settled", sha(string(ahead.Encode())), sha(string(now.Encode())))
	requireText(t, err, recoveryPhrases...)
	if _, statErr := os.Stat(noteFor(d.inbox.dir, "a.json", deliveredSuffix)); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("the edited record was delivered: %v", statErr)
	}
}
