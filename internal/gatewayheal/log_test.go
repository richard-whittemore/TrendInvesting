package gatewayheal

// The healer journal tells intended, vetoed and completed actions apart, and
// names what stood it down (docs/manual/server.md, Gateway healer).

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func logged(r *rig, line string) bool { return slices.Contains(r.logs, "gateway-heal: "+line) }

func TestActionsAreLoggedAsDoneOnlyAfterTheyReturn(t *testing.T) {
	r := fixture()
	r.onAct = func(action, _ string) {
		done := map[string]string{"restart": "row=eligible step=restarted", "start": "row=eligible step=adapter-started"}[action]
		intended := map[string]string{"restart": "row=eligible step=restart-intended", "start": "row=eligible step=adapter-start-intended"}[action]
		if !logged(r, intended) || logged(r, done) {
			t.Errorf("at %s: %q", action, r.logs)
		}
	}
	assertRun(t, r, "eligible", "restart "+GatewayUnit, "start "+AdapterUnits[0])
	for _, line := range []string{"row=eligible step=restarted", "row=eligible step=adapter-started"} {
		if !logged(r, line) {
			t.Errorf("missing %q: %q", line, r.logs)
		}
	}
}

func TestFailedActionIsNotLoggedAsDone(t *testing.T) {
	for _, tc := range []struct{ fail, done string }{
		{"restart", "step=restarted"},
		{"start", "step=adapter-started"},
	} {
		r := fixture()
		acted := ""
		r.onAct = func(action, _ string) { acted = action }
		r.failAt = map[string]int{"act": map[string]int{"restart": 1, "start": 2}[tc.fail]}
		if err := r.run(); err == nil || acted != tc.fail {
			t.Fatalf("%s: err=%v last action=%q", tc.fail, err, acted)
		}
		if strings.Contains(strings.Join(r.logs, "\n"), tc.done) {
			t.Errorf("%s failed, yet logged done: %q", tc.fail, r.logs)
		}
	}
}

func TestUnconfirmedRestartIsNotLoggedAsDone(t *testing.T) {
	r := fixture()
	r.onAct = func(action, unit string) {
		if action == "restart" {
			r.statuses[unit] = Status{Active: "active", Invocation: "old-login"}
		}
	}
	assertRun(t, r, "logged-out", "restart "+GatewayUnit)
	if logged(r, "row=eligible step=restarted") {
		t.Errorf("unconfirmed restart logged done: %q", r.logs)
	}
}

func TestVetoedActionsAreNeverLoggedAsDone(t *testing.T) {
	veto := func(at, row, vetoed, done string) {
		r := fixture()
		r.onLog = func(line string) {
			if strings.HasSuffix(line, at) {
				r.input.Counter = []byte("1\n")
			}
		}
		if err := r.run(); err != nil {
			t.Fatal(err)
		}
		if !logged(r, "row="+row+" step="+vetoed) || strings.Contains(strings.Join(r.logs, "\n"), done) {
			t.Errorf("%s: %q", vetoed, r.logs)
		}
	}
	veto("step=restart-intended", "login-problem", "restart-vetoed", "step=restarted")
	veto("step=adapter-start-intended", "login-problem", "adapter-start-vetoed", "step=adapter-started")
}

func TestOrderBusyKeepsTheAccountAndReason(t *testing.T) {
	r := fixture()
	r.lockErr = fmt.Errorf("trad-ira: unsettled hand-over:\r\n %w", ErrOrderBusy)
	assertRun(t, r, "order-busy")
	want := "row=order-busy step=no-action: trad-ira: unsettled hand-over: " + ErrOrderBusy.Error()
	if !logged(r, want) {
		t.Fatalf("journal=%q, want %q", r.logs, want)
	}
}

func TestContentionIsLoggedOnTransitionAndOutcomeOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		busy int
		want []string
	}{
		{"acquired", 3, []string{"row=another-healer step=wait", "row=another-healer step=acquired waited=3s"}},
		{"timeout", -1, []string{"row=another-healer step=wait", "row=login-timeout step=waiting-for-healer waited=10m0s"}},
	} {
		r := fixture()
		attempts := 0
		r.onGlobalLock = func() (func(), error) {
			attempts++
			if tc.busy < 0 || attempts <= tc.busy {
				return nil, ErrAnotherHealer
			}
			return func() {}, nil
		}
		if err := r.run(); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, line := range r.logs {
			if strings.Contains(line, "another-healer") || strings.Contains(line, "waiting-for-healer") {
				got = append(got, strings.TrimPrefix(line, "gateway-heal: "))
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: journal=%q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFailedAcquiredLogReleasesTheLock(t *testing.T) {
	r := fixture()
	attempts, released := 0, false
	r.onGlobalLock = func() (func(), error) {
		attempts++
		if attempts == 1 {
			return nil, ErrAnotherHealer
		}
		return func() { released = true }, nil
	}
	fault := errors.New("synthetic journal failure")
	release, err := healer{log: func(line string) error {
		if strings.Contains(line, "step=acquired") {
			return fault
		}
		return nil
	}}.serialize(r, r, r.at.Add(time.Minute))
	if !errors.Is(err, fault) || release != nil || !released {
		t.Fatalf("err=%v released=%v", err, released)
	}
}

// A real clock never lands on whole seconds; the journal row states the wait
// to the second (server.md, Gateway healer).
func TestContentionWaitIsLoggedToTheSecond(t *testing.T) {
	r := fixture()
	attempts := 0
	r.onGlobalLock = func() (func(), error) {
		attempts++
		r.at = r.at.Add(250 * time.Millisecond)
		if attempts <= 3 {
			return nil, ErrAnotherHealer
		}
		return func() {}, nil
	}
	if err := r.run(); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(r.logs, "\n") + "\n"
	if !strings.Contains(joined, "row=another-healer step=acquired waited=4s\n") {
		t.Fatalf("journal=%q", r.logs)
	}
}

// The timeout row states its wait to the second as well (server.md, Gateway
// healer).
func TestContentionTimeoutIsLoggedToTheSecond(t *testing.T) {
	r := fixture()
	r.onGlobalLock = func() (func(), error) {
		r.at = r.at.Add(250 * time.Millisecond)
		return nil, ErrAnotherHealer
	}
	if err := r.run(); err != nil {
		t.Fatal(err)
	}
	for _, line := range r.logs {
		if strings.Contains(line, "step=waiting-for-healer waited=") {
			if strings.Contains(line, ".") {
				t.Fatalf("waited= carries a fraction: %q", line)
			}
			return
		}
	}
	t.Fatalf("no timeout row: %q", r.logs)
}
