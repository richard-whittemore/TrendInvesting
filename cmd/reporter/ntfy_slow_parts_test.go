package main

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// paced answers every request 200 OK after the next delay in its list (zero
// once the list is used up) and keeps each request's title.
type paced struct {
	mu     sync.Mutex
	delays []time.Duration
	titles []string
}

func (p *paced) RoundTrip(req *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, req.Body)
	p.mu.Lock()
	var d time.Duration
	if len(p.delays) > 0 {
		d, p.delays = p.delays[0], p.delays[1:]
	}
	p.titles = append(p.titles, req.Header.Get("Title"))
	p.mu.Unlock()
	time.Sleep(d)
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
}

// A multi-part ntfy message that has started is finished within its own
// deadline even when one of its parts is the channel's second slow answer:
// the slow-answer stop applies between alerts, never inside one, so the owner
// is never sent the same first part again and again. The next alert is not
// tried (alerts-and-dashboard.md, "Where alerts go").
func TestASlowPartFinishesItsMessageThenStopsTheChannel(t *testing.T) {
	const timeout = 1 * time.Second
	const slow = 600 * time.Millisecond
	p := &paced{delays: []time.Duration{slow, slow}}
	n := ntfySender{server: "https://ntfy.private.test", topic: "t", client: &http.Client{Transport: p, Timeout: timeout}, down: newChannelDown("ntfy")}
	if err := n.send(report.Alert{Title: "first", Body: "short"}, 0); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", ntfyMessageLimit+10)
	if err := n.send(report.Alert{Title: "second", Body: long}, 0); err != nil {
		t.Fatalf("the started message must finish: %v", err)
	}
	err := n.send(report.Alert{Title: "third", Body: "short"}, 0)
	if err == nil || !strings.Contains(err.Error(), "not tried: ntfy answered slowly or unsuccessfully twice") {
		t.Errorf("err = %v, want the next alert not tried", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.titles) != 3 || !strings.HasPrefix(p.titles[1], "second (1/") || !strings.HasPrefix(p.titles[2], "second (2/") {
		t.Errorf("requests = %q, want first then both parts of second", p.titles)
	}
}
