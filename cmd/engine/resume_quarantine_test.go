package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// setAside is a state directory for -resume of A, its root holding A alone,
// built from one synthetic stopped run of strategy: full is that run's log
// read back, stopped its file (a clean stop's mark at the end).
type setAside struct {
	dir, stopped string
	full         journal.Recovery
	groups       int
	strategy     string
}

func newSetAside(t *testing.T, strategy string) *setAside {
	t.Helper()
	src := t.TempDir()
	var opts options
	if strategy == "momentum" {
		opts = momentumOptions(t, src)
		stop := startEngine(t, opts)
		feed := newMomentumFeed(t, opts.socketPath, boostConfiguration(t, momentumConfigPath), "test-build", 2)
		for _, in := range readMonth(t, momentumMonthPath) {
			feed.send(in)
		}
		_ = feed.client.Close()
		if err := stop(); err != nil {
			t.Fatalf("the synthetic IRA run: %v", err)
		}
	} else {
		opts, _ = firstBoostRun(t, src)
	}
	s := &setAside{dir: t.TempDir(), stopped: opts.logPath, full: recoverFile(t, opts.logPath), strategy: strategy}
	for _, e := range s.full.Entries {
		if e.Kind == journal.KindInput {
			s.groups++
		}
	}
	if s.groups < 4 {
		t.Fatalf("the synthetic run commits %d groups, want at least 4", s.groups)
	}
	return s
}

// crashed writes the run's first n groups, with no clean stop's mark, to
// path.
func (s *setAside) crashed(t *testing.T, n int, path string) {
	t.Helper()
	moveTo(t, rewriteLog(t, filepath.Base(path), s.full, s.full.Header, func(i int) bool { return i < n }, nil), path)
}

// resume is -resume of the root's A, with a new -log beside it.
func (s *setAside) resume(t *testing.T, mode string) options {
	t.Helper()
	var opts options
	if s.strategy == "momentum" {
		opts = momentumOptions(t, s.dir)
	} else {
		opts = boostOptions(t, s.dir)
	}
	opts.mode = mode
	opts.logPath, opts.outPath = filepath.Join(s.dir, "run-9.log"), filepath.Join(s.dir, "run-9.journal")
	opts.resumePath = filepath.Join(s.dir, "run-1.log")
	return opts
}

func (s *setAside) quarantine(t *testing.T, name string) string {
	t.Helper()
	q := filepath.Join(s.dir, "quarantine")
	if err := os.MkdirAll(q, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(q, name)
}

func moveTo(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// refusedResume runs opts, bounded, and checks that it is refused saying
// every one of want and none of unwanted, and that it wrote nothing: no new
// -log, no journal, and the state directory's root and quarantine folder
// unchanged, apart from the instance lock every start takes and never
// removes (fail closed, AGENTS.md).
func refusedResume(t *testing.T, opts options, want, unwanted []string) string {
	t.Helper()
	dir := filepath.Dir(opts.logPath)
	before := listing(t, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := run(ctx, opts, io.Discard)
	cancel()
	if err == nil {
		t.Fatalf("run() went on, want a refusal saying %q", want)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("run() = %v\nwant it to say %q", err, w)
		}
	}
	for _, u := range unwanted {
		if strings.Contains(err.Error(), u) {
			t.Errorf("run() = %v\nwant it not to say %q", err, u)
		}
	}
	for _, path := range []string{opts.logPath, opts.outPath} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Errorf("the refused resume left %s behind", path)
		}
	}
	if after := listing(t, dir); after != before {
		t.Errorf("the refused resume changed the state directory:\nbefore %s\nafter  %s", before, after)
	}
	return err.Error()
}

// listing is every name under dir with its bytes, so a change shows.
func listing(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir || d.Name() == instanceLockName {
			return nil
		}
		b.WriteString(path)
		if d.Type().IsRegular() {
			if data, readErr := os.ReadFile(path); readErr == nil {
				b.WriteString(":")
				b.Write(data)
			}
		}
		b.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatalf("list %s: %v", dir, err)
	}
	return b.String()
}

const (
	continuedText = "is a log of the same start that continues it, or cannot be shown to hold nothing beyond it (ADR 0027 §6): a log that a set-aside run continued is never resumed"
	unprovenText  = "is not shown to hold nothing beyond"
	presenceText  = "set aside, so no Boost start goes on"
	repeatedText  = "repeats a key"
)

