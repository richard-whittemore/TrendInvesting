package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The clock gate at the ping: the outside heartbeat goes only on a fresh,
// passing, well-formed host clock record read under the host clock lock
// (ADR 0019, "Alerting"; docs/manual/alerts-and-dashboard.md, "The outside
// heartbeat"). Synthetic records only.

// cleanClock is a host clock record as the deployed writer emits it.
func cleanClock(at time.Time, passed bool, failures int) string {
	return fmt.Sprintf(`{"keys":[],"last":{"At":%q,"Passed":%t,"Output":"clock: ok, skew 1s against https://ref.test, within 2s\n"},"consecutive_failures":%d}`,
		at.Format(time.RFC3339Nano), passed, failures)
}

func writeClock(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// holdClockLock takes the host clock lock as a sibling reporter would and
// returns its release.
func holdClockLock(t *testing.T, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			_ = f.Close()
		}
	}
	t.Cleanup(release)
	return release
}

// onBusy replaces the gate's busy hook for one test: the hook runs after each
// busy attempt, so a holder acts only once the gate was observed waiting.
func onBusy(t *testing.T, hook func()) {
	t.Helper()
	old := clockLockBusy
	clockLockBusy = hook
	t.Cleanup(func() { clockLockBusy = old })
}

func shortLockWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := clockLockWait
	clockLockWait = d
	t.Cleanup(func() { clockLockWait = old })
}

// gatedRun is one heartbeat firing with the clock check and its state named.
func gatedRun(t *testing.T, check, clockPath string, at time.Time, out *bytes.Buffer) (*standInEndpoint, error) {
	t.Helper()
	e, server := newStandInEndpoint(t)
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-clock-state", clockPath}
	if check != "" {
		args = append(args, "-clock-check", check)
	}
	environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath}
	err := run(args, env(environment), func() time.Time { return at }, out, server.Client())
	return e, err
}

func withheldLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "heartbeat withheld") {
			lines = append(lines, l)
		}
	}
	return lines
}

func wantWithheld(t *testing.T, e *standInEndpoint, err error, out, reason string) {
	t.Helper()
	if err != nil {
		t.Fatalf("a withheld ping never fails the firing: %v", err)
	}
	if n := e.count("ping"); n != 0 {
		t.Fatalf("pings = %d, want 0", n)
	}
	lines := withheldLines(out)
	want := "reporter: heartbeat withheld: " + reason + " (the next firing tries again)"
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("withheld lines = %q, want exactly %q", lines, want)
	}
}

func wantPinged(t *testing.T, e *standInEndpoint, err error, out string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if n := e.count("ping"); n != 1 {
		t.Fatalf("pings = %d, want 1: %s", n, out)
	}
	if lines := withheldLines(out); len(lines) != 0 {
		t.Fatalf("unexpected withheld lines %q", lines)
	}
}

var gateAt = t0.Add(time.Hour)

// withPassingClock gives a heartbeat fixture a passing clock check, unless it
// names its own, so the clock gate at the ping finds fresh passing evidence
// and the fixture tests what it says it tests.
func withPassingClock(t *testing.T, args []string) []string {
	t.Helper()
	for _, a := range args {
		if a == "-clock-check" {
			return args
		}
	}
	return append(args, "-clock-check", newStandInCheck(t).path())
}

func TestHeartbeatWithheldWithoutClockCheck(t *testing.T) {
	var out bytes.Buffer
	e, err := gatedRun(t, "", filepath.Join(t.TempDir(), "host-clock.json"), gateAt, &out)
	wantWithheld(t, e, err, out.String(), "no clock check is configured")
}

func TestOwnFreshPassPings(t *testing.T) {
	check := newStandInCheck(t)
	var out bytes.Buffer
	e, err := gatedRun(t, check.path(), filepath.Join(t.TempDir(), "host-clock.json"), gateAt, &out)
	wantPinged(t, e, err, out.String())
	if check.runs() != 1 {
		t.Fatalf("check runs = %d, want 1", check.runs())
	}
}

