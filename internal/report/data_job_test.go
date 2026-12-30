package report_test

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// The daily summary's data job line: what systemd says of the job's last run
// (when it ended, whether it succeeded) and, from the run's own journal
// lines, the newest session in the stream file it wrote or found
// (docs/manual/market-data.md, "The daily data job"). An answer that cannot
// be read is shown as unknown, never as success (AGENTS.md: fail closed).

const dataUnit = "ti-data.service"

// finished is systemd's answer for a run of the oneshot data job that ended.
func finished(state, result, status string) map[string]string {
	return map[string]string{
		"LoadState":              "loaded",
		"ActiveState":            state,
		"Result":                 result,
		"ExecMainStatus":         status,
		"InvocationID":           "0123456789abcdef0123456789abcdef",
		"ExecMainStartTimestamp": "Thu 2026-12-24 11:05:01 UTC",
		"ExecMainExitTimestamp":  "Thu 2026-12-24 11:06:40 UTC",
	}
}

func TestDataJobLineForARunThatSucceededNamesItsTimeAndNewestSession(t *testing.T) {
	lines := []string{"ti-data abc1234", "/var/lib/trend-investing/data/streams/boost/run-1/boost-2026-12-23.jsonl"}
	got := report.DataJobLine(dataUnit, finished("inactive", "success", "0"), nil, lines, nil)
	want := "Data job (ti-data.service): last run ended 2026-12-24 11:06Z, succeeded; its stream file holds sessions through 2026-12-23"
	if got != want {
		t.Errorf("line\n got %q\nwant %q", got, want)
	}
}

func TestDataJobLineForASuccessThatWroteNoFileSaysSo(t *testing.T) {
	lines := []string{"ti-data abc1234", "ti-data: session 2026-12-23 is not available yet on this plan; the next firing asks again"}
	got := report.DataJobLine(dataUnit, finished("inactive", "success", "0"), nil, lines, nil)
	if !strings.Contains(got, "succeeded; it wrote or found no stream file") {
		t.Errorf("line %q does not say the run recorded no session", got)
	}
}

func TestDataJobLineForASuccessWhoseJournalCannotBeReadLeavesTheSessionsUnknown(t *testing.T) {
	got := report.DataJobLine(dataUnit, finished("inactive", "success", "0"), nil, nil, errors.New("journalctl: exit status 1"))
	if !strings.Contains(got, "succeeded; the sessions it recorded are unknown (its journal lines could not be read)") {
		t.Errorf("line %q does not leave the sessions unknown", got)
	}
}

func TestDataJobLineForAFailedRunNamesSystemdsResult(t *testing.T) {
	got := report.DataJobLine(dataUnit, finished("failed", "exit-code", "1"), nil, []string{"ti-data refused: Gap: x"}, nil)
	want := "Data job (ti-data.service): last run ended 2026-12-24 11:06Z, FAILED (systemd: result exit-code, exit status 1); journalctl -u ti-data.service gives the reason"
	if got != want {
		t.Errorf("line\n got %q\nwant %q", got, want)
	}
}

func TestDataJobLineForAFailureWithAnInactiveStateIsStillAFailure(t *testing.T) {
	// A run that timed out, or exited non-zero after reset-failed, is no success
	// whatever the state says.
	for _, props := range []map[string]string{finished("inactive", "timeout", "0"), finished("inactive", "success", "1")} {
		if got := report.DataJobLine(dataUnit, props, nil, nil, nil); !strings.Contains(got, "FAILED") {
			t.Errorf("%v: line %q is not a failure", props, got)
		}
	}
}

func TestDataJobLineForAStartSystemdRefusedHasNoExitTime(t *testing.T) {
	props := finished("failed", "resources", "0")
	props["ExecMainStartTimestamp"], props["ExecMainExitTimestamp"] = "", ""
	got := report.DataJobLine(dataUnit, props, nil, nil, nil)
	if !strings.Contains(got, "last run (time not recorded by systemd), FAILED (systemd: result resources, exit status 0)") {
		t.Errorf("line %q", got)
	}
}

