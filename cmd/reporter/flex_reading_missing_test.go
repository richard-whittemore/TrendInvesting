package main

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/nysecalendar"
)

// flexReadingFiring runs the reporter for instance with the Flex ledger in
// its own folder, writing the reader's status file (status, or none when
// empty) before each firing, as the reader would have left it.
func flexReadingFiring(t *testing.T, instance string) func(at time.Time, status string) *relay {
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
	writeFileT(t, config, "TI_FLEX_EXPIRY_BOOST=2027-12-31\nTI_FLEX_EXPIRY_TRAD_IRA=2027-12-31\n")
	get := env(map[string]string{
		"TI_REPORTER_CONFIG": config, "TI_ESCALATE_AFTER": "session",
		"TI_IBKR_MAINTENANCE_FILE": "../../deploy/etc/ibkr-maintenance.json.example",
		"TI_NTFY_TOPIC":            "synthetic", "TI_PUSHOVER_APP_TOKEN": "synthetic", "TI_PUSHOVER_USER_KEY": "synthetic",
	})
	return func(at time.Time, status string) *relay {
		t.Helper()
		_ = os.Remove(ledger + ".status.json")
		if status != "" {
			writeFileT(t, ledger+".status.json", status)
		}
		r := &relay{sent: map[string][]string{}}
		if err := run(args, get, func() time.Time { return at }, io.Discard, &http.Client{Transport: r}); err != nil {
			t.Fatal(err)
		}
		return r
	}
}

func nyAt(y int, m time.Month, d, hh, mm int) time.Time {
	return time.Date(y, m, d, hh, mm, 0, 0, nysecalendar.NewYork)
}

func readStatus(checkedAt time.Time, coveredTo string) string {
	return `{"state":"read","checked_at":"` + checkedAt.UTC().Format(time.RFC3339) + `","covered_to":"` + coveredTo + `"}` + "\n"
}

func emergencies(r *relay) []url.Values {
	var out []url.Values
	for _, body := range r.to(poHost) {
		if form, err := url.ParseQuery(strings.TrimSpace(body)); err == nil && form.Get("priority") == "2" {
			out = append(out, form)
		}
	}
	return out
}

// A reading that never ran (the secrets locked, so systemd refused the
// start) leaves the status file at the last session's reading: once the
// morning's deadline has passed on a trading day, one page names the reader
// and the manual row; it is not repeated, and a reading clears it.
func TestFlexReadingNeverRanPagesOnceAndClears(t *testing.T) {
	fire := flexReadingFiring(t, "boost")
	thursday := readStatus(nyAt(2026, 10, 22, 5, 30), "20261021")

	if got := emergencies(fire(nyAt(2026, 10, 23, 8, 30), thursday)); len(got) != 0 {
		t.Fatalf("before the morning's deadline: want no page, got %v", got)
	}
	first := fire(nyAt(2026, 10, 23, 9, 5), thursday)
	if notes := first.to("ntfy.sh"); len(notes) != 1 || !strings.Contains(notes[0], "When no reading ran") {
		t.Errorf("the full text must point to the manual row: %q", notes)
	}
	pages := emergencies(first)
	if len(pages) != 1 {
		t.Fatalf("after the deadline with no reading today: want one page, got %v", pages)
	}
	if msg := pages[0].Get("title"); !strings.Contains(msg, "ti-flex@boost") {
		t.Errorf("page must name the reader: %q", msg)
	}
	if got := emergencies(fire(nyAt(2026, 10, 23, 9, 10), thursday)); len(got) != 0 {
		t.Errorf("the page is sent once, got another: %v", got)
	}
	friday := readStatus(nyAt(2026, 10, 23, 9, 20), "20261022")
	r := fire(nyAt(2026, 10, 23, 9, 25), friday)
	if got := emergencies(r); len(got) != 0 {
		t.Errorf("a reading today clears it, got a page: %v", got)
	}
	if got := r.to(poHost); len(got) != 1 {
		t.Errorf("recovery should cancel the outstanding emergency once: %q", got)
	}
	// Saturday is no session: nothing is due.
	if got := emergencies(fire(nyAt(2026, 10, 24, 12, 0), friday)); len(got) != 0 {
		t.Errorf("weekend: want no page, got %v", got)
	}
	// Monday with no reading since Friday is a new episode.
	if got := emergencies(fire(nyAt(2026, 10, 26, 10, 0), friday)); len(got) != 1 {
		t.Errorf("Monday with no reading: want one page, got %v", got)
	}
}

