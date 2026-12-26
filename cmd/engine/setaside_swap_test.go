package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// An IRA quarantine entry that is a regular file at its Lstat and is swapped
// before the open, for a named pipe or for a link to a log that is within
// the resumed one, is refused unread as not shown to be within it: the open
// never blocks on the pipe and never follows the link. A pipe that is opened
// and then swapped back to a regular log at its name is still refused as not
// a regular file, so the check is made on the handle, not again by name, and
// the entry checked is the entry read (docs/manual/restart.md, "A log set
// aside in quarantine"; fail closed, AGENTS.md).
func TestASetAsideEntrySwappedAfterItsLstatIsRefusedUnread(t *testing.T) {
	base := newSetAside(t, "momentum")
	fifo := func(t *testing.T, _ *swapSetAside, path string) {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Errorf("mkfifo: %v", err)
		}
	}
	cases := map[string]struct {
		swap    func(t *testing.T, s *swapSetAside, path string)
		restore func(t *testing.T, s *swapSetAside, path string) // after the open, if set
		cause   string
	}{
		"FIFO": {fifo, nil, "not a regular file, not read"},
		"FIFO swapped back to a regular log after the open": {fifo, func(t *testing.T, s *swapSetAside, path string) {
			s.crashed(t, s.groups, path)
		}, "not a regular file, not read"},
		"symbolic link to a log within the resumed one": {func(t *testing.T, s *swapSetAside, path string) {
			if err := os.Symlink(s.withinTarget, path); err != nil {
				t.Errorf("symlink: %v", err)
			}
		}, nil, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := &swapSetAside{setAside: &setAside{dir: t.TempDir(), stopped: base.stopped, full: base.full, groups: base.groups, strategy: base.strategy}}
			resumePath := filepath.Join(s.dir, "run-1.log")
			s.crashed(t, s.groups/2, resumePath)
			resumed := recoverFile(t, resumePath)
			// The link's target is a committed prefix of the resumed log,
			// outside the state directory: read through the link, it would
			// be within, and the resume would go on.
			s.withinTarget = filepath.Join(t.TempDir(), "within.log")
			s.crashed(t, s.groups/2-1, s.withinTarget)
			if class, cause := classifySetAside(s.withinTarget, resumed); class != setAsideWithin {
				t.Fatalf("the link's target reads as %v (%s), want within the resumed log", class, cause)
			}
			entry := s.quarantine(t, "run-2.log")
			s.crashed(t, s.groups, entry)

			s.armSwap(t, entry, c.swap, c.restore)
			var class setAsideClass
			var cause string
			boundedBy(t, entry, func() { class, cause = classifySetAside(entry, resumed) })
			if class != setAsideUnproven {
				t.Errorf("classifySetAside() = %v (%s), want setAsideUnproven", class, cause)
			}
			if c.cause != "" && cause != c.cause {
				t.Errorf("classifySetAside() cause = %q, want %q", cause, c.cause)
			}

			if err := os.Remove(entry); err != nil {
				t.Fatal(err)
			}
			s.crashed(t, s.groups, entry)
			s.armSwap(t, entry, c.swap, c.restore)
			opts := s.resume(t, modeDryRun)
			var msg string
			boundedBy(t, entry, func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := run(ctx, opts, io.Discard); err != nil {
					msg = err.Error()
				}
			})
			for _, w := range []string{unprovenText, entry, "no IRA resume goes on", c.cause} {
				if !strings.Contains(msg, w) {
					t.Errorf("run() = %q\nwant a refusal saying %q", msg, w)
				}
			}
			if strings.Contains(msg, continuedText) {
				t.Errorf("run() = %q\nwant it not to say %q", msg, continuedText)
			}
			for _, path := range []string{opts.logPath, opts.outPath} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Errorf("the refused resume left %s behind", path)
				}
			}
			if after := listing(t, s.dir); after != s.swapped {
				t.Errorf("the refused resume changed the state directory:\nafter the swap %s\nafter the run  %s", s.swapped, after)
			}
		})
	}
}

// swapSetAside is a setAside whose quarantine entry is swapped once, through
// beforeSetAsideOpen, after its Lstat, and optionally once more, through
// afterSetAsideOpen, after its open.
type swapSetAside struct {
	*setAside
	withinTarget string
	swapped      string // the state directory's listing just after the swap
}

// armSwap sets beforeSetAsideOpen to replace entry once with what swap
// makes and, when restore is set, afterSetAsideOpen to replace it once more
// with what restore makes, recording the state directory as it then is.
func (s *swapSetAside) armSwap(t *testing.T, entry string, swap, restore func(t *testing.T, s *swapSetAside, path string)) {
	t.Helper()
	hook, after := beforeSetAsideOpen, afterSetAsideOpen
	t.Cleanup(func() { beforeSetAsideOpen, afterSetAsideOpen = hook, after })
	done, restored := false, restore == nil
	afterSetAsideOpen = func(path string) {
		if restored || !done || path != entry {
			return
		}
		restored = true
		if err := os.Remove(path); err != nil {
			t.Errorf("remove the opened entry: %v", err)
			return
		}
		restore(t, s, path)
		s.swapped = listing(t, s.dir)
	}
	beforeSetAsideOpen = func(path string) {
		if done || path != entry {
			return
		}
		done = true
		if err := os.Remove(path); err != nil {
			t.Errorf("remove the checked entry: %v", err)
			return
		}
		swap(t, s, path)
		s.swapped = listing(t, s.dir)
	}
}

// boundedBy runs read and fails the test if it does not return within ten
// seconds, a sign the open blocked on a pipe at entry; it then opens the
// pipe for writing, so the blocked reader sees end of file and returns.
func boundedBy(t *testing.T, entry string, read func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		read()
	}()
	select {
	case <-done:
		return
	case <-time.After(10 * time.Second):
	}
	if w, err := os.OpenFile(entry, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_ = w.Close()
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	t.Fatalf("the read of %s blocked", entry)
}
