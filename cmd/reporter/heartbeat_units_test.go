package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The heartbeat reads the unit-failure record once more just before the ping
// (alerts-and-dashboard.md, "The unit record at the ping").

const pingUnit = "ti-adapter-boost.service"

const (
	reasonBusyAll    = "the unit-failure lock was busy at all 10 tries"
	reasonGone       = "the unit-failure record went missing during the firing"
	reasonReplaced   = "the unit-failure lock was replaced"
	reasonLockFault  = "the unit-failure lock could not be taken"
	reasonUnreadable = "the unit-failure record cannot be read"
	reasonOversize   = "the unit-failure record is larger than the ping's 64 KiB read limit"
	reasonOpen       = "a trading unit sampled healthy has an open failure in the unit-failure record"
)

type unitPingFiring struct {
	dir       string
	systemd   standInSystemd
	at        time.Time
	units     string
	heartbeat string // the heartbeat URL; the stand-in endpoint's by default
	env       map[string]string
	extra     []string // more reporter flags; a later -systemctl wins
}

func newUnitPingFiring(t *testing.T) *unitPingFiring {
	t.Helper()
	return &unitPingFiring{dir: t.TempDir(), systemd: newStandInSystemd(t), at: t0.Add(time.Hour), units: pingUnit}
}

func (f *unitPingFiring) unitPath() string { return filepath.Join(f.dir, "unit-failures.json") }

// hook runs the real OnFailure hook for unit at the given time.
func (f *unitPingFiring) hook(t *testing.T, serverURL, unit string, at time.Time) {
	t.Helper()
	get := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": serverURL})
	if err := notifyUnitFailed([]string{"-state", f.unitPath(), "-channel", "ntfy", "-journalctl", f.systemd.journalctl(), "-systemctl", f.systemd.systemctl(), unit}, get, func() time.Time { return at }, io.Discard, &http.Client{}); err != nil {
		t.Fatalf("hook: %v", err)
	}
}

// fire runs one reporter firing and returns its error, its output and the
// stand-in endpoint.
func (f *unitPingFiring) fire(t *testing.T) (*standInEndpoint, string, error) {
	t.Helper()
	e, firing := f.prepare(t)
	out, err := firing()
	return e, out, err
}

// prepare builds one reporter firing on the test goroutine and returns the
// stand-in endpoint and the firing, which uses no t and so may run on
// another goroutine.
func (f *unitPingFiring) prepare(t *testing.T) (endpoint *standInEndpoint, firing func() (string, error)) {
	t.Helper()
	e, server := newStandInEndpoint(t)
	heartbeat := f.heartbeat
	if heartbeat == "" {
		heartbeat = server.URL + heartbeatPath
	}
	environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": heartbeat}
	for k, v := range f.env {
		environment[k] = v
	}
	args := []string{"-journal", writeJournal(t, f.dir), "-state", filepath.Join(f.dir, "s.json"), "-channel", "ntfy", "-systemctl", f.systemd.systemctl(), "-journalctl", f.systemd.journalctl()}
	if f.units != "" {
		args = append(args, "-units", f.units)
	}
	args = append(args, f.extra...)
	args = withPassingClock(t, args)
	at, client := f.at, server.Client()
	return e, func() (string, error) {
		var out bytes.Buffer
		err := run(args, env(environment), func() time.Time { return at }, &out, client)
		return out.String(), err
	}
}

// beforePing runs fn once, at the clock gate's attempt at its lock: after
// every unit-lock user of the firing and just before the unit record is read
// for the ping.
func beforePing(t *testing.T, fn func()) {
	t.Helper()
	once := false
	old := clockLockAttempt
	clockLockAttempt = func() {
		if !once {
			once = true
			fn()
		}
	}
	t.Cleanup(func() { clockLockAttempt = old })
}

func withheldLine(reason string) string {
	return "reporter: heartbeat withheld: " + reason + " (the next firing tries again)\n"
}

func wantUnitWithheld(t *testing.T, e *standInEndpoint, out string, err error, reason string) {
	t.Helper()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if e.count("ping") != 0 {
		t.Errorf("pings = %d, want 0 (events %v)", e.count("ping"), e.events)
	}
	if !strings.Contains(out, withheldLine(reason)) {
		t.Errorf("output %q lacks the line %q", out, withheldLine(reason))
	}
}

