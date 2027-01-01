package main

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Each firing reloads the reporter settings and the same delivery record,
// with the Flex reader's status showing a reading began that day.
// The relay answers both phone channels without contacting either service.
func flexFiring(t *testing.T, instance string) func(time.Time, string) *relay {
	t.Helper()
	withBaseline(t)
	dir := t.TempDir()
	// The ledger sits in the flex/<instance> folder, as on the server.
	ledger := dir + "/flex/" + instance + "/cash-movements.jsonl"
	if err := os.MkdirAll(dir+"/flex/"+instance, 0o700); err != nil {
		t.Fatal(err)
	}
	args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", dir + "/state.json",
		"-channel", "ntfy,pushover", "-account", instance, "-cash-ledger", ledger}
	config := dir + "/reporter.env"
	get := env(map[string]string{
		"TI_REPORTER_CONFIG": config, "TI_ESCALATE_AFTER": "session",
		"TI_IBKR_MAINTENANCE_FILE": "../../deploy/etc/ibkr-maintenance.json.example",
		"TI_NTFY_TOPIC":            "synthetic", "TI_PUSHOVER_APP_TOKEN": "synthetic", "TI_PUSHOVER_USER_KEY": "synthetic",
	})
	return func(at time.Time, settings string) *relay {
		t.Helper()
		writeFileT(t, config, settings)
		// A reading began at each firing, so only the token is tested here.
		writeFileT(t, ledger+".status.json", readStatus(at.Truncate(time.Second), "20200101"))
		r := &relay{sent: map[string][]string{}}
		if err := run(args, get, func() time.Time { return at }, io.Discard, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		state, err := os.ReadFile(dir + "/state.json")
		if err != nil || strings.Contains(string(state), "bad-input") {
			t.Fatalf("unsafe or unreadable delivery record: %v", err)
		}
		return r
	}
}

func TestFlexTokenWeeklyWarningThenUrgentPage(t *testing.T) {
	fire := flexFiring(t, "boost")
	const config = "TI_FLEX_EXPIRY_BOOST=2026-10-30\nTI_FLEX_EXPIRY_TRAD_IRA=2026-12-31\n"
	expiry := time.Date(2026, 10, 30, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		days       int
		warn, page bool
	}{
		{31, false, false}, {30, true, false}, {29, false, false}, {24, false, false},
		{23, true, false}, {16, true, false}, {9, true, false}, {7, true, true}, {6, false, false},
	} {
		r := fire(expiry.AddDate(0, 0, -tc.days), config)
		notes, pages := r.to("ntfy.sh"), r.to("api.pushover.net")
		if (len(notes) == 1) != tc.warn || len(notes) > 1 || tc.warn && !strings.Contains(notes[0], "boost: Flex token") {
			t.Errorf("%d days: ntfy = %q", tc.days, notes)
		}
		if (len(pages) == 1) != tc.page || len(pages) > 1 {
			t.Errorf("%d days: Pushover = %q", tc.days, pages)
		}
	}
}

func TestFlexTokenClockRollbackKeepsStage(t *testing.T) {
	const config = "TI_FLEX_EXPIRY_BOOST=2026-10-30"
	expiry := time.Date(2026, 10, 30, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		stage       string
		days, pages int
	}{{"routine", 30, 0}, {"urgent", 7, 1}} {
		t.Run(tc.stage, func(t *testing.T) {
			fire := flexFiring(t, "boost")
			start := expiry.AddDate(0, 0, -tc.days)
			if r := fire(start, config); len(r.to("ntfy.sh")) != 1 || len(r.to(poHost)) != tc.pages {
				t.Fatalf("wrong initial delivery: %v", r.sent)
			}
			for _, at := range []time.Time{start.AddDate(0, 0, -1), start.Add(time.Minute)} {
				r := fire(at, config)
				if len(r.to("ntfy.sh")) != 0 || len(r.to(poHost)) != 0 {
					t.Errorf("%s: unexpected delivery or cancellation: %v", at, r.sent)
				}
			}
		})
	}
}

