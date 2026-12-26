package restart

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// realTempDir is a temporary directory spelled without symbolic links
// (macOS's /var is one), so the scan sees the path it is given.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestAQuarantineFolderAbsentOrEmptyBlocksNothing(t *testing.T) {
	absent := realTempDir(t)
	empty := realTempDir(t)
	mustMkdir(t, filepath.Join(empty, "quarantine"))
	writeFile(t, filepath.Join(empty, "a.log")) // the root's logs are not the guard's
	noState := filepath.Join(realTempDir(t), "missing")
	for name, dir := range map[string]string{"absent": absent, "empty": empty, "no state directory": noState} {
		got, err := QuarantineBlockers(dir)
		if err != nil || len(got) != 0 {
			t.Errorf("%s: QuarantineBlockers = %v, %v; want none", name, got, err)
		}
	}
}

func TestEveryEntryInQuarantineBlocksOnceInNameOrder(t *testing.T) {
	cases := map[string]struct {
		build func(t *testing.T, q string)
		want  []string
	}{
		"suffix-less ambiguous only": {func(t *testing.T, q string) {
			mustMkdir(t, filepath.Join(q, "sub"))
			if err := syscall.Mkfifo(filepath.Join(q, "pipe"), 0o600); err != nil {
				t.Fatal(err)
			}
			mustSymlink(t, "nowhere", filepath.Join(q, "ln"))
		}, []string{"ln", "pipe", "sub"}},
		"with suffixed ambiguous": {func(t *testing.T, q string) {
			mustMkdir(t, filepath.Join(q, "sub"))
			mustMkdir(t, filepath.Join(q, "x.log"))
			mustSymlink(t, "nowhere", filepath.Join(q, "link.log"))
		}, []string{"link.log", "sub", "x.log"}},
		"mixed with a plain log": {func(t *testing.T, q string) {
			mustMkdir(t, filepath.Join(q, "x.log"))
			writeFile(t, filepath.Join(q, "q.log"))
			writeFile(t, filepath.Join(q, "b.log"))
			writeFile(t, filepath.Join(q, "readme.txt"))
		}, []string{"b.log", "q.log", "readme.txt", "x.log"}},
		"a log under any other spelling": {func(t *testing.T, q string) {
			writeFile(t, filepath.Join(q, "run-7.log.gz"))
			writeFile(t, filepath.Join(q, "run-7.LOG"))
			writeFile(t, filepath.Join(q, "notes.txt"))
		}, []string{"notes.txt", "run-7.LOG", "run-7.log.gz"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := realTempDir(t)
			q := filepath.Join(dir, "quarantine")
			mustMkdir(t, q)
			c.build(t, q)
			got, err := QuarantineBlockers(dir)
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Fatalf("QuarantineBlockers = %v, %v; want %v", got, err, c.want)
			}
		})
	}
}

func TestAQuarantineThatIsNotAPlainFolderIsALayoutFaultNotABlockerList(t *testing.T) {
	cases := map[string]struct {
		build func(t *testing.T, dir string)
		kind  string
	}{
		"regular file":     {func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, "quarantine")) }, "regular file"},
		"dangling symlink": {func(t *testing.T, dir string) { mustSymlink(t, "nowhere", filepath.Join(dir, "quarantine")) }, "symbolic link"},
		"symlink to a dir": {func(t *testing.T, dir string) {
			mustMkdir(t, filepath.Join(dir, "elsewhere"))
			mustSymlink(t, filepath.Join(dir, "elsewhere"), filepath.Join(dir, "quarantine"))
		}, "symbolic link"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := realTempDir(t)
			c.build(t, dir)
			got, err := QuarantineBlockers(dir)
			var layout *QuarantineLayoutError
			if !errors.As(err, &layout) || layout.Kind != c.kind || got != nil {
				t.Fatalf("QuarantineBlockers = %v, %v; want a %q layout fault", got, err, c.kind)
			}
		})
	}
}

func TestAQuarantineThatCannotBeInspectedOrListedIsAFaultNeverNone(t *testing.T) {
	t.Run("lstat fails", func(t *testing.T) {
		file := filepath.Join(realTempDir(t), "state")
		writeFile(t, file)
		if _, raw := os.Lstat(file + "/quarantine"); raw == nil || errors.Is(raw, fs.ErrNotExist) {
			t.Fatalf("fixture: Lstat error %v must be a fault other than not-exist", raw)
		}
		got, err := QuarantineBlockers(file)
		var layout *QuarantineLayoutError
		if err == nil || errors.As(err, &layout) || got != nil {
			t.Fatalf("QuarantineBlockers = %v, %v; want a scanner fault", got, err)
		}
	})
	t.Run("readdir fails", func(t *testing.T) {
		dir := realTempDir(t)
		mustMkdir(t, filepath.Join(dir, "quarantine"))
		boom := errors.New("boom")
		saved := readDir
		readDir = func(string) ([]os.DirEntry, error) { return nil, boom }
		t.Cleanup(func() { readDir = saved })
		got, err := QuarantineBlockers(dir)
		if !errors.Is(err, boom) || got != nil {
			t.Fatalf("QuarantineBlockers = %v, %v; want the ReadDir fault", got, err)
		}
	})
}

