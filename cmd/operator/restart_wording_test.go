package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// TestALogWithNoCommittedRecordIsNotResumed: a log holding only its header
// is an abandoned start with nothing to resume, which the engine refuses to
// -resume and skips when finding the latest run, so the tool says to keep
// it as evidence and approve the run before it, or the account's first run;
// a log holding its configuration alone is a start cut short, resumed with
// -resume (ADR 0027, the restart model; docs/runbooks/durable-log.md).
func TestALogWithNoCommittedRecordIsNotResumed(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "run-2.log")
	file, err := os.OpenFile(empty, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.CreateLog(file, journal.NewLogHeader("sha256:cfg", "boost/1.6.0/test")); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	out := filepath.Join(dir, "a.json")
	_, err = invoke(t, "approve", "-log", empty, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
	if err == nil {
		t.Fatal("an approval of a log holding no committed record was written")
	}
	for _, want := range []string{"run-2.log holds no committed record", "keep it as evidence",
		"-approval naming the latest run in the folder", "only if that latest run itself crashed, resume that log instead",
		"`operator approve -first-run` (with `-strategy momentum` for an IRA)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q, want it to say %q", err, want)
		}
	}
	// Only the latest run is resumed, never the empty log itself.
	for _, never := range []string{"resume it", "-resume run-2.log", "resume run-2.log", "latest run before it"} {
		if strings.Contains(err.Error(), never) {
			t.Errorf("refusal %q says %q: the engine refuses to resume a log holding no committed record and names the latest run in the folder", err, never)
		}
	}
	if _, statErr := os.Stat(out); statErr == nil {
		t.Error("an approval was written")
	}

	short := filepath.Join(dir, "run-3.log")
	previousLog(t, short)
	if _, err := invoke(t, "approve", "-log", short, "-account", "joint", "-by", "owner", "-out", out, "-at", at); err == nil ||
		!strings.Contains(err.Error(), "nothing past its configuration") || !strings.Contains(err.Error(), "-resume") {
		t.Errorf("a log holding its configuration alone: %v", err)
	}
}

// TestAnIRAApprovalNamesNoSaleBackTo98: the one sale back to 98% is the
// joint account's margin rule, which an IRA never makes (docs/manual/
// states-and-kill-switch.md, "The one sale back to 98%"), so an IRA's
// approval carrying an incident in force does not describe one.
func TestAnIRAApprovalNamesNoSaleBackTo98(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "run-1.log")
	endedLog(t, logPath, event.TargetWeightStrategyMomentum, []event.Envelope{haltedState(t)})
	out, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "a.json"), "-at", at)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "the approval carries incident engine-state:joint:1 in force, halted") {
		t.Errorf("printed %q, want the incident in force", out)
	}
	if first, _, _ := strings.Cut(out, "\n"); strings.Contains(first, "98%") || strings.Contains(first, "sale") {
		t.Errorf("printed %q: an IRA makes no sale back to 98%%", first)
	}

	// An IRA approval stating a hand sale attempted is refused, never
	// written with the sale left unsaid.
	stated := filepath.Join(dir, "c.json")
	if _, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", stated, "-at", at,
		"-sale-attempted", "-positions", "", "-cash", "1000", "-currency", "USD"); err == nil || !strings.Contains(err.Error(), "an IRA has no sale back to 98%") {
		t.Errorf("an IRA approval stating the sale attempted: %v", err)
	}
	if _, err := os.Stat(stated); err == nil {
		t.Error("an IRA approval stating the sale attempted was written")
	}

	boost := filepath.Join(dir, "run-2.log")
	endedLog(t, boost, event.TargetWeightStrategyBoost, []event.Envelope{haltedState(t)})
	if out, err = invoke(t, "approve", "-log", boost, "-account", "joint", "-by", "owner", "-out", filepath.Join(dir, "b.json"), "-at", at); err != nil ||
		!strings.Contains(out, "its one sale back to 98% attempted false") {
		t.Errorf("Boost's approval: %q %v", out, err)
	}
}
