package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A unit that fails while an ended episode's record waits to be closed on
// GitHub (docs/manual/alerts-and-dashboard.md, "How an issue closes").

const keptUnit = "ti-engine@boost.service"

// keptEpisode is a bench whose unit failed as firstRun, opening the first
// alert, and recovered while the GitHub-issues channel was set aside.
type keptEpisode struct {
	*asideBench
	systemd    standInSystemd
	dir, state string
	// on, when set, sees every request before it is answered.
	on func(*http.Request)
}

func (k *keptEpisode) RoundTrip(req *http.Request) (*http.Response, error) {
	if k.on != nil {
		k.on(req)
	}
	return k.asideBench.RoundTrip(req)
}

func keptAt(minutes int) time.Time {
	return t0.Add(time.Hour + time.Duration(minutes)*time.Minute)
}

func newKeptEpisode(t *testing.T) *keptEpisode {
	t.Helper()
	k := &keptEpisode{asideBench: newAsideBench(t), systemd: newStandInSystemd(t), dir: t.TempDir()}
	k.state = filepath.Join(k.dir, "unit-failures.json")
	ranAs(t, false, k.hook(t, false, firstRun, func() time.Time { return keptAt(0) }))
	ranAs(t, false, k.well(t, true, keptAt(5)))
	if !keeps(t, k.state, report.UnitFailedKey(keptUnit, firstRun)) {
		t.Fatal("the ended episode's record was not kept")
	}
	return k
}

func (k *keptEpisode) hook(t *testing.T, aside bool, invocation string, clock func() time.Time, extra ...string) error {
	t.Helper()
	settings := k.settings(aside)
	settings["MONITOR_UNIT"], settings["MONITOR_INVOCATION_ID"] = keptUnit, invocation
	args := append([]string{"notify-unit-failed", "-state", k.state, "-channel", "ntfy,github-issues", "-journalctl", k.systemd.journalctl(), "-systemctl", k.systemd.systemctl()}, extra...)
	return run(append(args, keptUnit), env(settings), clock, &bytes.Buffer{}, &http.Client{Transport: k})
}

// channels are the bench's channels as a firing builds them.
func (k *keptEpisode) channels(t *testing.T, aside bool) ([]sender, []channelFault) {
	t.Helper()
	senders, setAside, err := buildSenders("ntfy,github-issues", env(k.settings(aside)), &http.Client{Transport: k}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	return senders, setAside
}

// well is the unit's own finished firing, which ends its episodes.
func (k *keptEpisode) well(t *testing.T, aside bool, at time.Time) error {
	t.Helper()
	senders, setAside := k.channels(t, aside)
	return clearUnit(k.state, keptUnit, "", k.systemd.journalctl(), nil, senders, setAside, at, nil, time.Hour, nil)
}

func (k *keptEpisode) pages() int { return count(k.relay.to("ntfy.private.test"), keptUnit+" failed") }

// closes reports whether the request writes to the ended episode's issue.
func (k *keptEpisode) closes(req *http.Request) bool {
	return req.Method != http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/owner/repo/issues/1/") ||
		req.Method == http.MethodPatch && req.URL.Path == "/repos/owner/repo/issues/1"
}

// The paging delay begins when the failure is observed, before the wait for
// the record's lock ("Paging invariant"), whatever record of an ended episode
// is kept.
func TestAKeptRecordDoesNotDelayTheObservationOfANewFailure(t *testing.T) {
	k := newKeptEpisode(t)
	before, after := keptAt(10), keptAt(17)
	// The clock reads seven minutes later once the hook holds the lock.
	clock := func() time.Time {
		f, err := os.OpenFile(k.state+".lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Error(err)
			return after
		}
		defer func() { _ = f.Close() }()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return after
		}
		return before
	}
	ranAs(t, true, k.hook(t, true, secondRun, clock))
	_, sent, _, _, err := loadState(k.state)
	if err != nil {
		t.Fatal(err)
	}
	if got := sent[channelKey("observed", report.UnitFailedKey(keptUnit, secondRun))]; !got.Equal(before) {
		t.Errorf("observed = %s, want %s, the time before the lock was got", got, before)
	}
}

