package report

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// systemdStates are the ActiveState values systemd defines; any other answer,
// the empty one included, is not evidence of the data job's run.
var systemdStates = map[string]bool{"active": true, "activating": true, "inactive": true, "failed": true, "deactivating": true, "reloading": true, "maintenance": true, "refreshing": true}

// streamFile is the path line the data job prints for the stream file it
// wrote or found, named for the newest session it holds
// (docs/manual/market-data.md, "The daily data job").
var streamFile = regexp.MustCompile(`^/\S*-(\d{4}-\d{2}-\d{2})\.jsonl$`)

// sessionDate is the stream file name's date, a session day.
const sessionDate = "2006-01-02"

// systemdTime is systemd's timestamp under `systemctl show --timestamp=utc`.
const systemdTime = "Mon 2006-01-02 15:04:05 MST"

// ErrJournalNotRead is the journal answer DataJobLine is given by a caller
// that does not read the journal (ReadDataJobState): the line then says the
// sessions are not shown, rather than that reading them failed.
var ErrJournalNotRead = errors.New("the journal is not read here")

// DataJobLine is the daily summary's line for the data job's last run: from
// systemd's answer for the unit (`systemctl show --timestamp=utc -p
// LoadState -p ActiveState -p Result -p ExecMainStatus -p InvocationID -p
// ExecMainStartTimestamp -p ExecMainExitTimestamp`), when it ended and
// whether it succeeded, and from that run's own journal lines the newest
// session in the stream file it printed (docs/manual/market-data.md, "The
// daily data job"). A unit systemd has not loaded (not installed, masked) is
// named as such, never taken for one with no run; no load state answered is
// unknown. A run succeeded only when systemd says inactive, result success
// and exit status 0. An answer that cannot be read makes the run
// unknown, never a success; a journal that cannot be read or holds no line
// from the run, or a stream file not named for a valid date, leaves only the
// sessions unknown (AGENTS.md: fail closed); a caller that reads no journal
// passes ErrJournalNotRead and the line says the sessions are not shown. The
// line is information only.
func DataJobLine(unit string, props map[string]string, propsErr error, lines []string, linesErr error) string {
	head := "Data job (" + unit + "): "
	unknown := func(why string) string { return head + "last run unknown (" + why + "); not shown as success" }
	if propsErr != nil {
		return unknown("systemctl show failed or its answer could not be read")
	}
	load := props["LoadState"]
	if load == "" {
		return unknown("systemd's load state for the unit is unknown")
	}
	if load != "loaded" {
		return fmt.Sprintf("%sthe unit is not loaded (systemd LoadState %q); not shown as success", head, load)
	}
	state := props["ActiveState"]
	if !systemdStates[state] {
		return unknown(fmt.Sprintf("systemd answered ActiveState %q", state))
	}
	if state == "inactive" && props["InvocationID"] == "" && props["ExecMainStartTimestamp"] == "" {
		return head + "no run recorded since the server last started (systemd keeps no earlier runs)"
	}
	if state == "activating" {
		started, err := parseSystemdTime(props["ExecMainStartTimestamp"])
		if err != nil {
			return unknown(err.Error())
		}
		if started == "" {
			return head + "a run is in progress"
		}
		return head + "a run is in progress, started " + started
	}
	if state != "inactive" && state != "failed" {
		return unknown("systemd says the unit is " + state)
	}
	result, haveResult := props["Result"]
	status, haveStatus := props["ExecMainStatus"]
	if !haveResult || !haveStatus {
		return unknown("systemd did not answer Result and ExecMainStatus")
	}
	ended, err := parseSystemdTime(props["ExecMainExitTimestamp"])
	if err != nil {
		return unknown(err.Error())
	}
	when := "last run ended " + ended
	if ended == "" {
		when = "last run (time not recorded by systemd)"
	}
	if state == "failed" || result != "success" || status != "0" {
		return fmt.Sprintf("%s%s, FAILED (systemd: result %s, exit status %s); journalctl -u %s gives the reason", head, when, result, status, unit)
	}
	if errors.Is(linesErr, ErrJournalNotRead) {
		return head + when + ", succeeded; the sessions it recorded are not shown here (the daily summary has them)"
	}
	if linesErr != nil {
		return head + when + ", succeeded; the sessions it recorded are unknown (its journal lines could not be read)"
	}
	if len(lines) == 0 {
		return head + when + ", succeeded; the sessions it recorded are unknown (its journal held no lines from this run)"
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if m := streamFile.FindStringSubmatch(lines[i]); m != nil {
			if _, err := time.Parse(sessionDate, m[1]); err != nil {
				return head + when + ", succeeded; the sessions it recorded are unknown (its stream file " + lines[i] + " is not named for a valid date)"
			}
			return head + when + ", succeeded; its stream file holds sessions through " + m[1]
		}
	}
	return head + when + ", succeeded; it wrote or found no stream file (it waits for a session not yet served, or for the account's first run)"
}

