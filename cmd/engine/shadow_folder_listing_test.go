package main

import (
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

// listedPaths is the path of each listed log, in listing order. It closes
// the listed files, which these tests never read.
func listedPaths(listed []shadowListedLog) []string {
	paths := []string{}
	for _, l := range listed {
		paths = append(paths, l.path)
	}
	closeShadowLogs(listed)
	return paths
}

// listedLog lists the regular file at path as shadowLogPaths does.
func listedLog(t *testing.T, path string) shadowListedLog {
	t.Helper()
	listed, failures := shadowLogPaths([]string{path})
	if len(listed) != 1 || len(failures) != 0 {
		t.Fatalf("listing %s: %v, %+v, want one log", path, listedPaths(listed), failures)
	}
	t.Cleanup(func() { closeShadowLogs(listed) })
	return listed[0]
}

// TestAFolderNameIsNeverReadAsAPattern: a folder named with glob characters
// lists its own logs, never those of a sibling the name would match as a
// pattern, so a log cannot be omitted or substituted by its folder's name.
func TestAFolderNameIsNeverReadAsAPattern(t *testing.T) {
	root := t.TempDir()
	want := writeListed(t, filepath.Join(root, "logs[1]"), "a.log")
	writeListed(t, filepath.Join(root, "logs1"), "other.log")

	listed, failures := shadowLogPaths([]string{filepath.Join(root, "logs[1]")})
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

	listed, failures := shadowLogPaths([]string{dir})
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

	listed, failures := shadowLogPaths([]string{dir})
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

	listed, failures := shadowLogPaths([]string{dir})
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
		listed, failures := shadowLogPaths([]string{arg})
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

	listed, failures := shadowLogPaths([]string{dir})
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
	listed, failures := shadowLogPaths([]string{pipe})
	paths := listedPaths(listed)
	if len(paths) != 0 || len(failures) != 1 || failures[0].Name != pipe || !strings.Contains(failures[0].Failure, "is not a regular file") {
		t.Fatalf("paths = %v, failures = %+v, want the pipe refused as not a regular file", paths, failures)
	}
}

// TestALogSwappedAfterItIsListedIsReadAsListed: each log is opened when it
// is listed and read through that open file, so replacing its path
// afterwards, by a named pipe that would block a reader or by a new file
// (which may reuse the listed file's inode), changes nothing read: the
// replay re-decides the log as listed (AGENTS.md rule 5; the shadow-replay
// manual, "Running it").
func TestALogSwappedAfterItIsListedIsReadAsListed(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		swap func(path string) error
	}{
		{"a named pipe", func(path string) error { return syscall.Mkfifo(path, 0o600) }},
		{"a new empty file", func(path string) error { return os.WriteFile(path, nil, 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "run.log")
			if err := os.WriteFile(path, recorded, 0o600); err != nil {
				t.Fatal(err)
			}
			log := listedLog(t, path)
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
				if report.Failure != "" || report.Run.Records == 0 {
					t.Fatalf("failure = %q, records = %d, want the log as listed re-decided", report.Failure, report.Run.Records)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("reading the listed log blocked")
			}
		})
	}
}
