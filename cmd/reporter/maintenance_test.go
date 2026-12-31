package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Maintenance holds operational unit failures and Gateway logouts while
// capital-safety alerts still page (alerts-and-dashboard.md, "Maintenance windows").

const markerName = "maintenance.json"

// openWindow writes a window into dir that opened a minute before from and
// ends at until, in the one layout ti-maintenance writes, and points the
// reporter and the hook at it (on the server the marker is in a folder only
// root can write; the tests' folder stands in for it).
func openWindow(t *testing.T, dir string, from, until time.Time) {
	t.Helper()
	opened := from.Add(-time.Minute).UTC()
	until = until.UTC()
	body := `{"id":"0123456789abcdef","opened":"` + opened.Format("2006-01-02T15:04:05Z") + `","until":"` + until.Format("2006-01-02T15:04:05Z") +
		`","opened_unix":` + strconv.FormatInt(opened.Unix(), 10) + `,"until_unix":` + strconv.FormatInt(until.Unix(), 10) + "}\n"
	if err := os.WriteFile(filepath.Join(dir, markerName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	pointAtMarker(t, dir)
}

// pointAtMarker makes dir's marker the one the reporter reads, for the test.
func pointAtMarker(t *testing.T, dir string) {
	t.Helper()
	was := maintenanceFileDefault
	maintenanceFileDefault = filepath.Join(dir, markerName)
	t.Cleanup(func() { maintenanceFileDefault = was })
}

func windowFile(dir string) string { return filepath.Join(dir, markerName) }

func recordText(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestMaintenanceHookPagesNearSession(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	at := tuesday(15, 30)
	openWindow(t, dir, at, at.Add(10*time.Minute))
	get := func(k string) string {
		if k == "TI_ESCALATE_AFTER" {
			return "session"
		}
		if v := monitored(unit, firstRun)(k); v != "" {
			return v
		}
		return withPushover(k)
	}
	if err := notifyAt(t, r, dir, newStandInSystemd(t), get, at, unit, "-channel", "ntfy,pushover"); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{ntfyHost, poHost} {
		if n := count(phoneTitles(t, r, host), unit+" failed"); n != 1 {
			t.Errorf("%s took %d hook pages, want 1", host, n)
		}
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the hook held a capital-safety failure")
	}
}

func TestMaintenanceUnitCheckNearSession(t *testing.T) {
	withBaseline(t)
	const adapter, reporter = "ti-adapter-boost.service", "ti-reporter@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.fail(adapter, reporter)
	dir := t.TempDir()
	at := tuesday(15, 30)
	openWindow(t, dir, at, at.Add(15*time.Minute))
	for i := range 2 {
		pings, err := unitsStateFiring(t, r, dir, systemd, at.Add(time.Duration(i)*5*time.Minute), adapter+","+reporter)
		if err != nil {
			t.Fatal(err)
		}
		if pings != 0 {
			t.Errorf("firing %d sent %d pings with the adapter failed", i, pings)
		}
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, adapter); n != 1 {
			t.Errorf("%s took %d backup pages, want 1", host, n)
		}
		var standing string
		for _, m := range r.to(host) {
			if strings.Contains(m, "state at reporter start") {
				standing = m
			}
		}
		if !strings.Contains(standing, adapter) || count(r.to(host), reporter) != 0 {
			t.Errorf("%s should name only the failed adapter at startup and hold the reporter: %q", host, standing)
		}
	}
}

func TestMaintenanceHoldEndsWhenSessionBecomesNear(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.fail(unit)
	dir := t.TempDir()
	openWindow(t, dir, tuesday(5, 25), tuesday(5, 45))
	for i, want := range []int{1, 0} {
		pings, err := unitsStateFiring(t, r, dir, systemd, tuesday(5, 25+5*i), unit)
		if err != nil {
			t.Fatal(err)
		}
		if pings != want || pagesFor(r, ntfyHost, unit) != i {
			t.Errorf("firing %d: got %d pings and %d pages, want %d and %d", i, pings, pagesFor(r, ntfyHost, unit), want, i)
		}
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the hold survived the start of session-near hours")
	}
}

func TestTheHookRecordsAFailureInsteadOfPagingWhileAWindowIsOpen(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	openWindow(t, dir, at, at.Add(10*time.Minute))
	const unit = "ti-engine@boost.service"
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), at, unit); err != nil {
		t.Fatalf("the hook failed in a window: %v", err)
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if got := r.to(host); len(got) != 0 {
			t.Errorf("%s was paged inside a window: %v", host, got)
		}
	}
	rec := recordText(t, dir, "unit-failures.json")
	if !strings.Contains(rec, "\"held:") || !strings.Contains(rec, "unit-failed:"+unit+"/"+firstRun) {
		t.Errorf("the failure is not recorded with the window noted:\n%s", rec)
	}
	if strings.Contains(rec, "ntfy|unit-failed") || strings.Contains(rec, "incidents|unit-failed") {
		t.Errorf("the record says a channel took a page that was never sent:\n%s", rec)
	}
}

func TestTheHookPagesWhenNoWindowIsOpenOrTheWindowHasExpired(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir string, at time.Time){
		"no marker": func(*testing.T, string, time.Time) {},
		"expired": func(t *testing.T, dir string, at time.Time) {
			openWindow(t, dir, at.Add(-20*time.Minute), at.Add(-time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			systemd := newStandInSystemd(t)
			dir := t.TempDir()
			at := t0.Add(time.Hour)
			setup(t, dir, at)
			const unit = "ti-engine@boost.service"
			if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), at, unit); err != nil {
				t.Fatal(err)
			}
			for _, host := range []string{ntfyHost, pdHost} {
				if n := pagesFor(r, host, unit); n != 1 {
					t.Errorf("%s took %d pages, want 1", host, n)
				}
			}
		})
	}
}

func TestAFailedUnitHeldInAWindowPagesOnceAtTheFiringAfterItCloses(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.fail(unit)
	dir := t.TempDir()
	start := t0.Add(time.Hour)
	openWindow(t, dir, start, start.Add(12*time.Minute))
	// The hook and two firings inside the window.
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), start, unit); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := firing(t, r, dir, systemd, start.Add(time.Duration(i)*5*time.Minute), unit); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, unit); n != 0 {
			t.Fatalf("%s was paged %d times for the unit inside the window: %v", host, n, r.to(host))
		}
	}
	if !strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the failure inside the window is not recorded")
	}
	// The window ends at +12m; the firing at +15m finds the unit still failed.
	for i := 3; i <= 5; i++ {
		if err := firing(t, r, dir, systemd, start.Add(time.Duration(i)*5*time.Minute), unit); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, unit); n != 1 {
			t.Errorf("%s took %d pages for the unit after the window closed, want exactly 1", host, n)
		}
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("a held record outlived the window that held it")
	}
}

func TestAUnitThatRecoveredInsideTheWindowResolvesQuietly(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	start := t0.Add(time.Hour)
	openWindow(t, dir, start, start.Add(12*time.Minute))
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), start, unit); err != nil {
		t.Fatal(err)
	}
	// systemd shows it active again by the next firing.
	for i := 1; i <= 5; i++ {
		if err := firing(t, r, dir, systemd, start.Add(time.Duration(i)*5*time.Minute), unit); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, unit); n != 0 {
			t.Errorf("%s was paged %d times for a unit that recovered inside the window", host, n)
		}
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the recovered unit's held record was not cleared")
	}
}

func TestAReminderDueInsideAWindowWaitsForItsClose(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	start := t0.Add(time.Hour)
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), start, unit); err != nil {
		t.Fatal(err)
	}
	systemd.fail(unit)
	// The hour's reminder falls due at +60m, inside a window from +58m to +70m.
	openWindow(t, dir, start.Add(58*time.Minute), start.Add(70*time.Minute))
	for _, m := range []int{60, 65} {
		if err := firing(t, r, dir, systemd, start.Add(time.Duration(m)*time.Minute), unit); err != nil {
			t.Fatal(err)
		}
	}
	reminders := func(host string) int { return count(r.to(host), unit+" still failing") }
	if n := reminders(ntfyHost) + reminders(pdHost); n != 0 {
		t.Fatalf("%d reminders inside the window", n)
	}
	if err := firing(t, r, dir, systemd, start.Add(75*time.Minute), unit); err != nil {
		t.Fatal(err)
	}
	if reminders(ntfyHost) != 1 || reminders(pdHost) != 1 {
		t.Errorf("the reminder was not sent once the window closed: ntfy %d, incidents %d", reminders(ntfyHost), reminders(pdHost))
	}
}

func TestAWindowedFiringStillPingsTheHeartbeatThoughAHeldUnitIsFailed(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	e, server := newStandInEndpoint(t)
	systemd := newStandInSystemd(t)
	systemd.fail(unit)
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	fire := func() {
		t.Helper()
		environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath}
		args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
		args = withPassingClock(t, args)
		if err := run(args, env(environment), func() time.Time { return at }, &bytes.Buffer{}, server.Client()); err != nil {
			t.Fatal(err)
		}
	}
	fire()
	if e.count("ping") != 0 {
		t.Fatalf("pinged with a trading unit failed and no window: %v", e.events)
	}
	openWindow(t, dir, at, at.Add(10*time.Minute))
	fire()
	if e.count("ping") != 1 {
		t.Errorf("pings = %d inside a window, want 1 (events %v)", e.count("ping"), e.events)
	}
	// Once the window has closed the failed unit withholds the ping again.
	at = at.Add(20 * time.Minute)
	fire()
	if e.count("ping") != 1 {
		t.Errorf("pings = %d after the window closed with the unit still failed, want still 1 (events %v)", e.count("ping"), e.events)
	}
}

// A window is open for a firing only if it is open when the firing starts and
// still open when it delivers: one that closes mid-firing holds nothing from
// then on, so the failed unit pages and withholds the ping.
func TestAWindowThatClosesDuringAFiringHoldsNothingFromThenOn(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.fail(unit)
	dir := t.TempDir()
	start := t0.Add(time.Hour)
	openWindow(t, dir, start, start.Add(10*time.Minute))
	calls := 0
	clock := func() time.Time {
		calls++
		if calls == 1 {
			return start // the firing starts inside the window
		}
		return start.Add(20 * time.Minute) // and it has closed by the time anything is delivered
	}
	environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://" + ntfyHost, "TI_HEARTBEAT_URL": "https://hc.test/ping/x"}
	args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
	args = withPassingClock(t, args)
	var out bytes.Buffer
	if err := run(args, env(environment), clock, &out, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	if lines := withheldLines(out.String()); len(lines) != 0 {
		t.Fatalf("the clock gate, not the failed unit, stopped the ping: %q", lines)
	}
	if n := len(r.to("hc.test")); n != 0 {
		t.Errorf("pinged with a failed unit after the window closed mid-firing: %d pings", n)
	}
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Errorf("the failed unit was paged %d times after the window closed mid-firing, want 1", n)
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the unit was held by a window that had closed")
	}
}

// No reader removes a marker: an expired one already reads closed, and a
// start that replaces it a moment later must never be undone by a reader that
// read the old one.
func TestNoReaderRemovesAnExpiredMarker(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	openWindow(t, dir, at.Add(-time.Hour), at.Add(-30*time.Minute))
	if err := firing(t, r, dir, systemd, at, "ti-adapter-boost.service"); err != nil {
		t.Fatal(err)
	}
	if err := notifyAt(t, r, dir, systemd, monitored("ti-engine@boost.service", firstRun), at, "ti-engine@boost.service"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(windowFile(dir)); err != nil {
		t.Errorf("a reader removed the expired marker: %v", err)
	}
}

// A window records an outage and pages nothing; it does not move the outage's
// start, so the normal 10 minutes still count from it. An outage already older
// than that when the window closes pages at the first firing after.
func TestAnOldGatewayOutageHeldByAWindowPagesAtTheFiringAfterItCloses(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.logout()
	dir := t.TempDir()
	openWindow(t, dir, tuesday(14, 0), tuesday(14, 25))
	path := writeRun(t, t.TempDir(), haltedEntries(t)[:3])
	for _, at := range []time.Time{tuesday(14, 0), tuesday(14, 10), tuesday(14, 15), tuesday(14, 20)} {
		if err := gatewayRunEnv(t, r, dir, g.path(), "boost", at, map[string]string{"TI_HEARTBEAT_URL": "https://hc.test/ping/x"}, "-journal", path); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(r.to("hc.test")); n != 4 {
		t.Errorf("got %d pings with only a held Gateway logout, want 4", n)
	}
	if n := gatewayPages(r); n != 0 {
		t.Fatalf("%d gateway pages inside the window", n)
	}
	if !strings.Contains(recordText(t, dir, "host-gateway.json"), "held_in_maintenance_until") {
		t.Errorf("the held outage is not recorded with the window noted:\n%s", recordText(t, dir, "host-gateway.json"))
	}
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 26)); err != nil {
		t.Fatal(err)
	}
	if n := gatewayPages(r); n != 2 {
		t.Errorf("%d gateway pages at the first firing after the window, want 1 per channel", n)
	}
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 31)); err != nil {
		t.Fatal(err)
	}
	if n := gatewayPages(r); n != 2 {
		t.Errorf("the page repeated at once: %d", n)
	}
}

