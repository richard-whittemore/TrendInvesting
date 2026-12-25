package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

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
	// The strict verdict check takes this declared-difference PASS too
	// (docs/manual/shadow-replay.md, "In the release and nightly on main").
	verdictCheckAccepts(t, report)

	// A declaration for another session covers nothing: the difference
	// fails the replay, and the unused declaration is listed.
	repo, expected = writeDeclarations(t, `{"declarations":[{"reference":"docs/adr/0026-test.md#the-change","reason":"another session",`+
		`"strategy":"boost","record_type":"`+event.TargetsDecidedEventType+`","kind":"changed","session":"1999-01-04"}]}`)
	report, err = shadowReplayOf(t, "-expected", expected, "-repo", repo, log)
	if err == nil || !strings.Contains(report, "declared but not seen: boost") || !strings.Contains(report, "FAIL: 1 undeclared") {
		t.Fatalf("a declaration for another session covered the difference: %v\n%s", err, report)
	}
}

// TestAnExactDeclarationCoversOneDifferenceAcrossTheLogs: two logs holding
// the same run differ from the candidate at the same session and record ID.
// One declaration naming that session and record covers exactly one of the
// two, so the replay fails; listed twice, once per log, it passes
// (docs/manual/shadow-replay.md, "Declaring an expected difference").
func TestAnExactDeclarationCoversOneDifferenceAcrossTheLogs(t *testing.T) {
	log := boostDryRunLog(t)
	record, session := firstRecordOf(t, log, event.TargetsDecidedEventType)
	recordID := recoverFile(t, log).Entries[record-1].Envelope.ID
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"run-1.log", "run-2.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	changeFirstDecision(t, event.TargetsDecidedEventType)
	entry := `{"reference":"docs/manual/shadow-replay.md#declaring-an-expected-difference","reason":"the test changes the first decision's outcome",` +
		`"strategy":"boost","record_type":"` + event.TargetsDecidedEventType + `","kind":"changed","session":"` + session + `","record_id":"` + recordID + `"}`
	expected := filepath.Join(t.TempDir(), "expected.json")
	declare := func(entries ...string) {
		t.Helper()
		if err := os.WriteFile(expected, []byte(`{"declarations":[`+strings.Join(entries, ",")+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	declare(entry)
	report, err := shadowReplayOf(t, "-expected", expected, "-repo", filepath.Join("..", ".."), dir)
	if err == nil || !strings.Contains(report, "FAIL: 1 undeclared difference(s)") {
		t.Fatalf("one exact declaration covered the same record in two logs: %v\n%s", err, report)
	}

	declare(entry, entry)
	report, err = shadowReplayOf(t, "-expected", expected, "-repo", filepath.Join("..", ".."), dir)
	if err != nil || !strings.Contains(report, "but for 2 declared difference(s)") {
		t.Fatalf("an exact declaration listed once per log did not cover both: %v\n%s", err, report)
	}

	// Bound to its log by base name, an entry covers that log's difference
	// alone: two entries naming the same log leave the other log's
	// difference undeclared and one entry unused, and one entry per log
	// passes.
	bound := func(log string) string {
		return strings.TrimSuffix(entry, "}") + `,"log":"` + log + `"}`
	}
	declare(bound("run-1.log"), bound("run-1.log"))
	report, err = shadowReplayOf(t, "-expected", expected, "-repo", filepath.Join("..", ".."), dir)
	if err == nil || !strings.Contains(report, "FAIL: 1 undeclared difference(s)") || !strings.Contains(report, "declared but not seen: boost") {
		t.Fatalf("a declaration naming run-1.log covered the same record in run-2.log: %v\n%s", err, report)
	}
	declare(bound("run-2.log"), bound("run-1.log"))
	report, err = shadowReplayOf(t, "-expected", expected, "-repo", filepath.Join("..", ".."), dir)
	if err != nil || !strings.Contains(report, "but for 2 declared difference(s)") {
		t.Fatalf("one declaration naming each log did not cover both: %v\n%s", err, report)
	}
}

// A declaration naming a log is bound by the log's base name, so a replay
// holding two logs of that name, copies in different folders or the same
// log named twice, is refused rather than let the entry cover both (fail
// closed, AGENTS.md; docs/manual/shadow-replay.md, "Declaring an expected
// difference").
func TestADeclarationNamingALogSharedByTwoReplayedLogsIsRefused(t *testing.T) {
	log := boostDryRunLog(t)
	record, session := firstRecordOf(t, log, event.TargetsDecidedEventType)
	recordID := recoverFile(t, log).Entries[record-1].Envelope.ID
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	var folders []string
	for _, folder := range []string{"server-a", "server-b"} {
		dir := filepath.Join(root, folder)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "run.log"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		folders = append(folders, dir)
	}
	changeFirstDecision(t, event.TargetsDecidedEventType)
	entry := `{"reference":"docs/manual/shadow-replay.md#declaring-an-expected-difference","reason":"the test changes the first decision's outcome",` +
		`"strategy":"boost","record_type":"` + event.TargetsDecidedEventType + `","kind":"changed","session":"` + session + `","record_id":"` + recordID + `"`
	expected := filepath.Join(t.TempDir(), "expected.json")
	declare := func(entries ...string) {
		t.Helper()
		if err := os.WriteFile(expected, []byte(`{"declarations":[`+strings.Join(entries, ",")+`]}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	declare(entry+`,"log":"run.log"}`, entry+`,"log":"run.log"}`)
	report, err := shadowReplayOf(t, append([]string{"-expected", expected, "-repo", filepath.Join("..", "..")}, folders...)...)
	if err == nil || !strings.Contains(err.Error(), `2 of the logs given have the base name "run.log"`) {
		t.Fatalf("a declaration naming a log two replayed logs share was not refused: %v\n%s", err, report)
	}
	same := filepath.Join(folders[0], "run.log")
	report, err = shadowReplayOf(t, "-expected", expected, "-repo", filepath.Join("..", ".."), folders[0], same)
	if err == nil || !strings.Contains(err.Error(), `2 of the logs given have the base name "run.log"`) || !strings.Contains(err.Error(), "named twice") {
		t.Fatalf("a declaration naming a log given twice was not refused as named twice: %v\n%s", err, report)
	}

	// Entries naming no log are not bound, so the same folders replay.
	declare(entry+`}`, entry+`}`)
	report, err = shadowReplayOf(t, append([]string{"-expected", expected, "-repo", filepath.Join("..", "..")}, folders...)...)
	if err != nil || !strings.Contains(report, "but for 2 declared difference(s)") {
		t.Fatalf("unbound entries over same-named logs did not cover both: %v\n%s", err, report)
	}
}

// An older log with a refused input must leave the exact declaration for
// the current log (docs/manual/shadow-replay.md, "Logs recorded under older rules").
func TestShadowOlderRefusalConsumesNoDeclaration(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	older := rewriteLog(t, "older.log", recovery, underRules(t, recovery.Header, "1.20.0"), nil, nil)
	changeShadowCompositionForLog(t, older, func(c *composition) {
		handler := c.handler
		c.handler = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
			out, err := handler.Apply(ctx, in)
			if in.ID == "mark:0" && err == nil {
				return out, errors.New("stale")
			}
			return out, err
		})
	})
	changeFirstDecision(t, event.TargetsDecidedEventType)
	record, session := firstRecordOf(t, current, event.TargetsDecidedEventType)
	id := recovery.Entries[record-1].Envelope.ID
	repo, expected := writeDeclarations(t, `{"declarations":[{"reference":"docs/adr/0026-test.md#the-change","reason":"the first decision changes",`+
		`"strategy":"boost","record_type":"`+event.TargetsDecidedEventType+`","kind":"changed","session":"`+session+`","record_id":"`+id+`"}]}`)
	report, err := shadowReplayOf(t, "-expected", expected, "-repo", repo, older, current)
	gating, reported, found := strings.Cut(report, "Logs recorded under older rules")
	if err != nil || !found || !strings.Contains(gating, "declared difference: account joint") ||
		!strings.Contains(reported, `("market.mark.recorded" "mark:0"): "stale"`) ||
		!strings.Contains(reported, "\n  reported difference: account joint") || strings.Contains(reported, "declared in ") {
		t.Fatalf("want the older refusal and difference reported, and only the current difference declared: %v\n%s", err, report)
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
	// A .log link in a folder, its target gone or not, is refused as a link
	// before it is opened (the shadow-replay manual, "Running it").
	dangling := func() string {
		dir := t.TempDir()
		if err := os.Symlink(filepath.Join(dir, "gone"), filepath.Join(dir, "run.log")); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	broken := bytes.Replace(good, []byte(`"source":"ibkr"`), []byte(`"source":"ibkq"`), 1)
	if bytes.Equal(broken, good) {
		t.Fatal("the fixture log holds no adapter input to alter")
	}
	for name, tc := range map[string]struct {
		path, want string
		missing    bool
	}{
		"missing":               {filepath.Join(t.TempDir(), "absent.log"), "cannot be replayed", true},
		"empty":                 {write("empty.log", nil), "cannot be replayed", false},
		"header cut":            {write("header.log", good[:40]), "cannot be replayed", false},
		"chain broken":          {write("broken.log", broken), "damaged", false},
		"folder, no logs":       {t.TempDir(), "holds no durable log", true},
		"folder, dangling link": {dangling(), "is a symbolic link", false},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := shadowReplayOf(t, tc.path)
			if err == nil || !strings.Contains(report, tc.want) || !strings.Contains(report, "FAIL") || strings.Contains(report, "PASS") {
				t.Fatalf("shadow-replay = %v, want a failure saying %q:\n%s", err, tc.want, report)
			}
			if strings.Contains(report, "Copy the complete running logs and re-run.") != tc.missing {
				t.Errorf("want advice to copy running logs only for missing logs:\n%s", report)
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
// open with the configuration input of a strategy in the registry is not a
// run the replay can re-decide, and fails, naming the configuration input
// types the registry accepts.
func TestALogOfAnotherStrategyOrConfigurationIsRefused(t *testing.T) {
	path := headlessLog(t)
	report, err := shadowReplayOf(t, path)
	if err == nil || !strings.Contains(report, "does not open with a live strategy's configuration input ("+event.TargetWeightConfigurationEventType+")") {
		t.Fatalf("shadow-replay = %v\n%s", err, report)
	}
}

// TestTheOpeningInputRefusalNamesEveryRegistryConfigurationType: the
// refusal of a log that opens with no live strategy's configuration input
// lists the configuration input types and the ids of the registry the build
// holds, so a strategy added to the registry is named in it (ADR 0029,
// point 2; docs/development.md, "Adding a strategy").
func TestTheOpeningInputRefusalNamesEveryRegistryConfigurationType(t *testing.T) {
	path := headlessLog(t)
	original := liveStrategies
	t.Cleanup(func() { liveStrategies = original })
	liveStrategies = append(append([]liveStrategy(nil), original...), liveStrategy{id: "test-other", configurationType: "test.other.configuration"})
	report, err := shadowReplayOf(t, path)
	want := "does not open with a live strategy's configuration input (" + event.TargetWeightConfigurationEventType + " or test.other.configuration), so it is not a run of boost or momentum or test-other"
	if err == nil || !strings.Contains(report, want) {
		t.Fatalf("shadow-replay = %v\n%s\nwant it to contain %q", err, report, want)
	}
}

// headlessLog re-writes a synthetic Boost log from its second group, so it
// opens with an adapter input under a valid chain, and returns its path.
func headlessLog(t *testing.T) string {
	t.Helper()
	recovery := recoverFile(t, boostDryRunLog(t))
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
	return path
}

// rewriteLog writes the committed groups of recovery, each passed through
// change when it is set, into a new durable log under header, its record
// hash chain computed afresh, and returns its path. A nil keep keeps every
// group; otherwise only the groups it keeps (by position, from 0).
func rewriteLog(t *testing.T, name string, recovery journal.Recovery, header journal.LogHeader, keep func(int) bool, change func([]journal.Entry)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	writer, err := journal.CreateLog(file, header)
	if err != nil {
		t.Fatal(err)
	}
	var groups [][]journal.Entry
	for _, e := range recovery.Entries {
		// A synthetic run under older rules carries them throughout (ADR 0016).
		if header.StrategyVersion != recovery.Header.StrategyVersion {
			e.Envelope.StrategyVersion = header.StrategyVersion
		}
		if e.Kind == journal.KindInput {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], e)
	}
	for i, g := range groups {
		if keep != nil && !keep(i) {
			continue
		}
		if change != nil {
			change(g)
		}
		if err := writer.Append(g); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// underRules is header naming rules instead of the rules it records.
func underRules(t *testing.T, header journal.LogHeader, rules string) journal.LogHeader {
	t.Helper()
	strategy, _, build, err := event.DecomposeStrategyVersion(header.StrategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	header.StrategyVersion = event.ComposeStrategyVersion(strategy, rules, build)
	return header
}

// changeRecordedDecision alters the outcome of the first decision of
// eventType in a group, as a log recorded under other rules holds it.
func changeRecordedDecision(t *testing.T, eventType string) func([]journal.Entry) {
	return changeRecordedOutcome(t, eventType, "decided-under-older-rules")
}

// changeRecordedOutcome is changeRecordedDecision with the outcome given.
func changeRecordedOutcome(t *testing.T, eventType, outcome string) func([]journal.Entry) {
	changed := false
	return func(g []journal.Entry) {
		for i := range g {
			if changed || g[i].Kind != journal.KindDecision || g[i].Envelope.Type != eventType {
				continue
			}
			var payload map[string]any
			if err := json.Unmarshal(g[i].Envelope.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			payload["outcome"] = outcome
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			g[i].Envelope.Payload, g[i].Envelope.PayloadHash = raw, event.HashPayload(raw)
			changed = true
		}
	}
}

// TestALogUnderOlderRulesIsReportedAndDoesNotFail: a log whose header
// records an older rules version than the newest any copied log of its
// strategy records is replayed, its differences reported in their own
// section with its rules version, and they do not fail the replay; the
// same log alone is its strategy's newest, and fails.
func TestALogUnderOlderRulesIsReportedAndDoesNotFail(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	older := rewriteLog(t, "older.log", recovery, underRules(t, recovery.Header, "1.20.0"), nil, changeRecordedDecision(t, event.TargetsDecidedEventType))
	report, err := shadowReplayOf(t, current, older)
	if err != nil {
		t.Fatalf("an older-rules log failed the replay: %v\n%s", err, report)
	}
	for _, want := range []string{
		"rules 1.20.0, older than ", "Logs recorded under older rules", "reported difference: account joint",
		`payload.outcome: recorded "decided-under-older-rules"`, "PASS: every decision of 30 session(s) in 1 log(s)", "1 log(s) recorded under older rules are reported above",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report does not state %q:\n%s", want, report)
		}
	}
	report, err = shadowReplayOf(t, older)
	if err == nil || !strings.Contains(report, "FAIL: 1 undeclared") {
		t.Fatalf("the only log of its strategy did not decide the result: %v\n%s", err, report)
	}
}

// TestAnOlderLogThatCannotBeReplayedStillCountsItsAccount: an older-rules
// log whose configuration this build no longer reads is still checked for
// the account its configuration names (docs/manual/shadow-replay.md, "Logs
// recorded under older rules"). A second account of the same strategy with
// only such logs had nothing compared, so the replay fails naming it,
// masked; one whose account cannot be read fails it too. The same log of
// the account the current log compares does not.
func TestAnOlderLogThatCannotBeReplayedStillCountsItsAccount(t *testing.T) {
	const second = "DU1234567"
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	for name, tc := range map[string]struct {
		account any
		pass    bool
		want    string
	}{
		"the same account":              {"joint", true, "PASS: every decision of 30 session(s) in 1 log(s)"},
		"a second account":              {second, false, "account <account …67> (boost): no session compared under the current rules"},
		"no account":                    {nil, false, "FAIL: 1 log(s) recorded under older rules name no account"},
		"an account that is not a name": {7, false, "FAIL: 1 log(s) recorded under older rules name no account"},
	} {
		t.Run(name, func(t *testing.T) {
			older := rewriteLog(t, "older.log", recoverFile(t, current), underRules(t, recovery.Header, "1.20.0"), nil,
				withRecordedConfiguration(t, func(payload map[string]any) {
					payload["a_field_this_build_does_not_read"] = true
					payload["account_id"] = tc.account
					if tc.account == nil {
						delete(payload, "account_id")
					}
				}))
			report, err := shadowReplayOf(t, current, older)
			if !strings.Contains(report, "rules 1.20.0, older than ") || !strings.Contains(report, "cannot be replayed by this build") {
				t.Fatalf("the fixture's older log was replayed:\n%s", report)
			}
			if (err == nil) != tc.pass || !strings.Contains(report, tc.want) {
				t.Errorf("shadow-replay = %v, want pass %v and the report to state %q:\n%s", err, tc.pass, tc.want, report)
			}
			if strings.Contains(report, second) || (err != nil && strings.Contains(err.Error(), second)) {
				t.Errorf("the replay printed the account ID:\n%s\n%v", report, err)
			}
		})
	}
}

// TestAnOlderLogWithNoConfigurationNamesNoAccount: an older-rules log that
// does not open with a configuration input has no account to read, so it
// fails the replay, and its own line says it names none
// (docs/manual/shadow-replay.md, "Logs recorded under older rules").
func TestAnOlderLogWithNoConfigurationNamesNoAccount(t *testing.T) {
	recovery := recoverFile(t, headlessLog(t))
	older := rewriteLog(t, "older.log", recovery, underRules(t, recovery.Header, "1.20.0"), nil, nil)
	report, err := shadowReplayOf(t, boostDryRunLog(t), older)
	if err == nil {
		t.Fatalf("an older-rules log with no configuration passed:\n%s", report)
	}
	for _, want := range []string{
		"log " + older + ": rules 1.20.0, older than ", "it does not open with a live strategy's configuration input",
		"  names no account that can be read", "FAIL: 1 log(s) recorded under older rules name no account",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("the report does not state %q:\n%s", want, report)
		}
	}
}

// TestALogWhoseHeaderNamesAnotherStrategyIsRefused: a log is classified by
// its header's strategy and re-decided as its configuration's, so one whose
// two names differ is refused naming both, its rules never classified. It
// fails the replay whatever rules its header records, beside current logs
// of both strategies included (fail closed, AGENTS.md).
func TestALogWhoseHeaderNamesAnotherStrategyIsRefused(t *testing.T) {
	boost, momentum := boostDryRunLog(t), momentumDryRunLog(t)
	recovery := recoverFile(t, boost)
	_, rules, build, err := event.DecomposeStrategyVersion(recovery.Header.StrategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	mismatched := func(rules string, change func([]journal.Entry)) string {
		header := recovery.Header
		header.StrategyVersion = event.ComposeStrategyVersion(event.TargetWeightStrategyMomentum, rules, build)
		return rewriteLog(t, "mismatched.log", recoverFile(t, boost), header, nil, change)
	}
	unreadable := withRecordedConfiguration(t, func(payload map[string]any) { payload["strategy_id"] = 7 })
	const differs = `its header records strategy "momentum", but its configuration names strategy_id "boost"`
	for name, tc := range map[string]struct {
		logs []string
		want string
	}{
		"alone":                          {[]string{mismatched(rules, nil)}, differs},
		"under the current rules":        {[]string{boost, momentum, mismatched(rules, nil)}, differs},
		"under older rules":              {[]string{boost, momentum, mismatched("1.20.0", nil)}, differs},
		"under newer rules":              {[]string{boost, momentum, mismatched("99.0.0", nil)}, differs},
		"a strategy that cannot be read": {[]string{boost, momentum, mismatched("1.20.0", unreadable)}, "its configuration's strategy_id cannot be read"},
	} {
		report, err := shadowReplayOf(t, tc.logs...)
		if err == nil || !strings.Contains(report, tc.want) || !strings.Contains(report, "FAIL: 1 log(s) cannot be replayed") ||
			strings.Contains(report, "Logs recorded under older rules") {
			t.Errorf("%s: shadow-replay = %v, want it to fail stating %q:\n%s", name, err, tc.want, report)
		}
	}
}

// TestAChangedConfigurationHashCanNeverBeDeclared: a log recorded under a
// configuration hash this build does not compute for its configuration
// cannot be re-decided and fails under the current rules, whatever is
// declared; under older rules it is reported and does not fail.
func TestAChangedConfigurationHashCanNeverBeDeclared(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	header := recovery.Header
	header.ConfigurationHash = "sha256:" + strings.Repeat("0", 64)
	rehashed := rewriteLog(t, "rehashed.log", recovery, header, nil, nil)
	repo, expected := writeDeclarations(t, `{"declarations":[{"reference":"docs/adr/0026-test.md#the-change","reason":"the configuration changed",`+
		`"strategy":"boost","record_type":"`+event.TargetWeightConfigurationEventType+`","kind":"configuration"}]}`)
	report, err := shadowReplayOf(t, "-expected", expected, "-repo", repo, rehashed)
	if err == nil || !strings.Contains(report, "this build hashes the recorded configuration as") || !strings.Contains(report, "FAIL") {
		t.Fatalf("a changed configuration hash passed: %v\n%s", err, report)
	}
	older := rewriteLog(t, "older.log", recovery, underRules(t, header, "1.20.0"), nil, nil)
	report, err = shadowReplayOf(t, current, older)
	if err != nil || !strings.Contains(report, "this build hashes the recorded configuration as") || !strings.Contains(report, "Logs recorded under older rules") {
		t.Fatalf("an older-rules log with another configuration hash: %v\n%s", err, report)
	}
}

// TestAHeaderOnlyLogIsAnAbandonedStart: a log holding its header and no
// committed record, the evidence an abandoned start leaves, is reported as
// nothing to compare and does not fail the replay; an empty file or one cut
// inside its header still fails.
func TestAHeaderOnlyLogIsAnAbandonedStart(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	headerOnly := rewriteLog(t, "start.log", recovery, recovery.Header, func(int) bool { return false }, nil)
	report, err := shadowReplayOf(t, current, headerOnly)
	if err != nil || !strings.Contains(report, "log "+headerOnly+": abandoned start, nothing to compare") || !strings.Contains(report, "PASS") {
		t.Fatalf("a header-only log beside a run: %v\n%s", err, report)
	}
	good, err := os.ReadFile(headerOnly)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{"empty": nil, "header cut": good[:len(good)/2]} {
		path := filepath.Join(t.TempDir(), name+".log")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		report, err := shadowReplayOf(t, current, path)
		if err == nil || !strings.Contains(report, "cannot be replayed") {
			t.Errorf("%s: shadow-replay = %v\n%s, want it to fail", name, err, report)
		}
	}
}

// TestSessionsAreCountedPerAccountAndOnce: a session two logs hold, as a
// resumed run's log holds the one it resumed, is counted once; an account
// whose logs compare no session fails the replay.
func TestSessionsAreCountedPerAccountAndOnce(t *testing.T) {
	log := boostDryRunLog(t)
	good, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"run-1.log", "run-2.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), good, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := shadowReplayOf(t, dir)
	if err != nil || !strings.Contains(report, "PASS: every decision of 30 session(s) in 2 log(s)") || !strings.Contains(report, "account joint (boost): 30 session(s) compared, the first 2024-01-02, the last ") {
		t.Fatalf("two copies of one run: %v\n%s", err, report)
	}
	recovery := recoverFile(t, log)
	configurationOnly := rewriteLog(t, "configuration.log", recovery, recovery.Header, func(i int) bool { return i == 0 }, nil)
	report, err = shadowReplayOf(t, configurationOnly, momentumDryRunLog(t))
	if err == nil || !strings.Contains(report, "no session was compared for account(s) joint") {
		t.Fatalf("an account with no session passed: %v\n%s", err, report)
	}
}

// shadowRecorders records a synthetic durable log for each live strategy,
// so every strategy the engine runs is one the shadow replay re-decides
// (docs/development.md, "Adding a strategy").
var shadowRecorders = map[string]func(*testing.T) string{
	event.TargetWeightStrategyBoost:    boostDryRunLog,
	event.TargetWeightStrategyMomentum: momentumDryRunLog,
}

// TestEveryRegistryStrategyCanBeShadowReplayed: every strategy in the
// registry (ADR 0029, point 2) has a compose function for a configuration
// read back from its log, and the current build re-decides a synthetic run
// of it exactly. A strategy added to the registry with no recorded run here
// fails this test.
func TestEveryRegistryStrategyCanBeShadowReplayed(t *testing.T) {
	for _, s := range liveStrategies {
		if s.composeRecorded == nil {
			t.Errorf("the registry entry %q has no compose function for a recorded configuration", s.id)
			continue
		}
		record, ok := shadowRecorders[s.id]
		if !ok {
			t.Errorf("the registry entry %q has no synthetic run to shadow-replay; add one to shadowRecorders", s.id)
			continue
		}
		report, err := shadowReplayOf(t, record(t))
		if err != nil || !strings.Contains(report, "PASS") || !strings.Contains(report, "("+s.id+")") {
			t.Errorf("%s: shadow-replay = %v\n%s", s.id, err, report)
		}
	}
}

// recordedConfigurations names, for each live strategy, a synthetic
// configuration that leaves out a field the load-time default fills: the
// Momentum cash buffer (event.TargetWeightConfigurationPayload's
// DefaultCashBuffer). Boost has no load-time default, so its configuration
// is read back unchanged either way.
var recordedConfigurations = map[string]string{
	event.TargetWeightStrategyBoost:    boostConfigPath,
	event.TargetWeightStrategyMomentum: momentumConfigPath,
}

// TestComposeRecordedAppliesNoLoadTimeDefault: every registry entry's
// composeRecorded composes a recorded configuration exactly as recorded,
// a field the load-time default would fill left absent, while compose, the
// load path, fills it: replay never applies the new-load default (ADR 0026,
// amendment of 2026-10-31). The synthetic logs record a configuration whose
// default is already materialized, so only a payload without it shows the
// difference.
//
// The test checks target-weight configurations only: it decodes each entry's
// configuration with decodeTargetWeight and checks that
// Execution.CashBufferFraction is absent. A strategy with another
// configuration type must extend this decode and its absent-field check.
func TestComposeRecordedAppliesNoLoadTimeDefault(t *testing.T) {
	asOf := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	defaulted := 0
	for _, s := range liveStrategies {
		path, ok := recordedConfigurations[s.id]
		if !ok {
			t.Errorf("the registry entry %q has no synthetic configuration in recordedConfigurations", s.id)
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		recorded, err := decodeTargetWeight(path, raw)
		if err != nil {
			t.Fatal(err)
		}
		if recorded.Execution.CashBufferFraction != nil {
			t.Fatalf("%s: the synthetic configuration states cash_buffer_fraction, so it cannot show the default is not applied", s.id)
		}
		replayed, err := s.composeRecorded(path, raw, candidateBuild, asOf)
		if err != nil {
			t.Fatalf("%s: composeRecorded = %v", s.id, err)
		}
		want, err := json.Marshal(recorded)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(replayed.configEnvelope.Payload, want) {
			t.Errorf("%s: composeRecorded composed\n%s\nfrom the recorded\n%s", s.id, replayed.configEnvelope.Payload, want)
		}
		loaded, err := s.compose(path, raw, candidateBuild, asOf)
		if err != nil {
			t.Fatalf("%s: compose = %v", s.id, err)
		}
		if loaded.configurationHash != replayed.configurationHash {
			defaulted++
		}
	}
	// The test proves something only if some entry has a load-time default
	// the recorded configuration leaves out: today Momentum's cash buffer.
	if defaulted == 0 {
		t.Fatal("no registry entry's load path fills a default the synthetic configurations leave out")
	}
}

// withRecordedStrategyID rewrites a log's configuration input to name id,
// its payload hash recomputed, as a log of another strategy would hold it.
func withRecordedStrategyID(t *testing.T, id string) func([]journal.Entry) {
	return withRecordedConfiguration(t, func(payload map[string]any) { payload["strategy_id"] = id })
}

// withRecordedConfiguration rewrites a log's configuration input with
// change, its payload hash recomputed.
func withRecordedConfiguration(t *testing.T, change func(map[string]any)) func([]journal.Entry) {
	return func(g []journal.Entry) {
		if g[0].Envelope.Type != event.TargetWeightConfigurationEventType {
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(g[0].Envelope.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		change(payload)
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		g[0].Envelope.Payload, g[0].Envelope.PayloadHash = raw, event.HashPayload(raw)
	}
}

// TestAShadowReplayOfAnUnknownStrategyIsRefusedByTheRegistry: a log whose
// configuration names a strategy the registry does not hold is refused by
// the registry lookup, naming the id and the live strategies, and fails the
// replay (fail closed, AGENTS.md; ADR 0029, point 2).
func TestAShadowReplayOfAnUnknownStrategyIsRefusedByTheRegistry(t *testing.T) {
	recovery := recoverFile(t, boostDryRunLog(t))
	header := recovery.Header
	_, rules, build, err := event.DecomposeStrategyVersion(header.StrategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	header.StrategyVersion = event.ComposeStrategyVersion("mean-reversion", rules, build)
	unknown := rewriteLog(t, "unknown.log", recovery, header, nil, withRecordedStrategyID(t, "mean-reversion"))
	report, err := shadowReplayOf(t, unknown)
	if err == nil || !strings.Contains(report, `strategy_id "mean-reversion" is not a live strategy`) || !strings.Contains(report, "boost or momentum") {
		t.Fatalf("shadow-replay of an unknown strategy = %v\n%s", err, report)
	}
}

// TestALogOpeningWithAnotherStrategysConfigurationTypeIsRefused: a log
// whose configuration names a registry strategy but opens with another
// registry strategy's configuration input type is refused, naming both
// types, and never composed by either strategy (fail closed, AGENTS.md;
// ADR 0029, point 2). The registry is replaced for the test by one whose
// momentum entry has a configuration type of its own, since today's entries
// share one type.
func TestALogOpeningWithAnotherStrategysConfigurationTypeIsRefused(t *testing.T) {
	log := momentumDryRunLog(t)
	original := liveStrategies
	t.Cleanup(func() { liveStrategies = original })
	composed := false
	liveStrategies = nil
	for _, s := range original {
		s := s
		s.composeRecorded = func(string, []byte, string, time.Time) (composition, error) {
			composed = true
			return composition{}, nil
		}
		if s.id == event.TargetWeightStrategyMomentum {
			s.configurationType = "test.momentum.configuration"
		}
		liveStrategies = append(liveStrategies, s)
	}
	report, err := shadowReplayOf(t, log)
	want := `its configuration names strategy_id "momentum", whose configuration input is test.momentum.configuration, but it opens with ` + event.TargetWeightConfigurationEventType
	if err == nil || !strings.Contains(report, want) || !strings.Contains(report, "FAIL") {
		t.Fatalf("shadow-replay = %v\n%s\nwant it to contain %q", err, report, want)
	}
	if composed {
		t.Fatal("a log opening with another strategy's configuration type was composed")
	}
}

// TestTheShadowReplayComposesThroughTheRegistry: the replay composes a log's
// configuration with the registry entry its strategy_id names, so a strategy
// added to the registry is re-decided by its own compose function
// (docs/development.md, "Adding a strategy").
func TestTheShadowReplayComposesThroughTheRegistry(t *testing.T) {
	original := liveStrategies
	t.Cleanup(func() { liveStrategies = original })
	calls := map[string]int{}
	liveStrategies = nil
	for _, s := range original {
		s := s
		inner := s.composeRecorded
		s.composeRecorded = func(path string, raw []byte, build string, asOf time.Time) (composition, error) {
			calls[s.id]++
			return inner(path, raw, build, asOf)
		}
		liveStrategies = append(liveStrategies, s)
	}
	report, err := shadowReplayOf(t, boostDryRunLog(t), momentumDryRunLog(t))
	if err != nil {
		t.Fatalf("shadow-replay = %v\n%s", err, report)
	}
	want := map[string]int{event.TargetWeightStrategyBoost: 1, event.TargetWeightStrategyMomentum: 1}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("the registry composed %v, want %v", calls, want)
	}
}

// TestAHeaderOnlyLogWithAnUnreadableVersionIsNoRun: a header-only log whose
// strategy version cannot be read fails, and alone it is still no log
// holding a run, so the report asks for the running logs too
// (docs/manual/shadow-replay.md, "Reading the result").
func TestAHeaderOnlyLogWithAnUnreadableVersionIsNoRun(t *testing.T) {
	recovery := recoverFile(t, boostDryRunLog(t))
	header := recovery.Header
	header.StrategyVersion = "boost"
	headerOnly := rewriteLog(t, "start.log", recovery, header, func(int) bool { return false }, nil)
	report, err := shadowReplayOf(t, headerOnly)
	if err == nil || !strings.Contains(report, "strategy version cannot be read") || !strings.Contains(report, "no durable log holding a run was given") ||
		!strings.Contains(report, "Copy the complete running logs and re-run.") {
		t.Fatalf("a header-only log with an unreadable version, alone: %v\n%s", err, report)
	}
}

// TestAHeaderOnlyLogOfAnUnknownStrategyIsNoAbandonedStart: only a valid
// header naming a strategy in this build's registry is an abandoned start
// (ADR 0029, point 2). A header-only log naming any other strategy fails,
// as the same log holding records does, even beside a matching run
// (docs/manual/shadow-replay.md, "Reading the result").
func TestAHeaderOnlyLogOfAnUnknownStrategyIsNoAbandonedStart(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	header := recovery.Header
	header.StrategyVersion = "retired/1.0.0+old-build"
	headerOnly := rewriteLog(t, "start.log", recovery, header, func(int) bool { return false }, nil)
	report, err := shadowReplayOf(t, current, headerOnly)
	if err == nil || strings.Contains(report, "abandoned start, nothing to compare") ||
		!strings.Contains(report, "cannot be replayed") || !strings.Contains(report, `its header's strategy "retired" is not a live strategy`) {
		t.Fatalf("a header-only log of an unknown strategy beside a run: %v\n%s", err, report)
	}
}

// changeShadowComposition alters the candidate after composition from a synthetic log (ADR 0016).
func changeShadowComposition(t *testing.T, change func(*composition)) {
	t.Helper()
	changeShadowCompositionForLog(t, "", change)
}

// changeShadowCompositionForLog changes the candidate for one log, or all
// logs when onlyPath is empty.
func changeShadowCompositionForLog(t *testing.T, onlyPath string, change func(*composition)) {
	t.Helper()
	original := liveStrategies
	t.Cleanup(func() { liveStrategies = original })
	liveStrategies = append([]liveStrategy(nil), original...)
	for i, strategy := range original {
		liveStrategies[i].composeRecorded = func(path string, raw []byte, build string, asOf time.Time) (composition, error) {
			c, err := strategy.composeRecorded(path, raw, build, asOf)
			if err == nil && (onlyPath == "" || path == onlyPath) {
				change(&c)
			}
			return c, err
		}
	}
}

func TestShadowRefusesInvalidCompositionBeforeReplay(t *testing.T) {
	log := boostDryRunLog(t)
	for _, version := range []string{"", "v", "momentum/1.2.0+candidate"} {
		t.Run("version="+version, func(t *testing.T) {
			applied := false
			changeShadowComposition(t, func(c *composition) {
				c.strategyVersion, c.configEnvelope.StrategyVersion = version, version
				if id, _, _, err := event.DecomposeStrategyVersion(version); err == nil {
					c.strategyID = id
				}
				handler := c.handler
				c.handler = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					applied = true
					out, err := handler.Apply(ctx, in)
					for i := range out {
						out[i].StrategyVersion = version
					}
					return out, err
				})
			})
			r := shadowLog(t.Context(), listedLog(t, log), candidateBuild)
			if (version == "" || version == "v") && !strings.Contains(r.Failure, "cannot read the candidate's composed strategy version") {
				t.Errorf("missing the unreadable version diagnostic in %q", r.Failure)
			}
			if applied || r.Failure == "" || !strings.Contains(r.Failure, "candidate") ||
				(version != "" && !strings.Contains(r.Failure, version)) {
				t.Fatalf("want refusal before replay, applied = %v, failure = %q", applied, r.Failure)
			}
		})
	}
}

