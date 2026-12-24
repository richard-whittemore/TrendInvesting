package main

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A close-retry record is an instruction to close an issue, so only one of an
// alert family closeForgotten closes, with the tracker's record of that
// alert, is taken; any other is refused and closes nothing (ADR 0019,
// "Alerting"; docs/manual/alerts-and-dashboard.md, "Alerts as GitHub
// Issues").

// haltedEngineStateKey is the key a Halted engine-state alert of the joint
// account takes (report: engineStateKey, the state, reason and scope, then
// the event time and the account).
const haltedEngineStateKey = "engine-state:Halted:risk-limit-breached:||:2024-01-02T21:00:00Z@joint"

// A damaged state whose close-retry record names an active Halted incident
// does not close that incident's issue, and the refusal is reported.
func TestACloseRetryNamingAnActiveIncidentIsRefused(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	s := githubChannel(t, url, 5*time.Second)
	a := haltAlert()
	a.Key = haltedEngineStateKey
	seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
	s.records = repeats
	if err := deliver([]sender{s}, a, seen, sent, repeats, t0, time.Minute, func() error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	repeats[closeTriesKey(a.Key)] = 1
	err := closeForgotten([]sender{s}, nil, seen, seen, sent, repeats)
	if err == nil || !strings.Contains(err.Error(), refusedCloseRetry(a.Key)) || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err = %v, want a refusal naming the close-retry record", err)
	}
	issues := gh.snapshot()
	if len(issues) != 1 || !issues[0].open || commentsOf(issues) != 0 {
		t.Fatalf("%d issues, open=%v, %d comments: the active incident's issue must stay open with nothing posted", len(issues), len(issues) == 1 && issues[0].open, commentsOf(issues))
	}
	if !seen[channelKey(issuesChannel, a.Key)] {
		t.Fatal("the active incident's delivery record was dropped")
	}
	// The refused record is kept, in the state the firing saves, so the next
	// firing refuses it again rather than forgetting the damage.
	path := filepath.Join(t.TempDir(), "state.json")
	if err := saveState(path, seen, sent, repeats, nil); err != nil {
		t.Fatal(err)
	}
	_, _, saved, _, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := saved[closeTriesKey(a.Key)]; !ok {
		t.Fatal("the refused close-retry record was not kept in the saved state")
	}
}

// A close-retry record of a forgotten family with no record that the tracker
// took that alert is refused, and closes nothing.
func TestACloseRetryWithNoDeliveryRecordIsRefused(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	s := githubChannel(t, url, 5*time.Second)
	a := haltAlert()
	a.Key, a.Repeat = report.HistoryUnavailableKeyPrefix("joint")+"7", false
	seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
	s.records = repeats
	if err := deliver([]sender{s}, a, seen, sent, repeats, t0, time.Minute, func() error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	delete(seen, channelKey(issuesChannel, a.Key))
	repeats[closeTriesKey(a.Key)] = 1
	err := closeForgotten([]sender{s}, nil, seen, seen, sent, repeats)
	if err == nil || !strings.Contains(err.Error(), refusedCloseRetry(a.Key)) || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err = %v, want a refusal naming the close-retry record", err)
	}
	if issues := gh.snapshot(); len(issues) != 1 || !issues[0].open {
		t.Fatal("a close-retry record with no delivery record closed an issue")
	}
}

