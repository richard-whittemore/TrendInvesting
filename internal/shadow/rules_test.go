package shadow

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestAnInputRecordedTwiceStopsTheLogNamingIt: the candidate's recorder
// keeps an input ID's first group, so a log holding the same input ID
// twice cannot have its second group compared; the replay stops there and
// names the ID, never comparing the second against the first.
func TestAnInputRecordedTwiceStopsTheLogNamingIt(t *testing.T) {
	inputs := sessionInputs(t)
	again := inputs[1]
	again.Sequence = 4
	again.EventTime = inputs[2].EventTime.AddDate(0, 0, 1)
	again.RecordedAt = again.EventTime
	recovery := recorded(t, echo{version: testVersion}, append(inputs, again))
	if len(recovery.Entries) != 8 {
		t.Fatalf("the fixture recorded %d records, want 8", len(recovery.Entries))
	}
	run, err := Replay(context.Background(), recovery, echo{version: testVersion}, testVersion)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(run.Stopped, again.ID) || !strings.Contains(run.Stopped, "more than once") || !strings.Contains(run.Stopped, "records 3 and 7") {
		t.Fatalf("run = %+v, want the replay stopped naming input %s recorded more than once", run, again.ID)
	}
	for _, d := range run.Differences {
		if strings.Contains(d.Detail, "refused") {
			t.Fatalf("the repeated input was reported as refused: %+v", d)
		}
	}
}

// The display limit applies to the masked value, even when the original
// cut fell inside a file name (docs/manual/shadow-replay.md, "What it never prints").
func TestShowMasksEmbeddedAccountBeforeCut(t *testing.T) {
	for _, tc := range []struct {
		room int
		want string
	}{
		{2, "<a…"},
		{6, "<accou…"},
		{8, "<account…"},
		{10, "<account …"},
		{15, "<account …01>…"},
	} {
		prefix := strings.Repeat("-", 160-1-len("run")-tc.room) + "run"
		if got, want := show(prefix+"DU0000001.log.example"), `"`+prefix+tc.want; got != want {
			t.Errorf("with %d bytes left, got %q, want ending %q", tc.room, strings.TrimPrefix(got, `"`+prefix), tc.want)
		}
	}
}

// TestShowMasksTheWholeValueBeforeItShortensIt: a quoted value is masked
// whole and then cut on a character boundary, so an account ID straddling
// the cut is never printed in part, and no character is split.
func TestShowMasksTheWholeValueBeforeItShortensIt(t *testing.T) {
	straddling := strings.Repeat("-", 155) + "DU1234567" + strings.Repeat("-", 40)
	if got := show(straddling); strings.Contains(got, "DU12") || strings.Contains(got, "1234") {
		t.Fatalf("show printed part of an account ID: %s", got)
	}
	accented := strings.Repeat("a", 158) + "é" + strings.Repeat("a", 40)
	if got := show(accented); !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("show split a character: %q", got)
	}
	if got := show("short"); got != `"short"` {
		t.Fatalf("show(short) = %s", got)
	}
}