func TestShadowRefusesWrongComposedStrategyIDBeforeReplay(t *testing.T) {
	log := boostDryRunLog(t)
	changeShadowComposition(t, func(c *composition) {
		c.strategyID = event.TargetWeightStrategyMomentum
	})
	original := shadowCandidate
	t.Cleanup(func() { shadowCandidate = original })
	shadowCandidate = func(c composition) replay.Handler {
		t.Fatal("reached replay with the wrong composed strategy ID")
		return original(c)
	}
	r := shadowLog(t.Context(), listedLog(t, log), candidateBuild)
	if !strings.Contains(r.Failure, "candidate") || !strings.Contains(r.Failure, "momentum") || !strings.Contains(r.Failure, "boost") {
		t.Fatalf("want refusal naming both strategy IDs, got %q", r.Failure)
	}
}

func TestShadowConfigurationIdentity(t *testing.T) {
	recovery := recoverFile(t, boostDryRunLog(t))
	header := underRules(t, recovery.Header, "1.20.0")
	older := rewriteLog(t, "older.log", recovery, header, nil, nil)
	first := recovery.Entries[0].Envelope
	_, rules, _, err := event.DecomposeStrategyVersion(recovery.Header.StrategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, version              string
		sequenceChange, hashChange bool
		kinds                      []string
	}{
		{"build", "boost/" + rules + "+other/build+stamp", false, false, nil},
		{"strategy", "momentum/" + rules + "+candidate", false, false, []string{shadow.KindIdentity}},
		{"recorded rules", header.StrategyVersion, false, false, []string{shadow.KindIdentity}},
		{"empty", "", false, false, []string{shadow.KindIdentity}},
		{"malformed", "boost/1+", false, false, []string{shadow.KindIdentity}},
		{"sequence", "boost/" + rules + "+candidate", true, false, []string{shadow.KindConfiguration}},
		{"both", header.StrategyVersion, true, false, []string{shadow.KindIdentity, shadow.KindConfiguration}},
		{"hash mismatch", header.StrategyVersion, true, true, []string{shadow.KindIdentity, shadow.KindConfiguration}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changeShadowComposition(t, func(c *composition) {
				c.configEnvelope.StrategyVersion = tc.version
				if tc.sequenceChange {
					c.configEnvelope.Sequence++
				}
				if tc.hashChange {
					c.configurationHash = "sha256:different"
				}
			})
			r := shadowLog(t.Context(), listedLog(t, older), candidateBuild)
			if r.Failure != "" || r.Undeclarable != tc.hashChange || (r.Run.Stopped != "") != tc.hashChange ||
				(r.Run.Inputs == 0) != tc.hashChange || len(r.Run.Differences) != len(tc.kinds) {
				t.Fatalf("want %v, got failure %q, stopped %q, inputs %d, differences %+v", tc.kinds, r.Failure, r.Run.Stopped, r.Run.Inputs, r.Run.Differences)
			}
			if !r.Undeclarable {
				shadow.Declare("boost", filepath.Base(r.Name), &r.Run, []shadow.Declaration{{Strategy: "boost", Kind: shadow.KindConfiguration, RecordType: first.Type}}, map[int]bool{})
			}
			for i, d := range r.Run.Differences {
				if d.Record != 1 || d.Session != shadow.SessionOf(first.EventTime) || d.Input != first.ID || d.ID != first.ID || d.Type != first.Type ||
					d.Kind != tc.kinds[i] || (d.Declared != nil) != (d.Kind == shadow.KindConfiguration && !tc.hashChange) {
					t.Errorf("unexpected configuration difference %+v", d)
				}
			}
			var report bytes.Buffer
			pass, err := shadow.WriteReport(&report, candidateBuild, []shadow.LogReport{r})
			wantPass := len(tc.kinds) == 0 || tc.kinds[0] == shadow.KindConfiguration
			if err != nil || pass != wantPass {
				t.Errorf("report = %s, err = %v", report.String(), err)
			}
		})
	}
}

