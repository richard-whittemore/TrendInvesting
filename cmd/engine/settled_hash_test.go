package main

import (
	"crypto/sha256"
	"encoding/hex"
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

// An unchanged settled record is hashed again at each scan and passes:
// nothing is decoded, refused or delivered twice (ADR 0026, note of
// 2026-12-26).
func TestAnUnchangedSettledRecordIsNotReadAgain(t *testing.T) {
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
