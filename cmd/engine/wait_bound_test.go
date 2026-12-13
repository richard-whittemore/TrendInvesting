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

	if got := waitBound(now.Add(10*time.Minute), true, now); got < 9*time.Minute || got >= 10*time.Minute {
		t.Errorf("with 10 minutes to the deadline the bound is %v; want at least 9 minutes and short of the deadline", got)
	}
	if got := waitBound(time.Time{}, false, now); got < 5*time.Minute {
		t.Errorf("with no test deadline the bound is %v; want a generous bound of at least 5 minutes", got)
	}
	// A deadline nearly spent still leaves a positive wait, short of it.
	if got := waitBound(now.Add(2*time.Second), true, now); got <= 0 || got >= 2*time.Second {
		t.Errorf("with 2 seconds to the deadline the bound is %v; want a positive wait short of the deadline", got)
	}
	if got := waitBound(now.Add(-time.Second), true, now); got <= 0 {
		t.Errorf("with the deadline already passed the bound is %v; want a positive wait so the helper still fails rather than hangs", got)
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
	outcome, err := awaitStart(ready, make(chan error), nil)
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
	outcome, err := awaitStart(make(chan struct{}), exited, nil)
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