func TestShadowIdentityAcrossRulesChanges(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	header := underRules(t, recovery.Header, "1.20.0")
	older := rewriteLog(t, "older.log", recovery, header, nil, nil)
	for _, entry := range recoverFile(t, older).Entries {
		if entry.Envelope.StrategyVersion != header.StrategyVersion {
			t.Fatal("older log did not carry the older rules throughout")
		}
	}
	for _, tc := range []struct{ name, version, kind string }{
		{"copy recorded rules", header.StrategyVersion, shadow.KindIdentity},
		{"empty version", "", shadow.KindNotRecorded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changeShadowComposition(t, func(c *composition) {
				handler, changed := c.handler, false
				c.handler = replay.HandlerFunc(func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
					out, err := handler.Apply(ctx, in)
					if !changed && len(out) > 0 && in.StrategyVersion == header.StrategyVersion {
						out[0].StrategyVersion = tc.version
						changed = true
					}
					return out, err
				})
			})
			report, err := shadowReplayOf(t, older)
			if err == nil || !strings.Contains(report, "1 undeclared difference") || !strings.Contains(report, "): "+tc.kind+",") || strings.Contains(report, "Declare only") {
				t.Fatalf("want failure on the only log, got %v\n%s", err, report)
			}
			report, err = shadowReplayOf(t, current, older)
			_, section, ok := strings.Cut(report, "Logs recorded under older rules")
			if !ok || strings.Count(section, "reported difference:") != 1 || !strings.Contains(section, "): "+tc.kind+",") ||
				strings.Contains(section, "stopped:") != (tc.version == "") {
				t.Fatalf("want the older log's difference reported, got %v\n%s", err, report)
			}
			// No rules change explains a strategy identity difference, so it
			// fails the replay even in a log under older rules
			// (docs/manual/shadow-replay.md, "Logs recorded under older rules").
			if tc.kind == shadow.KindIdentity {
				if err == nil || strings.Contains(section, "PASS:") || !strings.Contains(section, "\nFAIL: a log recorded under older rules holds a strategy identity difference") || !strings.Contains(section, "Repair the defect") {
					t.Fatalf("want an identity difference in an older log to fail the replay, got %v\n%s", err, report)
				}
			} else if err != nil || !strings.Contains(section, "PASS:") {
				t.Fatalf("want a reported difference only, got %v\n%s", err, report)
			}
		})
	}
}