func wantUnitPinged(t *testing.T, e *standInEndpoint, out string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if e.count("ping") != 1 {
		t.Errorf("pings = %d, want 1 (events %v)", e.count("ping"), e.events)
	}
	if strings.Contains(out, "heartbeat withheld") {
		t.Errorf("output %q withheld the ping", out)
	}
}

func readRecord(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return raw
}

func openEpisode(t *testing.T, path, unit string) bool {
	t.Helper()
	seen, sent, repeats, baselines, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	return episodeOpen(&unitState{path: path, seen: seen, sent: sent, repeats: repeats, baselines: baselines}, unit)
}

// A hook incident recorded mid-firing, after the unit step, on a unit
// sampled healthy withholds the ping, and the ping's check leaves the record
// as the hook wrote it.
func TestUnitIncidentMidFiringWithholdsThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	_, hookServer := newStandInEndpoint(t)
	var before []byte
	beforePing(t, func() {
		f.systemd.fail(pingUnit)
		f.hook(t, hookServer.URL, pingUnit, f.at.Add(time.Second))
		before = readRecord(t, f.unitPath())
	})
	e, out, err := f.fire(t)
	wantUnitWithheld(t, e, out, err, reasonOpen)
	if !openEpisode(t, f.unitPath(), pingUnit) {
		t.Error("the hook's episode is not open after the firing")
	}
	if after := readRecord(t, f.unitPath()); !bytes.Equal(before, after) {
		t.Error("the record changed between the hook and the end of the firing")
	}
}

// An incident recorded before the unit step but not older than the sample is
// kept by the unit step and withholds the ping. The record is
// prepared before the firing.
func TestUnitIncidentKeptByTheUnitStepWithholdsThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	_, hookServer := newStandInEndpoint(t)
	f.systemd.fail(pingUnit)
	f.hook(t, hookServer.URL, pingUnit, f.at.Add(time.Second))
	f.systemd.fail()
	e, out, err := f.fire(t)
	wantUnitWithheld(t, e, out, err, reasonOpen)
	if !openEpisode(t, f.unitPath(), pingUnit) {
		t.Error("the kept episode is not open after the firing")
	}
}

// pingRetry records the retry's pauses and tries, and runs during(i) at the
// i'th try and pause(k) at the k'th pause.
type pingRetry struct {
	pauses []time.Duration
	tries  int
}

func recordPingRetry(t *testing.T, during func(i int), pause func(k int)) *pingRetry {
	t.Helper()
	r := &pingRetry{}
	oldTry, oldSleep := unitPingTry, unitPingSleep
	unitPingTry = func(i int) {
		r.tries++
		if during != nil {
			during(i)
		}
	}
	unitPingSleep = func(d time.Duration) {
		r.pauses = append(r.pauses, d)
		if pause != nil {
			pause(len(r.pauses))
		}
	}
	t.Cleanup(func() { unitPingTry, unitPingSleep = oldTry, oldSleep })
	return r
}