// A close-retry record of a history-unavailable alert the tracker took still
// closes its issue, at a firing that forgets nothing.
func TestALegitimateCloseRetryStillCloses(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	s := githubChannel(t, url, 5*time.Second)
	a := haltAlert()
	a.Key, a.Repeat = report.HistoryUnavailableKeyPrefix("joint")+"7", false
	seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
	s.records = repeats
	if err := deliver([]sender{s}, a, seen, sent, repeats, t0, time.Minute, func() error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	repeats[closeTriesKey(a.Key)] = 1
	if err := closeForgotten([]sender{s}, nil, seen, seen, sent, repeats); err != nil {
		t.Fatal(err)
	}
	if issues := gh.snapshot(); len(issues) != 1 || issues[0].open {
		t.Fatal("a legitimate close retry did not close its issue")
	}
	if seen[channelKey(issuesChannel, a.Key)] {
		t.Fatal("the closed alert's record was kept")
	}
	if _, ok := repeats[closeTriesKey(a.Key)]; ok {
		t.Fatal("the close-retry record was kept after the close")
	}
}

// Every family closeForgotten is given passes the check, and its close-retry
// record still closes its issue: a history-unavailable and a
// restored-log-newer alert of an account, an instance's incomplete-read page
// and its unreadable-record notice.
func TestACloseRetryOfEachForgottenFamilyStillCloses(t *testing.T) {
	for _, key := range []string{
		report.HistoryUnavailableKeyPrefix("joint") + "7",
		report.RestoredLogNewerKeyPrefix("joint") + "a.log:b.log",
		report.IncompleteReadKeyPrefix("joint") + "2024-01-02T15:00:00Z",
		report.IncompleteReadUnreadableKeyPrefix("joint"),
	} {
		t.Run(key, func(t *testing.T) {
			gh := &fakeGitHub{}
			url := fakeGitHubServer(t, gh)
			s := githubChannel(t, url, 5*time.Second)
			a := haltAlert()
			a.Key, a.Repeat = key, false
			seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
			s.records = repeats
			if err := deliver([]sender{s}, a, seen, sent, repeats, t0, time.Minute, func() error { return nil }, nil); err != nil {
				t.Fatal(err)
			}
			repeats[closeTriesKey(key)] = 1
			if err := closeForgotten([]sender{s}, nil, seen, seen, sent, repeats); err != nil {
				t.Fatalf("a retried close of a forgotten family was refused: %v", err)
			}
			if issues := gh.snapshot(); len(issues) != 1 || issues[0].open {
				t.Fatal("the retried close did not close its issue")
			}
			if _, ok := repeats[closeTriesKey(key)]; ok || seen[channelKey(issuesChannel, key)] {
				t.Fatal("the closed alert's records were kept")
			}
		})
	}
}

// The family check goes by each family's whole name: a key that only begins
// like one, or of another family, is not a retried close.
func TestOnlyAForgottenFamilysKeyIsARetriedClose(t *testing.T) {
	for key, want := range map[string]bool{
		report.HistoryUnavailableKeyPrefix("joint") + "7":                true,
		report.RestoredLogNewerKeyPrefix("joint") + "a.log:b.log":        true,
		report.IncompleteReadKeyPrefix("joint") + "2024-01-02T15:00:00Z": true,
		report.IncompleteReadUnreadableKeyPrefix("joint"):                true,
		"incomplete-readx:joint:2024-01-02T15:00:00Z":                    false,
		"incomplete-read-unreadablex:joint":                              false,
		"history-unavailablex:joint:7":                                   false,
		"restored-log-newer":                                             false,
		haltedEngineStateKey:                                             false,
	} {
		if got := closeRetried(key); got != want {
			t.Errorf("closeRetried(%q) = %v, want %v", key, got, want)
		}
	}
}

// A close-retry record of a due incomplete-read page that the tracker had not
// taken when the firing began is refused, through the whole firing: the page
// is delivered, its new issue is not closed by its own fresh delivery record,
// and the refused record is kept in the saved state.
func TestAFreshDeliveryDoesNotLegitimizeAnOrphanedCloseRetry(t *testing.T) {
	gh := &fakeGitHub{}
	url := fakeGitHubServer(t, gh)
	dir := t.TempDir()
	record := filepath.Join(dir, "pending.json.incomplete-read")
	started := t0.Add(30 * time.Minute)
	writeEpisode(t, record, started, "")
	at := started.Add(60 * time.Minute)
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	paged, err := report.IncompleteReadAlerts("boost", raw, at)
	if err != nil || len(paged) != 1 {
		t.Fatalf("the episode calls for %d pages (%v), want 1", len(paged), err)
	}
	key := paged[0].Key
	state := filepath.Join(dir, "s.json")
	if err := saveState(state, map[string]bool{}, map[string]time.Time{}, map[string]int{closeTriesKey(key): 1}, map[string]time.Time{}); err != nil {
		t.Fatal(err)
	}
	settings := issuesEnv(url)
	settings["TI_HEARTBEAT"] = "off"
	args := []string{"-journal", writeJournal(t, dir), "-state", state, "-channel", "github-issues", "-account", "boost", "-incomplete-read", record}
	err = run(args, env(settings), func() time.Time { return at }, &bytes.Buffer{}, http.DefaultClient)
	if err == nil || !strings.Contains(err.Error(), "is refused") {
		t.Fatalf("err = %v, want the orphaned close-retry record refused", err)
	}
	var page *fakeIssue
	for _, i := range gh.snapshot() {
		if strings.Contains(i.body, issueMarker(key)) {
			page = &i
		}
	}
	if page == nil {
		t.Fatal("the incomplete-read page was not delivered")
	}
	if !page.open {
		t.Fatal("the page's new issue was closed by an orphaned close-retry record")
	}
	seen, _, repeats, _, err := loadState(state)
	if err != nil {
		t.Fatal(err)
	}
	if !seen[channelKey(issuesChannel, key)] {
		t.Fatal("the page's delivery record was dropped")
	}
	if n, ok := repeats[closeTriesKey(key)]; !ok || n != 1 {
		t.Fatalf("the refused close-retry record = %d, %v; want it kept unchanged", n, ok)
	}
}

// A refusal names the record by its fixed prefix, its family when it is one
// whose close is retried, and a hash of its key: never the key's own text,
// which can hold an account number (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestARefusalNeverPrintsTheRecordsKey(t *testing.T) {
	for key, family := range map[string]string{
		"engine-state:Halted:risk-limit-breached:||:2024-01-02T21:00:00Z@DU0000000": "an unknown family",
		report.HistoryUnavailableKeyPrefix("DU0000000") + "7":                       "family history-unavailable",
		"DU0000000:" + report.HistoryUnavailableKeyPrefix("joint"):                  "an unknown family",
	} {
		t.Run(key, func(t *testing.T) {
			gh := &fakeGitHub{}
			s := githubChannel(t, fakeGitHubServer(t, gh), 5*time.Second)
			seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{closeTriesKey(key): 1}
			s.records = repeats
			err := closeForgotten([]sender{s}, nil, seen, seen, sent, repeats)
			if err == nil || !strings.Contains(err.Error(), "is refused") {
				t.Fatalf("err = %v, want a refusal", err)
			}
			text := err.Error()
			if strings.Contains(text, "DU0000000") || strings.Contains(text, "0000000") {
				t.Fatalf("the refusal prints the record's account-like text: %s", text)
			}
			want := closeTriesKey("") + " of " + family + " (key hash " + keyHash(key)[:12] + ")"
			if !strings.Contains(text, want) {
				t.Fatalf("the refusal %q does not name the record as %q", text, want)
			}
		})
	}
}

