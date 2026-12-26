// An incident paged under a guarded title (login status unknown) that IBC's
// own logout evidence later shows logged out is paged again, once, under the
// same alert key, with the logged-out remedy; the reverse change waits for
// the reminder. Rules: docs/manual/server.md, "The Gateway is logged out";
// ADR 0019, "Alerting". Synthetic journals only; the firing's clock is
// injected.
package main

import (
	"errors"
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

// unknownThenLogout fires the joint Gateway's step with a steady unit sample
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