// parseSystemdTime is systemd's timestamp as the summary shows times, or ""
// for the empty answer systemd gives a time it has not recorded.
func parseSystemdTime(stamp string) (string, error) {
	if stamp == "" {
		return "", nil
	}
	at, err := time.Parse(systemdTime, stamp)
	if err != nil {
		return "", fmt.Errorf("systemd's time %q could not be read", stamp)
	}
	return at.UTC().Format("2006-01-02 15:04Z"), nil
}

// UnitCommand runs systemctl or journalctl (bin) with args and returns what
// it printed; the reporter and the dashboard each bound it by their own
// timeout.
type UnitCommand func(bin string, args ...string) (string, error)

// dataJobInvocation is the shape systemd gives an invocation ID; any other
// answer is not put on journalctl's command line.
var dataJobInvocation = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ReadDataJobState is DataJobLine for unit's last run from systemd's answer
// alone, read through run: no journal command is run, so the sessions are
// not shown (ErrJournalNotRead). The dashboard shows this line, its unit
// having no journal group; the daily summary shows ReadDataJob's.
func ReadDataJobState(run UnitCommand, systemctl, unit string) string {
	props, err := dataJobProperties(run, systemctl, unit)
	return DataJobLine(unit, props, err, nil, ErrJournalNotRead)
}

// dataJobProperties reads DataJobLine's properties only from a successful
// systemctl command (ADR 0019, "Alerting": fail closed; docs/manual/server.md,
// "A failed unit").
func dataJobProperties(run UnitCommand, systemctl, unit string) (map[string]string, error) {
	out, err := run(systemctl, "show", "--timestamp=utc", "-p", "LoadState", "-p", "ActiveState", "-p", "Result", "-p", "ExecMainStatus", "-p", "InvocationID", "-p", "ExecMainStartTimestamp", "-p", "ExecMainExitTimestamp", unit)
	if err != nil {
		return nil, err
	}
	return ParseSystemdShow(out)
}

var systemdPropertyName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseSystemdShow reads one unit's systemctl show answer.
// A malformed line or repeated key invalidates the entire answer, so
// ambiguous evidence cannot clear an incident (ADR 0019, "Alerting";
// docs/manual/server.md, "A failed unit").
func ParseSystemdShow(out string) (map[string]string, error) {
	props := map[string]string{}
	for i, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("systemctl show answer is unreadable: line %d has no '='", i+1)
		}
		if key == "" {
			return nil, fmt.Errorf("systemctl show answer is unreadable: line %d has an empty key", i+1)
		}
		if !systemdPropertyName.MatchString(key) {
			return nil, fmt.Errorf("systemctl show answer is unreadable: line %d has an invalid property name", i+1)
		}
		if _, seen := props[key]; seen {
			return nil, fmt.Errorf("systemctl show answer is unreadable: line %d repeats key %q", i+1, key)
		}
		props[key] = value
	}
	return props, nil
}

// ReadDataJob is DataJobLine for unit's last run, read through run: systemd's
// answer for the unit and that run's own journal lines. The caller has
// checked unit is a data job's name. The invocation is read only when it has
// systemd's shape, and only when systemctl succeeded, so nothing a failed
// systemctl printed is taken as evidence (AGENTS.md: fail closed). The
// daily summary shows this line.
func ReadDataJob(run UnitCommand, systemctl, journalctl, unit string) string {
	props, err := dataJobProperties(run, systemctl, unit)
	var lines []string
	linesErr := errors.New("systemd named no invocation of the shape it gives, so no journal lines were read")
	if inv := props["InvocationID"]; err == nil && dataJobInvocation.MatchString(inv) {
		own, jerr := run(journalctl, "-q", "_SYSTEMD_UNIT="+unit, "_SYSTEMD_INVOCATION_ID="+inv, "-o", "cat", "--no-pager")
		for _, line := range strings.Split(own, "\n") {
			if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "-- ") {
				lines = append(lines, line)
			}
		}
		linesErr = jerr
	}
	return DataJobLine(unit, props, err, lines, linesErr)
}