// A close-retry record's count is one the writer can leave, 0 up to
// maxCloseTries-1; any other is refused, kept, and closes nothing.
func TestACloseRetryCountOutOfRangeIsRefused(t *testing.T) {
	for count, closes := range map[int]bool{maxCloseTries - 1: true, maxCloseTries: false, -1: false} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			gh := &fakeGitHub{}
			s := githubChannel(t, fakeGitHubServer(t, gh), 5*time.Second)
			a := haltAlert()
			a.Key, a.Repeat = report.HistoryUnavailableKeyPrefix("joint")+"7", false
			seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
			s.records = repeats
			if err := deliver([]sender{s}, a, seen, sent, repeats, t0, time.Minute, func() error { return nil }, nil); err != nil {
				t.Fatal(err)
			}
			repeats[closeTriesKey(a.Key)] = count
			err := closeForgotten([]sender{s}, nil, maps.Clone(seen), seen, sent, repeats)
			issues := gh.snapshot()
			if closes {
				if err != nil || len(issues) != 1 || issues[0].open {
					t.Fatalf("count %d: err = %v; a valid retry did not close its issue", count, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "is refused") {
				t.Fatalf("count %d: err = %v, want a refusal", count, err)
			}
			if len(issues) != 1 || !issues[0].open {
				t.Fatalf("count %d: an out-of-range retry closed an issue", count)
			}
			if n, ok := repeats[closeTriesKey(a.Key)]; !ok || n != count {
				t.Fatalf("count %d: the refused record = %d, %v; want it kept unchanged", count, n, ok)
			}
		})
	}
}