func TestHeartbeatWithheldWhenClockLockBusyPastWait(t *testing.T) {
	shortLockWait(t, 200*time.Millisecond)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt.Add(-10*time.Second), true, 0))
	holdClockLock(t, path)
	signals := 0
	onBusy(t, func() { signals++ })
	check := newStandInCheck(t)
	var out bytes.Buffer
	start := time.Now()
	e, err := gatedRun(t, check.path(), path, gateAt, &out)
	elapsed := time.Since(start)
	wantWithheld(t, e, err, out.String(), "the host clock lock stayed busy past 200ms")
	if signals == 0 {
		t.Fatal("the gate never observed the lock busy")
	}
	if elapsed < 200*time.Millisecond || elapsed > 200*time.Millisecond+50*time.Millisecond+2*time.Second {
		t.Fatalf("elapsed %v, want at least the 200ms budget and not much more", elapsed)
	}
}

// A lock freed just as the budget runs out is not tried again: every attempt
// is recorded as it begins, the holder releases at the first busy attempt and
// the wait then runs past the budget, so the lock is free when the gate looks
// again and it still refuses without another attempt.
func TestClockLockReleasedAfterDeadlineIsRefused(t *testing.T) {
	shortLockWait(t, 120*time.Millisecond)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt.Add(-10*time.Second), true, 0))
	release := holdClockLock(t, path)
	var attempts []time.Time
	old := clockLockAttempt
	clockLockAttempt = func() { attempts = append(attempts, time.Now()) }
	t.Cleanup(func() { clockLockAttempt = old })
	released := false
	onBusy(t, func() {
		if released {
			return
		}
		released = true
		release()
		// The gate's deadline was set before its first attempt, so this is
		// past it whatever the scheduler did.
		time.Sleep(time.Until(attempts[0].Add(clockLockWait + 20*time.Millisecond)))
	})
	got := clockAtPing("/bin/true", path, func() time.Time { return gateAt })
	if got != "the host clock lock stayed busy past 120ms" {
		t.Fatalf("reason = %q, want the busy reason", got)
	}
	if !released {
		t.Fatal("the holder never released the lock")
	}
	if len(attempts) != 1 {
		t.Fatalf("attempts = %d, want only the busy one: none may begin after the budget", len(attempts))
	}
}

// A lock that comes free only after the budget is spent is not taken: the
// attempt itself succeeds past the deadline, and the gate still refuses it
// (alerts-and-dashboard.md, "The clock at the ping": a lock held past 50
// seconds withholds the ping).
func TestClockLockTakenAfterDeadlineIsRefused(t *testing.T) {
	shortLockWait(t, 100*time.Millisecond)
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt.Add(-10*time.Second), true, 0))
	deadline := time.Now().Add(clockLockWait)
	attempts := 0
	old := clockLockAttempt
	clockLockAttempt = func() {
		attempts++
		time.Sleep(time.Until(deadline) + 20*time.Millisecond)
	}
	t.Cleanup(func() { clockLockAttempt = old })
	got := clockAtPing("/bin/true", path, func() time.Time { return gateAt })
	if got != "the host clock lock stayed busy past 100ms" {
		t.Fatalf("reason = %q, want the busy reason for a lock taken late", got)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want the one attempt that succeeded late", attempts)
	}
}

func TestContendedFiringWaitsForSiblingThenPings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt.Add(-10*time.Minute), false, 3))
	release := holdClockLock(t, path)
	signals := 0
	onBusy(t, func() {
		signals++
		if signals == 1 {
			writeClock(t, path, cleanClock(gateAt.Add(-time.Second), true, 0))
			release()
		}
	})
	check := newStandInCheck(t)
	var out bytes.Buffer
	e, err := gatedRun(t, check.path(), path, gateAt, &out)
	wantPinged(t, e, err, out.String())
	if signals == 0 {
		t.Fatal("the gate never waited on the sibling")
	}
	if check.runs() != 0 {
		t.Fatalf("Boost's clock step took the busy path, so its check must not run: runs = %d", check.runs())
	}
}