func TestAShortGatewayOutageHeldByAWindowDoesNotPageWhenItCloses(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.logout()
	dir := t.TempDir()
	// First seen at 14:20, six minutes before the window closes at 14:25 and
	// 14:26's firing: the Gateway may simply still be logging in.
	openWindow(t, dir, tuesday(14, 0), tuesday(14, 25))
	for _, at := range []time.Time{tuesday(14, 20), tuesday(14, 22)} {
		if err := gatewayRun(t, r, dir, g.path(), "boost", at); err != nil {
			t.Fatal(err)
		}
	}
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 26)); err != nil {
		t.Fatal(err)
	}
	if n := gatewayPages(r); n != 0 {
		t.Errorf("%d gateway pages for a six-minute outage when the window closed", n)
	}
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 31)); err != nil {
		t.Fatal(err)
	}
	if n := gatewayPages(r); n != 2 {
		t.Errorf("%d gateway pages once the outage is 10 minutes old, want 1 per channel", n)
	}
}

func TestAGatewayThatLoggedInAgainInsideTheWindowPagesNothing(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.logout()
	dir := t.TempDir()
	openWindow(t, dir, tuesday(14, 0), tuesday(14, 25))
	for _, at := range []time.Time{tuesday(14, 0), tuesday(14, 12)} {
		if err := gatewayRun(t, r, dir, g.path(), "boost", at); err != nil {
			t.Fatal(err)
		}
	}
	g.login(tuesday(14, 15))
	for _, at := range []time.Time{tuesday(14, 15), tuesday(14, 30), tuesday(14, 45)} {
		if err := gatewayRun(t, r, dir, g.path(), "boost", at); err != nil {
			t.Fatal(err)
		}
	}
	if n := gatewayPages(r); n != 0 {
		t.Errorf("%d gateway pages for an outage that ended inside the window", n)
	}
}

// pendingCashEntries is a run whose reconciliation found only the cash
// different on a day the Flex reader has not read: it alerts and moves no
// state.
func pendingCashEntries(t *testing.T) []journal.Entry {
	entries := haltedEntries(t)[:3]
	obs := event.ReconciliationPayload{
		AccountID: "joint", ReconciliationID: "close:r", Trigger: event.ReconciliationTriggerMorning, AsOf: t0,
		Unreadable: []string{}, Positions: []event.AccountPosition{}, TotalCash: 1500, Currency: "USD",
	}
	result := event.ReconciliationResultPayload{
		AccountID: "joint", ReconciliationID: "close:r", InputID: "reconciliation", AnchorID: "snap",
		Classification: event.ReconciliationPendingCashRead, Action: event.ReconciliationActionAlert, CashCompared: true, Currency: "USD",
		Components: []event.ReconciliationComponent{{Component: event.ReconciliationComponentCash, Book: 100000, Expected: 100000, Observed: 150000, Residual: 50000, Explanations: []string{}}},
		Detail:     "pending-cash-read: total cash: the gate's detail",
	}
	r := envelope(t, 5, event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, "result", obs.AsOf, result)
	r.CausationID = "reconciliation"
	return append(entries,
		journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 4, event.ReconciliationEventType, event.ReconciliationSchemaVersion, "reconciliation", obs.AsOf, obs)},
		journal.Entry{Kind: journal.KindDecision, Envelope: r})
}

func journalFiring(t *testing.T, r *relay, dir string, entries []journal.Entry, at time.Time) {
	t.Helper()
	path := writeRun(t, dir, entries)
	if err := os.Chtimes(path, t0, t0); err != nil {
		t.Fatal(err)
	}
	args := []string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents"}
	if err := run(args, twoChannels(), func() time.Time { return at }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
}

// No install causes a reconciliation, and a cash decrease is a money signal:
// a window holds no reconciliation of any kind.
func TestAPendingCashReconciliationIsNeverHeldByAWindow(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	openWindow(t, dir, at, at.Add(10*time.Minute))
	journalFiring(t, r, dir, pendingCashEntries(t), at)
	for _, host := range []string{ntfyHost, pdHost} {
		if n := count(r.to(host), "reconciliation pending-cash-read"); n != 1 {
			t.Errorf("%s took %d pending-cash pages inside the window, want 1", host, n)
		}
	}
}

// Whatever a window holds, an order refused and a Halted account page as they
// always do (internal/report, NeverHeld).
func TestCapitalSafetyAlertsInsideAWindowStillPage(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	openWindow(t, dir, at, at.Add(10*time.Minute))
	journalFiring(t, r, dir, haltedEntries(t), at)
	for _, host := range []string{ntfyHost, pdHost} {
		got := strings.Join(r.to(host), "\n")
		if !strings.Contains(got, "engine halted") || !strings.Contains(got, "order refused") {
			t.Errorf("%s: the refusal and the halt must page inside a window:\n%s", host, got)
		}
	}
}

func TestAnUnexplainedReconciliationThatDegradesTheAccountIsNeverHeld(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	openWindow(t, dir, at, at.Add(10*time.Minute))
	journalFiring(t, r, dir, mismatchEntries(t), at)
	for _, host := range []string{ntfyHost, pdHost} {
		if n := count(r.to(host), "reconciliation unexplained"); n != 1 {
			t.Errorf("%s took %d pages for a reconciliation that Degrades the account inside a window, want 1: %v", host, n, r.to(host))
		}
	}
}

func TestTheDailySummaryIsUnchangedByAWindow(t *testing.T) {
	counts := map[bool]int{}
	for _, windowed := range []bool{false, true} {
		r := &relay{sent: map[string][]string{}}
		dir := t.TempDir()
		at := t0.Add(time.Hour)
		if windowed {
			openWindow(t, dir, at, at.Add(10*time.Minute))
		}
		path := writeJournal(t, dir)
		args := []string{"-journal", path, "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents", "-summary"}
		if err := run(args, twoChannels(), func() time.Time { return at }, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		counts[windowed] = count(r.to(ntfyHost), "daily summary")
	}
	if counts[false] == 0 || counts[true] != counts[false] {
		t.Errorf("daily summaries delivered: %d without a window, %d inside one; want the same, and not none", counts[false], counts[true])
	}
}

// A held failure that recovers inside the window is marked handled, so a
// stale redelivery of the same failed run after the window never pages it.
func TestAHeldFailureThatRecoveredIsNotPagedByAStaleRedelivery(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	start := t0.Add(time.Hour)
	openWindow(t, dir, start, start.Add(12*time.Minute))
	if err := notifyAt(t, r, dir, systemd, monitored(dataJob, firstRun), start, dataJob); err != nil {
		t.Fatal(err)
	}
	// The data job runs well again inside the window.
	if err := firing(t, r, dir, systemd, start.Add(5*time.Minute), "ti-engine@boost.service", "-resolve-units", dataJob); err != nil {
		t.Fatal(err)
	}
	// After the window, systemd hands the hook that same failed run again.
	if err := notifyAt(t, r, dir, systemd, monitored(dataJob, firstRun), start.Add(30*time.Minute), dataJob); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, dataJob); n != 0 {
			t.Errorf("%s was paged %d times for a failed run that recovered inside the window", host, n)
		}
	}
}

// Each hold decision asks the window at that moment, not once for the step:
// the window ends while the first unit is judged, and the second is paged.
func TestTheWindowIsAskedAtEachUnitsDecision(t *testing.T) {
	const a, b = "ti-adapter-boost.service", "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	at := t0.Add(time.Hour)
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	window := func() time.Time {
		asked++
		if asked == 1 {
			return at.Add(10 * time.Minute) // open for the first unit
		}
		return time.Time{} // closed by the second
	}
	samples := map[string]unitSample{a: {failed: true, invocation: firstRun}, b: {failed: true, invocation: firstRun}}
	if _, err := unitStep(path, []string{a, b}, nil, samples, at, systemd.journalctl(), nil, senders, setAside, at, nil, sessionNear(at), time.Hour, window, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if asked < 2 {
		t.Fatalf("the window was asked %d times for two decisions", asked)
	}
	if n := pagesFor(r, ntfyHost, a); n != 0 {
		t.Errorf("%s was paged %d times: the window was open at its decision", a, n)
	}
	if n := pagesFor(r, ntfyHost, b); n != 1 {
		t.Errorf("%s was paged %d times: the window had closed at its decision, want 1", b, n)
	}
}

// A window that ends while the Gateway's journal is being read holds nothing:
// the stand-in journalctl removes the marker as it runs.
func TestAWindowThatEndsDuringTheGatewayCheckHoldsNothing(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.logout()
	dir := t.TempDir()
	openWindow(t, dir, tuesday(14, 0), tuesday(14, 25))
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 0)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.dir, "rmwin"), []byte(windowFile(dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 15)); err != nil {
		t.Fatal(err)
	}
	if n := gatewayPages(r); n != 2 {
		t.Errorf("%d gateway pages when the window ended during the check, want 1 per channel", n)
	}
}

// holdFor is the one decision: only the install's own noise is held, and
// no capital-safety kind ever is.
func TestOnlyAFailedUnitAndALoggedOutGatewayAreHeldAndNoNeverHeldKindIs(t *testing.T) {
	open := func() time.Time { return t0 }
	for _, k := range report.NeverHeld {
		if !holdFor(report.Alert{Kind: k}, true, open).IsZero() {
			t.Errorf("%s is held by a window", k)
		}
	}
	for _, k := range []report.Kind{report.KindUnitFailed, report.KindGatewayLoggedOut} {
		if holdFor(report.Alert{Kind: k}, false, open).IsZero() {
			t.Errorf("%s is not held by an open window", k)
		}
		if !holdFor(report.Alert{Kind: k}, false, func() time.Time { return time.Time{} }).IsZero() {
			t.Errorf("%s is held by a window that is closed", k)
		}
	}
}

// A held failure of a unit this firing does not sample belongs to the instance
// that does: it is left untouched, never dropped and never marked handled.
func TestAHeldFailureOfAnUnsampledUnitIsLeftUntouched(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	start := t0.Add(time.Hour)
	openWindow(t, dir, start, start.Add(10*time.Minute))
	if err := notifyAt(t, r, dir, systemd, monitored(dataJob, firstRun), start, dataJob); err != nil {
		t.Fatal(err)
	}
	before := recordText(t, dir, "unit-failures.json")
	if err := firing(t, r, dir, systemd, start.Add(20*time.Minute), "ti-engine@boost.service"); err != nil {
		t.Fatal(err)
	}
	after := recordText(t, dir, "unit-failures.json")
	if !strings.Contains(after, "\"held:") || !strings.Contains(after, "unit-failed:"+dataJob+"/"+firstRun) {
		t.Errorf("the unsampled unit's held record was dropped:\n%s", after)
	}
	if strings.Contains(after, "handled|") {
		t.Errorf("the unsampled unit's run was marked handled:\n%s", after)
	}
	_ = before
	if n := count(r.to(ntfyHost), "maintenance window closed"); n != 0 {
		t.Errorf("a close summary was sent for a unit this firing does not sample")
	}
}

// A healthy sample older than a held failure says nothing about it: the
// record is kept, and the run is not marked handled.
func TestAHealthySampleOlderThanAHeldFailureDoesNotRecoverIt(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	at := t0.Add(time.Hour)
	openWindow(t, dir, at, at.Add(10*time.Minute))
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), at, unit); err != nil {
		t.Fatal(err)
	}
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	sampled := map[string]unitSample{unit: {state: "active"}}
	// Sampled a minute BEFORE the hook recorded the failure, judged after the window.
	if _, err := unitStep(path, []string{unit}, nil, sampled, at.Add(-time.Minute), systemd.journalctl(), nil, senders, setAside, at.Add(20*time.Minute), nil, sessionNear(at.Add(20*time.Minute)), time.Hour, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	rec := recordText(t, path[:len(path)-len("unit-failures.json")], "unit-failures.json")
	if !strings.Contains(rec, "\"held:") || strings.Contains(rec, "handled|") {
		t.Errorf("a stale healthy sample recovered a newer held failure:\n%s", rec)
	}
}

