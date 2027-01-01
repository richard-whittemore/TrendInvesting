package main

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Refuse only the new issue so the weekly warning can still close.
type flexRefuseCreate struct {
	*fakeTracker
	err error
}

func (f flexRefuseCreate) Create(context.Context, string, string, []string) (int, error) {
	return 0, f.err
}

// Only an urgent alert for the same date replaces a weekly warning
// (docs/manual/alerts-and-dashboard.md, "How an issue closes").
func TestFlexTokenWarningClose(t *testing.T) {
	const date = "2026-10-30"
	const routine = "flex-token-expiry:boost:routine:" + date
	const escalated = "Closed: this warning reached the urgent stage. The Flex token still needs renewal: follow docs/manual/reconciliation.md, \"Flex token expiry\", to renew it and record the new date."
	at := time.Date(2026, 10, 23, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, setting, want string
		// retrySetting, when set, is the setting at the retried firing.
		retrySetting                    string
		refuseCreate, retry, closeFails bool
	}{
		{name: "valid", setting: date, want: escalated},
		{name: "missing", setting: "", want: escalated},
		{name: "invalid", setting: "bad-input", want: escalated},
		{name: "urgent issue refused", setting: date, want: escalated, refuseCreate: true},
		{name: "retry before comment", setting: date, want: escalated, retry: true},
		{name: "renewed before comment retry", setting: date, retrySetting: "2027-12-31", want: clearedLine, retry: true},
		{name: "renewed after comment posted", setting: date, retrySetting: "2027-12-31", want: escalated, closeFails: true},
		{name: "renewed", setting: "2027-12-31", want: clearedLine},
		{name: "different date urgent", setting: "2026-10-29", want: clearedLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/state.json"
			tr := &fakeTracker{}
			phone := &policyRecorder{channel: "pushover"}
			flexStep(t, path, date, at.AddDate(0, 0, -1), phone, newIssues(tr))
			if len(tr.issues) != 1 || !tr.issues[0].open || !strings.Contains(tr.issues[0].body, issueMarker(routine)) {
				t.Fatal("expected one open weekly warning")
			}
			warning := tr.issues[0]
			switch {
			case tc.refuseCreate:
				refused := errors.New("synthetic issue refusal")
				errs := flexFaultyStep(t, path, tc.setting, at, phone, newIssues(flexRefuseCreate{tr, refused}))
				if !errors.Is(errors.Join(errs...), refused) || len(phone.alerts) != 1 {
					t.Fatalf("expected a refused issue and one page, got %v and %v", errs, flexKeys(phone.alerts))
				}
			case tc.retry:
				tr.commentsFailing = errors.New("synthetic comment read failure")
				errs := flexFaultyStep(t, path, tc.setting, at, phone, newIssues(tr))
				if !errors.Is(errors.Join(errs...), tr.commentsFailing) || !warning.open || len(warning.comments) != 0 {
					t.Fatalf("expected close to fail before posting, got %v and %v", errs, warning.comments)
				}
				tr.commentsFailing = nil
				flexStep(t, path, cmp.Or(tc.retrySetting, tc.setting), at.Add(time.Minute), phone, newIssues(tr))
				if len(phone.alerts) != 1 {
					t.Errorf("expected one page across retry, got %v", flexKeys(phone.alerts))
				}
			case tc.closeFails:
				tr.closeFailing = errors.New("synthetic close failure")
				errs := flexFaultyStep(t, path, tc.setting, at, phone, newIssues(tr))
				if !errors.Is(errors.Join(errs...), tr.closeFailing) || !warning.open || len(warning.comments) != 1 {
					t.Fatalf("expected the comment posted and the close refused, got %v and %v", errs, warning.comments)
				}
				tr.closeFailing = nil
				flexStep(t, path, tc.retrySetting, at.Add(time.Minute), phone, newIssues(tr))
			default:
				flexStep(t, path, tc.setting, at, phone, newIssues(tr))
			}
			if warning.open || len(warning.comments) != 1 {
				t.Fatalf("warning open=%t, comments=%v", warning.open, warning.comments)
			}
			if got, _, _ := strings.Cut(warning.comments[0], "\n"); got != tc.want {
				t.Errorf("closing line = %q, want %q", got, tc.want)
			}
		})
	}
}
