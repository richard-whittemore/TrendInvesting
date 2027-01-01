package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The clock page is never withheld: a lock that cannot be taken, a pending
// close of an earlier incident, a channel set aside or a save that fails
// each still lets the page go, said where the state was not saved (ADR
// 0019, "Alerting": a page is never withheld; alerts-and-dashboard.md, "How
// an issue closes").

// closeByHand matches advice to close or acknowledge something by hand. A
// clock page never gives it, in any text sent with it: a hand-closed issue
// with no resolution marker is adopted by the tracker's retried send, so the
// live fault would get no GitHub issue (ADR 0019, "Alerting": a page is never
// withheld).
var closeByHand = regexp.MustCompile(`(?i)(close|acknowledge)[^.]*by hand`)

// advisesCloseByHand reports whether any text a page is sent with gives that
// advice: its title (an unsaved page's title begins with
// report.StateNotSavedTitle), its body, or the instruction Pushover sends in
// place of the body, which carries the clock page's notes (clockPhoneNotes).
func advisesCloseByHand(a report.Alert) bool {
	for _, text := range []string{a.Title, a.Body, report.WhatToDoAbout(a) + clockPhoneNotes(a)} {
		if closeByHand.MatchString(text) {
			return true
		}
	}
	return false
}

// flakySender fails its first fails sends, then records like policyRecorder.
type flakySender struct {
	policyRecorder
	fails int
}

func (s *flakySender) send(a report.Alert, n int) error {
	if s.fails > 0 {
		s.fails--
		return errors.New("synthetic send failure")
	}
	return s.policyRecorder.send(a, n)
}

func TestAClockLockFaultStillChecksAndPages(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClockState(t, path, nil, &report.ClockCheck{At: now.Add(-5 * time.Minute), Output: clockFailure}, 1)
	// A directory where the lock file goes: the lock cannot be opened.
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	ntfy, _ := clockSenders()
	check := newStandInCheck(t)
	check.fail(clockFailure)
	_, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy}, nil, func() time.Time { return now }, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatalf("got %v, want the lock fault returned", err)
	}
	if check.runs() != 1 {
		t.Fatalf("the check ran %d times, want 1", check.runs())
	}
	if len(ntfy.alerts) != 1 || !strings.HasPrefix(ntfy.alerts[0].Title, report.StateNotSavedTitle) {
		t.Fatalf("got pages %+v, want one clock page saying the state could not be saved", ntfy.alerts)
	}
	if a := ntfy.alerts[0]; advisesCloseByHand(a) {
		t.Fatalf("the unlocked page advises closing by hand: %+v", a)
	}
}

func TestAFailOnceThenPassAfterAPendingCloseStillClosesTheIssue(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	key := report.ClockDriftKey(syntheticHost)
	writeClockState(t, path, []string{channelKey(issuesChannel, key)}, &report.ClockCheck{At: now, Passed: true}, 0)
	ntfy, tracker := clockSenders()
	senders := []sender{ntfy, tracker}
	check := newStandInCheck(t)
	check.fail(clockFailure)
	at := now.Add(5 * time.Minute)
	if _, err := clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return at }, time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(ntfy.alerts) != 0 || len(tracker.alerts) != 0 {
		t.Fatal("one failure paged")
	}
	check.pass()
	at = now.Add(10 * time.Minute)
	if _, err := clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return at }, time.Hour); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(tracker.resolutions, []string{key}) {
		t.Fatalf("resolutions %v, want the pending close sent once", tracker.resolutions)
	}
}

// A tracker set aside at a firing with no page due is sent the new page once
// it is back. A tracker set aside at the firing the page comes due keeps its
// record, the open issue standing for the new incident, so it is not sent
// the page again; either way the next pass closes the issue once (the
// Gateway's rule; alerts-and-dashboard.md, "How an issue closes").
func TestATrackerSetAsideDuringAPendingCloseIsToldOfTheNewIncident(t *testing.T) {
	now := t0.Add(time.Hour)
	key := report.ClockDriftKey(syntheticHost)
	aside := []channelFault{{channel: issuesChannel, err: errors.New("bad secret")}}
	for _, c := range []struct {
		name          string
		asideAt       int
		trackerAlerts int
	}{
		{"set aside at the first recurrence", 1, 1},
		{"set aside when the page comes due", 2, 0},
	} {
		asideAt := c.asideAt
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "host-clock.json")
			writeClockState(t, path, []string{channelKey(issuesChannel, key)}, &report.ClockCheck{At: now, Passed: true}, 0)
			ntfy, tracker := clockSenders()
			check := newStandInCheck(t)
			check.fail(clockFailure)
			for i := 1; i <= 3; i++ {
				at := now.Add(time.Duration(i) * 5 * time.Minute)
				senders, setAside := []sender{ntfy, tracker}, []channelFault(nil)
				if i == asideAt {
					senders, setAside = []sender{ntfy}, aside
				}
				if _, err := clockStep(path, check.path(), syntheticHost, senders, setAside, func() time.Time { return at }, time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			if len(ntfy.alerts) != 1 || len(tracker.alerts) != c.trackerAlerts {
				t.Fatalf("ntfy got %d pages and the tracker %d alerts, want 1 and %d", len(ntfy.alerts), len(tracker.alerts), c.trackerAlerts)
			}
			check.pass()
			at := now.Add(20 * time.Minute)
			if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy, tracker}, nil, func() time.Time { return at }, time.Hour); err != nil {
				t.Fatal(err)
			}
			if len(tracker.resolutions) != 1 {
				t.Fatalf("resolutions %v, want the incident closed once", tracker.resolutions)
			}
		})
	}
}

