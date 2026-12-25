package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// plantRepeatedKey rewrites the log at path so its first record's envelope
// states its id twice, a nested repeat in a committed line, modified at.
func plantRepeatedKey(t *testing.T, path string, at time.Time) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	planted := bytes.Replace(raw, []byte(`"envelope":{"id":`), []byte(`"envelope":{"id":"planted","id":`), 1)
	if bytes.Equal(planted, raw) {
		t.Fatal("no envelope to plant a repeat in")
	}
	if err := os.WriteFile(path, planted, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// wantRepeatedKeyStop requires text to name the reader's repeated-key
// refusal as a stop for a person, and never to advise resuming over the log
// or setting it aside (docs/runbooks/durable-log.md, "A log that repeats a
// key").
func wantRepeatedKeyStop(t *testing.T, text string) {
	t.Helper()
	for _, want := range []string{"twice in one object", "stop for a person", "do not quarantine"} {
		if !strings.Contains(text, want) {
			t.Errorf("the output does not say %q:\n%s", want, text)
		}
	}
	wantNoSetAsideAdvice(t, text)
}

// wantNoSetAsideAdvice requires text never to advise -resume, a move into
// quarantine or a restore over the log.
func wantNoSetAsideAdvice(t *testing.T, text string) {
	t.Helper()
	for _, never := range []string{"-resume", "move it", "into quarantine", "Restore the named"} {
		if strings.Contains(text, never) {
			t.Errorf("the output says %q:\n%s", never, text)
		}
	}
}

// A journal that repeats a key is refused whole, and the refusal reaches the
// alert channels naming the repeat; the issue's evidence section, read with
// report.Load, shows none of the journal and advises nothing over it.
func TestAJournalThatRepeatsAKeyIsRefusedByNameAndItsEvidenceWithheld(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	current := filepath.Join(dir, "run1.log")
	writeChainedLog(t, current, approvalNaming("", ""))
	plantRepeatedKey(t, current, time.Now())

	var out bytes.Buffer
	err := run([]string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy"},
		fakeEnv, func() time.Time { return t0.Add(time.Hour) }, &out, fakeClient)
	var repeated *journal.RepeatedKeyError
	if !errors.As(err, &repeated) {
		t.Fatalf("run = %v, want the repeated-key refusal", err)
	}
	// The reporter's own read names the repeat, withholding the key.
	if text := out.String(); !strings.Contains(text, "states a key twice") {
		t.Errorf("the refused-journal alert does not name the repeat:\n%s", text)
	}
	wantNoSetAsideAdvice(t, out.String())

	evidence := issueEvidence(current, report.NewRedactor(nil))
	if !strings.Contains(evidence, "none of it is shown") {
		t.Errorf("the issue evidence shows a journal that repeats a key: %s", evidence)
	}
	wantNoSetAsideAdvice(t, evidence)
}

// A log beside the current run that repeats a key stops the next start of
// the engine (it reads every log), so the reporter's search of the folder
// for the current run must not swallow that refusal: it reaches the alert
// channels naming the repeat, and advises nothing over the log.
func TestALogBesideTheCurrentRunThatRepeatsAKeyIsNotSwallowed(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	base := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	stray := filepath.Join(dir, "run0.log")
	writeChainedLog(t, stray, approvalNaming("", ""))
	plantRepeatedKey(t, stray, base)
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	for i, path := range []string{first, current} {
		at := base.Add(time.Duration(i+1) * time.Hour)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}

	var out bytes.Buffer
	_ = run([]string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy"},
		fakeEnv, func() time.Time { return t0.Add(time.Hour) }, &out, fakeClient)
	wantRepeatedKeyStop(t, out.String())
}
