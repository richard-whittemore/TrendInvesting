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
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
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
	t      *testing.T
	b      *asideBench
	path   string
	args   []string
	refuse bool
	env    map[string]string
	// rt, when set, stands between the reporter and the bench.
	rt http.RoundTripper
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
	return lb
}

func (lb *labelBench) fire(n int) error {
	return lb.fireAt(t0.Add(time.Duration(n) * defaultRepeatInterval))
}

func (lb *labelBench) fireAt(at time.Time) error {
	var rt http.RoundTripper = lb.b
	if lb.rt != nil {
		rt = lb.rt
	}
	return run(lb.args, env(lb.env), func() time.Time { return at }, io.Discard, &http.Client{Transport: rt})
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

// The records set-aside page ended under the other label pages again on
// Pushover as well as on ntfy at the next refused count: dropping every
// channel's delivery record withholds no channel's page (ADR 0019,
// "Alerting": once per incident, a page is never withheld).
func TestASetAsidePageEndedUnderTheOtherLabelPagesAgainOnPushoverAndNtfy(t *testing.T) {
	lb := newLabelBench(t, "ntfy,pushover,"+issuesChannel)
	lb.env["TI_PUSHOVER_APP_TOKEN"], lb.env["TI_PUSHOVER_USER_KEY"] = "synthetic", "synthetic"
	posted := lb.warmUp()
	lb.setCount(-1)
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 1 || gotPushover != 1 {
		t.Fatalf("first refused count, journal read: %d set-aside pages on ntfy and %d on Pushover, want 1 each", got, gotPushover)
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
		t.Fatalf("second refused count: %d set-aside pages on ntfy, want 2: the corrected first incident withheld the page", got)
	}
	if got := lb.pushoverPages(); got != 2 {
		t.Fatalf("second refused count: %d set-aside pages on Pushover, want 2: the corrected first incident withheld the page", got)
	}
}

// Only the records set-aside page for this refusal ends under every label: a
// set-aside page for another reason, such as missing secrets, keeps its
// delivery records, so it is not paged again while its incident lasts (ADR
// 0019, "Alerting": once per incident; alerts-and-dashboard.md, "What can go
// wrong").
func TestRecordsAsideKeysLeaveOtherSetAsidePagesAlone(t *testing.T) {
	recordsErr := errors.New("its records in the state file are refused")
	otherErr := errors.New("the secrets file names no token for the GitHub issue tracker")
	keyFor := func(label string, err error) string {
		return report.ChannelRecordsRefusedAlert(label, issuesChannel, err, time.Time{}).Key
	}
	instance, account := keyFor("boost", recordsErr), keyFor("DU0000001", recordsErr)
	other := report.ChannelRefusedAlert("boost", issuesChannel, otherErr, time.Time{}).Key
	otherChannel := report.ChannelRecordsRefusedAlert("boost", "pushover", recordsErr, time.Time{}).Key
	seen := map[string]bool{channelKey("ntfy", instance): true, channelKey("ntfy", other): true, channelKey("ntfy", otherChannel): true}
	sent := map[string]time.Time{channelKey("pushover", account): t0, channelKey("pushover", other): t0}
	got := recordsAsideKeys(seen, sent, recordsErr)
	if want := []string{account, instance}; !slices.Equal(got, want) {
		t.Errorf("got %q, want only this refusal's pages %q", got, want)
	}
}
