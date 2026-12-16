package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
)

var addShadowLogs = flag.Bool("add-shadow-logs", false,
	"record a synthetic durable log for each live strategy whose current rules version has none in testdata/shadow-replay; an existing log is never rewritten")

// shadowLogsDir holds the committed synthetic durable logs the release and
// the nightly run on main shadow-replay (docs/manual/shadow-replay.md, "In
// the release and nightly on main"). Each was recorded by the real engine
// from invented inputs, so it names no broker account and holds no market
// price. Each is named <strategy>-<rules version>.log, or
// <strategy>-<rules version>-long.log for a strategy's longer run
// (longShadowLogSuffix); SHA256SUMS beside them pins each log's SHA-256
// (shadowLogsSums).
const shadowLogsDir = "testdata/shadow-replay"

// shadowLogsExpected is the declarations file the committed logs are
// replayed with when it exists: a change that decides a committed log
// differently under the same rules version declares it there, tied to its
// ADR or manual section (docs/manual/shadow-replay.md, "Declaring an
// expected difference").
const shadowLogsExpected = shadowLogsDir + "/expected.json"

// currentRulesOf is the rules version this build records for strategy id,
// read from the strategy version it composes (ADR 0016).
func currentRulesOf(t *testing.T, id string) string {
	t.Helper()
	path, ok := recordedConfigurations[id]
	if !ok {
		t.Fatalf("no synthetic configuration for the registry entry %q", id)
	}
	comp, err := compose(path, "fixture", time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("compose %s: %v", path, err)
	}
	_, rules, _, err := event.DecomposeStrategyVersion(comp.strategyVersion)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

// TestEveryLiveStrategyHasACommittedLogUnderItsCurrentRules: the committed
// logs hold, for every strategy in the registry (ADR 0029, point 2), a run
// recorded under the rules version this build decides by, so the release's
// replay gates the current rules and not only older ones
// (docs/manual/shadow-replay.md, "Logs recorded under older rules"). A
// rules version change adds its log with -add-shadow-logs; the logs of
// older rules stay, replayed and reported (AGENTS.md rule 6).
func TestEveryLiveStrategyHasACommittedLogUnderItsCurrentRules(t *testing.T) {
	for _, s := range liveStrategies {
		rules := currentRulesOf(t, s.id)
		names := []string{s.id + "-" + rules + ".log"}
		if _, ok := longShadowRecorders[s.id]; ok {
			names = append(names, s.id+"-"+rules+longShadowLogSuffix)
		}
		for _, name := range names {
			path := filepath.Join(shadowLogsDir, name)
			_, err := os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) && *addShadowLogs {
				recorders := shadowRecorders
				if strings.HasSuffix(name, longShadowLogSuffix) {
					recorders = longShadowRecorders
				}
				record, ok := recorders[s.id]
				if !ok {
					t.Fatalf("the registry entry %q has no synthetic run to record", s.id)
				}
				addCommittedLog(t, path, record(t))
				_, err = os.Stat(path)
			}
			if err != nil {
				t.Errorf("%s: no committed log %s under the current rules %s (record it with go test ./cmd/engine -run %s -add-shadow-logs): %v",
					s.id, name, rules, t.Name(), err)
				continue
			}
			header := recoverFile(t, path).Header
			if id, recorded, _, err := event.DecomposeStrategyVersion(header.StrategyVersion); err != nil || id != s.id || recorded != rules {
				t.Errorf("%s records %q, want %s under rules %s", path, header.StrategyVersion, s.id, rules)
			}
		}
	}
}

// longShadowLogSuffix names a strategy's second committed log under a
// rules version: a run long enough to reach the rules the short run never
// does (docs/manual/shadow-replay.md, "In the release and nightly on
// main").
const longShadowLogSuffix = "-long.log"

// longShadowRecorders records, for a strategy whose short synthetic run
// never readies its rules, a longer synthetic run that does.
var longShadowRecorders = map[string]func(*testing.T) string{
	event.TargetWeightStrategyBoost: boostLongDryRunLog,
}

