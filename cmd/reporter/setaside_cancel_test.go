package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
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

// cancelDesk stands for Pushover on the bench: it numbers each page's
// receipt, records in order every page and every cancel with the receipt it
// names, and refuses or leaves the cancels unanswered at will.
type cancelDesk struct {
	next       http.RoundTripper
	mu         sync.Mutex
	cancels    int
	pushes     int
	log        []string
	refuse     bool
	unanswered bool
	// onPage, when set, runs as each page on ntfy or Pushover passes the
	// desk, before it is sent on.
	onPage func()
}

func (c *cancelDesk) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "ntfy.private.test" || req.URL.Host == "api.pushover.net" && !strings.HasSuffix(req.URL.Path, "/cancel.json") {
		c.mu.Lock()
		onPage := c.onPage
		c.mu.Unlock()
		if onPage != nil {
			onPage()
		}
	}
	if req.URL.Host != "api.pushover.net" {
		return c.next.RoundTrip(req)
	}
	if !strings.HasSuffix(req.URL.Path, "/cancel.json") {
		resp, err := c.next.RoundTrip(req)
		if err != nil {
			return resp, err
		}
		c.mu.Lock()
		c.pushes++
		receipt := fmt.Sprintf("r%d", c.pushes)
		c.log = append(c.log, "page "+receipt)
		c.mu.Unlock()
		resp.Body = io.NopCloser(strings.NewReader(`{"status":1,"request":"q","receipt":"` + receipt + `"}`))
		return resp, nil
	}
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancels++
	c.log = append(c.log, "cancel "+path.Base(path.Dir(req.URL.Path)))
	if c.unanswered {
		return nil, errors.New("synthetic: no answer")
	}
	status := http.StatusOK
	if c.refuse {
		status = http.StatusInternalServerError
	}
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(`{"status":1}`)), Header: http.Header{}, Request: req}, nil
}

// events is the desk's record so far, in order.
func (c *cancelDesk) events() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.log)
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

