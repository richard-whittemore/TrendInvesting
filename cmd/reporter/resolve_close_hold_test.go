package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Each firing reloads the account record. The relay, tracker and disk share
// one event order (alerts-and-dashboard.md, "How an issue closes").
type resolveBench struct {
	*asideBench
	spy           *flushSpy
	state, ledger string
	settings      map[string]string
	args          []string
}

func newResolveBench(t *testing.T, channels string) *resolveBench {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state.json")
	spy := &flushSpy{dir: dir}
	spy.install(t)
	b := closeBench(t, state, func([]byte) { spy.log("close") })
	settings := b.settings(false)
	settings["TI_REPORTER_CONFIG"] = filepath.Join(dir, "reporter.env")
	writeFileT(t, settings["TI_REPORTER_CONFIG"], "TI_FLEX_EXPIRY_BOOST=2027-12-31\n")
	settings["TI_PUSHOVER_APP_TOKEN"], settings["TI_PUSHOVER_USER_KEY"] = "synthetic", "synthetic"
	args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-account", "boost", "-state", state, "-channel", ""}
	r := &resolveBench{asideBench: b, spy: spy, state: state, settings: settings, args: args}
	r.channels(channels + "," + issuesChannel)
	return r
}

// channels names the firing's channels; a leading comma is GitHub alone.
func (b *resolveBench) channels(list string) {
	b.args[slices.Index(b.args, "-channel")+1] = strings.TrimPrefix(list, ",")
}

// loseSavesAfterClose fails every file write once GitHub has been asked to
// close an issue, as a stop right after the close would.
func (b *resolveBench) loseSavesAfterClose(t *testing.T) func() {
	t.Helper()
	saved := syncFile
	syncFile = func(f *os.File) error {
		if f.Name() != b.spy.dir && count(b.gh.methods, "PATCH ") > 0 {
			return errors.New("disk full")
		}
		return saved(f)
	}
	restore := func() { syncFile = saved }
	t.Cleanup(restore)
	return restore
}

// noticeBench is a bench whose summary notice is open on ntfy's public
// relay and GitHub; restoring the owner's server clears it.
func noticeBench(t *testing.T) *resolveBench {
	t.Helper()
	b := newResolveBench(t, "ntfy")
	// No session close, so there is no summary delivery to save the forget.
	writeRun(t, b.spy.dir, haltedEntries(t)[:2])
	b.args = append(b.args, "-summary")
	delete(b.settings, "TI_NTFY_SERVER")
	b.fire(t, 0, false)
	b.want(t, "public relay", noticeTitle, true)
	b.settings["TI_NTFY_SERVER"] = "https://" + ntfyHost
	return b
}

func (b *resolveBench) fire(t *testing.T, n int, fail bool) string {
	t.Helper()
	at := nyAt(2026, 10, 23, 10, n*5)
	var out bytes.Buffer
	err := run(b.args, env(b.settings), func() time.Time { return at }, &out, &http.Client{Transport: pageSpy{inner: b, spy: b.spy}})
	if (err != nil) != fail {
		t.Fatalf("firing %d: error = %v, want failure = %t, log %q", n, err, fail, out.String())
	}
	return out.String()
}

// Fail file writes before rename while allowing the separate folder flush.
func failAccountSaves(t *testing.T, dir string) func() {
	t.Helper()
	saved := syncFile
	syncFile = func(f *os.File) error {
		if f.Name() != dir {
			return errors.New("disk full")
		}
		return saved(f)
	}
	restore := func() { syncFile = saved }
	t.Cleanup(restore)
	return restore
}

const readingTitle = "no Flex reading began"

func (b *resolveBench) startReader(t *testing.T) {
	t.Helper()
	b.ledger = filepath.Join(b.spy.dir, "flex", "boost", "cash-movements.jsonl")
	if err := os.MkdirAll(filepath.Dir(b.ledger), 0o700); err != nil {
		t.Fatal(err)
	}
	b.args = append(b.args, "-cash-ledger", b.ledger)
}

func (b *resolveBench) reading(t *testing.T) {
	t.Helper()
	writeFileT(t, b.ledger+".status.json", readStatus(nyAt(2026, 10, 23, 9, 20), "20261022"))
}

