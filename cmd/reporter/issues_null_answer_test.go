package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

func githubWithIssueAnswer(t *testing.T, gh *fakeGitHub, path, answer string) *issuesSender {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/owner/repo/issues"+path, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(answer))
	})
	mux.HandleFunc("/", gh.handler)
	server := httptest.NewTestServer(t, mux)
	s := githubChannel(t, "http://localhost", time.Second)
	s.tracker.(*githubTracker).client.Transport = server.Client().Transport
	return s
}

func TestANullListingIsNotCached(t *testing.T) {
	a := report.Alert{Key: "halt"}
	gh := &fakeGitHub{issues: []*fakeIssue{{
		number: 1, open: true, labels: []string{alertLabel}, body: issueMarker(a.Key),
	}}}
	s := githubWithIssueAnswer(t, gh, "", "null")
	if err := s.send(a, 1); err == nil || err.Error() != "GitHub's answer was not understood" {
		t.Errorf("repeat with a null listing returned %v", err)
	}
	if g := s.tracker.(*githubTracker); g.loaded || g.latest != nil || g.listed != nil {
		t.Error("cached a null listing")
	}
	if err := s.send(a, 0); err == nil {
		t.Error("a later delivery succeeded after the listing failed")
	}
	if n := len(gh.snapshot()); n != 1 {
		t.Errorf("got %d issues, want only the existing issue", n)
	}
}

func TestANullCommentsPageFailsTheDeliveryClosed(t *testing.T) {
	a := report.Alert{Key: "halt"}
	gh := &fakeGitHub{issues: []*fakeIssue{{
		number: 1, open: true, labels: []string{alertLabel}, body: issueMarker(a.Key),
		comments: []string{deliveryMarker(a.Key, 1)},
	}}}
	s := githubWithIssueAnswer(t, gh, "/1/comments", "null")
	if err := s.send(a, 1); err == nil || err.Error() != "GitHub's answer was not understood" {
		t.Errorf("repeat with a null comments page returned %v", err)
	}
	if n := commentsOf(gh.snapshot()); n != 1 {
		t.Errorf("got %d comments, want only the existing repeat", n)
	}
	if err := s.send(report.Alert{Key: "other"}, 0); err != nil {
		t.Errorf("the next delivery failed on another issue's comments: %v", err)
	}
}

func TestClosedRejectsAnUnknownState(t *testing.T) {
	for _, answer := range []string{"null", `{"state":"unknown"}`} {
		s := githubWithIssueAnswer(t, &fakeGitHub{}, "/1", answer)
		closed, err := s.tracker.Closed(t.Context(), 1)
		if closed || err == nil || err.Error() != "GitHub's answer was not understood" {
			t.Errorf("Closed on %s returned (%v, %v), want false and a decode error", answer, closed, err)
		}
	}
}

func TestAnEmptyListingAllowsANewIssue(t *testing.T) {
	gh := &fakeGitHub{}
	s := githubWithIssueAnswer(t, gh, "", "[]")
	if err := s.send(report.Alert{Key: "halt"}, 0); err != nil {
		t.Fatal(err)
	}
	if n := len(gh.snapshot()); n != 1 {
		t.Errorf("got %d issues, want one new issue", n)
	}
}
