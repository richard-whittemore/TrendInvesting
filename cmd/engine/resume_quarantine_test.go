package main

import (
	"bytes"
	"context"
	"fmt"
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
			if os.IsPermission(err) && d != nil && d.IsDir() {
				// A folder made unlistable on purpose is recorded by name.
				b.WriteString(path + " (unlistable)\n")
				return filepath.SkipDir
			}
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
			checkRepeatedKeyWaitComesFirst(t, first, []string{"If none does, start a fresh run from a reconciled baseline", "every entry in quarantine, unchanged, to an evidence folder"})
		})
	}
}

// checkRepeatedKeyWaitComesFirst: the bounded read cannot rule out a key
// repeated past the start of an entry, so a way on states the owner's wait
// on a repeated key (ADR 0027, "An unrecoverable log is set aside", note of
// 2026-12-26: beside an entry that repeats a key, every move-out, fresh run
// and resume waits for the owner's decision and the engine stays stopped)
// before any move-out or fresh run it gives, and the uncertainty it names
// between the two.
func checkRepeatedKeyWaitComesFirst(t *testing.T, got string, routes []string) {
	t.Helper()
	cond := strings.Index(got, "First establish, from its records, whether any entry repeats a key: the engine reads only the start of each entry, so it cannot rule one out further on.")
	wait := strings.Index(got, "If one does, or you cannot tell, every move-out")
	if cond < 0 || wait < cond {
		t.Errorf("want the repeated-key condition, then the owner's wait on it: %s", got)
	}
	if !strings.Contains(got, "waits for the owner's decision and the engine stays stopped (docs/runbooks/durable-log.md, \"A log that repeats a key\", step 3)") {
		t.Errorf("want the owner's wait on a repeated key: %s", got)
	}
	for _, route := range append(routes, "start a fresh run") {
		if i := strings.Index(got, route); i < 0 || i < wait {
			t.Errorf("want %q only after the repeated-key condition and its wait: %s", route, got)
		}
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
				resumed := filepath.Join(s.dir, "run-1.log")
				// The resume's two conditions (ADR 0027, "An unrecoverable log
				// is set aside", note of 2026-12-26), each in full: every
				// entry of X's start, and any run after X.
				later := fmt.Sprintf("that every entry of the same start as %s has been shown neither to continue it nor to fork from its history, and that no run after %s released an order or recorded a decision, move every entry to an evidence folder outside the state directory", resumed, resumed)
				got := refusedResume(t, s.resume(t, modeDryRun), []string{unprovenText, entry, c.want, "no IRA resume goes on",
					"every move-out, fresh run and resume waits for the owner's decision and the engine stays stopped", later,
				}, []string{continuedText})
				// The move, the fresh run and the resume are given only after
				// the repeated-key condition and its wait.
				checkRepeatedKeyWaitComesFirst(t, got, []string{"If none does, and an entry may be", "every entry in quarantine, unchanged, to an evidence folder", later})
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
		refusedResume(t, s.resume(t, modeDryRun), []string{"not a plain folder, so no IRA resume goes on", "Stop for a person", "move nothing"},
			[]string{"before that fresh run", "and resume."})
	})
	t.Run("quarantine cannot be listed", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("mode 000 does not stop root from listing")
		}
		s := &setAside{dir: t.TempDir(), stopped: s.stopped, full: s.full, groups: s.groups, strategy: s.strategy}
		s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
		q := filepath.Dir(s.quarantine(t, "x"))
		if err := os.Chmod(q, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(q, 0o700) })
		refusedResume(t, s.resume(t, modeDryRun), []string{"cannot read", "no IRA resume goes on", "Stop for a person", "move nothing"},
			[]string{"before that fresh run", "and resume."})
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
	// The never-resume instruction is the last word: the unproven entries
	// are only named, never given the route that ends in a resume.
	got := refusedResume(t, s.resume(t, modeDryRun), []string{continuedText, unprovenText, "The instruction above holds for it too."}, []string{"p.log", "and resume."})
	// The instruction the unproven entries are pointed to keeps the wait on
	// a key repeated past the bounded read.
	checkRepeatedKeyWaitComesFirst(t, got, []string{"every entry in quarantine, unchanged, to an evidence folder"})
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

