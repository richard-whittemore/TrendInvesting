package manualaudit

import (
	"encoding/json"
	"fmt"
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