func TestDataJobLineWithNoRunRecordedSaysSo(t *testing.T) {
	props := map[string]string{"LoadState": "loaded", "ActiveState": "inactive", "Result": "success", "ExecMainStatus": "0", "InvocationID": "", "ExecMainStartTimestamp": "", "ExecMainExitTimestamp": ""}
	got := report.DataJobLine(dataUnit, props, nil, nil, nil)
	want := "Data job (ti-data.service): no run recorded since the server last started (systemd keeps no earlier runs)"
	if got != want {
		t.Errorf("line\n got %q\nwant %q", got, want)
	}
}

func TestDataJobLineForARunInProgress(t *testing.T) {
	props := finished("activating", "success", "0")
	props["ExecMainExitTimestamp"] = ""
	got := report.DataJobLine(dataUnit, props, nil, nil, nil)
	want := "Data job (ti-data.service): a run is in progress, started 2026-12-24 11:05Z"
	if got != want {
		t.Errorf("line\n got %q\nwant %q", got, want)
	}
	props["ExecMainStartTimestamp"] = ""
	if got := report.DataJobLine(dataUnit, props, nil, nil, nil); got != "Data job (ti-data.service): a run is in progress" {
		t.Errorf("line with no start time %q", got)
	}
}

func TestDataJobLineIsUnknownWhenSystemdsAnswerCannotBeRead(t *testing.T) {
	missing := func(key string) map[string]string {
		p := finished("inactive", "success", "0")
		delete(p, key)
		return p
	}
	badTime := finished("inactive", "success", "0")
	badTime["ExecMainExitTimestamp"] = "yesterday"
	badStart := finished("activating", "success", "0")
	badStart["ExecMainStartTimestamp"] = "soon"
	for name, c := range map[string]struct {
		props map[string]string
		err   error
		why   string
	}{
		"systemctl failed":      {finished("inactive", "success", "0"), errors.New("exit status 1"), "systemctl show failed or its answer could not be read"},
		"no ActiveState":        {missing("ActiveState"), nil, `systemd answered ActiveState ""`},
		"undefined ActiveState": {finished("broken", "success", "0"), nil, `systemd answered ActiveState "broken"`},
		"no Result":             {missing("Result"), nil, "systemd did not answer Result and ExecMainStatus"},
		"no exit status":        {missing("ExecMainStatus"), nil, "systemd did not answer Result and ExecMainStatus"},
		"unreadable exit time":  {badTime, nil, `systemd's time "yesterday" could not be read`},
		"unreadable start time": {badStart, nil, `systemd's time "soon" could not be read`},
		"another state":         {finished("deactivating", "success", "0"), nil, "systemd says the unit is deactivating"},
	} {
		got := report.DataJobLine(dataUnit, c.props, c.err, []string{"/s/boost-2026-12-23.jsonl"}, nil)
		want := "Data job (ti-data.service): last run unknown (" + c.why + "); not shown as success"
		if got != want {
			t.Errorf("%s: line\n got %q\nwant %q", name, got, want)
		}
	}
}

func TestDataJobLineForASuccessWithAnEmptyJournalLeavesTheSessionsUnknown(t *testing.T) {
	// No lines from the run is no evidence that it only waited.
	for _, lines := range [][]string{nil, {}} {
		got := report.DataJobLine(dataUnit, finished("inactive", "success", "0"), nil, lines, nil)
		if !strings.Contains(got, "succeeded; the sessions it recorded are unknown (its journal held no lines from this run)") {
			t.Errorf("%v: line %q does not leave the sessions unknown", lines, got)
		}
	}
}