func TestChangedFileTimesDoNotChangeTheBlockerList(t *testing.T) {
	dir := realTempDir(t)
	q := filepath.Join(dir, "quarantine")
	mustMkdir(t, q)
	for _, n := range []string{"a.log", "b.log", "c.log"} {
		writeFile(t, filepath.Join(q, n))
	}
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(q, "c.log"), old, old); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(q, "a.log"), later, later); err != nil {
		t.Fatal(err)
	}
	got, err := QuarantineBlockers(dir)
	if err != nil || !reflect.DeepEqual(got, []string{"a.log", "b.log", "c.log"}) {
		t.Fatalf("QuarantineBlockers = %v, %v", got, err)
	}
}

func TestASpelledLinkDotDotScansTheLinkTargetsParent(t *testing.T) {
	base := realTempDir(t)
	target := filepath.Join(base, "T", "inner")
	mustMkdir(t, target)
	mustMkdir(t, filepath.Join(base, "T", "quarantine"))
	writeFile(t, filepath.Join(base, "T", "quarantine", "q.log"))
	mustSymlink(t, target, filepath.Join(base, "link"))
	got, err := QuarantineBlockers(base + "/link/..")
	if err != nil || !reflect.DeepEqual(got, []string{"q.log"}) {
		t.Fatalf("QuarantineBlockers(link/..) = %v, %v; want the target parent's q.log", got, err)
	}
	if got, err := QuarantineBlockers(base); err != nil || len(got) != 0 {
		t.Fatalf("lexical parent: %v, %v; want none", got, err)
	}
}

func TestTheQuarantineRefusalNamesWhatStopsTheStart(t *testing.T) {
	const follow = `stop for a person and follow docs/manual/restart.md "A log set aside in quarantine"`
	clean := realTempDir(t)
	if err := QuarantineRefusal("engine", clean); err != nil {
		t.Fatalf("nothing set aside: %v", err)
	}
	held := realTempDir(t)
	mustMkdir(t, filepath.Join(held, "quarantine"))
	writeFile(t, filepath.Join(held, "quarantine", "b, c.log"))
	writeFile(t, filepath.Join(held, "quarantine", "a.log"))
	want := "engine: " + held + `/quarantine holds "a.log", "b, c.log", set aside, so no Boost start goes on: ` + follow
	if err := QuarantineRefusal("engine", held+"/"); err == nil || err.Error() != want {
		t.Errorf("held: %v, want %q", err, want)
	}
	fifo := realTempDir(t)
	if err := syscall.Mkfifo(filepath.Join(fifo, "quarantine"), 0o600); err != nil {
		t.Fatal(err)
	}
	want = "operator: " + fifo + "/quarantine is a special file, not a plain folder, so no Boost start goes on: " + follow
	if err := QuarantineRefusal("operator", fifo); err == nil || err.Error() != want {
		t.Errorf("a pipe: %v, want %q", err, want)
	}
	var layout *QuarantineLayoutError
	if _, err := QuarantineBlockers(fifo); !errors.As(err, &layout) || err.Error() != fifo+"/quarantine is a special file, not a plain folder" {
		t.Errorf("the layout fault reads %v", err)
	}
	file := filepath.Join(realTempDir(t), "state")
	writeFile(t, file)
	if err := QuarantineRefusal("engine", file); err == nil || !strings.HasPrefix(err.Error(), "engine: cannot read "+file+"/: ") || !strings.HasSuffix(err.Error(), "; no Boost start goes on: "+follow) {
		t.Errorf("a fault: %v", err)
	}
}

// A quarantine folder under another letter case is still a quarantine
// folder: its entries block, named with the folder's own spelling, so a
// "Quarantine/" never lets a Boost start through.
func TestAQuarantineFolderUnderAnyLetterCaseBlocks(t *testing.T) {
	for _, spelling := range []string{"Quarantine", "QUARANTINE", "quaRantine"} {
		t.Run(spelling, func(t *testing.T) {
			dir := realTempDir(t)
			q := filepath.Join(dir, spelling)
			mustMkdir(t, q)
			writeFile(t, filepath.Join(q, "run-7.log"))
			got, err := QuarantineBlockers(dir)
			want := []string{spelling + "/run-7.log"}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("QuarantineBlockers = %v, %v; want %v", got, err, want)
			}
		})
	}
}

// A state directory that can be listed but not searched names its
// quarantine folder yet cannot inspect it: an error, never none.
func TestAListedQuarantineThatCannotBeInspectedIsAFault(t *testing.T) {
	dir := realTempDir(t)
	mustMkdir(t, filepath.Join(dir, "Quarantine"))
	if err := os.Chmod(dir, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	got, err := QuarantineBlockers(dir)
	if err == nil || !strings.HasPrefix(err.Error(), "cannot read "+dir+"/Quarantine: ") {
		t.Fatalf("QuarantineBlockers = %v, %v; want a fault naming the folder", got, err)
	}
}

// An empty state directory names no folder at all; appending a separator
// would scan the file system root instead of the log's folder, so it is
// refused, never none (fail closed, AGENTS.md).
func TestAnEmptyStateDirectoryIsRefusedNeverScannedAsTheRoot(t *testing.T) {
	blockers, err := QuarantineBlockers("")
	if err == nil {
		t.Fatalf("QuarantineBlockers(\"\") = %q, nil; want an error", blockers)
	}
	if blockers != nil {
		t.Fatalf("QuarantineBlockers(\"\") blockers = %q; want none with the error", blockers)
	}
}