func TestFlexTokenPageOnFirstDetectionAndCancelOnRenewal(t *testing.T) {
	for _, date := range []string{"2026-10-29", "2026-10-22"} {
		t.Run(date, func(t *testing.T) {
			fire := flexFiring(t, "trad-ira")
			at := time.Date(2026, 10, 23, 14, 0, 0, 0, time.UTC)
			cfg := "TI_FLEX_EXPIRY_BOOST=2026-12-31\nTI_FLEX_EXPIRY_TRAD_IRA=" + date
			pages := fire(at, cfg).to("api.pushover.net")
			if len(pages) != 1 {
				t.Fatalf("expected one page, got %q", pages)
			}
			form, err := url.ParseQuery(strings.TrimSpace(pages[0]))
			if err != nil || form.Get("priority") != "2" || !strings.Contains(form.Get("title"), "trad-ira") ||
				!strings.Contains(form.Get("message"), "paper login") || !strings.Contains(form.Get("message"), date) {
				t.Fatalf("wrong emergency: %v, %v", form, err)
			}
			r := fire(at.Add(5*time.Minute), "TI_FLEX_EXPIRY_TRAD_IRA=2027-12-31")
			if got := r.to("api.pushover.net"); len(got) != 1 || strings.Contains(got[0], "priority=") {
				t.Fatalf("renewal should cancel the outstanding emergency: %q", got)
			}
		})
	}
}

func TestFlexTokenMissingOrInvalidWarnsOnce(t *testing.T) {
	fire := flexFiring(t, "boost")
	at := time.Date(2026, 10, 23, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ settings, want string }{
		{"TI_FLEX_EXPIRY_TRAD_IRA=2026-10-24", "not recorded"},
		{"", ""},
		{"TI_FLEX_EXPIRY_BOOST=bad-input", "YYYY-MM-DD"},
		{"TI_FLEX_EXPIRY_BOOST=bad-input", ""},
		{"TI_FLEX_EXPIRY_BOOST=2027-12-31", ""},
		{"", "not recorded"},
	} {
		r := fire(at, tc.settings)
		notes := r.to("ntfy.sh")
		if len(r.to("api.pushover.net")) != 0 || (tc.want == "" && len(notes) != 0) ||
			tc.want != "" && (len(notes) != 1 || !strings.Contains(notes[0], tc.want) ||
				!strings.Contains(notes[0], "TI_FLEX_EXPIRY_BOOST") || strings.Contains(notes[0], "bad-input")) {
			t.Errorf("want %q once without a page, got %v", tc.want, r.sent)
		}
		at = at.Add(7 * 24 * time.Hour)
	}
}

// A recorded date belongs to the login even when the daily summary and
// its ledger are omitted. Operational paging waits for the session.
func TestFlexTokenConfiguredWithoutSummaryWaitsForSession(t *testing.T) {
	dir := t.TempDir()
	args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", dir + "/state.json",
		"-account", "boost", "-channel", "ntfy,pushover"}
	get := env(map[string]string{
		"TI_REPORTER_CONFIG": dir + "/reporter.env", "TI_IBKR_MAINTENANCE_FILE": dir + "/missing.json",
		"TI_NTFY_TOPIC": "synthetic", "TI_PUSHOVER_APP_TOKEN": "synthetic", "TI_PUSHOVER_USER_KEY": "synthetic",
		"TI_FLEX_EXPIRY_BOOST": "2026-10-29", "TI_ESCALATE_AFTER": "session",
	})
	writeFileT(t, dir+"/reporter.env", "TI_FLEX_EXPIRY_BOOST=2027-11-01")
	r := &relay{sent: map[string][]string{}}
	for day, pages := range []int{0, 0, 1, 1} {
		at := time.Date(2026, 10, 24+day, 14, 0, 0, 0, time.UTC)
		if err := run(args, get, func() time.Time { return at }, io.Discard, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		if len(r.to("ntfy.sh")) != 1 || len(r.to("api.pushover.net")) != pages {
			t.Errorf("%s: wanted one alert and %d page(s), got %v", at, pages, r.sent)
		}
	}
}

func TestFlexTokenConfigurationFaultStillPagesAtSession(t *testing.T) {
	const original = "TI_FLEX_EXPIRY_BOOST=2026-10-30"
	midnight := time.Date(2026, 10, 23, 4, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ problem, bad string }{{"missing", ""}, {"invalid", "TI_FLEX_EXPIRY_BOOST=bad-input"}} {
		t.Run(tc.problem, func(t *testing.T) {
			fire := flexFiring(t, "boost")
			for _, step := range []struct {
				hours  int
				config string
			}{{0, original}, {2, tc.bad}} {
				r := fire(midnight.Add(time.Duration(step.hours)*time.Hour), step.config)
				if len(r.to("ntfy.sh")) != 1 || len(r.to(poHost)) != 0 {
					t.Fatalf("hour %d: expected only a notice, got %v", step.hours, r.sent)
				}
			}
			near := midnight.Add(330 * time.Minute)
			r := fire(near, tc.bad)
			form := singlePushoverForm(t, r)
			if len(r.to("ntfy.sh")) != 0 || form.Get("priority") != "2" || !strings.Contains(form.Get("message"), "2026-10-30") {
				t.Errorf("expected only the deferred expiry page, got %v", r.sent)
			}
			if got := fire(near.Add(time.Minute), original).to(poHost); len(got) != 0 {
				t.Errorf("unexpected page or cancellation on restoration: %q", got)
			}
		})
	}
}

