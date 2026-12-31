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
// firing loads must already let the phone page a new incident, which also
// opens its own issue (ADR 0019, "Alerting"; alerts-and-dashboard.md, "How
// an issue closes").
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
			b.fire(t, 2, false)
			if back {
				b.want(t, "next firing", readingTitle, false, true)
			} else {
				b.want(t, "next firing", readingTitle, false)
			}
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

// GitHub alone: a close the last save lost is no delivery of the alert's
// next incident, which opens its own issue (ADR 0019, "Alerting": once per
// incident; alerts-and-dashboard.md, "How an issue closes").
func TestAPendingCloseIsNoDeliveryOfTheNextIncident(t *testing.T) {
	for _, alert := range []string{"reading", "notice"} {
		t.Run(alert, func(t *testing.T) {
			var b *resolveBench
			title := readingTitle
			if alert == "reading" {
				b = newResolveBench(t, "")
				b.startReader(t)
				b.fire(t, 0, false)
				b.want(t, "first incident", title, true)
				b.reading(t)
			} else {
				title = noticeTitle
				b = noticeBench(t)
			}
			restore := b.loseSavesAfterClose(t)
			b.fire(t, 1, true)
			restore()
			b.want(t, "lost final save", title, false)
			if alert == "reading" {
				if err := os.Remove(b.ledger + ".status.json"); err != nil {
					t.Fatal(err)
				}
			} else {
				b.channels("," + issuesChannel)
			}
			b.fire(t, 2, false)
			b.want(t, "next incident", title, false, true)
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
