package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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
// pipe, a dangling link or a link to a regular file named *.log is reported
// as a failure naming it, never dropped and never handed to a reader: a link
// resolves through paths the replay does not hold, so it is refused (fail
// closed, AGENTS.md rule 5; the shadow-replay manual, "Running it").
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
	if want := []string{good}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	got := map[string]string{}
	missing := map[string]bool{}
	for _, f := range failures {
		got[f.Name] = f.Failure
		missing[f.Name] = f.Missing
	}
	if len(failures) != 4 {
		t.Fatalf("failures = %+v, want one each for the directory, the pipe, the dangling link and the link", failures)
	}
	if f := got[filepath.Join(dir, "linked.log")]; !strings.Contains(f, "is a symbolic link") {
		t.Errorf("linked.log: failure = %q, want it refused as a symbolic link", f)
	}
	for _, name := range []string{"sub.log", "pipe.log"} {
		if f := got[filepath.Join(dir, name)]; !strings.Contains(f, "is not a regular file") {
			t.Errorf("%s: failure = %q, want it to say it is not a regular file", name, f)
		}
	}
	dangling := filepath.Join(dir, "dangling.log")
	if !strings.Contains(got[dangling], "is a symbolic link") {
		t.Errorf("dangling.log: failure = %q, want it refused as a symbolic link", got[dangling])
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
// opened, so a replay of many logs, each read, verified, re-decided and
// compared in full, holds one log and the folder it was listed from open at
// a time and is never capped by the descriptor limit (the shadow-replay
// manual, "Running it").
func TestAReplayHoldsOneLogOpenAtATime(t *testing.T) {
	const logs = 64
	// heldPerLog is what the replay may hold open beyond the baseline while
	// a log is replayed: that log's file and the one folder it was listed
	// from, held so the log is checked against that folder's entry
	// (shadowLogInFolder). It does not grow with the number of logs.
	const heldPerLog = 2
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < logs; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("run-%02d.log", i)), recorded, 0o600); err != nil {
			t.Fatal(err)
		}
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
	var reports []shadow.LogReport
	failures := visitShadowLogs([]string{dir}, func(log shadowListedLog) { reports = append(reports, shadowLog(t.Context(), log, candidateBuild)) })
	if len(failures) != 0 {
		t.Fatalf("listing %d logs: failures %+v, want none", logs, failures)
	}
	for _, r := range reports {
		if r.Failure != "" || r.Run.Records != 154 || len(r.Run.Differences) != 0 || r.Run.Stopped != "" {
			t.Fatalf("%s: failure %q, %d record(s), %d difference(s), stopped %q, want all 154 records replayed and matched", r.Name, r.Failure, r.Run.Records, len(r.Run.Differences), r.Run.Stopped)
		}
	}
	if countErr != nil {
		t.Fatalf("counting open descriptors during the replay: %v", countErr)
	}
	after, err := openDescriptors()
	if err != nil {
		t.Fatalf("counting open descriptors after the replay: %v", err)
	}
	if len(reports) != logs || opens != logs || most != heldPerLog || after-before > 0 {
		t.Fatalf("replaying %d logs: %d replayed, %d opened, up to %d descriptor(s) held, %d left open, want each opened and replayed alone, holding %d, and none left", logs, len(reports), opens, most, after-before, heldPerLog)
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

// shadowCommittedPrefix is the length of recorded up to and including the commit
// line nearest its middle: a shorter log that recovery reads as whole, with
// no torn tail, holding fewer sessions.
func shadowCommittedPrefix(t *testing.T, recorded []byte) int {
	t.Helper()
	end := 0
	for offset := 0; offset < len(recorded); {
		next := bytes.IndexByte(recorded[offset:], '\n')
		if next < 0 {
			break
		}
		line := recorded[offset : offset+next+1]
		offset += next + 1
		if bytes.Contains(line, []byte(`"commit":`)) {
			end = offset
			if end >= len(recorded)/2 {
				break
			}
		}
	}
	if end == 0 || end == len(recorded) {
		t.Fatalf("the fixture log holds no commit before its end (%d of %d bytes)", end, len(recorded))
	}
	return end
}

// TestALogTruncatedInPlaceDuringTheReplayIsRefused: a listed log cut in
// place to a valid committed prefix after it is listed reads as a whole,
// shorter run, so the replay compares its size when recovery ends with the
// size it was listed with, and refuses it on any change, never passing with
// committed sessions lost (fail closed, AGENTS.md rule 5; the shadow-replay
// manual, "Running it"). The cut's modification time is put back, so only
// the size comparison can give the refusal this test requires.
func TestALogTruncatedInPlaceDuringTheReplayIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	prefix := shadowCommittedPrefix(t, recorded)
	dir := filepath.Join(t.TempDir(), "logs")
	path := filepath.Join(dir, "run.log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, recorded, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	restored := false
	shadowLogOpened = func(p string) {
		if err := os.Truncate(p, int64(prefix)); err != nil {
			t.Error(err)
			return
		}
		if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
			t.Error(err)
			return
		}
		now, err := os.Stat(p)
		if err != nil {
			t.Error(err)
			return
		}
		restored = now.ModTime().Equal(info.ModTime())
	}
	t.Cleanup(func() { shadowLogOpened = nil })
	var out strings.Builder
	err = runShadowReplay(t.Context(), []string{dir}, &out, candidateBuild)
	if !restored {
		t.Fatalf("the cut log's modification time was not put back, so the size comparison is not what is tested")
	}
	want := fmt.Sprintf("the log changed while it was read (listed at %d byte(s), %d byte(s) when read)", len(recorded), prefix)
	if err == nil || strings.Contains(out.String(), "PASS") || !strings.Contains(out.String(), want) {
		t.Fatalf("replay = %v, want the truncated log refused with %q, never PASS:\n%s", err, want, out.String())
	}
}

