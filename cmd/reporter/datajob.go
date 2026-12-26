package main

import (
	"errors"
	"slices"
	"strings"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// dataJobUnitFor is the account's data job, Boost's ti-data.service or an
// IRA's ti-data@<instance>.service (docs/manual/market-data.md, "The daily
// data job" and "A job for the IRAs"), when the reporter watches it
// (-resolve-units); otherwise "", and the summary has no data job line.
func dataJobUnitFor(account string, resolveOnly []string) string {
	unit := "ti-data@" + account + ".service"
	if account == "boost" {
		unit = "ti-data.service"
	}
	if account == "" || !slices.Contains(resolveOnly, unit) {
		return ""
	}
	return unit
}

// dataJobSummaryLine is the daily summary's line for unit's last run: systemd's
// answer for the unit and that run's own journal lines, judged by
// report.DataJobLine. The unit matched tradingUnit at startup (-resolve-units)
// and the invocation is read only when it has systemd's shape. It is
// information only: nothing it reads fails the firing, pages or holds back
// the heartbeat.
func dataJobSummaryLine(systemctl, journalctl, unit string) string {
	out, err := unitCommand(systemctl, "show", "--timestamp=utc", "-p", "LoadState", "-p", "ActiveState", "-p", "Result", "-p", "ExecMainStatus", "-p", "InvocationID", "-p", "ExecMainStartTimestamp", "-p", "ExecMainExitTimestamp", unit)
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	var lines []string
	linesErr := errors.New("systemd named no invocation of the shape it gives, so no journal lines were read")
	if run := props["InvocationID"]; err == nil && invocationShape.MatchString(run) {
		own, jerr := unitCommand(journalctl, "-q", "_SYSTEMD_UNIT="+unit, "_SYSTEMD_INVOCATION_ID="+run, "-o", "cat", "--no-pager")
		lines, linesErr = journalLines(own), jerr
	}
	return report.DataJobLine(unit, props, err, lines, linesErr)
}
