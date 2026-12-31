package report_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
)

// twoRuns is a first run closing on sessions 0 to 2 and the run after it,
// started fresh, closing on sessions 3 and 4: synthetic prices.
func twoRuns(t *testing.T) (first, second []event.Envelope) {
	f := newStream(t)
	for n, net := range []float64{4000, 4040, 4100} {
		f.bar(n, "SPY", 100+float64(n))
		f.snapshot(n, net, 39)
	}
	f.engineState(2, event.EngineStateHalted, "test")
	s := newStream(t)
	for i, net := range []float64{4200, 4300} {
		n := i + 3
		s.bar(n, "SPY", 100+float64(n))
		s.snapshot(n, net, 39)
	}
	return f.out, s.out
}

// TestSummarizeAcrossRunsPairsPointsFromTheFirstRun: the equity comparison
// spans both logs, its first paired point is the first run's first close,
// and the day's figures still compare the last two points.
func TestSummarizeAcrossRunsPairsPointsFromTheFirstRun(t *testing.T) {
	first, second := twoRuns(t)
	got, err := report.SummarizeWithHistory(report.History{Earlier: first}, second, day(4).Format("2006-01-02"), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	e := got.Equity
	if !e.Available || len(e.Points) != 5 {
		t.Fatalf("equity = %+v, want five paired points across both runs", e)
	}
	if e.StartDate != day(0).Format("2006-01-02") || e.EndDate != day(4).Format("2006-01-02") {
		t.Fatalf("equity runs %s to %s, want the first run's first close to the second run's last", e.StartDate, e.EndDate)
	}
	if !near(e.AccountReturn, 4300.0/4000-1) || !near(e.BenchmarkReturn, 104.0/100-1) {
		t.Fatalf("returns = %v, %v", e.AccountReturn, e.BenchmarkReturn)
	}
	if !e.DayAvailable || e.DayStartDate != day(3).Format("2006-01-02") || !near(e.DayAccountReturn, 4300.0/4200-1) {
		t.Fatalf("day figures = %+v", e)
	}
}

// TestSummarizeAcrossRunsKeepsTheCurrentRunsOwnMeaning: the engine state, the
// holdings and the rejected-input count are the current run's, not the
// history's: a fresh run starts Normal even if the one before ended Halted.
func TestSummarizeAcrossRunsKeepsTheCurrentRunsOwnMeaning(t *testing.T) {
	first, second := twoRuns(t)
	got, err := report.SummarizeWithHistory(report.History{Earlier: first}, second, day(4).Format("2006-01-02"), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	if got.EngineState != report.StateNormal {
		t.Fatalf("engine state = %s, want the current run's", got.EngineState)
	}
	if got.NetLiquidation != 4300 || got.RejectedInputs != 0 {
		t.Fatalf("summary = %+v", got)
	}
	alone, _ := report.Summarize(second, day(4).Format("2006-01-02"), "SPY")
	if alone.Equity.StartDate != day(3).Format("2006-01-02") {
		t.Fatalf("without the history the comparison starts at the current run's first close: %+v", alone.Equity)
	}
}

// TestEarlierRunsFeedOnlyWhatTheCurrentRunWouldRead: an earlier record after
// the summary's date, an equity-only snapshot, another account's snapshot
// and one not later than the last taken move no point.
func TestEarlierRunsFeedOnlyWhatTheCurrentRunWouldRead(t *testing.T) {
	first, second := twoRuns(t)
	noise := newStreamFor(t, "other")
	noise.snapshot(1, 9999, 1)
	noise.bar(9, "SPY", 500)
	noise.snapshot(9, 9999, 1)
	own := newStream(t)
	own.snapshot(0, 1234, 1) // not later than the last taken
	own.add(event.AccountSnapshotEventType, event.AccountSnapshotSchemaVersion, "equity-only", day(1), event.AccountSnapshotPayload{})
	history := append(append([]event.Envelope{}, first...), noise.out[1:]...)
	history = append(history, own.out[1:]...)
	got, err := report.SummarizeWithHistory(report.History{Earlier: history}, second, day(4).Format("2006-01-02"), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Equity.Points) != 5 || !near(got.Equity.AccountReturn, 4300.0/4000-1) {
		t.Fatalf("equity = %+v", got.Equity)
	}
}

// TestABrokenChainNamesBothLogsInTheEquityComparison: the comparison runs
// over the intact runs and says where the chain broke, naming both logs;
// the text summary gives that one line in place of the comparison, and the
// day's figures as before.
func TestABrokenChainNamesBothLogsInTheEquityComparison(t *testing.T) {
	_, second := twoRuns(t)
	broken := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Reason: "that log cannot be read", Intact: []restart.Link{{Name: "run2.log"}}}
	got, err := report.SummarizeWithHistory(report.History{Broken: broken}, second, day(4).Format("2006-01-02"), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	e := got.Equity
	if e.HistoryUnavailable != "history unavailable: the chain of runs is broken between run2.log and run1.log" || e.HistoryStartsAt != "run2.log" {
		t.Fatalf("equity = %+v", e)
	}
	if !e.Available || e.StartDate != day(3).Format("2006-01-02") || got.NetLiquidation != 4300 {
		t.Fatalf("the intact run's figures are gone: %+v", got)
	}
	// The summary gives the comparison over the intact runs the page shows,
	// with the break named above it.
	text := report.RenderText(got)
	broke := strings.Index(text, "Equity vs SPY: history unavailable: the chain of runs is broken between run2.log and run1.log\n")
	over := strings.Index(text, "Equity vs SPY, from run2.log, the first intact run it includes, "+day(3).Format("2006-01-02")+" to "+day(4).Format("2006-01-02")+", time-weighted: account ")
	if broke < 0 || over < broke || !strings.Contains(text, "Day, "+day(3).Format("2006-01-02")) {
		t.Fatalf("text:\n%s", text)
	}
	if line := report.HistoryUnavailable(&restart.ChainError{Run: "run2.log"}); line != "history unavailable: the chain of runs is broken at run2.log" {
		t.Fatalf("a break at one log reads %q", line)
	}
}

// TestHistoryUnavailableAlertIsOneIncidentPerBreak: the owner learns of a
// broken chain once, by the reporter's once-only delivery, with the remedy;
// the same link broken for another reason, a restored log whose hash does
// not match, is another incident.
func TestHistoryUnavailableAlertIsOneIncidentPerBreak(t *testing.T) {
	broken := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: "that log cannot be read"}
	a := report.HistoryUnavailableAlert("joint", report.History{Broken: broken}, day(1))
	again := report.HistoryUnavailableAlert("joint", report.History{Broken: broken}, day(2))
	if a.Key != again.Key || a.Repeat || a.Kind != report.KindHistoryUnavailable || a.Severity != report.Routine {
		t.Fatalf("alert = %+v, again = %+v", a, again)
	}
	mismatch := *broken
	mismatch.Cause = restart.CauseHashMismatch
	if other := report.HistoryUnavailableAlert("joint", report.History{Broken: &mismatch}, day(2)); other.Key == a.Key {
		t.Fatalf("a break of another cause at the same link shares the key %q", a.Key)
	}
	if !strings.HasPrefix(a.Key, report.HistoryUnavailableKeyPrefix("joint")) {
		t.Fatalf("key %q does not begin with the account's prefix", a.Key)
	}
	for _, w := range []string{"run2.log", "run1.log", "backup", "quarantine", "incident alerts", "daily summary", "modification time"} {
		if !strings.Contains(a.Title+" "+a.Body, w) {
			t.Errorf("alert lacks %q: %s / %s", w, a.Title, a.Body)
		}
	}
}

// TestARepeatedKeyBreakIsANewIncidentAtTheSameLink: an earlier log that
// repeats a key shares its cause with an ordinary unreadable one, but its
// remedy is the opposite (leave it, never restore over it: AGENTS.md rule 6),
// so a break whose reason becomes a repeated key is told afresh, not dropped
// as the incident already delivered with the restore advice.
func TestARepeatedKeyBreakIsANewIncidentAtTheSameLink(t *testing.T) {
	unreadable := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: "that log cannot be read (torn line)"}
	repeats := *unreadable
	repeats.Reason = restart.RepeatedKeyReason + " (line 2, at envelope): it must be left exactly as it is"
	first := report.HistoryUnavailableAlert("joint", report.History{Broken: unreadable}, day(1))
	later := report.HistoryUnavailableAlert("joint", report.History{Broken: &repeats}, day(2))
	if later.Key == first.Key {
		t.Fatalf("a repeated-key break shares the unreadable break's key %q", first.Key)
	}
	if !strings.HasPrefix(later.Key, report.HistoryUnavailableKeyPrefix("joint")) {
		t.Fatalf("key %q does not begin with the account's prefix", later.Key)
	}
	seen := map[string]bool{first.Key: true}
	if fresh := report.Fresh([]report.Alert{later}, seen); len(fresh) != 1 {
		t.Fatalf("the repeated-key break after the unreadable one is not fresh: %+v", fresh)
	}
	again := report.HistoryUnavailableAlert("joint", report.History{Broken: &repeats}, day(3))
	if again.Key != later.Key {
		t.Fatalf("the same repeated-key break changed key: %q then %q", later.Key, again.Key)
	}
}

