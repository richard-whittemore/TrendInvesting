package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A missing incomplete-read record is no episode only in the adapter's own
// folder, adapters/<instance>, when that folder is there
// (deploy/systemd/ti-adapter@.service; ADR 0025, amended 2026-12-14;
// ADR 0019, "Alerting"). A missing folder, or a record in another
// instance's folder, is said as a record that cannot be read, and no mark is
// forgotten, so an open episode is never cleared by a fault. Records are
// synthetic.

// adapterRecord makes the deployed folder adapters/<instance> under root and
// returns the record's path in it.
func adapterRecord(t *testing.T, root, instance string) string {
	t.Helper()
	folder := filepath.Join(root, "adapters", instance)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(folder, "pending.json.incomplete-read")
}

func wantUnreadableOnly(t *testing.T, alerts []report.Alert, forget []string, instance string, says ...string) {
	t.Helper()
	if len(forget) != 0 {
		t.Errorf("a fault forgets nothing, yet forgot %v", forget)
	}
	if len(alerts) != 1 || alerts[0].Key != report.IncompleteReadUnreadableKeyPrefix(instance) {
		t.Fatalf("want one unreadable-record alert, got %+v", alerts)
	}
	text := alerts[0].Title + " " + alerts[0].Body
	for _, s := range says {
		if !strings.Contains(text, s) {
			t.Errorf("alert text lacks %q: %s", s, text)
		}
	}
	if strings.Contains(text, string(filepath.Separator)+"adapters") || strings.Contains(text, os.TempDir()) {
		t.Errorf("alert text names a server path: %s", text)
	}
}

func TestAMissingRecordInTheInstancesFolderIsNoEpisode(t *testing.T) {
	record := adapterRecord(t, t.TempDir(), "boost")
	alerts, forget := incompleteReadAlerts(record, "boost", t0)
	if len(alerts) != 0 {
		t.Fatalf("a missing record in a folder that is there is no episode, got %+v", alerts)
	}
	want := []string{report.IncompleteReadKeyPrefix("boost"), report.IncompleteReadUnreadableKeyPrefix("boost")}
	if !slices.Equal(forget, want) {
		t.Fatalf("want both prefixes forgotten %v, got %v", want, forget)
	}
}

func TestAMissingAdapterFolderIsAFaultThatForgetsNothing(t *testing.T) {
	record := filepath.Join(t.TempDir(), "adapters", "boost", "pending.json.incomplete-read")
	alerts, forget := incompleteReadAlerts(record, "boost", t0)
	wantUnreadableOnly(t, alerts, forget, "boost", "the adapter's folder cannot be read", "no such file or directory")
	if strings.Contains(alerts[0].Body, "is there") {
		t.Errorf("a missing folder's notice says the record is there: %s", alerts[0].Body)
	}
}

