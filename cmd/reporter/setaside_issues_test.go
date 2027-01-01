package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The GitHub-issues channel set aside (a bad token, say) while an alert
// recovers: its record is kept in the state file, and the issue is closed in
// the first firing in which the channel works (ADR 0019, "Alerting";
// docs/manual/alerts-and-dashboard.md, "How an issue closes").

// asideBench runs the reporter against an in-memory GitHub and an ntfy
// relay. Every run reads its state from disk, as each firing does, so a kept
// record that was only in memory would be lost between two of them.
type asideBench struct {
	gh     *fakeGitHub
	url    string
	relay  *relay
	github http.RoundTripper
}

func newAsideBench(t *testing.T) *asideBench {
	t.Helper()
	gh := &fakeGitHub{}
	server := httptest.NewServer(http.HandlerFunc(gh.handler))
	t.Cleanup(server.Close)
	return &asideBench{gh: gh, url: server.URL, relay: &relay{sent: map[string][]string{}}, github: server.Client().Transport}
}

func (b *asideBench) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(b.url, "//"+req.URL.Host) {
		return b.github.RoundTrip(req)
	}
	return b.relay.RoundTrip(req)
}

// settings are the channels' secrets; with aside, the GitHub token is empty,
// which sets that channel aside.
func (b *asideBench) settings(aside bool) map[string]string {
	e := issuesEnv(b.url)
	e["TI_NTFY_TOPIC"], e["TI_NTFY_SERVER"] = "t", "https://ntfy.private.test"
	if aside {
		e["TI_GITHUB_ISSUES_TOKEN"] = ""
	}
	return e
}

// issues are the issues whose title holds title.
func (b *asideBench) issues(title string) []fakeIssue {
	var out []fakeIssue
	for _, i := range b.gh.snapshot() {
		if strings.Contains(i.title, title) {
			out = append(out, i)
		}
	}
	return out
}

// want fails unless the issues whose title holds title are, in order, open or
// closed as named, each closed one with exactly one closing comment.
func (b *asideBench) want(t *testing.T, when, title string, open ...bool) {
	t.Helper()
	got := b.issues(title)
	if len(got) != len(open) {
		t.Fatalf("%s: %d issues titled %q, want %d", when, len(got), title, len(open))
	}
	for n, i := range got {
		if i.open != open[n] {
			t.Fatalf("%s: issue #%d open = %v, want %v", when, i.number, i.open, open[n])
		}
		closing := count(i.comments, "ti-alert-resolved:")
		if wantClosing := map[bool]int{true: 0, false: 1}[open[n]]; closing != wantClosing {
			t.Fatalf("%s: issue #%d has %d closing comments, want %d", when, i.number, closing, wantClosing)
		}
	}
}

// keeps reports whether the state file holds the GitHub-issues record of a
// key that begins with prefix.
func keeps(t *testing.T, path, prefix string) bool {
	t.Helper()
	d, _ := deliveryFixture(t, path)
	for _, k := range d.Keys {
		if strings.HasPrefix(k, channelKey(issuesChannel, prefix)) {
			return true
		}
	}
	return false
}

// ranAs fails the test unless a run errs exactly when its channel is set
// aside: a channel set aside always fails its run.
func ranAs(t *testing.T, aside bool, err error) {
	t.Helper()
	if aside != (err != nil) {
		t.Fatalf("run error = %v with the channel set aside = %v", err, aside)
	}
}

const clockIssue = "clock failed its check"

func (b *asideBench) clock(t *testing.T, dir string, check standInCheck, aside bool, at time.Time) error {
	t.Helper()
	return runWith(t, b, dir, check, "ntfy,github-issues", env(b.settings(aside)), at)
}

