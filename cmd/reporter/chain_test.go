package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// writeChainedLog writes haltedEntries as a durable log with a run approval
// recorded straight after the configuration, and returns its final hash.
// Any extra entries are written after them, each sequenced next.
func writeChainedLog(t *testing.T, path string, approval event.OperatorRunApprovedPayload, extra ...journal.Entry) string {
	t.Helper()
	return writeAccountChainedLog(t, path, "joint", approval, extra...)
}

func writeAccountChainedLog(t *testing.T, path, account string, approval event.OperatorRunApprovedPayload, extra ...journal.Entry) string {
	t.Helper()
	entries := haltedEntries(t)
	for i := range entries {
		e := &entries[i].Envelope
		e.Payload = bytes.ReplaceAll(e.Payload, []byte(`"joint"`), []byte(`"`+account+`"`))
		e.PayloadHash = event.HashPayload(e.Payload)
	}
	approval.AccountID = account
	approved := journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 2, event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, "approved:"+filepath.Base(path), t0, approval)}
	// The engine records its own configuration and approval; no adapter
	// input carries its source (ADR 0025, point 3).
	entries[0].Envelope.Source, approved.Envelope.Source = "engine", "engine"
	entries = append(entries[:1], append([]journal.Entry{approved}, entries[1:]...)...)
	for _, e := range extra {
		e.Envelope.Sequence = uint64(len(entries) + 1)
		entries = append(entries, e)
	}
	var buf syncBuffer
	log, err := journal.CreateLog(&buf, journal.NewLogHeader("h", "v"))
	if err != nil {
		t.Fatal(err)
	}
	var group []journal.Entry
	flush := func() {
		if len(group) > 0 {
			if err := log.Append(group); err != nil {
				t.Fatal(err)
			}
			group = nil
		}
	}
	for _, e := range entries {
		if e.Kind == journal.KindInput {
			flush()
		}
		group = append(group, e)
	}
	flush()
	if err := os.WriteFile(path, bytes.Clone(buf.Bytes()), 0o600); err != nil {
		t.Fatal(err)
	}
	return log.FinalRecordHash()
}

func approvalNaming(previous, hash string) event.OperatorRunApprovedPayload {
	latched := false
	p := event.OperatorRunApprovedPayload{AccountID: "joint", ApprovedBy: "owner", ApprovedAt: t0.Add(-time.Hour), Boost: event.BoostStateInForce{Latched: &latched}}
	if previous == "" {
		p.StartingBook = &event.StartingBook{Positions: []event.AccountPosition{}, TotalCash: 1000, Currency: "USD"}
		return p
	}
	p.PreviousLog, p.PreviousLogFinalHash = previous, hash
	return p
}