func TestFlexTokenConfigurationFaultKeepsEmergency(t *testing.T) {
	fire := flexFiring(t, "boost")
	at := time.Date(2026, 10, 23, 14, 0, 0, 0, time.UTC)
	const original = "TI_FLEX_EXPIRY_BOOST=2026-10-29"
	if got := fire(at, original).to("api.pushover.net"); len(got) != 1 {
		t.Fatalf("expected one emergency, got %q", got)
	}
	for _, tc := range []struct{ config, notice string }{
		{"", "not recorded"},
		{"TI_FLEX_EXPIRY_BOOST=bad-input", "invalid"},
		{original, ""},
	} {
		at = at.Add(time.Minute)
		r := fire(at, tc.config)
		if got := r.to("api.pushover.net"); len(got) != 0 {
			t.Errorf("unexpected cancellation or second page: %q", got)
		}
		got := r.to("ntfy.sh")
		if len(got) != boolCount(tc.notice != "") || len(got) == 1 && !strings.Contains(got[0], tc.notice) {
			t.Errorf("expected only %q, got %q", tc.notice, got)
		}
	}
	if got := fire(at.Add(time.Minute), "TI_FLEX_EXPIRY_BOOST=2027-12-31").to("api.pushover.net"); len(got) != 1 || strings.Contains(got[0], "priority=") {
		t.Errorf("only renewal should cancel the original emergency: %q", got)
	}
}

func TestFlexTokenExpiryDuringMaintenance(t *testing.T) {
	fire := flexFiring(t, "boost")
	// Every date here is before the autumn clock change. 04:00 UTC is midnight in New York.
	midnight := time.Date(2026, 10, 30, 4, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		days, minutes int
		notes, pages  int
	}{
		{30, 0, 1, 0},
		{23, 0, 0, 0},
		{23, 60, 1, 0},
		{7, 0, 1, 0},
		{7, 330, 0, 1},
	} {
		at := midnight.AddDate(0, 0, -tc.days).Add(time.Duration(tc.minutes) * time.Minute)
		r := fire(at, "TI_FLEX_EXPIRY_BOOST=2026-10-30")
		notes := r.to("ntfy.sh")
		if len(notes) != tc.notes || len(r.to(poHost)) != tc.pages || strings.Contains(strings.Join(notes, ""), "scheduled IBKR interruption") {
			t.Errorf("%s: want %d expiry notices and %d pages, got %v", at, tc.notes, tc.pages, r.sent)
		}
	}
}

func TestFlexTokenFailureHook(t *testing.T) {
	const unit = "ti-flex@boost.service"
	const reason = "error 1012: token expired: generate a new one with that account's paper login"
	systemd := newStandInSystemd(t)
	systemd.say("flex: " + reason)
	get := func(k string) string {
		if v := monitored(unit, firstRun)(k); v != "" {
			return v
		}
		return withPushover(k)
	}
	r := &relay{sent: map[string][]string{}}
	if err := notifyAt(t, r, t.TempDir(), systemd, get, tuesday(15, 30), unit, "-channel", "ntfy,pushover"); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{strings.Join(r.to(ntfyHost), ""), singlePushoverForm(t, r).Get("message")} {
		if !strings.Contains(text, reason) {
			t.Errorf("missing expiry instruction: %s", text)
		}
	}
}

// Each step starts from disk, including firings where no sender was eligible.
func flexStep(t *testing.T, path, date string, at time.Time, channels ...sender) {
	t.Helper()
	if errs := flexFaultyStep(t, path, date, at, channels...); len(errs) != 0 {
		t.Fatal(errs)
	}
}

