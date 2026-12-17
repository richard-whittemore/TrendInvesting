package manualaudit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The gate matches the configured account ID exactly (risklimit.Gate.SetKillSwitch).
// A shipped dry-run placeholder or instance name cannot address a paper account.
func TestOperatorExamplesAvoidLiteralAccountNames(t *testing.T) {
	literal := regexp.MustCompile(`--?account(?:=|\s+)['"]?(?:joint|boost|trad-ira|roth-ira)\b`)
	// The reporter uses the instance as a fallback label (manual glossary).
	reporter := regexp.MustCompile(`(?m)^/opt/trend-investing/bin/ti-reporter[ \t]+.*$`)
	for _, dir := range []string{"manual", "runbooks"} {
		paths, err := filepath.Glob(filepath.Join(repoRoot(t), "docs", dir, "*.md"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("list %s chapters: %v", dir, err)
		}
		for _, path := range paths {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			body := strings.ReplaceAll(string(raw), "\\\n", " ")
			for _, flag := range literal.FindAllString(reporter.ReplaceAllString(body, ""), -1) {
				t.Errorf("%s: %q should use account_id from the installed configuration", path, flag)
			}
		}
	}
}

// The engine reports a refusal after journal delivery, and its note can
// fail to reach disk (cmd/engine/operator.go, apply and refuse).
func TestKillSwitchChecksIncludeRefusalAndEffectiveState(t *testing.T) {
	const heading = "The kill switch"
	section := manualSection(t, "operator.md", heading)
	requireIn(t, section, heading, "engine: refused operator record", "the engine's refusal message")
	requireIn(t, section, heading, `\.refused`, "the refusal note")
	requireIn(t, section, heading, "last accepted", "which switch is in force")
	requireIn(t, section, heading, `sed -n 2p .*account_id`, "the command that shows the account the run uses")
}

// An order the engine has released waits in the adapter, so the adapter is
// stopped before the engine (docs/manual/engine.md, "Your instructions while
// it runs"). The two stop procedures state that order, and no chapter or
// runbook gives a command, or a pair joined by "then" or "also", in the other.
func TestStopProceduresNameTheAdapterFirst(t *testing.T) {
	for file, heading := range map[string]string{
		"engine.md": "Your instructions while it runs",
		"server.md": "Reading the logs and the kill switch on the server",
	} {
		requireIn(t, manualSection(t, file, heading), file+": "+heading,
			`(?is)stop the adapter first.*?systemctl\s+stop\s+ti-adapter.*?systemctl\s+stop\s+ti-engine@`, "the adapter stopped before the engine")
	}
	engineFirst := regexp.MustCompile("(?is)stop\\s+ti-engine@[^\\s`]*[`)]*[.,;]?\\s*(?:&&|then|also|and)\\s+(?:then\\s+|also\\s+)?[`(]*(?:sudo\\s+systemctl\\s+)?stop\\s+(?:ti-adapter|the\\s+adapter)")
	for _, dir := range []string{"manual", "runbooks"} {
		paths, err := filepath.Glob(filepath.Join(repoRoot(t), "docs", dir, "*.md"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("list %s chapters: %v", dir, err)
		}
		for _, path := range paths {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if found := engineFirst.FindString(string(raw)); found != "" {
				t.Errorf("%s stops the engine before the adapter: %q", path, found)
			}
		}
	}
}
