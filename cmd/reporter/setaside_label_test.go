package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The records set-aside page is labelled with the journal's account when the
// journal reads, and with the -account instance when it does not. A
// corrected tracker count ends the incident whichever label the page went
// out under, so the next refused count pages again (ADR 0019, "Alerting":
// once per incident, a page is never withheld; alerts-and-dashboard.md,
// "What can go wrong").

// labelBench fires the reporter with the instance named, a journal that can
// be refused at will, and the tracker's count set by hand between firings.
type labelBench struct {
	t       *testing.T
	b       *asideBench
	path    string
	args    []string
	refuse  bool
	mu      sync.Mutex
	paths   []string
	env     map[string]string
	through http.RoundTripper
	// noCancel makes every Pushover cancel go unanswered.
	noCancel bool
	// onCancel, when set, is called as each Pushover cancel is sent.
	onCancel func()
}

func newLabelBench(t *testing.T, channels string) *labelBench {
	t.Helper()
	b, dir := newAsideBench(t), t.TempDir()
	lb := &labelBench{t: t, b: b, path: filepath.Join(dir, "boost.reporter.json"), env: b.settings(false)}
	lb.args = []string{"-journal", writeJournal(t, dir), "-account", "boost", "-state", lb.path, "-channel", channels}
	was := openJournal
	t.Cleanup(func() { openJournal = was })
	openJournal = func(path string) (io.ReadCloser, error) {
		if lb.refuse {
			return nil, errors.New("synthetic read fault")
		}
		return was(path)
	}
	lb.through = b
	return lb
}

// RoundTrip records the path of every Pushover request, so a cancel is seen.
func (lb *labelBench) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.pushover.net" {
		lb.mu.Lock()
		lb.paths = append(lb.paths, req.URL.Path)
		noCancel, onCancel := lb.noCancel, lb.onCancel
		lb.mu.Unlock()
		if onCancel != nil && strings.HasSuffix(req.URL.Path, "/cancel.json") {
			onCancel()
		}
		if noCancel && strings.HasSuffix(req.URL.Path, "/cancel.json") {
			return nil, errors.New("synthetic: the cancel got no answer")
		}
	}
	return lb.through.RoundTrip(req)
}

func (lb *labelBench) fire(n int) error { return lb.fireAfter(n, 0) }

// fireAfter fires late by extra, so a firing can fall within the life of an
// emergency opened two firings before.
func (lb *labelBench) fireAfter(n int, extra time.Duration) error {
	at := t0.Add(time.Duration(n)*defaultRepeatInterval + extra)
	return run(lb.args, env(lb.env), func() time.Time { return at }, io.Discard, &http.Client{Transport: lb})
}

func (lb *labelBench) state() delivered {
	lb.t.Helper()
	raw, err := os.ReadFile(lb.path)
	if err != nil {
		lb.t.Fatal(err)
	}
	var d delivered
	if err := json.Unmarshal(raw, &d); err != nil {
		lb.t.Fatal(err)
	}
	return d
}

// setCount edits the Halted alert's tracker count as a checked copy would.
func (lb *labelBench) setCount(count int) {
	lb.t.Helper()
	d := lb.state()
	i := slices.IndexFunc(d.Keys, func(k string) bool { return strings.HasPrefix(k, channelKey(issuesChannel, "engine-state:")) })
	if i < 0 {
		lb.t.Fatal("the Halted alert's tracker record is missing")
	}
	d.Repeats[d.Keys[i]] = count
	raw, err := json.Marshal(d)
	if err != nil {
		lb.t.Fatal(err)
	}
	if err := os.WriteFile(lb.path, raw, 0o600); err != nil {
		lb.t.Fatal(err)
	}
}

// pushoverPages counts the set-aside pages sent on Pushover.
func (lb *labelBench) pushoverPages() int {
	n := 0
	for _, m := range lb.b.relay.to("api.pushover.net") {
		if strings.Contains(m, url.QueryEscape("the reporter cannot deliver to "+issuesChannel)) {
			n++
		}
	}
	return n
}

func (lb *labelBench) pages() int {
	n := 0
	for _, m := range lb.b.relay.to("ntfy.private.test") {
		if strings.Contains(m, "the reporter cannot deliver to "+issuesChannel) {
			n++
		}
	}
	return n
}

// warmUp fires three times with a readable journal, so the Halted alert's
// tracker record exists, and returns its comment count.
func (lb *labelBench) warmUp() int {
	lb.t.Helper()
	for n := 0; n <= 2; n++ {
		if err := lb.fire(n); err != nil {
			lb.t.Fatalf("firing %d: %v", n, err)
		}
	}
	return len(lb.b.issues("engine halted")[0].comments)
}

