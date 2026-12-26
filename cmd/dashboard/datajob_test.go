package main

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
)

// The card shows the account's data job last run, in the daily summary's
// wording (docs/manual/alerts-and-dashboard.md, "The data job's line"):
// systemd's answer for the unit and that run's own journal lines. Unreadable
// state is unknown, never success (AGENTS.md: fail closed). systemctl and
// journalctl are stand-ins; every answer here is synthetic.

const dashRun = "0123456789abcdef0123456789abcdef"

func dashShow(state, result, status string) string {
	return "LoadState=loaded\nActiveState=" + state + "\nResult=" + result + "\nExecMainStatus=" + status + "\nInvocationID=" + dashRun +
		"\nExecMainStartTimestamp=Thu 2024-01-04 11:05:01 UTC\nExecMainExitTimestamp=Thu 2024-01-04 11:06:40 UTC\n"
}

// fakeUnits answers systemctl show with show (or fails with showErr) and
// journalctl with journal, recording each call.
type fakeUnits struct {
	show, journal string
	showErr       error
	calls         []string
}

func (f *fakeUnits) run(bin string, args ...string) (string, error) {
	f.calls = append(f.calls, bin+" "+strings.Join(args, " "))
	if bin == "systemctl" {
		return f.show, f.showErr
	}
	return f.journal, nil
}

func dataJobHandler(dir, unit string, f *fakeUnits) http.Handler {
	return newHandlerWith(source{dirs: []string{dir}, dataJobs: map[string]string{dir: unit}, units: unitReader{systemctl: "systemctl", journalctl: "journalctl", run: f.run}}, "SPY", os.ReadFile)
}

func wantDataJob(t *testing.T, h http.Handler, want string, never ...string) {
	t.Helper()
	for _, url := range []string{"/", "/api/summary.json"} {
		rec := get(h, http.MethodGet, url)
		text := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(text, want) {
			t.Errorf("%s: status %d, want %q shown: %s", url, rec.Code, want, text)
		}
		for _, no := range never {
			if strings.Contains(text, no) {
				t.Errorf("%s: %q shown", url, no)
			}
		}
	}
}

func TestTheCardShowsADataJobRunThatSucceeded(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	f := &fakeUnits{show: dashShow("inactive", "success", "0"), journal: "ti-data abc1234\n/var/lib/trend-investing/data/streams/trad-ira/run-1/trad-ira-2024-01-03.jsonl\n"}
	wantDataJob(t, dataJobHandler(dir, "ti-data@trad-ira.service", f),
		"Data job (ti-data@trad-ira.service): last run ended 2024-01-04 11:06Z, succeeded; its stream file holds sessions through 2024-01-03")
	if !strings.Contains(strings.Join(f.calls, "\n"), "_SYSTEMD_INVOCATION_ID="+dashRun) {
		t.Errorf("the run's own journal lines were not read: %q", f.calls)
	}
}

func TestTheCardShowsADataJobRunThatFailed(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	f := &fakeUnits{show: dashShow("failed", "exit-code", "1")}
	wantDataJob(t, dataJobHandler(dir, "ti-data@trad-ira.service", f),
		"Data job (ti-data@trad-ira.service): last run ended 2024-01-04 11:06Z, FAILED (systemd: result exit-code, exit status 1)", ", succeeded")
}

func TestTheCardShowsADataJobWithNoRunRecorded(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	f := &fakeUnits{show: "LoadState=loaded\nActiveState=inactive\nResult=success\nExecMainStatus=0\nInvocationID=\nExecMainStartTimestamp=\nExecMainExitTimestamp=\n"}
	wantDataJob(t, dataJobHandler(dir, "ti-data@trad-ira.service", f),
		"Data job (ti-data@trad-ira.service): no run recorded since the server last started", ", succeeded")
}

func TestTheCardShowsUnreadableDataJobStateAsUnknownNeverSuccess(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	// systemctl failed, though it printed a success: nothing it printed is evidence.
	f := &fakeUnits{show: dashShow("inactive", "success", "0"), showErr: errors.New("Failed to connect to bus")}
	wantDataJob(t, dataJobHandler(dir, "ti-data@trad-ira.service", f),
		"Data job (ti-data@trad-ira.service): last run unknown (systemctl show could not be run); not shown as success", ", succeeded")
	if strings.Contains(strings.Join(f.calls, "\n"), "journalctl") {
		t.Errorf("the journal was read with no run named: %q", f.calls)
	}
}

func TestTheCardShowsAnotherAccountsDataJobAsUnknown(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	f := &fakeUnits{show: dashShow("inactive", "success", "0")}
	wantDataJob(t, dataJobHandler(dir, "ti-data.service", f),
		"Data job (ti-data.service): last run unknown (the unit is not the data job of trad-ira, ti-data@trad-ira.service); not shown as success", ", succeeded")
	if len(f.calls) != 0 {
		t.Errorf("another account's unit was asked of systemd: %q", f.calls)
	}
}

func TestTheCardHasNoDataJobLineWithoutTheFlag(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	text := get(newHandlerWith(source{dirs: []string{dir}}, "SPY", os.ReadFile), http.MethodGet, "/api/summary.json").Body.String()
	if strings.Contains(text, "Data job") || strings.Contains(text, "DataJob") {
		t.Errorf("a data job line with no -data-job: %s", text)
	}
}

func TestDataJobFlagRefusesANameThatIsNotADataJob(t *testing.T) {
	for _, unit := range []string{"ti-engine@boost.service", "ti-data@../x.service", "ti-data@boost.service; reboot", ""} {
		if _, err := dataJobsOf([]string{"/e/boost=" + unit}, nil, []string{"/e/boost"}); err == nil {
			t.Errorf("-data-job %q accepted", unit)
		}
	}
	got, err := dataJobsOf([]string{"/e/boost=ti-data.service", "/e/trad-ira=ti-data@trad-ira.service"}, nil, []string{"/e/boost", "/e/trad-ira"})
	if err != nil || got["/e/boost"] != "ti-data.service" || got["/e/trad-ira"] != "ti-data@trad-ira.service" {
		t.Errorf("dataJobsOf = %v, %v", got, err)
	}
}
