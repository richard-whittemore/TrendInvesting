package manualaudit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serviceDirectives returns the values of key in a unit file's [Service]
// section, in order.
func serviceDirectives(t *testing.T, path, key string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	section := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			section = line
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		if section == "[Service]" && k == key {
			values = append(values, v)
		}
	}
	return values
}

// The kernel's out-of-memory killer picks batch jobs first and the Gateways
// last; the adapters and engines sit between them (docs/manual/server.md,
// "Memory").
func TestOOMScoreAdjustOrdersWhoTheKernelKillsFirst(t *testing.T) {
	want := map[string]string{
		"ti-data.service":          "1000",
		"ti-data@.service":         "1000",
		"ti-flex@.service":         "1000",
		"ti-reporter@.service":     "1000",
		"ti-memory.service":        "1000",
		"ti-cpu-steal.service":     "1000",
		"ti-gateway.service":       "-900",
		"ti-gateway@.service":      "-900",
		"ti-adapter-boost.service": "-500",
		"ti-adapter@.service":      "-500",
		"ti-engine@.service":       "-500",
	}
	dir := filepath.Join(repoRoot(t), "deploy", "systemd")
	for unit, value := range want {
		got := serviceDirectives(t, filepath.Join(dir, unit), "OOMScoreAdjust")
		if len(got) != 1 || got[0] != value {
			t.Errorf("%s: [Service] OOMScoreAdjust = %v, want exactly [%s]", unit, got, value)
		}
	}
	// The data job's measured peak is above any cap the 2 GB server could
	// spare it today, so it carries no MemoryMax (docs/manual/server.md,
	// "Memory").
	for _, unit := range []string{"ti-data.service", "ti-data@.service"} {
		if got := serviceDirectives(t, filepath.Join(dir, unit), "MemoryMax"); len(got) != 0 {
			t.Errorf("%s: MemoryMax = %v, want none", unit, got)
		}
	}
}

func TestMemoryManualExplainsTheKillOrderAndTheMeasuredDataPeak(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "manual", "server.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, "\n## Memory\n")
	if start < 0 {
		t.Fatal(`server.md has no "## Memory" section`)
	}
	section := text[start+len("\n## Memory\n"):]
	if end := strings.Index(section, "\n## "); end >= 0 {
		section = section[:end]
	}
	section = strings.Join(strings.Fields(section), " ")
	for _, want := range []string{"OOMScoreAdjust", "| 1000 |", "-900", "-500", "477 MB", "2026-12-01"} {
		if !strings.Contains(section, want) {
			t.Errorf("Memory section lacks %q", want)
		}
	}
	if strings.Contains(section, "about 53 MB") {
		t.Error(`Memory section still claims the data job peaks at "about 53 MB"`)
	}
}