// holdUnitLock takes the unit-failure lock from another descriptor and
// returns its release.
func holdUnitLock(t *testing.T, path string) func() {
	t.Helper()
	holder, err := os.OpenFile(path+".lock", os.O_RDWR, 0o600)
	if err != nil {
		t.Errorf("open: %v", err)
		return func() {}
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Errorf("hold: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	return func() { _ = holder.Close() }
}

func wantPauses(t *testing.T, r *pingRetry, pauses, tries int) {
	t.Helper()
	if r.tries != tries {
		t.Errorf("tries = %d, want %d", r.tries, tries)
	}
	if len(r.pauses) != pauses {
		t.Errorf("pauses = %v, want %d", r.pauses, pauses)
	}
	for _, d := range r.pauses {
		if d != 500*time.Millisecond {
			t.Errorf("pause = %v, want 500ms", d)
		}
	}
}

// A lock busy at every one of the 10 tries withholds the ping, with 9
// pauses between them. The holder keeps the lock until the test ends.
func TestUnitLockBusyAtEveryTryWithholdsThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	r := recordPingRetry(t, func(i int) {
		if i == 1 {
			holdUnitLock(t, f.unitPath())
		}
	}, nil)
	e, out, err := f.fire(t)
	wantUnitWithheld(t, e, out, err, reasonBusyAll)
	wantPauses(t, r, 9, 10)
}

// A lock busy for k tries and then free pings, after k pauses.
func TestUnitLockBusyThenFreePings(t *testing.T) {
	for _, k := range []int{1, 5, 9} {
		t.Run(strconv.Itoa(k), func(t *testing.T) {
			f := newUnitPingFiring(t)
			release := func() {}
			r := recordPingRetry(t, func(i int) {
				if i == 1 {
					release = holdUnitLock(t, f.unitPath())
				}
			}, func(n int) {
				if n == k {
					release()
				}
			})
			e, out, err := f.fire(t)
			wantUnitPinged(t, e, out, err)
			wantPauses(t, r, k, k+1)
		})
	}
}

// A real failure hook that runs inside a pause takes the lock, records its
// episode and pages; the next try reads the episode and withholds the ping.
func TestUnitHookDuringPausePagesAndWithholds(t *testing.T) {
	f := newUnitPingFiring(t)
	hookEndpoint, hookServer := newStandInEndpoint(t)
	release := func() {}
	recordPingRetry(t, func(i int) {
		if i == 1 {
			release = holdUnitLock(t, f.unitPath())
		}
	}, func(n int) {
		if n != 1 {
			return
		}
		release()
		probe, err := os.OpenFile(f.unitPath()+".lock", os.O_RDWR, 0o600)
		if err != nil {
			t.Errorf("open: %v", err)
			return
		}
		if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Errorf("the ping held the lock during a pause: %v", err)
		}
		_ = probe.Close()
		f.systemd.fail(pingUnit)
		f.hook(t, hookServer.URL, pingUnit, f.at.Add(time.Minute))
	})
	e, out, err := f.fire(t)
	wantUnitWithheld(t, e, out, err, reasonOpen)
	if n := hookEndpoint.count("ntfy"); n != 1 {
		t.Errorf("hook deliveries = %d, want 1 (events %v)", n, hookEndpoint.events)
	}
	if !openEpisode(t, f.unitPath(), pingUnit) {
		t.Error("the hook's page was not recorded")
	}
}

// A real failure hook that meets the ping's one hold past its own lock
// deadline still pages, unrecorded, and the firing then pings.
func TestUnitHookMeetingTheHoldStillPages(t *testing.T) {
	f := newUnitPingFiring(t)
	hookEndpoint, hookServer := newStandInEndpoint(t)
	before := readRecord(t, f.unitPath())
	oldWait := unitLockWait
	unitLockWait = time.Nanosecond
	t.Cleanup(func() { unitLockWait = oldWait })
	old := unitPingLockHeld
	var hookErr error
	unitPingLockHeld = func() {
		f.systemd.fail(pingUnit)
		get := env(map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": hookServer.URL})
		at := f.at.Add(time.Minute)
		hookErr = notifyUnitFailed([]string{"-state", f.unitPath(), "-channel", "ntfy", "-journalctl", f.systemd.journalctl(), "-systemctl", f.systemd.systemctl(), pingUnit}, get, func() time.Time { return at }, io.Discard, &http.Client{})
	}
	t.Cleanup(func() { unitPingLockHeld = old })
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
	// The hook reports that its page went unrecorded.
	if hookErr == nil {
		t.Error("the hook recorded its page under the ping's hold")
	}
	if n := hookEndpoint.count("ntfy"); n != 1 {
		t.Errorf("hook deliveries = %d, want 1 (events %v)", n, hookEndpoint.events)
	}
	if after := readRecord(t, f.unitPath()); !bytes.Equal(after, before) {
		t.Errorf("the record changed under the ping's hold: %s, was %s", after, before)
	}
}

// When the ping's next try wins a third holder's release ahead of a waiting
// hook, it pings on a record without the hook's episode; the hook then
// records and pages once. A known limit (alerts-and-dashboard.md, "The unit
// record at the ping"), pinned here, not closed.
func TestUnitHookAfterTheReleasePagesOnce(t *testing.T) {
	f := newUnitPingFiring(t)
	release := func() {}
	r := recordPingRetry(t, func(i int) {
		if i == 1 {
			release = holdUnitLock(t, f.unitPath())
		}
	}, func(n int) {
		if n == 1 {
			release()
		}
	})
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
	wantPauses(t, r, 1, 2)
	hookEndpoint, hookServer := newStandInEndpoint(t)
	f.systemd.fail(pingUnit)
	f.hook(t, hookServer.URL, pingUnit, f.at.Add(time.Minute))
	if n := hookEndpoint.count("ntfy"); n != 1 {
		t.Errorf("hook deliveries = %d, want 1 (events %v)", n, hookEndpoint.events)
	}
	if !openEpisode(t, f.unitPath(), pingUnit) {
		t.Error("the hook's page was not recorded")
	}
}

// The lock is not held across the ping's request.
func TestUnitLockIsFreeAtThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	lockFree := make(chan error, 1)
	// The probe takes the unit-failure lock (its path less ".lock").
	f.heartbeat = newLockProbeServer(t, f.unitPath(), lockFree) + heartbeatPath
	held := false
	old := unitPingLockHeld
	unitPingLockHeld = func() {
		held = true
		other, err := os.OpenFile(f.unitPath()+".lock", os.O_RDWR, 0o600)
		if err != nil {
			t.Errorf("open: %v", err)
			return
		}
		defer func() { _ = other.Close() }()
		if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("a second try during the hold = %v, want EWOULDBLOCK", err)
		}
	}
	t.Cleanup(func() { unitPingLockHeld = old })
	r := recordPingRetry(t, nil, nil)
	_, out, err := f.fire(t)
	if err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Fatal("the unit lock was never held for the ping")
	}
	wantPauses(t, r, 0, 1)
	select {
	case err := <-lockFree:
		if err != nil {
			t.Errorf("the unit lock was held at the ping: %v", err)
		}
	default:
		t.Fatalf("no ping (output %q)", out)
	}
	// A hook after the firing takes the lock and records its page.
	_, hookServer := newStandInEndpoint(t)
	f.systemd.fail(pingUnit)
	f.hook(t, hookServer.URL, pingUnit, f.at.Add(time.Minute))
	if !openEpisode(t, f.unitPath(), pingUnit) {
		t.Error("the hook's page was not recorded")
	}
}

