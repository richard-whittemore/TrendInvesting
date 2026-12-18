package manualaudit

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestMarginAlarmTables checks Boost's configured boundaries and the full
// snapshot required for no-reading (ADR 0026, point 6, and risklimit.Gate.alarmFor).
func TestMarginAlarmTables(t *testing.T) {
	var config struct {
		Limits event.MarginLimits `json:"limits"`
	}
	if err := json.Unmarshal([]byte(readRepoFile(t, "deploy/etc/engines/boost.config")), &config); err != nil {
		t.Fatal(err)
	}
	urgent := fmt.Sprintf("%g%%", config.Limits.ExcessLiquidityUrgent*100)
	warning := fmt.Sprintf("%g%%", config.Limits.ExcessLiquidityWarning*100)
	stale := fmt.Sprintf("at least %d minutes", config.Limits.ExcessLiquidityStaleMinutes)
	for _, path := range []string{"docs/manual/glossary.md", "README.md"} {
		text := strings.Join(strings.Fields(readRepoFile(t, path)), " ")
		for _, want := range []string{
			"urgent below " + urgent,
			"warning from " + urgent + " to below " + warning,
			"clear at " + warning + " or higher",
			"net liquidation of zero or less is urgent immediately",
			stale + " without a reading, `no-reading` requires a full snapshot showing the market open and either figure unreadable",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: margin alarm lacks %q", path, want)
			}
		}
	}
	for _, path := range []string{"docs/runbooks/margin-warning.md", "docs/manual/states-and-kill-switch.md"} {
		text := readRepoFile(t, path)
		when := make(map[string]string)
		for line := range strings.SplitSeq(text, "\n") {
			if !strings.HasPrefix(line, "|") {
				continue
			}
			if row := cells(line); len(row) >= 2 {
				when[strings.Trim(row[0], "*")] = row[1]
			}
		}
		if got := when["clear"]; got != warning+" or higher" && got != warning+" or more" {
			t.Errorf("%s: clear condition %q must include exactly %s", path, got, warning)
		}
		if want := "from " + urgent + " to below " + warning; when["warning"] != want {
			t.Errorf("%s: warning condition %q, want %q", path, when["warning"], want)
		}
		for _, want := range []string{
			"below " + urgent, "net liquidation of zero or less",
			"full snapshot", "market open", "either figure unreadable", stale,
		} {
			if !strings.Contains(when["urgent"], want) {
				t.Errorf("%s: urgent condition lacks %q", path, want)
			}
		}
	}
}

// TestMarginAlarmSilence rejects descriptions of a timeout alone as the
// trigger. Only an accepted full snapshot can give no-reading (risklimit.Gate.alarmFor).
func TestMarginAlarmSilence(t *testing.T) {
	silence := regexp.MustCompile(`(?i)\bno (?:excess liquidity |margin )?readings? for (?:the stale period|[0-9]+ minutes?)\b`)
	check := func(path string) {
		text := strings.Join(strings.Fields(plainText(readRepoFile(t, path))), " ")
		if match := silence.FindString(text); match != "" {
			t.Errorf("%s: %q implies silence alone can trigger the margin alarm", path, match)
		}
	}
	check("README.md")
	err := fs.WalkDir(os.DirFS(repoRoot(t)), "docs", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			check(path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
