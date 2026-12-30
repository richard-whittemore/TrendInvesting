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
// systemd's answer for the unit, and never the journal: the dashboard has no
// journal group, so the sessions are not shown. Unreadable state is unknown,
// never success (AGENTS.md: fail closed). systemctl is a stand-in; every
// answer here is synthetic.

const dashRun = "0123456789abcdef0123456789abcdef"

func dashShow(state, result, status string) string {
	return "LoadState=loaded\nActiveState=" + state + "\nResult=" + result + "\nExecMainStatus=" + status + "\nInvocationID=" + dashRun +
		"\nExecMainStartTimestamp=Thu 2024-01-04 11:05:01 UTC\nExecMainExitTimestamp=Thu 2024-01-04 11:06:40 UTC\n"
}

// fakeUnits answers systemctl show with show (or fails with showErr),
// recording each call; any other command is recorded and answers nothing.
type fakeUnits struct {
	show    string
	showErr error
	calls   []string
}

func (f *fakeUnits) run(bin string, args ...string) (string, error) {
	f.calls = append(f.calls, bin+" "+strings.Join(args, " "))
	if bin == "systemctl" {
		return f.show, f.showErr
	}
	return "", errors.New("not systemctl")
}

func dataJobHandler(dir, unit string, f *fakeUnits) http.Handler {
	return newHandlerWith(source{dirs: []string{dir}, dataJobs: map[string]string{dir: unit}, units: unitReader{systemctl: "systemctl", run: f.run}}, "SPY", os.ReadFile)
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
	f := &fakeUnits{show: dashShow("inactive", "success", "0")}
	wantDataJob(t, dataJobHandler(dir, "ti-data@trad-ira.service", f),
		"Data job (ti-data@trad-ira.service): last run ended 2024-01-04 11:06Z, succeeded; the sessions it recorded are not shown here (the daily summary has them)",
		"stream file")
}

// TestThePageRunsOnlySystemctlOncePerAccount pins the page's time budget
// (unitCommandTimeout) and its sandbox: one systemctl per account's page, and
// never journalctl, which the dashboard's unit has no group to read.
func TestThePageRunsOnlySystemctlOncePerAccount(t *testing.T) {
	dir, _ := iraDirWithSkips(t, "")
	f := &fakeUnits{show: dashShow("inactive", "success", "0")}
	rec := get(dataJobHandler(dir, "ti-data@trad-ira.service", f), http.MethodGet, "/api/summary.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if len(f.calls) != 1 || !strings.HasPrefix(f.calls[0], "systemctl show ") {
		t.Errorf("calls %q, want one systemctl show", f.calls)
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
		"Data job (ti-data@trad-ira.service): last run unknown (systemctl show failed or its answer could not be read); not shown as success", ", succeeded")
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