func TestAClockRecoveryWhileIssuesAreSetAsideClosesTheIssueWhenTheyWork(t *testing.T) {
	b, check, dir := newAsideBench(t), newStandInCheck(t), t.TempDir()
	state := filepath.Join(dir, "host-clock.json")
	at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
	check.fail(clockFailure)
	ranAs(t, false, b.clock(t, dir, check, false, at(0)))
	ranAs(t, false, b.clock(t, dir, check, false, at(5)))
	b.want(t, "after the page", clockIssue, true)

	check.pass()
	ranAs(t, true, b.clock(t, dir, check, true, at(10)))
	b.want(t, "recovered while set aside", clockIssue, true)
	if !keeps(t, state, "clock-drift:") {
		t.Fatal("the open issue's record was forgotten while its channel was set aside")
	}
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "ntfy|clock-drift:") {
		t.Error("ntfy, which has nothing to close, kept its record")
	}

	ranAs(t, false, b.clock(t, dir, check, false, at(15)))
	b.want(t, "once the channel works", clockIssue, false)
	if keeps(t, state, "clock-drift:") {
		t.Error("the record outlived its resolve")
	}

	check.fail(clockFailure)
	ranAs(t, false, b.clock(t, dir, check, false, at(20)))
	ranAs(t, false, b.clock(t, dir, check, false, at(25)))
	b.want(t, "a later fault", clockIssue, false, true)
}

// The fault is back before the channel is: the kept record must not close the
// issue of an alert that is open again, nor hold the page back from ntfy.
func TestAClockFaultBackBeforeTheIssuesChannelKeepsItsIssueOpen(t *testing.T) {
	b, check, dir := newAsideBench(t), newStandInCheck(t), t.TempDir()
	at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
	check.fail(clockFailure)
	ranAs(t, false, b.clock(t, dir, check, false, at(0)))
	ranAs(t, false, b.clock(t, dir, check, false, at(5)))
	pages := ntfyClockPages(b.relay)
	check.pass()
	ranAs(t, true, b.clock(t, dir, check, true, at(10)))
	check.fail(clockFailure)
	ranAs(t, true, b.clock(t, dir, check, true, at(15)))
	ranAs(t, true, b.clock(t, dir, check, true, at(20)))
	if got := ntfyClockPages(b.relay); got != pages+1 {
		t.Errorf("ntfy took %d pages of the second fault, want 1", got-pages)
	}
	ranAs(t, false, b.clock(t, dir, check, false, at(25)))
	b.want(t, "the channel back while the fault is open", clockIssue, true)
	check.pass()
	ranAs(t, false, b.clock(t, dir, check, false, at(30)))
	b.want(t, "the second recovery", clockIssue, false)
}

// A close GitHub keeps refusing once the channel is back keeps its record
// until one is taken, and writes its closing comment once.
func TestAKeptIssueWhoseCloseKeepsFailingIsTriedUntilItCloses(t *testing.T) {
	b, check, dir := newAsideBench(t), newStandInCheck(t), t.TempDir()
	at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
	check.fail(clockFailure)
	ranAs(t, false, b.clock(t, dir, check, false, at(0)))
	ranAs(t, false, b.clock(t, dir, check, false, at(5)))
	check.pass()
	ranAs(t, true, b.clock(t, dir, check, true, at(10)))
	b.gh.mu.Lock()
	b.gh.patchFailures = 4
	b.gh.mu.Unlock()
	for n := 0; n < 4; n++ {
		if err := b.clock(t, dir, check, false, at(15+5*n)); err == nil || !strings.Contains(err.Error(), "resolve") {
			t.Fatalf("try %d: err = %v, want the refused resolve", n+1, err)
		}
		if !keeps(t, filepath.Join(dir, "host-clock.json"), "clock-drift:") {
			t.Fatalf("try %d: the record was dropped with the issue still open", n+1)
		}
	}
	ranAs(t, false, b.clock(t, dir, check, false, at(35)))
	b.want(t, "the close taken", clockIssue, false)
}

const gatewayIssue = "IB Gateway is logged out"

func (b *asideBench) gateway(t *testing.T, dir string, g standInGateway, aside bool, at time.Time) error {
	t.Helper()
	return gatewayRunEnv(t, b, dir, g.path(), "boost", at, b.settings(aside), "-channel", "ntfy,github-issues")
}

