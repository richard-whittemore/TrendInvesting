package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
)

// candidateBuild is the build the shadow replay runs as: not the build that
// recorded the logs, so every test also shows a build's name alone is never
// a difference (ADR 0016: the strategy version names the build).
const candidateBuild = "candidate-build"

// boostDryRunLog records a synthetic Boost run of 30 sessions with the real
// engine and returns its durable log.
func boostDryRunLog(t *testing.T) string {
	t.Helper()
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 30)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// boostPaperLog records a synthetic Boost paper run of 30 sessions for a
// paper account ID, started with the owner's approval as its second input,
// and returns its durable log.
func boostPaperLog(t *testing.T, account string) string {
	t.Helper()
	dir := t.TempDir()
	opts := boostOptions(t, dir)
	opts.mode, opts.configPath = modePaper, writeBoostConfiguration(t, dir, modePaper, account)
	opts.approvalPath = writeFirstRunApproval(t, account)
	stop := startEngine(t, opts)
	cfg := boostConfiguration(t, opts.configPath)
	feed := newBoostFeed(t, opts.socketPath, cfg, "test-build", approvalSequence+1)
	feed.sessions(0, 30)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// momentumDryRunLog records the synthetic IRA month with the real engine
// and returns its durable log.
func momentumDryRunLog(t *testing.T) string {
	t.Helper()
	opts := momentumOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newMomentumFeed(t, opts.socketPath, boostConfiguration(t, momentumConfigPath), "test-build", 2)
	for _, in := range readMonth(t, momentumMonthPath) {
		feed.send(in)
	}
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// shadowReplayOf runs `engine shadow-replay` as the candidate build and
// returns its report and error.
func shadowReplayOf(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := parseAndRunWithBuild(context.Background(), append([]string{"shadow-replay"}, args...), &out, candidateBuild)
	return out.String(), err
}

// changeFirstDecision makes the candidate decide the first record of
// eventType differently: its outcome is flipped, a deliberate change of
// decision the replay must name.
func changeFirstDecision(t *testing.T, eventType string) {
	t.Helper()
	original := shadowCandidate
	t.Cleanup(func() { shadowCandidate = original })
	shadowCandidate = func(c composition) replay.Handler {
		handler, changed := original(c), false
		return replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := handler.Apply(ctx, in)
			for i := range out {
				if changed || out[i].Type != eventType {
					continue
				}
				var payload map[string]any
				if decodeErr := json.Unmarshal(out[i].Payload, &payload); decodeErr != nil {
					t.Fatal(decodeErr)
				}
				payload["outcome"] = "changed-by-the-test"
				raw, encodeErr := json.Marshal(payload)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				out[i].Payload, out[i].PayloadHash = raw, event.HashPayload(raw)
				changed = true
			}
			return out, err
		})
	}
}

// firstRecordOf is the position in the log, from 1, of the first record of
// eventType, and the session of the input that caused it.
func firstRecordOf(t *testing.T, path, eventType string) (record int, session string) {
	t.Helper()
	recovery := recoverFile(t, path)
	for i, e := range recovery.Entries {
		if e.Kind == journal.KindInput {
			session = shadow.SessionOf(e.Envelope.EventTime)
			continue
		}
		if e.Envelope.Type == eventType {
			return i + 1, session
		}
	}
	t.Fatalf("%s records no %s", path, eventType)
	return 0, ""
}

// TestAnIdenticalBuildMatchesTheSyntheticBoostAndMomentumLogs: the current
// build, re-deciding the synthetic Boost and Momentum runs the engine
// recorded, matches every record exactly, though it names another build.
func TestAnIdenticalBuildMatchesTheSyntheticBoostAndMomentumLogs(t *testing.T) {
	report, err := shadowReplayOf(t, boostDryRunLog(t), momentumDryRunLog(t))
	if err != nil {
		t.Fatalf("shadow-replay = %v\n%s", err, report)
	}
	for _, want := range []string{
		"boost, account joint, dry-run", "momentum, account trad-ira, dry-run",
		"over 30 session(s), 2024-01-02 to ", "re-decided by boost/", "+" + candidateBuild,
		"PASS: every decision of",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report does not state %q:\n%s", want, report)
		}
	}
	t.Log(report)
	if strings.Contains(report, "difference") {
		t.Errorf("the report names a difference:\n%s", report)
	}
}

