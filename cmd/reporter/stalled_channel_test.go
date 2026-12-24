package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const stallTimeout = 400 * time.Millisecond

// stalledFiring checks one unanswered request per firing (alerts-and-dashboard.md,
// "Where alerts go"). Only the request deadline advances the bubble's clock,
// so unrelated work on a loaded runner cannot consume the send budget. The
// relay stalls every request to the stalled host, so asking it again would
// also cost a second timeout. It returns the title the stalled host was asked
// for and the run's error.
func stalledFiring(t *testing.T, args []string, firing int, r *delayedRelay) (string, error) {
	t.Helper()
	at := t0.Add(time.Hour + time.Duration(firing)*5*time.Minute)
	var err error
	var took time.Duration
	synctest.Test(t, func(t *testing.T) {
		begun := time.Now()
		err = run(args, withPushover, func() time.Time { return at }, io.Discard, &http.Client{Transport: r})
		took = time.Since(begun)
	})
	if took != stallTimeout {
		t.Errorf("firing %d with %s stalled took %s, want exactly one send timeout (%s)", firing, r.host, took, stallTimeout)
	}
	asked := phoneTitles(t, r.relay, r.host)
	if len(asked) != 1 {
		t.Errorf("firing %d: %s was asked %d times, want exactly once", firing, r.host, len(asked))
		return "", err
	}
	return asked[0], err
}

// stallingRelay stalls every request to host, before the headers or, with
// stallBody, after the first byte of a successful answer.
func stallingRelay(host string, stallBody bool) *delayedRelay {
	return &delayedRelay{relay: &relay{sent: map[string][]string{}}, host: host, stallAt: 1, stallRest: true, stallBody: stallBody}
}

// controlTitles is what a channel is sent at the first firing when nothing
// stalls: every due alert.
func controlTitles(t *testing.T, channels, host string) []string {
	t.Helper()
	dir := t.TempDir()
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", channels}
	if err := run(args, withPushover, func() time.Time { return t0.Add(time.Hour) }, io.Discard, &http.Client{Transport: r}); err != nil {
		t.Fatal(err)
	}
	titles := phoneTitles(t, r, host)
	if len(titles) < 2 {
		t.Fatalf("control firing sent %s %d alerts, want the journal's two or more", host, len(titles))
	}
	return titles
}

// TestAStalledChannelSpendsAtMostOneSendTimeoutPerFiring: a channel that
// takes each request and never answers is given at most one send timeout of
// the firing in all, so the other channel is sent every alert at once and the
// firing ends well within the unit's TimeoutStartSec, at every firing while
// the stall lasts; the stalled channel's alerts stay due and it is asked again
// at the next firing (alerts-and-dashboard.md, "Where alerts go";
// ADR 0019, "Alerting": one channel's fault must not silence another).
func TestAStalledChannelSpendsAtMostOneSendTimeoutPerFiring(t *testing.T) {
	for _, tc := range []struct{ channel, stalled, working string }{
		{"ntfy", ntfyHost, poHost},
		{"pushover", poHost, ntfyHost},
	} {
		t.Run("stalled "+tc.channel, func(t *testing.T) {
			dir := t.TempDir()
			args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"),
				"-channel", "ntfy,pushover", "-send-timeout", stallTimeout.String()}
			everything := controlTitles(t, "ntfy,pushover", tc.working)
			var first string
			for firing := range 2 {
				r := stallingRelay(tc.stalled, false)
				asked, err := stalledFiring(t, args, firing, r)
				if err == nil || !strings.Contains(err.Error(), tc.channel) {
					t.Errorf("firing %d: err = %v, want the stalled %s channel named", firing, err, tc.channel)
				}
				// The unanswered alert stays due: the next firing asks for
				// the same one, not the next alert in the journal.
				if firing == 0 {
					first = asked
				} else if asked != first {
					t.Errorf("firing 1 asked %s for %q, want the unanswered %q again", tc.channel, asked, first)
				}
				// The working channel is sent every alert at the first firing
				// and, having taken them, nothing again at the second.
				want := everything
				if firing == 1 {
					want = nil
				}
				if got := phoneTitles(t, r.relay, tc.working); !slices.Equal(got, want) {
					t.Errorf("firing %d: the working channel was sent %q while %s stalled, want %q", firing, got, tc.channel, want)
				}
			}
		})
	}
}