// An entry whose committed part is a prefix of A but which ends in a torn
// tail is never shown to hold nothing beyond A: its last group's commit line
// may have been lost after the group's orders were released, which no read
// can tell from a crash part way through an Append (ADR 0027 §6, fail
// closed, AGENTS.md). Refused as a continuation, for both strategies.
func TestAResumeIsRefusedBesideAPrefixWithATornTail(t *testing.T) {
	for _, strategy := range []string{"momentum", "boost"} {
		t.Run(strategy, func(t *testing.T) {
			s := newSetAside(t, strategy)
			s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
			path := s.quarantine(t, "torn.log")
			s.crashed(t, s.groups/2, path)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw[:len(raw)-8], 0o600); err != nil {
				t.Fatal(err)
			}
			if rec := recoverFile(t, path); rec.Torn == nil || len(rec.Entries) >= len(recoverFile(t, filepath.Join(s.dir, "run-1.log")).Entries) {
				t.Fatalf("the entry is not a shorter prefix with a torn tail: %d entries, torn %v", len(rec.Entries), rec.Torn)
			}
			refusedResume(t, s.resume(t, modeDryRun), []string{continuedText, "torn.log"}, []string{presenceText})
		})
	}
}

// The instruction to set an unrecoverable log aside says which older log is
// never resumed after it: by name when the unrecoverable log's start reads
// and an older log in the folder shares it (a resume of that log), and in
// general words otherwise, since it may be a fresh run that followed one
// (ADR 0027, "An unrecoverable log is set aside", note of 2026-12-26).
func TestTheUnrecoverableLogInstructionNamesTheRunItContinued(t *testing.T) {
	s := newSetAside(t, "momentum")
	s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
	damaged := filepath.Join(s.dir, "run-2.log")
	s.crashed(t, s.groups, damaged)
	raw, err := os.ReadFile(damaged)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(raw, []byte("\n"))
	lines[len(lines)-3] = []byte("garbage that is not a record\n")
	if err := os.WriteFile(damaged, bytes.Join(lines, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	refusedResume(t, s.resume(t, modeDryRun), []string{"move run-2.log, unchanged, into", "run-1.log is never resumed after this: start a fresh run from a reconciled baseline"}, []string{"or you cannot tell"})

	g := &setAside{dir: t.TempDir(), stopped: s.stopped, full: s.full, groups: s.groups, strategy: s.strategy}
	g.crashed(t, g.groups/2, filepath.Join(g.dir, "run-1.log"))
	writeEntry(t, filepath.Join(g.dir, "run-2.log"), "x")
	refusedResume(t, g.resume(t, modeDryRun), []string{"move run-2.log, unchanged, into", "if run-2.log continued or followed an older log in this folder (a resume of it, or a fresh run approved from it), or you cannot tell, that log is never resumed after this"}, nil)
}

// at writes the run's first n groups to path, as crashed does, modified at
// when, so the folder's age order is the chain's order.
func (s *setAside) at(t *testing.T, n int, path string, when time.Time) {
	t.Helper()
	s.crashed(t, n, path)
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

// A set-aside log of the resumed run's start is found whatever the chain
// around it: a later link of a chain whose resumed log is itself a resume
// (A -> B -> C, -resume B), two set-aside links named in order (-resume A
// beside B and C), a resumed log whose own source is still in the root
// (A0 -> A, B set aside), a fork from the resumed run's history (A0 -> Q1
// set aside, A0 -> A), and a continuation in the variant spelling of the
// folder. Refused as a continuation for both strategies (ADR 0027 §6; ADR
// 0027, "An unrecoverable log is set aside", note of 2026-12-26).
func TestAResumeIsRefusedWhenASetAsideLogContinuesThroughAChain(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	for _, strategy := range []string{"momentum", "boost"} {
		src := newSetAside(t, strategy)
		k, h := src.groups/4, src.groups/2
		cases := map[string]struct {
			build  func(t *testing.T, s *setAside) (resumed string)
			names  []string
			skipFS bool
		}{
			"a later link of a chain": {func(t *testing.T, s *setAside) string {
				s.at(t, k, filepath.Join(s.dir, "run-1.log"), base)
				s.at(t, h, filepath.Join(s.dir, "run-2.log"), base.Add(time.Minute))
				s.crashed(t, s.groups, s.quarantine(t, "c.log"))
				return "run-2.log"
			}, []string{"quarantine/c.log"}, false},
			"two set-aside links": {func(t *testing.T, s *setAside) string {
				s.crashed(t, k, filepath.Join(s.dir, "run-1.log"))
				s.crashed(t, s.groups, s.quarantine(t, "c.log"))
				s.crashed(t, h, s.quarantine(t, "b.log"))
				return "run-1.log"
			}, []string{"quarantine/b.log", "quarantine/c.log"}, false},
			"a resumed log beside its source": {func(t *testing.T, s *setAside) string {
				s.at(t, k, filepath.Join(s.dir, "run-0.log"), base)
				s.at(t, h, filepath.Join(s.dir, "run-1.log"), base.Add(time.Minute))
				s.crashed(t, s.groups, s.quarantine(t, "b.log"))
				return "run-1.log"
			}, []string{"quarantine/b.log"}, false},
			"a fork from its history": {func(t *testing.T, s *setAside) string {
				s.at(t, k, filepath.Join(s.dir, "run-0.log"), base)
				s.at(t, h, filepath.Join(s.dir, "run-1.log"), base.Add(time.Minute))
				moveTo(t, rewriteLog(t, "q1.log", s.full, s.full.Header, func(i int) bool { return i != k }, nil), s.quarantine(t, "q1.log"))
				return "run-1.log"
			}, []string{"quarantine/q1.log"}, false},
			"the variant spelling": {func(t *testing.T, s *setAside) string {
				s.crashed(t, h, filepath.Join(s.dir, "run-1.log"))
				q := filepath.Join(s.dir, "Quarantine")
				if err := os.Mkdir(q, 0o700); err != nil {
					t.Fatal(err)
				}
				s.crashed(t, s.groups, filepath.Join(q, "b.log"))
				return "run-1.log"
			}, []string{"Quarantine/b.log"}, true},
		}
		for name, c := range cases {
			t.Run(strategy+"/"+name, func(t *testing.T) {
				s := &setAside{dir: t.TempDir(), stopped: src.stopped, full: src.full, groups: src.groups, strategy: strategy}
				resumed := c.build(t, s)
				opts := s.resume(t, modeDryRun)
				opts.resumePath = filepath.Join(s.dir, resumed)
				got := refusedResume(t, opts, append([]string{continuedText}, c.names...), []string{presenceText})
				for i := 1; i < len(c.names); i++ {
					if strings.Index(got, c.names[i-1]) > strings.Index(got, c.names[i]) {
						t.Errorf("want %s before %s: %s", c.names[i-1], c.names[i], got)
					}
				}
			})
		}
	}
}

// A set-aside log that a fresh run approved from A wrote, and one a fresh
// run approved from that run wrote, are other starts: an IRA resume of A
// refuses, naming both in order; a Boost resume keeps its presence refusal (ADR 0027, "An unrecoverable log is set
// aside", note of 2026-12-26).
func TestAResumeIsRefusedWhenASetAsideFreshRunFollowedIt(t *testing.T) {
	for _, strategy := range []string{"momentum", "boost"} {
		t.Run(strategy, func(t *testing.T) {
			s := newSetAside(t, strategy)
			s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
			moveTo(t, rewriteLog(t, "g.log", s.full, underRules(t, s.full.Header, "1.47.0"), nil, nil), s.quarantine(t, "g.log"))
			moveTo(t, rewriteLog(t, "g2.log", s.full, underRules(t, s.full.Header, "1.46.0"), nil, nil), s.quarantine(t, "g2.log"))
			if strategy == "boost" {
				refusedResume(t, s.resume(t, modeDryRun), []string{presenceText, `"g.log", "g2.log"`}, []string{continuedText})
				return
			}
			got := refusedResume(t, s.resume(t, modeDryRun), []string{unprovenText, "a log of another start", "no IRA resume goes on"}, []string{continuedText})
			if g, g2 := strings.Index(got, "quarantine/g.log"), strings.Index(got, "quarantine/g2.log"); g < 0 || g2 < 0 || g > g2 {
				t.Errorf("want g.log then g2.log: %s", got)
			}
		})
	}
}

// A set-aside log of the resumed run's start that repeats a key deeper than
// its first group is refused with the repeated-key wording, never the
// ordinary continuation's, for both strategies: the bounded read reaches it.
func TestASetAsideLogThatRepeatsAKeyDeeperGetsItsOwnWording(t *testing.T) {
	for _, strategy := range []string{"momentum", "boost"} {
		t.Run(strategy, func(t *testing.T) {
			s := newSetAside(t, strategy)
			root := filepath.Join(s.dir, "run-1.log")
			s.crashed(t, s.groups/2, root)
			rootRaw, err := os.ReadFile(root)
			if err != nil {
				t.Fatal(err)
			}
			path := s.quarantine(t, "k.log")
			s.crashed(t, s.groups, path)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.SplitAfter(raw, []byte("\n"))
			deep := len(bytes.SplitAfter(rootRaw, []byte("\n"))) - 1
			end := bytes.IndexByte(lines[deep][2:], '"') + 2
			key := lines[deep][1 : end+1]
			lines[deep] = append(append(append([]byte("{"), key...), []byte(":null,")...), lines[deep][1:]...)
			if err := os.WriteFile(path, bytes.Join(lines, nil), 0o600); err != nil {
				t.Fatal(err)
			}
			refusedResume(t, s.resume(t, modeDryRun), []string{repeatedText, "k.log", "do not move"}, []string{continuedText, presenceText})
		})
	}
}

// A fresh run cut short before its approval was recorded is resumed with
// that approval; while quarantine/ holds a log of its start that recorded
// the approval and went on, the resume refuses as a continuation, after
// every check of the pending approval (ADR 0027 §6; ADR 0027, "An
// unrecoverable log is set aside", note of 2026-12-26).
func TestAPendingResumeIsRefusedBesideASetAsideContinuation(t *testing.T) {
	src := t.TempDir()
	first := boostOptions(t, src)
	first.logPath, first.outPath = filepath.Join(src, "run-1.log"), filepath.Join(src, "run-1.journal")
	stop := startEngine(t, first)
	feed := newBoostFeed(t, first.socketPath, boostConfiguration(t, boostConfigPath), "test-build", 2)
	feed.sessions(0, 3)
	_ = feed.client.Close()
	if err := stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	latch, _ := lastLatch(t, recoverFile(t, first.logPath).Entries)
	approval := writeApproval(t, src, "run-1.log", recoverFile(t, first.logPath).FinalRecordHash, latch)
	fresh := boostOptions(t, src)
	fresh.logPath, fresh.outPath = filepath.Join(src, "run-2.log"), filepath.Join(src, "run-2.journal")
	fresh.asOf, fresh.approvalPath = laterAsOf, approval
	if err := startEngine(t, fresh)(); err != nil {
		t.Fatalf("the approved fresh run: %v", err)
	}

	dir := t.TempDir()
	now := time.Now()
	moveTo(t, first.logPath, filepath.Join(dir, "run-1.log"))
	if err := os.Chtimes(filepath.Join(dir, "run-1.log"), now, now); err != nil {
		t.Fatal(err)
	}
	cut := committedPrefix(t, fresh.logPath, dir, "run-2.log", 1, now.Add(time.Hour))
	if err := os.Mkdir(filepath.Join(dir, "quarantine"), 0o700); err != nil {
		t.Fatal(err)
	}
	moveTo(t, fresh.logPath, filepath.Join(dir, "quarantine", "run-2b.log"))

	resumed := boostOptions(t, dir)
	resumed.logPath, resumed.outPath = filepath.Join(dir, "run-3.log"), filepath.Join(dir, "run-3.journal")
	resumed.asOf, resumed.resumePath = laterAsOf, cut
	refusedResume(t, resumed, []string{"-approval"}, []string{continuedText})
	resumed.approvalPath = approval
	refusedResume(t, resumed, []string{continuedText, "quarantine/run-2b.log"}, []string{presenceText})
}

// Beside an entry that repeats a key, the continuation orders neither the
// move-out nor the fresh run: both wait for the owner's decision on that
// entry, the engine left stopped (docs/runbooks/durable-log.md, "A log that
// repeats a key", step 3), so the one refusal never tells the operator to
// move it, nor that a move clears the way to a fresh run.
func TestAContinuationBesideARepeatedKeyNeverSaysToMoveIt(t *testing.T) {
	for _, strategy := range []string{"momentum", "boost"} {
		t.Run(strategy, func(t *testing.T) {
			s := newSetAside(t, strategy)
			s.crashed(t, s.groups/2, filepath.Join(s.dir, "run-1.log"))
			s.crashed(t, s.groups, s.quarantine(t, "c.log"))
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
			refusedResume(t, s.resume(t, modeDryRun),
				[]string{continuedText, repeatedText, "do not move", "Stop for a person", "never resume it",
					"the move-out and the fresh run wait for the owner's decision", `"A log that repeats a key", step 3`},
				[]string{"every entry in quarantine", "start a fresh run", "Before that fresh run",
					"or its own crash resume is refused too", "a Boost start refuses while any sits there"})
		})
	}
}

// A continuation is named with the cause its bounded read stopped on, so
// the operator sees why it was not shown within the resumed log.
func TestAContinuationNamesTheCauseItsReadStoppedOn(t *testing.T) {
	s := newSetAside(t, "momentum")
	resumed := filepath.Join(s.dir, "run-1.log")
	s.crashed(t, s.groups/2, resumed)
	path := s.quarantine(t, "run-2.log")
	s.crashed(t, s.groups, path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.SplitAfter(raw, []byte("\n"))
	lines[len(lines)/4] = []byte("garbage that is not a record\n")
	if err := os.WriteFile(path, bytes.Join(lines, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path) // #nosec G304 -- a test's own temporary file.
	if err != nil {
		t.Fatal(err)
	}
	_, cause := journal.RecoverLogStart(file, len(recoverFile(t, resumed).Entries)+1)
	_ = file.Close()
	if cause == nil {
		t.Fatal("the damaged entry reads clean within the bound")
	}
	refusedResume(t, s.resume(t, modeDryRun), []string{continuedText, path + " (" + cause.Error() + ")"}, nil)
}
