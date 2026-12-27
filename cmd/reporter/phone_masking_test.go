package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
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
		if !strings.HasSuffix(ntfy[0], `This alert repeats until you acknowledge it. Find the full key on the server (alerts and dashboard, "Account numbers on the phone"). Alert key: [redacted]`) {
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

// Quoting a malformed order ID puts the n of the newline escape next to
// the account number. Neither ntfy route may disclose it (ADR 0028).
func TestUnreadVenueReportMasksEscapedAccount(t *testing.T) {
	checkEscapedOrderAccount(t, "DU0000001", "")
}

// A quoted order ID can name a different account from the journal's (ADR 0028).
func TestUnreadVenueReportMasksAnotherEscapedAccount(t *testing.T) {
	checkEscapedOrderAccount(t, "DU0000002", "DU0000001")
}

// checkEscapedOrderAccount checks the body shared by both ntfy routes (ADR 0028).
func checkEscapedOrderAccount(t *testing.T, orderAccount, configured string) {
	t.Helper()
	a := report.UnreadReportAlerts("DU0000001", []report.UnreadReport{{
		InputID: "report-1", Type: event.OrderLifecycleEventType,
		ClientOrderID: "bad\n" + orderAccount, Reason: "invalid client order ID", At: t0,
	}})[0]
	if !strings.Contains(a.Body, `bad\n`+orderAccount) || a.PublicBody != "" {
		t.Fatal("want a quoted account in the body shared by both relays")
	}
	for _, public := range []bool{false, true} {
		r := &relay{sent: map[string][]string{}}
		n := ntfySender{server: "https://ntfy.example", topic: "t", client: &http.Client{Transport: r}, public: public, account: configured}
		if err := deliver([]sender{n}, a, map[string]bool{}, map[string]time.Time{}, map[string]int{}, time.Time{}, 0, func() error { return nil }, nil); err != nil {
			t.Fatal(err)
		}
		got := r.to("ntfy.example")
		if len(got) != 1 || strings.Contains(got[0], orderAccount) || !strings.Contains(got[0], `bad\n[redacted]`) {
			t.Errorf("public=%v: want the quoted account masked, got %q", public, got)
		}
	}
}

// Without a journal account, escaped numbers still need masking on every
// phone route, including the title that Pushover repeats (ADR 0028).
func TestPhoneMasksEscapedAccountWithoutJournal(t *testing.T) {
	const account = "U0000003"
	a := report.Alert{
		Key: "status:boost", AccountID: "boost", Severity: report.Urgent,
		Title:      `boost: order bad\n` + account,
		Body:       `private\x1f` + account,
		PublicBody: `public\u2028` + account,
	}
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	senders := []sender{
		ntfySender{server: "https://private.example", topic: "t", client: client},
		ntfySender{server: "https://public.example", topic: "t", client: client, public: true},
		&pushoverSender{url: "https://api.pushover.net/1/messages.json", token: "t", user: "u", client: client},
	}
	if err := deliver(senders, a, map[string]bool{}, map[string]time.Time{}, map[string]int{}, t0, 0, func() error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	const title = `boost: order bad\n[redacted]`
	for host, body := range map[string]string{"private.example": `private\x1f[redacted]`, "public.example": `public\u2028[redacted]`} {
		if got := r.to(host); len(got) != 1 || got[0] != title+"\n"+body {
			t.Errorf("%s: want masked title and body, got %q", host, got)
		}
	}
	form := singlePushoverForm(t, r)
	if form.Get("title") != title || !strings.HasPrefix(form.Get("message"), title+"\n\n") || strings.Contains(form.Get("message"), account) {
		t.Errorf("want the account masked throughout the Pushover page, got %q", form)
	}
}

// A Go escape ends before the next token. Other words keep their usual
// boundaries (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneAccountBoundariesAfterEscapes(t *testing.T) {
	for _, escape := range []string{`\a`, `\b`, `\f`, `\n`, `\r`, `\t`, `\v`, `\x00`, `\u200b`, `\U000e0001`, `\033`} {
		key := "order:" + escape + "DU0000002"
		body := key + " " + escape + "U0000003 prefixDU0000002 " + escape + "prefixDU0000002"
		got := phoneCopy(report.Alert{Key: key, Body: body})
		want := "[redacted] " + escape + "[redacted] prefix[redacted] " + escape + "prefix[redacted]"
		if got.Key != report.Redacted || got.Body != want {
			t.Errorf("%s: got key %q and body %q, want masked key and %q", escape, got.Key, got.Body, want)
		}
	}
}

// Escapes that strconv cannot parse, such as a JSON surrogate pair or a
// C-style escape, must not let an account number through: masking fails
// closed, and the whole run after the last backslash is masked (internal/accountid,
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountAfterUnparsableEscapes(t *testing.T) {
	for _, escape := range []string{`\ud83d\ude00`, `\U0011ffff`, `\400`, `\0`, `\e`} {
		body := "order " + escape + "DU0000002 and " + escape + "U0000003"
		got := phoneCopy(report.Alert{Body: body}).Body
		if strings.Contains(got, "DU0000002") || strings.Contains(got, "U0000003") {
			t.Errorf("%s: account number reached the phone copy: %q", escape, got)
		}
		kept := escape[:strings.LastIndex(escape, `\`)+1]
		if want := "order " + kept + "[redacted] and " + kept + "[redacted]"; got != want {
			t.Errorf("%s: got %q, want %q", escape, got, want)
		}
	}
}

// The in-word pattern finds neither a short live number, one behind two
// capitals nor one behind another letter, so after an escape only the escape
// rule masks them, whether or not the escape parses (alerts-and-dashboard.md,
// "Account numbers on the phone", internal/accountid). No account is
// configured; the numbers are synthetic.
func TestPhoneMasksOtherAccountShapesAfterEscapes(t *testing.T) {
	for _, account := range []string{"U0004", "AB00005", "X000000006"} {
		if !accountid.Is(account) || inWordAccount.MatchString(account) {
			t.Fatalf("%s: want an account number the in-word pattern does not find", account)
		}
		// Each escape maps to the part of it that stays readable: all of a
		// parsed one, and up to the last backslash of one that cannot be.
		for escape, kept := range map[string]string{
			`\n`: `\n`, `\x1f`: `\x1f`, `\u2028`: `\u2028`,
			`\e`: `\`, `\ud83d\ude00`: `\ud83d\`,
		} {
			if inWordAccount.MatchString(escape + account) {
				t.Fatalf("%s%s: want text the in-word pattern does not find", escape, account)
			}
			got := phoneCopy(report.Alert{Body: "order " + escape + account + " refused"}).Body
			if want := "order " + kept + "[redacted] refused"; got != want {
				t.Errorf("%s%s: got %q, want %q", escape, account, got, want)
			}
		}
	}
}

// An IBKR number glued inside a word, such as a delivery ID, is masked
// even when no journal has named the configured account (internal/accountid,
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountInsideWordsWithoutJournal(t *testing.T) {
	got := phoneCopy(report.Alert{Body: "delivery xDU1234567y and aU7654321b and DF0000004z"}).Body
	if want := "delivery x[redacted]y and a[redacted]b and [redacted]z"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Both phone senders mask another paper account inside a delivery ID
// while keeping ordinary host and instance labels (internal/accountid,
// docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskPaperAccountsInsideWords(t *testing.T) {
	const configured = "U0000001"
	for _, tc := range []struct{ name, delivery, want string }{
		{"DU", "xDUX12345y", "x[redacted]y"},
		{"DF_minimum", "aDFABCD7b", "a[redacted]b"},
		{"mixed_tail", "xDU0000002Z9y", "x[redacted]y"},
		{"long_DF", "xDF" + strings.Repeat("A", 31) + "1y", "x[redacted]y"},
		{"past_cap", "xDF" + strings.Repeat("A", 40) + "1y", "x[redacted]y"},
		{"capitals_then_DU", "x" + strings.Repeat("DURATION", 4) + "DU1234567y", "x[redacted]y"},
		{"capitals_then_DUX", "x" + strings.Repeat("DURATION", 4) + "DUX123456y", "x[redacted]y"},
		{"capitals_then_DF", "x" + strings.Repeat("DURATION", 4) + "DF1234567y", "x[redacted]y"},
		{"instance", "boost2worker", "boost2worker"},
		{"no_digit", "hostDUPLICATEwest1", "hostDUPLICATEwest1"},
		{"lowercase", "hostdu12345east", "hostdu12345east"},
		{"too_short", "nodeDFABC1east", "nodeDFABC1east"},
		// The documented boundaries: DU and four or more digits, DU or DF and
		// five or more capitals and digits, a live U and seven or more digits.
		{"DU_six_digits", "xDU123456y", "x[redacted]y"},
		{"DF_six_digits", "xDF123456y", "x[redacted]y"},
		{"DU_four_digits", "xDU1234y", "x[redacted]y"},
		{"DU_three_digits", "xDU123y", "xDU123y"},
		{"DF_five_digits", "xDF12345y", "x[redacted]y"},
		{"DF_four_digits", "xDF1234y", "xDF1234y"},
		{"U_six_digits", "xU123456y", "xU123456y"},
		{"U_seven_digits", "xU1234567y", "x[redacted]y"},
		{"U_eight_digits", "xU12345678y", "x[redacted]y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPhoneDelivery(t, configured, tc.delivery, tc.want)
		})
	}
}

// Both phone channels must mask the full configured number inside a delivery
// ID (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskConfiguredNineDigitAccount(t *testing.T) {
	for _, account := range []string{"DU123456789", "U123456789"} {
		t.Run(account, func(t *testing.T) {
			checkPhoneDelivery(t, account, "x"+account+"y", "x[redacted]y")
		})
	}
	// A configured prefix must not shorten the paper match (internal/accountid).
	checkPhoneDelivery(t, "DU123456789", "xDU123456789Z7y", "x[redacted]y")
}

// Both phone channels mask the union of overlapping occurrences of the
// configured account (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskOverlappingConfiguredAccounts(t *testing.T) {
	for _, tc := range []struct{ name, configured, delivery, want string }{
		{"inside_live_match", "U0123456", "xU0123456712345671y", "x[redacted]y"},
		{"self_overlap", "DU0DU0DU0", "DU0DU0DU0DU0DU0", "[redacted]"},
		{"adjacent", "X1234567", "xX1234567X1234567y", "x[redacted][redacted]y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPhoneDelivery(t, tc.configured, tc.delivery, tc.want)
		})
	}
}

// A configured account that overlaps a redacted key occurrence is masked
// whole on both phone channels, so no digit survives past the key
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskConfiguredAccountOverlappingKey(t *testing.T) {
	const configured = "U123456789"
	const text = "refusal:xU123456789y"
	a := report.Alert{
		Key: "refusal:xU12345678", AccountID: "node1", Kind: report.KindIncompleteReadDelivery,
		Title: "node1: " + text, Body: "Waiting for " + text,
	}
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	n := ntfySender{server: "https://ntfy.example", topic: "t", client: client, account: configured}
	p := &pushoverSender{url: defaultPushoverURL, token: "t", user: "u", client: client, account: configured}
	if err := n.send(a, 0); err != nil {
		t.Fatal(err)
	}
	if err := p.send(a, 0); err != nil {
		t.Fatal(err)
	}
	const title = "node1: [redacted]y"
	if got := r.to("ntfy.example"); len(got) != 1 || got[0] != title+"\nWaiting for [redacted]y" {
		t.Errorf("ntfy: want the key and account masked as one, got %q", got)
	}
	form := singlePushoverForm(t, r)
	message := form.Get("message")
	if form.Get("title") != title || !strings.HasPrefix(message, title+"\n\n") || strings.Contains(message, "9y") {
		t.Errorf("Pushover: want the key and account masked as one, got %q", form)
	}
}

// A redacted key leaves the rest of the text masked as it would be without
// the key: a whole-token account longer than the in-word live match is masked
// in full, never cut short (internal/accountid; alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestRedactedKeyMasksWholeTokenAccountInFull(t *testing.T) {
	const key = "order:DU0000001"
	for _, account := range []string{"U123456789", "U1234567890123", "DU123456789012"} {
		body := key + " and " + account
		got := phoneCopy(report.Alert{Key: key, Body: body}).Body
		if want := "[redacted] and [redacted]"; got != want {
			t.Errorf("%s: got %q, want %q", account, got, want)
		}
	}
}

// A redacted key does not change how a Go escape is read: the escape is
// skipped before account matching, so the account after it is masked and
// the escape's last hex digit is kept, as without the key (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestRedactedKeyKeepsEscapeBeforeAccount(t *testing.T) {
	const key = "order:DU0000001"
	for _, tc := range []struct{ body, want string }{
		{`\x1DU0000003`, `\x1D[redacted]`},
		{`\x1DF0000004`, `\x1D[redacted]`},
		{`\u001DU0000003`, `\u001D[redacted]`},
		{`\x1DUPLICATE`, `\x1DUPLICATE`},
	} {
		plain := phoneCopy(report.Alert{Key: "status:boost", Body: tc.body}).Body
		got := phoneCopy(report.Alert{Key: key, Body: key + " " + tc.body}).Body
		if plain != tc.want || got != report.Redacted+" "+tc.want {
			t.Errorf("%s: got %q with the key redacted and %q without, want %q", tc.body, got, plain, tc.want)
		}
	}
}

// Each occurrence of a redacted key ends a word, as the redaction marker
// does, so an account glued to either side of it is still masked in full
// (internal/accountid; alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyBoundsAdjacentAccount(t *testing.T) {
	const key = "order:DU0000001x"
	for _, account := range []string{"U12345", "AB12345", "U1234567"} {
		for _, tc := range []struct{ body, want string }{
			{key + account, "[redacted][redacted]"},
			{account + key, "[redacted][redacted]"},
			{key + account + key, "[redacted][redacted][redacted]"},
		} {
			if got := phoneCopy(report.Alert{Key: key, Body: tc.body}).Body; got != tc.want {
				t.Errorf("%q: got %q, want %q", tc.body, got, tc.want)
			}
		}
	}
}

// An account that sticks out past a redacted key occurrence is still read
// whole in the original text, so no fragment of it reaches the phone
// (internal/accountid; alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyInsideLongerAccount(t *testing.T) {
	for _, tc := range []struct{ key, body, want string }{
		{"DU76543", "see DU7654321 x", "see [redacted] x"},
		{"K-DU12345", "K-DU123456789", "[redacted]"},
		{"4567-DU55555", "DU1234567-DU55555", "[redacted]"},
		{"U1234567U1234567", "U1234567U1234567U123456789", "[redacted]"},
		{"56789U123456756789", "see AB123456789U123456756789U123456756789 now", "see [redacted] now"},
	} {
		if got := phoneCopy(report.Alert{Key: tc.key, Body: tc.body}).Body; got != tc.want {
			t.Errorf("key %q, body %q: got %q, want %q", tc.key, tc.body, got, tc.want)
		}
	}
}

func checkPhoneDelivery(t *testing.T, configured, delivery, want string) {
	t.Helper()
	a := report.Alert{
		Key: "delivery:node1", AccountID: "node1", Kind: report.KindIncompleteReadDelivery,
		Title: "node1: delivery " + delivery, Body: "Waiting for " + delivery,
	}
	r := &relay{sent: map[string][]string{}}
	client := &http.Client{Transport: r}
	n := ntfySender{server: "https://ntfy.example", topic: "t", client: client, account: configured}
	p := &pushoverSender{url: defaultPushoverURL, token: "t", user: "u", client: client, account: configured}
	if err := n.send(a, 0); err != nil {
		t.Fatal(err)
	}
	if err := p.send(a, 0); err != nil {
		t.Fatal(err)
	}
	title := "node1: delivery " + want
	if got := r.to("ntfy.example"); len(got) != 1 || got[0] != title+"\nWaiting for "+want {
		t.Errorf("ntfy: want delivery %q in title and body, got %q", want, got)
	}
	form := singlePushoverForm(t, r)
	message := form.Get("message")
	if form.Get("title") != title || !strings.HasPrefix(message, title+"\n\n") || !strings.HasSuffix(message, "Alert: delivery:node1 (node1)") {
		t.Errorf("Pushover: want delivery %q and the node1 label and key, got %q", want, form)
	}
}

// Host and instance labels can contain digits without naming an IBKR
// account (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneKeepsDigitBearingHostAndInstance(t *testing.T) {
	clock := report.ClockDriftAlert("node1", report.ClockCheck{At: t0}, 2)
	if got := phoneCopy(clock); got.AccountID != "node1" || got.Key != "clock-drift:node1" || got.Title != clock.Title {
		t.Errorf("want the host and clock key kept, got %q, %q, %q", got.AccountID, got.Key, got.Title)
	}
	instance := report.IncompleteReadUnreadableAlert("boost2", "unreadable", t0)
	if got := phoneCopy(instance, "DU0000001"); got.AccountID != "boost2" || got.Key != instance.Key || got.Title != instance.Title {
		t.Errorf("want the instance and its key kept, got %q, %q, %q", got.AccountID, got.Key, got.Title)
	}
	// A dry-run alias with digits is not an IBKR account number, so it is not
	// matched inside other words: a host, an instance or a figure holding the
	// same digits stays readable.
	alias := report.IncompleteReadUnreadableAlert("boost2", "unreadable on host0000007 after 10000007 ms", t0)
	got := phoneCopy(alias, "0000007")
	if got.AccountID != "boost2" || got.Key != alias.Key || got.Body != alias.Body || got.Title != alias.Title {
		t.Errorf("want text holding a digit-bearing alias kept, got %q, %q, %q", got.AccountID, got.Key, got.Body)
	}
}

// A configured ID that is not an IBKR account number (a dry-run alias of
// bare digits) is still masked where it stands as a whole word: only
// in-word matching is limited to account shapes (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneMasksDigitAliasAsWholeWord(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"account 0000007 failed", "account [redacted] failed"},
		{"0000007", "[redacted]"},
		{"(0000007)", "([redacted])"},
		{"host-0000007 after 10000007 ms", "host-[redacted] after 10000007 ms"},
		{"x0000007y", "x0000007y"},
	} {
		a := report.Alert{Title: tc.text, Body: tc.text, PublicBody: tc.text}
		if got := phoneCopy(a, "0000007"); got.Title != tc.want || got.Body != tc.want {
			t.Errorf("%q: want %q, got %q", tc.text, tc.want, got.Body)
		}
	}
	// The end of a parsed Go escape and each occurrence of a redacted key end
	// a word too, as for account numbers, so the alias written right beside
	// one is masked.
	for _, tc := range []struct{ key, body string }{
		{"status:boost", `bad\n0000007`},
		{"x:U1234567:x", "x:U1234567:x0000007"},
		{"x:U1234567:x", "0000007x:U1234567:x"},
	} {
		if got := phoneCopy(report.Alert{Key: tc.key, Body: tc.body}, "0000007").Body; strings.Contains(got, "0000007") {
			t.Errorf("key %q, body %q: want the alias masked, got %q", tc.key, tc.body, got)
		}
	}
	// A span masked for a known account ends a word too, so the alias
	// written right against it is masked, whichever comes first.
	for _, body := range []string{"u12345670000007", "0000007u1234567", "X12345670000007"} {
		a := report.Alert{AccountID: "u1234567", Key: "status:boost", Body: body}
		if got := phoneCopy(a, "0000007", "X1234567").Body; strings.ContainsAny(got, "0123456789") {
			t.Errorf("body %q: want every account and the alias masked, got %q", body, got)
		}
	}
}

// Non-ASCII text before a known account keeps every byte offset, so the
// account after it is masked whole in either case (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneMasksKnownAccountAfterNonASCII(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"\u00e9t\u00e9 xU0000001y", "\u00e9t\u00e9 x[redacted]y"},
		{"\u0130\u0130 xu0000001y", "\u0130\u0130 x[redacted]y"},
		// strings.ToUpper turns each two-byte long s into a one-byte S, so
		// only an offset-keeping upper-casing masks the right bytes here.
		{"\u017f\u017f xu0000001y", "\u017f\u017f x[redacted]y"},
	} {
		text, _ := strconv.Unquote(`"` + tc.text + `"`)
		want, _ := strconv.Unquote(`"` + tc.want + `"`)
		a := report.Alert{Title: text, Body: text, PublicBody: text}
		if got := phoneCopy(a, "U0000001"); got.Body != want {
			t.Errorf("%q: want %q, got %q", text, want, got.Body)
		}
	}
}

// A longer digit run after DU or U is replaced whole, with nothing left over
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksWholeDigitRunAfterAccountPrefix(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"xDU0000000123y", "x[redacted]y"},
		{"xU0000000123y", "x[redacted]y"},
		{"xDU0000000123", "x[redacted]"},
	} {
		a := report.Alert{Title: tc.text, Body: tc.text, PublicBody: tc.text}
		if got := phoneCopy(a); got.Title != tc.want || got.Body != tc.want {
			t.Errorf("%q: want %q, got %q", tc.text, tc.want, got.Body)
		}
	}
}

// A waiting delivery names the instance, but its order data can still
// contain the journal's configured account (ADR 0025, ADR 0028). A live
// number of six digits inside a word is one no pattern finds, so only the
// account the reporter passes from the journal to both senders masks it: with
// a journal naming another account it stays readable
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestInstanceAlertMasksConfiguredAccount(t *testing.T) {
	const account, delivery = "U000007", "xU000007y"
	for _, tc := range []struct{ name, configured, want string }{
		{"configured", account, "x[redacted]y"},
		{"another_account", "U0000001", delivery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath, record := filepath.Join(dir, "live.log"), filepath.Join(dir, "episode")
			writeEntriesLog(t, logPath, []journal.Entry{configurationFor(t, tc.configured)})
			writeEpisode(t, record, t0, `"`+delivery+`"`)
			r := &relay{sent: map[string][]string{}}
			args := []string{"-journal", logPath, "-state", filepath.Join(dir, "state.json"), "-account", "boost", "-incomplete-read", record, "-channel", "ntfy,pushover"}
			getenv := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_PUSHOVER_APP_TOKEN": "t", "TI_PUSHOVER_USER_KEY": "u", "TI_HEARTBEAT": "off"})
			if err := run(args, getenv, func() time.Time { return t0.Add(30 * time.Minute) }, io.Discard, &http.Client{Transport: r}); err != nil {
				t.Fatal(err)
			}
			form := singlePushoverForm(t, r)
			for channel, got := range map[string]string{"ntfy": strings.Join(r.to("ntfy.sh"), "\n"), "pushover title": form.Get("title"), "pushover message": form.Get("message")} {
				if !strings.Contains(got, "boost: delivery "+tc.want) || tc.want != delivery && strings.Contains(got, account) {
					t.Errorf("%s: want delivery %q on the instance alert, got %q", channel, tc.want, got)
				}
			}
		})
	}
}

// configurationFor is a live Boost run's configuration entry naming account,
// which must be a live number (an IBKR paper number begins DU: ADR 0027,
// "Mode binding").
func configurationFor(t *testing.T, account string) journal.Entry {
	t.Helper()
	entry := boostEntries(t, event.TradingModeLive, false)[0]
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(entry.Envelope.Payload, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.AccountID = account
	entry.Envelope = envelope(t, 1, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "cfg", t0.Add(-time.Hour), cfg)
	return entry
}

// A known number anywhere in a key hides the entire key, including
// occurrences in the text (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksEmbeddedAccountAndWholeKey(t *testing.T) {
	const account = "DU0000001"
	const key = "incident:prefix" + account + "suffix"
	const text = "x" + account + "y " + key + " U0000002"
	got := phoneCopy(report.Alert{Key: key, AccountID: account, Title: text, Body: text, PublicBody: text})
	const want = "x[redacted]y [redacted] [redacted]"
	if got.Key != report.Redacted || got.Title != want || got.Body != want || got.PublicBody != want {
		t.Errorf("embedded account or key not masked: %+v", got)
	}
}

// A sale release's page loses the order reference with its key (ADR 0028).
// The owner needs it to check the request at IBKR (ADR 0027, section 4).
func TestMaskedSaleSentPageLocatesOrderReference(t *testing.T) {
	const account = "DU0000001"
	a := report.Alert{
		Key: "sale-sent:sale-1@" + account, AccountID: account, Kind: report.KindSaleSent, Severity: report.Routine,
		Title: account + ": sale back to 98% released for sending (SPY)",
		Body:  "Check IBKR for an order whose orderRef is sale-1.",
	}
	r := &relay{sent: map[string][]string{}}
	p := &pushoverSender{url: "https://api.pushover.net/1/messages.json", token: "t", user: "u", client: &http.Client{Transport: r}}
	if err := p.send(a, 0); err != nil {
		t.Fatal(err)
	}
	form := singlePushoverForm(t, r)
	message := form.Get("message")
	if strings.Contains(form.Get("title")+message, account) || strings.Contains(message, "sale-1") || !strings.HasSuffix(message, "Alert: [redacted] ([redacted])") {
		t.Errorf("expected a masked sale page, got %q", form)
	}
	const instruction = "Find the client order ID in the full alert on your private ntfy server or the dashboard, then check IBKR for an order with that order reference."
	if !strings.Contains(message, "\n\n"+instruction+"\n\n") {
		t.Errorf("missing directions to the order reference in %q", message)
	}
}

// A failed unit names a run, while a paper heartbeat names the account
// in its key (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneKeysForFailedUnitAndPaperHeartbeat(t *testing.T) {
	at := time.Date(2026, 10, 12, 22, 0, 0, 0, time.UTC)
	unit := report.UnitFailedAlert("host", "ti-engine@boost.service", "0123456789abcdef0123456789abcdef", "stopped", at)
	heartbeat, lost, err := report.HeartbeatAlert("DU0000001", at, at.Add(48*time.Hour), 2)
	if err != nil || !lost || !strings.Contains(heartbeat.Key, heartbeat.AccountID) {
		t.Fatalf("want a paper heartbeat with the account in its key: %+v, %v", heartbeat, err)
	}
	for _, tc := range []struct {
		alert report.Alert
		want  string
	}{{unit, unit.Key}, {heartbeat, report.Redacted}} {
		r := &relay{sent: map[string][]string{}}
		p := &pushoverSender{url: "https://api.pushover.net/1/messages.json", token: "t", user: "u", client: &http.Client{Transport: r}}
		if err := p.send(tc.alert, 0); err != nil {
			t.Fatal(err)
		}
		if got := singlePushoverForm(t, r).Get("message"); !strings.Contains(got, "\n\nAlert: "+tc.want+" (") || strings.Contains(got, heartbeat.AccountID) {
			t.Errorf("want key %q, got %q", tc.want, got)
		}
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
	// The opener of a line whose page cannot say approval from this history
	// is blocked (alerts-and-dashboard.md, "Pushover details").
	const everyAlertFirst = `Read this alert and every other alert first: if any says approval from this history is blocked or "check IBKR by orderRef first", or you cannot read them all, place no order, cancel nothing, start no fresh run, never resume a stopped run or start the engine or the adapter, and once you can, check IBKR by orderRef as that alert says, then raise it; otherwise `
	const account = "DU0000001"
	const embeddedKey = account + ": reconciliation"
	for _, tc := range []struct {
		alert                 report.Alert
		instruction, priority string
	}{
		{
			report.Alert{Key: embeddedKey, Kind: report.KindReconciliation, AccountID: account, Severity: report.Urgent, Repeat: true,
				Title: embeddedKey + " unexplained (morning:r)"},
			everyAlertFirst + `follow docs/runbooks/reconciliation.md, "First, in every case".`, "2",
		},
		{
			report.Alert{Key: "engine-state:halted:reconciliation-unverifiable:||:2026-12-18T15:00:00Z@" + account,
				Kind: report.KindHalted, AccountID: account, Severity: report.Urgent, Repeat: true,
				Title: account + ": engine halted (reconciliation-unverifiable)"},
			everyAlertFirst + `run operator acknowledge with the full key, looking it up on the server if the phone shows [redacted] (alerts and dashboard, "Account numbers on the phone"), then follow the halted-account runbook.`, "2",
		},
		{
			report.Alert{Key: "gateway-logged-out:host", Kind: report.KindGatewayLoggedOut, AccountID: "host", Severity: report.Urgent, Repeat: true,
				Title: "host: IB Gateway is logged out"},
			everyAlertFirst + `check the selected login on IBKR's website, log out of any other session with the paper username; only if the Gateway's journal says login retries stopped, delete /var/lib/ti-gateway/login-failures; then run sudo systemctl restart ti-gateway (server, "The Gateway is logged out").`, "2",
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
	a := report.Alert{Key: "status:daily", AccountID: account, Severity: report.Urgent,
		Title: account + ": daily status", Body: "The account " + account + " reported no change.",
		PublicBody: "The account " + account + " reported."}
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
		if got := form.Get("message"); !strings.HasSuffix(got, "\n\nAlert: status:daily ([redacted])") {
			t.Errorf("public=%v: want the full key and masked account at the end of %q", public, got)
		}
		const title = "[redacted]: daily status"
		body := "The account [redacted] reported no change."
		if public {
			body = "The account [redacted] reported."
		}
		if ntfy[0] != title+"\n"+body {
			t.Errorf("public=%v: unexpected ntfy copy %q", public, ntfy[0])
		}
		if form.Get("title") != title || !strings.HasPrefix(form.Get("message"), title+"\n\n") || strings.Contains(form.Get("message"), account) {
			t.Errorf("public=%v: unexpected Pushover title %q or message %q", public, form.Get("title"), form.Get("message"))
		}
	}
}

// A malformed escape before a long run of DU with no digit is masked in
// linear time: a persistent record like it must not spend the reporter's
// service deadline rescanning shorter and shorter tails, and masking still
// fails closed on an account after it, masking that whole run (internal/accountid,
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksLongMalformedEscapeQuickly(t *testing.T) {
	long := `\q` + strings.Repeat("DU", 100000)
	done := make(chan report.Alert, 1)
	go func() {
		// The tail AB12345 is caught only by the malformed-escape fallback:
		// no other matcher reads it inside this word.
		done <- phoneCopy(report.Alert{Body: "delivery " + long + " and " + `\q` + strings.Repeat("DU", 50000) + "xAB12345"})
	}()
	select {
	case got := <-done:
		want := "delivery " + long + " and " + `\` + report.Redacted
		if got.Body != want {
			t.Errorf("got %.80q…, want the digit-free run kept and the run holding AB12345 masked whole", got.Body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("masking a long malformed escape took more than 10s")
	}
}

// Each redacted key occurrence's edges are word boundaries independently of
// the other occurrences, so an account that starts inside one occurrence and
// ends at the next is read whole and merges with the first occurrence into one
// redaction, and a digit-bearing run between two occurrences stays readable
// only when no account between boundaries covers it (alerts-and-dashboard.md,
// "Account numbers on the phone"; internal/accountid).
func TestRedactedKeyReadsAccountBetweenOccurrences(t *testing.T) {
	for _, tc := range []struct{ key, body, want string }{
		{"order:AB12345", "order:AB123456789order:AB12345", "[redacted][redacted]"},
		{"order:AB12345", "see order:AB123456789order:AB12345 now", "see [redacted][redacted] now"},
		{"order:AB12345", "order:AB123456order:AB12345", "[redacted][redacted]"},
		{"order:AB12345", "order:AB1234567order:AB123456order:AB12345", "[redacted][redacted][redacted]"},
		{"order:AB12345", "order:AB12345x1order:AB12345", "[redacted]x1[redacted]"},
		{"order:AB12345", "order:AB1234567890order:AB12345", "[redacted]67890[redacted]"},
		{"AB12345", "xAB12345678AB12345", "x[redacted][redacted]"},
		{"AB12345", "xAB12345U1234AB12345", "x[redacted][redacted][redacted]"},
		{"order:DU0000001", "order:DU000000123order:DU0000001", "[redacted][redacted]"},
		{"order:DU0000001", "order:DU0000001X12order:DU0000001", "[redacted][redacted]"},
	} {
		if got := phoneCopy(report.Alert{Key: tc.key, Body: tc.body}).Body; got != tc.want {
			t.Errorf("key %q, body %q: got %q, want %q", tc.key, tc.body, got, tc.want)
		}
	}
}

// The account field Pushover appends is masked like the title and body, so a
// redacted key inside it is replaced too (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestRedactedKeyIsMaskedInTheAccountField(t *testing.T) {
	got := phoneCopy(report.Alert{Key: "AB12345", AccountID: "nodeAB12345", Body: "AB12345"})
	if got.AccountID != "node"+report.Redacted {
		t.Errorf("account field %q, want the key masked: %q", got.AccountID, "node"+report.Redacted)
	}
}

// Masking one account inside a word can leave a shorter account standing as a
// whole token after the marker; an account-shaped word beside a redaction is
// masked too (internal/accountid, alerts-and-dashboard.md, "Account numbers
// on the phone").
func TestPhoneMasksAccountLeftWholeByAnInWordMatch(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"xU1234567U12345", "x[redacted][redacted]"},
		{"see xU1234567U12345 now", "see x[redacted][redacted] now"},
		{"xU1234567U12345\\nend", "x[redacted][redacted]"},
	} {
		if got := phoneCopy(report.Alert{Key: "status:boost", Body: tc.body}).Body; got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.body, got, tc.want)
		}
	}
}

// A live U inside a word is masked with the whole digit run after it, however
// long, so no digit of a longer run reaches the phone (ADR 0028;
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksWholeDigitRunAfterInWordLiveU(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"xU123456789", "x[redacted]"},
		{"see xU1234567890 now", "see x[redacted] now"},
	} {
		if got := phoneCopy(report.Alert{Key: "status:boost", Body: tc.body}).Body; got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.body, got, tc.want)
		}
	}
	const digits = "123456789012"
	for n := 7; n <= len(digits); n++ {
		for _, lead := range []string{"", "x"} {
			for _, body := range []string{lead + "U" + digits[:n], "see " + lead + "U" + digits[:n] + " now"} {
				if got := phoneCopy(report.Alert{Key: "status:boost", Body: body}).Body; strings.ContainsAny(got, "0123456789") {
					t.Errorf("%q: a digit reached the phone: %q", body, got)
				}
			}
		}
	}
}

// No digit reaches the phone when an account is split across two redacted key
// occurrences at any offset: starting inside one and running into the gap, or
// starting in the gap and ending inside the next, after any Go escape
// (alerts-and-dashboard.md, "Account numbers on the phone"; internal/accountid).
func TestRedactedKeySplitAccountsLeakNoDigit(t *testing.T) {
	keys := []string{"order:AB12345", "order:DU0000001", "AB12345", "DU12345", "U1234567", "x:U12345", "xU1234567", "U1234567:xAB12345"}
	accounts := []string{
		"AB123456789", "AB12345678", "AB123456", "DU0000003", "DUX12345", "DF1234567",
		"U1234567", "U12345678", "U123456789", "DU12345", "DU1AB12345", "ZU12345", "U1234567U12345",
		"AB12345678", "AB123456789",
	}
	escapes := []string{"", "see ", `\x1D`, `\x1`, `\u001D`, `\101`, `\n`, `\q`, "x"}
	checked := 0
	for _, key := range keys {
		for _, account := range accounts {
			// after: the gap follows an occurrence the account starts in;
			// before: the gap precedes an occurrence the account ends in.
			type split struct {
				gap           string
				after, before bool
			}
			splits := []split{{account, true, true}}
			for k := 1; k < len(account); k++ {
				if strings.HasSuffix(key, account[:k]) {
					splits = append(splits, split{account[k:], true, false})
				}
				if strings.HasPrefix(key, account[k:]) {
					splits = append(splits, split{account[:k], false, true})
				}
			}
			for _, sp := range splits {
				for _, escape := range escapes {
					bodies := []string{escape + key + sp.gap + key}
					if sp.after {
						bodies = append(bodies, key+sp.gap+key+sp.gap+key)
					}
					if sp.before {
						bodies = append(bodies, escape+sp.gap+key)
					}
					for _, body := range bodies {
						checked++
						got := phoneCopy(report.Alert{Key: key, Body: body}).Body
						// The escape's own hex digits may stay; a key occurrence
						// can start inside it and take its last byte.
						kept := 0
						for kept < len(escape) && kept < len(got) && got[kept] == escape[kept] {
							kept++
						}
						if strings.ContainsAny(got[kept:], "0123456789") {
							t.Errorf("key %q, body %q: a digit reached the phone: %q", key, body, got)
						}
					}
				}
			}
		}
	}
	if checked < 1000 {
		t.Fatalf("checked only %d bodies", checked)
	}
}

// An account can start at any byte inside a redacted key occurrence, word
// edge or not, and run into the gap before the next occurrence; no digit of it
// reaches the phone (alerts-and-dashboard.md, "Account numbers on the phone";
// internal/accountid).
func TestRedactedKeyAccountStartingMidOccurrenceLeaksNoDigit(t *testing.T) {
	for _, tc := range []struct{ key, body, want string }{
		{"xU1234567", "xU123456789xU1234567", "[redacted][redacted]"},
		{"U1234567:xAB12345", "U1234567:xAB12345678U1234567:xAB12345", "[redacted][redacted]"},
	} {
		if got := phoneCopy(report.Alert{Key: tc.key, Body: tc.body}).Body; got != tc.want {
			t.Errorf("key %q, body %q: got %q, want %q", tc.key, tc.body, got, tc.want)
		}
	}
	keys := []string{"xU1234567", "U1234567:xAB12345", "order:AB12345", "order:DU0000001", "AB12345", "x:U12345", "qDUX1234"}
	gaps := []string{"1", "9", "89", "789", "6789", "56789", "12", "123456", "A1", "X12"}
	checked := 0
	for _, key := range keys {
		for start := range key {
			for _, gap := range gaps {
				if !accountid.Is(key[start:] + gap) {
					continue
				}
				checked++
				body := key + gap + key
				if got := phoneCopy(report.Alert{Key: key, Body: body}).Body; strings.ContainsAny(got, "0123456789") {
					t.Errorf("key %q, body %q (account from offset %d): a digit reached the phone: %q", key, body, start, got)
				}
			}
		}
	}
	if checked < 20 {
		t.Fatalf("checked only %d bodies", checked)
	}
}

// A parsed Go escape's bytes are never part of an in-word account on either
// pass, so an escape right before an account glued to a redacted key keeps its
// last hex digit, as without the key, and every digit of the account is still
// masked (alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyAfterEscapedAccountKeepsEscape(t *testing.T) {
	const key = "order:DU0000001"
	for _, tc := range []struct{ escaped, want string }{
		{`\x1DU0000003`, `\x1D`},
		{`\x1DF0000004`, `\x1D`},
		{`\u001DU0000003`, `\u001D`},
		// The escape's own digits read as a live account stay masked.
		{`\U0000001DU0000003`, `\[redacted]D`},
		{`\x1DFAB1234`, `\x1D`},
		{`\101DU0000003`, `\101`},
		{`\nDU0000003`, `\n`},
	} {
		got := phoneCopy(report.Alert{Key: key, Body: tc.escaped + key}).Body
		if want := tc.want + report.Redacted + report.Redacted; got != want {
			t.Errorf("%s: got %q, want %q", tc.escaped, got, want)
		}
		plain := phoneCopy(report.Alert{Key: "status:boost", Body: tc.escaped}).Body
		if want := tc.want + report.Redacted; plain != want {
			t.Errorf("%s without the key: got %q, want %q", tc.escaped, plain, want)
		}
	}
}

// A malformed escape whose run holds an account-shaped tail is masked whole,
// so no shorter account is left standing beside the redaction however many
// account-shaped tails are chained in it (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneMasksChainedTailsAfterMalformedEscapeWhole(t *testing.T) {
	got := phoneCopy(report.Alert{Key: "status:boost", Body: `\U123456X12345Y12345`}).Body
	if want := `\` + report.Redacted; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A run beside a redaction can end in an account even after a valid or
// malformed escape (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksAccountLeftBeforeAnInWordMatch(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"see U12345DU1234567x now", "see [redacted][redacted]x now"},
		{"bad\\nU12345DU1234567", "[redacted][redacted]"},
		{"bad\\nAB12345U1234567x", "[redacted][redacted]x"},
		{"bad\\xU3559U1234567x", "[redacted][redacted]x"},
	} {
		if got := phoneCopy(report.Alert{Key: "status:boost", Body: tc.body}).Body; got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.body, got, tc.want)
		}
	}
}

// A configured account written in lower case is still an IBKR account
// number, so it is masked inside words and as a whole token: the shape
// check reads it upper-cased (alerts-and-dashboard.md, "Account numbers on
// the phone"). The alert is labelled by host, so only the configured
// account can mask it.
func TestPhoneMasksLowerCaseConfiguredAccount(t *testing.T) {
	a := report.IncompleteReadUnreadableAlert("boost2", "unreadable for u0000001 and xu0000001y", t0)
	got := phoneCopy(a, "u0000001")
	for _, field := range []string{got.Title, got.Body} {
		if strings.Contains(field, "u0000001") {
			t.Errorf("want the lower-case account masked, got %q", field)
		}
	}
}

// A known account quoted in the other case in the text is masked too: the
// text is matched ignoring ASCII case (fail closed, alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneMasksKnownAccountQuotedInOtherCase(t *testing.T) {
	a := report.Alert{
		Key:   "status:u0000001",
		Title: "unreadable u0000001",
		Body:  "for u0000001 and xu0000001y",
	}
	got := phoneCopy(a, "U0000001")
	for _, field := range []string{got.Key, got.Title, got.Body} {
		if strings.Contains(strings.ToUpper(field), "U0000001") {
			t.Errorf("want the account masked whatever its case, got %q", field)
		}
	}
}

// The alert's own account field is read upper-cased too, so a lower-case
// account is masked when the journal was not read on this run or names
// another account (fail closed, alerts-and-dashboard.md, "Account numbers on
// the phone").
func TestPhoneMasksLowerCaseAlertAccount(t *testing.T) {
	for name, configured := range map[string][]string{
		"no configured account":      nil,
		"another configured account": {"U0000009"},
	} {
		t.Run(name, func(t *testing.T) {
			a := report.IncompleteReadUnreadableAlert("u0000001", "unreadable for u0000001 and xu0000001y", t0)
			got := phoneCopy(a, configured...)
			for _, field := range []string{got.AccountID, got.Key, got.Title, got.Body} {
				if strings.Contains(field, "u0000001") {
					t.Errorf("want the lower-case account masked, got %q", field)
				}
			}
		})
	}
}

// The literal matcher reports every occurrence, overlapping ones included, so
// a self-overlapping account is masked whole (alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestMatchAccountLiteralFindsOverlappingOccurrences(t *testing.T) {
	var got [][2]int
	matchAccountLiteral("121212121", "1212121", func(start, end int) {
		got = append(got, [2]int{start, end})
	})
	want := [][2]int{{0, 7}, {2, 9}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("want %v, got %v", want, got)
	}
}

// Only strictly overlapping occurrences of a redacted key merge into one
// redaction: an occurrence that only touches an overlapping pair is its own
// redaction, so the word beside it stays readable, and no account digit
// reaches the phone (alerts-and-dashboard.md, "Account numbers on the phone").
func TestRedactedKeyAdjacentOccurrenceBesideOverlapStaysSeparate(t *testing.T) {
	const key = "x:U1234567:x"
	for _, tc := range []struct{ body, want string }{
		{"keepx:U1234567:xx:U1234567:x:U1234567:x", "keep[redacted][redacted]"},
		{"x:U1234567:x:U1234567:xx:U1234567:xkeep", "[redacted][redacted]keep"},
		{"see keepx:U1234567:xx:U1234567:x:U1234567:x now", "see keep[redacted][redacted] now"},
		{"x:U1234567:x:U1234567:xx:U1234567:xx:U1234567:x:U1234567:x", "[redacted][redacted][redacted]"},
		// The overlapping pair's redaction still takes the letters and digits
		// touching either end when no touching copy shields them.
		{"keepx:U1234567:x:U1234567:x", "[redacted]"},
		{"x:U1234567:x:U1234567:xkeep", "[redacted]"},
		{"k9x:U1234567:x:U1234567:xk9", "[redacted]"},
		{"k9x:U1234567:xx:U1234567:x:U1234567:xk9", "k9[redacted][redacted]"},
	} {
		got := phoneCopy(report.Alert{Key: key, Body: tc.body}).Body
		if got != tc.want {
			t.Errorf("body %q: got %q, want %q", tc.body, got, tc.want)
		}
		// The key's account digits are 1 to 7; the 9 in "k9" is ordinary text.
		if strings.ContainsAny(got, "1234567") {
			t.Errorf("body %q: an account digit reached the phone: %q", tc.body, got)
		}
	}
}

// A configured nine-digit live account inside a word, after another live
// number, is masked with no digit left on either phone channel (ADR 0028;
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskConfiguredNineDigitAccountInsideWord(t *testing.T) {
	const configured = "U123456789"
	const delivery = "U1234567U123456789"
	for _, accounts := range [][]string{{configured}, nil} {
		got := phoneCopy(report.Alert{Key: "delivery:node1", Body: "Waiting for " + delivery}, accounts...).Body
		if strings.ContainsAny(got, "0123456789") {
			t.Errorf("configured %q: a digit reached the phone: %q", accounts, got)
		}
	}
	checkPhoneDelivery(t, configured, delivery, "[redacted][redacted]")
}
