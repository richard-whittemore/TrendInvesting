package report_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// TestAnIRADataJobIsWordedAsTheDataJob: an IRA's data job instance
// (ti-data@<instance>.service) is run again by its timer like Boost's, so its
// page says so and gives the data job's manual row (ADR 0019, "Alerting").
func TestAnIRADataJobIsWordedAsTheDataJob(t *testing.T) {
	at := time.Date(2026, 10, 22, 15, 4, 0, 0, time.UTC)
	page := report.UnitFailedAlert("lightsail", "ti-data@trad-ira.service", "0123456789abcdef0123456789abcdef", "refused", at)
	for _, text := range []string{page.Body, page.PublicBody} {
		if strings.Contains(text, "does not restart") || !strings.Contains(text, "timer") {
			t.Errorf("the IRA data job's page does not say its timer runs it again:\n%s", text)
		}
	}
	if row := report.UnitManualRow("ti-data@trad-ira.service"); !strings.Contains(row, "The data job fails") {
		t.Errorf("the IRA data job's manual row is %q", row)
	}
	a, _ := report.WithFailedUnits(report.Alert{AccountID: "trad-ira"}, false, []string{"ti-data@trad-ira.service"})
	if strings.Contains(a.Body, "which systemd does not restart: ti-data") {
		t.Errorf("the state-at-start line words the IRA data job as not restarted:\n%s", a.Body)
	}
}

// TestMemorySampleIsWordedAsATimerJob preserves the retry and episode wording
// for measurement failures (lessons-2026-10.md L1/L8; ADR 0019, "Alerting").
func TestMemorySampleIsWordedAsATimerJob(t *testing.T) {
	page := report.UnitFailedAlert("lightsail", "ti-memory.service", "0123456789abcdef0123456789abcdef", "refused", time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC))
	for _, text := range []string{page.Body, page.PublicBody} {
		for _, want := range []string{"timer at the next firing", "The memory sample fails", "resolved when a run ends well"} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %q in %s", want, text)
			}
		}
	}
}

// TestHostJobsAreWordedByWhatTheirFailureMeans: a steal page and a network
// page say what happened in text that a public relay may carry, and name a
// manual row that exists (docs/manual/server.md, "CPU steal" and "The network
// watchdog"; ADR 0019, "Alerting").
func TestHostJobsAreWordedByWhatTheirFailureMeans(t *testing.T) {
	manual, err := os.ReadFile("../../docs/manual/server.md")
	if err != nil {
		t.Fatal(err)
	}
	for unit, want := range map[string][]string{
		"ti-cpu-steal.service":        {"above 30% for 15 minutes", "its saved readings were corrupt", "CPU steal stays high", "resolved when a run ends well"},
		"ti-network-watchdog.service": {"restarted networking", "never the machine", "The network failed and was restarted", "resolved when a run ends well"},
	} {
		page := report.UnitFailedAlert("lightsail", unit, "0123456789abcdef0123456789abcdef", "synthetic", time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC))
		for _, text := range []string{page.Body, page.PublicBody} {
			for _, w := range want {
				if !strings.Contains(text, w) {
					t.Errorf("%s: missing %q in %s", unit, w, text)
				}
			}
			if strings.Contains(text, "systemd does not restart") {
				t.Errorf("%s is worded as a trading unit: %s", unit, text)
			}
		}
	}
	for _, row := range []string{"\n| CPU steal stays high", "\n| The network failed and was restarted"} {
		if !strings.Contains(string(manual), row) {
			t.Errorf("server.md has no row beginning %q", row)
		}
	}
}
