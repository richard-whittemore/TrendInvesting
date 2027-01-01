package report

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
)

// KindUnitFailed is a unit (the engine, the adapter, the reporter or the data
// job) that stopped and is failed. systemd never restarts the engine or the
// adapter (ADR 0027, the restart model), so a stop waits for the owner; the
// data job is run again by its timer. The page is how the owner learns of it
// within minutes (ADR 0019, "Alerting").
const KindUnitFailed Kind = "unit-failed"

// UnitFailedKey is the alert key of one failure episode of a unit: the unit
// and systemd's invocation ID of the run that began it. Later failed runs of
// the unit before it is seen well again belong to the same episode and its
// key (ADR 0019, "Alerting": each incident once). The caller resolves and
// forgets the page once the episode is over and delivery is recorded.
func UnitFailedKey(unit, invocation string) string { return UnitFailedKeyPrefix(unit) + invocation }

// UnitFailedKeyPrefix begins the key of every failed run of unit.
func UnitFailedKeyPrefix(unit string) string { return "unit-failed:" + unit + "/" }

// UnitManualRows names, by unit-name prefix, the manual row the owner reads.
var UnitManualRows = []struct{ prefix, row string }{
	{"ti-adapter-", `docs/manual/ibkr-adapter.md, "What can go wrong", the row "The adapter's unit failed"`},
	{"ti-adapter@", `docs/manual/ibkr-adapter.md, "What can go wrong", the row "The adapter's unit failed"`},
	{"ti-engine@", `docs/manual/engine.md, "While it runs", the row "The engine's unit failed"`},
	{"ti-gateway@", `docs/manual/server.md, "The Traditional IRA's Gateway" and "The Gateway is logged out", Gateway healer`},
	{"ti-gateway.", `docs/manual/server.md, "What can go wrong, and what happens then", the row "ti-gateway failed and stays down" (login file, or login retries stopped)`},
	{"ti-data.", `docs/manual/server.md, "What can go wrong, and what happens then", the row "The data job fails"`},
	{"ti-data@", `docs/manual/server.md, "What can go wrong, and what happens then", the row "The data job fails"`},
	{"ti-memory.", `docs/manual/server.md, "What can go wrong, and what happens then", the row "The memory sample fails"`},
	{"ti-cpu-steal.", `docs/manual/server.md, "What can go wrong, and what happens then", the row "CPU steal stays high"`},
	{"ti-network-watchdog.", `docs/manual/server.md, "What can go wrong, and what happens then", the row "The network failed and was restarted"`},
	{"ti-flex@", `docs/manual/reconciliation.md, "What can go wrong, and what the program does then", the rows that begin "ti-flex@<instance> failed"`},
}

// UnitManualRow is the manual row for a failed unit; every other unit is
// explained in the alerts chapter.
func UnitManualRow(unit string) string {
	for _, r := range UnitManualRows {
		if strings.HasPrefix(unit, r.prefix) {
			return r.row
		}
	}
	return `docs/manual/alerts-and-dashboard.md, "The reporter itself", the row "<host>: <unit> failed"`
}

// isDataJob is Boost's data job, ti-data.service, or an IRA's instance of it,
// ti-data@<instance>.service: each is run again by its timer, so its page and
// a state-at-start line say the timer runs it again instead of "systemd does
// not restart it" (ADR 0019, "Alerting"; ADR 0027, the restart model: systemd
// never restarts the engine or the adapter). Only timer-retried data jobs
// qualify; an engine, adapter or reporter unit must never match, or its page
// would tell the owner it restarts by itself.
func isDataJob(unit string) bool {
	return strings.HasPrefix(unit, "ti-data.") || strings.HasPrefix(unit, "ti-data@")
}

// isFlexReader is an account's Flex reader, ti-flex@<instance>.service: run
// again by its timer at the next firing like a data job, so it is paged once
// and only resolved (ADR 0019, "Alerting"; lessons L8).
func isFlexReader(unit string) bool { return strings.HasPrefix(unit, "ti-flex@") }