func TestASetAsidePageUnderTheInstanceLabelEndsWhenCorrectedUnderTheJournalsAccount(t *testing.T) {
	lb := newLabelBench(t, "ntfy,"+issuesChannel)
	posted := lb.warmUp()
	lb.setCount(-1)
	lb.refuse = true
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	if got := lb.pages(); got != 1 {
		t.Fatalf("first refused count, journal refused: %d set-aside pages, want 1", got)
	}
	lb.setCount(posted)
	lb.refuse = false
	if err := lb.fire(4); err != nil {
		t.Fatalf("firing after the count was corrected: %v", err)
	}
	lb.setCount(-1)
	lb.refuse = true
	if err := lb.fire(5); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got := lb.pages(); got != 2 {
		t.Fatalf("second refused count, journal refused: %d set-aside pages, want 2: the corrected first incident withheld the page", got)
	}
}

func TestASetAsidePageUnderTheJournalsAccountEndsWhenCorrectedUnderTheInstanceLabel(t *testing.T) {
	lb := newLabelBench(t, "ntfy,"+issuesChannel)
	posted := lb.warmUp()
	lb.setCount(-1)
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	if got := lb.pages(); got != 1 {
		t.Fatalf("first refused count, journal read: %d set-aside pages, want 1", got)
	}
	lb.setCount(posted)
	lb.refuse = true
	if err := lb.fire(4); err == nil {
		t.Fatal("want the firing under the refused journal to fail")
	}
	lb.setCount(-1)
	lb.refuse = false
	if err := lb.fire(5); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got := lb.pages(); got != 2 {
		t.Fatalf("second refused count, journal read: %d set-aside pages, want 2: the corrected first incident withheld the page", got)
	}
}

// A corrected count cancels the set-aside page's Pushover emergency, so the
// phone stops ringing for an incident that is over, and its receipt is not
// dropped uncancelled (alerts-and-dashboard.md, "Paging invariant").
func TestACorrectedTrackerCountCancelsTheSetAsideEmergency(t *testing.T) {
	lb := newLabelBench(t, "ntfy,pushover,"+issuesChannel)
	lb.env["TI_PUSHOVER_APP_TOKEN"], lb.env["TI_PUSHOVER_USER_KEY"] = "synthetic", "synthetic"
	posted := lb.warmUp()
	lb.setCount(-1)
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	receipt := func() bool {
		return slices.ContainsFunc(lb.state().Keys, func(k string) bool {
			ch, key, _ := strings.Cut(k, "|")
			return strings.HasPrefix(ch, "receipt:pushover:") && strings.HasPrefix(key, "channel-refused:")
		})
	}
	if !receipt() {
		t.Fatal("the set-aside page opened no Pushover emergency to cancel")
	}
	lb.mu.Lock()
	lb.paths = nil
	lb.mu.Unlock()
	lb.setCount(posted)
	if err := lb.fire(4); err != nil {
		t.Fatalf("firing after the count was corrected: %v", err)
	}
	lb.mu.Lock()
	cancelled := slices.Contains(lb.paths, "/1/receipts/r/cancel.json")
	lb.mu.Unlock()
	if !cancelled {
		t.Fatalf("pushover requests %v: the corrected count left the set-aside emergency ringing", lb.paths)
	}
	if receipt() {
		t.Fatal("the set-aside emergency's receipt is still kept after its cancel")
	}
}

// withPushover adds Pushover to the bench's channels.
func (lb *labelBench) withPushover() {
	lb.env["TI_PUSHOVER_APP_TOKEN"], lb.env["TI_PUSHOVER_USER_KEY"] = "synthetic", "synthetic"
}

// sentPaths are the Pushover request paths since the last call.
func (lb *labelBench) sentPaths() []string {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	paths := lb.paths
	lb.paths = nil
	return paths
}

// asideReceipt is whether the set-aside page's Pushover receipt, and if
// pending, its cancel request, is kept in the state file.
func (lb *labelBench) asideReceipt(pending bool) bool {
	return slices.ContainsFunc(lb.state().Keys, func(k string) bool {
		ch, key, _ := strings.Cut(k, "|")
		if pending {
			receipt, isCancel := strings.CutPrefix(ch, "cancel:")
			if !isCancel {
				return false
			}
			ch = receipt
		}
		return strings.HasPrefix(ch, "receipt:pushover:") && strings.HasPrefix(key, "channel-refused:")
	})
}