// A marker that is there and cannot be read as a window is said once, never
// paged, and never removed.
func TestAMarkerThatIsNotAWindowIsSaidOnceAndNeverPaged(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	if err := os.WriteFile(windowFile(dir), []byte("{\"id\": \"typo\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pointAtMarker(t, dir)
	var out bytes.Buffer
	for i := 0; i < 3; i++ {
		args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents", "-units", "ti-adapter-boost.service", "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
		if err := run(args, twoChannels(), func() time.Time { return at.Add(time.Duration(i) * 5 * time.Minute) }, &out, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(out.String(), "maintenance marker"); n != 1 {
		t.Errorf("the bad marker was mentioned %d times in three firings, want once:\n%s", n, out.String())
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := count(r.to(host), "maintenance marker"); n != 0 {
			t.Errorf("%s was paged about the marker", host)
		}
	}
	if _, err := os.Stat(windowFile(dir)); err != nil {
		t.Errorf("the marker was removed: %v", err)
	}
}

// A held failure that recovered is handled for the hook too, trading units
// included: a late redelivery of the same failed run does not page.
func TestAStaleHookRedeliveryOfARecoveredHeldTradingUnitDoesNotPage(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	start := t0.Add(time.Hour)
	openWindow(t, dir, start, start.Add(12*time.Minute))
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), start, unit); err != nil {
		t.Fatal(err)
	}
	if err := firing(t, r, dir, systemd, start.Add(5*time.Minute), unit); err != nil {
		t.Fatal(err)
	}
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), start.Add(30*time.Minute), unit); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, unit); n != 0 {
			t.Errorf("%s was paged %d times by a stale redelivery of a recovered run", host, n)
		}
	}
}

// The reporter's own unit: a clean firing marks its held failures handled
// instead of forgetting them, so a delayed hook for the same run is silent.
func TestCleaningTheReportersOwnUnitMarksItsHeldRunsHandled(t *testing.T) {
	const unit = "ti-reporter@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	start := t0.Add(time.Hour)
	openWindow(t, dir, start, start.Add(10*time.Minute))
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), start, unit); err != nil {
		t.Fatal(err)
	}
	if err := clearUnit(path, unit, "", nil, nil, start.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	rec := recordText(t, dir, "unit-failures.json")
	if strings.Contains(rec, "\"held:") || !strings.Contains(rec, "handled|"+unit+"/"+firstRun) {
		t.Errorf("clearUnit must mark the held run handled and forget the hold:\n%s", rec)
	}
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), start.Add(30*time.Minute), unit); err != nil {
		t.Fatal(err)
	}
	if n := pagesFor(r, ntfyHost, unit); n != 0 {
		t.Errorf("a delayed hook paged %d times for a run the reporter had seen well", n)
	}
}

// Every capital-safety kind, handed to the reporter as an alert of the run
// inside an open window, pages on each channel: the table is the NeverHeld
// list itself, so a kind added to it is tested at once.
func TestEveryNeverHeldKindPagesThroughARealFiringInsideAWindow(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	at := t0.Add(time.Hour)
	openWindow(t, dir, at, at.Add(10*time.Minute))
	was := journalReader
	t.Cleanup(func() { journalReader = was })
	journalReader = func(path, instance string, now time.Time, ack time.Duration, seen map[string]bool) (report.History, []event.Envelope, string, []report.Alert, error) {
		history, envelopes, account, alerts, err := was(path, instance, now, ack, seen)
		for _, k := range report.NeverHeld {
			alerts = append(alerts, report.Alert{Key: "never-held:" + string(k), Kind: k, Severity: report.Urgent, AccountID: account, At: at, Title: account + ": never-held " + string(k), Body: "a " + string(k) + " alert"})
		}
		return history, envelopes, account, alerts, err
	}
	journalFiring(t, r, dir, haltedEntries(t), at)
	for _, k := range report.NeverHeld {
		for _, host := range []string{ntfyHost, pdHost} {
			if n := count(r.to(host), "never-held "+string(k)); n != 1 {
				t.Errorf("%s took %d pages for a %s alert inside a window, want 1", host, n, k)
			}
		}
	}
}

// firingWith runs one reporter firing with a daily summary, sampling units, and
// returns what it printed.
func firingWith(t *testing.T, r http.RoundTripper, dir string, systemd standInSystemd, at time.Time, units string, extra ...string) string {
	t.Helper()
	var out bytes.Buffer
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents", "-units", units, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
	args = append(args, extra...)
	if err := run(args, twoChannels(), func() time.Time { return at }, &out, &http.Client{Transport: r}); err != nil {
		t.Fatalf("firing at %v: %v", at, err)
	}
	return out.String()
}

// What a window held and that then recovered is not a message: the first
// firing after the close marks it handled and says so in one output line, and
// nothing is said while the window is open.
func TestARecoveredHeldUnitIsMarkedHandledAndSaidInOneLineAtTheClose(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	start := t0.Add(time.Hour)
	openWindow(t, dir, start, start.Add(10*time.Minute))
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), start, unit); err != nil {
		t.Fatal(err)
	}
	line := "held during maintenance and recovered: " + unit
	if out := firingWith(t, r, dir, systemd, start.Add(5*time.Minute), unit); strings.Contains(out, line) {
		t.Fatalf("said while the window was open:\n%s", out)
	}
	var said int
	for i := 0; i < 3; i++ {
		said += strings.Count(firingWith(t, r, dir, systemd, start.Add(time.Duration(15+5*i)*time.Minute), unit), line)
	}
	if said != 1 {
		t.Errorf("the line was said %d times after the close, want once", said)
	}
	for _, host := range []string{ntfyHost, pdHost} {
		if n := count(r.to(host), "maintenance window closed"); n != 0 {
			t.Errorf("%s took a close message: the close is a page or a line, not a message", host)
		}
	}
	rec := recordText(t, dir, "unit-failures.json")
	if strings.Contains(rec, "\"held:") || !strings.Contains(rec, "handled|"+unit+"/"+firstRun) {
		t.Errorf("the held run must be handled and the hold gone:\n%s", rec)
	}
}

// A Gateway that logs in again inside the window is handled at the close, like
// a unit, with one line and none before.
func TestAGatewayThatRecoversInsideTheWindowIsHandledAtTheClose(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.logout()
	dir := t.TempDir()
	openWindow(t, dir, tuesday(14, 5), tuesday(14, 25))
	say := func(at time.Time) string {
		return gatewayOutput(t, r, dir, g, at)
	}
	say(tuesday(14, 5))
	g.login(tuesday(14, 10))
	for _, at := range []time.Time{tuesday(14, 10), tuesday(14, 20)} {
		if out := say(at); strings.Contains(out, "held during maintenance") {
			t.Fatalf("said while the window was open: %s", out)
		}
	}
	var said int
	for _, at := range []time.Time{tuesday(14, 26), tuesday(14, 31)} {
		said += strings.Count(say(at), "held during maintenance and recovered: IB Gateway")
	}
	if said != 1 {
		t.Errorf("the Gateway's recovery was said %d times after the close, want once", said)
	}
	if n := gatewayPages(r); n != 0 {
		t.Errorf("%d gateway pages for an outage that recovered", n)
	}
}

// gatewayOutput is one Gateway firing, returning what the reporter printed.
func gatewayOutput(t *testing.T, r http.RoundTripper, dir string, g standInGateway, at time.Time) string {
	t.Helper()
	var out bytes.Buffer
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents", "-repeat-interval", "30m",
		"-account", "boost", "-journalctl", g.path(), "-systemctl", filepath.Join(filepath.Dir(g.path()), "systemctl"), "-gateway-adapters", "ti-adapter-boost.service", "-gateway-owner", "boost"}
	if err := run(args, twoChannels(), func() time.Time { return at }, &out, &http.Client{Transport: r}); err != nil {
		t.Fatalf("gateway firing at %v: %v", at, err)
	}
	return out.String()
}

// A page is never held back by the bookkeeping of a hold: the shared record
// cannot be read or written here, and the old Gateway outage still pages.
func TestAGatewayPageIsNotBlockedByTheHoldBookkeeping(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.logout()
	dir := t.TempDir()
	openWindow(t, dir, tuesday(14, 0), tuesday(14, 25))
	for _, at := range []time.Time{tuesday(14, 0), tuesday(14, 10)} {
		if err := gatewayRun(t, r, dir, g.path(), "boost", at); err != nil {
			t.Fatal(err)
		}
	}
	// The shared record becomes unreadable (a directory where the file was).
	shared := filepath.Join(dir, "unit-failures.json")
	if err := os.Remove(shared); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 26)); err == nil {
		t.Error("the bookkeeping fault was not reported with the firing's errors")
	}
	if n := gatewayPages(r); n != 2 {
		t.Errorf("%d gateway pages with the hold bookkeeping broken, want 1 per channel", n)
	}
}

// Two windows back to back, each holding a Gateway outage and a unit's failure
// that then recover: every hold of each window is handled once and said once.
func TestTwoWindowsEachHandleTheirGatewayAndUnitHoldsOnce(t *testing.T) {
	const a, b = "ti-adapter-boost.service", "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	var said strings.Builder
	fire := func(at time.Time, extra ...string) {
		t.Helper()
		var out bytes.Buffer
		args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents", "-repeat-interval", "30m",
			"-account", "boost", "-units", a + "," + b, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl(),
			"-gateway-adapters", a, "-gateway-owner", "boost"}
		// The Gateway's journal and the units' share the stand-in journalctl and
		// systemctl of the Gateway, which answers both.
		args = append(args, "-gateway-state", filepath.Join(dir, "host-gateway.json"))
		args = append(args, extra...)
		args = replaceFlag(args, "-journalctl", g.path())
		args = replaceFlag(args, "-systemctl", filepath.Join(g.dir, "systemctl"))
		if err := run(args, twoChannels(), func() time.Time { return at }, &out, &http.Client{Transport: r}); err != nil {
			t.Fatalf("firing at %v: %v", at, err)
		}
		said.WriteString(out.String())
	}
	window := func(from, until time.Time, unit string) {
		openWindow(t, dir, from, until)
		g.logout()
		if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), from, unit); err != nil {
			t.Fatal(err)
		}
		fire(from.Add(time.Minute))
		g.login(until)
	}
	window(tuesday(17, 0), tuesday(17, 10), a)
	fire(tuesday(17, 12))
	window(tuesday(17, 30), tuesday(17, 40), b)
	fire(tuesday(17, 45))
	out := said.String()
	for _, want := range []string{"held during maintenance and recovered: " + a, "held during maintenance and recovered: " + b} {
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("%q was said %d times, want once:\n%s", want, n, out)
		}
	}
	if n := strings.Count(out, "held during maintenance and recovered: IB Gateway"); n != 2 {
		t.Errorf("the Gateway's two recoveries were said %d times, want 2:\n%s", n, out)
	}
	if n := gatewayPages(r); n != 0 {
		t.Errorf("%d gateway pages for outages that recovered", n)
	}
}

// replaceFlag returns args with the value of flag changed.
func replaceFlag(args []string, flag, value string) []string {
	out := append([]string{}, args...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == flag {
			out[i+1] = value
		}
	}
	return out
}

// An outage a window held that is still under ten minutes old when the window
// closes keeps its hold: if it then logs in, the window's hold is handled and
// said, never lost.
func TestAShortHeldOutageThatRecoversAfterTheCloseIsHandled(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	g := newStandInGateway(t)
	g.logout()
	dir := t.TempDir()
	openWindow(t, dir, tuesday(14, 0), tuesday(14, 25))
	gatewayOutput(t, r, dir, g, tuesday(14, 20))
	if out := gatewayOutput(t, r, dir, g, tuesday(14, 26)); strings.Contains(out, "held during maintenance") {
		t.Fatalf("said while the outage was still out: %s", out)
	}
	g.login(tuesday(14, 31))
	out := gatewayOutput(t, r, dir, g, tuesday(14, 31))
	if n := strings.Count(out, "held during maintenance and recovered: IB Gateway"); n != 1 {
		t.Errorf("the recovery was said %d times, want once:\n%s", n, out)
	}
	if n := gatewayPages(r); n != 0 {
		t.Errorf("%d gateway pages for an outage of 6 minutes", n)
	}
}