// delayedRelay delays one phone channel's answers while the other works.
// A positive limit delays only the first few requests. At stallAt the
// relay waits for the request deadline, either before the headers or,
// with stallBody, after the first byte of a successful response; with
// stallRest it does so for every later request to host as well.
type delayedRelay struct {
	*relay
	host          string
	delay         time.Duration
	status, limit int
	stallAt       int
	stallRest     bool
	stallBody     bool
}

func (r *delayedRelay) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.relay.RoundTrip(req)
	if req.URL.Host != r.host {
		return resp, err
	}
	at := len(r.to(r.host))
	if at == r.stallAt || (r.stallRest && at > r.stallAt) {
		_ = resp.Body.Close()
		if r.stallBody {
			resp.ContentLength = 100
			resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("{"), stalledTail{req.Context()}))
			return resp, nil
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	if r.limit == 0 || at <= r.limit {
		time.Sleep(r.delay)
		resp.StatusCode = r.status
		resp.Status = fmt.Sprintf("%d %s", r.status, http.StatusText(r.status))
	}
	return resp, err
}

const (
	phoneTimeout = 300 * time.Millisecond
	phoneUnit    = "ti-adapter-boost.service"
	poHost       = "api.pushover.net"
)

// phoneFiring runs the journal alerts and then the failed-unit page. A
// second firing in the same directory uses both delivery records.
func phoneFiring(t *testing.T, dir string, at time.Time, transport http.RoundTripper) error {
	t.Helper()
	return loadedPhoneFiring(t, dir, at, transport, 0)
}

// loadedPhoneFiring is phoneFiring on a loaded machine: each unit check
// takes at least loaded, as a busy test runner's process starts can.
func loadedPhoneFiring(t *testing.T, dir string, at time.Time, transport http.RoundTripper, loaded time.Duration) error {
	t.Helper()
	systemd := newStandInSystemd(t)
	systemd.fail(phoneUnit)
	systemctl := systemd.systemctl()
	if loaded > 0 {
		systemctl = filepath.Join(filepath.Dir(systemctl), "slow-systemctl")
		script := fmt.Sprintf("#!/bin/sh\nsleep %.3f || exit 1\nexec \"${0%%/*}/systemctl\" \"$@\"\n", loaded.Seconds())
		if err := os.WriteFile(systemctl, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "run.log")
	writeEntriesLog(t, path, everyOrderAlertEntries(t))
	args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "s.json"),
		"-channel", "ntfy,pushover", "-send-timeout", phoneTimeout.String(),
		"-units", phoneUnit, "-systemctl", systemctl, "-journalctl", systemd.journalctl()}
	return run(args, withPushover, func() time.Time { return at }, io.Discard, &http.Client{Transport: transport})
}

// phoneTitles compares the alerts by title, since the unit page's body
// includes the time the reporter saw the failure.
func phoneTitles(t *testing.T, r *relay, host string) []string {
	t.Helper()
	var titles []string
	for _, msg := range r.to(host) {
		title, body, _ := strings.Cut(msg, "\n")
		if host == poHost {
			form, err := url.ParseQuery(body)
			if err != nil {
				t.Fatal(err)
			}
			title = form.Get("title")
		}
		titles = append(titles, title)
	}
	return titles
}

