package main

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// Each firing reloads the reporter settings and the same delivery record.
// The relay answers both phone channels without contacting either service.
func flexFiring(t *testing.T, instance string) func(time.Time, string) *relay {
	t.Helper()
	withBaseline(t)
	dir := t.TempDir()
	args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", dir + "/state.json",
		"-channel", "ntfy,pushover", "-account", instance, "-cash-ledger", dir + "/cash-movements.jsonl"}
	config := dir + "/reporter.env"
	get := env(map[string]string{
		"TI_REPORTER_CONFIG": config, "TI_IBKR_MAINTENANCE_FILE": dir + "/missing.json",
		"TI_NTFY_TOPIC": "synthetic", "TI_PUSHOVER_APP_TOKEN": "synthetic", "TI_PUSHOVER_USER_KEY": "synthetic",
	})
	return func(at time.Time, settings string) *relay {
		t.Helper()
		writeFileT(t, config, settings)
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
