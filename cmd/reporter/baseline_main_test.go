package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// durableSync is the reporter's real flush to disk, kept here because
// TestMain swaps it out.
var durableSync = syncFile

// TestMain puts the channel baseline before the fixtures so a fresh state
// file delivers the log's alerts. Zero would also request the standing
// after a clock step (server.md, "After a clock step"). Tests of the
// baseline itself restore it (withBaseline).
//
// It also runs every test's state writes without flushing them to disk: a
// test's temp directory need not survive a power cut, and on macOS each flush
// is a full-device sync that turns a test stepping a day in five-minute
// firings into minutes of waiting. The write's order (temp file, flush,
// rename, directory flush) is unchanged; the tests of the flush itself
// restore it (withDurableSync) or replace it with a failure.
//
// The hook's wait for a run's late journal lines (settleOwnLines) runs on a
// clock that only its own pauses move, so a hook test spends no real seconds
// in it; the tests of the wait replace that clock with their own
// (lateJournal).
func TestMain(m *testing.M) {
	channelBaseline = func(time.Time) time.Time { return time.Unix(0, 0).UTC() }
	syncFile = func(*os.File) error { return nil }
	var reasonClock struct {
		sync.Mutex
		at time.Time
	}
	unitReasonNow = func() time.Time { reasonClock.Lock(); defer reasonClock.Unlock(); return reasonClock.at }
	unitReasonSleep = func(d time.Duration) {
		reasonClock.Lock()
		defer reasonClock.Unlock()
		reasonClock.at = reasonClock.at.Add(d)
	}
	code := m.Run()
	if standIns.dir != "" {
		_ = os.RemoveAll(standIns.dir)
	}
	os.Exit(code)
}

// withDurableSync restores the reporter's real flush to disk for one test.
func withDurableSync(t *testing.T) {
	t.Helper()
	saved := syncFile
	syncFile = durableSync
	t.Cleanup(func() { syncFile = saved })
}

// withBaseline restores the reporter's real baseline for one test.
func withBaseline(t *testing.T) {
	t.Helper()
	saved := channelBaseline
	channelBaseline = func(start time.Time) time.Time { return start }
	t.Cleanup(func() { channelBaseline = saved })
}

// standIns holds one copy of each stand-in command's script for the whole
// run, by content. macOS checks every newly written executable on its first
// run, which costs tens of milliseconds; a test that writes its own copy pays
// that at every test, a link to the shared copy pays it once.
var standIns struct {
	sync.Mutex
	dir   string
	paths map[string]string
}

// linkStandIn puts the stand-in command name in dir as a link to the shared
// copy of script. The script finds dir from the path it was run by (${0%/*}),
// never from its own location.
func linkStandIn(t *testing.T, dir, name, script string) {
	t.Helper()
	standIns.Lock()
	defer standIns.Unlock()
	sum := sha256.Sum256([]byte(script))
	key := hex.EncodeToString(sum[:])
	shared, ok := standIns.paths[key]
	if !ok {
		if standIns.dir == "" {
			d, err := os.MkdirTemp("", "reporter-stand-ins-")
			if err != nil {
				t.Fatal(err)
			}
			standIns.dir, standIns.paths = d, map[string]string{}
		}
		shared = filepath.Join(standIns.dir, key)
		if err := os.WriteFile(shared, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		standIns.paths[key] = shared
	}
	if err := os.Symlink(shared, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}
