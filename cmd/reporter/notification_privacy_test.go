package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/cmd/internal/alertalias"
	"github.com/richard-whittemore/TrendInvesting/cmd/internal/aliastest"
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
	result.ReconciliationID = "morning:prefix" + account + "suffix:prefixDU7654321suffix"
	result.Detail += " (other account U0000000, id preU7654321post)"
	events[3] = envelope(t, 4, event.ReconciliationResultEventType, event.ReconciliationResultSchemaVersion, events[3].ID, events[3].EventTime, result)
	events[3].CausationID = "r"
	entries := []journal.Entry{
		{Kind: journal.KindInput, Envelope: events[0]},
		{Kind: journal.KindInput, Envelope: events[1]},
		{Kind: journal.KindInput, Envelope: events[2]},
		{Kind: journal.KindDecision, Envelope: events[3]},
	}
	local := "reconciliation:reconciliation-result:" + account + ":r@" + account
	var previous string
	withDurableSync(t)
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
			watch := &aliasWatch{relay: r, path: state + ".aliases.json", local: local}
			for range 2 {
				if err := run(args, settings, now, &out, &http.Client{Transport: watch}); err != nil {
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
				if strings.Contains(payload, account) || strings.Contains(payload, "U0000000") || strings.Contains(payload, "U7654321") {
					t.Errorf("%s payload exposed an IBKR account number", channel)
				}
			}
			if !strings.HasPrefix(title, "trad-ira: reconciliation unexplained") || form.Get("title") != title {
				t.Errorf("want the instance on both titles, got %q and %q", title, form.Get("title"))
			}
			alias := keyIn(t, body)
			if !regexp.MustCompile(`^ack:[0-9a-f]{32}$`).MatchString(alias) {
				t.Errorf("want 16 random bytes after ack:, got %d characters", len(alias))
			}
			if previous == alias {
				t.Error("fresh state directories produced the same alias for the same key")
			}
			previous = alias
			if !watch.stored || watch.first != alias {
				t.Error("alias was not stored and readable by the operator before the first request")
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
			now = func() time.Time { return t0.Add(26 * time.Hour) }
			if err := run(args, settings, now, &out, &http.Client{Transport: r}); err != nil {
				t.Fatal(err)
			}
			if repeats := r.to(host); len(repeats) != 2 || keyIn(t, repeats[1]) != alias {
				t.Error("reporter restart changed the alias on a repeat")
			}
		})
	}
}

type aliasWatch struct {
	*relay
	path, local, first string
	checked, stored    bool
}

func (w *aliasWatch) RoundTrip(req *http.Request) (*http.Response, error) {
	if !w.checked {
		w.checked = true
		var aliases map[string]alertalias.Binding
		raw, err := os.ReadFile(w.path)
		info, statErr := os.Stat(w.path)
		w.stored = err == nil && statErr == nil && info.Mode().Perm() == 0o640 && json.Unmarshal(raw, &aliases) == nil
		w.first = aliases[w.local].Alias()
	}
	return w.relay.RoundTrip(req)
}