func TestAFlexResolveClosesNoIssueUntilItsForgetIsSaved(t *testing.T) {
	for _, tc := range []struct{ name, title, key string }{
		{"token stage", "Flex token expires", string(report.KindFlexExpiry) + ":boost:urgent:2026-10-29"},
		{"reading", readingTitle, report.FlexReadingMissingKey("boost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newResolveBench(t, "ntfy,pushover")
			b.startReader(t)
			if tc.name == "token stage" {
				b.reading(t)
				writeFileT(t, b.settings["TI_REPORTER_CONFIG"], "TI_FLEX_EXPIRY_BOOST=2026-10-29\n")
			}
			b.fire(t, 0, false)
			b.want(t, "first page", tc.title, true)
			if len(emergencies(b.relay)) != 1 || !keeps(t, b.state, tc.key) {
				t.Fatal("missing initial emergency or GitHub record")
			}
			b.reading(t)
			writeFileT(t, b.settings["TI_REPORTER_CONFIG"], "TI_FLEX_EXPIRY_BOOST=2027-12-31\n")
			restore := failAccountSaves(t, b.spy.dir)
			b.fire(t, 1, true)
			restore()
			b.want(t, "save failed", tc.title, true)
			if len(b.relay.to(poHost)) != 2 || len(emergencies(b.relay)) != 1 {
				t.Fatal("the step did not cancel the emergency")
			}
			b.spy.setGateFailing(true)
			b.fire(t, 2, true)
			b.want(t, "flush failed", tc.title, true)
			st, err := loadFiringState(b.state)
			if err != nil {
				t.Fatal(err)
			}
			if !st.seen[channelKey(issuesChannel, tc.key)] || st.seen[channelKey("ntfy", tc.key)] || st.seen[channelKey("pushover", tc.key)] {
				t.Fatalf("want only the tracker delivery: %v", st.seen)
			}
			b.spy.setGateFailing(false)
			b.fire(t, 3, false)
			b.want(t, "retry", tc.title, false)
			if keeps(t, b.state, tc.key) {
				t.Fatal("resolved GitHub delivery still recorded")
			}
		})
	}
}

const noticeTitle = "daily summary has no channel"

func TestASummaryNoticeResolveClosesNoIssueUntilItsForgetIsSaved(t *testing.T) {
	b := noticeBench(t)
	restore := failAccountSaves(t, b.spy.dir)
	b.fire(t, 1, true)
	restore()
	b.want(t, "route restored but save failed", noticeTitle, true)
	if !keeps(t, b.state, summaryNoChannelPrefix) {
		t.Fatal("lost the notice's pending close")
	}
	b.fire(t, 2, false)
	b.want(t, "retry", noticeTitle, false)
	if keeps(t, b.state, summaryNoChannelPrefix) || ntfySummaries(b.relay) != 0 {
		t.Fatal("notice still recorded or a summary was sent")
	}
}

const haltTitle = "engine halted"