// TestAChangedDecisionFailsAndNamesItsRecord: a candidate deciding one
// record differently fails, and the report names the account, the session
// and the record, and what differs in it.
func TestAChangedDecisionFailsAndNamesItsRecord(t *testing.T) {
	log := boostDryRunLog(t)
	record, session := firstRecordOf(t, log, event.TargetsDecidedEventType)
	changeFirstDecision(t, event.TargetsDecidedEventType)
	report, err := shadowReplayOf(t, log)
	if err == nil {
		t.Fatalf("a changed decision passed:\n%s", report)
	}
	for _, want := range []string{
		"difference: account joint, session " + session + ", record " + strconv.Itoa(record) + " (" + event.TargetsDecidedEventType,
		`payload.outcome: recorded`, `candidate "changed-by-the-test"`, "FAIL: 1 undeclared difference(s)",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report does not state %q:\n%s", want, report)
		}
	}
}

// writeDeclarations writes a declarations file and the ADR it cites into a
// candidate tree, and returns the tree and the file.
func writeDeclarations(t *testing.T, declarations string) (repo, path string) {
	t.Helper()
	repo = t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "docs", "adr"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "adr", "0026-test.md"), []byte("# A test decision\n\n## The change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(repo, "expected.json")
	if err := os.WriteFile(path, []byte(declarations), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo, path
}

// TestADeclaredDifferencePassesWithItsDeclarationShown: the same change,
// declared in advance with the ADR section deciding it, passes, and the
// report shows the declaration beside the difference.
func TestADeclaredDifferencePassesWithItsDeclarationShown(t *testing.T) {
	log := boostDryRunLog(t)
	_, session := firstRecordOf(t, log, event.TargetsDecidedEventType)
	changeFirstDecision(t, event.TargetsDecidedEventType)
	repo, expected := writeDeclarations(t, `{"declarations":[{"reference":"docs/adr/0026-test.md#the-change","reason":"the test changes the first decision's outcome",`+
		`"strategy":"boost","record_type":"`+event.TargetsDecidedEventType+`","kind":"changed","session":"`+session+`"}]}`)
	report, err := shadowReplayOf(t, "-expected", expected, "-repo", repo, log)
	if err != nil {
		t.Fatalf("a declared difference failed: %v\n%s", err, report)
	}
	for _, want := range []string{
		"declared difference: account joint, session " + session, "declared in docs/adr/0026-test.md#the-change: the test changes the first decision's outcome",
		"PASS: every decision of 30 session(s) in 1 log(s) matched production's, but for 1 declared difference(s)",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report does not state %q:\n%s", want, report)
		}
	}

	// A declaration for another session covers nothing: the difference
	// fails the replay, and the unused declaration is listed.
	repo, expected = writeDeclarations(t, `{"declarations":[{"reference":"docs/adr/0026-test.md#the-change","reason":"another session",`+
		`"strategy":"boost","record_type":"`+event.TargetsDecidedEventType+`","kind":"changed","session":"1999-01-04"}]}`)
	report, err = shadowReplayOf(t, "-expected", expected, "-repo", repo, log)
	if err == nil || !strings.Contains(report, "declared but not seen: boost") || !strings.Contains(report, "FAIL: 1 undeclared") {
		t.Fatalf("a declaration for another session covered the difference: %v\n%s", err, report)
	}
}

// TestADeclarationMustCiteAnExistingSection: a declaration citing a file the
// candidate tree does not hold, or a malformed declarations file, stops the
// replay before any log is read.
func TestADeclarationMustCiteAnExistingSection(t *testing.T) {
	for name, declarations := range map[string]string{
		"missing file":    `{"declarations":[{"reference":"docs/adr/0099-absent.md#x","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]}`,
		"missing section": `{"declarations":[{"reference":"docs/adr/0026-test.md#does-not-exist","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]}`,
		"malformed":       `{"declarations":[{"reference":"docs/adr/0026-test.md","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]}`,
		"climbs out":      `{"declarations":[{"reference":"docs/adr/../adr/0026-test.md#the-change","reason":"r","strategy":"boost","record_type":"t","kind":"changed"}]}`,
	} {
		repo, expected := writeDeclarations(t, declarations)
		report, err := shadowReplayOf(t, "-expected", expected, "-repo", repo, filepath.Join(repo, "absent.log"))
		if err == nil || !strings.Contains(err.Error(), "declaration") || strings.Contains(report, "PASS") {
			t.Errorf("%s: shadow-replay = %v\n%s, want the declaration refused", name, err, report)
		}
	}
	if _, err := shadowReplayOf(t, "-expected", filepath.Join(t.TempDir(), "absent.json"), "x.log"); err == nil {
		t.Error("a missing declarations file was read as none")
	}
}