// flexFaultyStep is flexStep for a firing in which a channel may fail: the
// state is saved all the same, and the delivery faults are returned.
func flexFaultyStep(t *testing.T, path, date string, at time.Time, channels ...sender) []error {
	t.Helper()
	return flexPolicyStep(t, path, &pagingPolicy{after: 30 * time.Minute, flexExpiry: map[string]string{"boost": date}}, at, channels...)
}

// flexPolicyStep is flexFaultyStep under the paging policy p.
func flexPolicyStep(t *testing.T, path string, p *pagingPolicy, at time.Time, channels ...sender) []error {
	t.Helper()
	seen, sent, repeats, baselines, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	save := func() error { return saveState(path, seen, sent, repeats, baselines) }
	var closes issueCloses
	errs := p.flexTokenStep("boost", "ledger", channels, nil, &closes, seen, sent, repeats, at, save)
	if err := save(); err != nil {
		t.Fatal(err)
	}
	if len(closes.keys) > 0 {
		errs = append(errs, closes.close(channels, seen, sent, repeats)...)
		if err := save(); err != nil {
			t.Fatal(err)
		}
	}
	return errs
}

// flexOutage records what it takes, and refuses every alert while down.
type flexOutage struct {
	policyRecorder
	down bool
}

func (s *flexOutage) send(a report.Alert, n int) error {
	if s.down {
		return errors.New("synthetic outage")
	}
	return s.policyRecorder.send(a, n)
}

func flexKeys(alerts []report.Alert) []string {
	var keys []string
	for _, a := range alerts {
		keys = append(keys, a.Key)
	}
	return keys
}