func TestAPartlyDeliveredImmediatePageIsFinishedAtTheNextFiring(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	ntfy := &policyRecorder{channel: "ntfy"}
	push := &flakySender{policyRecorder: policyRecorder{channel: "pushover"}, fails: 1}
	senders := []sender{ntfy, push}
	check := newStandInCheck(t)
	check.fail(clockFailure)
	d := newDurableDisk(t, path)
	saves := 0
	// The check's save fails; the delivery saves work.
	d.failTemp = func() bool { saves++; return saves == 1 }
	if _, err := clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return now }, time.Hour); err == nil {
		t.Fatal("want the failed save and the failed send returned")
	}
	if len(ntfy.alerts) != 1 || len(push.alerts) != 0 {
		t.Fatalf("ntfy %d, pushover %d pages, want 1 and 0", len(ntfy.alerts), len(push.alerts))
	}
	// A sibling in the same period reuses the check.
	at := now.Add(time.Minute)
	if _, err := clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return at }, time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(push.alerts) != 1 || len(ntfy.alerts) != 1 {
		t.Fatalf("ntfy %d, pushover %d pages, want 1 each", len(ntfy.alerts), len(push.alerts))
	}
}

func TestAnUnsavedPageAtTheThresholdStatesTheKnownCount(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClockState(t, path, nil, &report.ClockCheck{At: now.Add(-5 * time.Minute), Output: clockFailure}, 1)
	ntfy, _ := clockSenders()
	check := newStandInCheck(t)
	check.fail(clockFailure)
	d := newDurableDisk(t, path)
	d.failTemp = func() bool { return true }
	if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy}, nil, func() time.Time { return now }, time.Hour); !errors.Is(err, errSyntheticDisk) {
		t.Fatalf("got %v, want the failed write", err)
	}
	if len(ntfy.alerts) != 1 {
		t.Fatalf("got %d pages, want 1", len(ntfy.alerts))
	}
	a := ntfy.alerts[0]
	if !strings.HasPrefix(a.Title, report.StateNotSavedTitle) || strings.Contains(a.Body, "paging immediately") || !strings.Contains(a.Body, "2 checks in a row have failed") {
		t.Fatalf("want a marked page stating the known count of 2, got %+v", a)
	}
}

// A lock that cannot be taken still lets the check page, but the step writes
// no shared state and closes nothing: only the lock's holder may.
func TestAClockLockFaultWritesNothingAndClosesNothing(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	key := report.ClockDriftKey(syntheticHost)
	writeClockState(t, path, []string{channelKey(issuesChannel, key)}, &report.ClockCheck{At: now.Add(-5 * time.Minute), Output: clockFailure}, 2)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	ntfy, tracker := clockSenders()
	check := newStandInCheck(t)
	check.pass()
	if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy, tracker}, nil, func() time.Time { return now }, time.Hour); err == nil {
		t.Fatal("want the lock fault returned")
	}
	if len(tracker.resolutions) != 0 {
		t.Fatalf("resolutions %v, want none without the lock", tracker.resolutions)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("the state was rewritten without the lock:\n%s", after)
	}
}

// A new page due while the earlier incident's GitHub close is still
// outstanding forgets the tracker's earlier record, and a failed tracker
// send of the new page is not counted as delivered: the next firing sends it
// to the tracker again (ADR 0019, "Alerting": a page is never withheld).
func TestAFailedTrackerSendOfTheNewPageIsRetried(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	key := report.ClockDriftKey(syntheticHost)
	writeClockState(t, path, []string{channelKey(issuesChannel, key)}, &report.ClockCheck{At: now, Passed: true}, 0)
	ntfy := &policyRecorder{channel: "ntfy"}
	tracker := &flakyTracker{gatewayIntentSender: gatewayIntentSender{policyRecorder: policyRecorder{channel: issuesChannel}}, fails: 1}
	senders := []sender{ntfy, tracker}
	check := newStandInCheck(t)
	check.fail(clockFailure)
	for i := 1; i <= 3; i++ {
		at := now.Add(time.Duration(i) * 5 * time.Minute)
		_, _ = clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return at }, time.Hour)
	}
	if len(ntfy.alerts) != 1 {
		t.Fatalf("ntfy got %d pages, want 1", len(ntfy.alerts))
	}
	if len(tracker.alerts) != 1 {
		t.Fatalf("the tracker got %d pages, want the failed send retried once", len(tracker.alerts))
	}
}