// TestNotificationAliasStorageFailure keeps the warning on both channels
// without publishing an unusable key (manual "Repeated until you acknowledge it").
func TestNotificationAliasStorageFailure(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state.json")
	r := &relay{sent: map[string][]string{}}
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if f.Name() == dir {
			return os.ErrPermission
		}
		return nil
	}
	args := []string{"-journal", writeJournal(t, dir), "-state", state, "-channel", "ntfy,pushover"}
	_ = run(args, withPushover, func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, &http.Client{Transport: r})
	for _, host := range []string{ntfyHost, "api.pushover.net"} {
		payload := strings.Join(r.to(host), "\n")
		if host != ntfyHost {
			var err error
			payload, err = url.QueryUnescape(payload)
			if err != nil {
				t.Fatal(err)
			}
		}
		if !strings.Contains(payload, "engine halted") || strings.Contains(payload, "joint") ||
			strings.Contains(payload, "ack:") || !strings.Contains(payload, report.Redacted) {
			t.Errorf("%s must still warn without a local key or non-durable alias: %s", host, payload)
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
		got := notificationSettings{instance: instance}.notification(a)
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

// TestNotificationMasksUnrecognisedAccount covers the configured literal even
// inside a longer identifier (ADR 0028, manual "Pushover details").
func TestNotificationMasksUnrecognisedAccount(t *testing.T) {
	const account = "ZZ12345678X"
	const key = "incident:prefix" + account + "suffix@" + account
	a := report.Alert{
		AccountID: account, Title: account + ": halted", Key: key, Kind: report.KindHalted,
		Body: "private " + account + " " + key, PublicBody: "public " + account + " " + key,
	}
	got := notificationSettings{instance: "boost"}.notification(a)
	r := &relay{sent: map[string][]string{}}
	p := &pushoverSender{notifications: notificationSettings{instance: "boost"}, url: defaultPushoverURL, client: &http.Client{Transport: r}}
	if err := p.send(a, 0); err != nil {
		t.Fatal(err)
	}
	form, err := url.ParseQuery(strings.TrimSpace(r.to("api.pushover.net")[0]))
	if err != nil {
		t.Fatal(err)
	}
	for name, field := range map[string]string{
		"account": got.AccountID, "title": got.Title, "body": got.Body, "public body": got.PublicBody,
		"key": got.Key, "Pushover title": form.Get("title"), "Pushover message": form.Get("message"),
	} {
		if field == "" || strings.Contains(field, account) {
			t.Errorf("%s missing or exposed the configured account", name)
		}
	}
}

// TestNotificationRefusesInvalidAliasState keeps damaged state off the phone
// and intact for inspection (ADR 0028, manual "Repeated until you acknowledge it").
func TestNotificationRefusesInvalidAliasState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	const bad = `{"halt@DU0000001":"ack:DU0000001"}`
	aliastest.Write(t, state+".aliases.json", bad)
	if _, err := alertalias.Load(state); err == nil || !strings.Contains(err.Error(), "invalid alert alias binding") {
		t.Fatalf("invalid binding: %v", err)
	}
	a := report.Alert{Repeat: true, Key: "halt@DU0000001", AccountID: "DU0000001", Body: "alert key: halt@DU0000001"}
	got := notificationSettings{instance: "boost", state: state}.notification(a)
	if got.Key != report.Redacted || got.Body != "alert key: "+report.Redacted {
		t.Error("unsafe alias copied from damaged state")
	}
	if raw, err := os.ReadFile(state + ".aliases.json"); err != nil || string(raw) != bad {
		t.Fatalf("unreadable alias state changed: %v", err)
	}
}

func TestNotificationAliasNeedsAllRandomBytes(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	if _, err := storedAlias(state, "halt@joint", strings.NewReader("too short")); err == nil {
		t.Fatal("short random read produced an alias")
	}
	if _, err := os.Stat(state + ".aliases.json"); !os.IsNotExist(err) {
		t.Fatalf("unexpected mapping after short random read: %v", err)
	}
}

func TestEmbeddedAccountInPhoneKey(t *testing.T) {
	const key = "heartbeat-lost:prefixDU7654321suffix"
	a := report.Alert{Key: key, Body: "alert key: " + key}
	got := notificationSettings{account: "DU0000001", instance: "boost"}.notification(a)
	if got.Key != report.Redacted || strings.Contains(got.Body, "7654321") {
		t.Fatalf("embedded number in delivery: %+v", got)
	}
}

func TestUnsafeInstanceOnIRASellPages(t *testing.T) {
	const account = "DU0000001"
	entries := iraEntries(t, account)
	var sell event.OrderReleasedPayload
	if err := json.Unmarshal(entries[3].Envelope.Payload, &sell); err != nil {
		t.Fatal(err)
	}
	at := t0.Add(30 * time.Hour)
	cancel := event.LimitOrderLifecyclePayload{AccountID: account, ClientOrderID: sell.ClientOrderID, OrderID: "7", InstrumentID: sell.InstrumentID, Side: sell.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: sell.Quantity, LimitPrice: sell.LimitPrice, OccurredAt: at}
	entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: envelope(t, 6, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "cancel", at, cancel)})
	for _, instance := range []string{"du0000001", "ira-du7654321-prod", "prefixDU7654321suffix"} {
		n := notificationSettings{account: account, instance: instance}
		beforeCancel := entries[:len(entries)-1]
		pages := report.IncompleteSellAlerts(instance, beforeCancel, event.TargetWeightStrategyMomentum)
		pages = append(pages, report.SellEndedAlerts(instance, entries, event.TargetWeightStrategyMomentum)...)
		if len(pages) != 2 {
			t.Fatalf("want both sell pages, got %d", len(pages))
		}
		for _, a := range pages {
			if strings.Contains(a.Body, "sudo systemctl") || strings.Contains(a.Title, instance) {
				t.Errorf("unsafe instance in local commands: %s", a.Title)
			}
			got := n.notification(a)
			all := got.Title + got.Body + got.PublicBody + got.AccountID + got.Key + pushoverMessage(got)
			if strings.Contains(all, "0000001") || strings.Contains(all, "7654321") || !strings.Contains(got.Title, "sell of AAA") {
				t.Errorf("unsafe sell page for %s: %s", instance, got.Title)
			}
		}
	}
}