// A configuration identity difference fails even an older log when approval
// setup or replay stops before it can report the differences (ADR 0016,
// docs/manual/shadow-replay.md, "Logs recorded under older rules").
func TestShadowConfigurationIdentitySurvivesEarlyFailure(t *testing.T) {
	current := boostPaperLog(t, "DU1234567")
	recovery := recoverFile(t, current)
	header := underRules(t, recovery.Header, "1.20.0")
	older := rewriteLog(t, "older.log", recovery, header, nil, nil)
	identity, _, _ := strings.Cut(recovery.Header.StrategyVersion, "+")
	wantIdentity := "expected " + identity + ", candidate emitted boost/1.20.0"
	changeShadowCompositionForLog(t, older, func(c *composition) {
		c.configEnvelope.StrategyVersion = header.StrategyVersion
	})
	t.Run("approval setup", func(t *testing.T) {
		changeShadowCompositionForLog(t, older, func(c *composition) {
			c.configEnvelope.Sequence++
			c.handler = replay.HandlerFunc(c.handler.Apply) // No AwaitApproval.
		})
		report, err := shadowReplayOf(t, current, older)
		if !strings.Contains(report, "30 session(s) compared") || !strings.Contains(report, "an approval is required") {
			t.Fatalf("want a matching current log and failed approval setup for the older log, got %v\n%s", err, report)
		}
		if err == nil || strings.Contains(report, "PASS:") || !strings.Contains(report, "\nFAIL: a log recorded under older rules holds a strategy identity difference") {
			t.Fatalf("want the configuration identity difference to fail the replay, got %v\n%s", err, report)
		}
		if !strings.Contains(report, wantIdentity) || !strings.Contains(report, "sequence: recorded 1, candidate 2") {
			t.Fatalf("want both configuration differences alongside the approval failure, got\n%s", report)
		}
	})
	t.Run("replay error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r := shadowLog(ctx, listedLog(t, older), candidateBuild)
		if !strings.HasPrefix(r.Failure, context.Canceled.Error()) || !strings.Contains(r.Failure, wantIdentity) || !r.IdentityRefused {
			t.Fatalf("want cancellation to preserve the identity refusal, got failure %q, refused %v", r.Failure, r.IdentityRefused)
		}
	})
}