func TestAGatewayRecoveryWhileIssuesAreSetAsideClosesTheIssueWhenTheyWork(t *testing.T) {
	b, g, dir := newAsideBench(t), newStandInGateway(t), t.TempDir()
	g.logout()
	for _, minute := range []int{0, 5, 10} {
		ranAs(t, false, b.gateway(t, dir, g, false, tuesday(14, minute)))
	}
	b.want(t, "after the page", gatewayIssue, true)
	g.login(tuesday(14, 12))
	ranAs(t, true, b.gateway(t, dir, g, true, tuesday(14, 15)))
	b.want(t, "recovered while set aside", gatewayIssue, true)
	ranAs(t, false, b.gateway(t, dir, g, false, tuesday(14, 20)))
	b.want(t, "once the channel works", gatewayIssue, false)
}

// A second outage pages while the first one's issue still waits for its
// channel: that issue stands for the outage now open, is never closed while
// it lasts, and is closed after it, whenever the channel comes back.
func TestASecondGatewayOutageKeepsTheIssueOfAChannelSetAside(t *testing.T) {
	for name, backDuring := range map[string]bool{"back during the second outage": true, "back after it": false} {
		t.Run(name, func(t *testing.T) {
			b, g, dir := newAsideBench(t), newStandInGateway(t), t.TempDir()
			g.logout()
			for _, minute := range []int{0, 5, 10} {
				ranAs(t, false, b.gateway(t, dir, g, false, tuesday(14, minute)))
			}
			g.login(tuesday(14, 12))
			ranAs(t, true, b.gateway(t, dir, g, true, tuesday(14, 15)))
			pages := count(b.relay.to("ntfy.private.test"), gatewayIssue)
			g.ibc(stamp(tuesday(14, 16), ibcCompleted), stamp(tuesday(14, 17), ibcRefused))
			for _, minute := range []int{20, 25, 31} {
				ranAs(t, true, b.gateway(t, dir, g, true, tuesday(14, minute)))
			}
			if got := count(b.relay.to("ntfy.private.test"), gatewayIssue); got != pages+1 {
				t.Errorf("ntfy took %d pages of the second outage, want 1", got-pages)
			}
			if backDuring {
				ranAs(t, false, b.gateway(t, dir, g, false, tuesday(14, 35)))
				b.want(t, "the channel back during the outage", gatewayIssue, true)
				if n := count(b.issues(gatewayIssue)[0].comments, "Still open"); n != 1 {
					t.Errorf("%d comments tell the issue of the outage now open, want 1 at once", n)
				}
			}
			g.login(tuesday(14, 37))
			ranAs(t, !backDuring, b.gateway(t, dir, g, !backDuring, tuesday(14, 40)))
			ranAs(t, false, b.gateway(t, dir, g, false, tuesday(14, 45)))
			b.want(t, "after the second outage", gatewayIssue, false)
		})
	}
}

