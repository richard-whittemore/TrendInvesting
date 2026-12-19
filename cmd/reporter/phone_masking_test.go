package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// singlePushoverForm reads the one request for a page (alerts-and-dashboard.md,
// "Pushover details"). The relay records the Title header before the body.
func singlePushoverForm(t *testing.T, r *relay) url.Values {
	t.Helper()
	push := r.to("api.pushover.net")
	if len(push) != 1 {
		t.Fatalf("got %d Pushover copies, want one", len(push))
	}
	_, body, ok := strings.Cut(push[0], "\n")
	if !ok {
		t.Fatalf("missing Pushover form in %q", push[0])
	}
	form, err := url.ParseQuery(body)
	if err != nil {
		t.Fatal(err)
	}
	return form
}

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
		Title:      account + ": reconciliation unexplained (morning:r)",
		Body:       "The account " + account + " differs from " + other + " by $12,345.67. This alert repeats until you acknowledge it; acknowledge with alert key: " + key,
		PublicBody: "The account " + account + " differs. This alert repeats until you acknowledge it; acknowledge with alert key: " + key,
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
		ntfy := r.to("ntfy.example")
		if len(ntfy) != 1 {
			t.Fatalf("public=%v: got %d ntfy copies, want one", public, len(ntfy))
		}
		form := singlePushoverForm(t, r)
		for channel, payload := range map[string]string{"ntfy": ntfy[0], "pushover": form.Get("title") + "\n" + form.Get("message")} {
			if strings.Contains(payload, account) || strings.Contains(payload, other) {
				t.Errorf("public=%v: the %s copy carries an IBKR account number", public, channel)
			}
			if !strings.Contains(payload, report.Redacted) {
				t.Errorf("public=%v: the %s copy lacks the redaction marker", public, channel)
			}
		}
		// Through a public relay the ntfy copy is the public body, masked,
		// and never the private body's text with its balance figures.
		publicCopy := "The account " + report.Redacted + " differs."
		if public && (!strings.Contains(ntfy[0], publicCopy) || strings.Contains(ntfy[0], "$12,345.67") || strings.Contains(ntfy[0], "differs from")) {
			t.Errorf("public=true: the public relay was not sent the masked public body alone: %q", ntfy[0])
		}
		if !public && !strings.Contains(ntfy[0], "differs from "+report.Redacted+" by $12,345.67") {
			t.Errorf("public=false: the private relay was not sent the masked private body: %q", ntfy[0])
		}
		if !strings.HasSuffix(ntfy[0], `This alert repeats until you acknowledge it. Find the full key on the server as described in "Account numbers on the phone". Alert key: [redacted]`) {
			t.Errorf("public=%v: want a masked key and instructions to find it on the server, got %q", public, ntfy[0])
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

// TestKeysThatDifferOnlyByAccountStayDistinctInTheDeliveryState sends two
// repeating alerts whose keys differ only by their account number through the
// reporter's delivery path (deliver): both phone copies carry the same
// redaction marker, but the state that times repeats and stops them keeps
// each full key, so one alert's delivery never stands in for the other's and
// each repeats on its own (ADR 0028). The numbers are synthetic.
func TestKeysThatDifferOnlyByAccountStayDistinctInTheDeliveryState(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	senders := []sender{
		ntfySender{server: "https://ntfy.example", topic: "t", client: client},
		&pushoverSender{url: "https://api.pushover.net/1/messages.json", token: "t", user: "u", client: client},
	}
	seen, sent, repeats := map[string]bool{}, map[string]time.Time{}, map[string]int{}
	record := func() error { return nil }
	every := 30 * time.Minute
	start := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	var keys []string
	for i, account := range []string{"DU0000001", "DU0000002"} {
		key := "engine-state:halted:" + account + "@" + account
		keys = append(keys, key)
		a := report.Alert{Key: key, AccountID: account, Severity: report.Urgent, Repeat: true,
			Title: account + ": Halted", Body: "acknowledge with alert key: " + key}
		if err := deliver(senders, a, seen, sent, repeats, start.Add(time.Duration(i)*10*time.Minute), every, record, nil); err != nil {
			t.Fatal(err)
		}
	}
	if keys[0] == keys[1] {
		t.Fatal("the fixture's keys must differ")
	}
	for _, channel := range []string{"ntfy", "pushover"} {
		for _, key := range keys {
			if !seen[channelKey(channel, key)] || sent[channelKey(channel, key)].IsZero() {
				t.Errorf("the %s state lacks the full key %q", channel, key)
			}
		}
		if sent[channelKey(channel, keys[0])].Equal(sent[channelKey(channel, keys[1])]) {
			t.Errorf("the %s state times both alerts as one", channel)
		}
		if seen[channelKey(channel, report.Redacted)] {
			t.Errorf("the %s state recorded the phone copy's marker as a key", channel)
		}
	}
	if got := len(r.to("ntfy.example")); got != 2 {
		t.Fatalf("want two ntfy copies, one per alert, got %d", got)
	}
	// The first alert is due again first: its repeat follows its own time,
	// not the second alert's later delivery.
	at := start.Add(every)
	if !report.Due(report.Alert{Key: keys[0], Repeat: true}, seen[channelKey("ntfy", keys[0])], sent[channelKey("ntfy", keys[0])], at, every) ||
		report.Due(report.Alert{Key: keys[1], Repeat: true}, seen[channelKey("ntfy", keys[1])], sent[channelKey("ntfy", keys[1])], at, every) {
		t.Error("the two alerts do not repeat on their own times")
	}
}

// TestPushoverSelectsTheInstructionBeforeMaskingAndPagesOnlyForAction
// checks ADR 0028 and alerts-and-dashboard.md, "Action needed or for information".
// Masking does not change the instruction for the reporter's usual titles
// and keys. The synthetic reconciliation key spans fixed title text too,
// so masking it first loses the match. Severity and attention are unchanged.
func TestPushoverSelectsTheInstructionBeforeMaskingAndPagesOnlyForAction(t *testing.T) {
	const account = "DU0000001"
	const embeddedKey = account + ": reconciliation"
	for _, tc := range []struct {
		alert                 report.Alert
		instruction, priority string
	}{
		{
			report.Alert{Key: embeddedKey, Kind: report.KindReconciliation, AccountID: account, Severity: report.Urgent, Repeat: true,
				Title: embeddedKey + " unexplained (morning:r)"},
			`Follow docs/runbooks/reconciliation.md, "First, in every case".`, "2",
		},
		{
			report.Alert{Key: "engine-state:halted:reconciliation-unverifiable:||:2026-12-18T15:00:00Z@" + account,
				Kind: report.KindHalted, AccountID: account, Severity: report.Urgent, Repeat: true,
				Title: account + ": engine halted (reconciliation-unverifiable)"},
			`Run operator acknowledge with the full key (if the phone shows [redacted], follow "Account numbers on the phone" to find it on the server), then follow the halted-account runbook.`, "2",
		},
		{
			report.Alert{Key: "gateway-logged-out:host", Kind: report.KindGatewayLoggedOut, AccountID: "host", Severity: report.Urgent, Repeat: true,
				Title: "host: IB Gateway is logged out"},
			`Check the selected login on IBKR's website, log out of any other session with the paper username; only if the Gateway's journal says login retries stopped, delete /var/lib/ti-gateway/login-failures; then run sudo systemctl restart ti-gateway (server, "The Gateway is logged out").`, "2",
		},
		{
			report.Alert{Key: "reconciliation:reconciliation-result:" + account + ":r@" + account,
				Kind: report.KindReconciliation, AccountID: account, Severity: report.Urgent, NoAction: true, Standing: true,
				Title: account + ": reconciliation pending-cash-read (close:r)"},
			`Nothing now, if you moved money that day; otherwise check IBKR's activity for the transfer (docs/manual/reconciliation.md, "A deposit or withdrawal you make").`, "1",
		},
	} {
		a := tc.alert
		if a.Key == embeddedKey && report.WhatToDoAbout(phoneCopy(a)) == report.WhatToDoAbout(a) {
			t.Fatal("masking the embedded key must change the title match")
		}
		r := &relay{sent: map[string][]string{}}
		p := &pushoverSender{url: "https://api.pushover.net/1/messages.json", token: "t", user: "u", client: &http.Client{Transport: r}}
		if err := p.send(a, 0); err != nil {
			t.Fatal(err)
		}
		form := singlePushoverForm(t, r)
		parts := strings.Split(form.Get("message"), "\n\n")
		if len(parts) != 4 || parts[1] != tc.instruction {
			t.Errorf("%q: want instruction %q, got page %q", a.Title, tc.instruction, form.Get("message"))
		}
		if got := form.Get("priority"); got != tc.priority {
			t.Errorf("%q: priority %q, want %q", a.Title, got, tc.priority)
		}
	}
}

// TestAccountNumbersAreMaskedWhenTheKeyCarriesNone checks that an alert whose
// key names no account still has every account number in its title, body,
// public body and account masked on both channels (ADR 0028).
func TestAccountNumbersAreMaskedWhenTheKeyCarriesNone(t *testing.T) {
	const account = "U0000003"
	a := report.Alert{Key: "heartbeat:boost", AccountID: account, Severity: report.Urgent,
		Title: account + ": no engine heartbeat", Body: "The account " + account + " sent no heartbeat.",
		PublicBody: "The account " + account + " sent none."}
	for _, public := range []bool{false, true} {
		r := &relay{sent: map[string][]string{}}
		client := &http.Client{Transport: r}
		if err := (ntfySender{server: "https://ntfy.example", topic: "t", client: client, public: public}).send(a, 0); err != nil {
			t.Fatal(err)
		}
		p := &pushoverSender{url: "https://api.pushover.net/1/messages.json", token: "t", user: "u", client: client}
		if err := p.send(a, 0); err != nil {
			t.Fatal(err)
		}
		ntfy := r.to("ntfy.example")
		if len(ntfy) != 1 {
			t.Fatalf("public=%v: got %d ntfy copies, want one", public, len(ntfy))
		}
		form := singlePushoverForm(t, r)
		if got := form.Get("message"); !strings.HasSuffix(got, "\n\nAlert: heartbeat:boost ([redacted])") {
			t.Errorf("public=%v: want the full key and masked account at the end of %q", public, got)
		}
		const title = "[redacted]: no engine heartbeat"
		body := "The account [redacted] sent no heartbeat."
		if public {
			body = "The account [redacted] sent none."
		}
		if ntfy[0] != title+"\n"+body {
			t.Errorf("public=%v: unexpected ntfy copy %q", public, ntfy[0])
		}
		if form.Get("title") != title || !strings.HasPrefix(form.Get("message"), title+"\n\n") || strings.Contains(form.Get("message"), account) {
			t.Errorf("public=%v: unexpected Pushover title %q or message %q", public, form.Get("title"), form.Get("message"))
		}
	}
}
