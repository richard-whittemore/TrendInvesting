package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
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
	plantKey(t, path, `"envelope":{"id":"planted","id":`, at)
}

// plantKey rewrites the log at path so its first record's envelope opens
// with opening in place of its id key, modified at.
func plantKey(t *testing.T, path, opening string, at time.Time) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	planted := bytes.Replace(raw, []byte(`"envelope":{"id":`), []byte(opening), 1)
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

	n := &ntfyRecorder{}
	server := httptest.NewServer(http.HandlerFunc(n.handler))
	defer server.Close()
	state := filepath.Join(dir, "s.json")
	args := []string{"-journal", current, "-state", state, "-channel", "stdout,ntfy"}
	environment := env(map[string]string{"TI_NTFY_TOPIC": "topic", "TI_NTFY_SERVER": server.URL})
	now := func() time.Time { return t0.Add(time.Hour) }
	const title = "joint: a log in the engine's folder repeats a key"

	var out bytes.Buffer
	// The journal itself was read, so the run succeeds and its own alerts go.
	if err := run(args, environment, now, &out, server.Client()); err != nil {
		t.Fatalf("run = %v, want nil: the journal itself was read", err)
	}
	wantRepeatedKeyStop(t, out.String())
	if !strings.Contains(out.String(), "["+string(report.Urgent)+"] "+title) {
		t.Errorf("the alert is not urgent under its title:\n%s", out.String())
	}
	titles, _ := n.posted()
	if count(titles, title) != 1 || !anyContains(titles, "engine halted") {
		t.Errorf("ntfy took %v, want the repeat once beside the journal's own alerts", titles)
	}
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), string(kindLogRepeatsKey)+":joint:") {
		t.Errorf("the delivery state has no key for the repeat under its kind: %s", raw)
	}

	// The same state on the next firing is the same incident: nothing more is
	// sent for it (ADR 0019, "Alerting").
	if err := run(args, environment, now, &bytes.Buffer{}, server.Client()); err != nil {
		t.Fatalf("second run = %v, want nil", err)
	}
	if again, _ := n.posted(); count(again, title) != 1 {
		t.Errorf("the second firing sent the repeat again: %v", again)
	}
}

// plantRepeatedKeyInLastRecord rewrites the log at path so its last record's
// envelope states its id twice, past the opening groups the reporter reads,
// modified at.
func plantRepeatedKeyInLastRecord(t *testing.T, path string, at time.Time) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	marker := []byte(`"envelope":{"id":`)
	i := bytes.LastIndex(raw, marker)
	if i < 0 {
		t.Fatal("no envelope to plant a repeat in")
	}
	planted := append(append(bytes.Clone(raw[:i]), []byte(`"envelope":{"id":"planted","id":`)...), raw[i+len(marker):]...)
	if err := os.WriteFile(path, planted, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// The reporter's search of the folder reads only a log's opening groups (and
// a log read whole to break a tie of starts), so a repeat further into a
// neighbouring log raises no alert here; the engine's next start, which reads
// every log whole, refuses it for a person (docs/manual/alerts-and-dashboard.md,
// the row for this alert). This pins that stated limit.
func TestARepeatPastTheOpeningGroupsOfANeighbouringLogIsNotSeenByTheReporter(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	base := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	stray := filepath.Join(dir, "run0.log")
	writeChainedLog(t, stray, approvalNaming("", ""))
	plantRepeatedKeyInLastRecord(t, stray, base)
	if _, err := journal.RecoverLog(mustOpen(t, stray)); !errors.As(err, new(*journal.RepeatedKeyError)) {
		t.Fatalf("the planted log reads as %v, want the repeated-key refusal", err)
	}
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
	if err := run([]string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy"},
		fakeEnv, func() time.Time { return t0.Add(time.Hour) }, &out, fakeClient); err != nil {
		t.Fatalf("run = %v, want nil", err)
	}
	if strings.Contains(out.String(), "a log in the engine's folder repeats a key") {
		t.Errorf("the reporter saw a repeat past the opening groups, which the manual says it does not read:\n%s", out.String())
	}
}

// mustOpen opens path for reading, closed when the test ends.
func mustOpen(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}
