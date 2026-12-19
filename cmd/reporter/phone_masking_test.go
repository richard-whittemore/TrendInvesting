package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestEveryPhoneCopyIsMaskedAtTheSendBoundary checks what leaves the reporter
// through ntfy and Pushover: no IBKR account number in the title, the body,
// the public body or the alert key, and a key that carries one is replaced
// whole by the redaction marker (ADR 0028; docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone"). The fixture's numbers are synthetic.
func TestEveryPhoneCopyIsMaskedAtTheSendBoundary(t *testing.T) {
	const account, other = "DU0000001", "U0000002"
	key := "reconciliation:reconciliation-result:" + account + ":r@" + account
	a := report.Alert{
		Key: key, AccountID: account, Severity: report.Urgent, Repeat: true,
		Title:      account + ": reconciliation unexplained",
		Body:       "The account " + account + " differs from " + other + ". Acknowledge with alert key: " + key,
		PublicBody: "The account " + account + " differs. Acknowledge with alert key: " + key,
	}
	for _, public := range []bool{false, true} {
		r := &relay{sent: map[string][]string{}}
		client := &http.Client{Transport: r}
		n := ntfySender{server: "https://ntfy.example", topic: "t", client: client, public: public}
		if err := n.send(a, 0); err != nil {
			t.Fatal(err)
		}
		p := &pushoverSender{url: "https://api.pushover.net/1/messages.json", token: "t", user: "u", client: client}
		if err := p.send(a, 0); err != nil {
			t.Fatal(err)
		}
		ntfy, push := r.to("ntfy.example"), r.to("api.pushover.net")
		if len(ntfy) != 1 || len(push) != 1 {
			t.Fatalf("public=%v: want one copy per channel, got %d and %d", public, len(ntfy), len(push))
		}
		form, err := url.ParseQuery(strings.TrimSpace(strings.SplitN(push[0], "\n", 2)[1]))
		if err != nil {
			t.Fatal(err)
		}
		for channel, payload := range map[string]string{"ntfy": ntfy[0], "pushover": form.Get("title") + "\n" + form.Get("message")} {
			if strings.Contains(payload, account) || strings.Contains(payload, other) {
				t.Errorf("public=%v: the %s copy carries an IBKR account number", public, channel)
			}
			if !strings.Contains(payload, report.Redacted) {
				t.Errorf("public=%v: the %s copy lacks the redaction marker", public, channel)
			}
		}
		if !strings.HasSuffix(ntfy[0], "alert key: "+report.Redacted) {
			t.Errorf("public=%v: the ntfy key was not replaced whole by the marker", public)
		}
		if !strings.HasSuffix(form.Get("message"), "Alert: "+report.Redacted+" ("+report.Redacted+")") {
			t.Errorf("public=%v: the Pushover key and account were not replaced by the marker", public)
		}
	}
	if a.Key != key || !strings.Contains(a.Title, account) {
		t.Error("masking changed the caller's alert: the local key identifies deliveries and repeats")
	}
}

// TestAPhoneKeyWithoutAnAccountIsKept keeps a key that names no account, so
// the phone copy still says which alert it is (ADR 0028).
func TestAPhoneKeyWithoutAnAccountIsKept(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	n := ntfySender{server: "https://ntfy.example", topic: "t", client: &http.Client{Transport: r}}
	a := report.Alert{Key: "heartbeat:boost", AccountID: "boost", Severity: report.Urgent, Title: "boost: no engine heartbeat", Body: "acknowledge with alert key: heartbeat:boost"}
	if err := n.send(a, 0); err != nil {
		t.Fatal(err)
	}
	if got := r.to("ntfy.example"); len(got) != 1 || !strings.HasSuffix(got[0], "alert key: heartbeat:boost") || strings.Contains(got[0], report.Redacted) {
		t.Errorf("a key with no account was changed: %q", got)
	}
}
