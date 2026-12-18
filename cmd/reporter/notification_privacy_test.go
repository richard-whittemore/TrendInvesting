package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestReconciliationNotificationPrivacy checks the requests leaving the
// reporter and the original key retained for repeats (ADR 0019, "Alerting";
// docs/manual/alerts-and-dashboard.md, "Repeated until you acknowledge it").
func TestReconciliationNotificationPrivacy(t *testing.T) {
	const account = "DU0000001"
	cfg := iraEntries(t, account)[0].Envelope
	events := carriedIncidentReconciliation(t, cfg, account, "AAA")
	var result event.ReconciliationResultPayload
	if err := json.Unmarshal(events[3].Payload, &result); err != nil {
		t.Fatal(err)
	}
	result.ReconciliationID = "morning:prefix" + account + "suffix"
	result.Detail += " (other account U0000000)"
	events[3] = envelope(t, 4, event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, events[3].ID, events[3].EventTime, result)
	events[3].CausationID = "r"
	entries := []journal.Entry{
		{Kind: journal.KindInput, Envelope: events[0]},
		{Kind: journal.KindInput, Envelope: events[1]},
		{Kind: journal.KindInput, Envelope: events[2]},
		{Kind: journal.KindDecision, Envelope: events[3]},
	}
	local := "reconciliation:reconciliation-result:" + account + ":r@" + account
	alias := "ack:" + keyHash(local)
	for _, host := range []string{"ntfy.sh", ntfyHost} {
		t.Run(host, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			dir := t.TempDir()
			state := filepath.Join(dir, "state.json")
			path := filepath.Join(dir, "run.journal")
			var buf bytes.Buffer
			if err := journal.Write(&buf, journal.NewHeader("h", "v", events[0].EventTime, events[3].EventTime), entries); err != nil {
				t.Fatal(err)
			}
			writeFileT(t, path, buf.String())
			args := []string{"-journal", path, "-account", "trad-ira", "-state", state, "-channel", "ntfy,pushover"}
			settings := func(k string) string {
				if k == "TI_NTFY_SERVER" {
					return "https://" + host
				}
				return withPushover(k)
			}
			var out bytes.Buffer
			now := func() time.Time { return t0.Add(25 * time.Hour) }
			for range 2 {
				if err := run(args, settings, now, &out, &http.Client{Transport: r}); err != nil {
					t.Fatalf("%v: %s", err, out.String())
				}
			}
			seen, _, _, _, err := loadState(state)
			if err != nil || !seen[channelKey("ntfy", local)] || !seen[channelKey("pushover", local)] {
				t.Fatalf("local delivery keys lost: %v, %v", seen, err)
			}
			ntfy, push := r.to(host), r.to("api.pushover.net")
			if len(ntfy) != 1 || len(push) != 1 {
				t.Fatalf("want one reconciliation per channel, got %q and %q", ntfy, push)
			}
			title, body, _ := strings.Cut(ntfy[0], "\n")
			form, err := url.ParseQuery(strings.TrimSpace(push[0]))
			if err != nil {
				t.Fatal(err)
			}
			for channel, payload := range map[string]string{"ntfy": ntfy[0], "pushover": push[0]} {
				if strings.Contains(payload, account) || strings.Contains(payload, "U0000000") {
					t.Errorf("%s payload exposed an IBKR account number", channel)
				}
			}
			if !strings.HasPrefix(title, "trad-ira: reconciliation unexplained") || form.Get("title") != title {
				t.Errorf("want the instance on both titles, got %q and %q", title, form.Get("title"))
			}
			if !strings.HasSuffix(body, "acknowledge with alert key: "+alias) || !strings.HasSuffix(form.Get("message"), "Alert: "+alias+" (trad-ira)") {
				t.Error("ntfy and Pushover must carry the same opaque acknowledgement key and Pushover must name the instance")
			}
			if form.Get("priority") != "2" || !strings.Contains(form.Get("message"), "docs/runbooks/reconciliation.md") {
				t.Error("Pushover lost the emergency priority or the recovery instruction")
			}
			if strings.Contains(body, "residual -12.30") != (host == ntfyHost) {
				t.Error("only private ntfy should receive the full reconciliation detail")
			}
		})
	}
	for _, tc := range []struct {
		account, key string
		want         bool
	}{
		{account, local, true}, {account, alias, true}, {"U0000000", alias, false}, {account, alias + "x", false},
	} {
		at := t0.Add(26 * time.Hour)
		ack := event.AlertAcknowledgedPayload{AccountID: tc.account, AlertKey: tc.key, AcknowledgedBy: "owner", AcknowledgedAt: at}
		alerts, err := report.Alerts(append(events, envelope(t, 5, event.AlertAcknowledgedEventType, event.AlertAcknowledgedSchemaVersion, "ack", at, ack)), "trad-ira")
		if err != nil || len(alerts) != 1 || alerts[0].Key != local || alerts[0].Acknowledged != tc.want {
			t.Errorf("acknowledgement %q for %q: want original alert acknowledged=%t, got %d alerts, %v", tc.key, tc.account, tc.want, len(alerts), err)
		}
	}
}

// TestNotificationLabelsAreNotOperatorAccounts preserves the distinction
// between a unit name and the installed account (docs/manual/operator.md,
// "Reading the account"), including when no safe label is available.
func TestNotificationLabelsAreNotOperatorAccounts(t *testing.T) {
	const account = "U0000000"
	a := report.Alert{
		AccountID: account, Title: account + ": sale by hand", Key: "sale:" + account,
		Body: "stop ti-engine@boost then use operator approve -log <previous run's log> -account " + account + " -by <you>",
	}
	for _, instance := range []string{"boost", "", "u0000000", account} {
		got := notification(a, instance)
		want := report.Redacted
		if instance == "boost" {
			want = instance
		}
		if got.AccountID != want || got.Title != want+": sale by hand" {
			t.Errorf("unsafe or missing label for %q: %q", instance, got.Title)
		}
		if !strings.Contains(got.Body, "ti-engine@boost") || !strings.Contains(got.Body, "-account <installed-account> -by") {
			t.Errorf("notification must preserve the unit and mark the account for local lookup: %s", got.Body)
		}
	}
}