func TestContendedFiringEndingInFailureWithholds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt.Add(-10*time.Minute), false, 3))
	release := holdClockLock(t, path)
	onBusy(t, func() {
		writeClock(t, path, cleanClock(gateAt.Add(-time.Second), false, 1))
		release()
	})
	check := newStandInCheck(t)
	var out bytes.Buffer
	e, err := gatedRun(t, check.path(), path, gateAt, &out)
	wantWithheld(t, e, err, out.String(), "the last clock check failed")
	if check.runs() != 0 {
		t.Fatalf("runs = %d, want 0", check.runs())
	}
}

// One transient busy attempt inside the budget is waited out, and the record
// then read decides.
func TestOneTransientBusyAttemptStillPings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt.Add(-time.Second), true, 0))
	release := holdClockLock(t, path)
	signals := 0
	onBusy(t, func() { signals++; release() })
	if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != "" {
		t.Fatalf("reason = %q, want a clean record", got)
	}
	if signals != 1 {
		t.Fatalf("busy attempts = %d, want 1", signals)
	}
}

func TestClockEvidenceAgeCrossesBoundDuringWait(t *testing.T) {
	for _, c := range []struct {
		name    string
		advance time.Duration
		want    string
	}{
		{"to exactly 150s is stale", time.Second, "the last clock check is stale"},
		{"to 149.999s is fresh", 999 * time.Millisecond, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "host-clock.json")
			writeClock(t, path, cleanClock(gateAt.Add(-149*time.Second), true, 0))
			release := holdClockLock(t, path)
			now := gateAt
			onBusy(t, func() { now = gateAt.Add(c.advance); release() })
			if got := clockAtPing("/bin/true", path, func() time.Time { return now }); got != c.want {
				t.Fatalf("reason = %q, want %q", got, c.want)
			}
		})
	}
	for _, c := range []struct {
		age  time.Duration
		want string
	}{
		{150 * time.Second, "the last clock check is stale"},
		{149999 * time.Millisecond, ""},
	} {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		writeClock(t, path, cleanClock(gateAt.Add(-c.age), true, 0))
		if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != c.want {
			t.Fatalf("age %v: reason = %q, want %q", c.age, got, c.want)
		}
	}
}

func TestClockEvidenceFutureDated(t *testing.T) {
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{gateAt.Add(time.Nanosecond), "the last clock check is dated in the future"},
		{gateAt, ""},
	} {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		writeClock(t, path, cleanClock(c.at, true, 0))
		if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != c.want {
			t.Fatalf("At %v: reason = %q, want %q", c.at, got, c.want)
		}
	}
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt, true, 0))
	release := holdClockLock(t, path)
	now := gateAt
	onBusy(t, func() { now = gateAt.Add(-time.Second); release() })
	if got := clockAtPing("/bin/true", path, func() time.Time { return now }); got != "the last clock check is dated in the future" {
		t.Fatalf("stepped back during the wait: reason = %q", got)
	}
}

