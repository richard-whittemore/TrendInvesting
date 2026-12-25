package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/shadow"
)

// writeListed writes an empty file at dir/name, making dir first.
func writeListed(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// listedPaths is the path of each listed log, in listing order.
func listedPaths(listed []shadowListedLog) []string {
	paths := []string{}
	for _, l := range listed {
		paths = append(paths, l.path)
	}
	return paths
}

// listShadowLogs collects the logs visitShadowLogs hands to replay, in
// order, with the failures it returns, replaying none.
func listShadowLogs(args []string) ([]shadowListedLog, []shadow.LogReport) {
	var listed []shadowListedLog
	failures := visitShadowLogs(args, func(log shadowListedLog) { listed = append(listed, log) })
	return listed, failures
}

// listedLog lists the regular file at path as visitShadowLogs does.
func listedLog(t *testing.T, path string) shadowListedLog {
	t.Helper()
	listed, failures := listShadowLogs([]string{path})
	if len(listed) != 1 || len(failures) != 0 {
		t.Fatalf("listing %s: %v, %+v, want one log", path, listedPaths(listed), failures)
	}
	return listed[0]
}

// TestAFolderNameIsNeverReadAsAPattern: a folder named with glob characters
// lists its own logs, never those of a sibling the name would match as a
// pattern, so a log cannot be omitted or substituted by its folder's name.
func TestAFolderNameIsNeverReadAsAPattern(t *testing.T) {
	root := t.TempDir()
	want := writeListed(t, filepath.Join(root, "logs[1]"), "a.log")
	writeListed(t, filepath.Join(root, "logs1"), "other.log")

	listed, failures := listShadowLogs([]string{filepath.Join(root, "logs[1]")})
	paths := listedPaths(listed)
	if len(failures) != 0 {
		t.Fatalf("failures = %+v, want none", failures)
	}
	if !reflect.DeepEqual(paths, []string{want}) {
		t.Fatalf("paths = %v, want only %v", paths, want)
	}
}

// TestAFolderListsEveryLogByNameIncludingHiddenOnes: the listing keeps each
// name ending in .log, hidden ones too, in name order, and nothing else.
func TestAFolderListsEveryLogByNameIncludingHiddenOnes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	b := writeListed(t, dir, "b.log")
	hidden := writeListed(t, dir, ".hidden.log")
	a := writeListed(t, dir, "a.log")
	writeListed(t, dir, "notes.txt")
	writeListed(t, dir, ".adding-123")

	listed, failures := listShadowLogs([]string{dir})
	paths := listedPaths(listed)
	if len(failures) != 0 {
		t.Fatalf("failures = %+v, want none", failures)
	}
	if want := []string{hidden, a, b}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
}

// TestAFolderThatCannotBeListedFails: a folder whose entries cannot be read
// is reported as a failure that says so, never as an empty folder.
func TestAFolderThatCannotBeListedFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	dir := filepath.Join(t.TempDir(), "locked")
	writeListed(t, dir, "a.log")
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	listed, failures := listShadowLogs([]string{dir})
	paths := listedPaths(listed)
	if len(paths) != 0 {
		t.Fatalf("paths = %v, want none", paths)
	}
	if len(failures) != 1 || failures[0].Name != dir || !strings.Contains(failures[0].Failure, "the folder cannot be read") {
		t.Fatalf("failures = %+v, want one saying the folder cannot be read", failures)
	}
}

// TestAFolderWithNoLogStillFails: a folder holding no .log entry fails as
// before.
func TestAFolderWithNoLogStillFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "empty")
	writeListed(t, dir, "notes.txt")

	listed, failures := listShadowLogs([]string{dir})
	paths := listedPaths(listed)
	if len(paths) != 0 || len(failures) != 1 || !strings.Contains(failures[0].Failure, "holds no durable log") {
		t.Fatalf("paths = %v, failures = %+v, want one failure: no durable log", paths, failures)
	}
}

// TestAFolderReachedThroughALinkAndDotDotListsThePathItRead: the paths come
// from the argument as given, never lexically cleaned, so a link followed by
// .. names the folder that was listed, not the link's lexical parent.
func TestAFolderReachedThroughALinkAndDotDotListsThePathItRead(t *testing.T) {
	root := t.TempDir()
	writeListed(t, filepath.Join(root, "a"), "x.log")
	if err := os.WriteFile(filepath.Join(root, "a", "x.log"), []byte("lexical parent"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "b", "c"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b", "x.log"), []byte("listed folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "b", "c"), filepath.Join(root, "a", "link")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}

	for _, arg := range []string{filepath.Join(root, "a", "link") + "/..", filepath.Join(root, "a", "link") + "/../"} {
		listed, failures := listShadowLogs([]string{arg})
		paths := listedPaths(listed)
		if len(failures) != 0 || len(paths) != 1 {
			t.Fatalf("%s: paths = %v, failures = %+v, want one path", arg, paths, failures)
		}
		got, err := os.ReadFile(paths[0])
		if err != nil || string(got) != "listed folder" {
			t.Fatalf("%s: %s holds %q (err %v), want the listed folder's log", arg, paths[0], got, err)
		}
		if strings.Contains(paths[0], "//") {
			t.Fatalf("%s: path %q holds a doubled separator", arg, paths[0])
		}
	}
}

