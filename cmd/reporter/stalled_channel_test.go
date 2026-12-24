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
