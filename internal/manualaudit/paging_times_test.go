package manualaudit

import (
	"fmt"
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
	duration := func(file, name string) time.Duration {
		n, unit := goConst(t, file, name)
		return time.Duration(n) * unit
	}

	grace := minutes("cmd/reporter/gateway.go", "gatewayPagesAfter")
	requireEvery(t, text, invariant, `Gateway logout retains its {N} grace`, bare(grace)+`-minutes?`, "the Gateway logout grace")
	// The reset night ends at 01:00 ET: resetNightEnd (cmd/reporter/gatewayjournal.go)
	// owns that as the literal minute 60 of the day, not as a constant, so it is
	// written here; the clock time the manual gives is that plus the grace.
	if grace >= 60 {
		t.Fatalf("the Gateway logout grace is %d minutes; the manual's 01:MM clock time needs under an hour", grace)
	}
	requireEvery(t, text, invariant, fmt.Sprintf(`by 01:%02d ET, {N} minutes after the reset night ends`, grace), bare(grace), "the grace after the reset night ends, and the clock time it gives")

	loss := wholeUnits(t, duration("cmd/reporter/gatewayjournal.go", "gatewayLinkLossAfter"), time.Hour)
	requireEvery(t, text, invariant, `persist for {N} continuous hours`, bare(loss), "the link loss that counts as a logout")
	requireEvery(t, text, invariant, `loss of at least {N} hours without restoration`, bare(loss), "the link loss that counts as a logout")
	requireEvery(t, text, invariant, `unreachable from a logged-in Gateway for over {N} hours`, bare(loss), "the link-only notice's loss")

	// The manual calls both reminder intervals "hourly".
	for _, c := range []struct{ file, name string }{{"cmd/reporter/gateway.go", "gatewayRemindEvery"}, {"cmd/reporter/unitfailed.go", "unitReminderInterval"}} {
		if d := duration(c.file, c.name); d != time.Hour {
			t.Errorf("%s is %v; the manual says reminders are hourly, so update it with the constant", c.name, d)
		}
	}
	requireIn(t, text, invariant, `followed by the hourly reminder for incident kinds that support reminders`, "the hourly reminder after the first page")
	requireIn(t, text, invariant, `never shorter than the existing hourly interval`, "the hourly reminder floor")
	const maint = "Maintenance windows"
	held := manualSection(t, "alerts-and-dashboard.md", maint)
	requireIn(t, held, maint, `is reminded hourly after that`, "the failed-unit hourly reminder")
	requireEvery(t, held, maint, `pages as soon as its outage is {N} minutes old`, bare(grace), "the Gateway logout grace")
	requireEvery(t, held, maint, `is given the rest of its {N} minutes`, bare(grace), "the grace a short held outage is given when its window ends")
	requireEvery(t, held, maint, `still under {N} minutes old at the close`, bare(grace), "the grace below which a held outage keeps its hold at the close")

	const runs = "When the reporter runs"
	when := manualSection(t, "alerts-and-dashboard.md", runs)
	requireEvery(t, when, runs, `a repeat comes every {N} minutes`, bare(minutes("cmd/reporter/main.go", "defaultRepeatInterval")), "the repeat interval")
	requireEvery(t, when, runs, "-ack-within` \\({N} minutes\\)", bare(minutes("cmd/reporter/main.go", "defaultAckWithin")), "the acknowledgement bound")

	const again = "Repeated until you acknowledge it"
	repeat := bare(minutes("cmd/reporter/main.go", "defaultRepeatInterval"))
	rep := manualSection(t, "alerts-and-dashboard.md", again)
	requireEvery(t, rep, again, "each `-repeat-interval` \\(default {N} minutes", repeat, "the repeat interval the section opens with")
	requireEvery(t, rep, again, "repeats come every `-repeat-interval` \\(default {N} minutes", repeat, "the repeat interval both channels use")
	requireEvery(t, rep, again, `{N} minutes is the program's default`, repeat, "the repeat interval default")
	requireEvery(t, when, runs, `repeats continue overnight, every {N} minutes`, repeat, "the overnight repeat interval")

	const flags = "Running the reporter"
	run := manualSection(t, "alerts-and-dashboard.md", flags)
	requireEvery(t, run, flags, "`-repeat-interval` \\(default {N} minutes", repeat, "the repeat interval default")
	requireEvery(t, run, flags, "`-ack-within` \\(default {N} minutes", bare(minutes("cmd/reporter/main.go", "defaultAckWithin")), "the acknowledgement bound default")
}