func TestDataJobLineForAUnitNotLoadedNeverSaysNoRunOrSuccess(t *testing.T) {
	for _, load := range []string{"not-found", "masked", "error"} {
		props := map[string]string{"LoadState": load, "ActiveState": "inactive", "Result": "success", "ExecMainStatus": "0", "InvocationID": "", "ExecMainStartTimestamp": "", "ExecMainExitTimestamp": ""}
		got := report.DataJobLine(dataUnit, props, nil, nil, nil)
		want := "Data job (ti-data.service): the unit is not loaded (systemd LoadState \"" + load + "\"); not shown as success"
		if got != want {
			t.Errorf("LoadState %q: line\n got %q\nwant %q", load, got, want)
		}
	}
	// No load state answered is unknown, not "not loaded".
	empty := finished("inactive", "success", "0")
	empty["LoadState"] = ""
	missing := finished("inactive", "success", "0")
	delete(missing, "LoadState")
	for name, props := range map[string]map[string]string{"empty": empty, "missing": missing} {
		got := report.DataJobLine(dataUnit, props, nil, []string{"/s/boost-2026-12-23.jsonl"}, nil)
		if want := "Data job (ti-data.service): last run unknown (systemd's load state for the unit is unknown); not shown as success"; got != want {
			t.Errorf("%s LoadState: line\n got %q\nwant %q", name, got, want)
		}
	}
}

func TestDataJobLineForAStreamFileWithAnInvalidDateLeavesTheSessionsUnknown(t *testing.T) {
	got := report.DataJobLine(dataUnit, finished("inactive", "success", "0"), nil, []string{"/s/boost-2026-13-45.jsonl"}, nil)
	want := "Data job (ti-data.service): last run ended 2026-12-24 11:06Z, succeeded; the sessions it recorded are unknown (its stream file /s/boost-2026-13-45.jsonl is not named for a valid date)"
	if got != want {
		t.Errorf("line\n got %q\nwant %q", got, want)
	}
}