func TestAUnitRecoveryWhileIssuesAreSetAsideClosesTheIssueWhenTheyWork(t *testing.T) {
	const unit = "ti-engine@boost.service"
	const unitIssue = unit + " failed"
	b, systemd, dir := newAsideBench(t), newStandInSystemd(t), t.TempDir()
	state := filepath.Join(dir, "unit-failures.json")
	at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
	fails := func(aside bool, run string, at time.Time) error {
		settings := b.settings(aside)
		settings["MONITOR_UNIT"], settings["MONITOR_INVOCATION_ID"] = unit, run
		return notifyAt(t, b, dir, systemd, env(settings), at, unit, "-channel", "ntfy,github-issues")
	}
	well := func(aside bool, at time.Time) {
		t.Helper()
		senders, setAside, err := buildSenders("ntfy,github-issues", env(b.settings(aside)), &http.Client{Transport: b}, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		samples := map[string]unitSample{unit: {state: "active", invocation: "x"}}
		if _, err := unitStep(state, []string{unit}, nil, samples, at, systemd.journalctl(), nil, senders, setAside, at, nil, sessionNear(at), time.Hour, nil, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	ranAs(t, false, fails(false, firstRun, at(0)))
	b.want(t, "after the page", unitIssue, true)
	well(true, at(5))
	b.want(t, "recovered while set aside", unitIssue, true)
	if !keeps(t, state, report.UnitFailedKeyPrefix(unit)) {
		t.Fatal("the open issue's record was forgotten while its channel was set aside")
	}
	// The unit fails again before the channel is back: a new episode, with its
	// own page and, once the channel works, its own issue, which the first
	// one's close does not touch.
	pages := count(b.relay.to("ntfy.private.test"), unitIssue)
	ranAs(t, true, fails(true, secondRun, at(10)))
	if got := count(b.relay.to("ntfy.private.test"), unitIssue); got != pages+1 {
		t.Errorf("ntfy took %d pages of the new episode, want 1", got-pages)
	}
	ranAs(t, false, fails(false, secondRun, at(15)))
	b.want(t, "the channel back during the new episode", unitIssue, false, true)
	well(false, at(20))
	b.want(t, "the second recovery", unitIssue, false, false)
	if keeps(t, state, report.UnitFailedKeyPrefix(unit)) {
		t.Error("a record outlived its resolve")
	}
}

// The same failed run is delivered again after its recovery, with the channel
// still set aside: its open issue stands for the new episode. Every reminder
// then names the new episode's start, and the issue's next reminder is
// written under its own ordinal, not taken for one the first episode wrote
// (ADR 0019, "Alerting": a fault that persists is not left silent).
func TestAReopenedRunRemindsItsKeptIssueOfTheNewEpisode(t *testing.T) {
	const unit = "ti-reporter@boost.service"
	const unitIssue = unit + " failed"
	b, systemd, dir := newAsideBench(t), newStandInSystemd(t), t.TempDir()
	state := filepath.Join(dir, "unit-failures.json")
	at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
	fails := func(aside bool, run string, minutes int) {
		t.Helper()
		settings := b.settings(aside)
		settings["MONITOR_UNIT"], settings["MONITOR_INVOCATION_ID"] = unit, run
		ranAs(t, aside, notifyAt(t, b, dir, systemd, env(settings), at(minutes), unit, "-channel", "ntfy,github-issues"))
	}
	well := func(aside bool, minutes int) {
		t.Helper()
		senders, setAside, err := buildSenders("ntfy,github-issues", env(b.settings(aside)), &http.Client{Transport: b}, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if err := clearUnit(state, unit, "", systemd.journalctl(), nil, senders, setAside, at(minutes), nil, time.Hour, nil); err != nil {
			t.Fatal(err)
		}
	}
	since := func(minutes int) string { return "still failing since " + at(minutes).UTC().Format(time.RFC3339) }
	reminders := func(when string, first, second int) {
		t.Helper()
		comments := b.issues(unitIssue)[0].comments
		if got := count(comments, since(0)); got != first {
			t.Errorf("%s: %d reminders on the issue name the first episode's start, want %d", when, got, first)
		}
		if got := count(comments, since(180)); got != second {
			t.Errorf("%s: %d reminders on the issue name the new episode's start, want %d", when, got, second)
		}
	}
	fails(false, firstRun, 0)
	fails(false, secondRun, 65)
	reminders("in the first episode", 1, 0)
	well(true, 70)
	b.want(t, "recovered while set aside", unitIssue, true)

	fails(true, firstRun, 180)
	fails(false, fmt.Sprintf("%032x", 3), 185)
	b.want(t, "the channel back during the new episode", unitIssue, true)
	reminders("the channel back", 1, 1)
	fails(false, fmt.Sprintf("%032x", 4), 190)
	reminders("within the hour", 1, 1)
	fails(false, fmt.Sprintf("%032x", 5), 246)
	reminders("an hour on", 1, 2)
	ntfy := b.relay.to("ntfy.private.test")
	if first, second := count(ntfy, since(0)), count(ntfy, since(180)); first != 1 || second != 1 {
		t.Errorf("ntfy took %d reminders naming the first episode's start and %d the new one's, want 1 of each", first, second)
	}

	well(false, 250)
	b.want(t, "the second recovery", unitIssue, false)
	seen, sent, repeats, _, err := loadState(state)
	if err != nil {
		t.Fatal(err)
	}
	left := len(seen) + len(sent)
	for k := range repeats {
		if strings.Contains(k, report.UnitFailedKeyPrefix(unit)) {
			left++
		}
	}
	if left != 0 {
		t.Errorf("the ended episode left a record: %v %v %v", seen, sent, repeats)
	}
}

// The issues channel is back in the very firing in which another channel first
// takes the new episode's page: that page's time is not the issue's, so the
// issue is told of the new episode then, once, and next an hour later.
func TestAKeptIssueIsRemindedInTheFiringInWhichAnotherChannelTakesThePage(t *testing.T) {
	const unit = "ti-engine@boost.service"
	b := newAsideBench(t)
	at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
	u := &unitState{path: filepath.Join(t.TempDir(), "unit-failures.json"), seen: map[string]bool{}, sent: map[string]time.Time{}, repeats: map[string]int{}, baselines: map[string]time.Time{}}
	pager := &policyRecorder{channel: "pushover"}
	// fails is one firing that finds firstRun failed: the issues channel set
	// aside or not, and Pushover refusing (held back) or not.
	fails := func(aside, held bool, minutes int) {
		t.Helper()
		senders, setAside, err := buildSenders("ntfy,github-issues", env(b.settings(aside)), &http.Client{Transport: b}, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if !held {
			senders = append(senders, pager)
		}
		if err := failedRun(u, unit, firstRun, newStandInSystemd(t).journalctl(), nil, senders, setAside, at(minutes), time.Time{}, time.Hour, nil); err != nil {
			t.Fatal(err)
		}
	}
	fails(false, false, 0)
	senders, setAside, err := buildSenders("ntfy,github-issues", env(b.settings(true)), &http.Client{Transport: b}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if err := resolveKey(u, unit, firstRun, newStandInSystemd(t).journalctl(), nil, append(senders, pager), setAside, at(5), time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	fails(true, true, 180)
	if len(pager.alerts) != 1 {
		t.Fatalf("pushover took %d alerts before the new page, want the first episode's one", len(pager.alerts))
	}
	for _, step := range []struct{ minutes, reminders, paged int }{{185, 1, 2}, {190, 1, 2}, {244, 1, 2}, {245, 2, 3}} {
		fails(false, false, step.minutes)
		comments := b.issues(unit + " failed")[0].comments
		if got := count(comments, "still failing since "); got != step.reminders {
			t.Errorf("minute %d: %d reminders on the kept issue, want %d", step.minutes, got, step.reminders)
		}
		if len(pager.alerts) != step.paged {
			t.Errorf("minute %d: pushover took %d alerts, want %d", step.minutes, len(pager.alerts), step.paged)
		}
	}
	b.want(t, "while the unit is failed", unit+" failed", true)
}

// With neither an observation nor any channel's delivery time on record, a
// reminder says the unit is failing since this firing, never since year 1.
func TestAReminderWithNoStartOnRecordIsDatedFromItsFiring(t *testing.T) {
	const unit = "ti-engine@boost.service"
	key := report.UnitFailedKey(unit, firstRun)
	pager := &policyRecorder{channel: "pushover"}
	u := &unitState{path: filepath.Join(t.TempDir(), "unit-failures.json"), seen: map[string]bool{channelKey("pushover", key): true}, sent: map[string]time.Time{}, repeats: map[string]int{}, baselines: map[string]time.Time{}}
	if err := remindRun(u, unit, firstRun, "", []sender{pager}, t0, nil); err != nil {
		t.Fatal(err)
	}
	if len(pager.alerts) != 1 || !strings.Contains(pager.alerts[0].Body, "still failing since "+t0.UTC().Format(time.RFC3339)) {
		t.Errorf("reminders = %+v, want one dated from the firing", pager.alerts)
	}
}

func TestTheSummaryNoticeClearedWhileIssuesAreSetAsideClosesItsIssueWhenTheyWork(t *testing.T) {
	const notice = "the daily summary has no channel"
	b, dir := newAsideBench(t), t.TempDir()
	journalPath := writeJournal(t, dir)
	summary := func(channels string, aside bool) error {
		return run([]string{"-journal", journalPath, "-state", filepath.Join(dir, "s.json"), "-channel", channels, "-summary"}, env(b.settings(aside)), func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, &http.Client{Transport: b})
	}
	ranAs(t, false, summary("github-issues", false))
	b.want(t, "with no summary channel", notice, true)
	ranAs(t, true, summary("ntfy,github-issues", true))
	b.want(t, "cleared while set aside", notice, true)
	ranAs(t, false, summary("ntfy,github-issues", false))
	b.want(t, "once the channel works", notice, false)
}

// Whether a channel set aside can close what it opened is asked of the one
// list buildSenders builds from (channelKinds), so every channel there is has
// its rule, and the rule is the built sender's own.
func TestEveryChannelSetAsideIsKeptExactlyWhenItsSenderCanResolve(t *testing.T) {
	settings := issuesEnv("https://github.private.test")
	settings["TI_NTFY_TOPIC"] = "t"
	settings["TEST_INCIDENTS_KEY"], settings["TEST_INCIDENTS_URL"] = "k", "https://incidents.test"
	settings["TI_PUSHOVER_APP_TOKEN"], settings["TI_PUSHOVER_USER_KEY"] = "a", "u"
	resolves := map[string]bool{"ntfy": false, "pushover": false, issuesChannel: true, "incidents": true}
	if len(channelKinds) != len(resolves) {
		t.Errorf("%d channels, want the %d this test knows", len(channelKinds), len(resolves))
	}
	for _, kind := range channelKinds {
		channel := kind.sender.name()
		want, known := resolves[channel]
		if !known {
			t.Errorf("%s: a channel this test does not know: say whether it can close what it opened", channel)
			continue
		}
		senders, _, err := buildSenders(channel, env(settings), http.DefaultClient, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if got, listed := reflect.TypeOf(senders[0]), reflect.TypeOf(kind.sender); got != listed {
			t.Errorf("%s: buildSenders builds a %v, and the list names a %v", channel, got, listed)
		}
		if _, ok := senders[0].(resolver); ok != want {
			t.Errorf("%s: its sender can resolve = %v, want %v", channel, ok, want)
		}
		if got := awaitingResolve([]channelFault{{channel: channel}})[channel]; got != want {
			t.Errorf("%s: kept while set aside = %v, want %v", channel, got, want)
		}
	}
	if len(awaitingResolve([]channelFault{{channel: "nosuch"}})) != 0 {
		t.Error("an unknown channel's record was kept")
	}
}

// closingChannel is a channel no code but this test knows, which can close
// what it opened.
type closingChannel struct{}

func (closingChannel) name() string                 { return "closing" }
func (closingChannel) send(report.Alert, int) error { return nil }
func (closingChannel) resolve(string) error         { return nil }

// A channel added to the list buildSenders builds from is kept while set
// aside with nothing else to change.
func TestANewChannelThatCanResolveIsKeptWhileSetAside(t *testing.T) {
	saved := channelKinds
	t.Cleanup(func() { channelKinds = saved })
	channelKinds = append(slices.Clone(saved), channelKind{closingChannel{}, func(func(string) string, *http.Client) (sender, error) {
		return nil, errors.New("no secret")
	}})
	_, setAside, err := buildSenders("ntfy,closing", env(map[string]string{"TI_NTFY_TOPIC": "t"}), http.DefaultClient, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if !awaitingResolve(setAside)["closing"] {
		t.Errorf("the record of a new channel set aside (%v) would be forgotten", setAside)
	}
}