// One firing classifies a failed unit once: a firing that starts just before
// 16:00 ET and runs past it pages the failure at startup, holds nothing and
// sends no ping (alerts-and-dashboard.md, "Maintenance windows"). The clock
// moves past 16:00 once the firing has delivered its first alert.
func TestOneFiringClassifiesTheSessionOnce(t *testing.T) {
	withBaseline(t)
	const unit = "ti-engine@boost.service"
	const hb = "hc.private.test"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.fail(unit)
	dir := t.TempDir()
	before, after := tuesday(15, 59).Add(59*time.Second), tuesday(16, 0).Add(30*time.Second)
	openWindow(t, dir, tuesday(15, 55), tuesday(16, 20))
	clock := func() time.Time {
		if len(r.to(ntfyHost)) > 0 {
			return after
		}
		return before
	}
	getenv := func(k string) string {
		if k == "TI_HEARTBEAT_URL" {
			return "https://" + hb + "/ping/uuid"
		}
		return twoChannels()(k)
	}
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents",
		"-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
	args = withPassingClock(t, args)
	var out bytes.Buffer
	if err := run(args, getenv, clock, &out, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	if lines := withheldLines(out.String()); len(lines) != 0 {
		t.Fatalf("the clock gate, not the failed unit, stopped the ping: %q", lines)
	}
	if n := len(r.to(hb)); n != 0 {
		t.Errorf("sent %d pings with a capital-safety failure paged at startup", n)
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the firing held a failure it classified as capital-safety")
	}
}

// The hook classifies a failure once, under the unit-state lock, as near when
// either its own observation or the reading under the lock is near: a hook
// that starts on one side of 05:30 or 16:00 ET and records on the other is
// never held and pages every channel, never one routed by the other side's
// rule (alerts-and-dashboard.md, "Maintenance windows"; "Paging invariant").
// The clock moves on after the hook's first reading.
func TestTheHookClassifiesOnceUnderTheLock(t *testing.T) {
	const unit = "ti-engine@boost.service"
	for name, c := range map[string]struct {
		before, after time.Time
		paged         bool
	}{
		"into quiet hours":   {tuesday(15, 59).Add(59 * time.Second), tuesday(16, 0).Add(30 * time.Second), true},
		"into session hours": {tuesday(5, 29).Add(59 * time.Second), tuesday(5, 30).Add(30 * time.Second), true},
	} {
		t.Run(name, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			dir := t.TempDir()
			openWindow(t, dir, c.before.Add(-5*time.Minute), c.before.Add(20*time.Minute))
			get := func(k string) string {
				if k == "TI_ESCALATE_AFTER" {
					return "session"
				}
				if v := monitored(unit, firstRun)(k); v != "" {
					return v
				}
				return withPushover(k)
			}
			calls := 0
			clock := func() time.Time {
				calls++
				if calls == 1 {
					return c.before
				}
				return c.after
			}
			systemd := newStandInSystemd(t)
			args := []string{"notify-unit-failed", "-state", filepath.Join(dir, "unit-failures.json"), "-channel", "ntfy,pushover", "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), unit}
			if err := run(args, get, clock, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
				t.Fatal(err)
			}
			held := strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:")
			for _, host := range []string{ntfyHost, poHost} {
				n := count(phoneTitles(t, r, host), unit+" failed")
				if want := map[bool]int{true: 1, false: 0}[c.paged]; n != want {
					t.Errorf("%s took %d pages, want %d", host, n, want)
				}
			}
			if held == c.paged {
				t.Errorf("held=%t, want %t", held, !c.paged)
			}
		})
	}
}

// A released hold never silences the failed run now paged: A opened an
// episode before the window, the window held it, the later run B joined the
// episode after the close while the incidents channel was down, and the
// firing that releases the hold still retries the episode's page there and
// keeps reminding of it (ADR 0019, "Alerting": a fault that persists is not
// left silent; alerts-and-dashboard.md, "Maintenance windows").
func TestAReleasedHoldStillRetriesAndRemindsTheFailedRun(t *testing.T) {
	withBaseline(t)
	const unit = "ti-engine@boost.service"
	f := &refusingHost{relay: &relay{sent: map[string][]string{}}, host: pdHost, down: true}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	firing := func(at time.Time) error {
		args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents",
			"-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
		return run(args, twoChannels(), func() time.Time { return at }, &bytes.Buffer{}, &http.Client{Transport: f})
	}
	_ = notifyAt(t, f, dir, systemd, monitored(unit, firstRun), tuesday(17, 0), unit)
	openWindow(t, dir, tuesday(17, 4), tuesday(17, 20))
	systemd.fail(unit)
	_ = firing(tuesday(17, 5))
	if !strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Fatal("the window held nothing")
	}
	systemd.invoke(secondRun)
	_ = notifyAt(t, f, dir, systemd, monitored(unit, secondRun), tuesday(17, 22), unit)
	f.down = false
	if err := firing(tuesday(17, 25)); err != nil {
		t.Fatal(err)
	}
	if n := pagesFor(f.relay, pdHost, unit); n != 1 {
		t.Errorf("the incidents channel took %d pages of the episode after the release, want 1", n)
	}
	if err := firing(tuesday(18, 30)); err != nil {
		t.Fatal(err)
	}
	if n := count(f.to(ntfyHost), unit+" still failing"); n != 1 {
		t.Errorf("ntfy took %d reminders an hour after the release, want 1", n)
	}
}

// A held sample with no invocation is never recorded as a handled run: a
// later failure systemd names no invocation for still pages (ADR 0019,
// "Alerting": a duplicate is better than a missed failure;
// alerts-and-dashboard.md, "Maintenance windows").
func TestAHeldUnnamedRunNeverSilencesALaterUnnamedFailure(t *testing.T) {
	withBaseline(t)
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	openWindow(t, dir, tuesday(16, 55), tuesday(17, 20))
	systemd.invoke("")
	systemd.fail(unit)
	steps := []struct {
		at         time.Time
		invocation string
		failed     bool
	}{
		{tuesday(17, 0), "", true},
		{tuesday(17, 25), firstRun, true},
		{tuesday(17, 30), firstRun, false},
		{tuesday(17, 35), "", true},
	}
	for _, s := range steps {
		systemd.invoke(s.invocation)
		if s.failed {
			systemd.fail(unit)
		} else {
			systemd.fail()
		}
		if _, err := unitsStateFiring(t, r, dir, systemd, s.at, unit); err != nil {
			t.Fatal(err)
		}
	}
	if n := pagesFor(r, ntfyHost, unit); n != 2 {
		t.Errorf("%s was paged %d times for two episodes, want 2", unit, n)
	}
}

// A release takes every held record of the unit, one the hook wrote after
// the firing's sample included, so a recovery never says a paged failure was
// held and recovered (alerts-and-dashboard.md, "Maintenance windows").
func TestAReleaseLeavesNoHeldLineForAPagedFailure(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	at := t0.Add(time.Hour)
	openWindow(t, dir, at, at.Add(10*time.Minute))
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), at, unit); err != nil {
		t.Fatal(err)
	}
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	failed := map[string]unitSample{unit: {failed: true, state: "failed", invocation: firstRun}}
	// Sampled a minute before the hook held the run, judged after the window.
	if _, err := unitStep(path, []string{unit}, nil, failed, at.Add(-time.Minute), systemd.journalctl(), nil, senders, setAside, at.Add(20*time.Minute), nil, false, time.Hour, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Fatalf("the failure was paged %d times, want 1", n)
	}
	var lines []string
	healthy := map[string]unitSample{unit: {state: "active"}}
	if _, err := unitStep(path, []string{unit}, nil, healthy, at.Add(25*time.Minute), systemd.journalctl(), nil, senders, setAside, at.Add(25*time.Minute), nil, false, time.Hour, nil, nil, func(l string) { lines = append(lines, l) }, nil); err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		if strings.Contains(l, "held during maintenance and recovered") {
			t.Errorf("a paged failure was said to be held and recovered: %s", l)
		}
	}
}

// sampleThenAfter is a clock that reads before until systemd has been asked
// for the units, and after from then on: the firing samples before 16:00 ET
// and reads its journal and delivers after it.
func sampleThenAfter(systemd standInSystemd, before, after time.Time) func() time.Time {
	return func() time.Time {
		if _, err := os.Stat(filepath.Join(systemd.dir, "systemctl-calls")); err == nil {
			return after
		}
		return before
	}
}

// A firing is classified once, from its unit sample: a failed engine sampled
// just before 16:00 ET is capital-safety for the whole firing, though the
// journal read and the delivery come after 16:00, so the window does not hold
// it and it pages (alerts-and-dashboard.md, "Maintenance windows").
func TestAFiringIsClassifiedAtItsUnitSample(t *testing.T) {
	withBaseline(t)
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.fail(unit)
	dir := t.TempDir()
	openWindow(t, dir, tuesday(15, 55), tuesday(16, 20))
	clock := sampleThenAfter(systemd, tuesday(15, 59).Add(59*time.Second), tuesday(16, 1))
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents",
		"-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
	if err := run(args, twoChannels(), clock, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Errorf("%s was paged %d times, want 1", unit, n)
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the firing held a failure its sample classified as capital-safety")
	}
}

// The unit route uses the firing's classification, not a later clock: a
// near-session firing that delivers after 16:00 ET still reaches Pushover,
// and its receipt is kept as capital-safety, so no quiet window cancels it
// (alerts-and-dashboard.md, "Paging invariant" and "Maintenance windows").
func TestTheUnitRouteKeepsTheFiringsClassification(t *testing.T) {
	withBaseline(t)
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	systemd.fail(unit)
	dir := t.TempDir()
	clock := sampleThenAfter(systemd, tuesday(15, 59).Add(59*time.Second), tuesday(16, 1))
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,pushover",
		"-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
	getenv := func(k string) string {
		if k == "TI_ESCALATE_AFTER" {
			return "session"
		}
		return withPushover(k)
	}
	if err := run(args, getenv, clock, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	if n := count(phoneTitles(t, r, poHost), unit+" failed"); n != 1 {
		t.Errorf("Pushover took %d pages, want 1", n)
	}
	rec := recordText(t, dir, "unit-failures.json")
	if !strings.Contains(rec, ":"+string(report.CapitalSafety)+"|"+report.UnitFailedKeyPrefix(unit)) {
		t.Errorf("no capital-safety receipt for the page:\n%s", rec)
	}
}

// A hook with no working channel still records its maintenance hold, so a
// later firing knows the run; a failure that must be delivered still fails
// the hook (ADR 0019, "Alerting": fail closed; alerts-and-dashboard.md,
// "Maintenance windows").
func TestAHookWithNoWorkingChannelStillRecordsItsHold(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	for name, c := range map[string]struct {
		at   time.Time
		held bool
	}{
		"operational, held": {tuesday(17, 5), true},
		"near, delivered":   {tuesday(12, 5), false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			systemd := newStandInSystemd(t)
			openWindow(t, dir, c.at, c.at.Add(10*time.Minute))
			getenv := func(k string) string {
				switch k {
				case "MONITOR_UNIT":
					return unit
				case "MONITOR_INVOCATION_ID":
					return firstRun
				}
				return ""
			}
			args := []string{"notify-unit-failed", "-state", filepath.Join(dir, "unit-failures.json"), "-channel", "ntfy", "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), unit}
			err := run(args, getenv, func() time.Time { return c.at }, &bytes.Buffer{}, &http.Client{Transport: &relay{sent: map[string][]string{}}})
			if c.held {
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
					t.Error("the hook recorded no hold")
				}
				return
			}
			if err == nil {
				t.Error("a failure that must be delivered, with no channel, did not fail the hook")
			}
		})
	}
}

// A firing whose sample and first reading were before 05:30 ET but whose unit
// step decides after it does not hold an engine failure: freezing the
// firing's classification only ever adds near, and the step's own clock is
// near (alerts-and-dashboard.md, "Maintenance windows": a capital-safety unit
// failure is never held).
func TestAFiringCrossingTheSessionOpenDoesNotHoldAnEngineFailure(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	sampledAt := tuesday(5, 29).Add(40 * time.Second)
	decision := tuesday(5, 30).Add(30 * time.Second)
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	window := func() time.Time { return decision.Add(20 * time.Minute) }
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
	near := sessionNear(sampledAt) || sessionNear(sampledAt.Add(10*time.Second))
	if near {
		t.Fatal("the firing's own readings are near; the test needs them before 05:30 ET")
	}
	if _, err := unitStep(path, []string{unit}, nil, samples, sampledAt, systemd.journalctl(), nil, senders, setAside, decision, nil, near, time.Hour, window, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the step held an engine failure decided after 05:30 ET")
	}
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Errorf("%s was paged %d times, want 1", unit, n)
	}
}

// A held failure systemd named no run for recovers without marking the bare
// placeholder handled: a later failure with no run named, with no hook, still
// pages, across the record's reloads (ADR 0019, "Alerting": a duplicate is
// better than a missed failure; alerts-and-dashboard.md, "Maintenance
// windows").
func TestAnUnnamedHoldThatRecoversDoesNotSilenceALaterUnnamedFailure(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	at := tuesday(20, 0)
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	open := func() time.Time { return at.Add(30 * time.Minute) }
	failed := map[string]unitSample{unit: {failed: true}}
	healthy := map[string]unitSample{unit: {state: "active"}}
	step := func(samples map[string]unitSample, when time.Time, window func() time.Time) {
		t.Helper()
		if _, err := unitStep(path, []string{unit}, nil, samples, when, systemd.journalctl(), nil, senders, setAside, when, nil, sessionNear(when), time.Hour, window, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	step(failed, at, open)
	if !strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Fatal("the unnamed failure was not held inside the window")
	}
	step(healthy, at.Add(5*time.Minute), open)
	step(failed, at.Add(40*time.Minute), nil)
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Errorf("%s was paged %d times for an unnamed failure after an unnamed hold recovered, want 1", unit, n)
	}
}