// TestAReconciliationInputBreakIsANewIncidentAtTheSameLink: an earlier log
// refused for a reconciliation result recorded as an input shares its cause
// with an ordinary unreadable one, but its remedy is the opposite (leave it,
// never restore over it: AGENTS.md rule 6), so a break whose reason becomes
// that refusal, or stops being it, is told afresh under its own key, apart
// from the repeated-key break's too.
func TestAReconciliationInputBreakIsANewIncidentAtTheSameLink(t *testing.T) {
	unreadable := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: "that log cannot be read (torn line)"}
	input := *unreadable
	input.Reason = restart.ReconciliationInputReason + " (result:run1): no backup mends it"
	repeats := *unreadable
	repeats.Reason = restart.RepeatedKeyReason + " (line 2, at envelope)"
	first := report.HistoryUnavailableAlert("joint", report.History{Broken: unreadable}, day(1))
	later := report.HistoryUnavailableAlert("joint", report.History{Broken: &input}, day(2))
	other := report.HistoryUnavailableAlert("joint", report.History{Broken: &repeats}, day(2))
	if later.Key == first.Key || later.Key == other.Key {
		t.Fatalf("the reconciliation-input break's key %q is the unreadable break's %q or the repeated key's %q", later.Key, first.Key, other.Key)
	}
	if !strings.HasPrefix(later.Key, report.HistoryUnavailableKeyPrefix("joint")) {
		t.Fatalf("key %q does not begin with the account's prefix", later.Key)
	}
	if fresh := report.Fresh([]report.Alert{later}, map[string]bool{first.Key: true}); len(fresh) != 1 {
		t.Fatalf("the reconciliation-input break after the unreadable one is not fresh: %+v", fresh)
	}
	if fresh := report.Fresh([]report.Alert{first}, map[string]bool{later.Key: true}); len(fresh) != 1 {
		t.Fatalf("the unreadable break after the reconciliation-input one is not fresh: %+v", fresh)
	}
	if again := report.HistoryUnavailableAlert("joint", report.History{Broken: &input}, day(3)); again.Key != later.Key {
		t.Fatalf("the same reconciliation-input break changed key: %q then %q", later.Key, again.Key)
	}
}