// TestReadJournalFollowsTheChainOfRunsForTheSummary: the reporter's daily
// summary reads the runs before the current one, so a restart does not
// restart the equity comparison.
func TestReadJournalFollowsTheChainOfRunsForTheSummary(t *testing.T) {
	dir := t.TempDir()
	first := writeChainedLog(t, filepath.Join(dir, "run1.log"), approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", first))
	history, envelopes, _, _, err := readJournal(current, "boost", t0, time.Minute, map[string]bool{})
	if err != nil || history.Broken != nil || len(envelopes) == 0 || len(history.Earlier) == 0 {
		t.Fatalf("earlier = %d, broken = %v, envelopes = %d, err = %v", len(history.Earlier), history.Broken, len(envelopes), err)
	}
}

// TestABrokenChainCostsNoAlertAndIsReportedOnce: the earlier runs feed only
// the equity comparison, so a chain broken between two earlier logs never
// holds back the current log's incident alerts or its summary (ADR 0019,
// "Alerting"). The summary's equity comparison is one line naming both
// logs, and the break itself is one alert, delivered once.
func TestABrokenChainCostsNoAlertAndIsReportedOnce(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	writeChainedLog(t, filepath.Join(dir, "run1.log"), approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", "sha256:"+strings.Repeat("0", 64)))
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy", "-summary"}
	now := func() time.Time { return t0.Add(time.Hour) }

	var first, second bytes.Buffer
	if err := run(args, fakeEnv, now, &first, fakeClient); err != nil {
		t.Fatalf("first run: %v\n%s", err, first.String())
	}
	out := first.String()
	if strings.Contains(out, "cannot read the journal") {
		t.Fatalf("the broken chain refused the journal:\n%s", out)
	}
	for _, want := range []string{"engine halted", "order refused", "daily summary, 2024-01-02",
		"Equity vs SPY: history unavailable: the chain of runs is broken between run2.log and run1.log\n",
		"joint: the history of earlier runs is unavailable"} {
		if !strings.Contains(out, want) {
			t.Errorf("first run lacks %q:\n%s", want, out)
		}
	}
	if err := run(args, fakeEnv, now, &second, fakeClient); err != nil {
		t.Fatalf("second run: %v\n%s", err, second.String())
	}
	if strings.Contains(second.String(), "history of earlier runs") {
		t.Fatalf("the break was reported twice:\n%s", second.String())
	}
}

// TestARepairedChainBrokenAgainAlertsAgain: the break's key is forgotten
// when a later firing finds the chain whole, so the same link broken again
// is a new incident, and a break of another cause at the same link is one
// too.
func TestARepairedChainBrokenAgainAlertsAgain(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	backup, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy"}
	now := func() time.Time { return t0.Add(time.Hour) }
	fire := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := run(args, fakeEnv, now, &out, fakeClient); err != nil {
			t.Fatalf("run: %v\n%s", err, out.String())
		}
		return out.String()
	}
	const title = "joint: the history of earlier runs is unavailable"
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if out := fire(); !strings.Contains(out, title) {
		t.Fatalf("the break was not reported:\n%s", out)
	}
	if err := os.WriteFile(first, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := fire(); strings.Contains(out, title) {
		t.Fatalf("a whole chain was reported broken:\n%s", out)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if out := fire(); !strings.Contains(out, title) {
		t.Fatalf("the same link broken again after a repair was not reported:\n%s", out)
	}
	// The wrong backup restored: the same link, another cause.
	wrong := approvalNaming("", "")
	wrong.ApprovedBy = "someone else"
	writeChainedLog(t, first, wrong)
	if out := fire(); !strings.Contains(out, title) || !strings.Contains(out, "final record hash") {
		t.Fatalf("a break of another cause at the same link was not reported:\n%s", out)
	}
}

// TestARestoredLogNewerThanTheCurrentRunIsReportedOnce: a log the current
// run names, restored with a fresh modification time, is one routine alert
// naming both logs.
func TestARestoredLogNewerThanTheCurrentRunIsReportedOnce(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	base := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(current, base, base); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(first, base.Add(time.Hour), base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy"}
	now := func() time.Time { return t0.Add(time.Hour) }
	var out, again bytes.Buffer
	if err := run(args, fakeEnv, now, &out, fakeClient); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "joint: a restored log looks newer than the current run") ||
		!strings.Contains(out.String(), "run1.log looks newer than the current run run2.log; fix its modification time before the next restart") {
		t.Fatalf("the restored log was not reported:\n%s", out.String())
	}
	if err := run(args, fakeEnv, now, &again, fakeClient); err != nil {
		t.Fatalf("second run: %v\n%s", err, again.String())
	}
	if strings.Contains(again.String(), "looks newer") {
		t.Fatalf("reported twice:\n%s", again.String())
	}
}

// TestARunStillStartingCostsNoHistoryAlert: the current log holding only its
// configuration is a start in progress: the summary says the run is
// starting, and no history alert is sent, since nothing is to be restored.
func TestARunStillStartingCostsNoHistoryAlert(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	writeChainedLog(t, filepath.Join(dir, "run1.log"), approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	var buf syncBuffer
	log, err := journal.CreateLog(&buf, journal.NewLogHeader("h", "v"))
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Append(haltedEntries(t)[:1]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current, bytes.Clone(buf.Bytes()), 0o600); err != nil {
		t.Fatal(err)
	}
	history, _, _, alerts, err := readJournal(current, "boost", t0, time.Minute, map[string]bool{})
	if err != nil || history.Broken != nil || !history.Starting {
		t.Fatalf("history = %+v, err = %v; want a start in progress", history, err)
	}
	for _, a := range alerts {
		if a.Kind == report.KindHistoryUnavailable {
			t.Fatalf("a run still starting alerted: %+v", a)
		}
	}
	var out bytes.Buffer
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy"}
	if err := run(args, fakeEnv, func() time.Time { return t0.Add(time.Hour) }, &out, fakeClient); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "history of earlier runs") {
		t.Fatalf("a run still starting alerted:\n%s", out.String())
	}
}

// TestARestoredLogNewerAgainAfterAFixAlertsAgain: the restored-log alert is
// forgotten once a firing finds no log newer than the current run, so the
// same log restored wrongly again is a new incident.
func TestARestoredLogNewerAgainAfterAFixAlertsAgain(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	base := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(current, base, base); err != nil {
		t.Fatal(err)
	}
	stamp := func(at time.Time) {
		t.Helper()
		if err := os.Chtimes(first, at, at); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy"}
	fire := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := run(args, fakeEnv, func() time.Time { return t0.Add(time.Hour) }, &out, fakeClient); err != nil {
			t.Fatalf("run: %v\n%s", err, out.String())
		}
		return out.String()
	}
	const title = "joint: a restored log looks newer than the current run"
	stamp(base.Add(time.Hour))
	if out := fire(); !strings.Contains(out, title) {
		t.Fatalf("the restored log was not reported:\n%s", out)
	}
	stamp(base.Add(-time.Hour))
	if out := fire(); strings.Contains(out, title) {
		t.Fatalf("a log with its time fixed was reported:\n%s", out)
	}
	stamp(base.Add(2 * time.Hour))
	if out := fire(); !strings.Contains(out, title) {
		t.Fatalf("the same log restored wrongly again after a fix was not reported:\n%s", out)
	}
}

// TestAFiringThatCannotExamineTheFolderKeepsTheRestoredLogAlertDelivered: a
// firing in which a log's start cannot be read says nothing of the restored
// log, so it must not clear the delivered alert; the next firing, with the
// log still newer, does not send it a second time.
func TestAFiringThatCannotExamineTheFolderKeepsTheRestoredLogAlertDelivered(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	base := time.Date(2026, time.October, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(current, base, base); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(first, base.Add(time.Hour), base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy"}
	fire := func() string {
		t.Helper()
		var out bytes.Buffer
		if err := run(args, fakeEnv, func() time.Time { return t0.Add(time.Hour) }, &out, fakeClient); err != nil {
			t.Fatalf("run: %v\n%s", err, out.String())
		}
		return out.String()
	}
	const title = "joint: a restored log looks newer than the current run"
	if out := fire(); !strings.Contains(out, title) {
		t.Fatalf("the restored log was not reported:\n%s", out)
	}
	if err := os.Chmod(first, 0); err != nil {
		t.Fatal(err)
	}
	fire()
	if err := os.Chmod(first, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := fire(); strings.Contains(out, title) {
		t.Fatalf("a firing that could not read the folder made the alert go out again:\n%s", out)
	}
}

// The case table for the reporter's history notice (manual, "The history
// across restarts") keeps an approved account change separate from damage.
// Account       Earlier log   Report
// same          intact        none
// same          missing       existing history-unavailable alert
// same          altered       existing history-unavailable alert
// other         intact        one routine account-change note; never paged or repeated
// other         altered       existing history-unavailable alert
func TestHistoryNoticeCaseTable(t *testing.T) {
	cases := []struct {
		name, account, damage       string
		historyAlert, accountChange bool
	}{
		{name: "same account intact", account: "joint"},
		{name: "same account missing", account: "joint", damage: "missing", historyAlert: true},
		{name: "same account altered", account: "joint", damage: "altered", historyAlert: true},
		{name: "same account repeats a key", account: "joint", damage: "repeated", historyAlert: true},
		{name: "same account key outside ASCII", account: "joint", damage: "non-ascii", historyAlert: true},
		{name: "other account", account: "earlier-paper", accountChange: true},
		{name: "other account altered", account: "earlier-paper", damage: "altered", historyAlert: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			previous := filepath.Join(dir, "run1.log")
			hash := writeAccountChainedLog(t, previous, tc.account, approvalNaming("", ""))
			current := filepath.Join(dir, "run2.log")
			writeChainedLog(t, current, approvalNaming("run1.log", hash))
			switch tc.damage {
			case "missing":
				if err := os.Remove(previous); err != nil {
					t.Fatal(err)
				}
			case "altered":
				changed := approvalNaming("", "")
				changed.ApprovedBy = "another owner"
				writeAccountChainedLog(t, previous, tc.account, changed)
			case "repeated":
				plantRepeatedKey(t, previous, t0.Add(-time.Hour))
			case "non-ascii":
				plantKey(t, previous, `"envelope":{"é":"planted","id":`, t0.Add(-time.Hour))
			}
			history, _, _, alerts, err := readJournal(current, "boost", t0, time.Minute, map[string]bool{})
			if err != nil {
				t.Fatal(err)
			}
			const note = "the equity comparison starts with this run, the first on this account"
			if tc.accountChange && (history.Broken != nil || len(history.Earlier) != 0) {
				t.Errorf("account boundary retained a break or another account's history: %+v", history)
			}
			var historyCount, changeCount int
			for _, a := range alerts {
				if strings.Contains(a.Title, "history of earlier runs") {
					historyCount++
					// The real chain's break at a log that repeats a key is
					// told by restart.RepeatsKey, so it carries only the
					// leave-it advice; any other break keeps the guard
					// before the restore advice (AGENTS.md rule 6).
					leaveIt := strings.Contains(a.Body, "The earlier log repeats a key, so leave it exactly as it is and stop for a person")
					restore := strings.Contains(a.Body, "If the reason says the earlier log repeats a key, leave it exactly as it is") && strings.Contains(a.Body, "; otherwise restore the named earlier log from a backup")
					if repeated := tc.damage == "repeated" || tc.damage == "non-ascii"; leaveIt != repeated || restore == repeated || (repeated && strings.Contains(a.Body, "rsync")) {
						t.Errorf("%s: the repeated-key break must carry only the leave-it advice, any other the guard and restore advice: %s", tc.damage, a.Body)
					}
					if repeats := strings.Contains(a.Body, "that log repeats a key (line "); repeats != (tc.damage == "repeated" || tc.damage == "non-ascii") {
						t.Errorf("%s: the reason says the earlier log repeats a key = %v: %s", tc.damage, repeats, a.Body)
					}
				}
				if strings.Contains(a.Body, note) {
					changeCount++
					if a.Severity != report.Routine || a.Repeat || a.Title != "joint: account changed" {
						t.Errorf("account-change note = %+v", a)
					}
					if strings.Contains(strings.ToLower(a.Body), "restore") || strings.Contains(a.Body, "earlier-paper") {
						t.Errorf("account-change note carries restore advice or previous account: %s", a.Body)
					}
					for _, policy := range []*pagingPolicy{nil, {bypass: true}, {after: 0}} {
						pager := &policyRecorder{channel: "pushover"}
						if err := deliver([]sender{pager}, a, map[string]bool{}, map[string]time.Time{}, map[string]int{}, t0, time.Hour, func() error { return nil }, policy); err != nil {
							t.Fatal(err)
						}
						if len(pager.alerts) != 0 {
							t.Errorf("account-change note reached pushover with policy %+v", policy)
						}
					}
				}
			}
			wantHistory, wantChange := 0, 0
			if tc.historyAlert {
				wantHistory = 1
			}
			if tc.accountChange {
				wantChange = 1
			}
			if historyCount != wantHistory || changeCount != wantChange {
				t.Errorf("history alerts = %d, account-change notes = %d; want %d, %d", historyCount, changeCount, wantHistory, wantChange)
			}
			r := &relay{sent: map[string][]string{}}
			args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,pushover", "-summary"}
			for i := 0; i < 3; i++ {
				var out bytes.Buffer
				if err := run(args, withPushover, func() time.Time { return t0.Add(time.Duration(i+1) * time.Hour) }, &out, &http.Client{Transport: r}); err != nil {
					t.Fatal(err)
				}
				if tc.accountChange && (strings.Contains(out.String(), "history unavailable") || strings.Contains(out.String(), "history of earlier runs")) {
					t.Errorf("account change reported broken history: %s", out.String())
				}
			}
			own := strings.Join(r.to("ntfy.private.test"), "\n")
			if tc.accountChange {
				if strings.Contains(own, "history unavailable") || strings.Contains(own, "history of earlier runs") || strings.Contains(own, "restore the named earlier log") {
					t.Errorf("account change carried broken-history advice: %s", own)
				}
				if !strings.Contains(own, "Equity vs SPY: Run run2.log: "+note) || !strings.Contains(own, "engine halted") || !strings.Contains(own, "order refused") {
					t.Errorf("summary starting point or current incident alerts missing: %s", own)
				}
			}
			if got := strings.Count(own, "joint: account changed"); got != wantChange {
				t.Errorf("delivered account-change notes = %d, want %d: %s", got, wantChange, own)
			}
			paged := strings.Join(r.to("api.pushover.net"), "\n")
			if tc.accountChange && !strings.Contains(paged, "halted") {
				t.Errorf("pushover did not take the engine's halt: %s", paged)
			}
			// The title of the note; the history alert's own phone line says
			// "unchanged", which is not the note.
			if strings.Contains(paged, "account changed") {
				t.Error("account change paged")
			}
		})
	}
}

// historyIssues is the history-unavailable issues the fake holds, open and
// closed.
func historyIssues(gh *fakeGitHub) (open, closed []fakeIssue) {
	for _, i := range gh.snapshot() {
		if !strings.Contains(i.title, "the history of earlier runs is unavailable") {
			continue
		}
		if i.open {
			open = append(open, i)
		} else {
			closed = append(closed, i)
		}
	}
	return open, closed
}

// TestANewKindOfBreakAtALinkClosesTheEarlierKindsIssue: a break at one link
// that changes kind (unreadable, then the wrong backup restored, then
// unreadable again) is told at each change, and only the current kind's
// issue stays open; each one closed says that a newer alert carries the
// current advice (alerts-and-dashboard.md, "The history across restarts").
func TestANewKindOfBreakAtALinkClosesTheEarlierKindsIssue(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "github-issues"}
	now := func() time.Time { return t0.Add(time.Hour) }
	// fire runs a firing and gives the history issues made so far.
	fire := func() int {
		t.Helper()
		var out bytes.Buffer
		if err := run(args, env(issuesEnv(url)), now, &out, http.DefaultClient); err != nil {
			t.Fatalf("run: %v\n%s", err, out.String())
		}
		open, closed := historyIssues(gh)
		return len(open) + len(closed)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if n := fire(); n != 1 {
		t.Fatalf("the unreadable break made %d history issues, want 1", n)
	}
	writeWrongBackup(t, first, current)
	if n := fire(); n != 2 {
		t.Fatalf("the wrong backup made %d history issues in all, want 2", n)
	}
	// The same kind again tells nothing and closes nothing.
	if n := fire(); n != 2 {
		t.Fatalf("the same kind again made %d history issues in all, want 2", n)
	}
	if open, _ := historyIssues(gh); len(open) != 1 {
		t.Fatalf("after the change of kind %d history issues are open, want 1", len(open))
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if n := fire(); n != 3 {
		t.Fatalf("the flap back to unreadable made %d history issues in all, want 3", n)
	}
	open, closed := historyIssues(gh)
	if len(open) != 1 || len(closed) != 2 || open[0].number < closed[0].number || open[0].number < closed[1].number {
		t.Fatalf("got %d open (%v) and %d closed history issues, want only the last open and two closed", len(open), open, len(closed))
	}
	for _, i := range closed {
		if !slices.ContainsFunc(i.comments, func(c string) bool { return strings.Contains(c, supersededLine) }) {
			t.Fatalf("issue %d closed without saying it was superseded: %q", i.number, i.comments)
		}
	}
	// A whole chain closes the last one as cleared.
	writeChainedLog(t, first, approvalNaming("", ""))
	backdate(t, first, current)
	fire()
	open, closed = historyIssues(gh)
	if len(open) != 0 || len(closed) != 3 || !slices.ContainsFunc(closed[2].comments, func(c string) bool { return strings.Contains(c, clearedLine) }) {
		t.Fatalf("a whole chain left %d history issues open, or the last did not say cleared: %v", len(open), closed)
	}
}

// backdate makes restored older than current by modification time, as a
// backup restored with its time kept is.
func backdate(t *testing.T, restored, current string) {
	t.Helper()
	info, err := os.Stat(current)
	if err != nil {
		t.Fatal(err)
	}
	older := info.ModTime().Add(-time.Hour)
	if err := os.Chtimes(restored, older, older); err != nil {
		t.Fatal(err)
	}
}

// writeWrongBackup restores at path a log that is not the one approved,
// older than current, so the break at the link is a hash mismatch.
func writeWrongBackup(t *testing.T, path, current string) {
	t.Helper()
	wrong := approvalNaming("", "")
	wrong.ApprovedBy = "someone else"
	writeChainedLog(t, path, wrong)
	backdate(t, path, current)
}

// TestASupersededCloseRefusedIsRetried: GitHub refusing the close of the
// earlier kind's issue never holds back the new kind's page; the firing
// fails, the refusal is counted, and the next firing closes it.
func TestASupersededCloseRefusedIsRetried(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	ntfyEnv, client := acceptingNtfy(t)
	environment := issuesEnv(url)
	environment["TI_NTFY_TOPIC"], environment["TI_NTFY_SERVER"] = ntfyEnv("TI_NTFY_TOPIC"), ntfyEnv("TI_NTFY_SERVER")
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	state := filepath.Join(dir, "s.json")
	args := []string{"-journal", current, "-state", state, "-channel", "stdout,ntfy,github-issues"}
	now := func() time.Time { return t0.Add(time.Hour) }
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := run(args, env(environment), now, &bytes.Buffer{}, client); err != nil {
		t.Fatal(err)
	}
	writeWrongBackup(t, first, current)
	gh.mu.Lock()
	gh.patchFailures = 1
	gh.mu.Unlock()
	var out bytes.Buffer
	if err := run(args, env(environment), now, &out, client); err == nil {
		t.Fatal("a refused close did not fail the firing")
	}
	if !strings.Contains(out.String(), "final record hash") {
		t.Fatalf("the new kind was not told when the close was refused:\n%s", out.String())
	}
	if open, _ := historyIssues(gh); len(open) != 2 {
		t.Fatalf("%d history issues open after the refused close, want 2", len(open))
	}
	if err := run(args, env(environment), now, &bytes.Buffer{}, client); err != nil {
		t.Fatal(err)
	}
	open, closed := historyIssues(gh)
	if len(open) != 1 || len(closed) != 1 || !slices.ContainsFunc(closed[0].comments, func(c string) bool { return strings.Contains(c, supersededLine) }) {
		t.Fatalf("the retry left %d open and %d closed history issues, want 1 and 1 closed as superseded: %v", len(open), len(closed), closed)
	}
}

// TestASupersededForgetThatCannotBeSavedStillPages: the new kind is told on
// every channel when the forget of the earlier kind cannot be saved, it says
// so, and the firing fails.
func TestASupersededForgetThatCannotBeSavedStillPages(t *testing.T) {
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	stateDir := filepath.Join(dir, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	args := []string{"-journal", current, "-state", filepath.Join(stateDir, "s.json"), "-channel", "stdout,ntfy"}
	now := func() time.Time { return t0.Add(time.Hour) }
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if err := run(args, fakeEnv, now, &bytes.Buffer{}, fakeClient); err != nil {
		t.Fatal(err)
	}
	writeWrongBackup(t, first, current)
	if err := os.Chmod(stateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })
	var out bytes.Buffer
	if err := run(args, fakeEnv, now, &out, fakeClient); err == nil {
		t.Fatal("a forget that could not be saved did not fail the firing")
	}
	if !strings.Contains(out.String(), "final record hash") || !strings.Contains(out.String(), historyStateNotSaved) {
		t.Fatalf("the new kind was not told, or did not say the state was not saved:\n%s", out.String())
	}
	// The failed save marks the account's pages too: each marked page holds
	// the fixed note once, beside the history alert's own sentence, which
	// also says the state could not be saved.
	if marked := strings.Count(out.String(), report.StateNotSavedTitle); marked == 0 || strings.Count(out.String(), stateNotWritten) != marked {
		t.Errorf("want each marked page to hold the fixed note once, got %d titles and %d notes:\n%s", marked, strings.Count(out.String(), stateNotWritten), out.String())
	}
}

// TestABreakThatBecomesAReconciliationInputClosesOnlyTheEarlierKind: an
// unreadable earlier log, found once it reads again to record a
// reconciliation result as an input, is a new incident under its own key,
// whose issue gives only the leave-it advice and withdraws the earlier
// restore advice, and the unreadable kind's issue closes; the same kind is
// not told again, and a break back to unreadable is told afresh, across
// firings that keep their delivery state (AGENTS.md rule 6; ADR 0019,
// "Alerting"; alerts-and-dashboard.md, "The history across restarts").
func TestABreakThatBecomesAReconciliationInputClosesOnlyTheEarlierKind(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	result := event.ReconciliationResultPayload{
		AccountID: "joint", ReconciliationID: "close-snapshot:snap", InputID: "snap",
		Classification: event.ReconciliationMatched, Action: event.ReconciliationActionContinue, Detail: "matched",
	}
	hash := writeChainedLog(t, first, approvalNaming("", ""), journal.Entry{Kind: journal.KindInput,
		Envelope: envelope(t, 0, event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "result:run1", t0, result)})
	backup, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "github-issues"}
	now := func() time.Time { return t0.Add(time.Hour) }
	fire := func() (open, closed []fakeIssue) {
		t.Helper()
		if err := run(args, env(issuesEnv(url)), now, &bytes.Buffer{}, http.DefaultClient); err != nil {
			t.Fatalf("run: %v", err)
		}
		return historyIssues(gh)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if open, closed := fire(); len(open) != 1 || len(closed) != 0 || !strings.Contains(open[0].body, "otherwise restore the named earlier log from a backup") {
		t.Fatalf("unreadable: %d open, %d closed history issues, want 1 with the restore advice and 0: %v", len(open), len(closed), open)
	}
	if err := os.WriteFile(first, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	backdate(t, first, current)
	open, closed := fire()
	if len(open) != 1 || len(closed) != 1 || !strings.Contains(open[0].body, restart.ReconciliationInputReason) {
		t.Fatalf("reconciliation input: %d open, %d closed history issues, want its own open and the unreadable one closed: %v", len(open), len(closed), open)
	}
	for _, w := range []string{"leave it exactly as it is and stop for a person", "If an earlier alert for this link gave restore advice, that advice no longer applies: do not restore over this log"} {
		if !strings.Contains(open[0].body, w) {
			t.Errorf("the reconciliation-input issue lacks %q: %s", w, open[0].body)
		}
	}
	if strings.Contains(open[0].body, "otherwise restore") {
		t.Errorf("the reconciliation-input issue gives the restore advice: %s", open[0].body)
	}
	refused := open[0].number
	for range 2 {
		if open, closed := fire(); len(open) != 1 || len(closed) != 1 || open[0].number != refused {
			t.Fatalf("the same kind again: %d open, %d closed history issues, want issue %d alone open and nothing new: %v %v", len(open), len(closed), refused, open, closed)
		}
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	open, closed = fire()
	if len(open) != 1 || len(closed) != 2 || open[0].number <= refused {
		t.Fatalf("back to unreadable: %d open (%v), %d closed history issues, want a fresh one alone open", len(open), open, len(closed))
	}
	for _, i := range closed {
		if !slices.ContainsFunc(i.comments, func(c string) bool { return strings.Contains(c, supersededLine) }) {
			t.Fatalf("issue %d closed without saying it was superseded: %q", i.number, i.comments)
		}
	}
}

// TestABreakThatBecomesARepeatedKeyClosesOnlyTheEarlierKind: an unreadable
// earlier log's key begins the key of the same link's break once the log is
// found to repeat a key, so the earlier kind is closed by its exact key: the
// current kind's issue is opened once and never closed and opened again at
// the firings after (ADR 0019, "Alerting": once per incident;
// alerts-and-dashboard.md, "The history across restarts").
func TestABreakThatBecomesARepeatedKeyClosesOnlyTheEarlierKind(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	backup, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "github-issues"}
	now := func() time.Time { return t0.Add(time.Hour) }
	fire := func() (open, closed []fakeIssue) {
		t.Helper()
		if err := run(args, env(issuesEnv(url)), now, &bytes.Buffer{}, http.DefaultClient); err != nil {
			t.Fatalf("run: %v", err)
		}
		return historyIssues(gh)
	}
	repeatsKey := func() {
		t.Helper()
		if err := os.WriteFile(first, backup, 0o600); err != nil {
			t.Fatal(err)
		}
		plantRepeatedKey(t, first, t0.Add(-48*time.Hour))
		backdate(t, first, current)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if open, closed := fire(); len(open) != 1 || len(closed) != 0 {
		t.Fatalf("unreadable: %d open, %d closed history issues, want 1 and 0", len(open), len(closed))
	}
	repeatsKey()
	open, closed := fire()
	if len(open) != 1 || len(closed) != 1 || !strings.Contains(open[0].body, "repeats a key") {
		t.Fatalf("repeats a key: %d open, %d closed history issues, want the repeated key's open and the unreadable one closed: %v", len(open), len(closed), open)
	}
	repeated := open[0].number
	for range 2 {
		if open, closed := fire(); len(open) != 1 || len(closed) != 1 || open[0].number != repeated {
			t.Fatalf("the same kind again: %d open, %d closed history issues, want issue %d alone open and nothing new: %v %v", len(open), len(closed), repeated, open, closed)
		}
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	open, closed = fire()
	if len(open) != 1 || len(closed) != 2 || open[0].number <= repeated {
		t.Fatalf("back to unreadable: %d open (%v), %d closed history issues, want a fresh one alone open", len(open), open, len(closed))
	}
	for _, i := range closed {
		if !slices.ContainsFunc(i.comments, func(c string) bool { return strings.Contains(c, supersededLine) }) {
			t.Fatalf("issue %d closed without saying it was superseded: %q", i.number, i.comments)
		}
	}
	if open2, closed2 := fire(); len(open2) != 1 || len(closed2) != 2 || open2[0].number != open[0].number {
		t.Fatalf("unreadable again: %d open, %d closed, want issue %d alone open", len(open2), len(closed2), open[0].number)
	}
}

// TestASupersededBreakThatReturnsWhileGitHubIsSetAsideOpensAFreshIssue: a
// break that changes kind and changes back while GitHub is set aside (its
// token missing) keeps the first issue's close pending, so the first firing
// with GitHub back closes it as current again and the next opens a fresh
// issue that notifies (alerts-and-dashboard.md, "One issue per alert" and
// "How an issue closes").
func TestASupersededBreakThatReturnsWhileGitHubIsSetAsideOpensAFreshIssue(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	ntfyEnv, client := acceptingNtfy(t)
	dir := t.TempDir()
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	args := []string{"-journal", current, "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,github-issues"}
	now := func() time.Time { return t0.Add(time.Hour) }
	fire := func(aside bool) {
		t.Helper()
		environment := issuesEnv(url)
		environment["TI_NTFY_TOPIC"], environment["TI_NTFY_SERVER"] = ntfyEnv("TI_NTFY_TOPIC"), ntfyEnv("TI_NTFY_SERVER")
		if aside {
			environment["TI_GITHUB_ISSUES_TOKEN"] = ""
		}
		if err := run(args, env(environment), now, io.Discard, client); aside != (err != nil) {
			t.Fatalf("run error = %v with GitHub set aside = %v", err, aside)
		}
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	fire(false)
	writeWrongBackup(t, first, current)
	fire(true)
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	fire(true)
	fire(false)
	open, closed := historyIssues(gh)
	if len(open) != 0 || len(closed) != 1 || !slices.ContainsFunc(closed[0].comments, func(c string) bool { return strings.Contains(c, currentAgainLine) }) {
		t.Fatalf("GitHub back: %d open and %d closed history issues, want the first closed as current again: %v", len(open), len(closed), closed)
	}
	fire(false)
	if open, closed := historyIssues(gh); len(open) != 1 || len(closed) != 1 {
		t.Fatalf("the next firing left %d open and %d closed history issues, want a fresh one open", len(open), len(closed))
	}
}

// unrecordedSupersededClose brings a link to a break of a new kind, told
// everywhere, whose earlier kind's phone records are forgotten but whose
// issue is open with no pending close on record (a state saved before closes
// were kept pending), with the firings so far on channels. fire runs the next
// firing on its channels, written to out, later than those;
// atClose is the state file as GitHub is first asked to close an issue once
// watch is set.
func unrecordedSupersededClose(t *testing.T, channels string) (b *asideBench, fire func(channels string, out io.Writer, later time.Duration) error, watch *bool, atClose *[]byte) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "s.json")
	atClose, watch = new([]byte), new(bool)
	b = closeBench(t, state, func(raw []byte) {
		if *watch && *atClose == nil {
			*atClose = raw
		}
	})
	first := filepath.Join(dir, "run1.log")
	hash := writeChainedLog(t, first, approvalNaming("", ""))
	current := filepath.Join(dir, "run2.log")
	writeChainedLog(t, current, approvalNaming("run1.log", hash))
	fire = func(on string, out io.Writer, later time.Duration) error {
		args := []string{"-journal", current, "-state", state, "-channel", on}
		return run(args, env(b.settings(false)), func() time.Time { return t0.Add(time.Hour + later) }, out, &http.Client{Transport: b})
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	ranAs(t, false, fire(channels, io.Discard, 0))
	writeWrongBackup(t, first, current)
	b.gh.mu.Lock()
	b.gh.patchFailures = 1
	b.gh.mu.Unlock()
	if err := fire(channels, io.Discard, 0); err == nil {
		t.Fatal("a refused close did not fail the firing")
	}
	st, err := loadFiringState(state)
	if err != nil {
		t.Fatal(err)
	}
	pending := 0
	for k := range st.repeats {
		if strings.HasPrefix(k, closeTriesKey("")) {
			delete(st.repeats, k)
			pending++
		}
	}
	if pending != 1 {
		t.Fatalf("want the earlier kind's close pending once, got %v", st.repeats)
	}
	if err := saveState(state, st.seen, st.sent, st.repeats, st.baselines); err != nil {
		t.Fatal(err)
	}
	return b, fire, watch, atClose
}

// TestASupersededCloseLeftUnrecordedIsSavedPendingBeforeTheClose: a quiet
// firing on that link saves the zero-try close before GitHub is asked to
// close the issue, so a stop right after the close cannot lose it
// (alerts-and-dashboard.md, "One issue per alert" and "How an issue
// closes").
func TestASupersededCloseLeftUnrecordedIsSavedPendingBeforeTheClose(t *testing.T) {
	b, fire, watch, atClose := unrecordedSupersededClose(t, "ntfy,github-issues")
	*watch = true
	ranAs(t, false, fire("ntfy,github-issues", io.Discard, 0))
	*watch = false
	if *atClose == nil {
		t.Fatal("GitHub was never asked to close the earlier kind's issue")
	}
	if open, closed := historyIssues(b.gh); len(open) != 1 || len(closed) != 1 {
		t.Fatalf("%d open and %d closed history issues, want the earlier kind closed", len(open), len(closed))
	}
	var at delivered
	if err := json.Unmarshal(*atClose, &at); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(slices.Collect(maps.Keys(at.Repeats)), func(k string) bool { return strings.HasPrefix(k, closeTriesKey("")) && at.Repeats[k] == 0 }) {
		t.Fatalf("the state saved before the close holds no pending close: %v", at.Repeats)
	}
}

// TestAnUnsavedPendingCloseAloneDoesNotSayTheEarlierAlertMayReturn: when
// only the close was left to save at that link and the save fails, the
// break's page to a channel added then says the state could not be saved,
// but not that the earlier
// kind's alert may be sent again, since its forget was saved before (ADR
// 0019, "Alerting": a state that cannot be saved is said).
func TestAnUnsavedPendingCloseAloneDoesNotSayTheEarlierAlertMayReturn(t *testing.T) {
	_, fire, _, _ := unrecordedSupersededClose(t, "github-issues")
	saved := syncFile
	syncFile = func(*os.File) error { return errors.New("disk full") }
	var out bytes.Buffer
	err := fire("stdout,ntfy,github-issues", &out, 0)
	syncFile = saved
	if err == nil {
		t.Fatal("a firing whose saves failed did not fail")
	}
	if !strings.Contains(out.String(), "final record hash") || !strings.Contains(out.String(), stateNotWritten) {
		t.Fatalf("the break was not told with its state not saved:\n%s", out.String())
	}
	if strings.Contains(out.String(), historyStateNotSaved) {
		t.Fatalf("the break says its earlier alert may be sent again, though only the close was unsaved:\n%s", out.String())
	}
}