// A lock file removed and made again after the open is not the lock the
// other takers use, and withholds the ping.
func TestUnitLockReplacedWithholdsThePing(t *testing.T) {
	f := newUnitPingFiring(t)
	old := unitPingTry
	unitPingTry = func(int) {
		_ = os.Remove(f.unitPath() + ".lock")
		if err := os.WriteFile(f.unitPath()+".lock", nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { unitPingTry = old })
	heldCalled := false
	oldHeld := unitPingLockHeld
	unitPingLockHeld = func() { heldCalled = true }
	t.Cleanup(func() { unitPingLockHeld = oldHeld })
	e, out, err := f.fire(t)
	wantUnitWithheld(t, e, out, err, reasonReplaced)
	if heldCalled {
		t.Error("the record step ran under a replaced lock")
	}
	// The lock removed and made again during a pause: let go first, the
	// next try takes the old inode and finds it replaced; kept, every try
	// is busy. Either way the record is not opened.
	for name, c := range map[string]struct {
		keep   bool
		reason string
		tries  int
	}{
		"replaced-in-pause-released": {false, reasonReplaced, 2},
		"replaced-in-pause-held":     {true, reasonBusyAll, 10},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnitPingFiring(t)
			release := func() {}
			r := recordPingRetry(t, func(i int) {
				if i == 1 {
					release = holdUnitLock(t, f.unitPath())
				}
			}, func(n int) {
				if n != 1 {
					return
				}
				if !c.keep {
					release()
				}
				_ = os.Remove(f.unitPath() + ".lock")
				if err := os.WriteFile(f.unitPath()+".lock", nil, 0o600); err != nil {
					t.Error(err)
				}
			})
			heldCalled := false
			oldHeld := unitPingLockHeld
			unitPingLockHeld = func() { heldCalled = true }
			t.Cleanup(func() { unitPingLockHeld = oldHeld })
			e, out, err := f.fire(t)
			wantUnitWithheld(t, e, out, err, c.reason)
			if r.tries != c.tries {
				t.Errorf("tries = %d, want %d", r.tries, c.tries)
			}
			if heldCalled {
				t.Error("the record step ran under a replaced lock")
			}
		})
	}
}

// A lock that cannot be opened or taken withholds the ping; a missing lock
// file is not made.
func TestUnitLockFaultWithholdsThePing(t *testing.T) {
	for name, fault := range map[string]func(string){
		"directory": func(lock string) { _ = os.Remove(lock); _ = os.Mkdir(lock, 0o700) },
		"missing":   func(lock string) { _ = os.Remove(lock) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnitPingFiring(t)
			beforePing(t, func() { fault(f.unitPath() + ".lock") })
			r := recordPingRetry(t, nil, nil)
			e, out, err := f.fire(t)
			wantUnitWithheld(t, e, out, err, reasonLockFault)
			wantPauses(t, r, 0, 0)
		})
	}
}