// A hook that pages a failure drops the unit's held records under the lock:
// episode A was open and held, a firing sampled the unit healthy, and the
// near-session hook for the later run B paged with the incidents channel
// down before that firing's step ran. The stale step does not mark B
// handled, and the next firing retries B's missing delivery (ADR 0019,
// "Alerting": a fault that persists is not left silent;
// alerts-and-dashboard.md, "Maintenance windows").
func TestAHookThatPagesDropsTheUnitsHolds(t *testing.T) {
	withBaseline(t)
	const unit = "ti-engine@boost.service"
	f := &refusingHost{relay: &relay{sent: map[string][]string{}}, host: pdHost, down: true}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: f}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	open := func() time.Time { return tuesday(5, 50) }
	step := func(samples map[string]unitSample, sampledAt, at time.Time) {
		t.Helper()
		near := sessionNear(sampledAt)
		_, _ = unitStep(path, []string{unit}, nil, samples, sampledAt, systemd.journalctl(), nil, senders, setAside, at, nil, near, time.Hour, open, nil, nil, nil)
	}
	_ = notifyAt(t, f, dir, systemd, monitored(unit, firstRun), tuesday(4, 0), unit)
	step(map[string]unitSample{unit: {failed: true, invocation: firstRun}}, tuesday(4, 10), tuesday(4, 10))
	if !strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Fatal("the window held nothing")
	}
	_ = notifyAt(t, f, dir, systemd, monitored(unit, secondRun), tuesday(5, 31), unit)
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the hook that paged left the unit's holds in place")
	}
	// The stale firing: sampled healthy before the hook, stepped after it.
	step(map[string]unitSample{unit: {state: "active"}}, tuesday(5, 25), tuesday(5, 32))
	f.down = false
	step(map[string]unitSample{unit: {failed: true, invocation: secondRun}}, tuesday(5, 40), tuesday(5, 40))
	if n := pagesFor(f.relay, pdHost, unit); n != 1 {
		t.Errorf("the incidents channel took %d pages of the episode after the stale firing, want 1", n)
	}
}

// A hook that releases a held failure for delivery still pages when the
// record cannot be saved: the page says so, and the hook then fails with the
// save's error (ADR 0019, "Alerting": a page is never withheld because a save
// failed; alerts-and-dashboard.md, "Maintenance windows").
func TestAHookWhoseHoldDropCannotBeSavedStillPages(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	openWindow(t, dir, tuesday(5, 25), tuesday(5, 50))
	if err := notifyAt(t, r, dir, systemd, monitored(unit, firstRun), tuesday(5, 25), unit); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Fatal("the window held nothing")
	}
	saved := syncFile
	syncFile = func(*os.File) error { return errors.New("disk full") }
	defer func() { syncFile = saved }()
	err := notifyAt(t, r, dir, systemd, monitored(unit, secondRun), tuesday(5, 31), unit)
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("err = %v, want the failed save", err)
	}
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Fatalf("ntfy took %d pages, want 1", n)
	}
	if body := strings.Join(r.to(ntfyHost), "\n"); !strings.Contains(body, "could not be saved") {
		t.Errorf("the page does not say the record could not be saved:\n%s", body)
	}
}

// A hook with no working channel and a failure that must be delivered keeps
// the unit's held records, so a later firing still knows the held run (ADR
// 0019, "Alerting": fail closed; alerts-and-dashboard.md, "Maintenance
// windows").
func TestAHookWithNoWorkingChannelKeepsTheUnitsHolds(t *testing.T) {
	const unit = "ti-engine@boost.service"
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	openWindow(t, dir, tuesday(5, 25), tuesday(5, 50))
	hook := func(invocation string, at time.Time) error {
		t.Helper()
		getenv := func(k string) string {
			switch k {
			case "MONITOR_UNIT":
				return unit
			case "MONITOR_INVOCATION_ID":
				return invocation
			}
			return ""
		}
		args := []string{"notify-unit-failed", "-state", filepath.Join(dir, "unit-failures.json"), "-channel", "ntfy", "-journalctl", systemd.journalctl(), "-systemctl", systemd.systemctl(), unit}
		return run(args, getenv, func() time.Time { return at }, &bytes.Buffer{}, &http.Client{Transport: &relay{sent: map[string][]string{}}})
	}
	if err := hook(firstRun, tuesday(5, 25)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Fatal("the window held nothing")
	}
	if err := hook(secondRun, tuesday(5, 31)); err == nil {
		t.Error("a failure that must be delivered, with no channel, did not fail the hook")
	}
	if !strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the hook with no channel dropped the unit's holds")
	}
}

// A unit step whose own start was before 05:30 ET but whose decision, read
// from the clock under the lock, is after it does not hold an engine failure:
// a lock wait or earlier units' deliveries cannot carry the step's start past
// the session's opening (alerts-and-dashboard.md, "Maintenance windows": a
// capital-safety unit failure is never held).
func TestAUnitStepDecidesOnTheClockAtTheDecision(t *testing.T) {
	const unit = "ti-engine@boost.service"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	start := tuesday(5, 29).Add(40 * time.Second)
	decision := tuesday(5, 30).Add(30 * time.Second)
	senders, setAside, err := buildSenders("ntfy,incidents", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	window := func() time.Time { return decision.Add(20 * time.Minute) }
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
	if sessionNear(start) {
		t.Fatal("the step's start is near; the test needs it before 05:30 ET")
	}
	if _, err := unitStep(path, []string{unit}, nil, samples, start, systemd.journalctl(), nil, senders, setAside, start, func() time.Time { return decision }, false, time.Hour, window, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(recordText(t, dir, "unit-failures.json"), "\"held:") {
		t.Error("the step held an engine failure decided after 05:30 ET")
	}
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Errorf("%s was paged %d times, want 1", unit, n)
	}
}

// A step that starts before 05:30 ET and decides an engine failure after it
// routes the page by the decision too: under session escalation Pushover
// takes it in that firing, never only a later one (alerts-and-dashboard.md,
// "Maintenance windows": a failure the firing classified capital-safety
// still reaches Pushover).
func TestAUnitStepRoutesByTheClockAtTheDecision(t *testing.T) {
	const unit = "ti-engine@boost.service"
	const phoneHost = "api.pushover.net"
	r := &relay{sent: map[string][]string{}}
	systemd := newStandInSystemd(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "unit-failures.json")
	start := tuesday(5, 29).Add(50 * time.Second)
	decision := tuesday(5, 30).Add(20 * time.Second)
	senders, setAside, err := buildSenders("ntfy", twoChannels(), &http.Client{Transport: r}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	senders = append(senders, &pushoverSender{url: "https://" + phoneHost + "/1/messages.json", client: &http.Client{Transport: r}})
	window := func() time.Time { return decision.Add(20 * time.Minute) }
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
	if sessionNear(start) {
		t.Fatal("the step's start is near; the test needs it before 05:30 ET")
	}
	if _, err := unitStep(path, []string{unit}, nil, samples, start, systemd.journalctl(), nil, senders, setAside, start, func() time.Time { return decision }, false, time.Hour, window, nil, nil, &pagingPolicy{session: true}); err != nil {
		t.Fatal(err)
	}
	if n := pagesFor(r, ntfyHost, unit); n != 1 {
		t.Errorf("%s was paged on ntfy %d times, want 1", unit, n)
	}
	if n := len(r.to(phoneHost)); n != 1 {
		t.Errorf("Pushover took %d pages, want 1: the decision after 05:30 ET is capital-safety", n)
	}
}

// A firing whose sample and first readings were before 05:30 ET, and whose
// unit step pages an engine failure after it, withholds the outside
// heartbeat: the ping is judged with the clock at the ping too, so the
// failure the step paged as capital-safety is not counted as held there
// (alerts-and-dashboard.md, "Maintenance windows"; ADR 0019, "Alerting": the
// outside heartbeat).
func TestAFiringCrossingTheSessionOpenWithholdsTheHeartbeatForAPagedEngineFailure(t *testing.T) {
	const unit = "ti-engine@boost.service"
	for name, c := range map[string]struct {
		after     time.Time
		wantPings int
		wantPages int
	}{
		"still before 05:30, held": {tuesday(5, 29), 1, 0},
		"crosses 05:30, paged":     {tuesday(5, 31), 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			systemd := newStandInSystemd(t)
			systemd.fail(unit)
			dir := t.TempDir()
			openWindow(t, dir, tuesday(5, 25), tuesday(5, 50))
			// Every reading before the unit step holds the record's lock (the
			// sample, the firing's own time and the step's start) is 05:29;
			// the decision under the lock and the ping read c.after.
			lock := filepath.Join(dir, "unit-failures.json.lock")
			clock := func() time.Time {
				if _, err := os.Stat(lock); err != nil {
					return tuesday(5, 29)
				}
				return c.after
			}
			environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": "https://" + ntfyHost, "TI_HEARTBEAT_URL": "https://hc.test/ping/x"}
			args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
			args = withPassingClock(t, args)
			if err := run(args, env(environment), clock, &bytes.Buffer{}, &http.Client{Transport: r}); err != nil {
				t.Fatal(err)
			}
			if n := pagesFor(r, ntfyHost, unit); n != c.wantPages {
				t.Errorf("%s was paged %d times, want %d", unit, n, c.wantPages)
			}
			// The step's start, read after the firing's sample and own time,
			// is the observation it records: before 05:30 ET, so the firing's
			// own classification was not near and the page and the withheld
			// ping came from the readings after it.
			if c.wantPages > 0 {
				before := `"observed|unit-failed:` + unit + `/` + firstRun + `":"` + tuesday(5, 29).Format(time.RFC3339) + `"`
				if !strings.Contains(recordText(t, dir, "unit-failures.json"), before) {
					t.Errorf("the firing's own readings were not all before 05:30 ET: %s", recordText(t, dir, "unit-failures.json"))
				}
			}
			if n := len(r.to("hc.test")); n != c.wantPings {
				t.Errorf("pings = %d, want %d", n, c.wantPings)
			}
		})
	}
}

// A failed unit's hold made under one window does not stand at the ping under
// a window with another end, whether a replacement (`--replace`), a second
// window opened after the first ended (back-to-back installs), or a held end
// that does not parse; a window with the same end is not told apart and still
// pings (alerts-and-dashboard.md, "Maintenance windows").
func TestHoldMadeUnderAnEarlierWindowDoesNotPing(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	const line = "reporter: heartbeat withheld: a failed trading unit's maintenance hold did not stand at the ping (the next firing tries again)\n"
	for name, c := range map[string]struct {
		between func(t *testing.T, dir string, at time.Time)
		pings   int
	}{
		"later-end":   {func(t *testing.T, dir string, at time.Time) { openWindow(t, dir, at, at.Add(20*time.Minute)) }, 0},
		"earlier-end": {func(t *testing.T, dir string, at time.Time) { openWindow(t, dir, at, at.Add(7*time.Minute)) }, 0},
		"back-to-back-windows": {func(t *testing.T, dir string, at time.Time) {
			_ = os.Remove(filepath.Join(dir, markerName))
			openWindow(t, dir, at.Add(time.Minute), at.Add(25*time.Minute))
		}, 0},
		"unparsable-held-end": {func(t *testing.T, dir string, at time.Time) {
			p := filepath.Join(dir, "unit-failures.json")
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			end := "held:" + at.Add(5*time.Minute).UTC().Format(time.RFC3339)
			if !bytes.Contains(raw, []byte(end)) {
				t.Fatalf("no held record %q in %s", end, raw)
			}
			if err := os.WriteFile(p, bytes.ReplaceAll(raw, []byte(end), []byte("held:not-a-time")), 0o600); err != nil {
				t.Fatal(err)
			}
		}, 0},
		"same-end-new-id": {func(t *testing.T, dir string, at time.Time) {
			p := filepath.Join(dir, markerName)
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, bytes.Replace(raw, []byte("0123456789abcdef"), []byte("fedcba9876543210"), 1), 0o644); err != nil {
				t.Fatal(err)
			}
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e, server := newStandInEndpoint(t)
			systemd := newStandInSystemd(t)
			systemd.fail(unit)
			dir := t.TempDir()
			at := t0.Add(time.Hour)
			fire := func() string {
				t.Helper()
				environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath}
				args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
				args = withPassingClock(t, args)
				var out bytes.Buffer
				if err := run(args, env(environment), func() time.Time { return at }, &out, server.Client()); err != nil {
					t.Fatal(err)
				}
				return out.String()
			}
			openWindow(t, dir, at, at.Add(10*time.Minute))
			fire()
			if e.count("ping") != 1 {
				t.Fatalf("pings = %d under the first window, want 1 (events %v)", e.count("ping"), e.events)
			}
			at = at.Add(5 * time.Minute)
			c.between(t, dir, at)
			out := fire()
			if e.count("ping") != 1+c.pings {
				t.Errorf("pings = %d, want %d (events %v)", e.count("ping"), 1+c.pings, e.events)
			}
			if c.pings == 0 && !strings.Contains(out, line) {
				t.Errorf("output %q lacks the line %q", out, line)
			}
		})
	}
}