// Two slow or unsuccessful answers stop only that phone channel. The unit page must
// still go out on the other one, and only untaken alerts stay due
// (alerts-and-dashboard.md, "Where alerts go"; ADR 0019, "Alerting").
func TestTwoSlowOrUnsuccessfulAnswersSetAsideOnlyThatChannelForOneFiring(t *testing.T) {
	at := t0.Add(25 * time.Hour)
	control := &relay{sent: map[string][]string{}}
	if err := phoneFiring(t, t.TempDir(), at, control); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		channel, affected, healthy string
		delay, loaded              time.Duration
		status                     int
	}{
		{"ntfy", ntfyHost, poHost, 200 * time.Millisecond, 0, http.StatusOK},
		{"pushover", poHost, ntfyHost, 200 * time.Millisecond, 0, http.StatusOK},
		{"ntfy", ntfyHost, poHost, 200 * time.Millisecond, 0, http.StatusBadGateway},
		{"pushover", poHost, ntfyHost, 200 * time.Millisecond, 0, http.StatusGatewayTimeout},
		{"ntfy", ntfyHost, poHost, 100 * time.Millisecond, 0, http.StatusBadGateway},
		{"pushover", poHost, ntfyHost, 100 * time.Millisecond, 0, http.StatusBadGateway},
		// A loaded machine: the unit check is slow, so the firing's
		// wall-clock time says nothing about this channel.
		{"ntfy", ntfyHost, poHost, 100 * time.Millisecond, 800 * time.Millisecond, http.StatusBadGateway},
	} {
		t.Run(fmt.Sprintf("%s %d %s loaded %s", tc.channel, tc.status, tc.delay, tc.loaded), func(t *testing.T) {
			want := phoneTitles(t, control, tc.affected)
			healthy := phoneTitles(t, control, tc.healthy)
			if len(want) < 5 || count(healthy, phoneUnit+" failed") != 1 {
				t.Fatalf("need a backlog and a failed-unit page, got %v and %v", want, healthy)
			}
			dir := t.TempDir()
			r := &delayedRelay{relay: &relay{sent: map[string][]string{}}, host: tc.affected, delay: tc.delay, status: tc.status}
			// The firing runs in a synctest bubble, so its clock moves only
			// for the reporter's own sleeps and timers and the relay's
			// delays, never for the unit check's process starts: the
			// bound is the same on a loaded machine.
			var err error
			var took time.Duration
			synctest.Test(t, func(t *testing.T) {
				begun := time.Now()
				err = loadedPhoneFiring(t, dir, at, r, tc.loaded)
				took = time.Since(begun)
			})
			if took != 2*tc.delay {
				t.Errorf("firing took %s of its own time, want only the two slow answers (%s each)", took, tc.delay)
			}
			if err == nil || !strings.Contains(err.Error(), "not tried: "+tc.channel+" answered slowly or unsuccessfully twice") {
				t.Errorf("err = %v, want the reason later requests were not tried", err)
			}
			if got := phoneTitles(t, r.relay, tc.affected); !slices.Equal(got, want[:2]) {
				t.Errorf("affected channel got %v, want only %v", got, want[:2])
			}
			if got := phoneTitles(t, r.relay, tc.healthy); !slices.Equal(got, healthy) {
				t.Errorf("healthy channel got %v, want %v", got, healthy)
			}
			if tc.status == http.StatusOK {
				want = want[2:]
			} else if err == nil || strings.Count(err.Error(), fmt.Sprint(tc.status)) != 2 {
				t.Errorf("err = %v, want both HTTP %d failures", err, tc.status)
			}
			next := &relay{sent: map[string][]string{}}
			if err := phoneFiring(t, dir, at.Add(5*time.Minute), next); err != nil {
				t.Fatal(err)
			}
			if got := phoneTitles(t, next, tc.affected); !slices.Equal(got, want) || len(next.to(tc.healthy)) != 0 {
				t.Errorf("next firing sent %v, want %v, and repeated %d healthy deliveries", got, want, len(next.to(tc.healthy)))
			}
		})
	}
}