// padRecord pads the unit-failure record with trailing spaces, which decode
// as the same record, to exactly size bytes.
func padRecord(p string, size int) {
	raw, _ := os.ReadFile(p)
	if len(raw) < size {
		raw = append(raw, bytes.Repeat([]byte(" "), size-len(raw))...)
	}
	_ = os.WriteFile(p, raw, 0o600)
}

// A record that cannot be read withholds the ping, and a FIFO in its place
// never holds the firing. A record past the 64 KiB read limit is
// refused with a reason that names the limit.
func TestUnitRecordFaultWithholdsThePing(t *testing.T) {
	for name, c := range map[string]struct {
		fault  func(string)
		reason string
	}{
		"fifo":      {func(p string) { _ = os.Remove(p); _ = syscall.Mkfifo(p, 0o600) }, reasonUnreadable},
		"directory": {func(p string) { _ = os.Remove(p); _ = os.Mkdir(p, 0o700) }, reasonUnreadable},
		"invalid":   {func(p string) { _ = os.WriteFile(p, []byte("{not json"), 0o600) }, reasonUnreadable},
		"oversize":  {func(p string) { padRecord(p, 64<<10+1) }, reasonOversize},
		"dangling-link": {func(p string) {
			_ = os.Remove(p)
			_ = os.Symlink(p+".nowhere", p)
		}, reasonUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnitPingFiring(t)
			beforePing(t, func() {
				// A record always exists for the oversize case.
				if _, err := os.Stat(f.unitPath()); err != nil {
					_ = os.WriteFile(f.unitPath(), []byte(`{"keys":[]}`), 0o600)
				}
				c.fault(f.unitPath())
			})
			retry := recordPingRetry(t, nil, nil)
			// The firing uses no t, so it alone runs on the other goroutine.
			e, firing := f.prepare(t)
			type result struct {
				out string
				err error
			}
			done := make(chan result, 1)
			go func() {
				out, err := firing()
				done <- result{out, err}
			}()
			select {
			case r := <-done:
				wantUnitWithheld(t, e, r.out, r.err, c.reason)
				wantPauses(t, retry, 0, 1)
			case <-time.After(5 * time.Second):
				t.Fatal("the firing hung on the record")
			}
		})
	}
}

// Guard: a record of exactly the 64 KiB read limit, which the unit step
// accepts, is read and the ping goes.
func TestUnitRecordAtTheReadLimitPings(t *testing.T) {
	f := newUnitPingFiring(t)
	beforePing(t, func() {
		if _, err := os.Stat(f.unitPath()); err != nil {
			_ = os.WriteFile(f.unitPath(), []byte(`{"keys":[]}`), 0o600)
		}
		padRecord(f.unitPath(), 64<<10)
	})
	r := recordPingRetry(t, nil, nil)
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
	wantPauses(t, r, 0, 1)
	if info, statErr := os.Stat(f.unitPath()); statErr != nil || info.Size() != 64<<10 {
		t.Errorf("record = %v, %v; want exactly 64 KiB", info, statErr)
	}
}