// asideReceiptIDs are the Pushover receipts, sorted, the state file keeps
// for the records set-aside page.
func (lb *labelBench) asideReceiptIDs() []string {
	lb.t.Helper()
	var ids []string
	for _, k := range lb.state().Keys {
		ch, key, _ := strings.Cut(k, "|")
		if rest, ok := strings.CutPrefix(ch, "receipt:pushover:"); ok && strings.Contains(key, issuesChannel) {
			id, _, _ := strings.Cut(rest, ":")
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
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

// withinTheReceiptsLife is a firing a minute or more after fire(4), when
// the first set-aside page's receipt (sent at fire(3)) and its cancel request
// are still kept: a receipt past its emergency's life is dropped at the start
// of every firing.
func withinTheReceiptsLife(minutes int) time.Time {
	return t0.Add(4*defaultRepeatInterval + time.Duration(minutes)*time.Minute)
}

func TestACountRefusedAgainWhileTheCancelIsPendingPagesOnNtfyAndPushover(t *testing.T) {
	lb, desk := newCancelBench(t)
	posted := refuseOnce(t, lb)
	first := lb.asideReceiptIDs()
	lb.setCount(posted)
	desk.set(true, false)
	if err := lb.fire(4); err == nil {
		t.Fatal("want the firing whose cancel failed to fail")
	}
	lb.setCount(-1)
	if got := lb.asideReceiptIDs(); !slices.Equal(got, first) {
		t.Fatalf("before the second refused count: receipts %v kept, want the first incident's %v with its cancel pending", got, first)
	}
	if err := lb.fireAt(withinTheReceiptsLife(1)); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 2 || gotPushover != 2 {
		t.Fatalf("second refused count, cancel pending: %d set-aside pages on ntfy and %d on Pushover, want 2 each: the ended incident withheld a page", got, gotPushover)
	}
	both := lb.asideReceiptIDs()
	second := slices.DeleteFunc(slices.Clone(both), func(id string) bool { return slices.Contains(first, id) })
	if len(second) != 1 {
		t.Fatalf("after the second refused count: receipts %v kept, want the first incident's %v and the new page's", both, first)
	}
	// The desk answers again; the retried cancel stops only the ended
	// incident's emergency, never the new page's.
	desk.set(false, false)
	from := len(desk.events())
	_ = lb.fireAt(withinTheReceiptsLife(2))
	retried := desk.events()[from:]
	if slices.Contains(retried, "cancel "+second[0]) {
		t.Fatalf("the retried cancel cancelled the new incident's emergency %s (retry %v)", second[0], retried)
	}
	if !slices.Contains(retried, "cancel "+first[0]) {
		t.Fatalf("the retried cancel never reached the ended incident's emergency %s (retry %v)", first[0], retried)
	}
	if got := lb.asideReceiptIDs(); !slices.Equal(got, second) {
		t.Fatalf("after the retried cancel: receipts %v kept, want only the new incident's %v", got, second)
	}
}

func TestACountRefusedAgainAfterAnEndWithPushoverSetAsidePagesOnNtfyAndPushover(t *testing.T) {
	lb, desk := newCancelBench(t)
	posted := refuseOnce(t, lb)
	first := lb.asideReceiptIDs()
	lb.setCount(posted)
	lb.env["TI_PUSHOVER_APP_TOKEN"] = ""
	if err := lb.fire(4); err == nil {
		t.Fatal("want the firing with Pushover set aside to fail")
	}
	if got := lb.asideReceiptIDs(); !slices.Equal(got, first) {
		t.Fatalf("ended with Pushover set aside: receipts %v kept, want %v to cancel when it returns", got, first)
	}
	// The receipt is kept with its cancel request, so the emergency is
	// cancelled once Pushover is back (alerts-and-dashboard.md, "repeat
	// counts in the state file are refused").
	var receipt string
	for _, k := range lb.state().Keys {
		if ch, key, _ := strings.Cut(k, "|"); strings.HasPrefix(ch, "receipt:pushover:"+first[0]+":") && strings.Contains(key, issuesChannel) {
			receipt = k
		}
	}
	if !slices.Contains(lb.state().Keys, "cancel:"+receipt) {
		t.Fatalf("ended with Pushover set aside: no cancel request kept with the receipt %q (keys %v)", receipt, lb.state().Keys)
	}
	lb.env["TI_PUSHOVER_APP_TOKEN"] = "synthetic"
	lb.setCount(-1)
	from := len(desk.events())
	if err := lb.fireAt(withinTheReceiptsLife(1)); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 2 || gotPushover != 2 {
		t.Fatalf("second refused count after Pushover was set aside: %d set-aside pages on ntfy and %d on Pushover, want 2 each: the ended incident withheld a page", got, gotPushover)
	}
	both := lb.asideReceiptIDs()
	second := slices.DeleteFunc(slices.Clone(both), func(id string) bool { return slices.Contains(first, id) })
	if len(second) != 1 {
		t.Fatalf("after the second refused count: receipts %v kept, want the new page's beside the ended %v", both, first)
	}
	got := desk.events()[from:]
	if !slices.Contains(got, "cancel "+first[0]) {
		t.Fatalf("Pushover back: the ended incident's emergency %s was not cancelled (desk %v)", first[0], got)
	}
	if slices.Contains(got, "cancel "+second[0]) {
		t.Fatalf("Pushover back: the new incident's emergency %s was cancelled (desk %v)", second[0], got)
	}
	if got := lb.asideReceiptIDs(); !slices.Equal(got, second) {
		t.Fatalf("after the cancel: receipts %v kept, want only the new incident's %v", got, second)
	}
}

// A set-aside page sent under one label is cancelled when the count is
// corrected under the other: the incident ends under every label its page
// can have carried, and each label's receipts are cancelled
// (alerts-and-dashboard.md, "repeat counts in the state file are refused").
func TestACorrectedCountUnderTheOtherLabelCancelsTheSetAsideEmergency(t *testing.T) {
	for name, pagedRefused := range map[string]bool{
		"paged under the instance label, corrected under the journal's account": true,
		"paged under the journal's account, corrected under the instance label": false,
	} {
		t.Run(name, func(t *testing.T) {
			lb, desk := newCancelBench(t)
			posted := lb.warmUp()
			lb.setCount(-1)
			lb.refuse = pagedRefused
			if err := lb.fire(3); err == nil {
				t.Fatal("want the firing under the refused count to fail")
			}
			if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 1 || gotPushover != 1 {
				t.Fatalf("refused count: %d set-aside pages on ntfy and %d on Pushover, want 1 each", got, gotPushover)
			}
			first := lb.asideReceiptIDs()
			if len(first) != 1 {
				t.Fatalf("refused count: receipts %v kept, want 1", first)
			}
			label := "joint"
			if pagedRefused {
				label = "boost"
			}
			if !slices.ContainsFunc(lb.state().Keys, func(k string) bool {
				return strings.HasPrefix(k, channelKey("ntfy", "channel-refused:"+label+":"+issuesChannel))
			}) {
				t.Fatalf("refused count: the set-aside page did not go out under %q (keys %v)", label, lb.state().Keys)
			}
			lb.setCount(posted)
			lb.refuse = !pagedRefused
			from := len(desk.events())
			err := lb.fire(4)
			if !pagedRefused && err == nil {
				t.Fatal("want the firing under the refused journal to fail")
			}
			if pagedRefused && err != nil {
				t.Fatalf("firing after the count was corrected: %v", err)
			}
			if got := desk.events()[from:]; !slices.Contains(got, "cancel "+first[0]) {
				t.Fatalf("the corrected count under the other label did not cancel the emergency %s (desk %v)", first[0], got)
			}
			if got := lb.asideReceipts(); got != 0 {
				t.Fatalf("after the cancel: %d set-aside receipts kept, want 0", got)
			}
		})
	}
}

// The end drops every paging channel's record of the set-aside page,
// including the paging policy's observed and escalation times, so the next
// refused count's page starts its escalation afresh (ADR 0019, "Alerting":
// once per incident).
func TestTheSetAsideEndDropsTheObservedAndEscalationRecords(t *testing.T) {
	lb, _ := newCancelBench(t)
	posted := refuseOnce(t, lb)
	d := lb.state()
	var aside []string
	for _, k := range d.Keys {
		if ch, key, _ := strings.Cut(k, "|"); ch == "ntfy" && strings.Contains(key, issuesChannel) {
			aside = append(aside, key)
		}
	}
	if len(aside) != 1 {
		t.Fatalf("refused count: set-aside keys %v, want 1", aside)
	}
	at := t0.Add(3 * defaultRepeatInterval)
	seeded := []string{channelKey("observed", aside[0]), channelKey("escalation", aside[0])}
	for _, k := range seeded {
		d.Sent[k] = at
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lb.path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// Control: with the count still refused the incident is not over, so a
	// firing keeps both records.
	if err := lb.fire(4); err == nil {
		t.Fatal("want the firing under the still-refused count to fail")
	}
	for _, k := range seeded {
		if _, kept := lb.state().Sent[k]; !kept {
			t.Fatalf("a firing under the still-refused count dropped %q", k)
		}
	}
	lb.setCount(posted)
	if err := lb.fire(5); err != nil {
		t.Fatalf("firing after the count was corrected: %v", err)
	}
	for _, k := range seeded {
		if _, kept := lb.state().Sent[k]; kept {
			t.Fatalf("the set-aside end kept %q", k)
		}
	}
}

func TestTheSetAsideEmergencyIsCancelledAfterTheFiringsPages(t *testing.T) {
	lb, desk := newCancelBench(t)
	posted := refuseOnce(t, lb)
	from := len(desk.events())
	lb.setCount(posted)
	desk.set(false, true)
	_ = lb.fire(4)
	got := desk.events()[from:]
	cancel := slices.IndexFunc(got, func(e string) bool { return strings.HasPrefix(e, "cancel ") })
	page := slices.IndexFunc(got, func(e string) bool { return strings.HasPrefix(e, "page ") })
	if cancel < 0 || page < 0 || cancel < page || slices.ContainsFunc(got[cancel:], func(e string) bool { return strings.HasPrefix(e, "page ") }) {
		t.Fatalf("the corrected count's firing sent %v to Pushover, want its due page before the unanswered cancel", got)
	}
}

// pushoverPagesIn counts the pages among the desk events.
func pushoverPagesIn(events []string) int {
	n := 0
	for _, e := range events {
		if strings.HasPrefix(e, "page ") {
			n++
		}
	}
	return n
}

func TestAFailedSaveOfTheSetAsideEndStillPagesAndTheNextFiringEndsIt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a read-only state folder does not stop root, so the save cannot be made to fail this way")
	}
	lb, desk := newCancelBench(t)
	posted := refuseOnce(t, lb)
	first := lb.asideReceiptIDs()
	lb.setCount(posted)
	ntfy := len(lb.b.relay.to("ntfy.private.test"))
	dir := filepath.Dir(lb.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	from := len(desk.events())
	err := lb.fire(4)
	if err == nil || !strings.Contains(err.Error(), "write state") {
		t.Fatalf("a failed save of the end must fail the firing and name it, got %v", err)
	}
	if len(lb.b.relay.to("ntfy.private.test")) == ntfy {
		t.Fatal("a failed save of the end withheld the firing's due ntfy page")
	}
	if pushoverPagesIn(desk.events()[from:]) == 0 {
		t.Fatalf("a failed save of the end withheld the firing's due Pushover page (desk %v)", desk.events()[from:])
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The state file still holds the delivery records and the receipt as the
	// refused count left them; the next firing ends the incident from them
	// and cancels the old emergency.
	from = len(desk.events())
	if err := lb.fireAt(withinTheReceiptsLife(1)); err != nil {
		t.Fatalf("the firing after the failed save: %v", err)
	}
	if !slices.Contains(desk.events()[from:], "cancel "+first[0]) {
		t.Fatalf("the firing after the failed save did not cancel the ended incident's emergency %s (desk %v)", first[0], desk.events()[from:])
	}
	if got := lb.asideReceipts(); got != 0 {
		t.Fatalf("after the firing that followed the failed save: %d set-aside receipts kept, want 0", got)
	}
	lb.setCount(-1)
	if err := lb.fireAt(withinTheReceiptsLife(2)); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 2 || gotPushover != 2 {
		t.Fatalf("second refused count after a failed save of the end: %d set-aside pages on ntfy and %d on Pushover, want 2 each: the end was lost", got, gotPushover)
	}
}

func TestAFiringStoppedAfterTheSavedSetAsideEndLeavesTheNextFiringToCancel(t *testing.T) {
	lb, desk := newCancelBench(t)
	posted := refuseOnce(t, lb)
	first := lb.asideReceiptIDs()
	lb.setCount(posted)
	// The state file as the corrected count's firing leaves it when its first
	// page on any paging channel goes out: a firing stopped there leaves this
	// copy behind.
	var stopped []byte
	desk.onPage = func() {
		if stopped != nil {
			return
		}
		raw, err := os.ReadFile(lb.path)
		if err != nil {
			t.Errorf("copy the state at the first page: %v", err)
			return
		}
		stopped = raw
	}
	desk.set(false, true)
	_ = lb.fire(4)
	desk.onPage = nil
	if stopped == nil {
		t.Fatal("the corrected count's firing sent no page")
	}
	if err := os.WriteFile(lb.path, stopped, 0o600); err != nil {
		t.Fatal(err)
	}
	d := lb.state()
	var receipt, aside string
	for _, k := range d.Keys {
		if ch, key, _ := strings.Cut(k, "|"); strings.HasPrefix(ch, "receipt:pushover:"+first[0]) && strings.Contains(key, issuesChannel) {
			receipt, aside = k, key
		}
	}
	if receipt == "" {
		t.Fatalf("the state saved before the first page lost the ended incident's receipt %s (keys %v)", first[0], d.Keys)
	}
	if !slices.Contains(d.Keys, "cancel:"+receipt) {
		t.Fatalf("the state saved before the first page holds no cancel request of %s (keys %v)", receipt, d.Keys)
	}
	for _, k := range d.Keys {
		if ch, key, _ := strings.Cut(k, "|"); key == aside && ch != issuesChannel && !strings.HasPrefix(ch, "receipt:") && !strings.HasPrefix(ch, "cancel:") {
			t.Fatalf("the end was not saved before the first page: the delivery record %q is still on disk", k)
		}
	}
	// The next firing finds the count refused again: it pages on ntfy and
	// Pushover, and the kept cancel request stops only the ended incident's
	// emergency.
	desk.set(false, false)
	lb.setCount(-1)
	from := len(desk.events())
	if err := lb.fireAt(withinTheReceiptsLife(1)); err == nil {
		t.Fatal("want the firing under the second refused count to fail")
	}
	if got, gotPushover := lb.pages(), lb.pushoverPages(); got != 2 || gotPushover != 2 {
		t.Fatalf("second refused count after a stopped firing: %d set-aside pages on ntfy and %d on Pushover, want 2 each: the ended incident withheld a page", got, gotPushover)
	}
	both := lb.asideReceiptIDs()
	second := slices.DeleteFunc(slices.Clone(both), func(id string) bool { return slices.Contains(first, id) })
	if len(second) != 1 {
		t.Fatalf("after the second refused count: receipts %v kept, want the new page's beside the ended %v", both, first)
	}
	got := desk.events()[from:]
	if !slices.Contains(got, "cancel "+first[0]) {
		t.Fatalf("the next firing did not cancel the ended incident's emergency %s (desk %v)", first[0], got)
	}
	if slices.Contains(got, "cancel "+second[0]) {
		t.Fatalf("the next firing cancelled the new incident's emergency %s (desk %v)", second[0], got)
	}
	if got := lb.asideReceiptIDs(); !slices.Equal(got, second) {
		t.Fatalf("after the cancel: receipts %v kept, want only the new incident's %v", got, second)
	}
}
