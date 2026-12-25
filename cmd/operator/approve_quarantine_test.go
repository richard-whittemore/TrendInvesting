package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// TestMain spells the package's temporary directories without symbolic
// links (macOS's /var is one): the approval refuses any linked -log or
// -state-dir, and the tests that mean a link build it themselves.
func TestMain(m *testing.M) {
	if linkFree, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		_ = os.Setenv("TMPDIR", linkFree)
	}
	os.Exit(m.Run())
}

const guardText = `set aside, so no Boost start goes on: stop for a person and follow docs/manual/restart.md "A log set aside in quarantine"`

func boostLog(t *testing.T, path string) {
	t.Helper()
	previousLog(t, path, event.Envelope{ID: "targets-decided:joint:1", Type: event.TargetsDecidedEventType, SchemaVersion: event.TargetsDecidedSchemaVersion,
		Payload: encoded(t, boostDecision(false))})
}

func setAside(t *testing.T, dir string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "quarantine"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, "quarantine", n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func approveLog(t *testing.T, logPath, out string) error {
	t.Helper()
	_, err := invoke(t, "approve", "-log", logPath, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
	return err
}

func firstRun(t *testing.T, out string, extra ...string) error {
	t.Helper()
	args := append([]string{"approve", "-first-run", "-account", "joint", "-by", "owner", "-positions", "", "-cash", "4000", "-currency", "USD", "-out", out, "-at", at}, extra...)
	_, err := invoke(t, args...)
	return err
}

func refusedWith(t *testing.T, name string, err error, out, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v, want a refusal saying %q", name, err, want)
	}
	if _, statErr := os.Lstat(out); !os.IsNotExist(statErr) {
		t.Errorf("%s: the refusal left %s behind", name, out)
	}
}

// TestAFreshRunsApprovalRefusesWhileALogIsSetAsideInQuarantine: the same
// approval writes without a log in quarantine/ and is refused with one, the
// entries named in name order (docs/manual/restart.md "A log set aside in
// quarantine"; fail closed, AGENTS.md).
func TestAFreshRunsApprovalRefusesWhileALogIsSetAsideInQuarantine(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "run-1.log")
	boostLog(t, logPath)
	if err := approveLog(t, logPath, filepath.Join(dir, "clean.json")); err != nil {
		t.Fatalf("without a log in quarantine: %v", err)
	}
	setAside(t, dir, "q.log", "b.log", "notes.txt")
	refusedWith(t, "with logs in quarantine", approveLog(t, logPath, filepath.Join(dir, "held.json")), filepath.Join(dir, "held.json"),
		dir+`/quarantine holds "b.log", "notes.txt", "q.log", `+guardText)

	odd := t.TempDir()
	oddLog := filepath.Join(odd, "run-1.log")
	boostLog(t, oddLog)
	if err := os.WriteFile(filepath.Join(odd, "quarantine"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, "a quarantine that is a file", approveLog(t, oddLog, filepath.Join(odd, "a.json")), filepath.Join(odd, "a.json"),
		"quarantine is a regular file, not a plain folder")
}

// TestAnApprovalRefusesALogPathItCannotNameTheStateDirectoryFrom: a -log
// that is relative, unclean, inside a quarantine folder or reached through a
// symbolic link is refused with its reason, never normalised or followed.
func TestAnApprovalRefusesALogPathItCannotNameTheStateDirectoryFrom(t *testing.T) {
	base := t.TempDir()
	d := filepath.Join(base, "D")
	if err := os.MkdirAll(filepath.Join(d, "quarantine", "deep"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "Quarantine2"), 0o700); err != nil {
		t.Fatal(err)
	}
	boostLog(t, filepath.Join(d, "A.log"))
	e := filepath.Join(base, "Quarantine2")
	boostLog(t, filepath.Join(e, "A.log"))
	boostLog(t, filepath.Join(d, "quarantine", "q.log"))
	boostLog(t, filepath.Join(d, "quarantine", "deep", "q.log"))
	if _, err := os.Stat(filepath.Join(d, "QUARANTINE", "q.log")); err != nil {
		// A case-sensitive file system: the differently cased folder is its own.
		if err := os.MkdirAll(filepath.Join(d, "QUARANTINE"), 0o700); err != nil {
			t.Fatal(err)
		}
		boostLog(t, filepath.Join(d, "QUARANTINE", "q.log"))
	}
	archive := filepath.Join(base, "archive")
	if err := os.MkdirAll(archive, 0o700); err != nil {
		t.Fatal(err)
	}
	boostLog(t, filepath.Join(archive, "q.log"))
	for link, target := range map[string]string{
		"alias": filepath.Join(d, "quarantine"), // inward
		"via":   base,                           // an intermediate link to a real folder
		"chain": filepath.Join(base, "alias"),   // chained
		"A.log": filepath.Join(d, "A.log"),      // a link to a log
		"deep":  filepath.Join(d, "quarantine", "deep"),
	} {
		if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	notClean := "is not an absolute, clean path"
	cases := map[string]string{
		filepath.Join(d, "quarantine", "q.log"):  "is inside a quarantine folder",
		filepath.Join(d, "QUARANTINE", "q.log"):  "is inside a quarantine folder",
		filepath.Join(base, "alias", "q.log"):    filepath.Join(base, "alias") + " is a symbolic link: stop for a person",
		filepath.Join(base, "chain", "q.log"):    filepath.Join(base, "chain") + " is a symbolic link: stop for a person",
		filepath.Join(base, "via", "D", "A.log"): filepath.Join(base, "via") + " is a symbolic link: stop for a person",
		filepath.Join(base, "A.log"):             filepath.Join(base, "A.log") + " is a symbolic link: stop for a person",
		"./A.log":                                notClean,
		"quarantine/q.log":                       notClean,
		d + "/./A.log":                           notClean,
		d + "//A.log":                            notClean,
		base + "/deep/../../A.log":               notClean,
	}
	i := 0
	for logPath, want := range cases {
		i++
		out := filepath.Join(base, fmt.Sprintf("out-%d.json", i))
		if strings.HasPrefix(logPath, ".") || !filepath.IsAbs(logPath) {
			t.Chdir(d)
		}
		refusedWith(t, logPath, approveLog(t, logPath, out), out, "cannot name the engine's state directory")
		refusedWith(t, logPath, approveLog(t, logPath, out), out, want)
	}
	for _, cwd := range []string{filepath.Join(d, "quarantine"), filepath.Join(d, "quarantine", "deep")} {
		t.Chdir(cwd)
		out := filepath.Join(base, "rel.json")
		refusedWith(t, "q.log in "+cwd, approveLog(t, "q.log", out), out, notClean)
	}
	// The control: a log spelled in full, beside no quarantine/, writes, a
	// folder named Quarantine2 being no quarantine folder.
	if err := approveLog(t, filepath.Join(e, "A.log"), filepath.Join(e, "ok.json")); err != nil {
		t.Fatalf("the full spelling: %v", err)
	}
	// A missing log keeps today's refusal: it is opened first.
	out := filepath.Join(base, "missing.json")
	refusedWith(t, "a missing log", approveLog(t, filepath.Join(d, "gone.log"), out), out, "open the previous log")
}

// TestABoostFirstRunNamesTheStateDirectory: the operator refuses a Boost
// first run when it cannot name the state directory, and refuses it while a
// log is set aside there; Momentum's first run is unchanged.
func TestABoostFirstRunNamesTheStateDirectory(t *testing.T) {
	base := t.TempDir()
	d := filepath.Join(base, "D")
	if err := os.MkdirAll(filepath.Join(d, "quarantine", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(d, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(base, "first.json")
	refusedWith(t, "no -state-dir", firstRun(t, out), out, "-state-dir is required for a Boost first run")
	refusedWith(t, "empty -state-dir", firstRun(t, out, "-state-dir", ""), out, "-state-dir is required for a Boost first run")
	for p, want := range map[string]string{
		".":                                   "is not an absolute, clean path",
		"boost":                               "is not an absolute, clean path",
		d + "/":                               "is not an absolute, clean path",
		base + "/link/..":                     "is not an absolute, clean path",
		filepath.Join(base, "missing"):        "cannot be inspected",
		filepath.Join(base, "link"):           filepath.Join(base, "link") + " is a symbolic link: stop for a person",
		filepath.Join(base, "file"):           "is not an existing directory",
		filepath.Join(d, "quarantine"):        "is inside a quarantine folder",
		filepath.Join(d, "QUARANTINE"):        "is inside a quarantine folder",
		filepath.Join(d, "quarantine", "sub"): "is inside a quarantine folder",
	} {
		refusedWith(t, p, firstRun(t, out, "-state-dir", p), out, want)
	}
	if os.Geteuid() != 0 {
		locked := filepath.Join(base, "locked")
		if err := os.MkdirAll(filepath.Join(locked, "D"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		refusedWith(t, "a locked parent", firstRun(t, out, "-state-dir", filepath.Join(locked, "D")), out, "cannot be inspected")
	}

	clean := t.TempDir()
	if err := firstRun(t, filepath.Join(clean, "ok.json"), "-state-dir", clean); err != nil {
		t.Fatalf("a clean state directory: %v", err)
	}
	// -out must be written straight into -state-dir, so a mistyped or
	// other instance's -state-dir cannot vouch for Boost's quarantine/.
	notIn := "is not written in -state-dir " + clean
	for _, o := range []string{out, filepath.Join(clean, "sub", "x.json"), "x.json", clean + "/../" + filepath.Base(clean) + "/x.json"} {
		refusedWith(t, "-out "+o, firstRun(t, o, "-state-dir", clean), o, notIn)
	}
	setAside(t, clean, "q.log")
	inClean := filepath.Join(clean, "first.json")
	refusedWith(t, "a log set aside", firstRun(t, inClean, "-state-dir", clean), inClean, clean+`/quarantine holds "q.log", `+guardText)

	momentum := []string{"approve", "-first-run", "-strategy", "momentum", "-account", "DUIRA", "-by", "owner", "-positions", "", "-cash", "1", "-currency", "USD", "-out", out, "-at", at}
	_, err := invoke(t, append(momentum, "-state-dir", clean)...)
	refusedWith(t, "momentum with -state-dir", err, out, "-state-dir is for a Boost first run; leave it out with -strategy momentum")
	_, err = invoke(t, append(momentum, "-state-dir", "")...)
	refusedWith(t, "momentum with an empty -state-dir", err, out, "-state-dir is for a Boost first run")

	logPath := filepath.Join(d, "A.log")
	boostLog(t, logPath)
	_, err = invoke(t, "approve", "-log", logPath, "-state-dir", d, "-account", "joint", "-by", "owner", "-out", out, "-at", at)
	refusedWith(t, "-log with -state-dir", err, out, "-state-dir names a Boost first run's state directory; a fresh run's is the folder of -log: leave it out")
}

// TestAnExistingApprovalRefusalComesBeforeTheQuarantineGuard: an -out that
// already exists keeps today's refusal, and its bytes, with a log in
// quarantine and on today's first-run command line (ADR 0018).
func TestAnExistingApprovalRefusalComesBeforeTheQuarantineGuard(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "run-1.log")
	boostLog(t, logPath)
	setAside(t, dir, "q.log")
	out := filepath.Join(dir, "taken.json")
	if err := os.WriteFile(out, []byte("evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	exists := out + " already exists; an approval is evidence and is never overwritten (ADR 0018)"
	for name, err := range map[string]error{
		"-log":                    approveLog(t, logPath, out),
		"-first-run, no flag":     firstRun(t, out),
		"-first-run -state-dir D": firstRun(t, out, "-state-dir", dir),
	} {
		if err == nil || !strings.Contains(err.Error(), exists) {
			t.Errorf("%s: %v, want %q", name, err, exists)
		}
	}
	if got, _ := os.ReadFile(out); string(got) != "evidence\n" {
		t.Fatalf("the existing approval changed: %q", got)
	}
	// The final exclusive link still refuses past the precheck.
	if err := create(out, []byte("{}\n")); err == nil || !strings.Contains(err.Error(), exists) {
		t.Fatalf("create on an occupied path: %v", err)
	}
}

// TestAMomentumApprovalIgnoresTheQuarantineFolder: the guard is Boost's;
// an IRA's approval is unchanged (a stated limit).
func TestAMomentumApprovalIgnoresTheQuarantineFolder(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "ira.log")
	momentumLog(t, logPath)
	setAside(t, dir, "q.log")
	if _, err := invoke(t, "approve", "-log", logPath, "-account", "DUIRA", "-by", "owner", "-out", filepath.Join(dir, "a.json"), "-at", at); err != nil {
		t.Fatalf("an IRA approval with a log in quarantine: %v", err)
	}
	if _, err := invoke(t, "approve", "-first-run", "-strategy", "momentum", "-account", "DUIRA", "-by", "owner", "-positions", "", "-cash", "1", "-currency", "USD", "-out", filepath.Join(dir, "f.json"), "-at", at); err != nil {
		t.Fatalf("an IRA first run without -state-dir: %v", err)
	}
}