// A window replaced after the firing's start holds nothing at the ping,
// whatever the new marker says (alerts-and-dashboard.md, "Maintenance
// windows").
func TestReplacedWindowDoesNotHoldTheFailureAtThePing(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	const line = "reporter: heartbeat withheld: a failed trading unit's maintenance hold did not stand at the ping (the next firing tries again)\n"
	for _, name := range []string{"new-id-later-end", "new-id-same-end", "same-id-later-end"} {
		t.Run(name, func(t *testing.T) {
			e, server := newStandInEndpoint(t)
			systemd := newStandInSystemd(t)
			systemd.fail(unit)
			dir := t.TempDir()
			at := t0.Add(time.Hour)
			openWindow(t, dir, at, at.Add(10*time.Minute))
			marker := filepath.Join(dir, markerName)
			raw, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			w2 := raw
			later := at.Add(20 * time.Minute).UTC()
			end := at.Add(10 * time.Minute).UTC()
			switch name {
			case "new-id-later-end", "same-id-later-end":
				w2 = bytes.ReplaceAll(w2, []byte(end.Format("2006-01-02T15:04:05Z")), []byte(later.Format("2006-01-02T15:04:05Z")))
				w2 = bytes.ReplaceAll(w2, []byte(strconv.FormatInt(end.Unix(), 10)), []byte(strconv.FormatInt(later.Unix(), 10)))
			}
			if name != "same-id-later-end" {
				w2 = bytes.Replace(w2, []byte("0123456789abcdef"), []byte("fedcba9876543210"), 1)
			}
			beforePing(t, func() { _ = os.WriteFile(marker, w2, 0o644) })
			environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath}
			args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
			args = withPassingClock(t, args)
			var out bytes.Buffer
			if err := run(args, env(environment), func() time.Time { return at }, &out, server.Client()); err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(w2, raw) {
				t.Fatal("the marker was not changed")
			}
			if e.count("ping") != 0 {
				t.Errorf("pings = %d under a replaced window, want 0 (events %v)", e.count("ping"), e.events)
			}
			if !strings.Contains(out.String(), line) {
				t.Errorf("output %q lacks the line %q", out.String(), line)
			}
		})
	}
}

// The hold of a failed unit is judged again after the record's tries: a
// window that ends, or a session that comes near, during the pauses holds
// nothing at the ping; a backward clock step during them revives nothing
// (alerts-and-dashboard.md, "Maintenance windows").
func TestHoldRejudgedAfterTheRetry(t *testing.T) {
	const unit = "ti-adapter-boost.service"
	const line = "reporter: heartbeat withheld: a failed trading unit's maintenance hold did not stand at the ping (the next firing tries again)\n"
	// 2024-01-03 is a trading Wednesday; 10:20Z is 05:20 in New York.
	early := time.Date(2024, time.January, 3, 10, 20, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		start, until, moved time.Time
		pings               int
	}{
		"window-end":    {t0.Add(time.Hour), t0.Add(time.Hour + 10*time.Minute), t0.Add(time.Hour + 11*time.Minute), 0},
		"session-near":  {early, early.Add(15 * time.Minute), early.Add(11 * time.Minute), 0},
		"backward-step": {t0.Add(time.Hour), t0.Add(time.Hour + 10*time.Minute), t0.Add(time.Hour - 30*time.Second), 1},
	} {
		t.Run(name, func(t *testing.T) {
			e, server := newStandInEndpoint(t)
			systemd := newStandInSystemd(t)
			systemd.fail(unit)
			dir := t.TempDir()
			at := c.start
			openWindow(t, dir, at, c.until)
			release := func() {}
			recordPingRetry(t, func(i int) {
				if i == 1 {
					release = holdUnitLock(t, filepath.Join(dir, "unit-failures.json"))
				}
			}, func(n int) {
				if n == 1 {
					release()
					at = c.moved
				}
			})
			environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath}
			args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
			args = withPassingClock(t, args)
			var out bytes.Buffer
			if err := run(args, env(environment), func() time.Time { return at }, &out, server.Client()); err != nil {
				t.Fatal(err)
			}
			if at != c.moved {
				t.Fatal("the retry never paused")
			}
			if e.count("ping") != c.pings {
				t.Errorf("pings = %d, want %d (events %v, output %q)", e.count("ping"), c.pings, e.events, out.String())
			}
			if c.pings == 0 && !strings.Contains(out.String(), line) {
				t.Errorf("output %q lacks the line %q", out.String(), line)
			}
		})
	}
}

// A sibling resolved the sampled run before this firing got the lock.
// The hook then held a different failure that recovers before the next
// check (alerts-and-dashboard.md, "Maintenance windows").
func TestAStaleSampleOfAHandledRunStillPagesANewerHeldRun(t *testing.T) {
	const unit = "ti-gateway.service"
	dir := t.TempDir()
	systemd := newStandInSystemd(t)
	r := &relay{sent: map[string][]string{}}
	step := func(at time.Time) {
		t.Helper()
		if err := firing(t, r, dir, systemd, at, unit); err != nil {
			t.Fatal(err)
		}
	}
	systemd.fail(unit)
	step(tuesday(17, 0))
	systemd.fail()
	step(tuesday(17, 5))
	if count(r.to(pdHost), `"event_action":"resolve"`) != 1 {
		t.Fatal("the sibling did not resolve the first run")
	}

	start, release := tuesday(17, 10), tuesday(17, 25)
	openWindow(t, dir, start, release)
	systemd.invoke(secondRun)
	systemd.say("second invocation failed")
	systemd.fail(unit)
	if err := notifyAt(t, r, dir, systemd, monitored(unit, secondRun), start, unit); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "unit-failures.json")
	key := report.UnitFailedKey(unit, secondRun)
	_, sent, _, _, err := loadUnitRecord(path)
	if err != nil || sent[handledKey(unit, firstRun)].IsZero() || sent[heldKey(release, key)].IsZero() {
		t.Fatalf("want first run handled and second held: %v, %v", sent, err)
	}

	systemd.invoke(firstRun) // replay the stale sample
	step(release)
	for _, host := range []string{ntfyHost, pdHost} {
		if n := pagesFor(r, host, unit); n != 2 || count(r.to(host), "second invocation failed") != 1 {
			t.Errorf("%s got %d pages, want one for each run including the held failure", host, n)
		}
	}
	_, sent, _, _, err = loadUnitRecord(path)
	if err != nil || !sent[channelKey("observed", key)].Equal(release) || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 {
		t.Errorf("want the observation at release in place of the hold: %v, %v", sent, err)
	}
	systemd.fail()
	step(release.Add(5 * time.Minute))
	if n := count(r.to(pdHost), `"event_action":"resolve"`); n != 2 {
		t.Errorf("got %d all-clears, want one for each run", n)
	}
}

// staleUnitRecord starts with a resolved first run and one hold at the
// end of a window. Each check reloads the shared record from disk
// (alerts-and-dashboard.md, "Maintenance windows").
func staleUnitRecord(t *testing.T, unit, run string, heldAt time.Time, setup func(*unitState)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "unit-failures.json")
	err := withUnitState(path, heldAt, func(u *unitState) error {
		markHandled(u, unit, heldAt.Add(-time.Minute), firstRun)
		holdAlert(u.sent, heldAt.Add(time.Minute), heldAt, report.UnitFailedKey(unit, run))
		if setup != nil {
			setup(u)
		}
		return u.record()
	})
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func staleGatewayStep(path, journalctl string, at time.Time, senders ...sender) (soft, hard error) {
	const unit = "ti-gateway.service"
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
	return unitStep(path, []string{unit}, nil, samples, at.Add(-time.Minute), journalctl, nil, senders, nil,
		at, nil, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
}

// A lock or read failure still pages the sampled unit on every channel,
// even off session, without consuming the newer hold (alerts-and-dashboard.md,
// "Maintenance windows").
func TestAStaleHandledSampleWithoutTheLockPagesTheUnitUnrecorded(t *testing.T) {
	const unit = "ti-gateway.service"
	shortUnitLockWait(t)
	for _, tc := range []struct{ name, note string }{
		{"locked", unrecordedNote},
		{"unreadable", unreadableNote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := staleUnitRecord(t, unit, secondRun, lockSaturday.Add(-5*time.Minute), nil)
			before := readRecord(t, path)
			if tc.name == "locked" {
				holdUnitLock(t, path)
			} else {
				before = append(before, '!')
				if err := os.WriteFile(path, before, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
			soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), lockSaturday, ntfy, phone)
			if soft != nil || !errors.As(hard, new(lockError)) {
				t.Errorf("want a hard lock or read error, got soft %v, hard %v", soft, hard)
			}
			for _, s := range []*policyRecorder{ntfy, phone} {
				if len(s.alerts) != 1 || s.alerts[0].Key != report.UnitFailedKey(unit, firstRun) || !strings.HasSuffix(s.alerts[0].Body, tc.note) {
					t.Errorf("%s: want one unrecorded page for the sampled run, got %v", s.name(), s.alerts)
				}
			}
			if !bytes.Equal(readRecord(t, path), before) {
				t.Error("lock or read failure changed the record")
			}
		})
	}
}

// The step can start waiting before the hook writes the hold. The
// observation must survive a restart even when no channel took the page
// (alerts-and-dashboard.md, "Maintenance windows"; ADR 0019, "Alerting").
func TestARepeatedStaleHandledSampleRetriesTheOpenEpisode(t *testing.T) {
	const unit = "ti-gateway.service"
	key := report.UnitFailedKey(unit, secondRun)
	for _, tc := range []struct {
		name     string
		missBoth bool
	}{
		{name: "every channel missed", missBoth: true},
		{name: "one channel missed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := tuesday(17, 15)
			heldAt := at.Add(2 * time.Second)
			path := staleUnitRecord(t, unit, secondRun, heldAt, nil)
			journalctl := newStandInSystemd(t).journalctl()
			fault := errors.New("channel down")
			a := &refusingSender{policyRecorder: policyRecorder{channel: "ntfy"}, err: fault}
			b := &refusingSender{policyRecorder: policyRecorder{channel: "incidents"}}
			if tc.missBoth {
				b.err = fault
			}
			soft, hard := staleGatewayStep(path, journalctl, at, a, b)
			if soft != nil || !errors.Is(hard, fault) {
				t.Errorf("want a hard delivery failure, got soft %v, hard %v", soft, hard)
			}
			for _, s := range []*refusingSender{a, b} {
				if len(s.alerts) != 1 || s.alerts[0].Key != key {
					t.Errorf("%s: want one attempt for the held run, got %v", s.name(), s.alerts)
				}
			}
			_, sent, repeats, _, err := loadUnitRecord(path)
			if err != nil || !sent[channelKey("observed", key)].Equal(heldAt) || repeats[recoveredKey(key)] != 0 || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 {
				t.Fatalf("want an open observation dated at the later hold, got %v, %v, %v", sent, repeats, err)
			}
			a.err, b.err = nil, nil
			a.alerts, b.alerts = nil, nil
			if soft, hard := staleGatewayStep(path, journalctl, at.Add(5*time.Minute), a, b); soft != nil || hard != nil {
				t.Fatal(errors.Join(soft, hard))
			}
			if len(a.alerts) != 1 || a.alerts[0].Key != key {
				t.Errorf("missing retry of the held run: %v", a.alerts)
			}
			if tc.missBoth {
				if len(b.alerts) != 1 || b.alerts[0].Key != key {
					t.Errorf("missing retry on the other channel: %v", b.alerts)
				}
			} else if len(b.alerts) != 0 {
				t.Errorf("channel that took the page got a duplicate: %v", b.alerts)
			}
		})
	}
}

