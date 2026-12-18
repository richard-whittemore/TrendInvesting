package main

import (
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/richard-whittemore/TrendInvesting/cmd/internal/alertalias"
	"github.com/richard-whittemore/TrendInvesting/cmd/internal/aliastest"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// posts is a channel that records each ntfy post's title and body and takes
// it.
type posts struct{ titles, bodies []string }

func (p *posts) RoundTrip(req *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(req.Body)
	p.titles = append(p.titles, req.Header.Get("Title"))
	p.bodies = append(p.bodies, string(body))
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
}

// TestAnNtfyMessageOverTheServersLimitIsSentInNumberedParts: ntfy takes a
// message of at most 4096 bytes (its message-size-limit), so a longer one,
// such as an engine state naming many instruments, is sent as numbered parts
// that together are the whole message, each a whole UTF-8 text, rather than
// failing the channel and never reaching the owner (ADR 0019, "Alerting").
func TestAnNtfyMessageOverTheServersLimitIsSentInNumberedParts(t *testing.T) {
	p := &posts{}
	n := ntfySender{server: "https://ntfy.private.test", topic: "t", client: &http.Client{Transport: p}}
	body := strings.Repeat("Degraded on SPY, TLT and GLD — check each at the broker.\n", 200)
	if err := n.send(report.Alert{Key: "k", Title: "joint: engine degraded", Body: body, Severity: report.Urgent}, 0); err != nil {
		t.Fatal(err)
	}
	if len(p.bodies) < 2 {
		t.Fatalf("a %d-byte message went in %d post(s)", len(body), len(p.bodies))
	}
	for i, b := range p.bodies {
		if len(b) > 4096 || !utf8.ValidString(b) {
			t.Errorf("part %d is %d bytes (limit %d) or not whole UTF-8", i+1, len(b), 4096)
		}
		if want := "joint: engine degraded (" + strconv.Itoa(i+1) + "/" + strconv.Itoa(len(p.bodies)) + ")"; p.titles[i] != want {
			t.Errorf("part %d is titled %q, want %q", i+1, p.titles[i], want)
		}
	}
	if got := strings.Join(p.bodies, ""); got != body {
		t.Error("the parts together are not the whole message")
	}

	short := &posts{}
	n.client = &http.Client{Transport: short}
	if err := n.send(report.Alert{Key: "k", Title: "joint: engine halted", Body: "short"}, 0); err != nil {
		t.Fatal(err)
	}
	if len(short.bodies) != 1 || short.titles[0] != "joint: engine halted" {
		t.Errorf("a message within the limit is one post with its own title: %q", short.titles)
	}
}

func TestNtfyKeepsAcknowledgementTogether(t *testing.T) {
	const alias = "ack:ab123456789012345678901234567890"
	const line = "acknowledge with alert key: " + alias
	for i := 1; i < len(line); i++ {
		body := strings.Repeat("x", ntfyMessageLimit-i) + line
		parts := splitMessage(body, ntfyMessageLimit)
		if len(parts) != 2 || !strings.HasSuffix(parts[1], line) || strings.Join(parts, "") != body || len(parts[0]) > ntfyMessageLimit || len(parts[1]) > ntfyMessageLimit {
			t.Errorf("split the acknowledgement after byte %d", i)
		}
	}
}

// TestNtfyKeepsTheRepeatInstructionWithItsAlias exercises the actual
// delivery copy with a long detail (manual "Repeated until you acknowledge it").
func TestNtfyKeepsTheRepeatInstructionWithItsAlias(t *testing.T) {
	const account = "DU0000001"
	const key = "reconciliation:r@" + account
	const instruction = "This alert repeats until you acknowledge it; acknowledge with alert key: "
	binding := alertalias.Bind(key, [16]byte{1})
	alias := binding.Alias()
	state := filepath.Join(t.TempDir(), "state")
	aliastest.Write(t, state+".aliases.json", `{"`+key+`":"`+string(binding)+`"}`)
	for _, extra := range []string{"", strings.Repeat("x", ntfyMessageLimit)} {
		p := &posts{}
		n := ntfySender{server: "https://ntfy.private.test", topic: "t", client: &http.Client{Transport: p}, notifications: notificationSettings{account: account, instance: "boost", state: state}}
		body := strings.Repeat("x", ntfyMessageLimit-len(instruction)-7) + instruction + key + extra
		a := report.Alert{AccountID: account, Key: key, Kind: report.KindReconciliation, Repeat: true, Body: body}
		if err := n.send(a, 0); err != nil {
			t.Fatal(err)
		}
		if len(p.bodies) < 2 || !strings.HasPrefix(p.bodies[1], instruction+alias) || strings.Join(p.bodies, "") != strings.ReplaceAll(body, key, alias) {
			t.Errorf("split or mangled repeat instruction with %d trailing bytes", len(extra))
		}
	}
}

func TestNtfyKeepsOrderReferenceTogether(t *testing.T) {
	const ref = "ord:0123456789abcdef0123456789abcdef"
	for i := 1; i < len(ref); i++ {
		body := strings.Repeat("x", ntfyMessageLimit-i) + ref + " check all orders"
		parts := splitMessage(body, ntfyMessageLimit)
		if len(parts) != 2 || !strings.HasPrefix(parts[1], ref) || strings.Join(parts, "") != body || len(parts[0]) > ntfyMessageLimit || len(parts[1]) > ntfyMessageLimit {
			t.Errorf("split the order reference after byte %d", i)
		}
	}
}