// isGateway is an IB Gateway's unit, ti-gateway.service or an instance's
// ti-gateway@<instance>.service, which systemd restarts after most stops
// (docs/manual/server.md, "What can go wrong, and what happens then"). The
// port guard, ti-gateway-guard.service, must never match: nothing restarts it.
func isGateway(unit string) bool {
	return strings.HasPrefix(unit, "ti-gateway.") || strings.HasPrefix(unit, "ti-gateway@")
}

// isTimerJob is a unit its timer runs again: a data job, Flex reader, memory
// sampler, CPU steal check or network watchdog (ADR 0019, "Alerting";
// lessons-2026-10.md L1/L8).
func isTimerJob(unit string) bool {
	return isDataJob(unit) || isFlexReader(unit) || unit == "ti-memory.service" || unit == cpuStealUnit || unit == networkWatchdogUnit
}

// The host's two watch jobs, whose failure is the page for what they watch
// (docs/manual/server.md, "CPU steal" and "The network watchdog").
const (
	cpuStealUnit        = "ti-cpu-steal.service"
	networkWatchdogUnit = "ti-network-watchdog.service"
)

// restartSentence says who starts the failed unit again, per unit. The rule
// is the restart model (ADR 0027): systemd never restarts the engine or the
// adapter, so a stop waits for the owner; the data job is the exception,
// run again by its timer, ti-data.timer or ti-data@.timer (ADR 0019, "Alerting").
func restartSentence(unit string) string {
	if unit == "ti-memory.service" {
		return "The memory sampler is run again by its timer at the next firing; fix the cause and retry to avoid gaps in the measurement week."
	}
	if unit == cpuStealUnit {
		return "CPU steal stayed above 30% for 15 minutes, or could not be read, or its saved readings were corrupt: the last journal line says which. High steal means the server is being given less CPU than it asks for, usually because its CPU credits have run out. The check is run again by its timer every five minutes."
	}
	if unit == networkWatchdogUnit {
		return "The watchdog restarted networking (never the machine) because the primary interface had failed or lost its address, or the watchdog itself failed: its last journal line says which. It is run again by its timer every minute."
	}
	if isDataJob(unit) {
		return "The data job is run again by its timer at the next firing; you need not start it unless you fixed its cause and want the session recorded sooner."
	}
	if isFlexReader(unit) {
		return "The Flex reader is run again by its timer at the next firing; you need not start it unless you fixed its cause and want the ledger read sooner."
	}
	if isGateway(unit) {
		return "systemd starts the Gateway again after most stops; a stop it does not restart on (the login file, or the bound on login attempts) waits for you."
	}
	return "systemd does not restart the engine or the adapter: every stop is for you to read and every start is yours."
}

// episodeSentence says how often the owner is told and when the page ends,
// per unit. The rule is each incident once (ADR 0019, "Alerting"); the data
// job is the exception, never reminded, because its timer runs it again and
// its incident ends when a run ends well.
func episodeSentence(unit string) string {
	if isTimerJob(unit) {
		return "You are told once for this failure; a run that fails again is the same failure and is not paged again, and the incident is resolved when a run ends well."
	}
	return "You are told once for this failure; a run that fails again before the unit is seen well is not paged again, only reminded under the configured paging policy, and the incident is resolved when the unit is seen well."
}

const unitFailedReasonLabel = " The failed run's last journal line: "

// UnitFailedAlert is the urgent page for a failed run of a unit: its name,
// the reason (the failed run's own last line, or systemd's line about it,
// already cleaned by UnitFailedReason) and the manual row to read. It carries
// no account number, balance or secret, and its public text, for a public
// ntfy relay, leaves out the journal line, which is read on the server.
func UnitFailedAlert(host, unit, invocation, reason string, at time.Time) Alert {
	head := fmt.Sprintf("The unit %s is failed as of %s.", unit, at.UTC().Format(time.RFC3339))
	tail := fmt.Sprintf("%s Read %s, then `journalctl -u %s` on the server. %s", restartSentence(unit), UnitManualRow(unit), unit, episodeSentence(unit))
	return Alert{
		Key: UnitFailedKey(unit, invocation), Kind: KindUnitFailed, Severity: Urgent, AccountID: host, At: at,
		Title:      fmt.Sprintf("%s: %s failed", host, unit),
		Body:       head + unitFailedReasonLabel + reason + "\n" + tail,
		PublicBody: head + " Its last journal line is on the server only.\n" + tail,
	}
}