// When the tracker's send of the new page fails, the earlier GitHub close
// cannot be kept: the page on ntfy and on the phone each says the earlier
// issue's state is unknown and to check it on GitHub, not close it, the
// firing fails, and nothing claims the new incident reached GitHub (ADR 0019,
// "Alerting"; alerts-and-dashboard.md, "How an issue closes").
func TestAnEarlierCloseThatCannotBeKeptIsSaidOnThePage(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	key := report.ClockDriftKey(syntheticHost)
	writeClockState(t, path, []string{channelKey(issuesChannel, key)}, &report.ClockCheck{At: now, Passed: true}, 0)
	ntfy := &policyRecorder{channel: "ntfy"}
	tracker := &flakyTracker{gatewayIntentSender: gatewayIntentSender{policyRecorder: policyRecorder{channel: issuesChannel}}, fails: 1}
	phone, calls := phoneSender()
	senders := []sender{ntfy, tracker, phone}
	check := newStandInCheck(t)
	check.fail(clockFailure)
	var err error
	for i := 1; i <= 2; i++ {
		at := now.Add(time.Duration(i) * 5 * time.Minute)
		_, err = clockStep(path, check.path(), syntheticHost, senders, nil, func() time.Time { return at }, time.Hour)
	}
	if len(ntfy.alerts) != 1 || !strings.Contains(ntfy.alerts[0].Body, earlierCloseNotKept) {
		t.Fatalf("want one ntfy page saying the earlier close may not be kept, got %+v", ntfy.alerts)
	}
	if !errors.Is(err, errEarlierCloseLost) {
		t.Fatalf("err = %v, want the lost earlier close returned", err)
	}
	if len(calls.messages) != 1 {
		t.Fatalf("the phone got %d messages, want the page once", len(calls.messages))
	}
	if advisesCloseByHand(ntfy.alerts[0]) {
		t.Fatalf("the page advises closing by hand: %+v", ntfy.alerts[0])
	}
	for what, text := range map[string]string{"ntfy page": ntfy.alerts[0].Body, "phone page": calls.messages[0], "error": errEarlierCloseLost.Error()} {
		if closeByHand.MatchString(text) || !strings.Contains(text, "state is unknown") || !strings.Contains(text, "check it on GitHub") || !strings.Contains(text, "do not close it") {
			t.Fatalf("the %s must say the earlier issue's state is unknown, to check it on GitHub and not close it: %q", what, text)
		}
	}
	h, lerr := loadHostClock(path)
	if lerr != nil {
		t.Fatal(lerr)
	}
	for _, k := range h.Keys {
		if k == channelKey(issuesChannel, key) {
			t.Fatal("the tracker is recorded as told of the new incident, but its send failed")
		}
	}
}

// flakyTracker fails its first fails sends, then records.
type flakyTracker struct {
	gatewayIntentSender
	fails int
}

func (s *flakyTracker) send(a report.Alert, n int) error {
	if s.fails > 0 {
		s.fails--
		return errors.New("synthetic send failure")
	}
	return s.gatewayIntentSender.send(a, n)
}

// phoneTransport records each Pushover message it is sent and answers as
// Pushover does on a delivery.
type phoneTransport struct{ messages []string }

