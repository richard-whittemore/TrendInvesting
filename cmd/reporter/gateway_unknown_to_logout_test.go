// An incident paged under a guarded title (login status unknown) that IBC's
// own logout evidence later shows logged out is paged again, once, under the
// same alert key, with the logged-out remedy; the reverse change waits for
// the reminder. Rules: docs/manual/server.md, "The Gateway is logged out";
// ADR 0019, "Alerting". Synthetic journals only; the firing's clock is
// injected.
package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// flakySender is a policyRecorder whose sends fail while fail is set.
type flakySender struct {
	policyRecorder
	fail bool
}

func (s *flakySender) send(a report.Alert, repeat int) error {
	if s.fail {
		return errors.New("synthetic send failure")
	}
	return s.policyRecorder.send(a, repeat)
}

// unknownThenLogoutFire fires the joint Gateway's step with a steady unit sample
// and the stand-in journals, returning the firing's error.
func unknownThenLogoutFire(t *testing.T, g standInGateway, path string, at time.Time, senders ...sender) error {
	t.Helper()
	return unknownThenLogoutFireWith(t, g, nil, path, at, senders...)
}

// unknownThenLogoutFireWith is unknownThenLogoutFire with the adapters whose
// link events the check reads.
func unknownThenLogoutFireWith(t *testing.T, g standInGateway, adapters []string, path string, at time.Time, senders ...sender) error {
	t.Helper()
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return gatewayStep(path, gatewayJournalChecker(g.path(), adapters), func() (gatewayUnitSample, error) {
		return gatewayUnitSample{active: true}, nil
	}, "synthetic", sched, func() time.Time { return time.Time{} }, "", nil, senders, nil, func() time.Time { return at }, nil)
}

var (
	unknownLines = []string{stamp(tuesday(10, 0), ibcCompleted), stamp(tuesday(11, 0), ibcStarting)}
	stoppedLines = append(append([]string{}, unknownLines...), stamp(tuesday(12, 15), ibcStopped))
)

func isLoggedOutPage(a report.Alert) bool {
	return strings.Contains(a.Title, "IB Gateway is logged out") && strings.Contains(a.Body, "systemctl restart ti-gateway")
}

func isUnknownPage(a report.Alert) bool {
	return strings.Contains(a.Title, "login status unknown") && !strings.Contains(a.Body, "systemctl restart ti-gateway")
}