// TestAFolderEntryNamedLogThatIsNotARegularFileFails: a directory, a named
// pipe or a dangling link named *.log is reported as a failure naming it,
// never dropped and never handed to a reader that would block on it, while a
// link to a regular file is replayed.
func TestAFolderEntryNamedLogThatIsNotARegularFileFails(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	good := writeListed(t, dir, "good.log")
	target := writeListed(t, dir, "target.txt")
	if err := os.Symlink(target, filepath.Join(dir, "linked.log")); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "absent"), filepath.Join(dir, "dangling.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub.log"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.log"), 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}

	listed, failures := listShadowLogs([]string{dir})
	paths := listedPaths(listed)
	if want := []string{good, filepath.Join(dir, "linked.log")}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	got := map[string]string{}
	missing := map[string]bool{}
	for _, f := range failures {
		got[f.Name] = f.Failure
		missing[f.Name] = f.Missing
	}
	if len(failures) != 3 {
		t.Fatalf("failures = %+v, want one each for the directory, the pipe and the dangling link", failures)
	}
	for _, name := range []string{"sub.log", "pipe.log"} {
		if f := got[filepath.Join(dir, name)]; !strings.Contains(f, "is not a regular file") {
			t.Errorf("%s: failure = %q, want it to say it is not a regular file", name, f)
		}
	}
	dangling := filepath.Join(dir, "dangling.log")
	if !strings.Contains(got[dangling], "cannot be read") || !missing[dangling] {
		t.Errorf("dangling.log: failure = %q, missing = %v, want a missing log that cannot be read", got[dangling], missing[dangling])
	}
}

// TestALogNamedDirectlyThatIsNotARegularFileFails: a named pipe given as an
// argument is refused as a listed entry is, never handed to a reader that
// would block on it (AGENTS.md rule 5; the shadow-replay manual, "Running it").
func TestALogNamedDirectlyThatIsNotARegularFileFails(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "pipe.log")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	listed, failures := listShadowLogs([]string{pipe})
	paths := listedPaths(listed)
	if len(paths) != 0 || len(failures) != 1 || failures[0].Name != pipe || !strings.Contains(failures[0].Failure, "is not a regular file") {
		t.Fatalf("paths = %v, failures = %+v, want the pipe refused as not a regular file", paths, failures)
	}
}

// openDescriptors counts this process's open file descriptors.
func openDescriptors() (int, error) {
	entries, err := os.ReadDir("/dev/fd")
	return len(entries), err
}

// descriptorBaseline counts this process's open descriptors, skipping the
// test where they cannot be counted at all. Only this first count may skip:
// a later count that fails is a failure of the test.
func descriptorBaseline(t *testing.T) int {
	t.Helper()
	n, err := openDescriptors()
	if err != nil {
		t.Skipf("cannot count open descriptors here: %v", err)
	}
	return n
}

// TestAReplayHoldsOneLogOpenAtATime: each log is closed before the next is
// opened, so a replay of many logs holds one descriptor at a time and is
// never capped by the descriptor limit (the shadow-replay manual, "Running
// it").
func TestAReplayHoldsOneLogOpenAtATime(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	for i := 0; i < 64; i++ {
		writeListed(t, dir, fmt.Sprintf("run-%02d.log", i))
	}
	before := descriptorBaseline(t)
	most, opens := 0, 0
	var countErr error
	shadowLogOpened = func(string) {
		opens++
		n, err := openDescriptors()
		if err != nil && countErr == nil {
			countErr = err
		}
		most = max(most, n-before)
	}
	t.Cleanup(func() { shadowLogOpened = nil })
	failures := visitShadowLogs([]string{dir}, func(log shadowListedLog) { shadowLog(t.Context(), log, candidateBuild) })
	if len(failures) != 0 {
		t.Fatalf("listing 64 logs: failures %+v, want none", failures)
	}
	if countErr != nil {
		t.Fatalf("counting open descriptors during the replay: %v", countErr)
	}
	after, err := openDescriptors()
	if err != nil {
		t.Fatalf("counting open descriptors after the replay: %v", err)
	}
	if opens != 64 || most > 4 || after-before > 0 {
		t.Fatalf("replaying 64 logs: %d opened, up to %d descriptor(s) held, %d left open, want 64 opened one at a time and none left", opens, most, after-before)
	}
}

