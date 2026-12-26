package main

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// roundTripFunc is an http.RoundTripper that is a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestEveryPartOfAMultipartNtfyMessageCarriesTheSameDeadline checks, on fake
// time, that all parts of one message share one absolute deadline, exactly one
// send timeout after the send begins (ADR 0019, "Alerting"). The stand-in
// transport answers each part after a fixed delay and honours the request's
// context, so the result does not depend on the wall clock and catches an
// overrun far smaller than the wall-clock count check in
// TestAMultipartNtfyMessageHasOneDeadlineForAllItsParts.
func TestEveryPartOfAMultipartNtfyMessageCarriesTheSameDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const parts = 8
		const perPart, timeout = 300 * time.Millisecond, time.Second
		var mu sync.Mutex
		var deadlines []time.Time
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			d, ok := r.Context().Deadline()
			if !ok {
				t.Error("a part was sent with no deadline")
			}
			mu.Lock()
			deadlines = append(deadlines, d)
			mu.Unlock()
			if r.Body != nil {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			select {
			case <-time.After(perPart):
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		})
		n := ntfySender{server: "http://ntfy.invalid", topic: "t", client: &http.Client{Timeout: timeout, Transport: transport}}
		a := report.Alert{Key: "k", Title: "joint: engine degraded", Body: strings.Repeat("x", parts*ntfyMessageLimit), Severity: report.Urgent}
		begin := time.Now()
		if err := n.send(a, 0); err == nil {
			t.Fatal("a message not sent within the send timeout must fail")
		}
		want := begin.Add(timeout)
		if len(deadlines) < 2 {
			t.Fatalf("only %d part(s) reached the transport; the check needs a second part to compare", len(deadlines))
		}
		for i, d := range deadlines {
			if !d.Equal(want) {
				t.Errorf("part %d has deadline %s after the send began, want exactly %s", i+1, d.Sub(begin), timeout)
			}
		}
		// On fake time part k starts at (k-1)*perPart, so exactly these start
		// before the deadline.
		if got, most := len(deadlines), int(timeout/perPart)+1; got != most {
			t.Errorf("%d parts started within one %s deadline, want %d", got, timeout, most)
		}
	})
}