// TestALogUnderOlderRulesIsReportedAndDoesNotDecideTheResult: of each
// strategy's logs, those recorded under the newest rules version any of
// them records must match; one recorded under an older rules version is
// reported in its own section, with its rules version, and its
// differences, a stop and a failure to replay included, do not fail the
// replay.
func TestALogUnderOlderRulesIsReportedAndDoesNotDecideTheResult(t *testing.T) {
	current := LogReport{Name: "new.log", Strategy: "momentum", Account: "trad-ira", Mode: "paper",
		RecordedStrategy: "momentum", RecordedRules: "1.34.0", RecordedVersion: "momentum/1.34.0+b", CandidateVersion: "momentum/1.34.0+c",
		Run: Run{Records: 3, Inputs: 2, Decisions: 1, Sessions: []string{"2026-12-01"}}}
	older := LogReport{Name: "old.log", Strategy: "momentum", Account: "trad-ira", Mode: "paper",
		RecordedStrategy: "momentum", RecordedRules: "1.9.0", RecordedVersion: "momentum/1.9.0+a", CandidateVersion: "momentum/1.34.0+c",
		Run: Run{Records: 3, Inputs: 2, Decisions: 1, Sessions: []string{"2026-11-02"}, Stopped: "the candidate did not record input x",
			Differences: []Difference{{Kind: KindChanged, Session: "2026-11-02", Record: 3, Type: "t", ID: "d", Detail: "payload.commission: recorded 1, candidate 2"}}}}
	unreadable := LogReport{Name: "older.log", Strategy: "momentum", Account: "trad-ira", RecordedStrategy: "momentum", RecordedRules: "1.30.0", RecordedVersion: "momentum/1.30.0+z",
		Failure: "engine: decode the target-weight configuration: unknown field"}
	logs := []LogReport{older, current, unreadable}
	ClassifyRules(logs)
	if logs[1].OlderRules || !logs[0].OlderRules || !logs[2].OlderRules || logs[0].CurrentRules != "1.34.0" {
		t.Fatalf("classified = %+v, want 1.9.0 and 1.30.0 older than 1.34.0 (compared as numbers)", logs)
	}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	text := out.String()
	if err != nil || !pass {
		t.Fatalf("an older-rules log decided the result: %v\n%s", err, text)
	}
	section := strings.Index(text, "Logs recorded under older rules")
	if section < 0 || strings.Index(text, "log new.log") > section || strings.Index(text, "log old.log") < section {
		t.Fatalf("the older-rules log is not in its own section after the current ones:\n%s", text)
	}
	for _, want := range []string{
		"rules 1.34.0", "rules 1.9.0", "older than 1.34.0", "reported difference: account trad-ira, session 2026-11-02",
		"stopped: the candidate did not record input x", "log older.log: rules 1.30.0", "cannot be replayed by this build: engine: decode",
		"PASS: every decision of 1 session(s) in 1 log(s) matched production's exactly; 2 log(s) recorded under older rules are reported above",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the report does not state %q:\n%s", want, text)
		}
	}

	// Alone, the same log is its strategy's newest, and its difference fails.
	alone := []LogReport{older}
	alone[0].OlderRules = false
	ClassifyRules(alone)
	out.Reset()
	if pass, _ := WriteReport(&out, "c", alone); pass || alone[0].OlderRules {
		t.Fatalf("the only log of its strategy did not decide the result:\n%s", out.String())
	}

	// A rules version that cannot be ordered fails its log.
	odd := []LogReport{{Name: "odd.log", RecordedStrategy: "boost", RecordedRules: "1.x", Run: Run{Sessions: []string{"2026-01-05"}}}}
	ClassifyRules(odd)
	if odd[0].Failure == "" || !strings.Contains(odd[0].Failure, "1.x") {
		t.Fatalf("a rules version that cannot be ordered was accepted: %+v", odd[0])
	}
}

// TestEveryAccountNeedsASessionAndRepeatedSessionsCountOnce: each account
// must have at least one session compared under the current rules; the
// report names each account's last session compared, and counts a session
// once however many logs hold it (a resumed run's log begins with a copy of
// the log it resumed, ADR 0027 §6).
func TestEveryAccountNeedsASessionAndRepeatedSessionsCountOnce(t *testing.T) {
	run := func(sessions ...string) Run { return Run{Records: 2, Inputs: 2, Sessions: sessions} }
	logs := []LogReport{
		{Name: "run-1.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run("2026-12-01", "2026-12-02")},
		{Name: "run-2.log", Strategy: "boost", Account: "joint", Mode: "paper", Run: run("2026-12-01", "2026-12-02", "2026-12-03")},
		{Name: "ira.log", Strategy: "momentum", Account: "trad-ira", Mode: "paper", Run: run("2026-12-03")},
	}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	text := out.String()
	if err != nil || !pass {
		t.Fatalf("WriteReport = %v, %v\n%s", pass, err, text)
	}
	for _, want := range []string{
		"account joint (boost): 3 session(s) compared, the first 2026-12-01, the last 2026-12-03",
		"account trad-ira (momentum): 1 session(s) compared, the first 2026-12-03, the last 2026-12-03",
		"PASS: every decision of 4 session(s) in 3 log(s)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the report does not state %q:\n%s", want, text)
		}
	}

	logs[2].Run = run()
	out.Reset()
	pass, _ = WriteReport(&out, "c", logs)
	if text := out.String(); pass || !strings.Contains(text, "account trad-ira (momentum): no session compared") || !strings.Contains(text, "no session was compared for account(s) trad-ira (momentum), so") {
		t.Fatalf("an account with no session passed:\n%s", text)
	}
}

// TestAnInvalidAbandonedStartAloneIsNoRun checks that a header-only log
// whose header fails is no log holding a run, so the report asks for the
// running logs as well as the repair (docs/manual/shadow-replay.md,
// "Reading the result").
func TestAnInvalidAbandonedStartAloneIsNoRun(t *testing.T) {
	logs := []LogReport{{Name: "odd.log", Abandoned: true, RecordedStrategy: "boost", RecordedRules: "1.x", RecordedVersion: "boost/1.x+n"}}
	ClassifyRules(logs)
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	text := out.String()
	if err != nil || pass || !strings.Contains(text, "no durable log holding a run was given") ||
		!strings.Contains(text, "Repair the defect or obtain complete, valid evidence.") ||
		!strings.Contains(text, "Copy the complete running logs and re-run.") {
		t.Fatalf("an invalid abandoned start alone: %v, %v\n%s", pass, err, text)
	}
}