// TestOpeningANamedPipeIsRefusedAtOnce: the open of a named pipe with no
// writer returns at once, refused as not a regular file, and leaves no
// descriptor open (fail closed, AGENTS.md rule 5).
func TestOpeningANamedPipeIsRefusedAtOnce(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "pipe.log")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	info, err := os.Stat(pipe)
	if err != nil {
		t.Fatal(err)
	}
	before := descriptorBaseline(t)
	done := make(chan error, 1)
	go func() {
		file, err := openShadowLog(pipe, info)
		if err == nil {
			_ = file.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "is not a regular file") {
			t.Fatalf("openShadowLog = %v, want it refused as not a regular file", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("opening a named pipe blocked")
	}
	after, err := openDescriptors()
	if err != nil {
		t.Fatalf("counting open descriptors after the open: %v", err)
	}
	if leaked := after - before; leaked > 0 {
		t.Fatalf("%d descriptor(s) left open", leaked)
	}
}

// TestALogSwappedAfterItIsListedIsRefused: each log is opened in turn just
// before it is read, and the open file must be the regular file the listing
// found at its path (os.SameFile). A path replaced after it was listed, by
// a named pipe that would block a reader or by a new file, is refused and
// never read (AGENTS.md rule 5; the shadow-replay manual, "Running it").
func TestALogSwappedAfterItIsListedIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		swap       func(path string) error
	}{
		{"a named pipe", "is not a regular file", func(path string) error { return syscall.Mkfifo(path, 0o600) }},
		{"a new file", "replaced since it was listed", func(path string) error { return os.WriteFile(path, recorded, 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "run.log")
			if err := os.WriteFile(path, recorded, 0o600); err != nil {
				t.Fatal(err)
			}
			log := listedLog(t, path)
			// The listed file is kept under another name, so the file
			// swapped in cannot be given its inode.
			if err := os.Link(path, path+".kept"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := tc.swap(path); err != nil {
				t.Skipf("cannot swap in %s here: %v", tc.name, err)
			}
			done := make(chan shadow.LogReport, 1)
			go func() { done <- shadowLog(t.Context(), log, candidateBuild) }()
			select {
			case report := <-done:
				if !strings.Contains(report.Failure, tc.want) || report.Run.Records != 0 {
					t.Fatalf("failure = %q, records = %d, want it refused: the log %s", report.Failure, report.Run.Records, tc.want)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("reading the swapped log blocked")
			}
		})
	}
}

// replaceLog replaces the file at path with a new file holding content,
// keeping the old one at kept so the new file cannot be given its inode.
func replaceLog(t *testing.T, path, kept string, content []byte) {
	t.Helper()
	if err := os.Link(path, kept); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestEachLogIsCheckedWhenItIsOpenedNotWhenTheFolderIsListed: each log is
// found, opened and checked just before it is replayed, never earlier while
// another log is replayed, so nothing lies between the check of a log and the
// read that could let another file take its place; and the log is read
// through the file opened, so a path replaced after that open changes
// nothing read (AGENTS.md rule 5; the shadow-replay manual, "Running it").
func TestEachLogIsCheckedWhenItIsOpenedNotWhenTheFolderIsListed(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a, b := filepath.Join(dir, "a.log"), filepath.Join(dir, "b.log")
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, recorded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var opened []string
	shadowLogOpened = func(path string) {
		opened = append(opened, path)
		switch path {
		case a:
			// b.log is replaced while a.log is replayed: the new file is
			// what is at b.log when it is reached, so it is the one read.
			replaceLog(t, b, b+".listed", recorded)
		case b:
			// b.log is replaced after its own open: what is read is the
			// file opened, never the bytes now at its path.
			replaceLog(t, b, b+".opened", []byte("not a durable log"))
		}
	}
	t.Cleanup(func() { shadowLogOpened = nil })
	var out strings.Builder
	err = runShadowReplay(t.Context(), []string{dir}, &out, candidateBuild)
	if want := []string{a, b}; !reflect.DeepEqual(opened, want) {
		t.Fatalf("opened %v, want %v\n%s", opened, want, out.String())
	}
	if strings.Contains(out.String(), "replaced since it was listed") {
		t.Fatalf("a log replaced before it was reached was refused, so it was checked against a stat taken earlier:\n%s", out.String())
	}
	if err != nil || strings.Count(out.String(), "154 record(s)") != 2 {
		t.Fatalf("replay = %v, want both logs read whole from the files opened:\n%s", err, out.String())
	}
}

// TestALogReplacedWhileItIsOpenedIsRefused: the identity of the log read
// comes from its open file, checked against a stat of its path taken while
// that file is open and so holds its inode, never from the stat that found
// it alone. A path replaced between the open and that stat is refused and
// never read (fail closed, AGENTS.md rule 5; the shadow-replay manual,
// "Running it").
func TestALogReplacedWhileItIsOpenedIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(path, recorded, 0o600); err != nil {
		t.Fatal(err)
	}
	log := listedLog(t, path)
	shadowLogDescriptorChecked = func(p string) { replaceLog(t, p, p+".opened", recorded) }
	t.Cleanup(func() { shadowLogDescriptorChecked = nil })
	report := shadowLog(t.Context(), log, candidateBuild)
	if !strings.Contains(report.Failure, "replaced while it was opened") || report.Run.Records != 0 {
		t.Fatalf("failure = %q, records = %d, want it refused as replaced while it was opened", report.Failure, report.Run.Records)
	}
}