// An issue tracker never holds back a page (ADR 0019, "Alerting"): the new
// failure is paged and saved to disk before anything is asked to close the
// ended episode's issue.
func TestANewFailureIsPagedAndSavedBeforeAKeptIssueIsClosed(t *testing.T) {
	k := newKeptEpisode(t)
	pages, closing := k.pages(), 0
	k.on = func(req *http.Request) {
		if !k.closes(req) {
			return
		}
		closing++
		if got := k.pages(); got != pages+1 {
			t.Errorf("%s %s came before the new failure's page", req.Method, req.URL.Path)
		}
		seen, _, _, _, err := loadState(k.state)
		if err != nil {
			t.Error(err)
		}
		for _, channel := range []string{"ntfy", issuesChannel} {
			if !seen[channelKey(channel, report.UnitFailedKey(keptUnit, secondRun))] {
				t.Errorf("%s %s came before %s's page was saved", req.Method, req.URL.Path, channel)
			}
		}
	}
	ranAs(t, false, k.hook(t, false, secondRun, func() time.Time { return keptAt(10) }))
	if closing == 0 {
		t.Fatal("the ended episode's issue was never closed")
	}
	k.want(t, "after the new failure", keptUnit, false, true)
}

// A close that is refused, or that outlasts the firing's time for GitHub,
// costs the new episode nothing, and is made at a later firing.
func TestAFailedCloseOfAKeptIssueLeavesTheNewEpisodeWhole(t *testing.T) {
	for _, how := range []string{"refused", "out of time"} {
		t.Run(how, func(t *testing.T) {
			k := newKeptEpisode(t)
			pages := k.pages()
			if how == "refused" {
				k.gh.mu.Lock()
				k.gh.patchFailures = 1
				k.gh.mu.Unlock()
			} else {
				k.on = func(req *http.Request) {
					if k.closes(req) {
						<-req.Context().Done()
					}
				}
			}
			if err := k.hook(t, false, secondRun, func() time.Time { return keptAt(10) }, "-send-timeout", "2s"); err == nil || !strings.Contains(err.Error(), "resolve") {
				t.Fatalf("err = %v, want the failed close", err)
			}
			k.on = nil
			got := k.issues(keptUnit)
			if len(got) != 2 || !got[0].open || !got[1].open {
				t.Fatalf("issues = %+v, want the old one still open and the new one opened", got)
			}
			for _, invocation := range []string{firstRun, secondRun} {
				if !keeps(t, k.state, report.UnitFailedKey(keptUnit, invocation)) {
					t.Errorf("the record of run %s was dropped", invocation)
				}
			}
			ranAs(t, false, k.hook(t, false, secondRun, func() time.Time { return keptAt(15) }))
			k.want(t, "the close tried again", keptUnit, false, true)
			if got := k.pages(); got != pages+1 {
				t.Errorf("ntfy took %d pages of the new failure, want 1", got-pages)
			}
			ranAs(t, false, k.well(t, false, keptAt(20)))
			k.want(t, "the second recovery", keptUnit, false, false)
		})
	}
}

// A page that could not be saved is followed by no close: the state must be
// durable first (ADR 0019, "Alerting").
func TestNothingIsClosedWhileTheNewPageIsNotSaved(t *testing.T) {
	k := newKeptEpisode(t)
	saved := syncFile
	syncFile = func(*os.File) error { return errors.New("disk full") }
	defer func() { syncFile = saved }()
	k.on = func(req *http.Request) {
		if k.closes(req) {
			t.Errorf("%s %s with the new page not on disk", req.Method, req.URL.Path)
		}
	}
	pages := k.pages()
	if err := k.hook(t, false, secondRun, func() time.Time { return keptAt(10) }); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v, want the failed save", err)
	}
	if got := k.pages(); got != pages+1 {
		t.Errorf("ntfy took %d pages of the new failure, want 1", got-pages)
	}
}

// The run whose record is kept is itself found failed again: it is open
// again, so its issue stands and is not closed, and it pages once.
func TestARunFailedAgainWhileItsRecordIsKeptIsOpenAgain(t *testing.T) {
	for name, aside := range map[string]bool{"the channel works": false, "still set aside": true} {
		t.Run(name, func(t *testing.T) {
			k := newKeptEpisode(t)
			pages := k.pages()
			for _, minutes := range []int{10, 15} {
				ranAs(t, aside, k.hook(t, aside, firstRun, func() time.Time { return keptAt(minutes) }))
				k.want(t, "failed again", keptUnit, true)
				if !keeps(t, k.state, report.UnitFailedKey(keptUnit, firstRun)) {
					t.Fatal("the open issue's record was dropped")
				}
			}
			if got := k.pages(); got != pages+1 {
				t.Errorf("ntfy took %d pages of the run failed again, want 1", got-pages)
			}
			ranAs(t, false, k.well(t, false, keptAt(20)))
			k.want(t, "the second recovery", keptUnit, false)
		})
	}
}