// TestOnlyAValidAbandonedStartIsExempt checks that a header alone has
// nothing to compare but its rules version must still be valid
// (docs/manual/shadow-replay.md, "Logs recorded under older rules").
func TestOnlyAValidAbandonedStartIsExempt(t *testing.T) {
	logs := []LogReport{
		{Name: "run.log", Strategy: "boost", Account: "joint", Mode: "paper", RecordedStrategy: "boost", RecordedRules: "1.34.0",
			Run: Run{Records: 2, Inputs: 2, Sessions: []string{"2026-12-01"}}},
		{Name: "start.log", Abandoned: true, RecordedStrategy: "boost", RecordedRules: "1.40.0", RecordedVersion: "boost/1.40.0+n",
			Torn: &journal.TornTail{Offset: 120, Length: 9}},
		// A log whose header could not be read records no rules, and is
		// never older: it decides the result, and here it is unreadable.
		{Name: "unread.log", Failure: "the log cannot be read"},
	}
	ClassifyRules(logs)
	if logs[0].OlderRules || logs[2].OlderRules {
		t.Fatal("an abandoned start's newer rules version made the running log's rules older")
	}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	text := out.String()
	if err != nil || pass || !strings.Contains(text, "log start.log: abandoned start, nothing to compare") ||
		!strings.Contains(text, "left out a torn tail of 9 byte(s) at byte 120") || !strings.Contains(text, "FAIL: 1 log(s) cannot be replayed") {
		t.Fatalf("an abandoned start beside an unreadable log: %v, %v\n%s", pass, err, text)
	}
	out.Reset()
	if pass, err := WriteReport(&out, "c", logs[:2]); err != nil || !pass || !strings.Contains(out.String(), "PASS: every decision of 1 session(s) in 1 log(s)") {
		t.Fatalf("a valid abandoned start failed the replay: %v\n%s", err, out.String())
	}

	for _, tc := range []struct {
		rules, failure, want string
	}{
		{"1.x", "", `its header records rules version "1.x", which is not dot-separated numbers`},
		{"1.30.0", "invalid header", "invalid header"},
	} {
		t.Run(tc.rules, func(t *testing.T) {
			pair := []LogReport{logs[0], {
				Name: "odd.log", Abandoned: true, RecordedStrategy: "boost", RecordedRules: tc.rules,
				RecordedVersion: "boost/" + tc.rules + "+n", Failure: tc.failure,
			}}
			ClassifyRules(pair)
			var report bytes.Buffer
			pass, err := WriteReport(&report, "c", pair)
			text := report.String()
			want := "log odd.log: rules " + tc.rules + "; cannot be replayed: " + tc.want
			if err != nil || pass || !strings.Contains(text, want) || !strings.Contains(text, "FAIL: 1 log(s) cannot be replayed") ||
				strings.Contains(text, "abandoned start, nothing to compare") {
				t.Fatalf("an invalid abandoned header must fail its log: %v, %v\n%s", pass, err, text)
			}
		})
	}
}

// TestAnAccountWhoseLogsAreAllOlderFails: rules are classified per strategy,
// so one account's newer log can make every log of another account of the
// same strategy older; that account then has no session compared under the
// current rules, and the replay fails naming it rather than dropping it.
func TestAnAccountWhoseLogsAreAllOlderFails(t *testing.T) {
	logs := []LogReport{
		{Name: "roth.log", Strategy: "momentum", Account: "roth-ira", Mode: "paper", RecordedStrategy: "momentum", RecordedRules: "1.34.0",
			Run: Run{Records: 2, Inputs: 2, Sessions: []string{"2026-12-10"}}},
		{Name: "trad.log", Strategy: "momentum", Account: "trad-ira", Mode: "paper", RecordedStrategy: "momentum", RecordedRules: "1.31.0",
			Run: Run{Records: 2, Inputs: 2, Sessions: []string{"2026-11-20"}}},
	}
	ClassifyRules(logs)
	if !logs[1].OlderRules {
		t.Fatal("the fixture's trad-ira log is not older")
	}
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", logs)
	text := out.String()
	if err != nil || pass || !strings.Contains(text, "account trad-ira (momentum): no session compared under the current rules") ||
		!strings.Contains(text, "no session was compared for account(s) trad-ira (momentum), so") {
		t.Fatalf("an account with only older-rules logs passed: %v, %v\n%s", pass, err, text)
	}
}