// TestARepeatedKeyBreakGivesOnlyTheLeaveItRemedy: a break the chain tells
// as an earlier log that repeats a key carries no restore advice at all, as
// that log is evidence never restored over (AGENTS.md rule 6;
// docs/runbooks/durable-log.md, "A log that repeats a key"); an ordinary
// unreadable earlier log keeps the remedy that tells the cases apart.
func TestARepeatedKeyBreakGivesOnlyTheLeaveItRemedy(t *testing.T) {
	repeats := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: restart.RepeatedKeyReason + " (line 2, at envelope): it must be left exactly as it is"}
	a := report.HistoryUnavailableAlert("joint", report.History{Broken: repeats}, day(1))
	for _, w := range []string{"leave it exactly as it is and stop for a person", "never restore over it", `docs/runbooks/durable-log.md, "A log that repeats a key"`} {
		if !strings.Contains(a.Body, w) {
			t.Errorf("the repeated-key body lacks %q: %s", w, a.Body)
		}
	}
	for _, never := range []string{"from a backup", "rsync", "cp -p", "chown", "If the reason says", "otherwise restore"} {
		if strings.Contains(a.Body, never) {
			t.Errorf("the repeated-key body says %q: %s", never, a.Body)
		}
	}
	unreadable := *repeats
	unreadable.Reason = "that log cannot be read (torn line)"
	b := report.HistoryUnavailableAlert("joint", report.History{Broken: &unreadable}, day(1))
	for _, w := range []string{"If the reason says the earlier log repeats a key, leave it exactly as it is", "otherwise restore the named earlier log from a backup", "sudo rsync -a --chown=ti-trader:ti-trader", "Never put back a log moved into quarantine."} {
		if !strings.Contains(b.Body, w) {
			t.Errorf("the unreadable body lacks %q: %s", w, b.Body)
		}
	}
}

