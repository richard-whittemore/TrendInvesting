package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// plantRepeat copies source to dir/name, modified at, with its first
// record's envelope stating its id twice: a nested repeat in a committed
// line.
func plantRepeat(t *testing.T, source, dir, name string, at time.Time) string {
	t.Helper()
	raw, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	planted := strings.Replace(string(raw), `"envelope":{"id":`, `"envelope":{"id":"planted","id":`, 1)
	if planted == string(raw) {
		t.Fatal("no envelope to plant a repeat in")
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(planted), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	return path
}

// wantStopForAPerson requires err to be the reader's repeated-key refusal,
// worded as a stop for a person that keeps the log in place: never the
// quarantine step of an unrecoverable log, or a read fault's set-aside step
// (docs/runbooks/durable-log.md, "A log that repeats a key").
func wantStopForAPerson(t *testing.T, err error, quarantine string) {
	t.Helper()
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) || repeated.Key != "id" {
		t.Fatalf("error = %v, want the repeated-key refusal naming id", err)
	}
	text := err.Error()
	for _, want := range []string{"stop for a person", "keep the log unchanged", "do not quarantine", "A log that repeats a key"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal does not say %q: %s", want, text)
		}
	}
	for _, never := range []string{"move ", quarantine, "An unrecoverable log", "could not be read"} {
		if strings.Contains(text, never) {
			t.Errorf("the refusal says %q: %s", never, text)
		}
	}
}

// A log that repeats a key, latest or superseded, stops every start for a
// person and is never set aside in the quarantine folder (ADR 0027, "How it
// is read").
func TestALogThatRepeatsAKeyIsNeverQuarantined(t *testing.T) {
	source := t.TempDir()
	full, _ := firstBoostRun(t, source)
	now := time.Now()
	for name, superseded := range map[string]bool{"latest": false, "superseded": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			plantRepeat(t, full.logPath, dir, "run-1.log", now)
			if superseded {
				committedPrefix(t, full.logPath, dir, "run-2.log", 2, now.Add(time.Hour))
			}
			_, _, err := readLogs(options{logPath: filepath.Join(dir, "run-3.log")})
			wantStopForAPerson(t, err, filepath.Join(dir, quarantineFolder))
			_, err = recoverLogFile(filepath.Join(dir, "run-1.log"))
			var repeated *journal.RepeatedKeyError
			var unrecoverable *unrecoverableLogError
			if !errors.As(err, &repeated) || repeated.Key != "id" || errors.As(err, &unrecoverable) {
				t.Errorf("recoverLogFile = %v, want the repeated-key refusal naming id, not an unrecoverable log", err)
			}
		})
	}
}

// Both starts read every log first, so a nested repeat in the latest run's
// log stops a resume and an approved fresh start alike, before a log is
// created.
func TestResumeAndFreshStartStopOnANestedRepeat(t *testing.T) {
	source := t.TempDir()
	full, fullLog := firstBoostRun(t, source)
	latch, _ := lastLatch(t, fullLog.Entries)
	dir := t.TempDir()
	planted := plantRepeat(t, full.logPath, dir, "run-1.log", time.Now())

	fresh := boostOptions(t, dir)
	fresh.logPath, fresh.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	fresh.approvalPath = writeApproval(t, dir, "run-1.log", fullLog.FinalRecordHash, latch)
	startRefused(t, fresh, filepath.Join(dir, quarantineFolder))

	resumed := boostOptions(t, dir)
	resumed.logPath, resumed.outPath = filepath.Join(dir, "run-2.log"), filepath.Join(dir, "run-2.journal")
	resumed.resumePath = planted
	startRefused(t, resumed, filepath.Join(dir, quarantineFolder))
}

// startRefused runs opts, bounded, and requires the repeated-key stop for a
// person, with no durable log left behind.
func startRefused(t *testing.T, opts options, quarantine string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err := run(ctx, opts, io.Discard)
	cancel()
	wantStopForAPerson(t, err, quarantine)
	if _, statErr := os.Stat(opts.logPath); !os.IsNotExist(statErr) {
		t.Error("the refused run left a durable log behind")
	}
}

// A log holding one key outside ASCII is refused by the same stop for a
// person, worded as that key rather than as a repeat (ADR 0027, "How it is
// read"; docs/runbooks/durable-log.md, "A log that repeats a key").
func TestALogWithAKeyOutsideASCIIIsWordedSo(t *testing.T) {
	source := t.TempDir()
	full, _ := firstBoostRun(t, source)
	raw, err := os.ReadFile(full.logPath)
	if err != nil {
		t.Fatal(err)
	}
	planted := strings.Replace(string(raw), `"envelope":{"id":`, "\"envelope\":{\"\u212A\":1,\"id\":", 1)
	if planted == string(raw) {
		t.Fatal("no envelope to plant a key in")
	}
	path := filepath.Join(t.TempDir(), "run-1.log")
	if err := os.WriteFile(path, []byte(planted), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = recoverLogFile(path)
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) || !repeated.NonASCII {
		t.Fatalf("recoverLogFile = %v, want a key outside ASCII refused", err)
	}
	if want := "engine: " + path + " states a key outside ASCII: "; !strings.HasPrefix(err.Error(), want) {
		t.Errorf("recoverLogFile = %q, want it to begin %q", err, want)
	}
}