// TestAnOlderLogThatCannotBeReplayedNeverDropsItsAccount: an older-rules
// log that cannot be replayed is still checked for the account it names,
// and one that names none fails the replay, since an account nothing was
// compared for may be the one it holds (docs/manual/shadow-replay.md,
// "Logs recorded under older rules").
func TestAnOlderLogThatCannotBeReplayedNeverDropsItsAccount(t *testing.T) {
	for name, tc := range map[string]struct {
		account string
		pass    bool
		want    string
	}{
		"the account compared": {"roth-ira", true, "PASS: every decision of 1 session(s) in 1 log(s)"},
		"another account":      {"trad-ira", false, "no session was compared for account(s) trad-ira (momentum), so"},
		"no account":           {"", false, "1 log(s) recorded under older rules name no account"},
	} {
		logs := []LogReport{
			{Name: "roth.log", Strategy: "momentum", Account: "roth-ira", Mode: "paper", RecordedStrategy: "momentum", RecordedRules: "1.34.0",
				Run: Run{Records: 2, Inputs: 2, Sessions: []string{"2026-12-10"}}},
			{Name: "old.log", Strategy: "momentum", Account: tc.account, RecordedStrategy: "momentum", RecordedRules: "1.31.0",
				Failure: "engine: decode the target-weight configuration: unknown field"},
		}
		ClassifyRules(logs)
		var out bytes.Buffer
		pass, err := WriteReport(&out, "c", logs)
		if text := out.String(); err != nil || pass != tc.pass || !strings.Contains(text, tc.want) {
			t.Errorf("%s: WriteReport = %v, %v, want %v and %q\n%s", name, pass, err, tc.pass, tc.want, text)
		}
	}
}

// TestAnAccountIsCheckedUnderEachStrategyItsLogsName: rules are classified
// per strategy, so an account's sessions under one strategy prove nothing
// for its logs under another. An account with only older logs under a
// strategy another account sets the newest rules of fails, whatever it
// compared elsewhere; with a current session under each it passes.
func TestAnAccountIsCheckedUnderEachStrategyItsLogsName(t *testing.T) {
	log := func(name, strategy, account, rules, session string) LogReport {
		return LogReport{Name: name, Strategy: strategy, Account: account, Mode: "paper", RecordedStrategy: strategy, RecordedRules: rules,
			Run: Run{Records: 2, Inputs: 2, Sessions: []string{session}}}
	}
	boost := log("a-boost.log", "boost", "a", "1.34.0", "2026-12-10")
	other := log("b-momentum.log", "momentum", "b", "1.34.0", "2026-12-10")
	older := log("a-momentum.log", "momentum", "a", "1.31.0", "2026-11-20")
	report := func(logs ...LogReport) (bool, string) {
		t.Helper()
		ClassifyRules(logs)
		var out bytes.Buffer
		pass, err := WriteReport(&out, "c", logs)
		if err != nil {
			t.Fatal(err)
		}
		return pass, out.String()
	}
	pass, text := report(boost, other, older)
	if pass || !strings.Contains(text, "account a (momentum): no session compared under the current rules") ||
		!strings.Contains(text, "account a (boost): 1 session(s) compared") || !strings.Contains(text, "no session was compared for account(s) a (momentum), so") {
		t.Errorf("an account with nothing compared under momentum passed on its boost session:\n%s", text)
	}
	pass, text = report(boost, other, older, log("a-now.log", "momentum", "a", "1.34.0", "2026-12-11"))
	if !pass || !strings.Contains(text, "account a (momentum): 1 session(s) compared") || !strings.Contains(text, "PASS: every decision of 3 session(s) in 3 log(s)") {
		t.Errorf("an account with a session under each strategy failed:\n%s", text)
	}
}

// TestALogNamingNoStrategyProvesNothing: sessions are counted for a
// strategy and account together, so a log naming no strategy counts none
// and fails the replay (fail closed, AGENTS.md).
func TestALogNamingNoStrategyProvesNothing(t *testing.T) {
	var out bytes.Buffer
	pass, err := WriteReport(&out, "c", []LogReport{{Name: "run.log", Account: "a", Mode: "paper",
		Run: Run{Records: 2, Inputs: 2, Sessions: []string{"2026-12-10"}}}})
	if err != nil || pass || !strings.Contains(out.String(), "no session was compared for account(s) a (), so") {
		t.Fatalf("a log naming no strategy passed: %v, %v\n%s", pass, err, out.String())
	}
}