// TestTheModeBoundaryIsNamedInTheComparison: a history that starts at the
// first run of the current mode says so on the page and in the summary.
func TestTheModeBoundaryIsNamedInTheComparison(t *testing.T) {
	_, second := twoRuns(t)
	h := report.History{Since: &report.ModeStart{Log: "run2.log", Mode: event.TradingModePaper, Date: day(3).Format("2006-01-02")}}
	got, err := report.SummarizeWithHistory(h, second, day(4).Format("2006-01-02"), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	want := "history since " + day(3).Format("2006-01-02") + ", the first paper run"
	if got.Equity.HistorySince != want {
		t.Fatalf("since = %q, want %q", got.Equity.HistorySince, want)
	}
	if text := report.RenderText(got); !strings.Contains(text, "Equity vs SPY: "+want+"\n") {
		t.Fatalf("text:\n%s", text)
	}
}

// TestARestoredLogNewerThanTheCurrentRunIsOneRoutineAlert: a log restored
// without its modification time is named, with the current run, once.
func TestARestoredLogNewerThanTheCurrentRunIsOneRoutineAlert(t *testing.T) {
	a := report.RestoredLogNewerAlert("joint", "run1.log", "run3.log", day(1))
	again := report.RestoredLogNewerAlert("joint", "run1.log", "run3.log", day(2))
	if a.Key != again.Key || a.Repeat || a.Kind != report.KindRestoredLogNewer || a.Severity != report.Routine {
		t.Fatalf("alert = %+v, again = %+v", a, again)
	}
	line := "run1.log looks newer than the current run run3.log; fix its modification time before the next restart"
	if report.RestoredLogNewer("run1.log", "run3.log") != line || !strings.Contains(a.Body, line) || !strings.Contains(a.Title, "joint") {
		t.Fatalf("alert = %+v", a)
	}
}

// TestAStartInProgressIsNamedInTheComparison: a run still starting has no
// history yet, and the page and the summary say so.
func TestAStartInProgressIsNamedInTheComparison(t *testing.T) {
	_, second := twoRuns(t)
	got, err := report.SummarizeWithHistory(report.History{Starting: true}, second, day(4).Format("2006-01-02"), "SPY")
	if err != nil {
		t.Fatal(err)
	}
	const want = "the run is starting; no history yet"
	if got.Equity.HistoryStarting != want || got.Equity.HistoryUnavailable != "" {
		t.Fatalf("equity = %+v", got.Equity)
	}
	if text := report.RenderText(got); !strings.Contains(text, "Equity vs SPY: "+want+"\n") {
		t.Fatalf("text:\n%s", text)
	}
}

// TestHistoryUnavailablePutsTheRepeatedKeyCaseBeforeAnyRestoreAdvice: the
// what-to-do and Pushover lines, fixed per title, open with the every-alert
// opener, and after its "; otherwise " put the repeated-key case first, with
// the same forbidden list as the alert for a log in the engine's folder that
// repeats a key, before the restore advice, which is only for a log that
// does not repeat a key; the alert itself, which knows the case, gives that
// forbidden list and no restore advice (AGENTS.md rule 6;
// docs/runbooks/durable-log.md, "A log that repeats a key";
// alerts-and-dashboard.md, "Pushover details"). The reason for that log
// begins restart.RepeatedKeyReason (the reporter's case table checks the
// real chain's reason).
func TestHistoryUnavailablePutsTheRepeatedKeyCaseBeforeAnyRestoreAdvice(t *testing.T) {
	broken := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: "that log repeats a key (line 2, at envelope.id)"}
	a := report.HistoryUnavailableAlert("joint", report.History{Broken: broken}, day(1))
	const guard = "if the reason says the earlier log repeats a key, leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it"
	for what, text := range map[string]string{"alert": a.Body, "what to do": report.WhatToDo(a.Title), "pushover": report.WhatToDoAbout(a)} {
		remedy, opens, otherwise := text, guard, true
		if what != "alert" {
			// The every-alert opener comes first and has no "; otherwise ".
			var found bool
			if _, remedy, found = strings.Cut(text, "; otherwise "); !found {
				t.Errorf("%s does not open with the every-alert opener: %s", what, text)
			}
		}
		if what == "alert" {
			// The reason, quoted before the remedy, is not advice.
			_, remedy, _ = strings.Cut(text, "unaffected. ")
			opens, otherwise = "The earlier log repeats a key, so leave it exactly as it is and stop for a person: never restore over it, edit, delete, resume, move or quarantine it", false
		}
		at := strings.Index(remedy, opens)
		if at != 0 || !strings.Contains(remedy, `docs/runbooks/durable-log.md, "A log that repeats a key"`) || strings.Contains(remedy, "otherwise") != otherwise {
			t.Errorf("%s does not open with the repeated-key case and its full forbidden list: %s", what, text)
		}
	}
}

