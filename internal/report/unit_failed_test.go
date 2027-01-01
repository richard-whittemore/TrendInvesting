package report_test

import (
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestAFailedUnitPagesUrgentlyWithTheUnitTheReasonAndTheManualRow: a trading
// unit that stops pages once, naming the unit, the last line it wrote as the
// reason, and the manual row the owner reads (ADR 0019, "Alerting").
func TestAFailedUnitPagesUrgentlyWithTheUnitTheReasonAndTheManualRow(t *testing.T) {
	at := time.Date(2026, 10, 22, 15, 4, 0, 0, time.UTC)
	for unit, row := range map[string]string{
		"ti-adapter-boost.service":    `docs/manual/ibkr-adapter.md, "What can go wrong", the row "The adapter's unit failed"`,
		"ti-adapter@trad-ira.service": `docs/manual/ibkr-adapter.md, "What can go wrong", the row "The adapter's unit failed"`,
		"ti-engine@boost.service":     `docs/manual/engine.md, "While it runs", the row "The engine's unit failed"`,
		"ti-reporter@boost.service":   `docs/manual/alerts-and-dashboard.md, "The reporter itself", the row "<host>: <unit> failed"`,
	} {
		const run = "0123456789abcdef0123456789abcdef"
		a := report.UnitFailedAlert("lightsail", unit, run, "reconcile incomplete: open orders unread", at)
		if a.Severity != report.Urgent || a.Kind != report.KindUnitFailed || a.Repeat {
			t.Errorf("%s: severity %v kind %v repeat %v, want urgent, unit-failed, once", unit, a.Severity, a.Kind, a.Repeat)
		}
		if a.Key != report.UnitFailedKey(unit, run) || !strings.HasPrefix(a.Key, report.UnitFailedKeyPrefix(unit)) || !strings.Contains(a.Key, run) {
			t.Errorf("%s: key %q does not name the unit and its failed run", unit, a.Key)
		}
		if other := report.UnitFailedKey(unit, "fedcba9876543210fedcba9876543210"); other == a.Key {
			t.Errorf("%s: two failed runs share the key %q", unit, a.Key)
		}
		if a.Title != "lightsail: "+unit+" failed" {
			t.Errorf("%s: title %q", unit, a.Title)
		}
		for _, want := range []string{unit, "reconcile incomplete: open orders unread", row} {
			if !strings.Contains(a.Body, want) {
				t.Errorf("%s: body lacks %q:\n%s", unit, want, a.Body)
			}
		}
	}
}

// TestAPublicRelayIsSentTheFailedUnitPageWithoutTheJournalLine: a public
// ntfy relay is sent the page's public text, which names the unit and the
// manual row but not the journal line, which stays on the private channels.
func TestAPublicRelayIsSentTheFailedUnitPageWithoutTheJournalLine(t *testing.T) {
	a := report.UnitFailedAlert("lightsail", "ti-engine@boost.service", "0123456789abcdef0123456789abcdef", "reconcile incomplete: open orders unread", time.Date(2026, 10, 22, 15, 4, 0, 0, time.UTC))
	if a.PublicBody == "" || strings.Contains(a.PublicBody, "reconcile incomplete") {
		t.Errorf("public text %q: want one without the journal line", a.PublicBody)
	}
	for _, want := range []string{"ti-engine@boost.service", "docs/manual/engine.md", "journalctl -u ti-engine@boost.service"} {
		if !strings.Contains(a.PublicBody, want) {
			t.Errorf("public text lacks %q:\n%s", want, a.PublicBody)
		}
	}
}

// TestTheReminderNamesWhenTheFailureBeganAndHowManyRunsFailed: a failure
// episode that goes on is reminded under the episode's own key, saying since
// when and how many runs failed, with no journal line (ADR 0019, "Alerting").
func TestTheReminderNamesWhenTheFailureBeganAndHowManyRunsFailed(t *testing.T) {
	since := time.Date(2026, 10, 22, 15, 4, 0, 0, time.UTC)
	const run = "0123456789abcdef0123456789abcdef"
	a := report.UnitStillFailedAlert("lightsail", "ti-reporter@boost.service", run, since, 13, since.Add(time.Hour))
	if a.Key != report.UnitFailedKey("ti-reporter@boost.service", run) || a.Severity != report.Urgent || a.Kind != report.KindUnitFailed {
		t.Errorf("key %q severity %v kind %v: want the episode's key, urgent, unit-failed", a.Key, a.Severity, a.Kind)
	}
	if a.Title != "lightsail: ti-reporter@boost.service still failing" {
		t.Errorf("title %q", a.Title)
	}
	for _, want := range []string{"since 2026-10-22T15:04:00Z", "13 failed runs", "docs/manual/alerts-and-dashboard.md"} {
		if !strings.Contains(a.Body, want) || !strings.Contains(a.PublicBody, want) {
			t.Errorf("reminder lacks %q:\n%s", want, a.Body)
		}
	}
}

// TestTheReasonCarriesNeitherASecretNorAnAccountNorAnAddress: the journal's
// last line is the owner's to read on the server, not on the channels, which
// are given no secret, account number or address.
func TestTheReasonCarriesNeitherASecretNorAnAccountNorAnAddress(t *testing.T) {
	line := "  account DU1234567 refused; posted to https://hc-ping.com/abcd-1234 with key s3cr3tK3y and topic  my-topic\n"
	got := report.UnitFailedReason(line, []string{"s3cr3tK3y", "my-topic", "ab"})
	for _, leak := range []string{"DU1234567", "hc-ping.com", "abcd-1234", "s3cr3tK3y", "my-topic"} {
		if strings.Contains(got, leak) {
			t.Errorf("reason %q leaks %q", got, leak)
		}
	}
	if !strings.Contains(got, "refused") || strings.Contains(got, "\n") {
		t.Errorf("reason %q lost its words or is not one line", got)
	}
	if long := report.UnitFailedReason(strings.Repeat("x ", 500), nil); len([]rune(long)) > 320 {
		t.Errorf("a long reason is not cut: %d runes", len([]rune(long)))
	}
	if report.UnitFailedReason("  \n", nil) == "" {
		t.Error("an empty journal gives an empty reason; it must say there was no line")
	}
}

// TestAFailedUnitJoinsTheStandingWhetherOrNotAnythingElseIsInForce: the page a
// channel is given when it begins names every failed trading unit with its
// manual row, and exists when that is all there is.
func TestAFailedUnitJoinsTheStandingWhetherOrNotAnythingElseIsInForce(t *testing.T) {
	failed := []string{"ti-adapter-boost.service", "ti-engine@boost.service"}

	untouched := report.Alert{Key: "state-at-start:joint", AccountID: "joint"}
	if a, in := report.WithFailedUnits(untouched, false, nil); in || a.Title != "" {
		t.Errorf("no failed unit changed the standing: %+v in force %v", a, in)
	}

	a, in := report.WithFailedUnits(untouched, false, failed)
	if !in || a.Severity != report.Urgent || a.Title != "joint: state at reporter start: Normal, a trading unit is failed" {
		t.Errorf("with nothing else in force: %+v in force %v", a, in)
	}
	for _, text := range []string{a.Body, a.PublicBody} {
		for _, want := range append(failed, "docs/manual/engine.md", "docs/manual/ibkr-adapter.md") {
			if !strings.Contains(text, want) {
				t.Errorf("the text lacks %q: %s", want, text)
			}
		}
	}

	halted := report.Alert{Key: "state-at-start:joint", AccountID: "joint", Severity: report.Urgent, Title: "joint: state at reporter start: Halted", Body: "private.", PublicBody: "public."}
	b, in := report.WithFailedUnits(halted, true, failed[:1])
	if !in || b.Title != halted.Title || !strings.HasPrefix(b.Body, "private. Failed trading unit") || !strings.HasPrefix(b.PublicBody, "public. Failed trading unit") || !strings.Contains(b.Body, failed[0]) {
		t.Errorf("with the engine Halted: %+v", b)
	}
}

// TestAReminderWithoutAKnownCountSaysNoCount: a reminder for an episode no
// later run was named for (one run, or unknown) says the unit is still failing
// without a count, and a count of two or more is said as runs (ADR 0019,
// "Alerting").
func TestAReminderWithoutAKnownCountSaysNoCount(t *testing.T) {
	since := time.Date(2026, 10, 22, 15, 4, 0, 0, time.UTC)
	const run = "0123456789abcdef0123456789abcdef"
	const unit = "ti-engine@boost.service"
	for _, runs := range []int{0, 1} {
		a := report.UnitStillFailedAlert("lightsail", unit, run, since, runs, since.Add(time.Hour))
		for _, body := range []string{a.Body, a.PublicBody} {
			if !strings.Contains(body, "still failing since 2026-10-22T15:04:00Z") || strings.Contains(body, "failed run") {
				t.Errorf("runs %d: the reminder must say still failing since the start, with no count:\n%s", runs, body)
			}
		}
	}
	a := report.UnitStillFailedAlert("lightsail", unit, run, since, 2, since.Add(time.Hour))
	if !strings.Contains(a.Body, "2 failed runs") {
		t.Errorf("runs 2: the reminder lacks %q:\n%s", "2 failed runs", a.Body)
	}
}

// TestTheDataJobsPageNeverSaysSystemdDoesNotRestartIt: the data job is run
// again by its timer, so its page and a state-at-start line say that, while the
// engine's and the adapter's still say a start is the owner's (ADR 0019,
// "Alerting").
func TestTheDataJobsPageNeverSaysSystemdDoesNotRestartIt(t *testing.T) {
	at := time.Date(2026, 10, 22, 15, 4, 0, 0, time.UTC)
	data := report.UnitFailedAlert("lightsail", "ti-data.service", "0123456789abcdef0123456789abcdef", "refused", at)
	for _, text := range []string{data.Body, data.PublicBody} {
		if strings.Contains(text, "does not restart") || strings.Contains(text, "every start is yours") {
			t.Errorf("the data job's page says it is not restarted:\n%s", text)
		}
		if !strings.Contains(text, "timer") {
			t.Errorf("the data job's page does not say its timer runs it again:\n%s", text)
		}
	}
	engine := report.UnitFailedAlert("lightsail", "ti-engine@boost.service", "0123456789abcdef0123456789abcdef", "stopped", at)
	if !strings.Contains(engine.Body, "systemd does not restart the engine or the adapter") {
		t.Errorf("the engine's page lost its restart sentence:\n%s", engine.Body)
	}
	a, _ := report.WithFailedUnits(report.Alert{AccountID: "boost"}, false, []string{"ti-data.service", "ti-engine@boost.service"})
	if strings.Contains(a.Body, "which systemd does not restart: ti-data") || !strings.Contains(a.Body, "timer") {
		t.Errorf("the state-at-start line words the data job as not restarted:\n%s", a.Body)
	}
}

// TestTheStateAtStartLineNamesTheDataJobClauseOnlyWhenTheDataJobIsListed
// keeps the engine's and adapter's line as it was.
func TestTheStateAtStartLineNamesTheDataJobClauseOnlyWhenTheDataJobIsListed(t *testing.T) {
	a, _ := report.WithFailedUnits(report.Alert{AccountID: "boost"}, false, []string{"ti-engine@boost.service"})
	if strings.Contains(a.Body, "data job") || !strings.Contains(a.Body, "which systemd does not restart: ti-engine@boost.service") {
		t.Errorf("the engine's state-at-start line changed:\n%s", a.Body)
	}
}

// The Gateway's unit is restarted by systemd after most stops, so its page
// does not say the owner starts every one, and it names the Gateway's manual row.
func TestTheGatewayUnitsFailedPageSaysWhenSystemdRestartsIt(t *testing.T) {
	a := report.UnitFailedAlert("lightsail", "ti-gateway.service", "0123456789abcdef0123456789abcdef", "login retries stopped", time.Date(2026, 10, 28, 15, 4, 0, 0, time.UTC))
	for _, want := range []string{"systemd starts the Gateway again after most stops", "ti-gateway failed and stays down"} {
		if !strings.Contains(a.Body, want) {
			t.Errorf("body lacks %q: %s", want, a.Body)
		}
	}
	if strings.Contains(a.Body, "does not restart the engine or the adapter") {
		t.Errorf("body tells the owner systemd never restarts the Gateway: %s", a.Body)
	}
}

// TestTheStateAtStartLineSaysWhenSystemdRestartsAGateway: a Gateway's unit has
// Restart=always, so the line lists it apart from the units systemd never
// restarts and says which stops wait for the owner (server.md, "What can go
// wrong, and what happens then"); the port guard is not a Gateway.
func TestTheStateAtStartLineSaysWhenSystemdRestartsAGateway(t *testing.T) {
	a, _ := report.WithFailedUnits(report.Alert{AccountID: "boost"}, false,
		[]string{"ti-gateway.service", "ti-engine@boost.service", "ti-gateway@trad-ira.service", "ti-gateway-guard.service"})
	_, gateways, found := strings.Cut(a.Body, "Failed Gateway unit(s), which systemd starts again after most stops")
	if !found {
		t.Fatalf("no Gateway line: %s", a.Body)
	}
	trading, _, _ := strings.Cut(a.Body, "Failed Gateway unit(s)")
	for _, unit := range []string{"ti-gateway.service", "ti-gateway@trad-ira.service"} {
		if strings.Contains(trading, unit+" (read") || !strings.Contains(gateways, unit+" (read") {
			t.Errorf("%s is not on the Gateway line alone: %s", unit, a.Body)
		}
	}
	for _, unit := range []string{"ti-engine@boost.service", "ti-gateway-guard.service"} {
		if !strings.Contains(trading, unit+" (read") || strings.Contains(gateways, unit+" (read") {
			t.Errorf("%s is not on the line of units systemd does not restart: %s", unit, a.Body)
		}
	}
	if !strings.Contains(gateways, "waits for you") || a.PublicBody != a.Body {
		t.Errorf("the Gateway line does not say a failed one waits for the owner, on both texts: %+v", a)
	}
}

// A late page reports the observation and notification separately. The
// recovery marker carries no time (alerts-and-dashboard.md, "Paging invariant").
func TestUnitFailedRecoveredAlert(t *testing.T) {
	const unit, run, reason = "ti-engine@sample.service", "synthetic", "private journal detail"
	observed := time.Date(2026, 10, 22, 15, 4, 0, 0, time.UTC)
	at := observed.Add(time.Hour)
	a := report.UnitFailedRecoveredAlert("host", unit, run, reason, observed, at)
	if a.Key != report.UnitFailedKey(unit, run) || a.Kind != report.KindUnitFailed || a.Severity != report.Routine ||
		a.Repeat || a.AccountID != "host" || a.At != at || a.Title != "host: "+unit+" failed and recovered" ||
		a.Class(true) != report.CapitalSafety || a.Class(false) != report.Operational {
		t.Fatalf("wrong recovery page: %+v", a)
	}
	for _, body := range []string{a.Body, a.PublicBody} {
		for _, want := range []string{unit, "observed failed at 2026-10-22T15:04:00Z", "delivery of the original page was not confirmed",
			"has since ended", "Notification time 2026-10-22T16:04:00Z", report.UnitManualRow(unit)} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %q in %q", want, body)
			}
		}
	}
	if !strings.Contains(a.Body, reason) || strings.Contains(a.PublicBody, reason) || !strings.Contains(a.PublicBody, "server only") {
		t.Errorf("journal visibility: private %q public %q", a.Body, a.PublicBody)
	}
}

// Only the recovery page is a unit recovery: another routine unit-failed
// alert is not, so it keeps the usual due check.
func TestIsUnitFailedRecovered(t *testing.T) {
	at := time.Date(2026, 10, 31, 16, 0, 0, 0, time.UTC)
	rec := report.UnitFailedRecoveredAlert("host", "u.service", "run", "", at, at)
	if !report.IsUnitFailedRecovered(rec) {
		t.Fatal("recovery page not recognised")
	}
	rec.Title = report.StateNotSavedTitle + rec.Title
	if !report.IsUnitFailedRecovered(rec) {
		t.Fatal("recovery page with the not-saved prefix not recognised")
	}
	other := report.UnitFailedAlert("host", "u.service", "run", "", at)
	other.Severity = report.Routine
	if report.IsUnitFailedRecovered(other) {
		t.Fatal("a routine failure page taken for a recovery")
	}
}