func TestParseSystemdShow(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      map[string]string
		wantErr   string
	}{
		{"normal", "ActiveState=active\nInvocationID=\n", map[string]string{"ActiveState": "active", "InvocationID": ""}, ""},
		{"blank lines", "\n \t\n  Result=success \r\n\n", map[string]string{"Result": "success"}, ""},
		{"value with equals", "Status= \"a=b\"\n", map[string]string{"Status": " \"a=b\""}, ""},
		{"bare key", "Result=success\n\nActiveState", nil, "line 3"},
		{"repeated key", "ActiveState=\n ActiveState=active", nil, "ActiveState"},
		{"space before equals", "ActiveState =failed\nActiveState=active", nil, "line 1"},
		{"tab before equals", "NRestarts=0\nNRestarts\t=5", nil, "line 2"},
		{"space inside key", "Active State=active", nil, "line 1"},
		{"punctuation in key", "Result!=success", nil, "line 1"},
		{"empty key", "Result=success\n  =x", nil, "line 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := report.ParseSystemdShow(tc.out)
			if tc.wantErr != "" {
				if got != nil || err == nil || !strings.Contains(err.Error(), "unreadable") || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("got %v, %v, want no properties and an unreadable answer naming %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || !maps.Equal(got, tc.want) {
				t.Errorf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// readThrough answers systemctl with show (or showErr) and journalctl with
// journal, recording each call, as ReadDataJob's seam.
func readThrough(show, journal string, showErr error, calls *[]string) report.UnitCommand {
	return func(bin string, args ...string) (string, error) {
		*calls = append(*calls, bin+" "+strings.Join(args, " "))
		if bin == "systemctl" {
			return show, showErr
		}
		return journal, nil
	}
}

const showSuccess = "LoadState=loaded\nActiveState=inactive\nResult=success\nExecMainStatus=0\nInvocationID=0123456789abcdef0123456789abcdef\n" +
	"ExecMainStartTimestamp=Thu 2026-12-24 11:05:01 UTC\nExecMainExitTimestamp=Thu 2026-12-24 11:06:40 UTC\n"

func TestReadDataJobReadsTheRunsOwnJournalLines(t *testing.T) {
	var calls []string
	got := report.ReadDataJob(readThrough(showSuccess, "-- No entries --\n\n/var/lib/trend-investing/data/streams/boost/run-1/boost-2026-12-23.jsonl\n", nil, &calls), "systemctl", "journalctl", dataUnit)
	want := "Data job (ti-data.service): last run ended 2026-12-24 11:06Z, succeeded; its stream file holds sessions through 2026-12-23"
	if got != want {
		t.Errorf("line\n got %q\nwant %q", got, want)
	}
	if len(calls) != 2 || !strings.Contains(calls[1], "_SYSTEMD_UNIT=ti-data.service _SYSTEMD_INVOCATION_ID=0123456789abcdef0123456789abcdef") {
		t.Errorf("calls %q", calls)
	}
}

func TestReadDataJobTakesNothingFromASystemctlThatFailed(t *testing.T) {
	var calls []string
	got := report.ReadDataJob(readThrough(showSuccess, "", errors.New("exit status 1"), &calls), "systemctl", "journalctl", dataUnit)
	if got != "Data job (ti-data.service): last run unknown (systemctl show failed or its answer could not be read); not shown as success" || len(calls) != 1 {
		t.Errorf("line %q, calls %q", got, calls)
	}
}

func TestDataJobReadersRejectMalformedSystemdAnswer(t *testing.T) {
	var calls []string
	run := readThrough("Result=exit-code\n"+showSuccess, "", nil, &calls)
	const want = "Data job (ti-data.service): last run unknown (systemctl show failed or its answer could not be read); not shown as success"
	if got := report.ReadDataJob(run, "systemctl", "journalctl", dataUnit); got != want || len(calls) != 1 {
		t.Errorf("summary line %q, calls %q", got, calls)
	}
	if got := report.ReadDataJobState(run, "systemctl", dataUnit); got != want {
		t.Errorf("dashboard line %q, want %q", got, want)
	}
}

func TestReadDataJobReadsNoJournalForAnInvocationOfAnotherShape(t *testing.T) {
	var calls []string
	show := strings.Replace(showSuccess, "0123456789abcdef0123456789abcdef", "x; rm", 1)
	got := report.ReadDataJob(readThrough(show, "", nil, &calls), "systemctl", "journalctl", dataUnit)
	if !strings.Contains(got, "succeeded; the sessions it recorded are unknown (its journal lines could not be read)") || len(calls) != 1 {
		t.Errorf("line %q, calls %q", got, calls)
	}
}

func TestReadDataJobStateReadsSystemctlOnlyAndLeavesSessionsNotShown(t *testing.T) {
	var calls []string
	got := report.ReadDataJobState(readThrough(showSuccess, "", nil, &calls), "systemctl", dataUnit)
	want := "Data job (ti-data.service): last run ended 2026-12-24 11:06Z, succeeded; the sessions it recorded are not shown here (the daily summary has them)"
	if got != want {
		t.Errorf("line\n got %q\nwant %q", got, want)
	}
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "systemctl show ") {
		t.Errorf("calls %q, want one systemctl show", calls)
	}
}

func TestReadDataJobStateKeepsTheFailedAndUnknownLines(t *testing.T) {
	var calls []string
	failed := strings.NewReplacer("ActiveState=inactive", "ActiveState=failed", "Result=success", "Result=exit-code", "ExecMainStatus=0", "ExecMainStatus=1").Replace(showSuccess)
	got := report.ReadDataJobState(readThrough(failed, "", nil, &calls), "systemctl", dataUnit)
	if !strings.Contains(got, ", FAILED (systemd: result exit-code, exit status 1)") {
		t.Errorf("line %q", got)
	}
	got = report.ReadDataJobState(readThrough(showSuccess, "", errors.New("exit status 1"), &calls), "systemctl", dataUnit)
	if got != "Data job (ti-data.service): last run unknown (systemctl show failed or its answer could not be read); not shown as success" {
		t.Errorf("line %q", got)
	}
}