// TestAFolderRetargetedAfterItIsListedIsRefused: a folder named through a
// symbolic link is listed from the folder it opened, and each of its logs
// must still be read from that folder: a link pointed at another folder
// holding logs of the same names after the listing is refused, never read as
// the listed folder's logs (fail closed, AGENTS.md rule 5; the shadow-replay
// manual, "Running it").
func TestAFolderRetargetedAfterItIsListedIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	listed, other := filepath.Join(root, "listed"), filepath.Join(root, "other")
	for _, dir := range []string{listed, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a.log", "b.log"} {
			if err := os.WriteFile(filepath.Join(dir, name), recorded, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	link := filepath.Join(root, "logs")
	if err := os.Symlink(listed, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	// While a.log is replayed the link is pointed at the other folder, so
	// b.log, reached next through the link, would be the other folder's.
	shadowLogOpened = func(p string) {
		if filepath.Base(p) != "a.log" {
			return
		}
		if err := os.Remove(link); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(other, link); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { shadowLogOpened = nil })
	var out strings.Builder
	err = runShadowReplay(t.Context(), []string{link}, &out, candidateBuild)
	if err == nil || strings.Contains(out.String(), "PASS") || !strings.Contains(out.String(), "was replaced since it was listed") {
		t.Fatalf("replay = %v, want b.log refused as read from a folder replaced since it was listed, never PASS:\n%s", err, out.String())
	}
}

// TestATestHookFailingInsideTheOpenLeavesNothingOpen: openShadowLog closes
// its file on every way out but returning it, so a test failing in the hook
// it calls while the file is open leaves no descriptor behind.
func TestATestHookFailingInsideTheOpenLeavesNothingOpen(t *testing.T) {
	path := writeListed(t, filepath.Join(t.TempDir(), "logs"), "run.log")
	log := listedLog(t, path)
	shadowLogDescriptorChecked = func(string) { runtime.Goexit() }
	t.Cleanup(func() { shadowLogDescriptorChecked = nil })
	before := descriptorBaseline(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if file, err := openShadowLog(log.path, log.info); err == nil {
			_ = file.Close()
		}
	}()
	<-done
	after, err := openDescriptors()
	if err != nil {
		t.Fatalf("counting open descriptors after the open: %v", err)
	}
	if leaked := after - before; leaked > 0 {
		t.Fatalf("%d descriptor(s) left open by a hook that exited inside the open", leaked)
	}
}

// TestAFolderRetargetedAndBackWhileALogIsOpenedIsRefused: each log of a
// listed folder is stat'ed through the folder opened to list it, so a link
// pointed at another folder before a log is opened and back at the listed
// folder once it is open cannot pass the other folder's log as the listed
// one's (fail closed, AGENTS.md rule 5; the shadow-replay manual, "Running
// it").
func TestAFolderRetargetedAndBackWhileALogIsOpenedIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	listed, other := filepath.Join(root, "listed"), filepath.Join(root, "other")
	for _, dir := range []string{listed, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a.log", "b.log"} {
			if err := os.WriteFile(filepath.Join(dir, name), recorded, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	link := filepath.Join(root, "logs")
	if err := os.Symlink(listed, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	pointAt := func(dir string) {
		if err := os.Remove(link); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(dir, link); err != nil {
			t.Error(err)
		}
	}
	// While a.log is replayed the link is pointed at the other folder, so
	// b.log is reached there; once b.log is open it is pointed back.
	shadowLogOpened = func(p string) {
		if filepath.Base(p) == "a.log" {
			pointAt(other)
		}
	}
	shadowLogPathChecked = func(p string) {
		if filepath.Base(p) == "b.log" {
			pointAt(listed)
		}
	}
	t.Cleanup(func() { shadowLogOpened, shadowLogPathChecked = nil, nil })
	var out strings.Builder
	err = runShadowReplay(t.Context(), []string{link}, &out, candidateBuild)
	if err == nil || strings.Contains(out.String(), "PASS") || !strings.Contains(out.String(), "was replaced since it was listed") {
		t.Fatalf("replay = %v, want b.log refused as not the listed folder's, never PASS:\n%s", err, out.String())
	}
}

// TestAFolderReplacedByANamedPipeIsRefusedAtOnce: the folder is opened only
// as a folder, so a named pipe put at its path cannot hang the replay (fail
// closed, AGENTS.md rule 5; the shadow-replay manual, "Running it").
func TestAFolderReplacedByANamedPipeIsRefusedAtOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	named, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		folder, _, err := listShadowFolder(path, named)
		if folder != nil {
			_ = folder.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("listShadowFolder listed a named pipe as a folder")
		}
	case <-time.After(5 * time.Second):
		// Open the pipe for writing so the blocked open returns.
		if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
		t.Fatal("listShadowFolder hung opening a named pipe at the folder's path")
	}
}

// TestALogRewrittenAtItsSizeDuringTheReplayIsRefused: a log changed in place
// without changing its size is refused by its modification time, never
// passed (fail closed, AGENTS.md rule 5; the shadow-replay manual, "Running
// it").
func TestALogRewrittenAtItsSizeDuringTheReplayIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	path := writeListed(t, filepath.Join(t.TempDir(), "logs"), "run.log")
	if err := os.WriteFile(path, recorded, 0o600); err != nil {
		t.Fatal(err)
	}
	shadowLogOpened = func(p string) {
		info, err := os.Stat(p)
		if err != nil {
			t.Error(err)
			return
		}
		later := info.ModTime().Add(time.Hour)
		if err := os.Chtimes(p, later, later); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { shadowLogOpened = nil })
	var out strings.Builder
	err = runShadowReplay(t.Context(), []string{filepath.Dir(path)}, &out, candidateBuild)
	if err == nil || strings.Contains(out.String(), "PASS") || !strings.Contains(out.String(), "changed while it was read") {
		t.Fatalf("replay = %v, want the log refused as changed while it was read, never PASS:\n%s", err, out.String())
	}
}

// TestAFolderRetargetedWithLinkedEntriesIsRefused: b.log is a regular file
// when its folder is listed; while a.log is replayed it is moved aside in
// the listed folder and replaced by a link to itself, and the link the
// folder was named through is pointed, for good, at another folder whose
// b.log is a hard link to that same file. Every check through a path, even
// one that does not follow a last link, then finds a regular file that is
// the file listed, so only the look through the held folder, which never
// follows a link, refuses b.log as a link, never PASS (fail closed,
// AGENTS.md rule 5; the shadow-replay manual, "Running it").
func TestAFolderRetargetedWithLinkedEntriesIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	listed, other := filepath.Join(root, "listed"), filepath.Join(root, "other")
	for _, dir := range []string{listed, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"a.log", "b.log"} {
		if err := os.WriteFile(filepath.Join(listed, name), recorded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "logs")
	if err := os.Symlink(listed, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	// While a.log is replayed, b.log is swapped for a link to the same file,
	// the other folder is given a hard link to that file, and the folder
	// link is pointed at the other folder and left there.
	shadowLogOpened = func(p string) {
		if filepath.Base(p) != "a.log" {
			return
		}
		steps := []func() error{
			func() error { return os.Rename(filepath.Join(listed, "b.log"), filepath.Join(listed, "data")) },
			func() error { return os.Symlink("data", filepath.Join(listed, "b.log")) },
			func() error { return os.Link(filepath.Join(listed, "data"), filepath.Join(other, "b.log")) },
			func() error { return os.Remove(link) },
			func() error { return os.Symlink(other, link) },
		}
		for _, step := range steps {
			if err := step(); err != nil {
				t.Error(err)
				return
			}
		}
	}
	t.Cleanup(func() { shadowLogOpened = nil })
	var out strings.Builder
	err = runShadowReplay(t.Context(), []string{link}, &out, candidateBuild)
	if err == nil || strings.Contains(out.String(), "PASS") || !strings.Contains(out.String(), "is a symbolic link") {
		t.Fatalf("replay = %v, want b.log refused as a symbolic link, never PASS:\n%s", err, out.String())
	}
}

// TestAFolderReplacedWhileItIsListedLeavesNothingOpen: a folder whose path
// names another folder by the time its entries are read is refused, and the
// folder opened first is closed with it.
func TestAFolderReplacedWhileItIsListedLeavesNothingOpen(t *testing.T) {
	root := t.TempDir()
	listed, other := filepath.Join(root, "listed"), filepath.Join(root, "other")
	for _, dir := range []string{listed, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "logs")
	if err := os.Symlink(listed, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	shadowFolderOpened = func(string) {
		if err := os.Remove(link); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(other, link); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { shadowFolderOpened = nil })
	before := descriptorBaseline(t)
	named, err := os.Stat(link)
	if err != nil {
		t.Fatal(err)
	}
	folder, _, err := listShadowFolder(link, named)
	if folder != nil {
		_ = folder.Close()
	}
	if err == nil {
		t.Fatal("listShadowFolder listed a folder replaced while it was listed")
	}
	after, err := openDescriptors()
	if err != nil {
		t.Fatalf("counting open descriptors after the listing: %v", err)
	}
	if leaked := after - before; leaked > 0 {
		t.Fatalf("%d descriptor(s) left open by a refused listing", leaked)
	}
}

// TestAFolderEntryReplacedByALinkToTheOpenLogIsRefused: an entry replaced,
// once its log is open, by a link leading to that same file is refused, so
// the check through the held folder never follows a link (fail closed,
// AGENTS.md rule 5; the shadow-replay manual, "Running it").
func TestAFolderEntryReplacedByALinkToTheOpenLogIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	path := writeListed(t, filepath.Join(t.TempDir(), "logs"), "run.log")
	if err := os.WriteFile(path, recorded, 0o600); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(filepath.Dir(path), "kept")
	shadowLogPathChecked = func(p string) {
		if err := os.Link(p, kept); err != nil {
			t.Error(err)
			return
		}
		if err := os.Remove(p); err != nil {
			t.Error(err)
			return
		}
		if err := os.Symlink("kept", p); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { shadowLogPathChecked = nil })
	var out strings.Builder
	err = runShadowReplay(t.Context(), []string{filepath.Dir(path)}, &out, candidateBuild)
	if err == nil || strings.Contains(out.String(), "PASS") || !strings.Contains(out.String(), "is a symbolic link") {
		t.Fatalf("replay = %v, want run.log refused as a symbolic link, never PASS:\n%s", err, out.String())
	}
}

// TestALogCutAndRestoredWhileItIsReadIsRefused: a log cut to a committed
// prefix while it is read and restored, size and modification time
// included, before its end is checked is refused by the count of bytes
// read, which is the prefix and not the size listed; the restoration is
// checked to have left the listed size and modification time exactly, so
// only that count can refuse it (fail closed, AGENTS.md rule 5; the
// shadow-replay manual, "Running it").
func TestALogCutAndRestoredWhileItIsReadIsRefused(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	prefix := shadowCommittedPrefix(t, recorded)
	path := writeListed(t, filepath.Join(t.TempDir(), "logs"), "run.log")
	if err := os.WriteFile(path, recorded, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	shadowLogOpened = func(p string) {
		if err := os.Truncate(p, int64(prefix)); err != nil {
			t.Error(err)
		}
	}
	restored := false
	shadowLogRecovered = func(p string) {
		if err := os.WriteFile(p, recorded, 0o600); err != nil {
			t.Error(err)
			return
		}
		if err := os.Chtimes(p, info.ModTime(), info.ModTime()); err != nil {
			t.Error(err)
			return
		}
		now, err := os.Stat(p)
		if err != nil {
			t.Error(err)
			return
		}
		restored = now.Size() == info.Size() && now.ModTime().Equal(info.ModTime())
	}
	t.Cleanup(func() { shadowLogOpened, shadowLogRecovered = nil, nil })
	var out strings.Builder
	err = runShadowReplay(t.Context(), []string{filepath.Dir(path)}, &out, candidateBuild)
	if !restored {
		t.Fatalf("the log was not restored to its listed size and modification time before its end was checked, so the byte count is not what is tested")
	}
	want := fmt.Sprintf("the log changed while it was read (listed at %d byte(s), %d byte(s) read)", len(recorded), prefix)
	if err == nil || strings.Contains(out.String(), "PASS") || !strings.Contains(out.String(), want) {
		t.Fatalf("replay = %v, want the log refused with %q, never PASS:\n%s", err, want, out.String())
	}
}