// UnitFailedRecoveredAlert reports an ended episode with no confirmed page
// under its original key and routing class (ADR 0019, "Alerting";
// alerts-and-dashboard.md, "Paging invariant"). The notification time is
// not the recovery time. Only the private body carries the cleaned reason.
func UnitFailedRecoveredAlert(host, unit, invocation, reason string, observedAt, at time.Time) Alert {
	head := fmt.Sprintf("The unit %s was observed failed at %s and delivery of the original page was not confirmed. The episode has since ended. Notification time %s.",
		unit, observedAt.UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339))
	tail := fmt.Sprintf("Read %s and check `journalctl -u %s` on the server.", UnitManualRow(unit), unit)
	return Alert{
		Key: UnitFailedKey(unit, invocation), Kind: KindUnitFailed, Severity: Routine, AccountID: host, At: at,
		Title:      fmt.Sprintf("%s: %s failed and recovered", host, unit),
		Body:       head + unitFailedReasonLabel + reason + "\n" + tail,
		PublicBody: head + " Its last journal line is on the server only.\n" + tail,
	}
}

// unitFailedRecoveredSuffix ends the title of every recovery page
// (UnitFailedRecoveredAlert, whose title literal must end with it), whatever
// prefix a not-saved note adds.
const unitFailedRecoveredSuffix = " failed and recovered"

// IsUnitFailedRecovered is whether a is an owed unit recovery page
// (UnitFailedRecoveredAlert): a routine unit-failed alert with its title. No
// other alert is one, so no other skips the usual due check
// (alerts-and-dashboard.md, "Paging invariant").
func IsUnitFailedRecovered(a Alert) bool {
	return a.Kind == KindUnitFailed && a.Severity == Routine && strings.HasSuffix(a.Title, unitFailedRecoveredSuffix)
}

// UnitStillFailedAlert is the reminder for a failure episode that goes on: the
// unit is still failing since the page of since, the episode's first. runs is
// the episode's failed runs known, its first included (1 plus the later runs
// counted); the count is shown from two, and below two no later run was
// counted, so it is left out rather than said wrong.
// It is sent under the episode's key at the caller's paging interval
// (alerts-and-dashboard.md, "Paging invariant") and carries no journal line.
func UnitStillFailedAlert(host, unit, invocation string, since time.Time, runs int, at time.Time) Alert {
	count := ""
	if runs >= 2 {
		count = fmt.Sprintf(", %d failed runs", runs)
	}
	body := fmt.Sprintf("The unit %s is still failing since %s%s, as of %s. Read %s, then `journalctl -u %s` on the server. "+
		"This reminder follows the configured paging policy while the unit keeps failing; the incident is resolved when the unit is seen well.",
		unit, since.UTC().Format(time.RFC3339), count, at.UTC().Format(time.RFC3339), UnitManualRow(unit), unit)
	return Alert{
		Key: UnitFailedKey(unit, invocation), Kind: KindUnitFailed, Severity: Urgent, AccountID: host, At: at,
		Title: fmt.Sprintf("%s: %s still failing", host, unit),
		Body:  body, PublicBody: body,
	}
}

// maxUnitReason is the most of a journal line kept for a page.
const maxUnitReason = 300

