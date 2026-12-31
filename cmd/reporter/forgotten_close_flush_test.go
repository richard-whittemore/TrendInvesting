package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A forgotten issue (history, restored-log, incomplete-read or
// unreadable-record) closes only at the end of the firing, after every
// delivery attempt, and only once the state folder has been flushed to disk:
// a save whose folder flush failed has already replaced the state file, so a
// later firing loads its pending close with no flushed save behind it
// (alerts-and-dashboard.md, "How an issue closes"; ADR 0019, "Alerting": a
// page is never withheld or delayed because a save failed).

// flushSpy stands in for the reporter's flush to disk. It logs, in one
// order with the pages and the closes, each flush of a file ("file") and of
// the state folder ("dir"). While failDirs is set every folder flush fails;
// while failGate is set only a flush of the folder alone does. Every save
// flushes its file before the folder, so a "dir" right after a "file" is a
// save's own flush, and any other "dir" is a flush of the folder alone, the
// pre-close gate's (no test here has a present-zero start time, the other
// flush of the folder alone).
type flushSpy struct {
	mu                 sync.Mutex
	dir                string
	failDirs, failGate bool
	events             []string
}

func (s *flushSpy) install(t *testing.T) {
	t.Helper()
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if f.Name() == s.dir {
			if s.dirFails() {
				return errors.New("folder flush: input/output error")
			}
			return nil
		}
		s.log("file")
		return nil
	}
}

// dirFails logs a folder flush and reports whether it is to fail.
func (s *flushSpy) dirFails() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	alone := len(s.events) == 0 || s.events[len(s.events)-1] != "file"
	s.events = append(s.events, "dir")
	return s.failDirs || s.failGate && alone
}

func (s *flushSpy) log(e string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *flushSpy) setFailing(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failDirs = fail
}

func (s *flushSpy) setGateFailing(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failGate = fail
}

// take returns the events logged since the last take, and clears them.
func (s *flushSpy) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.events
	s.events = nil
	return out
}

// gateFlushes are the indexes in events of the folder flushes no save made.
func gateFlushes(events []string) []int {
	var out []int
	for i, e := range events {
		if e == "dir" && (i == 0 || events[i-1] != "file") {
			out = append(out, i)
		}
	}
	return out
}

// pageSpy logs each ntfy page in the spy's order before the relay takes it.
type pageSpy struct {
	inner http.RoundTripper
	spy   *flushSpy
}

func (p pageSpy) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == ntfyHost {
		p.spy.log("page")
	}
	return p.inner.RoundTrip(req)
}

// flushBench is a firing of the joint journal with an incomplete-read record,
// GitHub and ntfy, whose flushes, pages and closes are logged by one spy.
func flushBench(t *testing.T, clock bool) (b *asideBench, spy *flushSpy, record string, fire func(n int, extra ...string) (string, error), check standInCheck) {
	t.Helper()
	dir := t.TempDir()
	record, state := filepath.Join(dir, "pending.json.incomplete-read"), filepath.Join(dir, "state.json")
	spy = &flushSpy{dir: dir}
	spy.install(t)
	b = closeBench(t, state, func([]byte) { spy.log("close") })
	args := []string{"-journal", writeJournal(t, dir), "-account", "boost", "-state", state, "-channel", "ntfy," + issuesChannel, "-incomplete-read", record, "-repeat-interval", "30m"}
	if clock {
		check = newStandInCheck(t)
		args = append(args, "-clock-check", check.path())
	}
	fire = func(n int, extra ...string) (string, error) {
		at := t0.Add(time.Hour + time.Duration(n)*5*time.Minute)
		var out bytes.Buffer
		err := run(append(slices.Clone(args), extra...), env(b.settings(false)), func() time.Time { return at }, &out, &http.Client{Transport: pageSpy{inner: b, spy: spy}})
		return out.String(), err
	}
	return b, spy, record, fire, check
}

const unreadableNotice = "cannot read the adapter's incomplete-read record"

const noForgottenClose = "no forgotten issue closed"