// The issue's sequence: A crashed, B resumed A and was set aside in
// quarantine/; a -resume of A would lose what B recorded, so it refuses for
// both strategies, naming B, and repeats the same
// refusal every time (ADR 0027, "An unrecoverable log is set aside", note of
// 2026-12-26).
func TestAResumeOfARunASetAsideLogContinuedIsRefused(t *testing.T) {
	for _, strategy := range []string{"momentum", "boost"} {
		t.Run(strategy, func(t *testing.T) {
			s := newSetAside(t, strategy)
			s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
			s.crashed(t, s.groups, s.quarantine(t, "run-2.log"))
			opts := s.resume(t, modeDryRun)
			first := refusedResume(t, opts, []string{continuedText, filepath.Join(s.dir, "quarantine", "run-2.log"), "Stop for a person", "never resume it"}, []string{presenceText})
			if again := refusedResume(t, opts, nil, nil); again != first {
				t.Errorf("the refusal changed on a repeat:\n%s\n%s", first, again)
			}
			if strategy == "boost" && !strings.Contains(first, "a Boost start refuses while any sits there") {
				t.Errorf("the Boost refusal does not name the move-out step: %s", first)
			}
			if strategy == "momentum" && !strings.Contains(first, "For an IRA the fresh run is the investigating person's recorded decision") {
				t.Errorf("the IRA refusal does not name the recorded decision: %s", first)
			}
			if strings.Contains(first, "#") {
				t.Errorf("the refusal names a ticket: %s", first)
			}
		})
	}
}

