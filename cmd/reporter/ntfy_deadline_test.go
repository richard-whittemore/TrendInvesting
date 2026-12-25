package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestAMultipartNtfyMessageHasOneDeadlineForAllItsParts checks that ntfy's
// shared deadline cuts the send short and the incidents channel still pages
// (ADR 0019, "Alerting"). Each part fits within a second on its own, but
// the server cannot receive all eight in that time at 300ms per response.
func TestAMultipartNtfyMessageHasOneDeadlineForAllItsParts(t *testing.T) {
	const parts = 8
	const perPart, timeout = 300 * time.Millisecond, time.Second
	var received atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(perPart):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	var paged atomic.Int32
	pd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paged.Add(1)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"status":"success"}`))
	}))
	defer pd.Close()
	client := &http.Client{Timeout: timeout}
	senders := []sender{
		ntfySender{server: slow.URL, topic: "t", client: client},
		incidentsSender{url: pd.URL, client: client},
	}
	a := report.Alert{Key: "k", Title: "joint: engine degraded", Body: strings.Repeat("x", parts*ntfyMessageLimit), Severity: report.Urgent}
	seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
	err := deliver(senders, a, seen, sent, repeats, time.Now(), time.Hour, func() error { return nil }, nil)
	if err == nil || !strings.Contains(err.Error(), "ntfy") {
		t.Errorf("a message not sent within the send timeout must fail the ntfy channel: %v", err)
	}
	if seen[channelKey("ntfy", "k")] {
		t.Error("a message cut off by the deadline was recorded as taken by ntfy")
	}
	if paged.Load() != 1 || !seen[channelKey("incidents", "k")] {
		t.Errorf("the incidents channel took the alert %d time(s); the ntfy deadline must not hold it back", paged.Load())
	}
	// Part k reaches the server no earlier than k*perPart after the send
	// begins, so one shared deadline lets at most timeout/perPart+1 parts
	// start. A slower machine starts fewer. A deadline per part starts all
	// eight, and a shared one longer than most*perPart can start more than
	// most, though HTTP and scheduling overhead may still let a deadline just
	// over that expire before the fifth request arrives; a shorter overrun may
	// go undetected here (see TestEveryPartOfAMultipartNtfyMessageCarriesTheSameDeadline).
	most := int32(timeout/perPart) + 1
	if got := received.Load(); got < 1 || got > most {
		t.Errorf("ntfy received %d of %d parts, want 1 to %d within one %s deadline", got, parts, most, timeout)
	}
}
