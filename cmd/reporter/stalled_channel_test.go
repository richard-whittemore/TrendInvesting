package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// stalledServer is a channel endpoint that takes each request and never
// answers it, until the client gives up; it counts the requests.
func stalledServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var asked atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	return server, &asked
}

// TestAStalledChannelSpendsAtMostOneSendTimeoutPerFiring: a channel that
// takes each request and never answers is given at most one send timeout of
// the firing in all, so the other channel is sent every alert at once and the
// firing ends well within the unit's TimeoutStartSec, at every firing while
// the stall lasts; the stalled channel's alerts stay due and it is asked again
// at the next firing (alerts-and-dashboard.md, "Where alerts go";
// ADR 0019, "Alerting": one channel's fault must not silence another).
func TestAStalledChannelSpendsAtMostOneSendTimeoutPerFiring(t *testing.T) {
	const timeout = 400 * time.Millisecond
	for _, stalled := range []string{"ntfy", "pushover"} {
		t.Run("stalled "+stalled, func(t *testing.T) {
			stall, asked := stalledServer(t)
			po := &pushover{status: http.StatusOK, body: pushoverOK}
			n := &ntfyRecorder{}
			poURL := httptest.NewServer(http.HandlerFunc(po.handler))
			defer poURL.Close()
			ntfyURL := httptest.NewServer(http.HandlerFunc(n.handler))
			defer ntfyURL.Close()
			secrets := map[string]string{"TI_PUSHOVER_APP_TOKEN": "app-token-secret-3", "TI_PUSHOVER_USER_KEY": "user-key-secret-8", "TI_PUSHOVER_URL": poURL.URL, "TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": ntfyURL.URL}
			if stalled == "ntfy" {
				secrets["TI_NTFY_SERVER"] = stall.URL
			} else {
				secrets["TI_PUSHOVER_URL"] = stall.URL
			}
			dir := t.TempDir()
			args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,pushover", "-send-timeout", timeout.String()}
			working := func() int {
				if stalled == "ntfy" {
					return len(po.received())
				}
				titles, _ := n.posted()
				return len(titles)
			}
			for firing := range 2 {
				before := asked.Load()
				at := t0.Add(time.Hour + time.Duration(firing)*5*time.Minute)
				begun := time.Now()
				err := run(args, env(secrets), func() time.Time { return at }, &bytes.Buffer{}, http.DefaultClient)
				took := time.Since(begun)
				if err == nil || !strings.Contains(err.Error(), stalled) {
					t.Errorf("firing %d: err = %v, want the stalled %s channel named", firing, err, stalled)
				}
				if got := asked.Load() - before; got != 1 {
					t.Errorf("firing %d: the stalled %s channel was asked %d times; after one send timeout it must not be asked again in the firing", firing, stalled, got)
				}
				// One send timeout, plus room for a slow machine, and well
				// under two: a per-send bound alone spends one per alert.
				if took > timeout+timeout/2 {
					t.Errorf("firing %d took %s: the stalled %s channel spent more than one %s send timeout", firing, took, stalled, timeout)
				}
				if firing == 0 && working() == 0 {
					t.Errorf("the working channel took nothing while %s stalled", stalled)
				}
			}
		})
	}
}

// delayedRelay delays one phone channel's answers while the other works.
// A positive limit delays only the first few requests. At stallAt the
// relay waits for the request's deadline without answering.
type delayedRelay struct {
	*relay
	host          string
	delay         time.Duration
	status, limit int
	stallAt       int
}

