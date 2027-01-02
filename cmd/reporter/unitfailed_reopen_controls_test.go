package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Controls on two behaviours of the failed-unit record around a kept GitHub
// issue and a handled run: each passes on the code as it stands and guards it
// against a change to how a run is reopened or an issue reconfirmed.

// githubRequest reports whether req goes to the bench's GitHub.
func (b *asideBench) githubRequest(req *http.Request) bool {
	return strings.HasSuffix(b.url, "//"+req.URL.Host)
}

// A kept issue (GitHub set aside at the recovery, so its issue stayed open)
// is reminded of the reopened episode in the firing in which GitHub works
// again. When that firing also owes ntfy and Pushover their hourly reminder,
// both phones are reminded before any request for the alert reaches GitHub,
// the issue is not paged afresh on the phones, and the phones take the same
// reminder and page counts as in the same firing with GitHub still set aside
// (docs/manual/alerts-and-dashboard.md, "Alerts as GitHub Issues": every
// reminder of a failed unit goes to the phone channels before any goes to
// GitHub; ADR 0019, "Alerting").
func TestPhonesRemindBeforeAKeptIssueIsReconfirmed(t *testing.T) {
	const unit = "ti-engine@boost.service"
	const reminder = unit + " still failing"
	for name, back := range map[string]bool{"github back": true, "github still set aside": false} {
		t.Run(name, func(t *testing.T) {
			k := &keptEpisode{asideBench: newAsideBench(t)}
			at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
			u := &unitState{path: filepath.Join(t.TempDir(), "unit-failures.json"), seen: map[string]bool{}, sent: map[string]time.Time{}, repeats: map[string]int{}, baselines: map[string]time.Time{}}
			pager := &policyRecorder{channel: "pushover"}
			channels := func(aside bool) ([]sender, []channelFault) {
				t.Helper()
				senders, setAside, err := buildSenders("ntfy,github-issues", env(k.settings(aside)), &http.Client{Transport: k}, &bytes.Buffer{})
				if err != nil {
					t.Fatal(err)
				}
				return append(senders, pager), setAside
			}
			fails := func(aside bool, minutes int) {
				t.Helper()
				senders, setAside := channels(aside)
				if err := failedRun(u, unit, firstRun, newStandInSystemd(t).journalctl(), nil, senders, setAside, at(minutes), time.Time{}, time.Hour, nil); err != nil {
					t.Fatal(err)
				}
			}
			ntfy := func(title string) int { return count(k.relay.to("ntfy.private.test"), title) }
			pushover := func(title string) int {
				n := 0
				for _, a := range pager.alerts {
					if strings.HasSuffix(a.Title, title) {
						n++
					}
				}
				return n
			}
			paged := func() (int, int) { return ntfy(unit + " failed\n"), pushover(unit + " failed") }

			fails(false, 0)
			senders, setAside := channels(true)
			if err := resolveKey(u, unit, firstRun, newStandInSystemd(t).journalctl(), nil, senders, setAside, at(5), time.Hour, nil); err != nil {
				t.Fatal(err)
			}
			k.want(t, "recovered while set aside", unit+" failed", true)
			// The same run fails again with GitHub still set aside: it is
			// reopened and both phones take its page.
			fails(true, 180)
			fails(true, 200)
			ntfyPages, pushoverPages := paged()
			if ntfyPages != 2 || pushoverPages != 2 {
				t.Fatalf("before the due reminder: ntfy took %d pages and pushover %d, want 2 each", ntfyPages, pushoverPages)
			}
			if ntfy(reminder) != 0 || pushover(reminder) != 0 || len(k.issues(unit + " failed")[0].comments) != 0 {
				t.Fatal("a reminder went before the hour since the new episode's page")
			}

			// An hour after the new episode's page both phones' reminders
			// are due, and the kept issue is due at once.
			githubRequests := 0
			k.on = func(req *http.Request) {
				if !k.githubRequest(req) {
					return
				}
				githubRequests++
				if githubRequests > 1 {
					return
				}
				if got := ntfy(reminder); got != 1 {
					t.Errorf("%s %s came with %d ntfy reminders taken, want 1", req.Method, req.URL.Path, got)
				}
				if got := pushover(reminder); got != 1 {
					t.Errorf("%s %s came with %d pushover reminders taken, want 1", req.Method, req.URL.Path, got)
				}
			}
			fails(!back, 245)
			k.on = nil

			if got := ntfy(reminder); got != 1 {
				t.Errorf("ntfy took %d reminders, want 1", got)
			}
			if got := pushover(reminder); got != 1 {
				t.Errorf("pushover took %d reminders, want 1", got)
			}
			if n, p := paged(); n != ntfyPages || p != pushoverPages {
				t.Errorf("the firing paged the phones afresh: ntfy %d, pushover %d pages, want %d and %d", n, p, ntfyPages, pushoverPages)
			}
			comments := count(k.issues(unit + " failed")[0].comments, "still failing since "+at(180).UTC().Format(time.RFC3339))
			switch {
			case back && githubRequests == 0:
				t.Error("GitHub was not asked in the firing in which it works again")
			case back && comments != 1:
				t.Errorf("the kept issue took %d reminders of the new episode, want 1", comments)
			case !back && githubRequests != 0:
				t.Errorf("GitHub was asked %d times while set aside", githubRequests)
			}
			k.want(t, "while the unit is failed", unit+" failed", true)
		})
	}
}

