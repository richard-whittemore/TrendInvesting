package procgroup

import (
	"errors"
	"math"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// TestOnlyAStartedCommandsOwnGroupIsATarget: a pid that is not a started
// command's (0, 1, or below) is refused before kill(2) is reached, so the
// signal can never reach every process of the user (-1) or the caller's own
// group (0). No signal is sent here: only the target is computed.
func TestOnlyAStartedCommandsOwnGroupIsATarget(t *testing.T) {
	for _, pid := range []int{1, 0, -1, -4242} {
		if got, err := target(pid); err == nil {
			t.Errorf("target(%d) = %d, want a refusal", pid, got)
		}
	}
	if got, err := target(4242); err != nil || got != -4242 {
		t.Errorf("target(4242) = %d, %v; want -4242", got, err)
	}
}

// TestAPidBeyondPidTIsRefused: kill(2) takes a 32-bit pid_t, so a Go int
// wider than that is narrowed on its way in. The target -(1<<32 + 1) narrows
// to -1, which would signal every process of the user, and -(1<<32) to 0,
// the caller's own group (docs/development.md, "Ending processes"). Any pid
// beyond math.MaxInt32 is refused, for Kill and WaitGone alike, before a
// signal or a probe is sent; the largest pid_t is still a target.
func TestAPidBeyondPidTIsRefused(t *testing.T) {
	sent := func(target int, _ syscall.Signal) error {
		t.Errorf("a signal was sent to target %d", target)
		return nil
	}
	// Held as uint64 so the test compiles where int is 32 bits. There no int
	// holds a pid beyond pid_t, and math.MaxInt is math.MaxInt32, a valid
	// target checked below, so only the values beyond pid_t that an int can
	// hold are tried.
	for _, wide := range []uint64{math.MaxInt32 + 1, 1<<32 + 1, 1 << 32, math.MaxInt} {
		if wide <= math.MaxInt32 || wide > math.MaxInt {
			continue
		}
		pid := int(wide)
		if got, err := target(pid); err == nil {
			t.Errorf("target(%d) = %d, want a refusal", pid, got)
		}
		if err := kill(pid, sent); err == nil {
			t.Errorf("kill(%d) was not refused", pid)
		}
		if err := waitGone(pid, time.Millisecond, sent); err == nil {
			t.Errorf("waitGone(%d) was not refused", pid)
		}
	}
	if got, err := target(math.MaxInt32); err != nil || got != -math.MaxInt32 {
		t.Errorf("target(MaxInt32) = %d, %v; want %d", got, err, -math.MaxInt32)
	}
}

// TestKillSendsToTheGroupOnlyAndNeverForARefusedPid: a refused pid sends no
// signal at all; a started command's pid sends SIGKILL to its group, -pid.
// The signal goes to a recorder: nothing is sent here.
func TestKillSendsToTheGroupOnlyAndNeverForARefusedPid(t *testing.T) {
	var sent []int
	record := func(target int, sig syscall.Signal) error {
		if sig != syscall.SIGKILL {
			t.Errorf("signal %v", sig)
		}
		sent = append(sent, target)
		return nil
	}
	for _, pid := range []int{1, 0, -1} {
		if err := kill(pid, record); err == nil {
			t.Errorf("kill(%d) was not refused", pid)
		}
	}
	if err := kill(4242, record); err != nil || len(sent) != 1 || sent[0] != -4242 {
		t.Fatalf("sent %v, err %v; want only -4242", sent, err)
	}
}

// TestKillEndsAStartedCommandsGroup: a command started in a group of its
// own, with a child, is ended whole by Kill.
func TestKillEndsAStartedCommandsGroup(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if cmd.Process.Pid <= 1 {
		t.Fatalf("pid %d", cmd.Process.Pid)
	}
	if err := Kill(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the command was not killed")
		}
		// The killed sleep is reaped by init, not by this test, and a loaded
		// machine takes its time over that; the bound is still a bound.
		if err := WaitGone(cmd.Process.Pid, 5*time.Second); err != nil {
			t.Fatalf("group survived cleanup: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command outlived Kill")
	}
}

// Waits use only a guarded group probe (docs/development.md, "Ending processes").
func TestWaitGonePollsUntilAbsentAndBoundsAStuckGroup(t *testing.T) {
	for _, pid := range []int{0, 1, -1} {
		if err := waitGone(pid, time.Millisecond, func(int, syscall.Signal) error { t.Fatal("unsafe probe"); return nil }); err == nil {
			t.Errorf("pid %d accepted", pid)
		}
	}
	probes := 0
	err := waitGone(4242, time.Second, func(target int, sig syscall.Signal) error {
		if target != -4242 || sig != 0 {
			t.Fatalf("probe target %d signal %d", target, sig)
		}
		probes++
		if probes < 3 {
			return nil
		}
		return syscall.ESRCH
	})
	if err != nil || probes != 3 {
		t.Fatalf("probes=%d err=%v", probes, err)
	}
	if err := waitGone(4242, time.Millisecond, func(int, syscall.Signal) error { return nil }); err == nil {
		t.Fatal("live group passed the deadline")
	}
	// EPERM and ESRCH both mean the started command's group is gone; any other
	// answer from the probe is an error the caller must see.
	if err := waitGone(4242, time.Second, func(int, syscall.Signal) error { return syscall.EINVAL }); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("probe error=%v", err)
	}
}

func TestWaitGoneTreatsAReusedGroupAsGone(t *testing.T) {
	// EPERM from a signal-0 probe means every process under the id belongs to
	// someone else: the started command's group is gone, the id reused.
	calls := 0
	probe := func(int, syscall.Signal) error { calls++; return syscall.EPERM }
	if err := waitGone(4242, time.Second, probe); err != nil || calls != 1 {
		t.Fatalf("err=%v calls=%d; a reused id is gone, not an error", err, calls)
	}
}
