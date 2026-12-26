package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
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
		lb.mu.Unlock()
	}
	return lb.through.RoundTrip(req)
}

func (lb *labelBench) fire(n int) error {
	at := t0.Add(time.Duration(n) * defaultRepeatInterval)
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
