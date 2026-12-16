package manualaudit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGatewayResetManualStatesDurableBoundAndActualWait(t *testing.T) {
	const section = "The Gateway is logged out"
	manual := manualSection(t, "server.md", section)
	allowances, _ := goConst(t, "cmd/gateway-start/reset.go", "maxResetWaits")
	counted, _ := goConst(t, "cmd/gateway-start/main.go", "defaultMax")
	skew, unit := goConst(t, "cmd/gateway-start/reset.go", "resetClockSkew")
	requireIn(t, manual, section, `at most `+countForms(int(allowances))+` uncounted reset refusals in any rolling 24 hours`, "the reset allowances in 24 hours")
	requireIn(t, manual, section, countForms(int(counted))+` counted refusals`, "the counted refusals")
	requireIn(t, manual, section, `consumed reset allowances M of `+countForms(int(allowances))+` in 24h`, "the allowance total in the reset-wait line")
	requireIn(t, manual, section, durationForm(t, time.Duration(skew)*unit)+` ahead of the clock`, "the clock-skew tolerance")
	for _, obsolete := range []string{"uncounted reset waits up to 4 per night", "waiting 15 minutes, not counted", "Reset refusals do not use up the bound"} {
		if strings.Contains(manual, obsolete) {
			t.Errorf("obsolete reset promise: %s", obsolete)
		}
	}
	for _, want := range []string{"gateway-start: reset wait:", "waiting Nm until HH:MM ET", "resumes the remaining wait", "interrupted by stop", "exit 77 and leave the file", "permanent safety stop"} {
		if !strings.Contains(manual, want) {
			t.Errorf("manual section %q lacks %q", section, want)
		}
	}
}

func TestPagingManualWindowsAndReminders(t *testing.T) {
	for file, wants := range map[string][]string{
		"server.md":               {"daily 23:40–01:00", "Saturday 00:00–24:00", "Sunday 00:00–14:00", "Friday 23:40 to Sunday 14:00"},
		"alerts-and-dashboard.md": {"never shorter than the existing hourly interval", "receipt cancel API", "same night's", "three continuous hours", "timer-job failures do not repeat", "ten-minute"},
	} {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", file))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(raw)), " ")
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
	}
}
