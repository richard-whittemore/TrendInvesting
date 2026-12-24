package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// slowServer is a channel endpoint that answers each request after delay:
// an HTTP 500 to the first when failFirst, else a 2xx carrying Pushover's
// acknowledgement (ntfy reads only the status). It counts the requests it
// was asked and the ones it answered before the client gave up.
func slowServer(t *testing.T, delay time.Duration, failFirst bool) (server *httptest.Server, asked, taken *atomic.Int32) {
	t.Helper()
	asked, taken = &atomic.Int32{}, &atomic.Int32{}
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := asked.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return // the client gave up: not taken
		}
		if failFirst && n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		taken.Add(1)
		_, _ = w.Write([]byte(pushoverOK))
	}))
	t.Cleanup(server.Close)
	return server, asked, taken
}

// slowFiring runs one firing against ntfy and Pushover endpoints that answer
// after delay, and returns what each channel was asked and took, and its error.
func slowFiring(t *testing.T, timeout, delay time.Duration, failFirst bool) (asked, taken map[string]int32, err error) {
	t.Helper()
	ntfy, ntfyAsked, ntfyTaken := slowServer(t, delay, failFirst)
	po, poAsked, poTaken := slowServer(t, delay, failFirst)
	secrets := map[string]string{"TI_PUSHOVER_APP_TOKEN": "app-token-secret-3", "TI_PUSHOVER_USER_KEY": "user-key-secret-8", "TI_PUSHOVER_URL": po.URL, "TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": ntfy.URL}
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,pushover", "-send-timeout", timeout.String()}
	at := t0.Add(time.Hour)
	err = run(args, env(secrets), func() time.Time { return at }, &bytes.Buffer{}, http.DefaultClient)
	return map[string]int32{"ntfy": ntfyAsked.Load(), "pushover": poAsked.Load()},
		map[string]int32{"ntfy": ntfyTaken.Load(), "pushover": poTaken.Load()}, err
}

// TestAHealthyChannelTakesEveryAlertOfAFiring: a channel that answers every
// request in time is sent every alert of the firing, however long they take
// together; only a request that gets no answer stops the channel for the rest
// of the firing (alerts-and-dashboard.md, "Where alerts go").
func TestAHealthyChannelTakesEveryAlertOfAFiring(t *testing.T) {
	const timeout, delay = 300 * time.Millisecond, 200 * time.Millisecond
	_, want, _ := slowFiring(t, timeout, 0, false)
	for channel, n := range want {
		if time.Duration(n)*delay <= timeout {
			t.Fatalf("the firing sends %s only %d alerts: too few to take longer than one %s send timeout together", channel, n, timeout)
		}
	}
	_, taken, err := slowFiring(t, timeout, delay, false)
	if err != nil {
		t.Errorf("err = %v, want every alert delivered", err)
	}
	for channel, n := range want {
		if taken[channel] != n {
			t.Errorf("%s took %d of the firing's %d alerts; a channel that answers in time must be sent them all", channel, taken[channel], n)
		}
	}
}

// TestAnErrorAnswerDoesNotStopTheChannel: an HTTP error answer fails that one
// message, never the channel: its other alerts in the firing are still sent
// (alerts-and-dashboard.md, "Where alerts go").
func TestAnErrorAnswerDoesNotStopTheChannel(t *testing.T) {
	const timeout, delay = 300 * time.Millisecond, 200 * time.Millisecond
	_, want, _ := slowFiring(t, timeout, 0, false)
	asked, taken, err := slowFiring(t, timeout, delay, true)
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("err = %v, want the one message's HTTP 500 named", err)
	}
	for channel, n := range want {
		if asked[channel] != n || taken[channel] != n-1 {
			t.Errorf("%s was asked %d and took %d of the firing's %d alerts; after one HTTP 500 it must still be sent the other %d", channel, asked[channel], taken[channel], n, n-1)
		}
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