// A delivered episode has only its usual reminder at the deadline.
// The stale sample never joins it as a second failure (server.md,
// "A failed unit"; alerts-and-dashboard.md, "Paging invariant").
func TestARepeatedStaleHandledSampleRemindsOnlyWhenDue(t *testing.T) {
	const unit = "ti-gateway.service"
	at := tuesday(17, 15)
	path := staleUnitRecord(t, unit, secondRun, at.Add(-5*time.Minute), nil)
	journalctl := newStandInSystemd(t).journalctl()
	s := &policyRecorder{channel: "ntfy"}
	for _, after := range []time.Duration{0, unitReminderInterval - time.Second, unitReminderInterval} {
		if soft, hard := staleGatewayStep(path, journalctl, at.Add(after), s); soft != nil || hard != nil {
			t.Fatal(errors.Join(soft, hard))
		}
		pages, reminders, wantReminders := 0, 0, 0
		for _, a := range s.alerts {
			if a.Key != report.UnitFailedKey(unit, secondRun) || strings.Contains(a.Body, "2 failed runs") {
				t.Errorf("stale run entered the episode: %v", a)
			}
			switch {
			case strings.HasSuffix(a.Title, unit+" failed"):
				pages++
			case strings.HasSuffix(a.Title, unit+" still failing"):
				reminders++
			default:
				t.Errorf("unexpected page %q", a.Title)
			}
		}
		if after == unitReminderInterval {
			wantReminders = 1
		}
		if pages != 1 || reminders != wantReminders {
			t.Errorf("after %s got %d first pages and %d reminders, want 1 and %d", after, pages, reminders, wantReminders)
		}
	}
}

// A stale sample cannot safely release any of these holds. Each firing
// pages the sampled unit unrecorded, including on Pushover off session,
// and leaves the record untouched (alerts-and-dashboard.md, "Maintenance
// windows").
func TestAStaleHandledSampleRefusesAnAmbiguousRelease(t *testing.T) {
	const unit = "ti-gateway.service"
	const other = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	at := lockSaturday
	heldAt := at.Add(-5 * time.Minute)
	key := report.UnitFailedKey(unit, secondRun)
	evict := func(u *unitState) {
		markHandled(u, unit, heldAt, secondRun)
		for i := 1; i < maxHandledRuns; i++ {
			markHandled(u, unit, heldAt.Add(time.Duration(i)*time.Second), fmt.Sprintf("%032x", i))
		}
		markHandled(u, unit, at, firstRun)
		if handledRun(u, unit, secondRun) || !handledRun(u, unit, firstRun) {
			t.Fatal("want the held ID evicted and sampled ID handled")
		}
	}
	for _, tc := range []struct {
		name, run string
		setup     func(*unitState)
	}{
		{"multiple runs", secondRun, func(u *unitState) {
			holdAlert(u.sent, heldAt.Add(time.Minute), heldAt, report.UnitFailedKey(unit, other))
		}},
		{"same run in two windows", secondRun, func(u *unitState) {
			holdAlert(u.sent, heldAt.Add(-time.Minute), heldAt.Add(-2*time.Minute), key)
		}},
		{"bare unnamed", unnamedRun, nil},
		{"invalid invocation", "garbage", nil},
		{"invalid synthetic date", "unnamed-20260231T123456.000000000Z", nil},
		{"wrong synthetic precision", "unnamed-20261031T155500Z", nil},
		{"zero hold time", secondRun, func(u *unitState) {
			u.sent[heldKey(heldAt.Add(time.Minute), key)] = time.Time{}
		}},
		{"invalid window end", secondRun, func(u *unitState) {
			delete(u.sent, heldKey(heldAt.Add(time.Minute), key))
			u.sent[channelKey("held:not-a-time", key)] = heldAt
		}},
		{"invalid window offset", secondRun, func(u *unitState) {
			delete(u.sent, heldKey(heldAt.Add(time.Minute), key))
			u.sent[channelKey("held:2026-10-31T15:56:00-24:00", key)] = heldAt
		}},
		{"hold after window", secondRun, func(u *unitState) {
			u.sent[heldKey(heldAt.Add(time.Minute), key)] = at
		}},
		{"held again at recovery", secondRun, func(u *unitState) {
			markHandled(u, unit, heldAt, secondRun)
		}},
		{"held again after recovery", secondRun, func(u *unitState) {
			markHandled(u, unit, heldAt.Add(-time.Minute), secondRun)
		}},
		{"handled with pending recovery", secondRun, func(u *unitState) {
			markHandled(u, unit, at, secondRun)
			u.repeats[recoveredKey(key)] = 1
		}},
		{"open episode", secondRun, func(u *unitState) {
			u.sent[channelKey("observed", report.UnitFailedKey(unit, other))] = heldAt
		}},
		{"orphan later run", secondRun, func(u *unitState) {
			u.sent[failedRunKey("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", key)] = heldAt
		}},
		{"timestamped run", heldAt.UTC().Format(unnamedRunLayout), nil},
		{"recovery pending", secondRun, func(u *unitState) {
			old := report.UnitFailedKey(unit, firstRun)
			u.sent[channelKey("observed", old)] = heldAt.Add(-time.Hour)
			u.repeats[recoveredKey(old)] = 1
		}},
		{"recovery marker alone", secondRun, func(u *unitState) {
			u.repeats[recoveredKey(key)] = 1
		}},
		{"handled ID evicted", secondRun, evict},
		{"evicted with recovery pending", secondRun, func(u *unitState) {
			evict(u)
			u.sent[channelKey("observed", key)] = heldAt
			u.repeats[recoveredKey(key)] = 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := staleUnitRecord(t, unit, tc.run, heldAt, tc.setup)
			before := readRecord(t, path)
			journalctl := newStandInSystemd(t).journalctl()
			for _, when := range []time.Time{at, at.Add(5 * time.Minute)} {
				ntfy, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
				soft, hard := staleGatewayStep(path, journalctl, when, ntfy, phone)
				if soft != nil || hard == nil || !strings.Contains(hard.Error(), unit) {
					t.Errorf("want a hard refusal naming the unit, got soft %v, hard %v", soft, hard)
				}
				for _, s := range []*policyRecorder{ntfy, phone} {
					if len(s.alerts) != 1 || !strings.HasPrefix(s.alerts[0].Key, report.UnitFailedKeyPrefix(unit)+"unrecorded-") {
						t.Errorf("%s: want one page of the sampled unit, got %v", s.name(), s.alerts)
						continue
					}
					a := s.alerts[0]
					for _, body := range []string{a.Body, a.PublicBody} {
						if !strings.Contains(body, "could not be recorded") || !strings.Contains(body, "held") || strings.Contains(body, "lock could not") {
							t.Errorf("missing reason for the unrecorded page: %s", body)
						}
					}
					if !strings.Contains(pushoverUnrecorded(a), "acknowledge it by hand") {
						t.Error("missing Pushover warning")
					}
				}
				if !bytes.Equal(readRecord(t, path), before) {
					t.Fatal("refusal changed the record")
				}
			}
		})
	}
}

// With every delivery channel set aside, even a single named hold
// must wait (alerts-and-dashboard.md, "Maintenance windows").
func TestAStaleHandledSampleWithNoDeliveringChannelKeepsTheHolds(t *testing.T) {
	for _, echo := range []bool{false, true} {
		t.Run(fmt.Sprintf("stdout=%t", echo), func(t *testing.T) {
			var out bytes.Buffer
			var senders []sender
			if echo {
				senders = append(senders, stdoutSender{out: &out})
			}
			path := staleUnitRecord(t, "ti-gateway.service", secondRun, lockSaturday.Add(-5*time.Minute), nil)
			before := readRecord(t, path)
			soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), lockSaturday, senders...)
			if soft != nil || hard != nil || out.Len() != 0 {
				t.Errorf("unexpected work without a sender: %v %v %q", soft, hard, out.String())
			}
			if !bytes.Equal(readRecord(t, path), before) {
				t.Error("consumed the hold with no delivery channel")
			}
		})
	}
}

// A refusal needs its own delivery even when the sampled run's issue
// remains open or was closed by hand (alerts-and-dashboard.md, "Maintenance windows").
func TestStaleRefusalReachesGitHubDespiteEarlierIssue(t *testing.T) {
	const unit = "ti-gateway.service"
	key := report.UnitFailedKey(unit, firstRun)
	for _, open := range []bool{true, false} {
		t.Run(fmt.Sprintf("open=%t", open), func(t *testing.T) {
			at := lockSaturday
			path := staleUnitRecord(t, unit, secondRun, at.Add(-5*time.Minute), func(u *unitState) {
				u.repeats[recoveredKey(key)] = 1
				u.seen[channelKey(issuesChannel, key)] = true
			})
			tr := &fakeTracker{}
			if err := newIssues(tr).send(report.UnitFailedAlert(hostName(), unit, firstRun, "", at), 0); err != nil {
				t.Fatal(err)
			}
			tr.issues[0].open = open
			systemd := newStandInSystemd(t)
			systemd.say("sampled invocation failed")
			for i := 1; i <= 2; i++ {
				local := &policyRecorder{channel: "ntfy"}
				soft, hard := staleGatewayStep(path, systemd.journalctl(), at, newIssues(tr), local)
				if soft != nil || hard == nil {
					t.Fatalf("want hard refusal, got %v %v", soft, hard)
				}
				if len(local.alerts) != 1 || !strings.Contains(local.alerts[0].Body, "sampled invocation failed") {
					t.Fatalf("missing sampled journal line: %v", local.alerts)
				}
				if len(tr.issues) != i+1 || !strings.Contains(tr.issues[i].body, heldReleaseNote) || strings.Contains(tr.issues[i].body, issueMarker(key)) {
					t.Fatalf("refusal %d: want a fresh issue, got %d total", i, len(tr.issues))
				}
			}
		})
	}
}

// Later failures join an episode without replacing its first page
// (alerts-and-dashboard.md, "Maintenance windows", ADR 0019, "Alerting").
func TestStaleSampleRetriesJoinedEpisode(t *testing.T) {
	const unit = "ti-gateway.service"
	const later = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	at := lockSaturday
	path := staleUnitRecord(t, unit, secondRun, at.Add(-5*time.Minute), nil)
	journalctl := newStandInSystemd(t).journalctl()
	fault := errors.New("offline")
	s := &refusingSender{policyRecorder: policyRecorder{channel: "ntfy"}, err: fault}
	if soft, hard := staleGatewayStep(path, journalctl, at, s); soft != nil || !errors.Is(hard, fault) {
		t.Fatalf("release: %v %v", soft, hard)
	}
	joined := at.Add(time.Minute)
	samples := map[string]unitSample{unit: {failed: true, invocation: later}}
	if soft, hard := unitStep(path, []string{unit}, nil, samples, joined, journalctl, nil, []sender{s}, nil, joined, nil, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true}); soft != nil || !errors.Is(hard, fault) {
		t.Fatalf("join: %v %v", soft, hard)
	}
	s.alerts, s.err = nil, nil
	if soft, hard := staleGatewayStep(path, journalctl, at.Add(5*time.Minute), s); soft != nil || hard != nil {
		t.Fatal(errors.Join(soft, hard))
	}
	key := report.UnitFailedKey(unit, secondRun)
	if len(s.alerts) != 1 || s.alerts[0].Key != key {
		t.Errorf("missing retry of the opener: %v", s.alerts)
	}
	_, sent, repeats, _, err := loadUnitRecord(path)
	if err != nil || !sent[failedRunKey(later, key)].Equal(joined) || repeats[runsKey(key)] != 1 {
		t.Errorf("later failure changed: %v %v %v", sent, repeats, err)
	}
}

func TestStaleSampleRefusesUnsafeOpenEpisodes(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	key := report.UnitFailedKey(unit, secondRun)
	for _, tc := range []struct {
		name  string
		setup func(*unitState)
	}{
		{"multiple open", func(u *unitState) {
			u.sent[channelKey("observed", report.UnitFailedKey(unit, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))] = at
		}},
		{"missing observation", func(u *unitState) {
			delete(u.sent, channelKey("observed", key))
			u.seen[channelKey("ntfy", key)] = true
		}},
		{"handled opener", func(u *unitState) { markHandled(u, unit, at, secondRun) }},
		{"timestamped opener", func(u *unitState) {
			delete(u.sent, channelKey("observed", key))
			u.sent[channelKey("observed", report.UnitFailedKey(unit, at.UTC().Format(unnamedRunLayout)))] = at
		}},
		{"invalid opener", func(u *unitState) {
			delete(u.sent, channelKey("observed", key))
			u.sent[channelKey("observed", report.UnitFailedKey(unit, "garbage"))] = at
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := staleUnitRecord(t, unit, secondRun, at, func(u *unitState) {
				takeHeld(u.sent, report.UnitFailedKeyPrefix(unit), time.Time{})
				u.sent[channelKey("observed", key)] = at
				tc.setup(u)
			})
			before := readRecord(t, path)
			phone := &policyRecorder{channel: "pushover"}
			soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, phone)
			if soft != nil || hard == nil || len(phone.alerts) != 1 || pushoverUnrecorded(phone.alerts[0]) == "" || !bytes.Equal(before, readRecord(t, path)) {
				t.Fatalf("want refusal with unchanged record: %v %v %v", soft, hard, phone.alerts)
			}
		})
	}
}

