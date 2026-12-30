package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The daily summary's data job line: the reporter asks systemd for the
// account's data job (Boost's ti-data.service, an IRA's
// ti-data@<instance>.service) when it is among -resolve-units, and reads that
// run's journal lines for the stream file it printed
// (docs/manual/market-data.md, "The daily data job"). The line is
// information only: an answer that cannot be read shows the run as unknown,
// and fails nothing. systemctl and journalctl are stand-ins.

// dataJobSystemd is a systemctl that answers every `show` with the file
// show (failing while broken exists) and a journalctl that prints the file
// journal; both record their arguments.
type dataJobSystemd struct{ dir string }

func newDataJobSystemd(t *testing.T, show, journal string) dataJobSystemd {
	t.Helper()
	s := dataJobSystemd{dir: t.TempDir()}
	linkStandIn(t, s.dir, "systemctl", "#!/bin/sh\nd=${0%/*}\necho \"$@\" >>\"$d/systemctl-calls\"\ntest -e \"$d/broken\" && exit 1\ncat \"$d/show\"\n")
	linkStandIn(t, s.dir, "journalctl", "#!/bin/sh\nd=${0%/*}\necho \"$@\" >>\"$d/journalctl-calls\"\ncat \"$d/journal\"\nexit 0\n")
	_ = os.WriteFile(filepath.Join(s.dir, "show"), []byte(show), 0o600)
	_ = os.WriteFile(filepath.Join(s.dir, "journal"), []byte(journal), 0o600)
	return s
}

func (s dataJobSystemd) breaks() { _ = os.WriteFile(filepath.Join(s.dir, "broken"), nil, 0o600) }
func (s dataJobSystemd) calls(tool string) string {
	raw, _ := os.ReadFile(filepath.Join(s.dir, tool+"-calls"))
	return string(raw)
}

const dataJobRun = "0123456789abcdef0123456789abcdef"

func dataJobShow(state, result, status string) string {
	return "LoadState=loaded\nActiveState=" + state + "\nResult=" + result + "\nExecMainStatus=" + status + "\nInvocationID=" + dataJobRun +
		"\nExecMainStartTimestamp=Thu 2024-01-04 11:05:01 UTC\nExecMainExitTimestamp=Thu 2024-01-04 11:06:40 UTC\n"
}

// summaryWithDataJob runs one firing that sends the daily summary and
// returns what the stdout channel showed.
func summaryWithDataJob(t *testing.T, s dataJobSystemd, extra ...string) string {
	t.Helper()
	fakeEnv, fakeClient := acceptingNtfy(t)
	dir := t.TempDir()
	args := append([]string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "stdout,ntfy", "-summary",
		"-systemctl", filepath.Join(s.dir, "systemctl"), "-journalctl", filepath.Join(s.dir, "journalctl")}, extra...)
	var out bytes.Buffer
	if err := run(args, fakeEnv, func() time.Time { return t0.Add(time.Hour) }, &out, fakeClient); err != nil {
		t.Fatalf("firing: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "daily summary, 2024-01-02") {
		t.Fatalf("no summary:\n%s", out.String())
	}
	return out.String()
}

func TestTheDailySummaryShowsTheDataJobsSuccessfulRun(t *testing.T) {
	s := newDataJobSystemd(t, dataJobShow("inactive", "success", "0"), "ti-data abc1234\n/var/lib/trend-investing/data/streams/boost/run-1/boost-2024-01-03.jsonl\n")
	out := summaryWithDataJob(t, s, "-account", "boost", "-resolve-units", "ti-data.service")
	want := "Data job (ti-data.service): last run ended 2024-01-04 11:06Z, succeeded; its stream file holds sessions through 2024-01-03"
	if !strings.Contains(out, want) {
		t.Errorf("summary lacks %q:\n%s", want, out)
	}
	if calls := s.calls("systemctl"); !strings.Contains(calls, "show --timestamp=utc -p LoadState -p ActiveState -p Result -p ExecMainStatus -p InvocationID -p ExecMainStartTimestamp -p ExecMainExitTimestamp ti-data.service") {
		t.Errorf("systemctl was not asked for the data job's last run:\n%s", calls)
	}
	if calls := s.calls("journalctl"); !strings.Contains(calls, "_SYSTEMD_UNIT=ti-data.service _SYSTEMD_INVOCATION_ID="+dataJobRun) {
		t.Errorf("journalctl was not asked for that run's own lines:\n%s", calls)
	}
}

func TestTheDailySummaryShowsTheDataJobsFailedRun(t *testing.T) {
	s := newDataJobSystemd(t, dataJobShow("failed", "exit-code", "1"), "ti-data refused: Gap: a session is missing\n")
	out := summaryWithDataJob(t, s, "-account", "trad-ira", "-resolve-units", "ti-data@trad-ira.service")
	want := "Data job (ti-data@trad-ira.service): last run ended 2024-01-04 11:06Z, FAILED (systemd: result exit-code, exit status 1); journalctl -u ti-data@trad-ira.service gives the reason"
	if !strings.Contains(out, want) {
		t.Errorf("summary lacks %q:\n%s", want, out)
	}
}

func TestTheDailySummaryShowsADataJobWithNoRunRecorded(t *testing.T) {
	s := newDataJobSystemd(t, "LoadState=loaded\nActiveState=inactive\nResult=success\nExecMainStatus=0\nInvocationID=\nExecMainStartTimestamp=\nExecMainExitTimestamp=\n", "")
	out := summaryWithDataJob(t, s, "-account", "boost", "-resolve-units", "ti-data.service")
	if want := "Data job (ti-data.service): no run recorded since the server last started"; !strings.Contains(out, want) {
		t.Errorf("summary lacks %q:\n%s", want, out)
	}
	if calls := s.calls("journalctl"); calls != "" {
		t.Errorf("journalctl was asked with no run to read:\n%s", calls)
	}
}

func TestTheDailySummaryShowsAnUnreadableDataJobAsUnknownAndStillSends(t *testing.T) {
	s := newDataJobSystemd(t, dataJobShow("inactive", "success", "0"), "/s/boost-2024-01-03.jsonl\n")
	s.breaks()
	out := summaryWithDataJob(t, s, "-account", "boost", "-resolve-units", "ti-data.service")
	if want := "Data job (ti-data.service): last run unknown (systemctl show failed or its answer could not be read); not shown as success"; !strings.Contains(out, want) {
		t.Errorf("summary lacks %q:\n%s", want, out)
	}
	if strings.Contains(out, "succeeded") {
		t.Errorf("an unreadable data job was shown as a success:\n%s", out)
	}
}

func TestTheDailySummaryHasNoDataJobLineWhenTheJobIsNotWatched(t *testing.T) {
	s := newDataJobSystemd(t, dataJobShow("inactive", "success", "0"), "/s/boost-2024-01-03.jsonl\n")
	// Boost's reporter given only an IRA's data job, and a reporter with no
	// -account, show no line and never ask systemd for one.
	for _, extra := range [][]string{{"-account", "boost", "-resolve-units", "ti-data@trad-ira.service"}, {"-resolve-units", "ti-data.service"}} {
		if out := summaryWithDataJob(t, s, extra...); strings.Contains(out, "Data job (") {
			t.Errorf("%v: a data job line for a job this reporter does not watch:\n%s", extra, out)
		}
	}
	if calls := s.calls("systemctl"); strings.Contains(calls, "--timestamp=utc") {
		t.Errorf("systemctl was asked for an unwatched data job's run:\n%s", calls)
	}
}