// After a slow success, one unanswered request still stops the channel
// immediately. Only the success stays delivered on that channel
// (alerts-and-dashboard.md, "Where alerts go"; ADR 0019, "Alerting").
func TestSlowSuccessThenNoAnswerSetsAsideOnlyThatChannelForOneFiring(t *testing.T) {
	at := t0.Add(25 * time.Hour)
	control := &relay{sent: map[string][]string{}}
	if err := phoneFiring(t, t.TempDir(), at, control); err != nil {
		t.Fatal(err)
	}
	want := phoneTitles(t, control, ntfyHost)
	healthy := phoneTitles(t, control, poHost)
	if len(want) < 3 || count(healthy, phoneUnit+" failed") != 1 {
		t.Fatalf("need later alerts and a failed-unit page, got %v and %v", want, healthy)
	}

	dir := t.TempDir()
	r := &delayedRelay{
		relay: &relay{sent: map[string][]string{}}, host: ntfyHost,
		delay: 2 * phoneTimeout / 3, status: http.StatusOK, limit: 1, stallAt: 2,
	}
	err := phoneFiring(t, dir, at, r)
	if err == nil || !strings.Contains(err.Error(), "not tried: ntfy failed earlier in this firing") {
		t.Errorf("err = %v, want later requests skipped for no answer", err)
	}
	if got := phoneTitles(t, r.relay, ntfyHost); !slices.Equal(got, want[:2]) {
		t.Errorf("ntfy attempted %v, want only %v", got, want[:2])
	}
	if got := phoneTitles(t, r.relay, poHost); !slices.Equal(got, healthy) {
		t.Errorf("Pushover got %v, want %v", got, healthy)
	}

	next := &relay{sent: map[string][]string{}}
	if err := phoneFiring(t, dir, at.Add(5*time.Minute), next); err != nil {
		t.Fatal(err)
	}
	if got := phoneTitles(t, next, ntfyHost); !slices.Equal(got, want[1:]) || len(next.to(poHost)) != 0 {
		t.Errorf("next firing sent %v, want %v, and repeated %d Pushover deliveries", got, want[1:], len(next.to(poHost)))
	}
}