func (r *delayedRelay) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.relay.RoundTrip(req)
	if req.URL.Host != r.host {
		return resp, err
	}
	at := len(r.to(r.host))
	if at == r.stallAt {
		_ = resp.Body.Close()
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
	systemd := newStandInSystemd(t)
	systemd.fail(phoneUnit)
	path := filepath.Join(dir, "run.log")
	writeEntriesLog(t, path, everyOrderAlertEntries(t))
	args := []string{"-journal", path, "-account", "trad-ira", "-state", filepath.Join(dir, "s.json"),
		"-channel", "ntfy,pushover", "-send-timeout", phoneTimeout.String(),
		"-units", phoneUnit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl()}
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

// Two slow answers stop only that phone channel. The unit page must
// still go out on the other one, and only untaken alerts stay due
// (alerts-and-dashboard.md, "Where alerts go"; ADR 0019, "Alerting").
func TestTwoSlowAnswersSetAsideOnlyThatChannelForOneFiring(t *testing.T) {
	at := t0.Add(25 * time.Hour)
	control := &relay{sent: map[string][]string{}}
	if err := phoneFiring(t, t.TempDir(), at, control); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		channel, slow, healthy string
		status                 int
	}{
		{"ntfy", ntfyHost, poHost, http.StatusOK},
		{"pushover", poHost, ntfyHost, http.StatusOK},
		{"ntfy", ntfyHost, poHost, http.StatusBadGateway},
		{"pushover", poHost, ntfyHost, http.StatusGatewayTimeout},
	} {
		t.Run(fmt.Sprintf("%s %d", tc.channel, tc.status), func(t *testing.T) {
			want := phoneTitles(t, control, tc.slow)
			healthy := phoneTitles(t, control, tc.healthy)
			if len(want) < 5 || count(healthy, phoneUnit+" failed") != 1 {
				t.Fatalf("need a backlog and a failed-unit page, got %v and %v", want, healthy)
			}
			dir := t.TempDir()
			r := &delayedRelay{relay: &relay{sent: map[string][]string{}}, host: tc.slow, delay: 200 * time.Millisecond, status: tc.status}
			begun := time.Now()
			err := phoneFiring(t, dir, at, r)
			if took := time.Since(begun); took > 3*phoneTimeout {
				t.Errorf("firing took %s, want two slow answers plus room for the unit check", took)
			}
			if err == nil || !strings.Contains(err.Error(), "not tried: "+tc.channel+" answered slowly twice") {
				t.Errorf("err = %v, want the reason later requests were not tried", err)
			}
			if got := phoneTitles(t, r.relay, tc.slow); !slices.Equal(got, want[:2]) {
				t.Errorf("slow channel got %v, want only %v", got, want[:2])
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
			if got := phoneTitles(t, next, tc.slow); !slices.Equal(got, want) || len(next.to(tc.healthy)) != 0 {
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
		if err == nil || !strings.Contains(err.Error(), "not tried: pushover answered slowly twice") {
			t.Errorf("err = %v, want no further requests", err)
		}
	}
	if got := len(r.to(poHost)); got != 3 {
		t.Errorf("Pushover got %d requests, want 3", got)
	}
}

// TestAnNtfyAnswerWhoseBodyStallsIsNoAnswer: an ntfy server that sends a 200
// status line and then never finishes the body has not answered: the send
// fails, the alert stays due and is sent again at the next firing, and the
// channel is down for the rest of the firing, so the stall costs a firing at
// most one send timeout, not one per alert (alerts-and-dashboard.md, "Where
// alerts go"; ADR 0019, "Alerting").
func TestAnNtfyAnswerWhoseBodyStallsIsNoAnswer(t *testing.T) {
	const timeout = 400 * time.Millisecond
	var asked atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	secrets := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL}
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-send-timeout", timeout.String()}
	for firing := range 2 {
		before := asked.Load()
		at := t0.Add(time.Hour + time.Duration(firing)*5*time.Minute)
		begun := time.Now()
		err := run(args, env(secrets), func() time.Time { return at }, &bytes.Buffer{}, http.DefaultClient)
		took := time.Since(begun)
		if err == nil || !strings.Contains(err.Error(), "ntfy") {
			t.Errorf("firing %d: err = %v, want the ntfy channel named: a stalled body is no answer, not a delivery", firing, err)
		}
		// Asked again at the second firing: the alert was not recorded as
		// delivered and stays due.
		if got := asked.Load() - before; got != 1 {
			t.Errorf("firing %d: ntfy was asked %d times, want exactly 1: once its body stalls it must not be asked again in the firing, and the alert stays due for the next", firing, got)
		}
		if took > timeout+timeout/2 {
			t.Errorf("firing %d took %s: a stalled ntfy body spent more than one %s send timeout", firing, took, timeout)
		}
	}
}
