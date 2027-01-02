package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/phonemask"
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
	checkEscapedOrderAccount(t, "\n", `\n`, "DU0000001", "")
}

// A quoted order ID can name a different account from the journal's (ADR 0028).
func TestUnreadVenueReportMasksAnotherEscapedAccount(t *testing.T) {
	checkEscapedOrderAccount(t, "\n", `\n`, "DU0000002", "DU0000001")
}

// Quoting a literal backslash must not turn a short live ID into a
// Unicode escape (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneMasksOrderAccountAfterLiteralBackslash(t *testing.T) {
	checkEscapedOrderAccount(t, `\`, `\\`, "u0007", "")
}

// checkEscapedOrderAccount checks the body shared by both ntfy routes (ADR 0028).
func checkEscapedOrderAccount(t *testing.T, separator, quoted, orderAccount, configured string) {
	t.Helper()
	a := report.UnreadReportAlerts("DU0000001", []report.UnreadReport{{
		InputID: "report-1", Type: event.OrderLifecycleEventType,
		ClientOrderID: "bad" + separator + orderAccount, Reason: "invalid client order ID", At: t0,
	}})[0]
	if !strings.Contains(a.Body, "bad"+quoted+orderAccount) || a.PublicBody != "" {
		t.Fatal("want a quoted account in the body shared by both relays")
	}
	for _, public := range []bool{false, true} {
		r := &relay{sent: map[string][]string{}}
		n := ntfySender{server: "https://ntfy.example", topic: "t", client: &http.Client{Transport: r}, public: public, account: configured}
		if err := deliver([]sender{n}, a, map[string]bool{}, map[string]time.Time{}, map[string]int{}, time.Time{}, 0, func() error { return nil }, nil); err != nil {
			t.Fatal(err)
		}
		got := r.to("ntfy.example")
		if len(got) != 1 || strings.Contains(got[0], orderAccount) || !strings.Contains(got[0], "bad"+quoted+report.Redacted) {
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
	const title = `boost: order bad\[redacted]`
	for host, body := range map[string]string{"private.example": `private\x1[redacted]`, "public.example": `public\[redacted][redacted]`} {
		if got := r.to(host); len(got) != 1 || got[0] != title+"\n"+body {
			t.Errorf("%s: want masked title and body, got %q", host, got)
		}
	}
	form := singlePushoverForm(t, r)
	if form.Get("title") != title || !strings.HasPrefix(form.Get("message"), title+"\n\n") || strings.Contains(form.Get("message"), account) {
		t.Errorf("want the account masked throughout the Pushover page, got %q", form)
	}
}

// A delivery can name a different account from the journal or arrive
// before the journal is read (ADR 0028, alerts-and-dashboard.md,
// "Account numbers on the phone").
func TestPhoneSendersMaskUnconfiguredDeliveries(t *testing.T) {
	for name, configured := range map[string]string{"no_journal": "", "other_account": "DU0000009"} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct{ delivery, want string }{
				{"df1234567", "[redacted]"},
				{"dU1234567", "[redacted]"},
				{"du1234567", "[redacted]"},
				{"u1234567", "[redacted]"},
				{"xdfABC1234", "x[redacted]"},
				{"xu0007y", "x[redacted]y"},
				{"xU000007y", "[redacted]y"},
			} {
				t.Run(tc.delivery, func(t *testing.T) {
					checkPhoneDelivery(t, configured, tc.delivery, tc.want)
				})
			}
		})
	}
}

// Both phone senders mask another paper account inside a delivery ID
// while keeping ordinary host and instance labels (internal/accountid,
// docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskPaperAccountsInsideWords(t *testing.T) {
	const configured = "U0000001"
	for _, tc := range []struct{ name, delivery, want string }{
		{"DU", "xDUX12345y", "x[redacted]"},
		{"DF_minimum", "aDFABCD7b", "a[redacted]"},
		{"mixed_tail", "xDU0000002Z9y", "x[redacted]"},
		{"long_DF", "xDF" + strings.Repeat("A", 31) + "1y", "x[redacted]"},
		{"past_cap", "xDF" + strings.Repeat("A", 40) + "1y", "x[redacted]"},
		{"capitals_then_DU", "x" + strings.Repeat("DURATION", 4) + "DU1234567y", "x[redacted]"},
		{"capitals_then_DUX", "x" + strings.Repeat("DURATION", 4) + "DUX123456y", "x[redacted]"},
		{"capitals_then_DF", "x" + strings.Repeat("DURATION", 4) + "DF1234567y", "x[redacted]"},
		{"instance", "boost2worker", "boost2worker"},
		{"no_digit", "hostDUPLICATEwest", "hostDUPLICATEwest"},
		{"digit_after_letters", "hostDUPLICATEwest1", "host[redacted]"},
		{"lowercase", "hostdu12345east", "host[redacted]"},
		{"mixed_suffix", "nodeDFABC1east", "node[redacted]"},
		// The documented boundaries: DU and four or more digits, DU or DF and
		// five or more letters and digits, a live U and four or more digits.
		{"DU_six_digits", "xDU123456y", "x[redacted]"},
		{"DF_six_digits", "xDF123456y", "x[redacted]"},
		{"DU_four_digits", "xDU1234y", "x[redacted]"},
		{"DU_three_digits", "xDU123y", "xDU123y"},
		{"DF_five_digits", "xDF12345y", "x[redacted]"},
		{"DF_four_digits", "xDF1234", "xDF1234"},
		{"DF_four_digits_and_letter", "xDF1234y", "x[redacted]"},
		{"U_four_digits", "xU1234y", "x[redacted]y"},
		{"U_six_digits", "xU123456y", "[redacted]y"},
		{"U_seven_digits", "xU1234567y", "[redacted]y"},
		{"U_eight_digits", "xU12345678y", "[redacted]y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkPhoneDelivery(t, configured, tc.delivery, tc.want)
		})
	}
}

// Both phone channels must mask the full configured number inside a delivery
// ID (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskConfiguredNineDigitAccount(t *testing.T) {
	checkPhoneDelivery(t, "DU123456789", "xDU123456789y", "x[redacted]")
	checkPhoneDelivery(t, "U123456789", "xU123456789y", "[redacted]y")
	// A configured prefix must not shorten the paper match (internal/accountid).
	checkPhoneDelivery(t, "DU123456789", "xDU123456789Z7y", "x[redacted]")
}

// Both phone channels mask the union of overlapping occurrences of the
// configured account (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskOverlappingConfiguredAccounts(t *testing.T) {
	for _, tc := range []struct{ name, configured, delivery, want string }{
		{"inside_live_match", "U0123456", "xU0123456712345671y", "[redacted]y"},
		{"self_overlap", "DU0DU0DU0", "DU0DU0DU0DU0DU0", "[redacted]"},
		{"adjacent", "X1234567", "xX1234567X1234567y", "[redacted][redacted]y"},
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

// Both senders mask account shapes in any delivery. Only the journal
// identifies a configured numeric alias
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestInstanceAlertMasksConfiguredAccount(t *testing.T) {
	const account = "AB12345"
	prefix, suffix := strings.Repeat("a", 12), strings.Repeat("b", 13)
	delivery := prefix + account + suffix
	for _, tc := range []struct{ name, configured, delivery, want, hidden string }{
		{"raw_backslash", "U0000001", `bad\u1234`, `bad\[redacted]`, "u1234"},
		{"known_beside_lowercase_in_hex", account, "aaaaa" + account + "cd12345" + suffix, "aaaaa[redacted][redacted]" + suffix, "cd12345"},
		{"configured", "U000007", "xU000007y", "[redacted]y", "U000007"},
		{"another_account", "U0000001", "xU000007y", "[redacted]y", "U000007"},
		{"known_in_hex", account, delivery, prefix + report.Redacted + suffix, account},
		{"unknown_in_hex", "U0000001", delivery, prefix + report.Redacted + suffix, account},
		{"known_alias", "0000007", "0000007", report.Redacted, "0000007"},
		{"unknown_alias", "U0000001", "0000007", "0000007", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath, record := filepath.Join(dir, "live.log"), adapterRecord(t, dir, "boost")
			writeEntriesLog(t, logPath, []journal.Entry{configurationFor(t, tc.configured)})
			encoded, err := json.Marshal(tc.delivery)
			if err != nil {
				t.Fatal(err)
			}
			writeEpisode(t, record, t0, string(encoded))
			r := &relay{sent: map[string][]string{}}
			args := []string{"-journal", logPath, "-state", filepath.Join(dir, "state.json"), "-account", "boost", "-incomplete-read", record, "-channel", "ntfy,pushover"}
			getenv := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_PUSHOVER_APP_TOKEN": "t", "TI_PUSHOVER_USER_KEY": "u", "TI_HEARTBEAT": "off"})
			if err := run(args, getenv, func() time.Time { return t0.Add(30 * time.Minute) }, io.Discard, &http.Client{Transport: r}); err != nil {
				t.Fatal(err)
			}
			form := singlePushoverForm(t, r)
			for channel, got := range map[string]string{"ntfy": strings.Join(r.to("ntfy.sh"), "\n"), "pushover title": form.Get("title"), "pushover message": form.Get("message")} {
				if !strings.Contains(got, "boost: delivery "+tc.want) || tc.hidden != "" && strings.Contains(got, tc.hidden) {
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

// A failed unit's invocation ID is systemd's hex ID, readable on the phone
// even where its folded reading looks like an account, while an account in
// the unit's name is masked, just as a paper heartbeat key's account is
// (alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneKeysForFailedUnitAndPaperHeartbeat(t *testing.T) {
	at := time.Date(2026, 10, 12, 22, 0, 0, 0, time.UTC)
	unit := report.UnitFailedAlert("host", "ti-engine@boost.service", "0123456789abcdef0123456789abcdef", "stopped", at)
	unitWithShape := report.UnitFailedAlert("host", "ti-engine@du0000001.service", "0123abcd4567efab0123abcd4567efab", "stopped", at)
	heartbeat, lost, err := report.HeartbeatAlert("DU0000001", at, at.Add(48*time.Hour), 2)
	if err != nil || !lost || !strings.Contains(heartbeat.Key, heartbeat.AccountID) {
		t.Fatalf("want a paper heartbeat with the account in its key: %+v, %v", heartbeat, err)
	}
	for _, tc := range []struct {
		alert report.Alert
		want  string
	}{{unit, unit.Key}, {unitWithShape, report.Redacted}, {heartbeat, report.Redacted}} {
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

// TestPhoneKeepsInvocationOnlyForTradingUnits: the phone copy keeps a failed
// unit's invocation ID readable exactly for the unit names the reporter
// watches (tradingUnit; docs/manual/server.md, "A failed unit"), so the
// phone masker's own copy of that grammar cannot drift from the reporter's
// (alerts-and-dashboard.md, "Account numbers on the phone"). The invocation
// folds to account shapes, so any name outside the grammar hides the key.
func TestPhoneKeepsInvocationOnlyForTradingUnits(t *testing.T) {
	const invocation = "0123df4567a89bcdef0123456789abcd"
	at := time.Date(2026, 10, 12, 22, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		unit    string
		trading bool
	}{
		{"ti-engine@boost.service", true},
		{"ti-engine@ira2.service", true},
		{"ti-adapter-boost.service", true},
		{"ti-adapter@roth-ira.service", true},
		{"ti-gateway@ira.service", true},
		{"ti-reporter@boost.service", true},
		{"ti-data@roth-ira.service", true},
		{"ti-flex@ira.service", true},
		{"ti-data.service", true},
		{"ti-gateway.service", true},
		{"ti-gateway-guard.service", true},
		{"ti-memory.service", true},
		{"ti-cpu-steal.service", true},
		{"ti-network-watchdog.service", true},
		{"ti-@.service", false},
		{"ti-engine@.service", false},
		{"ti-engine@@boost.service", false},
		{"ti-engine@Boost.service", false},
		{"ti-data@-ira.service", false},
		{"ti-unknown.service", false},
		{"ti-engine.service", false},
		{"ti-reporter.service", false},
		{"ti-data.timer", false},
		{"data.service", false},
	} {
		if got := tradingUnit.MatchString(tc.unit); got != tc.trading {
			t.Fatalf("tradingUnit(%q) = %v, the table says %v", tc.unit, got, tc.trading)
		}
		a := report.UnitFailedAlert("host", tc.unit, invocation, "stopped", at)
		if kept := phonemask.Redact(a).Key == a.Key; kept != tc.trading {
			t.Errorf("unit %q: the phone kept the key %v, want %v", tc.unit, kept, tc.trading)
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
		if a.Key == embeddedKey && report.WhatToDoAbout(phonemask.Redact(a)) == report.WhatToDoAbout(a) {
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

// A configured nine-digit live account inside a word, after another live
// number, is masked with no digit left on either phone channel (ADR 0028;
// alerts-and-dashboard.md, "Account numbers on the phone").
func TestPhoneSendersMaskConfiguredNineDigitAccountInsideWord(t *testing.T) {
	const configured = "U123456789"
	const delivery = "U1234567U123456789"
	checkPhoneDelivery(t, configured, delivery, "[redacted][redacted]")
}