// pageUnknown opens the incident on a start line and pages it as login status
// unknown at 12:10.
func pageUnknown(t *testing.T, g standInGateway, path string, senders ...sender) {
	t.Helper()
	g.ibc(unknownLines...)
	for _, at := range []time.Time{tuesday(12, 0), tuesday(12, 10)} {
		if err := unknownThenLogoutFire(t, g, path, at, senders...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestALogoutAfterAnUnknownPageIsPagedOnce(t *testing.T) {
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	pageUnknown(t, g, path, p)
	if len(p.alerts) != 1 || !isUnknownPage(p.alerts[0]) {
		t.Fatalf("setup: want one login-status-unknown page, got %+v", p.alerts)
	}
	g.ibc(stoppedLines...)
	if err := unknownThenLogoutFire(t, g, path, tuesday(12, 20), p); err != nil {
		t.Fatal(err)
	}
	if len(p.alerts) != 2 || !isLoggedOutPage(p.alerts[1]) {
		t.Fatalf("IBC's logout after a login-status-unknown page was not paged with the logged-out remedy at once: %d pages, %+v", len(p.alerts), p.alerts[len(p.alerts)-1])
	}
	if p.alerts[1].Key != p.alerts[0].Key {
		t.Errorf("the logged-out page went under key %q, want the incident's %q", p.alerts[1].Key, p.alerts[0].Key)
	}
	for at := tuesday(12, 25); at.Before(tuesday(13, 20)); at = at.Add(5 * time.Minute) {
		if err := unknownThenLogoutFire(t, g, path, at, p); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.alerts) != 2 {
		t.Fatalf("%d pages before the reminder is due, want the one re-page only", len(p.alerts))
	}
	if err := unknownThenLogoutFire(t, g, path, tuesday(13, 20), p); err != nil {
		t.Fatal(err)
	}
	if len(p.alerts) != 3 || !isLoggedOutPage(p.alerts[2]) {
		t.Fatalf("the hourly reminder did not follow the re-page: %d pages", len(p.alerts))
	}
}

// The reverse change, from logged out to login status unknown, is not paged
// again: the new title waits for the reminder.
func TestAnUnknownStartAfterALogoutPageWaitsForTheReminder(t *testing.T) {
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	refused := []string{stamp(tuesday(10, 0), ibcCompleted), stamp(tuesday(11, 0), ibcRefused)}
	g.ibc(refused...)
	for _, at := range []time.Time{tuesday(12, 0), tuesday(12, 10)} {
		if err := unknownThenLogoutFire(t, g, path, at, p); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.alerts) != 1 || !isLoggedOutPage(p.alerts[0]) {
		t.Fatalf("setup: want one logged-out page, got %+v", p.alerts)
	}
	g.ibc(append(refused, stamp(tuesday(12, 15), ibcStarting))...)
	for at := tuesday(12, 20); at.Before(tuesday(13, 10)); at = at.Add(5 * time.Minute) {
		if err := unknownThenLogoutFire(t, g, path, at, p); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.alerts) != 1 {
		t.Fatalf("a change from logged out to login status unknown paged again before the reminder: %+v", p.alerts[len(p.alerts)-1])
	}
	if err := unknownThenLogoutFire(t, g, path, tuesday(13, 10), p); err != nil {
		t.Fatal(err)
	}
	if len(p.alerts) != 2 || !isUnknownPage(p.alerts[1]) {
		t.Fatalf("the reminder does not carry the login-status-unknown title: %+v", p.alerts)
	}
}

// A failed save at the firing that re-pages does not withhold the re-page; a
// later firing may repeat it.
func TestALogoutRepageIsSentWhenTheStateCannotBeSaved(t *testing.T) {
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	pageUnknown(t, g, path, p)
	g.ibc(stoppedLines...)
	writeErr := errors.New("synthetic disk full")
	saved := syncFile
	failStateWrites(t, writeErr)
	if err := unknownThenLogoutFire(t, g, path, tuesday(12, 20), p); !errors.Is(err, writeErr) {
		t.Fatalf("a failed save did not fail the firing: %v", err)
	}
	if len(p.alerts) != 2 || !isLoggedOutPage(p.alerts[1]) {
		t.Fatalf("a failed save withheld the logged-out re-page: %d pages", len(p.alerts))
	}
	syncFile = saved
	if err := unknownThenLogoutFire(t, g, path, tuesday(12, 25), p); err != nil {
		t.Fatal(err)
	}
	if last := p.alerts[len(p.alerts)-1]; !isLoggedOutPage(last) {
		t.Fatalf("the newest page is not the logged-out page: %+v", last)
	}
}

// A channel that fails to take the re-page is sent it at the next firing: the
// change is not consumed by the firing that saw it.
func TestALogoutRepageThatFailsToSendIsRetried(t *testing.T) {
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &flakySender{policyRecorder: policyRecorder{channel: "ntfy"}}
	pageUnknown(t, g, path, p)
	g.ibc(stoppedLines...)
	p.fail = true
	if err := unknownThenLogoutFire(t, g, path, tuesday(12, 20), p); err == nil {
		t.Fatal("a failed send did not fail the firing")
	}
	p.fail = false
	if err := unknownThenLogoutFire(t, g, path, tuesday(12, 25), p); err != nil {
		t.Fatal(err)
	}
	if len(p.alerts) != 2 || !isLoggedOutPage(p.alerts[1]) {
		t.Fatalf("the re-page that failed to send was not retried at the next firing: %d pages", len(p.alerts))
	}
}

// The other guarded title, a logged-in Gateway whose adapter lost IBKR, is
// paged again in the same way when IBC's own logout follows.
func TestALogoutAfterAnUnreachablePageIsPagedOnce(t *testing.T) {
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	adapters := []string{"ti-adapter-boost.service"}
	g.ibc(stamp(tuesday(8, 0), ibcCompleted))
	g.adapter(stamp(tuesday(8, 30), linkLost))
	for _, at := range []time.Time{tuesday(12, 0), tuesday(12, 10)} {
		if err := unknownThenLogoutFireWith(t, g, adapters, path, at, p); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.alerts) != 1 || !strings.Contains(p.alerts[0].Title, "logged in but IBKR's servers are unreachable") {
		t.Fatalf("setup: want one logged-in-but-unreachable page, got %+v", p.alerts)
	}
	g.ibc(stamp(tuesday(8, 0), ibcCompleted), stamp(tuesday(12, 15), ibcRefused))
	for _, at := range []time.Time{tuesday(12, 20), tuesday(12, 25)} {
		if err := unknownThenLogoutFireWith(t, g, adapters, path, at, p); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.alerts) != 2 || !isLoggedOutPage(p.alerts[1]) {
		t.Fatalf("IBC's logout after a logged-in-but-unreachable page was not paged once: %d pages", len(p.alerts))
	}
}

// failStateWritesAfter lets the firing's first state save through and fails
// every later one with writeErr (each save syncs the file and its folder).
func failStateWritesAfter(t *testing.T, writeErr error) {
	t.Helper()
	saved, calls := syncFile, 0
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		calls++
		if calls > 2 {
			return writeErr
		}
		return saved(f)
	}
}

// restartOnlyPaged opens an incident by the restart count alone, pages it at
// 12:10 with the start still failing, and returns the step with IBC's
// refusal at 12:15 in the journal.
func restartOnlyPaged(t *testing.T, senders ...sender) *stepGateway {
	t.Helper()
	s := newStepGateway(t, func(string) string { return "" }, senders...)
	s.unit = gatewayUnitSample{active: true}
	s.at(tuesday(11, 55)) // the restart baseline
	s.unit = gatewayUnitSample{restarts: 3}
	s.at(tuesday(12, 0))
	s.at(tuesday(12, 10))
	s.g.ibc(stamp(tuesday(12, 15), ibcRefused))
	s.unit = gatewayUnitSample{restarts: 6}
	return s
}

// The restart rule's own guarded title, an incident the restart count alone
// opened while the start is still failing, is paged again at once when IBC's
// logout follows, and the re-page survives a firing whose first save lands
// but whose later saves and send fail.
func TestALogoutAfterARestartOnlyPageIsPagedOnce(t *testing.T) {
	t.Run("at once", func(t *testing.T) {
		p := &policyRecorder{channel: "ntfy"}
		s := restartOnlyPaged(t, p)
		if len(p.alerts) != 1 || isLoggedOutPage(p.alerts[0]) {
			t.Fatalf("setup: want one restart-only page, got %+v", p.alerts)
		}
		s.at(tuesday(12, 20))
		if len(p.alerts) != 2 || !isLoggedOutPage(p.alerts[1]) || p.alerts[1].Key != p.alerts[0].Key {
			t.Fatalf("IBC's logout after a restart-only page was not paged at once under the same key: %+v", p.alerts)
		}
	})
	t.Run("a mid-firing save", func(t *testing.T) {
		p := &flakySender{policyRecorder: policyRecorder{channel: "ntfy"}}
		s := restartOnlyPaged(t, p)
		s.sendFaults = []time.Time{tuesday(12, 20)}
		p.fail = true
		saved := syncFile
		failStateWritesAfter(t, errors.New("synthetic disk full"))
		s.at(tuesday(12, 20))
		syncFile, p.fail = saved, false
		s.at(tuesday(12, 25))
		if len(p.alerts) != 2 || !isLoggedOutPage(p.alerts[1]) {
			t.Fatalf("a state saved mid-firing lost the logged-out re-page: %+v", p.alerts)
		}
	})
}

// moveEscalation rewrites the saved escalation clock of the incident's key to
// at, as a reset night's end leaves it, and fails if the clock is not saved.
func moveEscalation(t *testing.T, path string, at time.Time) {
	t.Helper()
	var state map[string]any
	if err := json.Unmarshal(readBytes(t, path), &state); err != nil {
		t.Fatal(err)
	}
	sent, _ := state["sent"].(map[string]any)
	key := channelKey("escalation", report.GatewayKey("synthetic"))
	if _, ok := sent[key]; !ok {
		t.Fatalf("setup: no saved %s in %v", key, sent)
	}
	sent[key] = at.UTC().Format(time.RFC3339)
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The re-page restarts only the reminder clock: a saved escalation clock
// later than the incident's start stays, so Pushover, away from the session,
// still waits the escalation delay counted from it (alerts-and-dashboard.md,
// "Paging invariant").
func TestALogoutRepageKeepsTheEscalationClock(t *testing.T) {
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	n, p := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	fire := func(at time.Time) {
		t.Helper()
		if err := gatewayStep(path, gatewayJournalChecker(g.path(), nil), func() (gatewayUnitSample, error) {
			return gatewayUnitSample{active: true}, nil
		}, "synthetic", sched, func() time.Time { return time.Time{} }, "", nil, []sender{n, p}, nil, func() time.Time { return at }, &pagingPolicy{after: 30 * time.Minute}); err != nil {
			t.Fatal(err)
		}
	}
	g.ibc(unknownLines...)
	fire(tuesday(18, 0))
	fire(tuesday(18, 10))
	if len(n.alerts) != 1 || !isUnknownPage(n.alerts[0]) {
		t.Fatalf("setup: want a login-status-unknown page on ntfy, got %+v", n.alerts)
	}
	moveEscalation(t, path, tuesday(18, 40))
	g.ibc(append(append([]string{}, unknownLines...), stamp(tuesday(18, 45), ibcStopped))...)
	fire(tuesday(18, 50))
	if logoutAlerts(n) != 1 {
		t.Fatalf("want the logged-out re-page on ntfy at 18:50, got %+v", n.alerts)
	}
	if logoutAlerts(p) != 0 {
		t.Fatalf("Pushover took the re-page at 18:50, inside the delay counted from the saved escalation clock (18:40): %+v", p.alerts)
	}
	fire(tuesday(19, 10))
	if logoutAlerts(p) != 1 {
		t.Fatalf("want the logged-out page on Pushover once the delay from 18:40 is over, got %+v", p.alerts)
	}
}

// A hand restart's start line after a logged-out page leaves the incident
// guarded, so a later refusal pages the logged-out title again at once: a
// repeated page is accepted, a missed one is not, and the start program's
// refusal limit bounds the repeats (docs/manual/server.md, "The Gateway is
// logged out").
func TestARefusalAfterAHandRestartsStartPagesTheLogoutAgain(t *testing.T) {
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	refused := []string{stamp(tuesday(10, 0), ibcCompleted), stamp(tuesday(11, 0), ibcRefused)}
	g.ibc(refused...)
	for _, at := range []time.Time{tuesday(12, 0), tuesday(12, 10)} {
		if err := unknownThenLogoutFire(t, g, path, at, p); err != nil {
			t.Fatal(err)
		}
	}
	started := append(append([]string{}, refused...), stamp(tuesday(12, 15), ibcStarting))
	g.ibc(started...)
	for at := tuesday(12, 20); !at.After(tuesday(12, 40)); at = at.Add(5 * time.Minute) {
		if err := unknownThenLogoutFire(t, g, path, at, p); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.alerts) != 1 {
		t.Fatalf("setup: want only the first logged-out page before the refusal, got %+v", p.alerts)
	}
	g.ibc(append(started, stamp(tuesday(12, 42), ibcRefused))...)
	if err := unknownThenLogoutFire(t, g, path, tuesday(12, 45), p); err != nil {
		t.Fatal(err)
	}
	if len(p.alerts) != 2 || !isLoggedOutPage(p.alerts[1]) {
		t.Fatalf("want the logged-out page again at once after the refusal, got %d pages", len(p.alerts))
	}
}

// After a backward clock step whose correction cannot be saved, a delivery
// time ahead of the clock still proves the grace had passed, so IBC's logout
// pages at once rather than waiting the grace again by the stepped clock, and
// the firing says the clock stepped back (docs/manual/server.md, "After a
// clock step").
func TestALogoutAfterABackwardClockStepIsPagedAtOnce(t *testing.T) {
	g := newStandInGateway(t)
	path := filepath.Join(t.TempDir(), "gateway.json")
	p := &policyRecorder{channel: "ntfy"}
	pageUnknown(t, g, path, p)
	if len(p.alerts) != 1 || !isUnknownPage(p.alerts[0]) {
		t.Fatalf("setup: want one login-status-unknown page, got %+v", p.alerts)
	}
	g.ibc(append(append([]string{}, unknownLines...), stamp(tuesday(12, 4), ibcStopped))...)
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	writeErr := errors.New("disk full")
	failStateWrites(t, writeErr)
	err = gatewayStep(path, gatewayJournalChecker(g.path(), nil), func() (gatewayUnitSample, error) {
		return gatewayUnitSample{active: true}, nil
	}, "synthetic", sched, func() time.Time { return time.Time{} }, "", func(s string) { notes = append(notes, s) }, []sender{p}, nil, func() time.Time { return tuesday(12, 5) }, nil)
	if !errors.Is(err, writeErr) {
		t.Fatalf("got %v, want the failed save", err)
	}
	if len(p.alerts) != 2 || !isLoggedOutPage(p.alerts[1]) {
		t.Fatalf("IBC's logout after a backward clock step waited the grace again: %d pages", len(p.alerts))
	}
	if len(notes) == 0 || !strings.Contains(strings.Join(notes, "\n"), "stepped back by at least 5m") {
		t.Errorf("the firing did not say the clock stepped back: %q", notes)
	}
}