// The folder flush fails after each rename in two firings in a row. The first
// firing's save of the pending close fails, and the second loads that close
// from the replaced file with no flushed save behind it: neither closes the
// issue, and neither spends a close try. The firing whose flush works closes
// it, once.
func TestAFolderFlushFailingAfterTheRenameInTwoFiringsClosesNoIssue(t *testing.T) {
	b, spy, record, fire, _ := flushBench(t, false)
	writeFileT(t, record, "[]")
	if _, err := fire(0); err != nil {
		t.Fatal(err)
	}
	b.want(t, "first incident", unreadableNotice, true)
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	spy.setFailing(true)
	for n := 1; n <= 2; n++ {
		out, err := fire(n)
		if err == nil {
			t.Fatalf("firing %d: a firing whose folder flushes failed did not fail", n)
		}
		b.want(t, "a folder flush failing", unreadableNotice, true)
		if n == 2 && !strings.Contains(out, noForgottenClose) {
			t.Errorf("firing %d did not say no forgotten issue closed: %q", n, out)
		}
		st, err := loadFiringState(filepath.Join(spy.dir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		if tries, ok := st.repeats[closeTriesKey(report.IncompleteReadUnreadableKeyPrefix("boost"))]; !ok || tries != 0 {
			t.Fatalf("firing %d: want the close pending with no try spent, got %v", n, st.repeats)
		}
	}
	spy.setFailing(false)
	if _, err := fire(3); err != nil {
		t.Fatal(err)
	}
	b.want(t, "a save that succeeds", unreadableNotice, false)
}

// A quiet firing, one with nothing to save, that loads a close already
// pending flushes the state folder before GitHub closes the issue.
func TestAQuietFiringFlushesALoadedPendingCloseBeforeClosingIt(t *testing.T) {
	b, spy, record, fire, _ := flushBench(t, false)
	writeFileT(t, record, "[]")
	if _, err := fire(0); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	spy.setFailing(true)
	if _, err := fire(1); err == nil {
		t.Fatal("a firing whose folder flushes failed did not fail")
	}
	b.want(t, "a folder flush failing", unreadableNotice, true)
	spy.setFailing(false)
	spy.take()
	if _, err := fire(2); err != nil {
		t.Fatal(err)
	}
	b.want(t, "the quiet firing", unreadableNotice, false)
	events := spy.take()
	closeAt := slices.Index(events, "close")
	gates := gateFlushes(events)
	if closeAt < 0 || len(gates) == 0 || gates[0] > closeAt {
		t.Fatalf("the state folder was not flushed before the close: %v", events)
	}
}

// The pre-close gate's own folder flush failing withholds no page and closes
// nothing, and that flush comes after the firing's last page. Only the
// gate's flush fails, at two firings in a row whose clock checks fail, so the
// second pages while a close is pending; that firing also sends its first
// daily summary, a delivery made after the clock step, so a gate moved
// before any later delivery is caught. Out of scope: a folder failure shared
// with the saves, which also fails the host clock save (alerts-and-
// dashboard.md, "How an issue closes", names what that withholds today).
func TestThePreCloseGatesOwnFlushFailingWithholdsNoPageAndClosesNothing(t *testing.T) {
	b, spy, record, fire, check := flushBench(t, true)
	writeFileT(t, record, "[]")
	if _, err := fire(0); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	spy.setGateFailing(true)
	check.fail(clockFailure)
	if _, err := fire(1); err == nil {
		t.Fatal("a firing whose pre-close flush failed did not fail")
	}
	b.want(t, "the first pre-close flush failing", unreadableNotice, true)
	before, summaries := ntfyClockPages(b.relay), ntfySummaries(b.relay)
	spy.take()
	out, err := fire(2, "-summary")
	if err == nil {
		t.Fatal("a firing whose pre-close flush failed did not fail")
	}
	sums := ntfySummaries(b.relay) - summaries
	if sums != 1 {
		t.Fatalf("ntfy took %d daily summaries after the clock step, want 1", sums)
	}
	// The summary carries the failed check's line too, so it is not counted
	// as a clock page.
	if got := ntfyClockPages(b.relay) - before - sums; got != 1 {
		t.Fatalf("ntfy took %d clock pages at the second failed check, want 1", got)
	}
	b.want(t, "the second pre-close flush failing", unreadableNotice, true)
	if !strings.Contains(out, noForgottenClose) {
		t.Errorf("the firing did not say no forgotten issue closed: %q", out)
	}
	events := spy.take()
	gates := gateFlushes(events)
	lastPage := -1
	for i, e := range events {
		if e == "page" {
			lastPage = i
		}
	}
	if len(gates) != 1 || lastPage < 0 || gates[0] < lastPage {
		t.Fatalf("want one pre-close flush, after the firing's last page: %v", events)
	}
	spy.setGateFailing(false)
	check.pass()
	if _, err := fire(3); err != nil {
		t.Fatal(err)
	}
	b.want(t, "the flush working", unreadableNotice, false)
}

// ntfySummaries counts the daily summaries ntfy took.
func ntfySummaries(r *relay) int {
	n := 0
	for _, m := range r.to("ntfy.private.test") {
		if strings.Contains(m, "daily summary") {
			n++
		}
	}
	return n
}

// A failed pre-close flush with no issue tracker named closes nothing that
// was pending, so the log says only that the flush failed, and the firing
// still fails (fail closed).
func TestAFailedPreCloseFlushWithNoTrackerClaimsNoDeferredClose(t *testing.T) {
	dir := t.TempDir()
	spy := &flushSpy{dir: dir}
	spy.install(t)
	b := closeBench(t, filepath.Join(dir, "state.json"), nil)
	spy.setGateFailing(true)
	args := []string{"-journal", writeJournal(t, dir), "-account", "boost", "-state", filepath.Join(dir, "state.json"), "-channel", "ntfy"}
	var out bytes.Buffer
	err := run(args, env(b.settings(false)), func() time.Time { return t0.Add(time.Hour) }, &out, &http.Client{Transport: b})
	if err == nil {
		t.Fatal("a firing whose pre-close flush failed did not fail")
	}
	if strings.Contains(out.String(), noForgottenClose) {
		t.Errorf("with no tracker the log claims closes were held back: %q", out.String())
	}
	if !strings.Contains(out.String(), "the state folder could not be flushed to disk") {
		t.Errorf("the log does not say the flush failed: %q", out.String())
	}
}
