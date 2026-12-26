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
// job"); no other name is put on systemctl's command line.
var dataJobUnit = regexp.MustCompile(`^ti-data(@[a-z0-9][a-z0-9-]*)?\.service$`)

// unitCommandTimeout bounds each systemctl run, and runUnitCommand allows
// one second more (WaitDelay) for it to be reaped. A page runs one systemctl
// per account, three accounts in all, one after another, so a hung systemd
// costs at most 3 x (4 + 1) = 15 seconds, within the server's 30-second write
// timeout.
const unitCommandTimeout = 4 * time.Second

// unitReader asks systemd about a data job: run is the seam tests replace; a
// nil run shows no data job line. The dashboard's unit has no journal group,
// so it asks nothing of the journal.
type unitReader struct {
	systemctl string
	run       report.UnitCommand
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
// daily summary's wording (report.ReadDataJobState), read afresh on each request;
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
	return report.ReadDataJobState(units.run, units.systemctl, unit)
}

// runUnitCommand runs systemctl, bounded by
// unitCommandTimeout, and returns what it printed.
func runUnitCommand(bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), unitCommandTimeout)
	defer cancel()
	//nolint:gosec // G204: the binary is the operator's -systemctl flag, and the only other args are systemctl show's fixed options and a unit name that matched dataJobUnit before this call.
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