// No status file, or one that cannot be read as the reader writes it, is
// no proof of a reading (AGENTS.md: fail closed).
func TestFlexReadingMissingOrUnreadableStatusPages(t *testing.T) {
	for name, status := range map[string]string{"absent": "", "damaged": "{not json\n"} {
		t.Run(name, func(t *testing.T) {
			fire := flexReadingFiring(t, "trad-ira")
			if got := emergencies(fire(nyAt(2026, 10, 23, 9, 30), status)); len(got) != 1 {
				t.Fatalf("want one page, got %v", got)
			}
		})
	}
}

// A reading that began this morning, even one set aside, is not this alert:
// its failed unit pages (unitfailed.go).
func TestFlexReadingSetAsideTodayIsNotNeverRan(t *testing.T) {
	fire := flexReadingFiring(t, "boost")
	status := `{"state":"set-aside","checked_at":"` + nyAt(2026, 10, 23, 5, 30).UTC().Format(time.RFC3339) + `"}` + "\n"
	if got := emergencies(fire(nyAt(2026, 10, 23, 9, 30), status)); len(got) != 0 {
		t.Errorf("want no page, got %v", got)
	}
}

// A reporter.env the reporter cannot load fails the firing but still checks
// the tracked readers, so a fault in that file cannot withhold the page
// (ADR 0019: a configuration fault cannot hide capital-safety alerts).
func TestFlexReadingPagesWhenThePagingPolicyCannotLoad(t *testing.T) {
	withBaseline(t)
	dir := t.TempDir()
	ledger := dir + "/flex/boost/cash-movements.jsonl"
	if err := os.MkdirAll(dir+"/flex/boost", 0o700); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, ledger+".status.json", readStatus(nyAt(2026, 10, 22, 5, 30), "20261021"))
	config := dir + "/reporter.env"
	writeFileT(t, config, "TI_FLEX_EXPIRY_BOOST=2027-12-31\nnot a setting\n")
	args := []string{"-journal", writeRun(t, dir, haltedEntries(t)[:3]), "-state", dir + "/state.json",
		"-channel", "ntfy,pushover", "-account", "boost", "-cash-ledger", ledger}
	get := env(map[string]string{
		"TI_REPORTER_CONFIG":       config,
		"TI_IBKR_MAINTENANCE_FILE": "../../deploy/etc/ibkr-maintenance.json.example",
		"TI_NTFY_TOPIC":            "synthetic", "TI_PUSHOVER_APP_TOKEN": "synthetic", "TI_PUSHOVER_USER_KEY": "synthetic",
	})
	r := &relay{sent: map[string][]string{}}
	at := nyAt(2026, 10, 23, 9, 30)
	if err := run(args, get, func() time.Time { return at }, io.Discard, &http.Client{Transport: r}); err == nil {
		t.Fatal("a reporter.env that cannot be loaded must fail the firing")
	}
	if got := emergencies(r); len(got) != 1 || !strings.Contains(got[0].Get("title"), "ti-flex@boost") {
		t.Errorf("want the reader's page despite the configuration fault, got %v", got)
	}
}

// The reader stamps checked_at as it begins and its timer fires on the
// reporter's five-minute marks, so a reading can begin after the firing's
// clock is taken and before the status file is read: that is a reading
// begun, not a stamp ahead of the clock, and pages nothing. A stamp ahead of
// the clock as the file is read still pages (docs/manual/reconciliation.md,
// "When no reading ran").
func TestFlexReadingBegunDuringTheFiringIsNotAheadOfTheClock(t *testing.T) {
	at := nyAt(2026, 10, 23, 9, 5)
	read := func() time.Time { return at.Add(time.Minute) }
	for name, tc := range map[string]struct {
		begun time.Time
		pages int
	}{
		"begun during the firing": {at.Add(30 * time.Second), 0},
		"ahead of the clock":      {at.Add(time.Hour), 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir() + "/flex/boost"
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			ledger := dir + "/cash-movements.jsonl"
			writeFileT(t, ledger+".status.json", `{"state":"running","checked_at":"`+tc.begun.UTC().Format(time.RFC3339)+`"}`+"\n")
			r := &policyRecorder{channel: "ntfy"}
			p := &pagingPolicy{bypass: true}
			errs := p.flexReadingStep("boost", ledger, []sender{r}, nil, &issueCloses{}, map[string]bool{}, map[string]time.Time{}, map[string]int{}, at, read, func() error { return nil })
			if len(errs) != 0 || len(r.alerts) != tc.pages {
				t.Errorf("want %d alert(s), got %v %v", tc.pages, r.alerts, errs)
			}
		})
	}
}
