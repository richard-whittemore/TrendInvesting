package main

import (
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
	err := closeForgotten([]sender{s}, nil, seen, sent, repeats)
	if err == nil || !strings.Contains(err.Error(), closeTriesKey(a.Key)) || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("err = %v, want a refusal naming the close-retry record", err)
	}
	issues := gh.snapshot()
	if len(issues) != 1 || !issues[0].open || commentsOf(issues) != 0 {
		t.Fatalf("%d issues, open=%v, %d comments: the active incident's issue must stay open with nothing posted", len(issues), len(issues) == 1 && issues[0].open, commentsOf(issues))
	}
	if !seen[channelKey(issuesChannel, a.Key)] {
		t.Fatal("the active incident's delivery record was dropped")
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
	err := closeForgotten([]sender{s}, nil, seen, sent, repeats)
	if err == nil || !strings.Contains(err.Error(), closeTriesKey(a.Key)) || !strings.Contains(err.Error(), "refused") {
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
	if err := closeForgotten([]sender{s}, nil, seen, sent, repeats); err != nil {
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
