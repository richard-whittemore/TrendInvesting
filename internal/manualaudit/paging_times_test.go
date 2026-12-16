package manualaudit

import (
	"testing"
	"time"
)

// The paging times the manual states are read from the reporter's constants and
// required in the section that states them (ADR 0019, "Alerting"; manual
// chapter alerts-and-dashboard.md). A changed constant fails here until the
// manual follows.
func TestPagingManualStatesTheReportersTimes(t *testing.T) {
	const invariant = "Paging invariant"
	text := manualSection(t, "alerts-and-dashboard.md", invariant)
	minutes := func(file, name string) int {
		n, unit := goConst(t, file, name)
		return wholeUnits(t, time.Duration(n)*unit, time.Minute)
	}
	hours := func(file, name string) (int, time.Duration) {
		n, unit := goConst(t, file, name)
		return wholeUnits(t, time.Duration(n)*unit, time.Hour), time.Duration(n) * unit
	}

	grace := minutes("cmd/reporter/gateway.go", "gatewayPagesAfter")
	requireEvery(t, text, invariant, `Gateway logout retains its {N} grace`, bare(grace)+`-minutes?`, "the Gateway logout grace")
	requireEvery(t, text, invariant, `by 01:10 ET, {N} minutes after the reset night ends`, bare(grace), "the grace after the reset night ends")

	loss, _ := hours("cmd/reporter/gatewayjournal.go", "gatewayLinkLossAfter")
	requireEvery(t, text, invariant, `persist for {N} continuous hours`, bare(loss), "the link loss that counts as a logout")
	requireEvery(t, text, invariant, `loss of at least {N} hours without restoration`, bare(loss), "the link loss that counts as a logout")

	// The manual calls both reminder intervals "hourly".
	for _, c := range []struct{ file, name string }{{"cmd/reporter/gateway.go", "gatewayRemindEvery"}, {"cmd/reporter/unitfailed.go", "unitReminderInterval"}} {
		if _, d := hours(c.file, c.name); d != time.Hour {
			t.Errorf("%s is %v; the manual says reminders are hourly, so update it with the constant", c.name, d)
		}
	}
	requireIn(t, text, invariant, `\bhourly\b`, "the hourly reminder")

	const runs = "When the reporter runs"
	when := manualSection(t, "alerts-and-dashboard.md", runs)
	requireEvery(t, when, runs, `a repeat comes every {N} minutes`, bare(minutes("cmd/reporter/main.go", "defaultRepeatInterval")), "the repeat interval")
	requireEvery(t, when, runs, "-ack-within` \\({N} minutes\\)", bare(minutes("cmd/reporter/main.go", "defaultAckWithin")), "the acknowledgement bound")
}
