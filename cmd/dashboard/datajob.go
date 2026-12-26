package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// dataJobUnit is a data job's unit name, Boost's ti-data.service or an IRA's
// ti-data@<instance>.service (docs/manual/market-data.md, "The daily data
// job"); no other name is put on systemctl's or journalctl's command line.
var dataJobUnit = regexp.MustCompile(`^ti-data(@[a-z0-9][a-z0-9-]*)?\.service$`)

// unitCommandTimeout bounds each systemctl or journalctl run. A page reads at
// most two per account, three accounts in all, so a hung systemd still lets
// the page answer within the server's 30-second write timeout.
const unitCommandTimeout = 4 * time.Second

// unitReader asks systemd and the journal about a data job: run is the seam
// tests replace; a nil run shows no data job line.
type unitReader struct {
	systemctl, journalctl string
	run                   report.UnitCommand
}

// dataJobsOf places each -data-job value as ledgersOf places a ledger, and
// refuses a name that is not a data job's: one account's run shown on
// another's card would mislead about both.
func dataJobsOf(values, journals, dirs []string) (map[string]string, error) {
	out, err := placeBySource("-data-job", "data job unit", values, journals, dirs)
	if err != nil {
		return nil, err
	}
	for _, unit := range out {
		if !dataJobUnit.MatchString(unit) {
			return nil, fmt.Errorf("dashboard: -data-job %q is not a data job's unit (ti-data.service or ti-data@<instance>.service)", unit)
		}
	}
	return out, nil
}

// dataJobLine is the card's line for the account's data job last run, in the
// daily summary's wording (report.ReadDataJob), read afresh on each request;
// "" when no unit is given. A unit that is not this account's own (Boost's
// ti-data.service, an IRA's ti-data@<instance>.service) is not asked of
// systemd and is shown as unknown. The line is information only: it pages
// nothing and fails no page (docs/manual/alerts-and-dashboard.md, "The data
// job's line").
func dataJobLine(unit, instance string, units unitReader) string {
	if unit == "" || units.run == nil {
		return ""
	}
	own := "ti-data@" + instance + ".service"
	if instance == "boost" {
		own = "ti-data.service"
	}
	if unit != own {
		return fmt.Sprintf("Data job (%s): last run unknown (the unit is not the data job of %s, %s); not shown as success", unit, instance, own)
	}
	return report.ReadDataJob(units.run, units.systemctl, units.journalctl, unit)
}

// runUnitCommand runs systemctl or journalctl, bounded by
// unitCommandTimeout, and returns what it printed.
func runUnitCommand(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), unitCommandTimeout)
	defer cancel()
	//nolint:gosec // G204: the binary is the operator's -systemctl or -journalctl flag, and every unit name in args matched dataJobUnit (and the invocation systemd's shape) before this call.
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("%s timed out after %s", filepath.Base(bin), unitCommandTimeout)
	}
	return stdout.String(), err
}
