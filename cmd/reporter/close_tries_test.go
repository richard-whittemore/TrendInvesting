package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A close-retry record is an instruction to close an issue, so only one of an
// alert family closeForgotten closes is taken; any other is refused and
// closes nothing (ADR 0019,
// "Alerting"; docs/manual/alerts-and-dashboard.md, "Alerts as GitHub
// Issues").

// haltedEngineStateKey is the key a Halted engine-state alert of the joint
// account takes (report: engineStateKey, the state, reason and scope, then
// the event time and the account).
const haltedEngineStateKey = "engine-state:Halted:risk-limit-breached:||:2024-01-02T21:00:00Z@joint"

// A fault that clears and returns while GitHub is set aside, by an
// unrelated refused count or by its missing token, needs a fresh issue after
// repair, and the old issue's close says the fault is current again
// (alerts-and-dashboard.md, "One issue per alert" and "How an issue
// closes").
func TestForgottenIncidentRecursWhileTrackerCountIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		count int
		want  error
	}{
		{"cursor out of range", closedCursorKey("old"), -1, errCountOutOfRange},
		{"count without key", channelKey(issuesChannel, "old"), 1, errCountWithoutKey},
		{"token missing", "", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &asideBench{gh: &fakeGitHub{}, url: "https://github.test", relay: &relay{sent: map[string][]string{}}}
			b.github = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				b.gh.handler(w, httptest.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), req.Body))
				return w.Result(), nil
			})
			dir := t.TempDir()
			path, state := filepath.Join(dir, "pending.json.incomplete-read"), filepath.Join(dir, "state.json")
			args := []string{"-journal", writeJournal(t, dir), "-account", "boost", "-state", state, "-channel", "ntfy," + issuesChannel, "-incomplete-read", path}
			tokenless := tc.want == nil
			fire := func(n int) error {
				at := t0.Add(time.Duration(n) * time.Minute)
				// Without its token, GitHub is set aside from firing 1 to 3.
				return run(args, env(b.settings(tokenless && n >= 1 && n < 4)), func() time.Time { return at }, io.Discard, &http.Client{Transport: b})
			}
			const notice = "cannot read the adapter's incomplete-read record"
			writeFileT(t, path, "[]")
			ranAs(t, false, fire(0))
			b.want(t, "first incident", notice, true)

			if !tokenless {
				setStateCount(t, state, tc.key, tc.count)
			}
			aside := func(n int) {
				t.Helper()
				err := fire(n)
				if tokenless && err == nil || !tokenless && (!errors.Is(err, tc.want) || !strings.Contains(err.Error(), "the "+issuesChannel+" channel is set aside")) {
					t.Fatalf("firing %d: want GitHub set aside for %v, got %v", n, tc.want, err)
				}
			}
			aside(1)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			aside(2)
			writeFileT(t, path, "[]")
			aside(3)
			b.want(t, "recurrence while set aside", notice, true)
			if n := count(b.relay.to(ntfyHost), notice); n != 2 {
				t.Errorf("ntfy delivered %d notices, want one per incident", n)
			}

			st, err := loadFiringState(state)
			if err != nil {
				t.Fatal(err)
			}
			if wantRefused := map[bool]int{true: 0, false: 1}[tokenless]; len(st.refused) != wantRefused || !tokenless && st.refused[tc.key] != tc.count {
				t.Fatalf("want only the original refused count, got %v", st.refused)
			}
			if tries, ok := st.repeats[closeTriesKey(report.IncompleteReadUnreadableKeyPrefix("boost"))]; !ok || tries != 0 {
				t.Errorf("want the first close pending with zero attempts, got %v", st.repeats)
			}
			// Remove only the damaged cursor or the count for a nonexistent issue.
			if err := saveState(state, st.seen, st.sent, st.repeats, st.baselines); err != nil {
				t.Fatal(err)
			}
			ranAs(t, false, fire(4))
			b.want(t, "repair", notice, false)
			if closed := b.issues(notice)[0]; !slices.ContainsFunc(closed.comments, func(c string) bool { return strings.Contains(c, currentAgainLine) }) {
				t.Errorf("the old issue closed without saying the fault is current again: %q", closed.comments)
			}
			ranAs(t, false, fire(5))
			b.want(t, "next firing", notice, false, true)
			ranAs(t, false, fire(6))
			b.want(t, "continuing incident", notice, false, true)
		})
	}
}