// A fast channel gets every alert even when they take longer than a send
// timeout together. One slow HTTP error fails only that message
// (alerts-and-dashboard.md, "Where alerts go").
func TestAHealthyChannelTakesEveryAlertOfAFiring(t *testing.T) {
	at := t0.Add(25 * time.Hour)
	control := &relay{sent: map[string][]string{}}
	if err := phoneFiring(t, t.TempDir(), at, control); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{ntfyHost, poHost} {
		want := phoneTitles(t, control, host)
		const fast = 80 * time.Millisecond
		if time.Duration(len(want))*fast <= phoneTimeout {
			t.Fatalf("too few alerts to exceed one send timeout on %s", host)
		}
		t.Run(host+" fast", func(t *testing.T) {
			r := &delayedRelay{relay: &relay{sent: map[string][]string{}}, host: host, delay: fast, status: http.StatusOK}
			if err := phoneFiring(t, t.TempDir(), at, r); err != nil {
				t.Fatal(err)
			}
			if got := phoneTitles(t, r.relay, host); !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
		t.Run(host+" one slow error", func(t *testing.T) {
			r := &delayedRelay{relay: &relay{sent: map[string][]string{}}, host: host, delay: 200 * time.Millisecond, status: http.StatusInternalServerError, limit: 1}
			if err := phoneFiring(t, t.TempDir(), at, r); err == nil || !strings.Contains(err.Error(), "500") {
				t.Errorf("err = %v, want the one message's HTTP 500 named", err)
			}
			if got := phoneTitles(t, r.relay, host); !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}

// Quick successes neither count nor clear a slow answer or a failure
// (alerts-and-dashboard.md, "Where alerts go").
func TestSlowAndUnsuccessfulAnswersCountTogether(t *testing.T) {
	type answer struct {
		delay  time.Duration
		status int
		want   error
	}
	fast := answer{0, http.StatusOK, nil}
	slow := answer{200 * time.Millisecond, http.StatusOK, nil}
	failure := answer{0, http.StatusBadGateway, httpStatus(http.StatusBadGateway)}
	for name, answers := range map[string][]answer{
		"failure first": {failure, fast, fast, fast, slow},
		"slow first":    {slow, fast, fast, fast, failure},
	} {
		t.Run(name, func(t *testing.T) {
			r := &delayedRelay{relay: &relay{sent: map[string][]string{}}, host: poHost}
			p := &pushoverSender{url: defaultPushoverURL, down: newChannelDown("pushover"), client: &http.Client{Transport: r, Timeout: phoneTimeout}}
			for i, a := range answers {
				r.delay, r.status = a.delay, a.status
				if err := p.send(report.Alert{Title: "incident"}, 0); !errors.Is(err, a.want) {
					t.Fatalf("send %d = %v, want %v", i+1, err, a.want)
				}
			}
			if err := p.cancel("receipt"); err == nil || !strings.Contains(err.Error(), "not tried: pushover answered slowly or unsuccessfully twice") {
				t.Errorf("cancel = %v, want not tried", err)
			}
			if got := len(r.to(poHost)); got != len(answers) {
				t.Errorf("got %d requests, want %d", got, len(answers))
			}
		})
	}
}

// A missing receipt is already cancelled. A refusal and an unacknowledged
// send count together (alerts-and-dashboard.md, "Where alerts go").
func TestPushoverCountsTheFinalAnswer(t *testing.T) {
	po := &pushover{status: http.StatusOK, body: `{"status":0}`}
	server := httptest.NewServer(http.HandlerFunc(po.handler))
	defer server.Close()
	p := &pushoverSender{url: server.URL, down: newChannelDown("pushover"), client: server.Client()}
	if err := p.send(report.Alert{Title: "incident"}, 0); err == nil || !strings.Contains(err.Error(), "did not acknowledge") {
		t.Fatalf("send = %v, want failed acknowledgement", err)
	}
	po.answer(http.StatusBadRequest, `{"errors":["receipt not found"]}`)
	if err := p.cancel("gone"); err != nil {
		t.Fatal(err)
	}
	po.answer(http.StatusBadRequest, `{"token":"invalid"}`)
	if err := p.cancel("open"); !errors.Is(err, httpStatus(http.StatusBadRequest)) {
		t.Fatalf("cancel = %v, want HTTP 400", err)
	}
	if err := p.send(report.Alert{Title: "later"}, 0); err == nil || !strings.Contains(err.Error(), "not tried: pushover answered slowly or unsuccessfully twice") {
		t.Errorf("later send = %v, want not tried", err)
	}
}

// Sends and cancels count together, even with a fast answer between
// the two slow ones (alerts-and-dashboard.md, "Where alerts go").
func TestPushoverSendsAndCancelsShareSlowAnswers(t *testing.T) {
	const slow = 200 * time.Millisecond
	r := &delayedRelay{relay: &relay{sent: map[string][]string{}}, host: poHost, delay: slow, status: http.StatusOK}
	p := &pushoverSender{url: defaultPushoverURL, down: newChannelDown("pushover"), client: &http.Client{Transport: r, Timeout: phoneTimeout}}
	if err := p.send(report.Alert{Title: "first"}, 0); err != nil {
		t.Fatal(err)
	}
	r.delay = 0
	if err := p.send(report.Alert{Title: "second"}, 0); err != nil {
		t.Fatal(err)
	}
	r.delay = slow
	if err := p.cancel("first"); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{p.cancel("second"), p.send(report.Alert{Title: "third"}, 0)} {
		if err == nil || !strings.Contains(err.Error(), "not tried: pushover answered slowly or unsuccessfully twice") {
			t.Errorf("err = %v, want no further requests", err)
		}
	}
	if got := len(r.to(poHost)); got != 3 {
		t.Errorf("Pushover got %d requests, want 3", got)
	}
}

// stalledTail leaves a partial response unreadable until the send times out.
type stalledTail struct{ ctx context.Context }

func (s stalledTail) Read([]byte) (int, error) {
	<-s.ctx.Done()
	return 0, s.ctx.Err()
}

// TestAnNtfyAnswerWhoseBodyStallsIsNoAnswer: an ntfy server that sends a 200
// status line and then never finishes the body has not answered: the send
// fails, the alert stays due and is sent again at the next firing, and the
// channel is down for the rest of the firing, so the stall costs a firing at
// most one send timeout, not one per alert (alerts-and-dashboard.md, "Where
// alerts go"; ADR 0019, "Alerting").
func TestAnNtfyAnswerWhoseBodyStallsIsNoAnswer(t *testing.T) {
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"),
		"-channel", "ntfy", "-send-timeout", stallTimeout.String()}
	var first string
	for firing := range 2 {
		r := stallingRelay(ntfyHost, true)
		asked, err := stalledFiring(t, args, firing, r)
		if err == nil || !strings.Contains(err.Error(), "ntfy") || !strings.Contains(err.Error(), "the answer could not be read in full") {
			t.Errorf("firing %d: err = %v, want an incomplete ntfy answer", firing, err)
		}
		// A stalled body is no answer: the same alert is asked for again.
		if firing == 0 {
			first = asked
		} else if asked != first {
			t.Errorf("firing 1 asked ntfy for %q, want the unanswered %q again", asked, first)
		}
	}
}
