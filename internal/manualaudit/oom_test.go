package manualaudit

import (
	"os"
	"path/filepath"
	"regexp"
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

// The kill order the manual's Memory section states is read from the unit
// files that own it, and each score is required in the table row naming its
// units and in the prose that repeats it (docs/manual/server.md, "Memory").
// The measured peak and its date are the incident record, owned by no file.
func TestMemoryManualExplainsTheKillOrderAndTheMeasuredDataPeak(t *testing.T) {
	const memory = "Memory"
	section := manualSection(t, "server.md", memory)
	dir := filepath.Join(repoRoot(t), "deploy", "systemd")
	score := func(units ...string) (sign, digits string) {
		t.Helper()
		var value string
		for _, unit := range units {
			got := serviceDirectives(t, filepath.Join(dir, unit), "OOMScoreAdjust")
			if len(got) != 1 {
				t.Fatalf("%s: [Service] OOMScoreAdjust = %v, want exactly one", unit, got)
			}
			if value != "" && got[0] != value {
				t.Fatalf("%s: OOMScoreAdjust %s differs from %s, so the manual's row for them cannot state one score", unit, got[0], value)
			}
			value = got[0]
		}
		if strings.HasPrefix(value, "-") {
			return "-", value[1:]
		}
		return "", value
	}
	row := func(cell string, units ...string) (sign, digits string) {
		sign, digits = score(units...)
		requireEvery(t, section, memory, regexp.QuoteMeta(cell)+` \| `+sign+`{N} \|`, regexp.QuoteMeta(digits), "the OOMScoreAdjust of "+cell)
		return sign, digits
	}
	row("`ti-data`, `ti-data@`, `ti-flex@`, `ti-reporter@`, `ti-memory`, `ti-cpu-steal`", "ti-data.service", "ti-data@.service", "ti-flex@.service", "ti-reporter@.service", "ti-memory.service", "ti-cpu-steal.service")
	row("`ti-engine@`, `ti-adapter-boost`, `ti-adapter@`", "ti-engine@.service", "ti-adapter-boost.service", "ti-adapter@.service")
	// The Gateway's score is also stated in two sentences, which a changed
	// unit file must change as well.
	sign, digits := row("`ti-gateway`, `ti-gateway@`", "ti-gateway.service", "ti-gateway@.service")
	requireEvery(t, section, memory, `The Gateways take their `+sign+`{N} only when systemd starts them`, regexp.QuoteMeta(digits), "the Gateway score at systemd start")
	requireEvery(t, section, memory, `the Gateway's Java process carries `+sign+`{N}`, regexp.QuoteMeta(digits), "the Gateway score a child process inherits")

	requireIn(t, section, memory, `keeps the default 0, between the batch jobs and the trading units`, "that every unit outside the three groups keeps the default score")
	grouped := map[string]bool{}
	for _, u := range []string{"ti-data.service", "ti-data@.service", "ti-flex@.service", "ti-reporter@.service", "ti-memory.service", "ti-cpu-steal.service", "ti-engine@.service", "ti-adapter-boost.service", "ti-adapter@.service", "ti-gateway.service", "ti-gateway@.service"} {
		grouped[filepath.Join("deploy", "systemd", u)] = true
	}
	root := repoRoot(t)
	var files []string
	for _, pattern := range []string{"deploy/systemd/*.service", "deploy/systemd/*/*.conf", "deploy/mac-mini/systemd/*.service"} {
		found, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		if len(found) == 0 {
			t.Fatalf("no files match %s", pattern)
		}
		files = append(files, found...)
	}
	for _, f := range files {
		rel, _ := filepath.Rel(root, f)
		if len(serviceDirectives(t, f, "OOMScoreAdjust")) > 0 && !grouped[rel] {
			t.Errorf("%s sets OOMScoreAdjust but is in none of the manual's three groups, which says everything else keeps the default 0", rel)
		}
	}

	requireIn(t, section, memory, regexp.QuoteMeta("on 2026-12-01 the Traditional IRA's daily data run (`ti-data@trad-ira`) peaked at **477 MB**"), "the measured data-job peak, its date and the run it belongs to")
	if strings.Contains(section, "about 53 MB") {
		t.Error(`Memory section still claims the data job peaks at "about 53 MB"`)
	}
}