var (
	reasonURL = regexp.MustCompile(`https?://\S+`)
	// reasonAccount is a second account shape the reason masks after the
	// shared rule of internal/accountid, for the shapes only it covers (three
	// capitals not starting DU or DF and six or more digits; one or two
	// capitals other than U, DU or DF and ten or more digits), so no number
	// either rule finds reaches a channel
	// (docs/live-trading/lessons-2026-10.md L12). It is matched against a
	// whole reasonToken, as internal/accountid matches its rule, so a number
	// between underscores is masked too.
	reasonAccount = regexp.MustCompile(`^[A-Z]{1,3}\d{6,}$`)
	// reasonToken is a run of ASCII letters and digits, the word
	// reasonAccount is matched against.
	reasonToken = regexp.MustCompile(`[A-Za-z0-9]+`)
	// reasonInWord is the shared rule's shapes found anywhere inside a
	// reasonToken (internal/accountid), for a number after a quoted escape
	// such as bad\nDU0000002 or inside a longer word such as a delivery ID
	// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
	// A match that holds a digit masks the whole word; one of capitals alone
	// (DUPLICATE) does not.
	reasonInWord = regexp.MustCompile(`[A-Z]{1,2}\d{5,}|D[UF][0-9A-Z]{5,}|D?U\d{4,}`)
)

// hasInWordAccount reports whether t, a reasonToken, holds a reasonInWord
// match with a digit in it.
func hasInWordAccount(t string) bool {
	for _, m := range reasonInWord.FindAllString(t, -1) {
		if strings.ContainsAny(m, "0123456789") {
			return true
		}
	}
	return false
}

// maskReasonAccount is the reason's replacement for an account number.
func maskReasonAccount(string) string { return "[account]" }

// UnitFailedReason cleans a unit's last journal line for a page: one line,
// cut to maxUnitReason runes with "..." after them when longer, with every
// address, every IBKR-style account number (every one the shared rule of
// internal/accountid finds, between underscores or punctuation too,
// reasonAccount's, and every word holding one, see reasonInWord) and every
// value in secrets (those of four bytes or more) taken
// out, since the channels are given no secret or account (the secrets file's
// own values are the ones a unit might echo). An empty line says so.
func UnitFailedReason(line string, secrets []string) string {
	line = strings.Join(strings.Fields(line), " ")
	if line == "" {
		return "(the unit wrote no journal line)"
	}
	for _, s := range secrets {
		if len(s) >= 4 {
			line = strings.ReplaceAll(line, s, "[secret]")
		}
	}
	line = reasonURL.ReplaceAllString(line, "[address]")
	line = accountid.Replace(line, maskReasonAccount)
	line = reasonToken.ReplaceAllStringFunc(line, func(t string) string {
		if reasonAccount.MatchString(t) || hasInWordAccount(t) {
			return maskReasonAccount(t)
		}
		return t
	})
	if r := []rune(line); len(r) > maxUnitReason {
		line = string(r[:maxUnitReason]) + "..."
	}
	return line
}

// WithFailedUnits adds the failed trading units to the account's standing
// (a, inForce from StateAtStartAlert): named in its text when something else
// is in force, and as the whole of it when nothing is, so a reporter that
// begins delivering to a channel tells it of a unit that failed before.
func WithFailedUnits(a Alert, inForce bool, failed []string) (Alert, bool) {
	if len(failed) == 0 {
		return a, inForce
	}
	var rows, gateways, data []string
	for _, unit := range failed {
		row := fmt.Sprintf("%s (read %s)", unit, UnitManualRow(unit))
		if isTimerJob(unit) {
			data = append(data, row)
			continue
		}
		if isGateway(unit) {
			gateways = append(gateways, row)
			continue
		}
		rows = append(rows, row)
	}
	var parts []string
	if len(rows) > 0 {
		parts = append(parts, "Failed trading unit(s), which systemd does not restart: "+strings.Join(rows, "; ")+".")
	}
	if len(gateways) > 0 {
		parts = append(parts, "Failed Gateway unit(s), which systemd starts again after most stops; one left failed (the login file, the bound on login attempts, or too many starts in ten minutes) waits for you: "+strings.Join(gateways, "; ")+".")
	}
	if len(data) > 0 {
		parts = append(parts, "Failed data job or Flex reader, which its timer runs again: "+strings.Join(data, "; ")+".")
	}
	line := strings.Join(parts, " ")
	if !inForce {
		a.Severity = Urgent
		a.Title = fmt.Sprintf("%s: state at reporter start: %s", a.AccountID, "Normal, a trading unit is failed")
		a.Body, a.PublicBody = line, line
		return a, true
	}
	a.Body += " " + line
	a.PublicBody += " " + line
	return a, true
}
