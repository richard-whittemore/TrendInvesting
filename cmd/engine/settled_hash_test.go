package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// A settled record that is gone from the inbox, or that the engine can no
// longer read, cannot be compared, so the run stops before anything in that
// scan is delivered (fail closed, ADR 0019), with a recovery worded for the
// case (docs/manual/operator.md, "When a settled record fails its check"): a
// missing record is already out of the inbox, so a copy renamed within it
// moves first and then its notes; an unreadable one gets its owner and mode
// back first, and the person compares its bytes with the recorded hash by
// hand, since nothing checks it again, and moves it, record first, unless it
// matches.
func TestASettledRecordGoneOrUnreadableStopsTheRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []string
		lose func(t *testing.T, path string)
	}{
		{"Removed", []string{"is missing", "now: missing", "the record is already out of the inbox",
			"if it was renamed within the inbox, move that file into", "then move its notes"}, func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}},
		{"Unreadable", append([]string{"cannot be re-read to check it", "now: unreadable",
			"give it back its owner and mode without changing its bytes (ti-operator:ti-trader, 0440)",
			"the run stops for a person", "nothing checks this record again", "do not wait for a later check",
			"sha256sum ", "compare it with the recorded hash above", "if it differs, or the file still cannot be read, follow the recovery below for it"},
			recoveryPhrases...), func(t *testing.T, path string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			if err := os.Chmod(path, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			on := operatorRecord(t, time.Date(2024, time.January, 2, 15, 0, 0, 0, time.UTC))
			later := operatorRecord(t, on.At.Add(time.Hour))
			d := startDeliveryRun(t, deliveryOptions(t))
			path := filepath.Join(d.inbox.dir, "a.json")
			writeFile(t, path, string(on.Encode()))
			d.exchange(t, "first", on.ID, "first")
			tc.lose(t, path)
			writeFile(t, filepath.Join(d.inbox.dir, "0.json"), string(later.Encode()))
			d.exchange(t, "next")
			err := d.guard.failure()
			requireText(t, err, "a.json", sha(string(on.Encode())), "never decoded or applied again",
				"Checking the switch", "Never move a note alone", "When a settled record fails its check")
			requireText(t, err, tc.want...)
			if err != nil && (strings.Contains(err.Error(), "next check") || strings.Contains(err.Error(), "still fails its check")) {
				t.Errorf("the refusal promises a later check of the record that this build never makes (fail closed, ADR 0019): %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "Do not move its notes") {
				t.Errorf("the refusal leaves the notes in place, so a half-done recovery would stop for good: %v", err)
			}
			d.checkNotes(t, "0.json", false)
		})
	}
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