func TestUnitFailurePhoneScope(t *testing.T) {
	const unit = "ti-engine@boost.service"
	const reason = "prefixDU7654321suffix and broker-id-X7Z"
	saved := hostName
	hostName = func() string { return "ti" }
	t.Cleanup(func() { hostName = saved })
	got := notificationSettings{}.notification(report.UnitFailedAlert("ti", unit, firstRun, reason, t0))
	if got.Title != "ti: "+unit+" failed" || got.AccountID != "ti" || !strings.Contains(got.Body, "journalctl -u "+unit) || !strings.Contains(pushoverMessage(got), unit) {
		t.Errorf("host or unit changed: %s", got.Title)
	}
	systemd := newStandInSystemd(t)
	systemd.say(reason)
	r := &relay{sent: map[string][]string{}}
	if err := notify(t, r, t.TempDir(), systemd, twoChannels(), unit); err != nil {
		t.Fatal(err)
	}
	body := strings.Join(r.to(ntfyHost), "\n")
	if !strings.Contains(body, "ti: "+unit+" failed") || strings.Contains(body, "7654321") || strings.Contains(body, "X7Z") {
		t.Errorf("unsafe or missing hook page: %s", body)
	}
}

func TestPhoneAliasesRequireActionableKeys(t *testing.T) {
	const account = "DU0000001"
	state := filepath.Join(t.TempDir(), "state")
	n := notificationSettings{instance: "boost", account: account, state: state}
	for _, a := range []report.Alert{
		{Key: "heartbeat-lost:" + account + ":2026-12-18"},
		{Key: "state-at-start:" + account},
		{Key: "sell-ended:tw-sell@" + account},
		{Key: "reconciliation:r@" + account, Kind: report.KindReconciliation, NoAction: true},
		{Key: "incident:" + account + "@other", Repeat: true},
	} {
		a.AccountID = account
		a.Body = "alert key: " + a.Key
		got := n.notification(a)
		if got.Key != report.Redacted || strings.Contains(pushoverMessage(got)+got.Body, "ack:") {
			t.Errorf("unusable alias for %s", a.Key)
		}
	}
	if _, err := os.Stat(state + ".aliases.json"); !os.IsNotExist(err) {
		t.Error("wrote unusable aliases")
	}
}