// The set-aside emergency is cancelled after the firing's incident pages are
// delivered, so a cancel with no answer neither delays a page nor stops
// Pushover before the page is tried (ADR 0019, "Alerting": one channel's
// fault must not silence another; alerts-and-dashboard.md, "Where alerts
// go").
func TestAnUnansweredSetAsideCancelDoesNotStopTheFiringsIncidentPage(t *testing.T) {
	lb := newLabelBench(t, "ntfy,pushover,"+issuesChannel)
	lb.withPushover()
	posted := lb.warmUp()
	lb.setCount(-1)
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	if !lb.asideReceipt(false) {
		t.Fatal("the set-aside page opened no Pushover emergency to cancel")
	}
	lb.sentPaths()
	lb.setCount(posted)
	lb.refuse, lb.noCancel = true, true
	err := lb.fire(4)
	if err == nil {
		t.Fatal("want the firing with a refused journal and an unanswered cancel to fail")
	}
	if strings.Contains(err.Error(), "not tried") {
		t.Fatalf("an unanswered cancel stopped Pushover before the incident page was tried: %v", err)
	}
	paths := lb.sentPaths()
	if i := slices.Index(paths, "/1/messages.json"); i < 0 || i > slices.Index(paths, "/1/receipts/r/cancel.json") {
		t.Fatalf("pushover requests %v: want the refused journal's page, then the set-aside cancel", paths)
	}
}

// A cancel that fails is reported, and its receipt and cancel request are
// kept and retried at the next firing, whose label may differ from the
// page's; the next refused count still pages (alerts-and-dashboard.md,
// "Paging invariant"; ADR 0019, "Alerting": once per incident, a page is
// never withheld).
func TestAFailedSetAsideCancelIsReportedKeptAndRetriedUnderTheOtherLabel(t *testing.T) {
	lb := newLabelBench(t, "ntfy,pushover,"+issuesChannel)
	lb.withPushover()
	posted := lb.warmUp()
	lb.setCount(-1)
	lb.refuse = true
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count and journal to fail")
	}
	if !lb.asideReceipt(false) {
		t.Fatal("the set-aside page under the instance label opened no Pushover emergency to cancel")
	}
	lb.sentPaths()
	lb.setCount(posted)
	lb.refuse, lb.noCancel = false, true
	err := lb.fireAfter(3, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "pushover: cancel the page of channel-refused:boost:") {
		t.Fatalf("firing with the cancel unanswered: %v, want the failed cancel reported", err)
	}
	if !lb.asideReceipt(false) || !lb.asideReceipt(true) {
		t.Fatal("the failed cancel dropped the set-aside emergency's receipt or its cancel request")
	}
	lb.sentPaths()
	lb.noCancel = false
	if err := lb.fireAfter(3, 2*time.Minute); err != nil {
		t.Fatalf("firing with the cancel answered: %v", err)
	}
	if paths := lb.sentPaths(); !slices.Contains(paths, "/1/receipts/r/cancel.json") {
		t.Fatalf("pushover requests %v: the failed cancel was not retried", paths)
	}
	if lb.asideReceipt(false) {
		t.Fatal("the set-aside emergency's receipt is still kept after its retried cancel")
	}
	lb.setCount(-1)
	if err := lb.fire(4); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got := lb.pages(); got != 2 {
		t.Fatalf("second refused count: %d set-aside pages, want 2: the failed cancel withheld the page", got)
	}
}

// The set-aside emergency is cancelled only after every page of the firing
// has been tried, the later steps' pages too (the host clock's page here), so
// a cancel with no answer never leaves one of them not tried on Pushover
// (ADR 0019, "Alerting": one channel's fault must not silence another;
// alerts-and-dashboard.md, "Where alerts go").
func TestAnUnansweredSetAsideCancelDoesNotStopALaterStepsPage(t *testing.T) {
	withTestHost(t)
	lb := newLabelBench(t, "ntfy,pushover,"+issuesChannel)
	lb.withPushover()
	posted := lb.warmUp()
	check := newStandInCheck(t)
	lb.args = append(lb.args, "-clock-check", check.path())
	check.fail(clockFailure)
	lb.setCount(-1)
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	if !lb.asideReceipt(false) {
		t.Fatal("the set-aside page opened no Pushover emergency to cancel")
	}
	lb.setCount(posted)
	lb.noCancel = true
	if err := lb.fireAfter(3, time.Minute); err == nil {
		t.Fatal("want the firing with an unanswered cancel to fail")
	}
	clockPages := func() int {
		n := 0
		for _, m := range lb.b.relay.to("api.pushover.net") {
			if strings.Contains(m, "clock+failed+its+check") {
				n++
			}
		}
		return n
	}
	if got := clockPages(); got != 0 {
		t.Fatalf("%d clock pages after one failed clock check, want 0", got)
	}
	lb.sentPaths()
	err := lb.fireAfter(3, time.Minute+clockCheckFresh)
	if err == nil {
		t.Fatal("want the firing with the clock failed and an unanswered cancel to fail")
	}
	if strings.Contains(err.Error(), "not tried") {
		t.Fatalf("an unanswered cancel stopped Pushover before the clock's page was tried: %v", err)
	}
	if got := clockPages(); got != 1 {
		t.Fatalf("pushover requests %v: %d clock pages on Pushover, want 1: the unanswered cancel stopped it", lb.sentPaths(), got)
	}
	if paths := lb.sentPaths(); !slices.Contains(paths, "/1/receipts/r/cancel.json") {
		t.Fatalf("pushover requests %v: the kept cancel was not retried", paths)
	}
	if !lb.asideReceipt(true) {
		t.Fatal("the unanswered cancel dropped its cancel request")
	}
}

