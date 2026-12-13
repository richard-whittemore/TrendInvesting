package main

import (
	"errors"
	"testing"
	"time"
)

// TestWaitBoundFollowsTheTestDeadline: a correct engine that is slow to
// start under CPU contention (go test -race, several suites at once) must
// not be failed by a short fixed bound while the test's own deadline still
// has time to spare.
func TestWaitBoundFollowsTheTestDeadline(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	// A deadline within the ceiling is followed, less a tenth of what is left.
	if got, want := waitBound(now.Add(time.Minute), true, now), 54*time.Second; got != want {
		t.Errorf("with 1 minute to the deadline the bound is %v; want %v", got, want)
	}
	// A far deadline (the whole binary's) is capped so a genuine hang fails
	// in minutes, not after nearly all the remaining run.
	if got, want := waitBound(now.Add(10*time.Minute), true, now), 2*time.Minute; got != want {
		t.Errorf("with 10 minutes to the deadline the bound is %v; want the %v ceiling", got, want)
	}
	if got, want := waitBound(now.Add(60*time.Minute), true, now), 2*time.Minute; got != want {
		t.Errorf("with 60 minutes to the deadline the bound is %v; want the %v ceiling", got, want)
	}
	if got, want := waitBound(time.Time{}, false, now), 2*time.Minute; got != want {
		t.Errorf("with no test deadline the bound is %v; want the %v ceiling", got, want)
	}
	// With the ceiling at two minutes, the 30 second margin cap can never
	// bind: a tenth of any deadline short of 5 minutes is under it, and a
	// longer one is already clamped to the ceiling.
	// A deadline nearly spent still leaves a positive wait, short of it.
	if got := waitBound(now.Add(2*time.Second), true, now); got <= 0 || got >= 2*time.Second {
		t.Errorf("with 2 seconds to the deadline the bound is %v; want a positive wait short of the deadline", got)
	}
	// Below the floor the bound deliberately overruns the deadline: the
	// binary's own timeout then reports the hang.
	if got, want := waitBound(now.Add(500*time.Millisecond), true, now), time.Second; got != want {
		t.Errorf("with 500ms to the deadline the bound is %v; want the %v floor", got, want)
	}
	if got, want := waitBound(now.Add(-time.Second), true, now), time.Second; got != want {
		t.Errorf("with the deadline already passed the bound is %v; want the %v floor so the helper still fails rather than hangs", got, want)
	}
}

// TestAwaitStartAcceptsASlowStart: readiness that arrives late, before the
// bound fires, is a successful start.
func TestAwaitStartAcceptsASlowStart(t *testing.T) {
	ready := make(chan struct{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(ready)
	}()
	outcome, err := awaitStart(ready, make(chan error), time.After(10*time.Second))
	if outcome != startReady || err != nil {
		t.Fatalf("awaitStart = %v, %v; want ready with no error", outcome, err)
	}
}

// TestAwaitStartReportsAnEarlyExitAtOnce: a run that returns before it is
// ready fails the start with run's own error immediately, without waiting
// out the bound (the bound here never fires).
func TestAwaitStartReportsAnEarlyExitAtOnce(t *testing.T) {
	exited := make(chan error, 1)
	want := errors.New("listen: address already in use")
	exited <- want
	outcome, err := awaitStart(make(chan struct{}), exited, time.After(10*time.Second))
	if outcome != startExited || !errors.Is(err, want) {
		t.Fatalf("awaitStart = %v, %v; want exited with %v", outcome, err, want)
	}
}

// TestAwaitStartFailsAGenuineHangAtTheBound: an engine that neither becomes
// ready nor returns is failed when the bound fires.
func TestAwaitStartFailsAGenuineHangAtTheBound(t *testing.T) {
	expired := make(chan time.Time, 1)
	expired <- time.Time{}
	outcome, err := awaitStart(make(chan struct{}), make(chan error), expired)
	if outcome != startTimedOut || err != nil {
		t.Fatalf("awaitStart = %v, %v; want timed out", outcome, err)
	}
}