func (b *resolveBench) acknowledge(t *testing.T) string {
	t.Helper()
	entries := haltedEntries(t)
	key := alertKey(t, entries, report.KindHalted)
	ack := event.AlertAcknowledgedPayload{AccountID: "joint", AlertKey: key, AcknowledgedBy: "owner", AcknowledgedAt: t0.Add(time.Hour)}
	writeRun(t, b.spy.dir, append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack", t0, ack)}))
	return key
}

func TestAnAcknowledgedIssueStaysOpenWhileTheStateCannotBeSaved(t *testing.T) {
	for _, fault := range []string{"save", "flush"} {
		t.Run(fault, func(t *testing.T) {
			b := newResolveBench(t, "ntfy")
			writeJournal(t, b.spy.dir)
			b.fire(t, 0, false)
			b.want(t, "halt", haltTitle, true)
			key := b.acknowledge(t)
			restore := func() { b.spy.setGateFailing(false) }
			if fault == "save" {
				restore = failAccountSaves(t, b.spy.dir)
			} else {
				b.spy.setGateFailing(true)
			}
			out := b.fire(t, 1, true)
			restore()
			b.want(t, fault+" failed", haltTitle, true)
			if !strings.Contains(out, noForgottenClose) {
				t.Errorf("held close missing from log: %q", out)
			}
			b.fire(t, 2, false)
			b.want(t, "retry", haltTitle, false)
			if !keeps(t, b.state, key) || !keeps(t, b.state, resolvedKey(key)) {
				t.Fatal("acknowledgement must keep the delivery and record the close")
			}
		})
	}
}

// Fail only the save after the summary's own delivery save, or only the
// gate's flush. Both hold even the unreadable record's earlier saved close
// (alerts-and-dashboard.md, "How an issue closes").
func TestOneFailedSaveBeforeTheClosesHoldsEveryCloseOfTheFiring(t *testing.T) {
	for _, fault := range []string{"save", "flush"} {
		t.Run(fault, func(t *testing.T) {
			b := newResolveBench(t, "ntfy")
			b.startReader(t)
			writeJournal(t, b.spy.dir)
			record := filepath.Join(b.spy.dir, "pending.json.incomplete-read")
			writeFileT(t, record, "[]")
			b.args = withPassingClock(t, append(b.args, "-incomplete-read", record, "-summary"))
			b.settings["TI_HEARTBEAT_URL"] = "https://ping.test" + heartbeatPath
			delete(b.settings, "TI_NTFY_SERVER")
			b.fire(t, 0, false)
			titles := []string{haltTitle, unreadableNotice, readingTitle, noticeTitle}
			for _, title := range titles {
				b.want(t, "first firing", title, true)
			}
			if len(b.relay.to("ping.test")) != 1 {
				t.Fatal("missing initial heartbeat")
			}
			if err := os.Remove(record); err != nil {
				t.Fatal(err)
			}
			b.acknowledge(t)
			b.reading(t)
			writeFileT(t, b.settings["TI_REPORTER_CONFIG"], "TI_FLEX_EXPIRY_BOOST=2026-10-29\n")
			b.settings["TI_NTFY_SERVER"] = "https://" + ntfyHost
			b.spy.take()
			saved := syncFile
			if fault == "save" {
				writes := 0
				syncFile = func(f *os.File) error {
					if f.Name() != b.spy.dir && ntfySummaries(b.relay) == 1 {
						writes++
						if writes == 2 {
							b.spy.log("failed save")
							return errors.New("disk full")
						}
					}
					return saved(f)
				}
			} else {
				b.spy.setGateFailing(true)
			}
			out := b.fire(t, 1, true)
			syncFile = saved
			b.spy.setGateFailing(false)
			for _, title := range titles {
				b.want(t, fault+" failed", title, true)
			}
			if !strings.Contains(out, noForgottenClose+", nor any Flex, summary-notice or acknowledged issue, at this firing") || len(b.relay.to("ping.test")) != 1 {
				t.Fatalf("want a held-close log and no new heartbeat: %q", out)
			}
			st, err := loadFiringState(b.state)
			if err != nil {
				t.Fatal(err)
			}
			if n, ok := st.repeats[closeTriesKey(report.IncompleteReadUnreadableKeyPrefix("boost"))]; !ok || n != 0 {
				t.Fatalf("want pending with no try spent: %v", st.repeats)
			}
			events := b.spy.take()
			gate := slices.Index(events, "failed save")
			if fault == "flush" {
				gates := gateFlushes(events)
				if len(gates) != 1 {
					t.Fatalf("want one gate flush: %v", events)
				}
				gate = gates[0]
			}
			if gate < 0 || count(events[:gate], "page") != 2 || slices.Contains(events[gate:], "page") || slices.Contains(events, "close") {
				t.Fatalf("want two deliveries before the failure and no close: %v", events)
			}
			if ntfySummaries(b.relay) != 1 || count(b.relay.to(ntfyHost), "Flex token expires") != 1 {
				t.Fatalf("missing summary or Flex page: %v", b.relay.to(ntfyHost))
			}
			b.fire(t, 2, false)
			var want, got []int
			for _, title := range titles {
				b.want(t, "retry", title, false)
				want = append(want, b.issues(title)[0].number)
			}
			for _, method := range b.gh.methods {
				if path, ok := strings.CutPrefix(method, "PATCH "); ok {
					got = append(got, issueNumber(path))
				}
			}
			if !slices.Equal(got, want) || count(b.issues(haltTitle)[0].comments, clearedLine) != 1 {
				t.Fatalf("close order %v, want %v with the acknowledgement's cleared line first", got, want)
			}
		})
	}
}

// Lose every write after GitHub closes the issue. The record the next
// firing loads must already let the phone page a new incident (ADR 0019,
// "Alerting"; alerts-and-dashboard.md, "How an issue closes").
func TestAResolveCloseWhoseLastSaveFailedIsOnlyClosedAgain(t *testing.T) {
	for _, fault := range []string{"fault ended", "fault back, phone paged"} {
		t.Run(fault, func(t *testing.T) {
			b := newResolveBench(t, "ntfy,pushover")
			b.startReader(t)
			b.fire(t, 0, false)
			b.want(t, "first incident", readingTitle, true)
			b.reading(t)
			saved := syncFile
			syncFile = func(f *os.File) error {
				if f.Name() != b.spy.dir && count(b.gh.methods, "PATCH ") > 0 {
					return errors.New("disk full")
				}
				return saved(f)
			}
			b.fire(t, 1, true)
			syncFile = saved
			b.want(t, "lost final save", readingTitle, false)
			key := report.FlexReadingMissingKey("boost")
			st, err := loadFiringState(b.state)
			if err != nil {
				t.Fatal(err)
			}
			if st.seen[channelKey("ntfy", key)] || st.seen[channelKey("pushover", key)] || !st.seen[channelKey(issuesChannel, key)] {
				t.Error("pre-close state must forget the phone and keep GitHub")
			}
			back := fault == "fault back, phone paged"
			pages := 1
			if back {
				if err := os.Remove(b.ledger + ".status.json"); err != nil {
					t.Fatal(err)
				}
				pages++
			}
			// A recurrence while the close is held fails on GitHub
			// (TestARecurrenceWhileItsGitHubCloseIsHeldFailsOnGitHub).
			b.fire(t, 2, back)
			b.want(t, "next firing", readingTitle, false)
			if count(b.gh.methods, "PATCH ") != 1 {
				t.Fatal("GitHub was asked to close twice")
			}
			if keeps(t, b.state, key) != back {
				t.Error("GitHub record must drop only when the step resolves again")
			}
			if got := len(emergencies(b.relay)); got != pages {
				t.Errorf("got %d emergencies, want %d", got, pages)
			}
			if got := count(b.relay.to(ntfyHost), readingTitle); got != pages {
				t.Errorf("got %d ntfy pages, want %d", got, pages)
			}
		})
	}
}

// heldCloseBench is a bench whose alert ended and whose issue GitHub
// closed, with every save after the close lost, so the GitHub delivery is
// still on record as a held close; recur makes the alert fire again on
// GitHub alone.
func heldCloseBench(t *testing.T, alert string) (b *resolveBench, title string, recur func()) {
	t.Helper()
	if alert == "reading" {
		b = newResolveBench(t, "")
		b.startReader(t)
		b.fire(t, 0, false)
		b.want(t, "first incident", readingTitle, true)
		b.reading(t)
		title = readingTitle
		recur = func() {
			if err := os.Remove(b.ledger + ".status.json"); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		b = noticeBench(t)
		title = noticeTitle
		recur = func() { b.channels("," + issuesChannel) }
	}
	restore := b.loseSavesAfterClose(t)
	b.fire(t, 1, true)
	restore()
	b.want(t, "lost final save", title, false)
	return b, title, recur
}

// benchAlertKey is the alert key of a bench alert.
func benchAlertKey(alert string) string {
	if alert == "reading" {
		return report.FlexReadingMissingKey("boost")
	}
	return summaryNoChannelPrefix
}

// A recurrence while the GitHub delivery of the alert's earlier incident is
// still held for its close fails on GitHub, naming the held close, and keeps
// that record, so the recurrence is never counted as told on GitHub (ADR
// 0019, "Alerting": once per incident; alerts-and-dashboard.md, "How an
// issue closes").
func TestARecurrenceWhileItsGitHubCloseIsHeldFailsOnGitHub(t *testing.T) {
	for _, alert := range []string{"reading", "notice"} {
		t.Run(alert, func(t *testing.T) {
			b, title, recur := heldCloseBench(t, alert)
			recur()
			at := nyAt(2026, 10, 23, 10, 10)
			var out bytes.Buffer
			err := run(b.args, env(b.settings), func() time.Time { return at }, &out, &http.Client{Transport: pageSpy{inner: b, spy: b.spy}})
			if err == nil || !strings.Contains(err.Error(), heldCloseFailure) {
				t.Fatalf("recurrence error = %v, want the held close named; log %q", err, out.String())
			}
			b.want(t, "recurrence", title, false)
			if !keeps(t, b.state, benchAlertKey(alert)) {
				t.Fatal("the held close's GitHub record was dropped")
			}
			b.fire(t, 3, true)
			b.want(t, "recurrence again", title, false)
			if !keeps(t, b.state, benchAlertKey(alert)) {
				t.Fatal("the held close's GitHub record was dropped")
			}
		})
	}
}

// The summary notice's recurrence while its GitHub close is held is shown in
// the unit's output: the held close told no one of it (saySummaryRoute).
func TestASummaryNoticeRecurrenceWhileItsCloseIsHeldIsEchoed(t *testing.T) {
	b, _, recur := heldCloseBench(t, "notice")
	recur()
	out := b.fire(t, 2, true)
	if !strings.Contains(out, "reporter: Incident alerts are unaffected, but the daily summary is not sent.") {
		t.Fatalf("notice not echoed: %q", out)
	}
}

// With the stdout echo and GitHub the only channels, the recurrence while
// its GitHub close is held still reaches the unit's output: no channel is
// left for the echo to follow (saySummaryRoute).
func TestASummaryNoticeRecurrenceWhileItsCloseIsHeldIsShownWithTheEchoAlone(t *testing.T) {
	b, _, recur := heldCloseBench(t, "notice")
	recur()
	b.channels("stdout," + issuesChannel)
	out, err := b.fireErr(t, 2)
	if err == nil || !strings.Contains(err.Error(), heldCloseFailure) {
		t.Fatalf("recurrence error = %v, want the held close named", err)
	}
	if strings.Count(out, "the daily summary is not sent") != 1 {
		t.Fatalf("notice not shown once: %q", out)
	}
}

// A recurrence while GitHub is left out keeps the held close, so the first
// firing with GitHub back after the alert ends again closes the old issue
// (alerts-and-dashboard.md, "How an issue closes").
func TestARecurrenceWhileGitHubIsLeftOutKeepsTheHeldClose(t *testing.T) {
	for _, alert := range []string{"reading", "notice"} {
		t.Run(alert, func(t *testing.T) {
			var b *resolveBench
			title, phones := readingTitle, "ntfy,pushover"
			var recur, end func()
			if alert == "reading" {
				b = newResolveBench(t, phones)
				b.startReader(t)
				b.fire(t, 0, false)
				b.want(t, "first incident", title, true)
				b.reading(t)
				recur = func() {
					if err := os.Remove(b.ledger + ".status.json"); err != nil {
						t.Fatal(err)
					}
				}
				end = func() { b.reading(t) }
			} else {
				title, phones = noticeTitle, "ntfy"
				b = noticeBench(t)
				server := b.settings["TI_NTFY_SERVER"]
				recur = func() { delete(b.settings, "TI_NTFY_SERVER") }
				end = func() { b.settings["TI_NTFY_SERVER"] = server }
			}
			b.channels(phones)
			b.fire(t, 1, false)
			b.want(t, "GitHub left out", title, true)
			recur()
			b.fire(t, 2, false)
			if !keeps(t, b.state, benchAlertKey(alert)) {
				t.Fatal("a recurrence with GitHub left out dropped the held close")
			}
			end()
			b.channels(phones + "," + issuesChannel)
			b.fire(t, 3, false)
			b.want(t, "GitHub back", title, false)
			if keeps(t, b.state, benchAlertKey(alert)) {
				t.Fatal("closed GitHub delivery still recorded")
			}
		})
	}
}

// GitHub left out while the alert ends keeps its delivery, so the first
// firing with GitHub back closes the issue (alerts-and-dashboard.md, "How an
// issue closes").
func TestALeftOutGitHubKeepsItsDeferredClose(t *testing.T) {
	for _, alert := range []string{"reading", "notice"} {
		t.Run(alert, func(t *testing.T) {
			var b *resolveBench
			title, phones := readingTitle, "ntfy,pushover"
			if alert == "reading" {
				b = newResolveBench(t, phones)
				b.startReader(t)
				b.fire(t, 0, false)
				b.want(t, "first incident", title, true)
				b.reading(t)
			} else {
				title, phones = noticeTitle, "ntfy"
				b = noticeBench(t)
			}
			b.channels(phones)
			b.fire(t, 1, false)
			b.want(t, "GitHub left out", title, true)
			b.channels(phones + "," + issuesChannel)
			b.fire(t, 2, false)
			b.want(t, "GitHub back", title, false)
			if keeps(t, b.state, report.FlexReadingMissingKey("boost")) || keeps(t, b.state, summaryNoChannelPrefix) {
				t.Fatal("closed GitHub delivery still recorded")
			}
		})
	}
}

// A close already pending from an earlier firing waits while every account
// save fails, even when the folder flush works (alerts-and-dashboard.md,
// "How an issue closes").
func TestAPendingForgottenCloseWaitsWhileTheAccountSavesFail(t *testing.T) {
	b := newResolveBench(t, "ntfy")
	record := filepath.Join(b.spy.dir, "pending.json.incomplete-read")
	writeFileT(t, record, "[]")
	b.args = append(b.args, "-incomplete-read", record)
	b.fire(t, 0, false)
	b.want(t, "first incident", unreadableNotice, true)
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	token := b.settings["TI_GITHUB_ISSUES_TOKEN"]
	b.settings["TI_GITHUB_ISSUES_TOKEN"] = ""
	b.fire(t, 1, true)
	b.settings["TI_GITHUB_ISSUES_TOKEN"] = token
	b.want(t, "GitHub set aside", unreadableNotice, true)
	restore := failAccountSaves(t, b.spy.dir)
	out := b.fire(t, 2, true)
	restore()
	b.want(t, "saves failed", unreadableNotice, true)
	if !strings.Contains(out, noForgottenClose) {
		t.Errorf("held close missing from log: %q", out)
	}
	b.fire(t, 3, false)
	b.want(t, "retry", unreadableNotice, false)
}

// editState rewrites the bench's account state through change, as a clock
// step or an earlier reporter build would have left it.
func (b *resolveBench) editState(t *testing.T, change func(seen map[string]bool, sent map[string]time.Time)) {
	t.Helper()
	seen, sent, repeats, baselines, err := loadState(b.state)
	if err != nil {
		t.Fatal(err)
	}
	change(seen, sent)
	if err := saveState(b.state, seen, sent, repeats, baselines); err != nil {
		t.Fatal(err)
	}
}

// fireErr is firing n's error, which the caller checks.
func (b *resolveBench) fireErr(t *testing.T, n int) (string, error) {
	t.Helper()
	at := nyAt(2026, 10, 23, 10, n*5)
	var out bytes.Buffer
	err := run(b.args, env(b.settings), func() time.Time { return at }, &out, &http.Client{Transport: pageSpy{inner: b, spy: b.spy}})
	return out.String(), err
}

// A clock step back moves the GitHub delivery time back but leaves the
// observed clock ahead of it; the open incident's own GitHub delivery is
// still its delivery, not a held close (alerts-and-dashboard.md, "How an
// issue closes"; docs/manual/server.md, "After a clock step").
func TestAClockStepBackLeavesTheIncidentsOwnGitHubDeliveryUnheld(t *testing.T) {
	b := newResolveBench(t, "ntfy,pushover")
	b.startReader(t)
	b.fire(t, 0, false)
	b.want(t, "first incident", readingTitle, true)
	key := report.FlexReadingMissingKey("boost")
	b.editState(t, func(_ map[string]bool, sent map[string]time.Time) {
		sent[channelKey("observed", key)] = sent[channelKey(issuesChannel, key)].Add(time.Hour)
	})
	if out, err := b.fireErr(t, 1); err != nil {
		t.Fatalf("firing after the step: error = %v, want none; log %q", err, out)
	}
	b.want(t, "after the step", readingTitle, true)
}

// A held close is held whatever its saved delivery time: equal to the
// recurrence's observed clock, or not saved at all (alerts-and-dashboard.md, "How an
// issue closes").
func TestAHeldCloseIsHeldWhateverItsDeliveryTime(t *testing.T) {
	key := benchAlertKey("reading")
	recurAt := nyAt(2026, 10, 23, 10, 10)
	for name, change := range map[string]func(sent map[string]time.Time){
		"same time": func(sent map[string]time.Time) { sent[channelKey(issuesChannel, key)] = recurAt },
		"no time":   func(sent map[string]time.Time) { delete(sent, channelKey(issuesChannel, key)) },
	} {
		t.Run(name, func(t *testing.T) {
			b, title, recur := heldCloseBench(t, "reading")
			recur()
			b.fire(t, 2, true)
			b.editState(t, func(_ map[string]bool, sent map[string]time.Time) { change(sent) })
			out, err := b.fireErr(t, 3)
			if err == nil || !strings.Contains(err.Error(), heldCloseFailure) {
				t.Fatalf("recurrence error = %v, want the held close named; log %q", err, out)
			}
			b.want(t, "recurrence", title, false)
			if !keeps(t, b.state, key) {
				t.Fatal("the held close's GitHub record was dropped")
			}
		})
	}
}

// A summary notice already open when an earlier reporter build saved the
// state, with no observed clock and no held close, is delivered: no GitHub
// failure and no second issue (alerts-and-dashboard.md, "How an issue
// closes").
func TestASummaryNoticeOpenFromAnEarlierBuildIsNotHeld(t *testing.T) {
	b := noticeBench(t)
	delete(b.settings, "TI_NTFY_SERVER")
	b.editState(t, func(_ map[string]bool, sent map[string]time.Time) {
		for k := range sent {
			if strings.HasPrefix(k, channelKey("observed", summaryNoChannelPrefix)) {
				delete(sent, k)
			}
		}
	})
	if out, err := b.fireErr(t, 1); err != nil {
		t.Fatalf("firing after the upgrade: error = %v, want none; log %q", err, out)
	}
	b.want(t, "after the upgrade", noticeTitle, true)
}

// A Flex alert whose GitHub delivery an earlier reporter build kept for its
// close, with no held-close mark and no observed clock, as that build's
// resolve left it when GitHub was set aside or its close failed, fails on
// GitHub when it fires again instead of counting the old issue as this
// incident's delivery (alerts-and-dashboard.md, "How an issue closes"; ADR
// 0019, "Alerting").
func TestAFlexCloseKeptByAnEarlierBuildIsHeldAfterTheUpgrade(t *testing.T) {
	for _, alert := range []string{"reading", "token stage"} {
		t.Run(alert, func(t *testing.T) {
			key, title := benchAlertKey("reading"), readingTitle
			var b *resolveBench
			var recur func()
			if alert == "reading" {
				b, _, recur = heldCloseBench(t, "reading")
			} else {
				key, title = string(report.KindFlexExpiry)+":boost:urgent:2026-10-29", "Flex token expires"
				b = newResolveBench(t, "")
				b.startReader(t)
				b.reading(t)
				config := b.settings["TI_REPORTER_CONFIG"]
				writeFileT(t, config, "TI_FLEX_EXPIRY_BOOST=2026-10-29\n")
				b.fire(t, 0, false)
				b.want(t, "first incident", title, true)
				writeFileT(t, config, "TI_FLEX_EXPIRY_BOOST=2027-12-31\n")
				restore := b.loseSavesAfterClose(t)
				b.fire(t, 1, true)
				restore()
				b.want(t, "lost final save", title, false)
				recur = func() { writeFileT(t, config, "TI_FLEX_EXPIRY_BOOST=2026-10-29\n") }
			}
			b.editState(t, func(seen map[string]bool, sent map[string]time.Time) {
				if !seen[channelKey(issuesChannel, key)] {
					t.Fatal("the bench kept no GitHub delivery")
				}
				delete(seen, channelKey(heldCloseChannel, key))
				delete(sent, channelKey("observed", key))
			})
			recur()
			out, err := b.fireErr(t, 2)
			if err == nil || !strings.Contains(err.Error(), heldCloseFailure) {
				t.Fatalf("recurrence error = %v, want the held close named; log %q", err, out)
			}
			b.want(t, "recurrence", title, false)
			if !keeps(t, b.state, key) {
				t.Fatal("the kept close's GitHub record was dropped")
			}
		})
	}
}