// A pending cancel of the ended incident's emergency holds back no channel's
// page of the next incident: the count refused again while the cancel is
// still unanswered pages on Pushover as on ntfy (ADR 0019, "Alerting": once
// per incident, a page is never withheld; alerts-and-dashboard.md, "Paging
// invariant").
func TestAnUnansweredSetAsideCancelDoesNotWithholdTheNextIncidentsPushoverPage(t *testing.T) {
	lb := newLabelBench(t, "ntfy,pushover,"+issuesChannel)
	lb.withPushover()
	posted := lb.warmUp()
	lb.setCount(-1)
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	if got := lb.pushoverPages(); got != 1 {
		t.Fatalf("first refused count: %d set-aside pages on Pushover, want 1", got)
	}
	lb.setCount(posted)
	lb.noCancel = true
	if err := lb.fireAfter(3, time.Minute); err == nil {
		t.Fatal("want the firing with the cancel unanswered to fail")
	}
	if !lb.asideReceipt(true) {
		t.Fatal("the unanswered cancel dropped its cancel request")
	}
	lb.setCount(-1)
	if err := lb.fireAfter(3, 2*time.Minute); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got := lb.pages(); got != 2 {
		t.Fatalf("second refused count: %d set-aside pages on ntfy, want 2", got)
	}
	if got := lb.pushoverPages(); got != 2 {
		t.Fatalf("second refused count: %d set-aside pages on Pushover, want 2: the pending cancel withheld the page", got)
	}
}

// The end of the set-aside incident is saved before the firing's later
// steps, so a firing stopped before its end (systemd stops one at its
// TimeoutStartSec, or the host restarts) still lets the next refused count
// page; only the emergency's cancel waits for the end of the firing (ADR
// 0019, "Alerting": once per incident, a page is never withheld;
// alerts-and-dashboard.md, "Paging invariant").
func TestAFiringStoppedBeforeTheSetAsideCancelStillEndsTheIncident(t *testing.T) {
	lb := newLabelBench(t, "ntfy,pushover,"+issuesChannel)
	lb.withPushover()
	posted := lb.warmUp()
	lb.setCount(-1)
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	lb.setCount(posted)
	// The state on disk when the cancel is sent is what a firing stopped
	// there leaves behind.
	var stopped []byte
	lb.onCancel = func() {
		raw, err := os.ReadFile(lb.path)
		if err != nil {
			t.Error(err)
			return
		}
		stopped = raw
	}
	if err := lb.fireAfter(3, time.Minute); err != nil {
		t.Fatalf("firing after the count was corrected: %v", err)
	}
	lb.onCancel = nil
	if stopped == nil {
		t.Fatal("the corrected count sent no cancel of the set-aside emergency")
	}
	if err := os.WriteFile(lb.path, stopped, 0o600); err != nil {
		t.Fatal(err)
	}
	if !lb.asideReceipt(true) {
		t.Fatal("the firing stopped before its cancel kept no cancel request for the set-aside emergency")
	}
	lb.setCount(-1)
	if err := lb.fireAfter(3, 2*time.Minute); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got := lb.pages(); got != 2 {
		t.Fatalf("second refused count after a stopped firing: %d set-aside pages on ntfy, want 2: the end of the incident was not saved", got)
	}
	if got := lb.pushoverPages(); got != 2 {
		t.Fatalf("second refused count after a stopped firing: %d set-aside pages on Pushover, want 2", got)
	}
}