// A later hold belongs to the window, even when the last receipt of
// the same invocation expires (alerts-and-dashboard.md, "Maintenance windows").
func TestStaleSampleKeepsReheldRunAcrossReceiptExpiry(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	heldAt := at.Add(-5 * time.Minute)
	key := report.UnitFailedKey(unit, firstRun)
	for _, extra := range []bool{false, true} {
		t.Run(fmt.Sprintf("another=%t", extra), func(t *testing.T) {
			receipt := receiptKey("prior", at.Add(-pushoverExpire-receiptMargin-time.Minute), key)
			path := staleUnitRecord(t, unit, firstRun, heldAt, func(u *unitState) {
				u.seen[receipt] = true
				queueReceiptCancellations(u.seen, key, false)
				u.repeats[recoveredKey(key)] = 1
				if extra {
					holdAlert(u.sent, heldAt.Add(time.Minute), heldAt, report.UnitFailedKey(unit, secondRun))
				}
			})
			phone := &policyRecorder{channel: "pushover"}
			soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, phone)
			if soft != nil || hard == nil || len(phone.alerts) != 1 || pushoverUnrecorded(phone.alerts[0]) == "" {
				t.Errorf("want unrecorded refusal: %v %v %v", soft, hard, phone.alerts)
			}
			seen, sent, repeats, _, err := loadUnitRecord(path)
			if err != nil || seen[receipt] || seen["cancel:"+receipt] || repeats[recoveredKey(key)] != 0 {
				t.Fatalf("expired incident not pruned: %v %v %v", seen, repeats, err)
			}
			if !sent[heldKey(heldAt.Add(time.Minute), key)].Equal(heldAt) || extra && !sent[heldKey(heldAt.Add(time.Minute), report.UnitFailedKey(unit, secondRun))].Equal(heldAt) {
				t.Errorf("lost a hold on reload: %v", sent)
			}
		})
	}
}

// A synthetic name carries a time that no hold can vouch for, so a
// stale sample refuses it and pages every channel unrecorded
// (alerts-and-dashboard.md, "Maintenance windows").
func TestStaleSampleRefusesTimestampedHookRun(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	heldAt := at.Add(-5*time.Minute + 123*time.Nanosecond)
	systemd := newStandInSystemd(t)
	systemd.invoke("")
	run := failedInvocation(env(nil), systemd.systemctl(), unit, heldAt)
	path := staleUnitRecord(t, unit, run, heldAt, nil)
	before := readRecord(t, path)
	s := &policyRecorder{channel: "ntfy"}
	soft, hard := staleGatewayStep(path, systemd.journalctl(), at, s)
	if soft != nil || hard == nil || len(s.alerts) != 1 || !strings.HasSuffix(s.alerts[0].Body, heldReleaseNote) || !bytes.Equal(before, readRecord(t, path)) {
		t.Fatalf("want an unrecorded refusal with the hold kept: %v %v %v", soft, hard, s.alerts)
	}
}

// An episode over but still awaiting a channel's close is not open, so
// the single open opener is retried, not refused (alerts-and-dashboard.md,
// "Maintenance windows").
func TestStaleSampleRetriesBesideAnOverEpisode(t *testing.T) {
	const unit = "ti-gateway.service"
	const over = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	at := lockSaturday
	key := report.UnitFailedKey(unit, secondRun)
	path := staleUnitRecord(t, unit, secondRun, at, func(u *unitState) {
		takeHeld(u.sent, report.UnitFailedKeyPrefix(unit), time.Time{})
		u.sent[channelKey("observed", key)] = at
		overKey := report.UnitFailedKey(unit, over)
		u.sent[channelKey("observed", overKey)] = at.Add(-time.Hour)
		u.repeats[recoveredKey(overKey)] = 1
	})
	s := &policyRecorder{channel: "ntfy"}
	soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, s)
	if soft != nil || hard != nil || len(s.alerts) != 1 || s.alerts[0].Key != key {
		t.Fatalf("want the open opener retried: %v %v %v", soft, hard, s.alerts)
	}
}

// A hook that held the run after a scheduled interruption ended routes
// the release at that hold, not at the step's earlier start
// (alerts-and-dashboard.md, "Paging invariant").
func TestStaleReleaseRoutesAtTheHoldNotTheStepStart(t *testing.T) {
	const unit = "ti-gateway.service"
	start := time.Date(2026, 10, 31, 19, 59, 0, 0, newYork)
	heldAt := start.Add(2 * time.Minute)
	path := staleUnitRecord(t, unit, secondRun, heldAt, nil)
	phone := &policyRecorder{channel: "pushover"}
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}}
	soft, hard := unitStep(path, []string{unit}, nil, samples, start.Add(-time.Minute), newStandInSystemd(t).journalctl(), nil, []sender{phone}, nil,
		start, nil, false, time.Hour, nil, nil, nil, &pagingPolicy{after: 0, schedule: scheduledWindow(t)})
	if soft != nil || hard != nil || len(phone.alerts) != 1 || phone.alerts[0].Key != report.UnitFailedKey(unit, secondRun) {
		t.Fatalf("want Pushover to page the released run: %v %v %v", soft, hard, phone.alerts)
	}
}

// A failed save affects later pages under the same lock, including
// refusals (alerts-and-dashboard.md, "Pushover details").
func TestStaleRefusalReportsEarlierSaveFailure(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	path := staleUnitRecord(t, unit, unnamedRun, at.Add(-5*time.Minute), nil)
	fault := errors.New("first save failed")
	flushes := failingFlushes{dir: filepath.Dir(path), files: true, only: 1}
	flushes.install(t, fault)
	samples := map[string]unitSample{unsavedUnit: {failed: true, invocation: firstRun}, unit: {failed: true, invocation: firstRun}}
	phone := &policyRecorder{channel: "pushover"}
	soft, hard := unitStep(path, []string{unsavedUnit, unit}, nil, samples, at, newStandInSystemd(t).journalctl(), nil, []sender{phone}, nil, at, nil, true, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
	if soft != nil || !errors.Is(hard, fault) || len(phone.alerts) != 2 {
		t.Fatalf("want failed save and two pages: %v %v %v", soft, hard, phone.alerts)
	}
	a := phone.alerts[1]
	if !strings.HasPrefix(a.Title, report.StateNotSavedTitle) || pushoverUnrecorded(a) == "" {
		t.Errorf("missing Pushover warning: %q %q", a.Title, pushoverUnrecorded(a))
	}
	for _, body := range []string{a.Body, a.PublicBody} {
		if !strings.HasSuffix(body, unitRecordUnsavedNote+heldReleaseNote) {
			t.Error("missing save or refusal warning")
		}
	}
}

func TestStaleRefusalVisitsEachFailedUnitOnce(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	path := staleUnitRecord(t, unit, unnamedRun, at.Add(-5*time.Minute), nil)
	systemd := newStandInSystemd(t)
	systemd.say("sampled run failed")
	samples := map[string]unitSample{unit: {failed: true, invocation: firstRun}, unsavedUnit: {failed: true, invocation: secondRun}}
	s := &policyRecorder{channel: "ntfy"}
	soft, hard := unitStep(path, []string{unit, unit, unsavedUnit, unit}, nil, samples, at, systemd.journalctl(), nil, []sender{s}, nil, at, nil, false, time.Hour, nil, nil, nil, &pagingPolicy{session: true})
	if soft != nil || hard == nil || len(s.alerts) != 2 || pushoverUnrecorded(s.alerts[0]) == "" || s.alerts[1].Key != report.UnitFailedKey(unsavedUnit, secondRun) {
		t.Errorf("want one refusal then the next failure, got %d pages, soft %v hard %v", len(s.alerts), soft, hard)
	}
	if got := strings.Count(systemd.calls(), "_SYSTEMD_INVOCATION_ID="+firstRun); got != 1 {
		t.Errorf("got %d journal reads of the refused run, want 1", got)
	}
}

// An old, full handled history cannot prevent release of a newer
// failure (alerts-and-dashboard.md, "Maintenance windows").
func TestStaleSampleReleasesHoldNewerThanFullHistory(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	heldAt := at.Add(-5 * time.Minute)
	path := staleUnitRecord(t, unit, secondRun, heldAt, func(u *unitState) {
		for i := 1; i < maxHandledRuns; i++ {
			markHandled(u, unit, heldAt.Add(-time.Duration(i)*time.Hour), fmt.Sprintf("%032x", i))
		}
	})
	s := &policyRecorder{channel: "ntfy"}
	soft, hard := staleGatewayStep(path, newStandInSystemd(t).journalctl(), at, s)
	key := report.UnitFailedKey(unit, secondRun)
	if soft != nil || hard != nil || len(s.alerts) != 1 || s.alerts[0].Key != key {
		t.Errorf("expected recorded release, got soft %v hard %v, %d pages", soft, hard, len(s.alerts))
	}
	seen, sent, _, _, err := loadUnitRecord(path)
	if err != nil || !seen[channelKey(s.name(), key)] || !sent[channelKey("observed", key)].Equal(at) || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 {
		t.Errorf("release not saved: %v", err)
	}
}

// A sibling observed recovery after the hold. A stale failure leaves
// the recovered line to the healthy close (alerts-and-dashboard.md, "Maintenance windows").
func TestStaleSampleLeavesRecoveredHoldForHealthyClose(t *testing.T) {
	const unit = "ti-gateway.service"
	heldAt := lockSaturday.Add(-time.Minute)
	until := heldAt.Add(time.Minute)
	path := staleUnitRecord(t, unit, secondRun, heldAt, nil)
	phone := &policyRecorder{channel: "pushover"}
	journalctl := newStandInSystemd(t).journalctl()
	var lines []string
	healthy := func(at time.Time, window func() time.Time) {
		t.Helper()
		soft, hard := unitStep(path, []string{unit}, nil, map[string]unitSample{unit: {state: "active"}}, at, journalctl, nil, []sender{phone}, nil, at, nil, false, time.Hour, window, nil, func(line string) { lines = append(lines, line) }, &pagingPolicy{session: true})
		if soft != nil || hard != nil {
			t.Fatal(errors.Join(soft, hard))
		}
	}
	healthy(heldAt.Add(30*time.Second), func() time.Time { return until })
	before := readRecord(t, path)
	soft, hard := staleGatewayStep(path, journalctl, until, phone)
	if soft != nil || hard != nil || len(phone.alerts) != 0 || !bytes.Equal(before, readRecord(t, path)) {
		t.Errorf("already recovered hold: soft %v hard %v, %d pages", soft, hard, len(phone.alerts))
	}
	healthy(until.Add(time.Minute), nil)
	_, sent, _, _, err := loadUnitRecord(path)
	if err != nil || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 || len(lines) != 1 || lines[0] != recoveredLine(unit, until) {
		t.Errorf("healthy close: %v %v %v", sent, lines, err)
	}
}

// Restart from the very first rename, before a sender or a later save
// can repair a missing observation (alerts-and-dashboard.md, "Maintenance windows").
func TestStaleReleaseRestartsFromFirstSave(t *testing.T) {
	const unit = "ti-gateway.service"
	at := lockSaturday
	heldAt := at.Add(2 * time.Second)
	path := staleUnitRecord(t, unit, secondRun, heldAt, nil)
	key := report.UnitFailedKey(unit, secondRun)
	journalctl := newStandInSystemd(t).journalctl()
	a, b := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "incidents"}
	var first []byte
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if f.Name() == filepath.Dir(path) && first == nil {
			if len(a.alerts)+len(b.alerts) != 0 {
				t.Fatal("first save followed delivery")
			}
			first = readRecord(t, path)
		}
		return saved(f)
	}
	if soft, hard := staleGatewayStep(path, journalctl, at, a, b); soft != nil || hard != nil {
		t.Fatal(errors.Join(soft, hard))
	}
	syncFile = saved
	restart := filepath.Join(t.TempDir(), "unit-failures.json")
	if err := os.WriteFile(restart, first, 0o600); err != nil {
		t.Fatal(err)
	}
	seen, sent, _, _, err := loadUnitRecord(restart)
	if err != nil || len(seen) != 0 || len(heldOf(sent, report.UnitFailedKeyPrefix(unit))) != 0 || !sent[channelKey("observed", key)].Equal(heldAt) {
		t.Errorf("first save must replace the hold with the later observation before delivery: %v %v %v", seen, sent, err)
	}
	a.alerts, b.alerts = nil, nil
	if soft, hard := staleGatewayStep(restart, journalctl, at.Add(5*time.Minute), a, b); soft != nil || hard != nil {
		t.Fatal(errors.Join(soft, hard))
	}
	for _, s := range []*policyRecorder{a, b} {
		if len(s.alerts) != 1 || s.alerts[0].Key != key {
			t.Errorf("missing retry on %s: %v", s.name(), s.alerts)
		}
	}
}