// hookFor is the failed-unit hook for run of unit on the bench, with ntfy and
// GitHub as its channels.
func (k *keptEpisode) hookFor(t *testing.T, unit, invocation string, at time.Time) error {
	t.Helper()
	settings := k.settings(false)
	settings["MONITOR_UNIT"], settings["MONITOR_INVOCATION_ID"] = unit, invocation
	args := []string{"notify-unit-failed", "-state", k.state, "-channel", "ntfy,github-issues", "-journalctl", k.systemd.journalctl(), "-systemctl", k.systemd.systemctl(), unit}
	return run(args, env(settings), func() time.Time { return at }, &bytes.Buffer{}, &http.Client{Transport: k})
}

// A run a reporter firing saw well is marked handled and that mark is saved
// with the recovery, before its issue is closed. When the save after the
// close is lost, the record on disk still says the episode is over and the
// run handled, so a late hook naming that run, or a firing whose sample
// names it failed, pages nothing and does not reopen its incident: no phone
// is paged or reminded and nothing is asked of GitHub. This holds for a
// monitored unit (the engine) and for the data job, which a firing only
// resolves (docs/manual/server.md, "A failed unit": a late hook or an older
// sample naming a run already seen well pages nothing;
// ADR 0019, "Alerting": each incident once).
func TestAHandledRunIsNotReopenedAfterALostCloseSave(t *testing.T) {
	for _, unit := range []string{"ti-engine@boost.service", "ti-data.service"} {
		t.Run(unit, func(t *testing.T) {
			k := &keptEpisode{asideBench: newAsideBench(t), systemd: newStandInSystemd(t), dir: t.TempDir()}
			k.state = filepath.Join(k.dir, "unit-failures.json")
			key := report.UnitFailedKey(unit, firstRun)
			at := func(minutes int) time.Time { return t0.Add(time.Hour + time.Duration(minutes)*time.Minute) }
			senders := func() []sender {
				t.Helper()
				s, _, err := buildSenders("ntfy,github-issues", env(k.settings(false)), &http.Client{Transport: k}, &bytes.Buffer{})
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			// The data job is one a firing only resolves (checkResolveUnits).
			resolveOnly := unit == "ti-data.service"
			// step is one reporter firing that finds the unit as sample says.
			step := func(minutes int, sample unitSample) (soft, hard error) {
				t.Helper()
				when := at(minutes)
				var units, resolves []string
				samples := map[string]unitSample{}
				if resolveOnly {
					resolves = []string{unit}
				} else {
					units = []string{unit}
					samples[unit] = sample
				}
				return unitStep(k.state, units, resolves, samples, when, k.systemd.journalctl(), nil, senders(), nil, when, nil, false, time.Hour, nil, func(string) (unitSample, error) { return sample, nil }, nil, nil)
			}

			ranAs(t, false, k.hookFor(t, unit, firstRun, at(0)))
			k.want(t, "after the page", unit+" failed", true)

			// The firing that sees the unit well closes its issue, and
			// every save after GitHub is first written to is lost: its
			// temp file cannot be flushed, so the image of the recovery's
			// own save stays on disk.
			lost := errors.New("final save lost")
			saved := syncFile
			t.Cleanup(func() { syncFile = saved })
			closing := false
			syncFile = func(f *os.File) error {
				if closing && f.Name() != k.dir {
					return lost
				}
				return saved(f)
			}
			k.on = func(req *http.Request) {
				if k.githubRequest(req) && req.Method != http.MethodGet {
					closing = true
				}
			}
			_, hard := step(10, unitSample{state: "inactive", invocation: secondRun})
			k.on, syncFile = nil, saved
			if !closing {
				t.Fatal("the recovery wrote nothing to GitHub")
			}
			if !errors.Is(hard, lost) {
				t.Fatalf("the recovery's error = %v, want the lost save", hard)
			}
			k.want(t, "after the recovery", unit+" failed", false)
			seen, sent, repeats, _, err := loadState(k.state)
			if err != nil {
				t.Fatal(err)
			}
			if repeats[recoveredKey(key)] != 1 || sent[handledKey(unit, firstRun)].IsZero() || !seen[channelKey(issuesChannel, key)] {
				t.Fatalf("the image on disk is not the recovery's own save (marker %d, handled %s, GitHub kept %v)", repeats[recoveredKey(key)], sent[handledKey(unit, firstRun)], seen[channelKey(issuesChannel, key)])
			}

			ntfyBefore := len(k.relay.to("ntfy.private.test"))
			githubRequests := 0
			k.on = func(req *http.Request) {
				if k.githubRequest(req) {
					githubRequests++
				}
			}
			ranAs(t, false, k.hookFor(t, unit, firstRun, at(15)))
			soft, hard := step(20, unitSample{failed: true, state: "failed", invocation: firstRun})
			if soft != nil || hard != nil {
				t.Fatalf("the firing naming the handled run: soft %v, hard %v", soft, hard)
			}
			k.on = nil
			if got := len(k.relay.to("ntfy.private.test")); got != ntfyBefore {
				t.Errorf("ntfy took %d messages for the handled run, want none: %v", got-ntfyBefore, k.relay.to("ntfy.private.test")[ntfyBefore:])
			}
			if githubRequests != 0 {
				t.Errorf("GitHub was asked %d times for the handled run, want none", githubRequests)
			}
			k.want(t, "after the handled run was named again", unit+" failed", false)
			_, _, repeats, _, err = loadState(k.state)
			if err != nil {
				t.Fatal(err)
			}
			if repeats[recoveredKey(key)] != 1 {
				t.Error("the handled run's episode was reopened")
			}
		})
	}
}
