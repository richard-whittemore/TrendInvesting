package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// A corrected tracker count ends the records set-aside incident and cancels
// the set-aside page's Pushover emergency. The paging channels' delivery
// records are dropped before any page of that firing; only the Pushover
// receipt and its cancel request are kept, so a cancel that fails is reported
// and retried at the next firing, and a count refused again meanwhile pages on
// ntfy and Pushover (ADR 0019, "Alerting": once per incident, a page is never
// withheld; alerts-and-dashboard.md, "repeat counts in the state file are
// refused").

// cancelDesk answers Pushover's receipt cancels for the bench, counting them,
// and refuses or leaves them unanswered at will.
type cancelDesk struct {
	next       http.RoundTripper
	mu         sync.Mutex
	cancels    int
	refuse     bool
	unanswered bool
}

func (c *cancelDesk) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.pushover.net" || !strings.HasSuffix(req.URL.Path, "/cancel.json") {
		return c.next.RoundTrip(req)
	}
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancels++
	if c.unanswered {
		return nil, errors.New("synthetic: no answer")
	}
	status := http.StatusOK
	if c.refuse {
		status = http.StatusInternalServerError
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(`{"status":1}`)), Header: http.Header{}, Request: req}, nil
}

func (c *cancelDesk) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancels
}

func (c *cancelDesk) set(refuse, unanswered bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refuse, c.unanswered = refuse, unanswered
}

// newCancelBench is a label bench paging on ntfy, Pushover and the tracker,
// whose Pushover cancels go to the desk it returns.
func newCancelBench(t *testing.T) (*labelBench, *cancelDesk) {
	t.Helper()
	lb := newLabelBench(t, "ntfy,pushover,"+issuesChannel)
	lb.env["TI_PUSHOVER_APP_TOKEN"], lb.env["TI_PUSHOVER_USER_KEY"] = "synthetic", "synthetic"
	desk := &cancelDesk{next: lb.b}
	lb.rt = desk
	return lb, desk
}

// asideReceipts counts the Pushover receipts the state file keeps for the
// records set-aside page.
func (lb *labelBench) asideReceipts() int {
	lb.t.Helper()
	n := 0
	for _, k := range lb.state().Keys {
		ch, key, _ := strings.Cut(k, "|")
		if strings.HasPrefix(ch, "receipt:pushover:") && strings.Contains(key, issuesChannel) {
			n++
		}
	}
	return n
}

// refuseOnce warms the bench up, refuses the tracker's count for one firing,
// which pages the set-aside on ntfy and Pushover, and returns the count to
// correct it with.
func refuseOnce(t *testing.T, lb *labelBench) int {
	t.Helper()
	posted := lb.warmUp()
	lb.setCount(-1)
	if err := lb.fire(3); err == nil {
		t.Fatal("want the firing under the refused count to fail")
	}
	if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 1 || gotPushover != 1 {
		t.Fatalf("first refused count: %d set-aside pages on ntfy and %d on Pushover, want 1 each", got, gotPushover)
	}
	if got := lb.asideReceipts(); got != 1 {
		t.Fatalf("first refused count: %d set-aside receipts kept, want 1", got)
	}
	return posted
}

func TestACorrectedCountCancelsTheSetAsidePagesPushoverEmergency(t *testing.T) {
	lb, desk := newCancelBench(t)
	posted := refuseOnce(t, lb)
	before := desk.count()
	lb.setCount(posted)
	if err := lb.fire(4); err != nil {
		t.Fatalf("firing after the count was corrected: %v", err)
	}
	if desk.count() == before {
		t.Fatal("the corrected count did not cancel the set-aside page's Pushover emergency")
	}
	if got := lb.asideReceipts(); got != 0 {
		t.Fatalf("after the cancel: %d set-aside receipts kept, want 0", got)
	}
}

func TestAFailedCancelOfTheSetAsideEmergencyIsReportedKeptAndRetried(t *testing.T) {
	for name, unanswered := range map[string]bool{"refused": false, "unanswered": true} {
		t.Run(name, func(t *testing.T) {
			lb, desk := newCancelBench(t)
			posted := refuseOnce(t, lb)
			lb.setCount(posted)
			desk.set(!unanswered, unanswered)
			before := desk.count()
			err := lb.fire(4)
			if err == nil || !strings.Contains(err.Error(), "pushover: cancel the page of") {
				t.Fatalf("a failed cancel must fail the firing and name it, got %v", err)
			}
			if desk.count() == before {
				t.Fatal("the corrected count did not try to cancel the emergency")
			}
			if got := lb.asideReceipts(); got != 1 {
				t.Fatalf("after the failed cancel: %d set-aside receipts kept, want 1 to retry", got)
			}
			desk.set(false, false)
			before = desk.count()
			// The retry comes within the emergency's life: after it, Pushover
			// has stopped it and the receipt is dropped with nothing to cancel.
			if err := lb.fireAt(t0.Add(4*defaultRepeatInterval + time.Minute)); err != nil {
				t.Fatalf("the retry firing: %v", err)
			}
			if desk.count() == before {
				t.Fatal("the next firing did not retry the cancel")
			}
			if got := lb.asideReceipts(); got != 0 {
				t.Fatalf("after the retried cancel: %d set-aside receipts kept, want 0", got)
			}
		})
	}
}

func TestACountRefusedAgainWhileTheCancelIsPendingPagesOnNtfyAndPushover(t *testing.T) {
	lb, desk := newCancelBench(t)
	posted := refuseOnce(t, lb)
	lb.setCount(posted)
	desk.set(true, false)
	if err := lb.fire(4); err == nil {
		t.Fatal("want the firing whose cancel failed to fail")
	}
	lb.setCount(-1)
	if err := lb.fire(5); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 2 || gotPushover != 2 {
		t.Fatalf("second refused count, cancel pending: %d set-aside pages on ntfy and %d on Pushover, want 2 each: the ended incident withheld a page", got, gotPushover)
	}
}

func TestACountRefusedAgainAfterAnEndWithPushoverSetAsidePagesOnNtfyAndPushover(t *testing.T) {
	lb, _ := newCancelBench(t)
	posted := refuseOnce(t, lb)
	lb.setCount(posted)
	lb.env["TI_PUSHOVER_APP_TOKEN"] = ""
	if err := lb.fire(4); err == nil {
		t.Fatal("want the firing with Pushover set aside to fail")
	}
	if got := lb.asideReceipts(); got != 1 {
		t.Fatalf("ended with Pushover set aside: %d set-aside receipts kept, want 1 to cancel when it returns", got)
	}
	lb.env["TI_PUSHOVER_APP_TOKEN"] = "synthetic"
	lb.setCount(-1)
	if err := lb.fire(5); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 2 || gotPushover != 2 {
		t.Fatalf("second refused count after Pushover was set aside: %d set-aside pages on ntfy and %d on Pushover, want 2 each: the ended incident withheld a page", got, gotPushover)
	}
}