func TestJournalRefusedKeepsInstanceOnBothPhones(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	r := &relay{sent: map[string][]string{}}
	args := []string{"-journal", state + ".missing", "-account", "boost", "-state", state, "-channel", "ntfy,pushover"}
	_ = run(args, withPushover, func() time.Time { return t0.Add(time.Hour) }, &bytes.Buffer{}, &http.Client{Transport: r})
	for _, host := range []string{ntfyHost, "api.pushover.net"} {
		payload := strings.Join(r.to(host), "\n")
		if host != ntfyHost {
			var err error
			payload, err = url.QueryUnescape(payload)
			if err != nil {
				t.Fatal(err)
			}
		}
		if !strings.Contains(payload, "boost: the reporter cannot read the journal") || strings.Contains(payload, "ack:") {
			t.Errorf("journal refusal lost its instance on %s: %s", host, payload)
		}
	}
	if _, err := os.Stat(state + ".aliases.json"); !os.IsNotExist(err) {
		t.Error("created aliases for deployment labels")
	}
}

func TestUnsafeInstanceAlreadyInPhoneText(t *testing.T) {
	const account = "SYNTH-J7"
	const instance = "ira-synth-j7"
	n := notificationSettings{account: account, instance: instance}
	a := report.Alert{Title: instance, Body: "unit@" + instance, PublicBody: instance, Key: "failure:" + instance, AccountID: account}
	got := n.notification(a)
	if strings.Contains(got.Title+got.Body+got.PublicBody+got.Key+got.AccountID, instance) {
		t.Errorf("unsafe instance survived: %+v", got)
	}
}

func TestConfigurationDigestStaysLocal(t *testing.T) {
	entries := paperEntries(t, false)
	config := &entries[0].Envelope
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(config.Payload, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.AccountID = "DU0000034"
	*config = envelope(t, 1, config.Type, 99, "configuration:"+event.TargetWeightConfigurationHash(cfg), config.EventTime, cfg)
	dir := t.TempDir()
	path := filepath.Join(dir, "run.log")
	writeEntriesLog(t, path, entries[:1])
	r := &relay{sent: map[string][]string{}}
	var out bytes.Buffer
	args := []string{"-journal", path, "-account", "boost", "-state", filepath.Join(dir, "state"), "-channel", "stdout,ntfy,pushover"}
	err := run(args, withPushover, func() time.Time { return t0.Add(time.Hour) }, &out, &http.Client{Transport: r})
	if err == nil || !strings.Contains(err.Error(), config.ID) || !strings.Contains(out.String(), config.ID) {
		t.Fatalf("missing local diagnosis: %v, %s", err, &out)
	}
	for _, host := range []string{ntfyHost, "api.pushover.net"} {
		msg, err := url.QueryUnescape(strings.Join(r.to(host), "\n"))
		if err != nil || !strings.Contains(msg, "boost: the reporter cannot read the journal") || strings.Contains(msg, "configuration:sha256:") || strings.Contains(msg, strings.TrimPrefix(config.ID, "configuration:sha256:")) || strings.Contains(msg, cfg.AccountID) {
			t.Errorf("unsafe refusal on %s: %s, %v", host, msg, err)
		}
	}
}

func TestWaitingDeliveryDigestStaysLocal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "episode")
	writeEpisode(t, path, t0, `"order-retired:`+lookupID+`"`)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	alerts, err := report.IncompleteReadAlerts("boost", raw, t0.Add(30*time.Minute))
	if err != nil || len(alerts) != 1 || alerts[0].Kind != report.KindIncompleteReadDelivery {
		t.Fatalf("waiting delivery: %+v, %v", alerts, err)
	}
	a := alerts[0]
	_, digest, ok := strings.Cut(a.Key, ":delivery:")
	phone := notificationSettings{instance: "boost", state: filepath.Join(dir, "state")}.notification(a)
	msg := phone.Body + pushoverMessage(phone)
	if !ok || strings.Contains(msg, digest) || strings.Contains(msg, lookupID) || strings.Contains(msg, "ord:") || strings.Contains(msg, "ti-reporter order-ref") || !strings.Contains(msg, report.Redacted) {
		t.Fatalf("unsafe waiting delivery: %s", msg)
	}
}
