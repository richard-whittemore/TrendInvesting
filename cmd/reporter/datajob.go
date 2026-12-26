package main

import (
	"slices"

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

// dataJobSummaryLine is the daily summary's line for unit's last run
// (report.ReadDataJob), read through unitCommand. The unit matched
// tradingUnit at startup (-resolve-units). It is information only: nothing
// it reads fails the firing, pages or holds back the heartbeat.
func dataJobSummaryLine(systemctl, journalctl, unit string) string {
	return report.ReadDataJob(unitCommand, systemctl, journalctl, unit)
}