// TestHistoryUnavailableAtALogItselfNeverAdvisesARestore: a break at a log
// itself (its own approval misplaced, its identity, no approval, a current
// log that does not read) names no earlier log, so the alert gives no
// restore advice at all: keep that log unchanged and stop for a person
// (docs/manual/restart.md; AGENTS.md rule 6), except an IRA log whose run
// refused its approval and accepted none, which takes restart.md's row for
// that refusal (alerts-and-dashboard.md, "The history across restarts").
// The what-to-do and Pushover lines, fixed per title, say so before any
// restore advice, and leave the exception to the full text: their default is
// the stop, and they name no restart.md row, which every full text at a log
// itself cites.
func TestHistoryUnavailableAtALogItselfNeverAdvisesARestore(t *testing.T) {
	for _, cause := range []string{restart.CauseApproval, restart.CauseIdentity, restart.CauseUnapproved, restart.CauseUnreadable} {
		broken := &restart.ChainError{Run: "run2.log", Cause: cause, Reason: "keep the log unchanged and stop for a person (docs/manual/restart.md)"}
		a := report.HistoryUnavailableAlert("joint", report.History{Broken: broken}, day(1))
		if strings.Contains(strings.ToLower(a.Body), "restore") || !strings.Contains(a.Body, "keep run2.log unchanged and stop for a person (docs/manual/restart.md), unless the reason says its run refused its approval and accepted none: then follow restart.md's row for that refusal") {
			t.Errorf("%s: alert at the log itself advises a restore or no stop: %s", cause, a.Body)
		}
		for what, text := range map[string]string{"what to do": report.WhatToDo(a.Title), "pushover": report.WhatToDoAbout(a)} {
			stop := strings.Index(text, "if the full text names no earlier log, keep the log it names unchanged and stop for a person, unless the full text says otherwise")
			if stop < 0 || strings.Index(text, "restore the earlier log") < stop {
				t.Errorf("%s: %s does not put the break at a log itself before restore advice: %s", cause, what, text)
			}
			if strings.Contains(text, "restart.md") {
				t.Errorf("%s: %s names restart.md, which every full text at a log itself cites, so it cannot mark the exception: %s", cause, what, text)
			}
		}
	}
}