func TestAnAdapterFolderThatIsAFileIsAFaultThatForgetsNothing(t *testing.T) {
	root := filepath.Join(t.TempDir(), "adapters")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(root, "boost")
	if err := os.WriteFile(folder, []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	alerts, forget := incompleteReadAlerts(filepath.Join(folder, "pending.json.incomplete-read"), "boost", t0)
	wantUnreadableOnly(t, alerts, forget, "boost", "the adapter's folder cannot be read")
}

func TestARecordInAnotherInstancesFolderIsNotRead(t *testing.T) {
	record := adapterRecord(t, t.TempDir(), "trad-ira")
	started := t0.Add(30 * time.Minute)
	writeEpisode(t, record, started, `"in-7"`)
	alerts, forget := incompleteReadAlerts(record, "boost", started.Add(2*time.Hour))
	wantUnreadableOnly(t, alerts, forget, "boost", "belongs to trad-ira, not boost")
	// A missing record there is not read as no episode either.
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	alerts, forget = incompleteReadAlerts(record, "boost", started.Add(3*time.Hour))
	wantUnreadableOnly(t, alerts, forget, "boost", "belongs to trad-ira, not boost")
}

func TestAnOpenEpisodeOutlivesAFiringWithItsFolderMissing(t *testing.T) {
	r := &relay{sent: map[string][]string{}}
	dir := t.TempDir()
	record := adapterRecord(t, dir, "boost")
	started := t0.Add(30 * time.Minute)
	writeEpisode(t, record, started, "")
	const title = "waiting for a complete IBKR reading since"
	if err := episodeRun(t, r, dir, record, started.Add(61*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(r.to("ntfy.test"), title); n != 1 {
		t.Fatalf("want one page at 60 minutes, got %d: %v", n, r.to("ntfy.test"))
	}
	folder, away := filepath.Dir(record), filepath.Join(dir, "adapters", "away")
	if err := os.Rename(folder, away); err != nil {
		t.Fatal(err)
	}
	if err := episodeRun(t, r, dir, record, started.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(r.to("ntfy.test"), "cannot read the adapter's incomplete-read record"); n != 1 {
		t.Fatalf("a missing folder must be said once, got %d: %v", n, r.to("ntfy.test"))
	}
	state, err := os.ReadFile(filepath.Join(dir, "s.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(state), "incomplete-read:boost:") {
		t.Fatalf("a missing folder forgot the open episode's marks: %s", state)
	}
	if err := os.Rename(away, folder); err != nil {
		t.Fatal(err)
	}
	if err := episodeRun(t, r, dir, record, started.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := countContaining(r.to("ntfy.test"), title); n != 1 {
		t.Fatalf("the same episode paged again after its folder came back: %d", n)
	}
}

// A folder named for the instance but outside adapters/ (the engine's own
// engines/<instance>, say) is not the adapter's folder: a missing record
// there proves nothing, so it is said as a record that cannot be read and no
// mark is forgotten (deploy/systemd/ti-reporter@.service passes
// adapters/<instance>; ADR 0019, "Alerting").
func TestAnInstanceFolderOutsideAdaptersIsNotTheAdaptersFolder(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "engines", "boost")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	alerts, forget := incompleteReadAlerts(filepath.Join(folder, "pending.json.incomplete-read"), "boost", t0)
	wantUnreadableOnly(t, alerts, forget, "boost", "is not in the adapter's folder adapters/boost")
}

// A record outside adapters/ is not read even when it is there and its
// episode is overdue: the folder is checked before the record is read
// (deploy/systemd/ti-reporter@.service passes adapters/<instance>; ADR 0019,
// "Alerting").
func TestAnOverdueRecordOutsideAdaptersIsNotRead(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "engines", "boost")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(folder, "pending.json.incomplete-read")
	started := t0.Add(30 * time.Minute)
	writeEpisode(t, record, started, `"in-7"`)
	alerts, forget := incompleteReadAlerts(record, "boost", started.Add(2*time.Hour))
	wantUnreadableOnly(t, alerts, forget, "boost", "is not in the adapter's folder adapters/boost")
}

// The folder checks read the path's words, so a path that is not already
// plain (filepath.Clean changes it) is refused before them: through a
// missing folder and "..", the folder checks would pass on the cleaned path
// while the read fails on the real one, and the missing record would forget
// an open episode (ADR 0025, amended 2026-12-14; ADR 0019, "Alerting").
func TestARecordPathThatIsNotPlainIsRefused(t *testing.T) {
	const says = "the incomplete-read record's path is not a plain path"
	root := t.TempDir()
	folder := filepath.Join(root, "adapters", "boost")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	for _, record := range []string{
		folder + sep + "missing" + sep + ".." + sep + "pending.json.incomplete-read",
		root + sep + "adapters" + sep + sep + "boost" + sep + "pending.json.incomplete-read",
		folder + sep + "pending.json.incomplete-read" + sep + ".",
		folder + sep + "." + sep + "pending.json.incomplete-read",
	} {
		alerts, forget := incompleteReadAlerts(record, "boost", t0)
		wantUnreadableOnly(t, alerts, forget, "boost", says)
	}
}