// A record present at the unit step and missing at the ping withholds it
// (alerts-and-dashboard.md, "The unit record at the ping").
func TestUnitRecordGoneSinceTheUnitStepWithholds(t *testing.T) {
	t.Run("before-ping", func(t *testing.T) {
		f := newUnitPingFiring(t)
		if err := os.WriteFile(f.unitPath(), []byte(`{"keys":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		beforePing(t, func() { _ = os.Remove(f.unitPath()) })
		e, out, err := f.fire(t)
		wantUnitWithheld(t, e, out, err, reasonGone)
	})
	// Removed inside the unit step: a resolve-only unit sampled healthy with
	// nothing on file is asked again under the record's lock, and the
	// stand-in systemctl removes the record at that call.
	t.Run("inside-unit-step", func(t *testing.T) {
		f := newUnitPingFiring(t)
		const resolve = "ti-data.service"
		if err := os.WriteFile(f.unitPath(), []byte(`{"keys":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		count := filepath.Join(f.dir, "resolve-calls")
		wrapper := filepath.Join(f.dir, "systemctl")
		// The call that asks the resolve-only unit alone is the step's.
		script := "#!/bin/sh\ncase \" $* \" in *\" " + pingUnit + " \"*) ;; *\" " + resolve + " \") echo x >>" + count +
			"; rm -f " + f.unitPath() + " ;; esac\nexec " + f.systemd.systemctl() + " \"$@\"\n"
		if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		f.extra = []string{"-resolve-units", resolve, "-systemctl", wrapper}
		gone := false
		beforePing(t, func() { _, err := os.Lstat(f.unitPath()); gone = errors.Is(err, os.ErrNotExist) })
		e, out, err := f.fire(t)
		if raw, _ := os.ReadFile(count); strings.Count(string(raw), "x") != 1 {
			t.Fatalf("the resolve-only unit was asked alone %d times, want 1", strings.Count(string(raw), "x"))
		}
		if !gone {
			t.Fatal("the record was there after the unit step")
		}
		wantUnitWithheld(t, e, out, err, reasonGone)
	})
	// Written by the unit step itself: no record before the firing, a unit
	// sampled failed inside a maintenance window is recorded as held rather
	// than stopping the ping, and the record is removed before the ping. Only
	// the look just after the unit step sees it.
	t.Run("written-by-unit-step", func(t *testing.T) {
		f := newUnitPingFiring(t)
		f.systemd.fail(pingUnit)
		openWindow(t, f.dir, f.at, f.at.Add(10*time.Minute))
		if _, err := os.Lstat(f.unitPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a record before the firing: %v", err)
		}
		written := false
		beforePing(t, func() {
			_, err := os.Lstat(f.unitPath())
			written = err == nil
			_ = os.Remove(f.unitPath())
		})
		e, out, err := f.fire(t)
		if !written {
			t.Fatal("the unit step wrote no record; this test needs one")
		}
		wantUnitWithheld(t, e, out, err, reasonGone)
	})
}

// A record never written (a healthy host) reads as empty, and the ping goes.
func TestUnitRecordNeverWrittenPings(t *testing.T) {
	f := newUnitPingFiring(t)
	if _, err := os.Lstat(f.unitPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a record before the firing: %v", err)
	}
	gone := false
	beforePing(t, func() { _, err := os.Lstat(f.unitPath()); gone = errors.Is(err, os.ErrNotExist) })
	e, out, err := f.fire(t)
	if !gone {
		t.Fatal("the firing wrote a record; this test needs none")
	}
	wantUnitPinged(t, e, out, err)
}

// A healthy trading unit whose only record is an episode that is over still
// pings.
func TestUnitOverEpisodeStillPings(t *testing.T) {
	f := newUnitPingFiring(t)
	_, hookServer := newStandInEndpoint(t)
	f.systemd.fail(pingUnit)
	f.hook(t, hookServer.URL, pingUnit, f.at.Add(-time.Hour))
	f.systemd.fail()
	if _, _, err := f.fire(t); err != nil {
		t.Fatal(err)
	}
	if openEpisode(t, f.unitPath(), pingUnit) {
		t.Fatal("the episode is still open after a healthy firing")
	}
	f.at = f.at.Add(5 * time.Minute)
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
}

// An open episode of a unit not in -units is not this check's to judge, and
// the ping goes.
func TestUnitOpenEpisodeOutsideTheUnitsStillPings(t *testing.T) {
	f := newUnitPingFiring(t)
	_, hookServer := newStandInEndpoint(t)
	beforePing(t, func() {
		f.systemd.fail("ti-engine@ira.service")
		f.hook(t, hookServer.URL, "ti-engine@ira.service", f.at)
	})
	e, out, err := f.fire(t)
	wantUnitPinged(t, e, out, err)
	if !openEpisode(t, f.unitPath(), "ti-engine@ira.service") {
		t.Error("the other unit's episode was not recorded")
	}
}

// With the heartbeat off, no URL or no -units, the check is not reached and
// makes no lock.
func TestUnitCheckNotReachedMakesNoLock(t *testing.T) {
	for name, set := range map[string]func(*unitPingFiring){
		"off":      func(f *unitPingFiring) { f.env = map[string]string{"TI_HEARTBEAT": "off"} },
		"no url":   func(f *unitPingFiring) { f.env = map[string]string{"TI_HEARTBEAT_URL": ""} },
		"no units": func(f *unitPingFiring) { f.units = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newUnitPingFiring(t)
			set(f)
			calls := 0
			old := unitPingTry
			unitPingTry = func(int) { calls++ }
			t.Cleanup(func() { unitPingTry = old })
			e, out, err := f.fire(t)
			if err != nil {
				t.Fatal(err)
			}
			if calls != 0 || strings.Contains(out, "unit-failure") {
				t.Errorf("the unit check ran: calls %d, output %q", calls, out)
			}
			if name != "no units" && e.count("ping") != 0 {
				t.Errorf("pings = %d, want 0", e.count("ping"))
			}
		})
	}
}