// A missing or invalid date keeps the stage of a saved weekly warning
// moving: the saved date still brings its page within seven days of expiry,
// and the escalation closes that date's weekly warning as it does with a
// valid date (reconciliation.md, "Flex token expiry").
func TestFlexTokenConfigurationFaultEscalatesSavedWarning(t *testing.T) {
	const date = "2026-10-29"
	const routine = "flex-token-expiry:boost:routine:" + date
	const urgent = "flex-token-expiry:boost:urgent:" + date
	at := time.Date(2026, 10, 23, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ problem, bad string }{{"missing", ""}, {"invalid", "bad-input"}} {
		t.Run(tc.problem, func(t *testing.T) {
			path := t.TempDir() + "/state.json"
			tr := &fakeTracker{}
			note, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
			flexStep(t, path, date, at.AddDate(0, 0, -3), note, phone, newIssues(tr))
			if got := flexKeys(note.alerts); !slices.Equal(got, []string{routine}) || len(phone.alerts) != 0 || len(tr.issues) != 1 {
				t.Fatalf("expected one weekly warning, got %v and %v", got, flexKeys(phone.alerts))
			}
			warning := tr.issues[0]
			flexStep(t, path, tc.bad, at.AddDate(0, 0, -2), note, phone, newIssues(tr))
			if !warning.open || len(warning.comments) != 0 || len(phone.alerts) != 0 {
				t.Fatal("eight days before expiry the warning should stay open without a page")
			}

			flexStep(t, path, tc.bad, at, note, phone, newIssues(tr))
			if got := flexKeys(phone.alerts); !slices.Equal(got, []string{urgent}) {
				t.Errorf("the saved date should still page, got %v (ntfy %v)", got, flexKeys(note.alerts))
			}
			if warning.open || len(warning.comments) != 1 {
				t.Errorf("escalation left the weekly warning open=%t with %d closing comments", warning.open, len(warning.comments))
			}
			seen, sent, repeats, _, err := loadState(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, channel := range []string{"observed", "escalation", "ntfy", issuesChannel} {
				key := channelKey(channel, routine)
				if seen[key] || !sent[key].IsZero() || repeats[key] != 0 {
					t.Errorf("stale warning record %q", key)
				}
			}
			comments := len(warning.comments)
			flexStep(t, path, date, at.Add(time.Minute), note, phone, newIssues(tr))
			if len(warning.comments) != comments {
				t.Error("restoring the same date sent a late cleared notice for the weekly warning")
			}
		})
	}
}

// A failed close of the weekly warning never withholds the page, and the
// close is retried at the next firing (alerts-and-dashboard.md, "Paging
// invariant").
func TestFlexTokenMissingDatePagesDespiteWarningCloseFailure(t *testing.T) {
	path := t.TempDir() + "/state.json"
	tr := &fakeTracker{}
	note, phone := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
	at := time.Date(2026, 10, 23, 14, 0, 0, 0, time.UTC)
	flexStep(t, path, "2026-10-29", at.AddDate(0, 0, -3), note, phone, newIssues(tr))
	tr.closeFailing = errors.New("synthetic close failure")
	errs := flexFaultyStep(t, path, "", at, note, phone, newIssues(tr))
	if !errors.Is(errors.Join(errs...), tr.closeFailing) {
		t.Errorf("expected the failed close to be reported, got %v", errs)
	}
	if got := flexKeys(phone.alerts); !slices.Equal(got, []string{"flex-token-expiry:boost:urgent:2026-10-29"}) ||
		!slices.Contains(flexKeys(note.alerts), "flex-token-expiry:boost:missing") {
		t.Errorf("expected the page and missing date notice, got %v and %v", got, flexKeys(note.alerts))
	}
	tr.closeFailing = nil
	flexStep(t, path, "", at.Add(time.Minute), note, phone, newIssues(tr))
	if tr.issues[0].open || len(phone.alerts) != 1 {
		t.Error("expected the warning close to retry without a second page")
	}
}

// Pushover taking a page does not excuse a channel that failed: it is sent
// the page once it works, while the date is still invalid.
func TestFlexTokenInvalidDateRetriesFailedChannel(t *testing.T) {
	path := t.TempDir() + "/state.json"
	note, phone := &flexOutage{policyRecorder{channel: "ntfy"}, true}, &policyRecorder{channel: "pushover"}
	at := time.Date(2026, 10, 23, 14, 0, 0, 0, time.UTC)
	if errs := flexFaultyStep(t, path, "2026-10-29", at, note, phone); len(errs) == 0 || len(phone.alerts) != 1 {
		t.Fatalf("expected the page on Pushover and a failure on ntfy, got %v, %v", errs, flexKeys(phone.alerts))
	}
	flexFaultyStep(t, path, "bad-input", at.Add(time.Minute), note, phone)
	note.down = false
	flexStep(t, path, "bad-input", at.Add(2*time.Minute), note, phone)
	const page = "flex-token-expiry:boost:urgent:2026-10-29"
	if got := flexKeys(note.alerts); !slices.Contains(got, page) || len(phone.alerts) != 1 {
		t.Errorf("ntfy should be sent %s once it works, got %v (Pushover %v)", page, got, flexKeys(phone.alerts))
	}
}

// A renewed token's page is over even while its issue is not yet closed: a
// later missing date does not page it again.
func TestFlexTokenMissingDateAfterRenewalDoesNotRepage(t *testing.T) {
	path := t.TempDir() + "/state.json"
	tr := &fakeTracker{}
	phone := &policyRecorder{channel: "pushover"}
	at := time.Date(2026, 10, 23, 14, 0, 0, 0, time.UTC)
	flexStep(t, path, "2026-10-29", at, phone, newIssues(tr))
	if len(phone.alerts) != 1 || len(tr.issues) != 1 {
		t.Fatalf("expected one page and one issue, got %v, %d", flexKeys(phone.alerts), len(tr.issues))
	}
	tr.closeFailing = errors.New("synthetic close failure")
	if errs := flexFaultyStep(t, path, "2027-12-31", at.Add(time.Minute), phone, newIssues(tr)); len(errs) == 0 {
		t.Fatal("expected the failed close to be reported")
	}
	if seen, _, _, _, err := loadState(path); err != nil || !seen[channelKey(issuesChannel, "flex-token-expiry:boost:urgent:2026-10-29")] {
		t.Fatalf("the issue's record should be kept to retry its close: %v, %v", seen, err)
	}
	flexFaultyStep(t, path, "", at.Add(2*time.Minute), phone, newIssues(tr))
	if len(phone.alerts) != 1 {
		t.Errorf("renewed token paged again: %v", flexKeys(phone.alerts))
	}
}

func TestFlexTokenMissingDatePreservesUnsentPageDelay(t *testing.T) {
	path := t.TempDir() + "/state.json"
	phone := &policyRecorder{channel: "pushover"}
	start := time.Date(2026, 10, 24, 14, 0, 0, 0, time.UTC)
	flexStep(t, path, "2026-10-29", start, phone)
	flexStep(t, path, "", start.Add(29*time.Minute), phone)
	if len(phone.alerts) != 0 {
		t.Fatal("paged before the delay elapsed")
	}
	flexStep(t, path, "", start.Add(30*time.Minute), phone)
	if len(phone.alerts) != 1 || phone.alerts[0].Key != "flex-token-expiry:boost:urgent:2026-10-29" {
		t.Fatalf("expected the original page after 30 minutes, got %v", phone.alerts)
	}
}

func TestFlexTokenUndeliveredExpiryGetsFreshDelay(t *testing.T) {
	path := t.TempDir() + "/state.json"
	phone := &policyRecorder{channel: "pushover"}
	start := time.Date(2026, 10, 24, 14, 0, 0, 0, time.UTC)
	const date = "2026-10-29"
	for _, tc := range []struct {
		minutes int
		date    string
		pages   int
	}{
		{0, date, 0},
		{5, "2027-12-31", 0},
		{40, date, 0},
		{69, date, 0},
		{70, date, 1},
	} {
		flexStep(t, path, tc.date, start.Add(time.Duration(tc.minutes)*time.Minute), phone)
		if len(phone.alerts) != tc.pages {
			t.Errorf("minute %d: got %d pages, want %d", tc.minutes, len(phone.alerts), tc.pages)
		}
		if tc.minutes == 5 {
			_, sent, _, _, err := loadState(path)
			if err != nil || len(sent) != 0 {
				t.Errorf("clocks after replacement: %v, %v", sent, err)
			}
		}
	}
}

func TestFlexTokenIssuesResolveOnce(t *testing.T) {
	path := t.TempDir() + "/state.json"
	tr := &fakeTracker{}
	expiry := time.Date(2026, 10, 30, 14, 0, 0, 0, time.UTC)
	const date = "2026-10-30"
	for i, tc := range []struct {
		days        int
		date, stage string
	}{
		{31, "", "missing"},
		{30, date, "routine:" + date},
		{7, date, "urgent:" + date},
		{6, "2027-12-31", ""},
	} {
		flexStep(t, path, tc.date, expiry.AddDate(0, 0, -tc.days), newIssues(tr))
		seen, sent, repeats, _, err := loadState(path)
		if err != nil {
			t.Fatal(err)
		}
		active := boolCount(tc.stage != "")
		key := "flex-token-expiry:boost:" + tc.stage
		current := channelKey(issuesChannel, key)
		if len(seen) != active || len(repeats) != 0 || active == 1 && (!seen[current] || sent[current].IsZero()) {
			t.Errorf("%q: unexpected delivery state: %v %v %v", tc.stage, seen, sent, repeats)
		}
		for k := range sent {
			if active == 0 || !strings.HasSuffix(k, "|"+key) {
				t.Errorf("%q: stale entry %q", tc.stage, k)
			}
		}
		// Each resolution writes a comment, closes the issue and changes its label.
		if len(tr.issues) != i+active || tr.writes != len(tr.issues)+3*i {
			t.Fatalf("%q: %d issues, %d writes", tc.stage, len(tr.issues), tr.writes)
		}
		for j, issue := range tr.issues {
			if issue.open != (j == i) || len(issue.comments) != boolCount(j < i) || issue.open && !strings.Contains(issue.body, issueMarker(key)) {
				t.Errorf("%q: unexpected issue %+v", tc.stage, issue)
			}
		}
	}
}

// With the paging policy bypassed, a page that only the issue took is still
// open: a later missing date sends it to the phone channels that failed.
func TestFlexTokenBypassedPageOnlyOnIssueStaysOpen(t *testing.T) {
	// A fault in the reporter settings leaves the paging policy bypassed.
	bypassed := func(date string) *pagingPolicy {
		return &pagingPolicy{bypass: true, flexExpiry: map[string]string{"boost": date}}
	}
	path := t.TempDir() + "/state.json"
	note, phone := &flexOutage{policyRecorder{channel: "ntfy"}, true}, &flexOutage{policyRecorder{channel: "pushover"}, true}
	at := time.Date(2026, 10, 24, 14, 0, 0, 0, time.UTC)
	flexPolicyStep(t, path, bypassed("2026-10-29"), at, note, phone, newIssues(&fakeTracker{}))
	note.down, phone.down = false, false
	if errs := flexPolicyStep(t, path, bypassed(""), at.Add(time.Minute), note, phone, newIssues(&fakeTracker{})); len(errs) != 0 {
		t.Fatal(errs)
	}
	if got := flexKeys(phone.alerts); len(got) != 1 || got[0] != "flex-token-expiry:boost:urgent:2026-10-29" {
		t.Errorf("the open page should reach Pushover, got %v", got)
	}
}