// TestShadowRefusedIdentityInAnOlderLogFails checks that a candidate whose
// composed strategy identity is refused fails the replay even when only a log
// under older rules shows it: no rules change explains it (ADR 0016;
// docs/manual/shadow-replay.md, "Logs recorded under older rules").
func TestShadowRefusedIdentityInAnOlderLogFails(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	older := rewriteLog(t, "older.log", recovery, underRules(t, recovery.Header, "1.20.0"), nil, nil)
	for _, tc := range []struct {
		name, version string
		rehash        bool
	}{
		{"wrong composed strategy", "momentum/1.46.0+candidate-build", false},
		{"unreadable composed version", "garbage", false},
		{"composed rules not numbers", "boost/1.x+candidate-build", false},
		{"composed rules not numbers, configuration hashed differently", "boost/1.x+candidate-build", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changeShadowCompositionForLog(t, older, func(c *composition) {
				c.strategyVersion = tc.version
				if tc.rehash {
					c.configEnvelope.StrategyVersion = tc.version
					c.configurationHash = "another-hash"
				}
			})
			report, err := shadowReplayOf(t, current, older)
			_, section, found := strings.Cut(report, "\nLogs recorded under older rules:")
			heading, details, _ := strings.Cut(section, "\n")
			if !found || !strings.Contains(heading, "the candidate's strategy identity was refused") {
				t.Errorf("older-rules heading omits refused identities: %q", heading)
			}
			if err == nil || strings.Contains(report, "PASS:") || !strings.Contains(details, "\n  the candidate's strategy identity was refused") || !strings.Contains(report, "Repair the defect") {
				t.Fatalf("want a refused identity in an older log to fail the replay, got %v\n%s", err, report)
			}
		})
	}
}

