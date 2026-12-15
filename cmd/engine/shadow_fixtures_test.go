package main

import (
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
// price; each is named <strategy>-<rules version>.log.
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
		path := filepath.Join(shadowLogsDir, s.id+"-"+rules+".log")
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) && *addShadowLogs {
			record, ok := shadowRecorders[s.id]
			if !ok {
				t.Fatalf("the registry entry %q has no synthetic run to record", s.id)
			}
			raw, readErr := os.ReadFile(record(t))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if mkErr := os.MkdirAll(shadowLogsDir, 0o755); mkErr != nil {
				t.Fatal(mkErr)
			}
			// O_EXCL: a committed log is evidence and is never rewritten.
			file, openErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if openErr != nil {
				t.Fatal(openErr)
			}
			if _, writeErr := file.Write(raw); writeErr != nil {
				t.Fatal(writeErr)
			}
			if closeErr := file.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			_, err = os.Stat(path)
		}
		if err != nil {
			t.Errorf("%s: no committed log under the current rules %s (record it with go test ./cmd/engine -run %s -add-shadow-logs): %v",
				s.id, rules, t.Name(), err)
			continue
		}
		header := recoverFile(t, path).Header
		if id, recorded, _, err := event.DecomposeStrategyVersion(header.StrategyVersion); err != nil || id != s.id || recorded != rules {
			t.Errorf("%s records %q, want %s under rules %s", path, header.StrategyVersion, s.id, rules)
		}
	}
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