// A firing in which a fault ends and nothing else is delivered saves the
// pending close before GitHub closes the issue, so a firing stopped right
// after the close (systemd's TimeoutStartSec) cannot lose it: the fault
// returning before the next firing still gets a fresh issue
// (alerts-and-dashboard.md, "One issue per alert" and "How an issue
// closes").
func TestACloseIsSavedPendingBeforeGitHubClosesTheIssue(t *testing.T) {
	b := &asideBench{gh: &fakeGitHub{}, url: "https://github.test", relay: &relay{sent: map[string][]string{}}}
	dir := t.TempDir()
	path, state := filepath.Join(dir, "pending.json.incomplete-read"), filepath.Join(dir, "state.json")
	// atClose is the state file as GitHub is first asked to close an issue.
	var atClose []byte
	watch := false
	b.github = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if watch && atClose == nil && req.Method == http.MethodPatch {
			var err error
			if atClose, err = os.ReadFile(state); err != nil {
				t.Error(err)
			}
		}
		w := httptest.NewRecorder()
		b.gh.handler(w, httptest.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), req.Body))
		return w.Result(), nil
	})
	args := []string{"-journal", writeJournal(t, dir), "-account", "boost", "-state", state, "-channel", "ntfy," + issuesChannel, "-incomplete-read", path}
	fire := func(n int) error {
		at := t0.Add(time.Duration(n) * time.Minute)
		return run(args, env(b.settings(false)), func() time.Time { return at }, io.Discard, &http.Client{Transport: b})
	}
	const notice = "cannot read the adapter's incomplete-read record"
	writeFileT(t, path, "[]")
	ranAs(t, false, fire(0))
	b.want(t, "first incident", notice, true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	watch = true
	ranAs(t, false, fire(1))
	watch = false
	b.want(t, "fault ended", notice, false)
	if atClose == nil {
		t.Fatal("GitHub was never asked to close the issue")
	}
	// The firing stops right after the close: its last save never happens.
	writeFileT(t, state, string(atClose))
	st, err := loadFiringState(state)
	if err != nil {
		t.Fatal(err)
	}
	if tries, ok := st.repeats[closeTriesKey(report.IncompleteReadUnreadableKeyPrefix("boost"))]; !ok || tries != 0 {
		t.Fatalf("the state saved before the close holds no pending close: %v", st.repeats)
	}
	writeFileT(t, path, "[]")
	_ = fire(2)
	if n := count(b.relay.to(ntfyHost), notice); n != 2 {
		t.Errorf("ntfy delivered %d notices, want one per incident", n)
	}
	ranAs(t, false, fire(3))
	b.want(t, "recurrence", notice, false, true)
}

// closeBench is a bench whose GitHub hands each close request (a PATCH) to
// atClose first, with the state file as it is at that moment.
func closeBench(t *testing.T, state string, atClose func([]byte)) *asideBench {
	t.Helper()
	b := &asideBench{gh: &fakeGitHub{}, url: "https://github.test", relay: &relay{sent: map[string][]string{}}}
	b.github = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPatch && atClose != nil {
			raw, err := os.ReadFile(state)
			if err != nil {
				t.Error(err)
			}
			atClose(raw)
		}
		w := httptest.NewRecorder()
		b.gh.handler(w, httptest.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), req.Body))
		return w.Result(), nil
	})
	return b
}