// TestHistoryUnavailableAlertWithdrawsTheEarlierKindAtItsLink: every
// history-unavailable body says that an earlier alert of another kind for
// the same link is withdrawn, and a break whose earlier log repeats a key
// says that earlier restore advice no longer applies; neither claims the
// close is done, since it runs after the send (alerts-and-dashboard.md,
// "The history across restarts").
func TestHistoryUnavailableAlertWithdrawsTheEarlierKindAtItsLink(t *testing.T) {
	for name, broken := range map[string]*restart.ChainError{
		"unreadable":           {Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: "that log cannot be read"},
		"hash mismatch":        {Run: "run2.log", Previous: "run1.log", Cause: restart.CauseHashMismatch, Reason: "not the log approved"},
		"at a log":             {Run: "run2.log", Cause: restart.CauseApproval, Reason: "two approvals"},
		"repeats a key":        {Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: restart.RepeatedKeyReason},
		"reconciliation input": {Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: restart.ReconciliationInputReason},
	} {
		body := report.HistoryUnavailableAlert("joint", report.History{Broken: broken}, day(1)).Body
		if !strings.Contains(body, report.HistoryEarlierKindWithdrawn) {
			t.Errorf("%s: the body does not withdraw the earlier kind's alert: %q", name, body)
		}
		if strings.Contains(body, "has been closed") || strings.Contains(body, "is closed.") {
			t.Errorf("%s: the body claims the close is done: %q", name, body)
		}
		restore := strings.Contains(body, "If an earlier alert for this link gave restore advice, that advice no longer applies: do not restore over this log")
		if want := restart.RepeatsKey(broken) || restart.RecordsReconciliationAsInput(broken); restore != want {
			t.Errorf("%s: the restore-advice sentence is there = %v, want %v", name, restore, want)
		}
	}
}

// TestHistorySupersededKeysAreTheLinksOtherKeysExactly: the keys withdrawn
// by a break are every other kind's key at exactly its link, never its own,
// even where its own key begins with another's (an unreadable earlier log
// and one that repeats a key), and never another link's or account's.
func TestHistorySupersededKeysAreTheLinksOtherKeysExactly(t *testing.T) {
	u := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: "that log cannot be read"}
	r := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: restart.RepeatedKeyReason}
	h := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseHashMismatch, Reason: "not the log approved"}
	c := &restart.ChainError{Run: "run2.log", Previous: "run1.log", Cause: restart.CauseUnreadable, Reason: restart.ReconciliationInputReason}
	key := func(b *restart.ChainError) string {
		return report.HistoryUnavailableAlert("joint", report.History{Broken: b}, day(1)).Key
	}
	for _, current := range []*restart.ChainError{u, r, h, c} {
		keys := report.HistorySupersededKeys("joint", current)
		for _, other := range []*restart.ChainError{u, r, h, c} {
			want := other != current
			if got := slices.Contains(keys, key(other)); got != want {
				t.Errorf("current %s: superseded keys hold %s = %v, want %v", key(current), key(other), got, want)
			}
		}
		for _, k := range keys {
			if !strings.HasPrefix(k, report.HistoryUnavailableKeyPrefix("joint")+"run2.log:run1.log:") {
				t.Errorf("current %s: %s is not at its link", key(current), k)
			}
		}
		if len(keys) != 3*len(report.HistoryCauses)-1 {
			t.Errorf("current %s: %d superseded keys, want %d", key(current), len(keys), 3*len(report.HistoryCauses)-1)
		}
	}
}

// TestHistoryCausesHoldEveryCauseOfABrokenChain: every Cause constant
// internal/restart declares is in report.HistoryCauses, so a cause added
// there is listed among a link's keys and its alert is withdrawn when the
// break changes kind (alerts-and-dashboard.md, "The history across
// restarts").
func TestHistoryCausesHoldEveryCauseOfABrokenChain(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "restart", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("restart's sources: %v, %v", files, err)
	}
	found := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				for i, name := range spec.(*ast.ValueSpec).Names {
					if !strings.HasPrefix(name.Name, "Cause") {
						continue
					}
					lit, ok := spec.(*ast.ValueSpec).Values[i].(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s is not a string literal", name.Name)
					}
					value, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					found++
					if !slices.Contains(report.HistoryCauses, value) {
						t.Errorf("restart.%s (%q) is not in report.HistoryCauses", name.Name, value)
					}
				}
			}
		}
	}
	if found != len(report.HistoryCauses) {
		t.Errorf("restart declares %d causes, report.HistoryCauses lists %d", found, len(report.HistoryCauses))
	}
}