// boostLongDryRunLog records a synthetic Boost dry run of 260 sessions with
// the real engine: longer than the configuration's 200-session trend, so
// its decisions take the boost, the latch and the exit (ADR 0026; boost.md).
func boostLongDryRunLog(t *testing.T) string {
	t.Helper()
	opts := boostOptions(t, t.TempDir())
	stop := startEngine(t, opts)
	feed := newBoostFeed(t, opts.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 260)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("stop the engine: %v", err)
	}
	return opts.logPath
}

// shadowLogsSums pins every committed log's SHA-256, so a log cut short,
// torn or edited fails make check rather than replaying fewer sessions and
// still passing (AGENTS.md rule 6: a committed log is evidence and is never
// rewritten).
const shadowLogsSums = shadowLogsDir + "/SHA256SUMS"

// addCommittedLog writes a new committed log from the recorded file at
// from: to a temporary file first, linked into place only when whole, so a
// failed write leaves no partial log and an existing log is never
// rewritten (AGENTS.md rule 6); its SHA-256 is added to shadowLogsSums.
func addCommittedLog(t *testing.T, path, from string) {
	t.Helper()
	raw, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".adding-*")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		t.Fatal(err)
	}
	// os.Link refuses an existing path: the log is never rewritten.
	if err := os.Link(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	sums, err := os.OpenFile(shadowLogsSums, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(sums, "%s  %s\n", hex.EncodeToString(sum[:]), filepath.Base(path)); err != nil {
		t.Fatal(err)
	}
	if err := sums.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestEveryCommittedLogIsWholeAsRecorded: every committed log is listed in
// shadowLogsSums with the SHA-256 recorded when it was added, and the list
// names no log that is missing (AGENTS.md rule 6).
func TestEveryCommittedLogIsWholeAsRecorded(t *testing.T) {
	raw, err := os.ReadFile(shadowLogsSums)
	if err != nil {
		t.Fatalf("%s: %v", shadowLogsSums, err)
	}
	if err := committedLogsMatchSums(string(raw), shadowLogsDir); err != nil {
		t.Error(err)
	}
}

// TestTheSumsCheckRefusesALogNotAsRecorded: committedLogsMatchSums fails on
// a log cut short or edited, a log the list does not name, a listed log
// that is missing and a name listed twice, so none of them replays fewer or
// other sessions and still passes (AGENTS.md rule 6).
func TestTheSumsCheckRefusesALogNotAsRecorded(t *testing.T) {
	whole := []byte("a committed log, whole as recorded\n")
	other := []byte("another committed log\n")
	line := func(name string, content []byte) string {
		sum := sha256.Sum256(content)
		return hex.EncodeToString(sum[:]) + "  " + name + "\n"
	}
	good := line("a.log", whole) + line("b.log", other)
	cases := []struct {
		name  string
		sums  string
		files map[string][]byte
		want  string
	}{
		{"as recorded", good, map[string][]byte{"a.log": whole, "b.log": other}, ""},
		{"a log cut short", good, map[string][]byte{"a.log": whole[:10], "b.log": other}, "a.log has SHA-256"},
		{"an edited log", good, map[string][]byte{"a.log": []byte("a committed log, edited as recorded\n"), "b.log": other}, "a.log has SHA-256"},
		{"an unlisted log", good, map[string][]byte{"a.log": whole, "b.log": other, "c.log": other}, "c.log is not pinned"},
		{"a listed log missing", good, map[string][]byte{"a.log": whole}, "b.log, which is not committed"},
		{"a name listed twice", line("a.log", other) + good, map[string][]byte{"a.log": whole, "b.log": other}, "a.log twice"},
		{"a line not a sum", "not a sum line\n" + good, map[string][]byte{"a.log": whole, "b.log": other}, "line 1"},
		{"no sums", "", map[string][]byte{"a.log": whole}, "a.log is not pinned"},
		{"a leftover temporary file", good, map[string][]byte{"a.log": whole, "b.log": other, ".adding-123": whole}, ".adding-123 is a leftover"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range c.files {
				if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			err := committedLogsMatchSums(c.sums, dir)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("logs as recorded = %v, want nil", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("committedLogsMatchSums = %v, want a failure naming %q", err, c.want)
			}
		})
	}
}

// committedLogsMatchSums checks every *.log in dir against sums, the text
// of a SHA256SUMS file ("<sha256>  <name>" per line): each log is listed
// once, with the SHA-256 recorded when it was added, and every listed log
// is in dir. It reports every mismatch, so a log cut short, torn, edited,
// unlisted or missing, or a name listed twice, fails (AGENTS.md rule 6: a
// committed log is evidence and is never rewritten). A ".adding-*"
// temporary file that a stopped run left behind also fails, since the "*.log"
// listing never shows it.
func committedLogsMatchSums(sums, dir string) error {
	var problems []string
	pinned := map[string]string{}
	for i, line := range strings.Split(strings.TrimSpace(sums), "\n") {
		if line == "" {
			continue
		}
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != 64 || name == "" {
			return fmt.Errorf("%s line %d is not \"<sha256>  <name>\": %q", shadowLogsSums, i+1, line)
		}
		if _, twice := pinned[name]; twice {
			return fmt.Errorf("%s lists %s twice: a log has one recorded SHA-256", shadowLogsSums, name)
		}
		pinned[name] = sum
	}
	logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		return err
	}
	for _, path := range logs {
		name := filepath.Base(path)
		want, ok := pinned[name]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s is not pinned in %s", name, shadowLogsSums))
			continue
		}
		delete(pinned, name)
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if got := sha256.Sum256(content); hex.EncodeToString(got[:]) != want {
			problems = append(problems, fmt.Sprintf("%s has SHA-256 %x, want %s as recorded: a committed log is never rewritten or cut", name, got, want))
		}
	}
	for name := range pinned {
		problems = append(problems, fmt.Sprintf("%s pins %s, which is not committed", shadowLogsSums, name))
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".adding-*"))
	if err != nil {
		return err
	}
	for _, path := range leftovers {
		problems = append(problems, fmt.Sprintf("%s is a leftover of a stopped -add-shadow-logs run: delete it", filepath.Base(path)))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// TestTheCommittedShadowLogsPassOnThisBuild: this build re-decides every
// committed log as the release and the nightly run will, with the
// committed declarations when there are any, and every live strategy is
// compared. A change that decides them differently fails here, in its own
// pull request, before a release is ever built from it.
func TestTheCommittedShadowLogsPassOnThisBuild(t *testing.T) {
	args := []string{"-repo", filepath.Join("..", "..")}
	if _, err := os.Stat(shadowLogsExpected); err == nil {
		args = append(args, "-expected", shadowLogsExpected)
	}
	report, err := shadowReplayOf(t, append(args, shadowLogsDir)...)
	if err := committedReplayVerdict(report, err); err != nil {
		t.Fatalf("shadow-replay of the committed logs = %v\n%s", err, report)
	}
	for _, s := range liveStrategies {
		if !strings.Contains(report, "("+s.id+")") {
			t.Errorf("no session of %s was compared:\n%s", s.id, report)
		}
	}
	if !strings.Contains(report, "PASS") {
		t.Errorf("the report does not pass:\n%s", report)
	}
}

// TestTheCommittedLogsReachBoostsRules: the gated Boost logs hold decisions
// with the trend ready, the boost latched and the exit, so a change to the
// boost sizing, the latch or the exit below the short mean decides a
// committed log differently (ADR 0026; docs/manual/boost.md).
func TestTheCommittedLogsReachBoostsRules(t *testing.T) {
	rules := currentRulesOf(t, event.TargetWeightStrategyBoost)
	raw, err := os.ReadFile(filepath.Join(shadowLogsDir, event.TargetWeightStrategyBoost+"-"+rules+longShadowLogSuffix))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"trend_mean_ready":true`, `"latched_after":true`, `"latched_before":true,"latched_after":false`, `"weight":1.47`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("no gated Boost decision holds %s", want)
		}
	}
}

// TestACommittedDeclarationNoGatedLogUsesFailsTheReplay: a committed
// declaration that covers no difference in a log under the current rules
// fails the committed logs' replay. Successive rules versions' logs hold the
// same sessions and record IDs, so an entry left behind after its rules
// version's logs are superseded would cover the same record in the new,
// gated log the day a defect changes it (docs/manual/shadow-replay.md, "In
// the release and nightly on main").
func TestACommittedDeclarationNoGatedLogUsesFailsTheReplay(t *testing.T) {
	expected := filepath.Join(t.TempDir(), "expected.json")
	stale := `{"declarations":[{"reference":"docs/manual/shadow-replay.md#in-the-release-and-nightly-on-main",` +
		`"reason":"an entry left behind by an earlier rules version","strategy":"boost",` +
		`"record_type":"strategy.order.planned","kind":"changed","session":"2024-01-02","record_id":"order-planned:none"}]}`
	if err := os.WriteFile(expected, []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}
	report, err := shadowReplayOf(t, "-repo", filepath.Join("..", ".."), "-expected", expected, shadowLogsDir)
	verdict := committedReplayVerdict(report, err)
	if verdict == nil || !strings.Contains(verdict.Error(), "declared but not seen") {
		t.Errorf("the committed replay with a declaration no gated log uses = %v, want it refused as declared but not seen\n%s", verdict, report)
	}
}

// TestACommittedDeclarationMustNameItsSessionAndRecord: a declaration for
// the committed logs names the one session and the one record it covers.
// The logs are never rewritten, so a broader one (a whole record type, or
// a record ID prefix) would exempt every later change of that kind in that
// log from the release's replay for as long as its rules version is
// current (docs/manual/shadow-replay.md, "In the release and nightly on
// main").
func TestACommittedDeclarationMustNameItsSessionAndRecord(t *testing.T) {
	narrow := shadow.Declaration{Strategy: "boost", RecordType: "strategy.order.planned", Kind: "changed",
		Session: "2024-01-03", RecordID: "order-1"}
	if err := narrowCommittedDeclarations([]shadow.Declaration{narrow}); err != nil {
		t.Errorf("a declaration naming its session and record was refused: %v", err)
	}
	noSession, noRecord, prefix := narrow, narrow, narrow
	noSession.Session = ""
	noRecord.RecordID = ""
	prefix.RecordID = "order-*"
	for name, d := range map[string]shadow.Declaration{"no session": noSession, "no record": noRecord, "a record prefix": prefix} {
		err := narrowCommittedDeclarations([]shadow.Declaration{narrow, d})
		if err == nil || !strings.Contains(err.Error(), "declaration 2") {
			t.Errorf("a declaration with %s = %v, want it refused, naming declaration 2", name, err)
		}
	}
}

// TestTheCommittedDeclarationsAreNarrow: the committed declarations file,
// when there is one, holds only declarations naming their session and
// record.
func TestTheCommittedDeclarationsAreNarrow(t *testing.T) {
	file, err := os.Open(shadowLogsExpected)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	declarations, err := shadow.ReadDeclarations(file)
	if err != nil {
		t.Fatalf("%s: %v", shadowLogsExpected, err)
	}
	if err := narrowCommittedDeclarations(declarations); err != nil {
		t.Errorf("%s: %v", shadowLogsExpected, err)
	}
}

// narrowCommittedDeclarations refuses, naming it, the first declaration
// that does not name both a session and one exact record ID (no "*"
// prefix): the committed logs take only those (docs/manual/shadow-replay.md,
// "In the release and nightly on main").
func narrowCommittedDeclarations(declarations []shadow.Declaration) error {
	for i, d := range declarations {
		switch {
		case d.Session == "":
			return fmt.Errorf("declaration %d names no session; a declaration for the committed logs names the session it covers", i+1)
		case d.RecordID == "":
			return fmt.Errorf("declaration %d names no record_id; a declaration for the committed logs names the record it covers", i+1)
		case strings.HasSuffix(d.RecordID, "*"):
			return fmt.Errorf("declaration %d covers the record ID prefix %q; a declaration for the committed logs names one record", i+1, d.RecordID)
		}
	}
	return nil
}

// committedReplayVerdict is the result of a replay of the committed logs:
// the engine's own result, and a failure when the report lists a committed
// declaration as "declared but not seen". The engine declares only the
// differences of logs under the current rules, so an unused entry is one no
// gated log needs, and left in place it would cover the same session and
// record in the next rules version's log (docs/manual/shadow-replay.md,
// "In the release and nightly on main").
func committedReplayVerdict(report string, err error) error {
	if err != nil {
		return err
	}
	for _, line := range strings.Split(report, "\n") {
		if strings.Contains(line, "declared but not seen:") {
			return fmt.Errorf("a committed declaration covers no difference in a log under the current rules; remove it from %s: %s",
				shadowLogsExpected, strings.TrimSpace(line))
		}
	}
	return nil
}