// TestShadowInterruptedReplayFails checks that a replay interrupted while
// re-deciding a log under older rules never reports PASS: an unfinished
// replay proves nothing (docs/manual/shadow-replay.md, "What can go wrong").
func TestShadowInterruptedReplayFails(t *testing.T) {
	current := boostDryRunLog(t)
	recovery := recoverFile(t, current)
	older := rewriteLog(t, "older.log", recovery, underRules(t, recovery.Header, "1.20.0"), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	original := liveStrategies
	t.Cleanup(func() { liveStrategies = original })
	liveStrategies = append([]liveStrategy(nil), original...)
	for i, strategy := range original {
		liveStrategies[i].composeRecorded = func(path string, raw []byte, build string, asOf time.Time) (composition, error) {
			if filepath.Base(path) == "older.log" {
				cancel()
			}
			return strategy.composeRecorded(path, raw, build, asOf)
		}
	}
	var out bytes.Buffer
	err := parseAndRunWithBuild(ctx, []string{"shadow-replay", current, older}, &out, candidateBuild)
	// The command masks its error text (account names), so the cause is read
	// from the text.
	if err == nil || !strings.Contains(err.Error(), "interrupted before the verdict, so nothing is proved: "+context.Canceled.Error()) ||
		out.Len() != 0 {
		t.Fatalf("want an interrupted replay to withhold the whole report, got %v\n%s", err, out.String())
	}
}

type shadowWriteFunc func([]byte) (int, error)

func (write shadowWriteFunc) Write(p []byte) (int, error) { return write(p) }

// Cancellation during output must withhold the verdict even when the body
// has reached the reader (docs/manual/shadow-replay.md, "What can go wrong").
func TestShadowReportOutput(t *testing.T) {
	args := []string{"shadow-replay", boostDryRunLog(t)}
	t.Run("cancel during body", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var out bytes.Buffer
		write := shadowWriteFunc(func(p []byte) (int, error) {
			n, err := out.Write(p)
			if n > 0 {
				cancel()
			}
			return n, err
		})
		err := parseAndRunWithBuild(ctx, args, write, candidateBuild)
		if err == nil || !strings.Contains(err.Error(), "interrupted before the verdict") ||
			!strings.Contains(out.String(), "30 session(s) compared") ||
			strings.Contains(out.String(), "PASS:") || strings.Contains(out.String(), "FAIL:") {
			t.Fatalf("want the body but no verdict after cancellation, got %v\n%s", err, out.String())
		}
	})
	for _, part := range []string{"body", "verdict"} {
		t.Run(part+" write error", func(t *testing.T) {
			var out bytes.Buffer
			write := shadowWriteFunc(func(p []byte) (int, error) {
				if len(p) > 0 && (part == "body" || bytes.HasPrefix(p, []byte("PASS:"))) {
					return 0, io.ErrClosedPipe
				}
				return out.Write(p)
			})
			err := parseAndRunWithBuild(t.Context(), args, write, candidateBuild)
			if err == nil || !strings.Contains(err.Error(), io.ErrClosedPipe.Error()) ||
				(out.Len() == 0) != (part == "body") || strings.Contains(out.String(), "PASS:") {
				t.Fatalf("want a failed %s write to stop the command, got %v\n%s", part, err, out.String())
			}
		})
	}
}

// Only the opening envelope disagrees. The candidate can reproduce the
// header hash, so replay reaches the configuration handler (ADR 0016).
func TestShadowReplaysOpeningEnvelopeHashMismatch(t *testing.T) {
	recovery := recoverFile(t, boostDryRunLog(t))
	path := rewriteLog(t, "opening.log", recovery, recovery.Header, func(i int) bool { return i == 0 }, func(group []journal.Entry) {
		group[0].Envelope.ConfigurationHash = flexHash
	})
	report := shadowLog(t.Context(), listedLog(t, path), candidateBuild)
	run := report.Run
	if report.Undeclarable || report.Failure != "" || len(run.Differences) == 0 || run.Differences[0].Kind != shadow.KindConfiguration {
		t.Fatalf("want a configuration difference and replay, got %+v", report)
	}
	if len(run.UnmatchedRefusedInputs) != 1 || !strings.Contains(run.UnmatchedRefusedInputs[0].Detail, "envelope "+flexHash) {
		t.Fatalf("want the handler to refuse the opening envelope, got %+v", run)
	}
}
