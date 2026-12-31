package report

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// KindClockDrift is the server's clock failing its check: ADR 0019 treats a
// negative broker-snapshot age as stale with no tolerance, so a clock behind
// IBKR's withholds every sell. Only a Degraded, Halted or reconciliation alert
// repeats (ADR 0019, "Alerting"), so this one is told once per failure.
const KindClockDrift Kind = "clock-drift"

// ClockCheck is the outcome of one run of the clock check: when it ran,
// whether it passed, and what it said (its output, or why it could not run).
type ClockCheck struct {
	At     time.Time
	Passed bool
	Output string
}

// clockSkew reads the skew from the check's output. deploy/libexec/clock-check.sh
// documents the lines it prints (its "Output" contract): a measured skew is
// "skew <N>s" or "skew of <N>s", N a whole number of seconds with an optional
// minus sign.
var clockSkew = regexp.MustCompile(`\bskew (?:of )?(-?\d+)s\b`)

// clockUnmeasured matches the lines that say no skew was measured: the
// script's refusals before or without a comparison (its "Output" contract),
// and the reporter's own words for a check that could not run or timed out.
var clockUnmeasured = regexp.MustCompile(`(?m)^(?:clock: (?:not synchronised|no reference clock could be measured|TI_CLOCK_)|the check (?:could not be run|timed out|failed and said nothing))`)

// ClockSkewSeconds returns the skew in whole seconds that the check's output
// states (this clock minus the reference), and whether it states one: a clock
// that is not synchronised fails without measuring any.
func ClockSkewSeconds(output string) (int, bool) {
	m := clockSkew.FindStringSubmatch(output)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return n, true
}

// ClockDriftKey is the incident key of a clock failure on host. The clock is
// the host's, not an account's, so every reporter on the host pages and
// clears under this one key.
func ClockDriftKey(host string) string { return "clock-drift:" + host }

// ClockDriftAlert reports a failed clock check on host, the measured skew
// (or that none was measured or the output was unreadable) and the remedy
// (docs/manual/server.md, "The clock"). The caller supplies the number of
// consecutive failures since a channel may take the page on a later failure.
// If failures is below one, the length of the run is unknown and the page
// gives no count (docs/manual/alerts-and-dashboard.md, "The delivery rules").
// The key names only the host, so all consecutive failures share one incident
// whichever account's reporter saw them. The caller resolves and forgets the
// key when a check passes, which makes the next failure a new incident.
func ClockDriftAlert(host string, c ClockCheck, failures int) Alert {
	skew := "No skew could be read from the check's output: it is not in a form clock-check.sh documents, so read what the check said below."
	if said, ok := steppedBackSentence(c.Output); ok {
		skew = said
	} else if s, ok := ClockSkewSeconds(c.Output); ok {
		skew = fmt.Sprintf("Measured skew: %+ds (this clock minus the reference).", s)
	} else if clockUnmeasured.MatchString(c.Output) {
		skew = "No skew was measured: the check failed before it could compare the clock with a reference."
	}
	run := fmt.Sprintf("%d checks in a row have failed", failures)
	if failures < 1 {
		run = "how many checks in a row have failed is not known, since the saved count could not be used"
	}
	return Alert{
		Key: ClockDriftKey(host), Kind: KindClockDrift, Severity: Urgent, AccountID: host, At: c.At,
		Title: fmt.Sprintf("%s: the server's clock failed its check", host),
		Body: fmt.Sprintf("The clock check failed at %s, %s. %s The check said: %s While the clock is wrong every account's engine on this server counts IBKR's account reading as stale and withholds every sell (ADR 0019). "+
			"Remedy (docs/manual/server.md, \"The clock\"): run /usr/local/libexec/trend-investing/clock-check.sh on the server, then fix the time syncing (on the Mac mini, turn on the Mac's automatic date and time). You are told once for the whole server; the incident is resolved when a check passes, and the next failure after that is told again.",
			c.At.UTC().Format(time.RFC3339), run, skew, strings.TrimSpace(c.Output)),
	}
}

// stepBackPrefix and stepBackFreshFails are the words the reporter's step-back
// check output is built from (cmd/reporter's steppedBack): the step's size, and
// the fresh check's result when that check also failed.
const (
	stepBackPrefix     = "the clock stepped back by about "
	stepBackFreshFails = "The check also fails now: "
)

// steppedBackSentence says, for a clock found set back, how far it was set
// back and what the fresh check that followed found. A step back is not a
// check that failed before comparing: the fresh check did run, so the skew
// sentence must not say it could not compare.
func steppedBackSentence(output string) (string, bool) {
	rest, ok := strings.CutPrefix(output, stepBackPrefix)
	if !ok {
		return "", false
	}
	by, _, _ := strings.Cut(rest, ":")
	_, fresh, failed := strings.Cut(output, stepBackFreshFails)
	switch {
	case !failed:
		return fmt.Sprintf("No skew was measured: the clock was found set back by about %s, and the fresh check then passed.", by), true
	default:
		if _, measured := ClockSkewSeconds(fresh); measured {
			return fmt.Sprintf("The clock was found set back by about %s, and the fresh check then failed; its reading is quoted below.", by), true
		}
		return fmt.Sprintf("No skew was measured: the clock was found set back by about %s, and the fresh check then failed: %s", by, fresh), true
	}
}

// ClockSummaryLine is the daily summary's single line for the last clock
// check: when it ran and whether it passed, with what it said.
func ClockSummaryLine(c ClockCheck) string {
	result := "ok"
	if !c.Passed {
		result = "FAILED"
	}
	said := strings.Join(strings.Fields(c.Output), " ")
	return fmt.Sprintf("Clock check: %s at %s (%s)", result, c.At.UTC().Format("2006-01-02 15:04Z"), said)
}