// An entry of A's start that cannot be read past its start, whose first
// group reads, is never shown to stay within A: refused as a continuation.
func TestAResumeIsRefusedWhenTheSetAsideContinuationIsDamagedPastItsStart(t *testing.T) {
	s := newSetAside(t, "momentum")
	s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
	path := s.quarantine(t, "run-2.log")
	s.crashed(t, s.groups, path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(raw, []byte("\n"))
	lines[len(lines)/2] = []byte("garbage that is not a record\n")
	if err := os.WriteFile(path, bytes.Join(lines, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	refusedResume(t, s.resume(t, modeDryRun), []string{continuedText}, nil)
}

// A stopped copy equal to A is a run that ended, never assumed harmless: the
// bounded read reaches its mark.
func TestAResumeIsRefusedBesideAStoppedCopyOfItself(t *testing.T) {
	for _, strategy := range []string{"momentum", "boost"} {
		t.Run(strategy, func(t *testing.T) {
			s := newSetAside(t, strategy)
			s.crashed(t, s.groups, filepath.Join(s.dir, "run-1.log"))
			moveTo(t, s.stopped, s.quarantine(t, "run-1-stopped.log"))
			refusedResume(t, s.resume(t, modeDryRun), []string{continuedText, "run-1-stopped.log"}, nil)
		})
	}
}

// For an IRA resume, any entry not shown to hold nothing beyond A refuses:
// another start (a fresh run that followed A may have been set aside),
// anything unreadable, anything not a regular file, a stray file, the
// variant spelling, and a quarantine that is not a plain folder. A Boost
// resume leaves these to its presence check, unchanged.
func TestAMomentumResumeRefusesASetAsideEntryNotShownWithinIt(t *testing.T) {
	s := newSetAside(t, "momentum")
	s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
	cases := map[string]struct {
		build func(t *testing.T, s *setAside) string
		want  string
	}{
		"another start": {func(t *testing.T, s *setAside) string {
			path := s.quarantine(t, "g.log")
			moveTo(t, rewriteLog(t, "g.log", s.full, underRules(t, s.full.Header, "1.47.0"), nil, nil), path)
			return "g.log"
		}, "a log of another start"},
		"garbage": {func(t *testing.T, s *setAside) string {
			return writeEntry(t, s.quarantine(t, "run-0.log"), "x")
		}, "run-0.log"},
		"stray file": {func(t *testing.T, s *setAside) string {
			return writeEntry(t, s.quarantine(t, "notes.txt"), "notes\n")
		}, "notes.txt"},
		"truncated header": {func(t *testing.T, s *setAside) string {
			return writeEntry(t, s.quarantine(t, "cut.log"), `{"log_version":`)
		}, "cut.log"},
		"folder": {func(t *testing.T, s *setAside) string {
			if err := os.Mkdir(s.quarantine(t, "sub"), 0o700); err != nil {
				t.Fatal(err)
			}
			return "sub"
		}, "not a regular file, not opened"},
		"symbolic link": {func(t *testing.T, s *setAside) string {
			if err := os.Symlink(filepath.Join(s.dir, "run-1.log"), s.quarantine(t, "link.log")); err != nil {
				t.Fatal(err)
			}
			return "link.log"
		}, "not a regular file, not opened"},
		"FIFO": {func(t *testing.T, s *setAside) string {
			if err := syscall.Mkfifo(s.quarantine(t, "pipe.log"), 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
			return "pipe.log"
		}, "not a regular file, not opened"},
		"mode 000": {func(t *testing.T, s *setAside) string {
			if os.Geteuid() == 0 {
				t.Skip("mode 000 does not stop root from reading")
			}
			path := s.quarantine(t, "locked.log")
			s.crashed(t, s.groups, path)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			return "locked.log"
		}, "locked.log"},
		"variant spelling": {func(t *testing.T, s *setAside) string {
			q := filepath.Join(s.dir, "Quarantine")
			if err := os.Mkdir(q, 0o700); err != nil {
				t.Skipf("a case-insensitive file system: %v", err)
			}
			return writeEntry(t, filepath.Join(q, "v.log"), "x")
		}, "Quarantine/v.log"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := &setAside{dir: t.TempDir(), stopped: s.stopped, full: s.full, groups: s.groups, strategy: s.strategy}
			s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
			entry := c.build(t, s)
			done := make(chan struct{})
			go func() {
				defer close(done)
				refusedResume(t, s.resume(t, modeDryRun), []string{unprovenText, entry, c.want, "no IRA resume goes on"}, []string{continuedText})
			}()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the resume blocked on a quarantine entry")
			}
		})
	}
	t.Run("quarantine is a file", func(t *testing.T) {
		s := &setAside{dir: t.TempDir(), stopped: s.stopped, full: s.full, groups: s.groups, strategy: s.strategy}
		s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
		writeEntry(t, filepath.Join(s.dir, "quarantine"), "x")
		refusedResume(t, s.resume(t, modeDryRun), []string{"not a plain folder, so no IRA resume goes on"}, nil)
	})
}

func writeEntry(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return filepath.Base(path)
}

// An entry that repeats a key gets its own wording for both strategies:
// keep it where it is, never move it, stop for a person.
func TestASetAsideLogThatRepeatsAKeyGetsItsOwnWording(t *testing.T) {
	for _, strategy := range []string{"momentum", "boost"} {
		t.Run(strategy, func(t *testing.T) {
			s := newSetAside(t, strategy)
			s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
			path := s.quarantine(t, "k.log")
			s.crashed(t, s.groups, path)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw = append([]byte(`{"log_version":1,`), raw[1:]...)
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			refusedResume(t, s.resume(t, modeDryRun), []string{repeatedText, "k.log", "do not move"}, []string{presenceText})
		})
	}
}

// A mixed folder gives one refusal, classes in order (continuations, then
// repeated keys, then for an IRA the unproven), names in order.
func TestAMixedQuarantineGivesOneRefusalInClassOrder(t *testing.T) {
	s := newSetAside(t, "momentum")
	s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
	s.crashed(t, s.groups, s.quarantine(t, "c2.log"))
	s.crashed(t, s.groups, s.quarantine(t, "c1.log"))
	writeEntry(t, s.quarantine(t, "a-garbage.log"), "x")
	s.crashed(t, s.groups/2-1, s.quarantine(t, "p.log"))
	got := refusedResume(t, s.resume(t, modeDryRun), []string{continuedText, unprovenText}, []string{"p.log"})
	c1, c2, u := strings.Index(got, "c1.log"), strings.Index(got, "c2.log"), strings.Index(got, "a-garbage.log")
	if c1 < 0 || c2 < 0 || u < 0 || c1 > c2 || c2 > u {
		t.Errorf("want c1.log, c2.log, then a-garbage.log: %s", got)
	}
}

// Controls: an IRA resume goes on beside an abandoned copy of itself (a
// non-stopped committed prefix, equal included) and beside an empty folder;
// a Boost resume beside the same copy keeps its presence refusal.
func TestAMomentumResumeGoesOnBesideAnAbandonedCopyOfItself(t *testing.T) {
	s := newSetAside(t, "momentum")
	s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
	s.crashed(t, s.groups/2, s.quarantine(t, "equal.log"))
	s.crashed(t, 1, s.quarantine(t, "prefix.log"))
	if err := startEngine(t, s.resume(t, modeDryRun))(); err != nil {
		t.Fatalf("an IRA resume beside abandoned copies of itself: %v", err)
	}
	b := newSetAside(t, "boost")
	b.crashed(t, b.groups/2, filepath.Join(b.dir, "run-1.log"))
	b.crashed(t, b.groups/2, b.quarantine(t, "equal.log"))
	refusedResume(t, b.resume(t, modeDryRun), []string{presenceText}, []string{continuedText})
}

// The existing -log refusal comes first for an IRA resume too.
func TestAnExistingLogRefusalComesBeforeTheSetAsideCheck(t *testing.T) {
	s := newSetAside(t, "momentum")
	s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
	s.crashed(t, s.groups, s.quarantine(t, "run-2.log"))
	opts := s.resume(t, modeDryRun)
	opts.logPath = filepath.Join(s.dir, "run-1.log")
	before, err := os.ReadFile(opts.logPath)
	if err != nil {
		t.Fatal(err)
	}
	err = run(context.Background(), opts, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "already exists: a durable log is recorded evidence") || strings.Contains(err.Error(), continuedText) {
		t.Fatalf("run() = %v, want today's already-exists refusal", err)
	}
	if got, _ := os.ReadFile(opts.logPath); !bytes.Equal(got, before) {
		t.Fatal("the existing log changed")
	}
}