func TestClockAtPingRefusesMalformedRecord(t *testing.T) {
	const bad = "the clock record is not one the reporter writes"
	at := gateAt.Add(-time.Second).Format(time.RFC3339Nano)
	last := fmt.Sprintf(`{"At":%q,"Passed":true,"Output":"ok"}`, at)
	for _, c := range []struct {
		name, content, want string
	}{
		{"empty", "", bad},
		{"invalid JSON", "{", bad},
		{"invalid UTF-8", "{\"keys\":[\"\xff\"],\"last\":" + last + ",\"consecutive_failures\":0}", bad},
		{"trailing data", `{"last":` + last + `,"consecutive_failures":0} {}`, bad},
		{"duplicate top-level", `{"last":` + last + `,"consecutive_failures":1,"consecutive_failures":0}`, bad},
		{"duplicate in last", fmt.Sprintf(`{"last":{"At":%q,"Passed":false,"Passed":true,"Output":"ok"},"consecutive_failures":0}`, at), bad},
		{"case-folded Last", `{"Last":` + last + `,"consecutive_failures":0}`, bad},
		{"case-folded passed", fmt.Sprintf(`{"last":{"At":%q,"Passed":false,"passed":true,"Output":"ok"},"consecutive_failures":0}`, at), bad},
		{"case-folded at", fmt.Sprintf(`{"last":{"at":%q,"Passed":true,"Output":"ok"},"consecutive_failures":0}`, at), bad},
		{"case-folded count", `{"last":` + last + `,"Consecutive_failures":0}`, bad},
		{"unknown top-level", `{"last":` + last + `,"consecutive_failures":0,"extra":1}`, bad},
		{"unknown in last", fmt.Sprintf(`{"last":{"At":%q,"Passed":true,"Output":"ok","x":1},"consecutive_failures":0}`, at), bad},
		{"null last", `{"last":null,"consecutive_failures":0}`, bad},
		{"null At", `{"last":{"At":null,"Passed":true,"Output":"ok"},"consecutive_failures":0}`, bad},
		{"null Passed", fmt.Sprintf(`{"last":{"At":%q,"Passed":null,"Output":"ok"},"consecutive_failures":0}`, at), bad},
		{"null Output", fmt.Sprintf(`{"last":{"At":%q,"Passed":true,"Output":null},"consecutive_failures":0}`, at), bad},
		{"null count", `{"last":` + last + `,"consecutive_failures":null}`, bad},
		{"null keys", `{"keys":null,"last":` + last + `,"consecutive_failures":0}`, bad},
		{"null sent", `{"sent":null,"last":` + last + `,"consecutive_failures":0}`, bad},
		{"null repeats", `{"repeats":null,"last":` + last + `,"consecutive_failures":0}`, bad},
		{"null baselines", `{"baselines":null,"last":` + last + `,"consecutive_failures":0}`, bad},
		{"last missing", `{"keys":[],"consecutive_failures":0}`, bad},
		{"At missing", `{"last":{"Passed":true,"Output":"ok"},"consecutive_failures":0}`, bad},
		{"Passed missing", fmt.Sprintf(`{"last":{"At":%q,"Output":"ok"},"consecutive_failures":0}`, at), bad},
		{"Output missing", fmt.Sprintf(`{"last":{"At":%q,"Passed":true},"consecutive_failures":0}`, at), bad},
		{"count missing", `{"last":` + last + `}`, bad},
		{"Passed a string", fmt.Sprintf(`{"last":{"At":%q,"Passed":"true","Output":"ok"},"consecutive_failures":0}`, at), bad},
		{"count fractional", `{"last":` + last + `,"consecutive_failures":0.5}`, bad},
		{"At not RFC 3339", `{"last":{"At":"yesterday","Passed":true,"Output":"ok"},"consecutive_failures":0}`, bad},
		{"failed", fmt.Sprintf(`{"last":{"At":%q,"Passed":false,"Output":"ok"},"consecutive_failures":0}`, at), "the last clock check failed"},
		{"counts failures", `{"last":` + last + `,"consecutive_failures":1}`, "the clock record counts failures"},
		{"negative count", `{"last":` + last + `,"consecutive_failures":-1}`, "the clock record counts failures"},
		{"zero time", `{"last":{"At":"0001-01-01T00:00:00Z","Passed":true,"Output":"ok"},"consecutive_failures":0}`, "the last clock check is stale"},
		// A null nested inside a delivery member is not interpreted: a
		// pinned residual (docs/manual/alerts-and-dashboard.md, "The clock at
		// the ping").
		{"nested null in keys pings", `{"keys":[null],"last":` + last + `,"consecutive_failures":0}`, ""},
		{"clean with delivery members", `{"keys":["k"],"sent":{"k":"2024-01-02T21:00:00Z"},"repeats":{"k":1},"last":` + last + `,"consecutive_failures":0}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "host-clock.json")
			writeClock(t, path, c.content)
			old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != c.want {
				t.Fatalf("reason = %q, want %q", got, c.want)
			}
			raw, err := os.ReadFile(path)
			if err != nil || string(raw) != c.content {
				t.Fatalf("the gate changed the record: %q %v", raw, err)
			}
			if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(old) {
				t.Fatalf("the gate touched the record: %v", err)
			}
		})
	}
	t.Run("absent", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != "no clock check is recorded" {
			t.Fatalf("reason = %q", got)
		}
	})
}

func TestClockAtPingRefusesNonRegularAndOversize(t *testing.T) {
	const unreadable = "the clock record cannot be read"
	check := func(t *testing.T, path string) {
		t.Helper()
		done := make(chan string, 1)
		go func() { done <- clockAtPing("/bin/true", path, func() time.Time { return gateAt }) }()
		select {
		case got := <-done:
			if got != unreadable {
				t.Fatalf("reason = %q, want %q", got, unreadable)
			}
		case <-time.After(time.Second):
			t.Fatal("the gate blocked on the record")
		}
		f, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatalf("the gate kept the lock: %v", err)
		}
	}
	t.Run("FIFO", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		check(t, path)
	})
	t.Run("directory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		check(t, path)
	})
	t.Run("an otherwise valid record past 64 KiB", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		keys := make([]string, 0, 8000)
		for i := 0; i < 8000; i++ {
			keys = append(keys, fmt.Sprintf("%q", fmt.Sprintf("key-%05d", i)))
		}
		at := gateAt.Add(-time.Second).Format(time.RFC3339Nano)
		writeClock(t, path, fmt.Sprintf(`{"keys":[%s],"last":{"At":%q,"Passed":true,"Output":"ok"},"consecutive_failures":0}`, strings.Join(keys, ","), at))
		check(t, path)
	})
}

func TestClockAtPingIOFailuresRefuse(t *testing.T) {
	t.Run("the lock cannot be opened", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		if err := os.Mkdir(path+".lock", 0o700); err != nil {
			t.Fatal(err)
		}
		if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != "the host clock lock could not be taken" {
			t.Fatalf("reason = %q", got)
		}
	})
	t.Run("the record cannot be opened", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode 000 file")
		}
		path := filepath.Join(t.TempDir(), "host-clock.json")
		writeClock(t, path, cleanClock(gateAt.Add(-time.Second), true, 0))
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != "the clock record cannot be read" {
			t.Fatalf("reason = %q", got)
		}
	})
}

func TestHeartbeatWithheldLogIsOneFixedLine(t *testing.T) {
	const sentinel = "SENTINEL-credential-7f3a"
	path := filepath.Join(t.TempDir(), "host-clock.json")
	check := newStandInCheck(t)
	// A failing check whose output carries newlines, the sentinel and a URL.
	check.fail("line one\n" + sentinel + "\nhttps://hc.test/ping/" + sentinel)
	var out bytes.Buffer
	e, err := gatedRun(t, check.path(), path, gateAt, &out)
	wantWithheld(t, e, err, out.String(), "the last clock check failed")
	if strings.Contains(out.String(), sentinel) || strings.Contains(out.String(), heartbeatPath) {
		t.Fatalf("the output leaked: %s", out.String())
	}
	// A fresh record the gate refuses, an unknown member named by the
	// sentinel, whose Output carries it too.
	check.pass()
	writeClock(t, path, `{"keys":[],"last":{"At":"`+gateAt.Add(-time.Second).Format(time.RFC3339Nano)+`","Passed":true,"Output":"`+sentinel+`\nhttps://hc.test"},"consecutive_failures":0,"`+sentinel+`":1}`)
	out.Reset()
	e, err = gatedRun(t, check.path(), path, gateAt, &out)
	wantWithheld(t, e, err, out.String(), "the clock record is not one the reporter writes")
	if strings.Contains(out.String(), sentinel) || strings.Contains(out.String(), path) {
		t.Fatalf("the output leaked: %s", out.String())
	}
}

func TestClockLockNotHeldAcrossPost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-clock.json")
	check := newStandInCheck(t)
	lockFree := make(chan error, 1)
	server := newLockProbeServer(t, path, lockFree)
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-clock-state", path, "-clock-check", check.path()}
	environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server, "TI_HEARTBEAT_URL": server + heartbeatPath}
	if err := run(args, env(environment), func() time.Time { return gateAt }, &bytes.Buffer{}, http.DefaultClient); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-lockFree:
		if err != nil {
			t.Fatalf("the clock lock was held during the POST: %v", err)
		}
	default:
		t.Fatal("no ping reached the endpoint")
	}
}

func TestHeartbeatOffAndNoURLNeverConsultClock(t *testing.T) {
	calls := 0
	var out bytes.Buffer
	if heartbeatClockGate(env(nil), &out, func() string { calls++; return "" }) {
		t.Fatal("no URL must never ping")
	}
	if calls != 0 || out.Len() != 0 {
		t.Fatalf("evidence calls = %d, output %q", calls, out.String())
	}
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt.Add(-time.Second), true, 0))
	holdClockLock(t, path)
	signals := 0
	onBusy(t, func() { signals++ })
	check := newStandInCheck(t)
	e, server := newStandInEndpoint(t)
	dir := t.TempDir()
	args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy", "-clock-state", path, "-clock-check", check.path()}
	environment := map[string]string{"TI_NTFY_TOPIC": "t", "TI_NTFY_SERVER": server.URL, "TI_HEARTBEAT_URL": server.URL + heartbeatPath, "TI_HEARTBEAT": "off"}
	if err := run(args, env(environment), func() time.Time { return gateAt }, &out, server.Client()); err != nil {
		t.Fatal(err)
	}
	if signals != 0 || e.count("ping") != 0 || check.runs() != 0 {
		t.Fatalf("off: busy signals %d, pings %d, check runs %d; want 0, 0, 0", signals, e.count("ping"), check.runs())
	}
}

// newLockProbeServer answers pings and, during each, tries the host clock
// lock without blocking.
func newLockProbeServer(t *testing.T, path string, lockFree chan<- error) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/ping/") {
			w.WriteHeader(http.StatusOK)
			return
		}
		f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err == nil {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			_ = f.Close()
		}
		select {
		case lockFree <- err:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// The clock gate is judged before the maintenance hold, so a hold valid when
// the firing began but void once the gate has waited (05:30 New York time
// makes a session near, and a near trading failure is never held) stops the
// ping (alerts-and-dashboard.md, "Maintenance windows"). The control waits the
// same way with the clock left where it was, and pings: the hold, not the
// clock record, decides.
func TestClockGateRunsBeforeMaintenanceHoldDecision(t *testing.T) {
	const unit = "ti-engine@boost.service"
	for _, name := range []string{"the session becomes near", "the window expires", "control: the clock stays put"} {
		t.Run(name, func(t *testing.T) {
			r := &relay{sent: map[string][]string{}}
			systemd := newStandInSystemd(t)
			systemd.fail(unit)
			dir := t.TempDir()
			before := tuesday(5, 29).Add(59 * time.Second)
			after := tuesday(5, 30).Add(time.Second)
			windowEnd := tuesday(5, 50)
			if name == "the window expires" {
				before, after, windowEnd = tuesday(4, 59).Add(59*time.Second), tuesday(5, 0).Add(time.Second), tuesday(5, 0)
			}
			wantPings := 0
			if name == "control: the clock stays put" {
				after, wantPings = before, 1
			}
			openWindow(t, dir, before.Add(-5*time.Minute), windowEnd)
			path := filepath.Join(dir, "host-clock.json")
			writeClock(t, path, cleanClock(before.Add(-10*time.Minute), true, 0))
			release := holdClockLock(t, path)
			now := before
			waited := false
			onBusy(t, func() {
				if !waited {
					waited = true
					writeClock(t, path, cleanClock(after.Add(-time.Second), true, 0))
					now = after
					release()
				}
			})
			const hb = "hc.private.test"
			getenv := func(k string) string {
				if k == "TI_HEARTBEAT_URL" {
					return "https://" + hb + "/ping/uuid"
				}
				return twoChannels()(k)
			}
			args := []string{"-journal", writeJournal(t, dir), "-state", filepath.Join(dir, "s.json"), "-channel", "ntfy,incidents",
				"-units", unit, "-systemctl", systemd.systemctl(), "-journalctl", systemd.journalctl(),
				"-clock-state", path, "-clock-check", newStandInCheck(t).path()}
			var out bytes.Buffer
			if err := run(args, getenv, func() time.Time { return now }, &out, &http.Client{Transport: r}); err != nil {
				t.Fatal(err)
			}
			if !waited {
				t.Fatal("the gate never waited on the lock")
			}
			if lines := withheldLines(out.String()); len(lines) != 0 {
				t.Fatalf("the clock gate refused the sibling's passing record: %q", lines)
			}
			if n := len(r.to(hb)); n != wantPings {
				t.Fatalf("pings = %d, want %d: the hold must be judged with the clock after the gate", n, wantPings)
			}
		})
	}
}

// A lock file replaced while the gate waits is not the lock: the gate's
// descriptor then names the old file, which no other reporter takes, so the
// gate refuses rather than read the record beside a lock another reporter
// holds (alerts-and-dashboard.md, "The clock at the ping").
func TestClockLockReplacedDuringWaitIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-clock.json")
	writeClock(t, path, cleanClock(gateAt.Add(-time.Second), true, 0))
	release := holdClockLock(t, path)
	replaced := false
	onBusy(t, func() {
		if replaced {
			return
		}
		replaced = true
		if err := os.Remove(path + ".lock"); err != nil {
			t.Fatal(err)
		}
		holdClockLock(t, path)
		release()
	})
	if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != "the host clock lock could not be taken" {
		t.Fatalf("reason = %q, want the lock fault for a replaced lock file", got)
	}
	if !replaced {
		t.Fatal("the lock was never replaced during the wait")
	}
}

// The gate reads the record again under the lock and never trusts the check
// this firing's own clock step made: a sibling's failed check recorded
// between the two withholds the ping.
func TestOwnPassReplacedByASiblingsFailureWithholds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host-clock.json")
	check := newStandInCheck(t)
	replaced := 0
	old := clockLockAttempt
	clockLockAttempt = func() {
		if replaced == 0 {
			raw, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(raw), `"Passed":true`) {
				t.Fatalf("the clock step recorded no pass before the gate: %q %v", raw, err)
			}
			writeClock(t, path, cleanClock(gateAt, false, 1))
		}
		replaced++
	}
	t.Cleanup(func() { clockLockAttempt = old })
	var out bytes.Buffer
	e, err := gatedRun(t, check.path(), path, gateAt, &out)
	wantWithheld(t, e, err, out.String(), "the last clock check failed")
	if check.runs() != 1 || replaced != 1 {
		t.Fatalf("check runs = %d, replacements = %d; want 1 and 1", check.runs(), replaced)
	}
}

// The writer emits resolving only beside a failed check, so a resolving
// member of any value is refused (alerts-and-dashboard.md, "The clock at the
// ping": the record must be one the reporter writes).
func TestAResolvingMemberNeverLetsThePingGo(t *testing.T) {
	for _, v := range []string{`true`, `false`, `"yes"`, `{}`} {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		rec := cleanClock(gateAt.Add(-10*time.Second), true, 0)
		rec = rec[:len(rec)-1] + `,"resolving":` + v + `}`
		writeClock(t, path, rec)
		if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != "the clock record is not one the reporter writes" {
			t.Fatalf("resolving %s: reason = %q, want the record refused", v, got)
		}
	}
}

// A failed check the writer saves while an earlier close is pending carries
// resolving=true: the gate withholds the ping for the failed check, not as a
// record the reporter never writes; any other resolving value is refused
// (alerts-and-dashboard.md, "The clock at the ping").
func TestAResolvingFailedCheckWithholdsAsAFailedCheck(t *testing.T) {
	for v, want := range map[string]string{
		`true`:  "the last clock check failed",
		`false`: "the clock record is not one the reporter writes",
		`"yes"`: "the clock record is not one the reporter writes",
		`{}`:    "the clock record is not one the reporter writes",
	} {
		path := filepath.Join(t.TempDir(), "host-clock.json")
		rec := cleanClock(gateAt.Add(-10*time.Second), false, 2)
		rec = rec[:len(rec)-1] + `,"resolving":` + v + `}`
		writeClock(t, path, rec)
		if got := clockAtPing("/bin/true", path, func() time.Time { return gateAt }); got != want {
			t.Fatalf("resolving %s: reason = %q, want %q", v, got, want)
		}
	}
}