// TestAMissingOrDamagedLogFailsClosed: a log that is missing, empty, cut
// short or whose hash chain is broken fails the replay, and is never read
// as a log with no sessions; so does naming nothing, or a folder holding no
// log.
func TestAMissingOrDamagedLogFailsClosed(t *testing.T) {
	log := boostDryRunLog(t)
	good, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, content []byte) string {
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	broken := bytes.Replace(good, []byte(`"source":"test-adapter"`), []byte(`"source":"test-adaptor"`), 1)
	if bytes.Equal(broken, good) {
		t.Fatal("the fixture log holds no adapter input to alter")
	}
	for name, tc := range map[string]struct {
		path, want string
	}{
		"missing":         {filepath.Join(t.TempDir(), "absent.log"), "cannot be replayed"},
		"empty":           {write("empty.log", nil), "cannot be replayed"},
		"header cut":      {write("header.log", good[:40]), "cannot be replayed"},
		"chain broken":    {write("broken.log", broken), "damaged"},
		"folder, no logs": {t.TempDir(), "holds no durable log"},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := shadowReplayOf(t, tc.path)
			if err == nil || !strings.Contains(report, tc.want) || !strings.Contains(report, "FAIL") || strings.Contains(report, "PASS") {
				t.Fatalf("shadow-replay = %v, want a failure saying %q:\n%s", err, tc.want, report)
			}
		})
	}
	// A log cut short mid-record, as a crash or a copy taken while the
	// engine runs leaves it, is replayed up to its last commit, as a resume
	// trusts it (ADR 0027), and the torn tail left out is stated.
	report, err := shadowReplayOf(t, write("cut.log", good[:len(good)-25]))
	if err != nil || !strings.Contains(report, "left out a torn tail of") || !strings.Contains(report, "PASS") {
		t.Fatalf("a log with a torn tail: %v\n%s", err, report)
	}
	// A good log beside a damaged one still fails the whole replay.
	report, err = shadowReplayOf(t, log, write("broken.log", broken))
	if err == nil || !strings.Contains(report, "FAIL") {
		t.Fatalf("a damaged log beside a good one passed:\n%s", report)
	}
	if _, err := shadowReplayOf(t); err == nil {
		t.Fatal("a replay of no log passed")
	}
	// A folder is read for its logs.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "run-1.log"), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if report, err := shadowReplayOf(t, dir); err != nil || !strings.Contains(report, "run-1.log") {
		t.Fatalf("a folder of one good log: %v\n%s", err, report)
	}
}

// TestTheReplayNeverPrintsAnAccountID: a paper run's log names its paper
// account, and nothing the replay prints or returns does, a difference in
// that account's records included; the approval the run started with is
// re-applied as the engine applied it.
func TestTheReplayNeverPrintsAnAccountID(t *testing.T) {
	const account = "DU1234567"
	log := boostPaperLog(t, account)
	report, err := shadowReplayOf(t, log)
	if err != nil {
		t.Fatalf("the paper run did not match itself: %v\n%s", err, report)
	}
	// A mistyped flag naming the account is masked too.
	report, err = shadowReplayOf(t, "-"+account, log)
	if err == nil || strings.Contains(report, account) || strings.Contains(err.Error(), account) {
		t.Fatalf("a mistyped flag printed the account ID: %v\n%s", err, report)
	}
	changeFirstDecision(t, event.OrderReleasedEventType)
	report, err = shadowReplayOf(t, log)
	if err == nil {
		t.Fatalf("a changed release passed:\n%s", report)
	}
	t.Log(report, err)
	if strings.Contains(report, account) || strings.Contains(err.Error(), account) {
		t.Fatalf("the replay printed the account ID:\n%s\n%v", report, err)
	}
	if !strings.Contains(report, "account <account …67>, paper") || !strings.Contains(report, "difference: account <account …67>") {
		t.Fatalf("the report does not name the masked account:\n%s", report)
	}
}

// TestALogOfAnotherStrategyOrConfigurationIsRefused: a log that does not
// open with a target-weight configuration is not a run the replay can
// re-decide, and fails.
func TestALogOfAnotherStrategyOrConfigurationIsRefused(t *testing.T) {
	recovery := recoverFile(t, boostDryRunLog(t))
	// The log re-written from its second group: it opens with an adapter
	// input, under a valid chain.
	path := filepath.Join(t.TempDir(), "headless.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := journal.CreateLog(file, recovery.Header)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Append([]journal.Entry{recovery.Entries[1]}); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	report, err := shadowReplayOf(t, path)
	if err == nil || !strings.Contains(report, "does not open with a target-weight configuration") {
		t.Fatalf("shadow-replay = %v\n%s", err, report)
	}
}