// A firing whose save of a newly pending close fails leaves the issue open
// rather than close it with the close unsaved: a stop after such a close
// would leave the fault's delivery records on disk beside a closed issue,
// and its return would reach neither the phone nor GitHub. The open issue
// stands for the fault until a later firing closes it
// (alerts-and-dashboard.md, "One issue per alert" and "How an issue closes").
func TestACloseWhosePendingSaveFailedLeavesTheIssueOpen(t *testing.T) {
	dir := t.TempDir()
	path, state := filepath.Join(dir, "pending.json.incomplete-read"), filepath.Join(dir, "state.json")
	b := closeBench(t, state, nil)
	args := []string{"-journal", writeJournal(t, dir), "-account", "boost", "-state", state, "-channel", "ntfy," + issuesChannel, "-incomplete-read", path}
	fire := func(n int) error {
		at := t0.Add(time.Duration(n) * time.Minute)
		return run(args, env(b.settings(false)), func() time.Time { return at }, io.Discard, &http.Client{Transport: b})
	}
	const notice = "cannot read the adapter's incomplete-read record"
	writeFileT(t, path, "[]")
	ranAs(t, false, fire(0))
	b.want(t, "first incident", notice, true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Every save of the firing fails before its rename, as a firing stopped
	// after the close would leave the file.
	saved := syncFile
	syncFile = func(*os.File) error { return errors.New("disk full") }
	err := fire(1)
	syncFile = saved
	if err == nil {
		t.Fatal("a firing whose saves failed did not fail")
	}
	b.want(t, "pending close unsaved", notice, true)
	writeFileT(t, path, "[]")
	_ = fire(2)
	b.want(t, "fault back after the failed save", notice, true)
}

// A second incident under a prefix whose close is already pending ends with
// its forget saved before GitHub closes the issue, so a firing stopped right
// after the close cannot leave the second incident's phone records on disk
// and silence the third (alerts-and-dashboard.md, "One issue per alert" and
// "How an issue closes").
func TestAForgetIsSavedBeforeTheCloseWhenTheCloseWasAlreadyPending(t *testing.T) {
	dir := t.TempDir()
	path, state := filepath.Join(dir, "pending.json.incomplete-read"), filepath.Join(dir, "state.json")
	var atClose []byte
	watch := false
	b := closeBench(t, state, func(raw []byte) {
		if watch && atClose == nil {
			atClose = raw
		}
	})
	args := []string{"-journal", writeJournal(t, dir), "-account", "boost", "-state", state, "-channel", "ntfy," + issuesChannel, "-incomplete-read", path}
	fire := func(n int, aside bool) error {
		at := t0.Add(time.Duration(n) * time.Minute)
		return run(args, env(b.settings(aside)), func() time.Time { return at }, io.Discard, &http.Client{Transport: b})
	}
	const notice = "cannot read the adapter's incomplete-read record"
	writeFileT(t, path, "[]")
	ranAs(t, false, fire(0, false))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	ranAs(t, true, fire(1, true))
	writeFileT(t, path, "[]")
	ranAs(t, true, fire(2, true))
	if n := count(b.relay.to(ntfyHost), notice); n != 2 {
		t.Fatalf("ntfy delivered %d notices, want one per incident", n)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	watch = true
	ranAs(t, false, fire(3, false))
	watch = false
	b.want(t, "second incident ended", notice, false)
	if atClose == nil {
		t.Fatal("GitHub was never asked to close the issue")
	}
	// The firing stops right after the close: its last save never happens.
	writeFileT(t, state, string(atClose))
	writeFileT(t, path, "[]")
	_ = fire(4, false)
	if n := count(b.relay.to(ntfyHost), notice); n != 3 {
		t.Errorf("ntfy delivered %d notices, want one per incident", n)
	}
}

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
	err := closeForgotten([]sender{s}, nil, nil, nil, seen, sent, repeats)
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
	if err := closeForgotten([]sender{s}, nil, nil, nil, seen, sent, repeats); err != nil {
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
			if err := closeForgotten([]sender{s}, nil, nil, nil, seen, sent, repeats); err != nil {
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

// A refusal names the record by its fixed prefix, its family when it is one
// whose close is retried, and a hash of its key: never the key's own text,
// which can hold an account number (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestARefusalNeverPrintsTheRecordsKey(t *testing.T) {
	for key, family := range map[string]string{
		"engine-state:Halted:risk-limit-breached:||:2024-01-02T21:00:00Z@DU0000000": "an unknown family",
		"DU0000000:" + report.HistoryUnavailableKeyPrefix("joint"):                  "an unknown family",
	} {
		t.Run(key, func(t *testing.T) {
			gh := &fakeGitHub{}
			s := githubChannel(t, fakeGitHubServer(t, gh), 5*time.Second)
			seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{closeTriesKey(key): 1}
			s.records = repeats
			err := closeForgotten([]sender{s}, nil, nil, nil, seen, sent, repeats)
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
	// A retried family's record is never refused, but its name, a fixed
	// one, is all of the key the refusal's wording would show.
	key := report.HistoryUnavailableKeyPrefix("DU0000000") + "7"
	if got, want := refusedCloseRetry(key), closeTriesKey("")+" of family history-unavailable (key hash "+keyHash(key)[:12]+")"; got != want || strings.Contains(got, "0000000") {
		t.Fatalf("refusedCloseRetry(%q) = %q, want %q", key, got, want)
	}
}

// A close-retry count of maxCloseTries or more was never written by a firing
// (the record is dropped at that count), so it is refused: the forgotten
// alert's close is not made or given up on its word, its records are kept,
// and the refusal names the record without its key, whether the tracker
// would have taken the close or refused it (ADR 0019, "Alerting";
// docs/manual/alerts-and-dashboard.md, "Alerts as GitHub Issues").
func TestAnOutOfRangeCloseRetryCountIsRefused(t *testing.T) {
	for name, closeFailing := range map[string]error{"tracker takes the close": nil, "tracker refuses the close": errors.New("GitHub answered 422")} {
		for _, count := range []int{maxCloseTries, maxCloseTries + 5} {
			t.Run(fmt.Sprintf("%s/count %d", name, count), func(t *testing.T) {
				tr := &fakeTracker{}
				s := newIssues(tr)
				prefix := report.HistoryUnavailableKeyPrefix("joint")
				a := forgottenAlert()
				seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
				s.records = repeats
				if err := deliver([]sender{s}, a, seen, sent, repeats, t0, time.Minute, func() error { return nil }, nil); err != nil {
					t.Fatal(err)
				}
				repeats[closeTriesKey(a.Key)] = count
				forget(prefix, seen, sent, repeats)
				tr.closeFailing = closeFailing
				s = newIssues(tr)
				s.records = repeats
				err := closeForgotten([]sender{s}, []string{prefix}, nil, nil, seen, sent, repeats)
				if err == nil || !strings.Contains(err.Error(), refusedCloseRetry(a.Key)+" is refused") || strings.Contains(err.Error(), "joint") {
					t.Fatalf("err = %v, want the record refused by its hash", err)
				}
				if len(tr.issues) != 1 || !tr.issues[0].open {
					t.Fatalf("%d issues, open=%v: the refused record closed the issue", len(tr.issues), len(tr.issues) == 1 && tr.issues[0].open)
				}
				if !seen[channelKey(issuesChannel, a.Key)] || repeats[closeTriesKey(a.Key)] != count || unclosedCount(repeats) != 0 {
					t.Fatalf("seen=%v repeats=%v: the refused record and its delivery must be kept, and nothing given up", seen, repeats)
				}
			})
		}
	}
}

// keepClosesPending writes a zero-try close only for a GitHub delivery it is
// given, never resets a close already pending, and says when it wrote one
// (alerts-and-dashboard.md, "How an issue closes").
func TestKeepClosesPending(t *testing.T) {
	key := report.IncompleteReadUnreadableKeyPrefix("boost") + "x"
	for _, tc := range []struct {
		name            string
		prefixes, exact []string
		seen            map[string]bool
		repeats, want   map[string]int
	}{
		{"nil", nil, nil, nil, map[string]int{}, map[string]int{}},
		{"empty", []string{}, []string{}, map[string]bool{}, map[string]int{}, map[string]int{}},
		{"no GitHub delivery", []string{key}, nil, map[string]bool{channelKey("ntfy", key): true}, map[string]int{}, map[string]int{}},
		{"by prefix", []string{report.IncompleteReadUnreadableKeyPrefix("boost")}, nil, map[string]bool{channelKey(issuesChannel, key): true}, map[string]int{}, map[string]int{closeTriesKey(key): 0}},
		{"by exact key", nil, []string{key}, map[string]bool{channelKey(issuesChannel, key): true}, map[string]int{}, map[string]int{closeTriesKey(key): 0}},
		{"already pending", nil, []string{key}, map[string]bool{channelKey(issuesChannel, key): true}, map[string]int{closeTriesKey(key): 2}, map[string]int{closeTriesKey(key): 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantKept := len(tc.want) > len(tc.repeats)
			if kept := keepClosesPending(tc.prefixes, tc.exact, tc.seen, tc.repeats); kept != wantKept {
				t.Errorf("kept = %v, want %v", kept, wantKept)
			}
			if fmt.Sprint(tc.repeats) != fmt.Sprint(tc.want) {
				t.Fatalf("repeats = %v, want %v", tc.repeats, tc.want)
			}
		})
	}
}
