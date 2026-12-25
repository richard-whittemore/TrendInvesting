package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestATestHookExitingWhileAFolderIsHeldLeavesNothingOpen: the folder a
// replay holds while its logs are read is closed on every way out, so a
// test hook that never returns, inside the listing or inside a log's
// replay, leaves no descriptor behind (the shadow-replay manual, "Running
// it").
func TestATestHookExitingWhileAFolderIsHeldLeavesNothingOpen(t *testing.T) {
	recorded, err := os.ReadFile(boostDryRunLog(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, hook := range []struct {
		name string
		set  func(func(string))
	}{
		{"while the folder is listed", func(f func(string)) { shadowFolderOpened = f }},
		{"while a log is replayed", func(f func(string)) { shadowLogOpened = f }},
	} {
		t.Run(hook.name, func(t *testing.T) {
			path := writeListed(t, filepath.Join(t.TempDir(), "logs"), "run.log")
			if err := os.WriteFile(path, recorded, 0o600); err != nil {
				t.Fatal(err)
			}
			called := false
			hook.set(func(string) {
				called = true
				runtime.Goexit()
			})
			t.Cleanup(func() { hook.set(nil) })
			before := descriptorBaseline(t)
			done := make(chan struct{})
			go func() {
				defer close(done)
				visitShadowLogs([]string{filepath.Dir(path)}, func(log shadowListedLog) { shadowLog(t.Context(), log, candidateBuild) })
			}()
			<-done
			if !called {
				t.Fatal("the hook was never called, so no exit inside it is tested")
			}
			after, err := openDescriptors()
			if err != nil {
				t.Fatalf("counting open descriptors after the replay: %v", err)
			}
			if leaked := after - before; leaked > 0 {
				t.Fatalf("%d descriptor(s) left open by a hook that exited %s", leaked, hook.name)
			}
		})
	}
}

// TestAFolderReplacedBetweenItsArgumentStatAndItsOpenIsRefused: the folder
// held open to list must be the folder the argument was found to be, so a
// folder, or the link naming it, replaced between the stat of the argument
// and the first open, to one with another inode, is refused (fail
// closed, AGENTS.md rule 5; the shadow-replay manual, "Running it").
func TestAFolderReplacedBetweenItsArgumentStatAndItsOpenIsRefused(t *testing.T) {
	root := t.TempDir()
	listed, other := filepath.Join(root, "listed"), filepath.Join(root, "other")
	writeListed(t, listed, "a.log")
	writeListed(t, other, "a.log")
	link := filepath.Join(root, "logs")
	if err := os.Symlink(listed, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	named, err := os.Stat(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	before := descriptorBaseline(t)
	folder, entries, err := listShadowFolder(link, named)
	if folder != nil {
		_ = folder.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "replaced since it was named") {
		t.Fatalf("listShadowFolder = %d entries, %v; want the folder refused as replaced since it was named", len(entries), err)
	}
	after, err := openDescriptors()
	if err != nil {
		t.Fatalf("counting open descriptors after the listing: %v", err)
	}
	if leaked := after - before; leaked > 0 {
		t.Fatalf("%d descriptor(s) left open by a refused listing", leaked)
	}
}

// TestAFolderVisitRefusesAFolderReplacedSinceItsArgumentWasStated: the
// folder visit lists the folder against the stat taken of its argument, not
// a fresh look-up, so a folder whose link was re-pointed after that stat is
// reported as a failure with the refusal and none of its logs is visited
// (fail closed, AGENTS.md rule 5; the shadow-replay manual, "Running it").
func TestAFolderVisitRefusesAFolderReplacedSinceItsArgumentWasStated(t *testing.T) {
	root := t.TempDir()
	listed, other := filepath.Join(root, "listed"), filepath.Join(root, "other")
	writeListed(t, listed, "a.log")
	writeListed(t, other, "a.log")
	link := filepath.Join(root, "logs")
	if err := os.Symlink(listed, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	named, err := os.Stat(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	var visited []string
	failures := visitShadowFolder(link, named, func(log shadowListedLog) { visited = append(visited, log.path) })
	if len(visited) > 0 {
		t.Fatalf("visited %v from a folder replaced since it was named; want none", visited)
	}
	const want = "the folder cannot be read: the folder was replaced since it was named; copy the logs again into a folder nothing else changes, name that folder itself, and re-run"
	if len(failures) != 1 || failures[0].Name != link || failures[0].Failure != want {
		t.Fatalf("failures = %+v; want one failure for %s: %q", failures, link, want)
	}
}