func (r *phoneTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.ParseForm(); err != nil {
		return nil, err
	}
	r.messages = append(r.messages, req.PostForm.Get("message"))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"status":1,"receipt":"synthetic"}`)), Request: req}, nil
}

// phoneSender is a Pushover sender whose messages phoneTransport records.
func phoneSender() (*pushoverSender, *phoneTransport) {
	r := &phoneTransport{}
	return &pushoverSender{url: "https://synthetic.test/1/messages.json", client: &http.Client{Transport: r}}, r
}

// Pushover sends no body, so a clock page due while the earlier incident's
// GitHub close is pending carries the earlier issue's warning in what to do,
// which the phone always shows (ADR 0019, "Alerting"; alerts-and-dashboard.md,
// "Pushover details").
func TestTheEarlierIssueWarningReachesThePhone(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	key := report.ClockDriftKey(syntheticHost)
	writeClockState(t, path, []string{channelKey(issuesChannel, key)}, &report.ClockCheck{At: now, Passed: true}, 0)
	ntfy, tracker := clockSenders()
	phone, calls := phoneSender()
	check := newStandInCheck(t)
	check.fail(clockFailure)
	for i := 1; i <= 2; i++ {
		at := now.Add(time.Duration(i) * 5 * time.Minute)
		if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy, tracker, phone}, nil, func() time.Time { return at }, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if len(calls.messages) != 1 {
		t.Fatalf("the phone got %d messages, want the page once", len(calls.messages))
	}
	if msg := calls.messages[0]; !strings.Contains(msg, strings.TrimSpace(earlierCloseNotKept)) || closeByHand.MatchString(msg) {
		t.Fatalf("the phone's page must carry the earlier issue's warning and no close by hand: %q", msg)
	}
}

// A page sent at the first failure because the run could not be saved says so
// on the phone too, since Pushover sends no body (ADR 0019, "Alerting";
// alerts-and-dashboard.md, "Pushover details").
func TestAnEarlyPageSaysWhyOnThePhone(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	phone, calls := phoneSender()
	check := newStandInCheck(t)
	check.fail(clockFailure)
	d := newDurableDisk(t, path)
	d.failTemp = func() bool { return true }
	if _, err := clockStep(path, check.path(), syntheticHost, []sender{phone}, nil, func() time.Time { return now }, time.Hour); !errors.Is(err, errSyntheticDisk) {
		t.Fatalf("got %v, want the failed write", err)
	}
	if len(calls.messages) != 1 {
		t.Fatalf("the phone got %d messages, want 1", len(calls.messages))
	}
	if msg := calls.messages[0]; !strings.Contains(msg, strings.TrimSpace(clockPagedEarly)) || closeByHand.MatchString(msg) {
		t.Fatalf("the phone's early page must say the run could not be saved: %q", msg)
	}
}

// A first failure whose save fails while the earlier incident's GitHub close
// is pending opens the page with both notes, the earlier issue's first, and
// the phone carries both in that order, since Pushover sends no body (ADR
// 0019, "Alerting"; alerts-and-dashboard.md, "Pushover details").
func TestBothNotesReachThePhoneInOrder(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	key := report.ClockDriftKey(syntheticHost)
	writeClockState(t, path, []string{channelKey(issuesChannel, key)}, &report.ClockCheck{At: now, Passed: true}, 0)
	ntfy, tracker := clockSenders()
	phone, calls := phoneSender()
	check := newStandInCheck(t)
	check.fail(clockFailure)
	d := newDurableDisk(t, path)
	d.failTemp = func() bool { return true }
	at := now.Add(5 * time.Minute)
	if _, err := clockStep(path, check.path(), syntheticHost, []sender{ntfy, tracker, phone}, nil, func() time.Time { return at }, time.Hour); !errors.Is(err, errSyntheticDisk) {
		t.Fatalf("got %v, want the failed write", err)
	}
	if len(calls.messages) != 1 {
		t.Fatalf("the phone got %d messages, want the page once", len(calls.messages))
	}
	msg := calls.messages[0]
	earlier := strings.Index(msg, strings.TrimSpace(earlierCloseNotKept))
	early := strings.Index(msg, strings.TrimSpace(clockPagedEarly))
	if earlier < 0 || early < 0 || earlier > early || closeByHand.MatchString(msg) {
		t.Fatalf("the phone's page must carry the earlier issue's warning, then that the run could not be saved, and no close by hand: %q", msg)
	}
}

// The phone carries only the notes clockStep opened the page with: a check
// whose output, quoted in the body, happens to hold a note's words adds no
// warning to the phone (ADR 0019, "Alerting"; alerts-and-dashboard.md,
// "Pushover details").
func TestCheckOutputAddsNoWarningToThePhone(t *testing.T) {
	now := t0.Add(time.Hour)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	phone, calls := phoneSender()
	check := newStandInCheck(t)
	check.fail(clockFailure + " " + earlierCloseNotKept + clockPagedEarly)
	for i := 1; i <= clockPagesAfter; i++ {
		at := now.Add(time.Duration(i) * 5 * time.Minute)
		if _, err := clockStep(path, check.path(), syntheticHost, []sender{phone}, nil, func() time.Time { return at }, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if len(calls.messages) != 1 {
		t.Fatalf("the phone got %d messages, want the page once", len(calls.messages))
	}
	for _, note := range []string{earlierCloseNotKept, clockPagedEarly} {
		if msg := calls.messages[0]; strings.Contains(msg, strings.TrimSpace(note)) {
			t.Fatalf("the phone's page carries a note clockStep never added: %q", msg)
		}
	}
}
