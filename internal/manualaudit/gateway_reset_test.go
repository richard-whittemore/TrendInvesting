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
	allow, count := int(allowances), int(counted)
	requireEvery(t, manual, section, `at most {N} uncounted reset refusals in any rolling 24 hours`, bare(allow), "the reset allowances in 24 hours")
	requireEvery(t, manual, section, `{N} counted refusals`, bare(count), "the counted refusals")
	requireEvery(t, manual, section, `consumed reset allowances M of {N} in 24h`, bare(allow), "the allowance total in the reset-wait line")
	requireEvery(t, manual, section, `at most {N} refused attempts`, bare(allow+count), "the refused attempts in 24 hours (reset allowances plus counted refusals)")
	requireEvery(t, manual, section, `{N} attempts \(`, bare(count), "the attempts that stop the unit")
	requireEvery(t, manual, section, `attempts \({N} retries\)`, bare(count-1), "the retries before the unit stops")
	requireEvery(t, manual, section, `a start while {N} still count`, bare(count), "the attempts a start refuses at")
	requireEvery(t, manual, section, `until the {N} are used`, bare(count), "the attempts a retrying start may use")
	units := manualSection(t, "server.md", "The units and timers")
	requireEvery(t, units, "The units and timers", `after {N} login attempts of any kind within 24 hours`, bare(count), "the login attempts that stop the Gateway unit")
	requireEvery(t, manual, section, `cannot be configured above {N}`, bare(count), "the ceiling on the counted limit")
	requireEvery(t, manual, section, `The {N} reset refusal counts`, ordinal(allow+1), "the reset refusal that counts")
	requireEvery(t, manual, section, `up to {N}[ -]minutes? ahead of the clock`, bare(wholeUnits(t, time.Duration(skew)*unit, time.Minute)), "the clock-skew tolerance")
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
