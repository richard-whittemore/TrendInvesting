package gatewayheal

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// effectRig records every effect Run makes, in order, and can fail any one of
// them. The order is the safety property: reserve before restart, fresh
// evidence between the last write and the action, relay locks released before
// the adapter starts and before the server-wide lock (docs/manual/server.md,
// Gateway healer; ADR 0026 point 8).
type effectRig struct {
	*rig
	effects []string
	start   time.Time
	failOn  int // index in effects of the one effect that fails; -1 for none
	lockTry int
	peers   int // lock attempts that find another healer running
}

var errEffect = errors.New("synthetic effect failure")

func (r *effectRig) record(format string, args ...any) error {
	r.effects = append(r.effects, fmt.Sprintf(format, args...))
	if len(r.effects)-1 == r.failOn {
		return errEffect
	}
	return nil
}
func (r *effectRig) SetDeadline(at time.Time) { _ = r.record("deadline +%s", at.Sub(r.start)) }
func (r *effectRig) Wait(d time.Duration) error {
	err := r.record("wait %s", d)
	return errors.Join(r.rig.Wait(d), err)
}
func (r *effectRig) Read() (Inputs, error) {
	err := r.record("read")
	input, _ := r.rig.Read()
	return input, err
}
func (r *effectRig) Load() (State, error) {
	err := r.record("load")
	return r.state, err
}
func (r *effectRig) Save(s State) error {
	at := "never"
	if !s.LastRestart.IsZero() {
		at = "+" + s.LastRestart.Sub(r.start).String()
	}
	err := r.record("save %s %q", at, s.Incident)
	if err == nil {
		err = r.rig.Save(s)
	}
	return err
}
func (r *effectRig) Status(unit string) (Status, error) {
	err := r.record("status %s", unit)
	s, _ := r.rig.Status(unit)
	return s, err
}
func (r *effectRig) Lines(unit, invocation string) ([]string, error) {
	err := r.record("lines %s %s", unit, invocation)
	lines, _ := r.rig.Lines(unit, invocation)
	return lines, err
}
func (r *effectRig) Loss(unit, invocation string) (time.Time, error) {
	return r.loss, r.record("loss %s %s", unit, invocation)
}
func (r *effectRig) Act(action, unit string) error {
	err := r.record("%s %s", action, unit)
	return errors.Join(r.rig.Act(action, unit), err)
}
func (r *effectRig) Lock() (func(), error) {
	if err := r.record("lock"); err != nil {
		return nil, err
	}
	r.lockTry++
	if r.lockTry <= r.peers {
		return nil, ErrAnotherHealer
	}
	return func() { _ = r.record("unlock") }, nil
}
func (r *effectRig) Acquire() (func(), error) {
	if err := r.record("acquire"); err != nil {
		return nil, err
	}
	release, err := r.rig.Acquire()
	return func() { _ = r.record("release"); release() }, err
}
func (r *effectRig) Log(line string) error {
	err := r.record("%s", strings.TrimPrefix(line, "gateway-heal: "))
	return errors.Join(r.rig.Log(line), err)
}

// TestRunOrdersEveryEffectAndStopsAtEachFailure pins the whole sequence of
// reads, writes, log rows and unit actions for each way through Run, then
// fails each effect in turn: Run returns that error and does nothing more
// except release what it holds. Two failures have their own rule (server.md,
// Gateway healer): a failed restart still records its completion, and a relay
// guard that can't be checked is a logged refusal.
func TestRunOrdersEveryEffectAndStopsAtEachFailure(t *testing.T) {
	const (
		adapter  = "ti-adapter-boost.service"
		gateway  = "ti-gateway.service"
		oldLogin = "lines " + gateway + " old-login"
		newLogin = "lines " + gateway + " new-login"
		remedy   = "lines " + adapter + " failed-run"
	)
	opening := []string{"status " + adapter, remedy, "read"}
	evidence := []string{"load", "status " + gateway, "loss " + adapter + " failed-run"}
	gates := func(login string) []string {
		return []string{"status " + gateway, "read", login, "read", "status " + adapter}
	}
	// reserve is the sequence from relay exclusion to the final gates.
	reserve := func(at string) []string {
		return slices.Concat([]string{"acquire"}, gates(oldLogin),
			[]string{"row=eligible step=reserve-restart", "save " + at + ` "failed-run"`, "row=eligible step=restart"}, gates(oldLogin))
	}
	for _, tc := range []struct {
		name  string
		setup func(*effectRig)
		want  []string
	}{
		{"restart after a window, a peer healer and one login poll", func(r *effectRig) {
			r.input.Schedule = []byte(`{"windows":[{"days":["Mon"],"start":"15:00","end":"16:00","zone":"UTC"}]}`)
			r.peers = 1
			r.onAct = func(action, _ string) {
				if action == "restart" {
					r.at = r.at.Add(time.Minute)
					r.journals["new-login"] = nil
					r.onWait = func() { r.journals["new-login"] = []string{"Login has completed"} }
				}
			}
		}, slices.Concat(opening,
			[]string{"row=window step=wait-until=2026-11-02T16:00:00Z", "wait 1h0m0s", "deadline +1h10m0s",
				"lock", "row=another-healer step=wait", "wait 1s", "lock"},
			evidence, reserve("+1h0m1s"),
			[]string{"restart " + gateway, `save +1h1m1s "failed-run"`, "status " + gateway, "row=eligible step=wait-login",
				"status " + gateway, newLogin, "read", "wait 5s",
				"status " + gateway, newLogin, "read", "row=eligible step=login-completed", "release",
				remedy, "row=eligible step=adapter-start"},
			gates(newLogin), []string{"start " + adapter, "unlock"})},
		{"refusal after the reservation", func(r *effectRig) {
			r.state = State{LastRestart: r.at.Add(-3 * time.Hour), Incident: "previous"}
			r.onLog = func(line string) {
				if strings.HasSuffix(line, "step=restart") {
					r.input.Counter = []byte("1\n")
				}
			}
		}, slices.Concat(opening, []string{"deadline +10m0s", "lock"}, evidence,
			// The counter stops the final gates at their first read.
			reserve("+0s")[:11],
			[]string{`save +-3h0m0s "previous"`, "row=login-problem step=before-restart", "release", "unlock"})},
		{"login refused after the restart", func(r *effectRig) {
			r.journals["new-login"] = []string{"gateway-start: login retries stopped"}
		}, slices.Concat(opening, []string{"deadline +10m0s", "lock"}, evidence, reserve("+0s"),
			[]string{"restart " + gateway, `save +0s "failed-run"`, "status " + gateway, "row=eligible step=wait-login",
				"status " + gateway, newLogin, "row=login-problem step=after-restart", "release", "unlock"})},
		{"Gateway already restarted", func(r *effectRig) {
			r.statuses[gateway] = Status{Active: "active", Invocation: "new-login", Started: r.loss.Add(time.Second)}
		}, slices.Concat(opening, []string{"deadline +10m0s", "lock"}, evidence,
			[]string{remedy, "row=already-restarted step=adapter-start"}, gates(newLogin),
			[]string{"start " + adapter, "unlock"})},
		{"no remedy evidence of a loss", func(r *effectRig) { r.loss = time.Time{} },
			slices.Concat(opening, []string{"deadline +10m0s", "lock"}, evidence,
				[]string{"row=no-remedy step=missing-incident-loss", "unlock"})},
		{"restart allowance used", func(r *effectRig) { r.state.LastRestart = r.at.Add(-119 * time.Minute) },
			slices.Concat(opening, []string{"deadline +10m0s", "lock"}, evidence,
				[]string{"row=rate-limit step=no-action", "unlock"})},
	} {
		run := func(failOn int) (*effectRig, error) {
			r := &effectRig{rig: fixture(), failOn: failOn}
			r.start = r.at
			tc.setup(r)
			return r, Run(AdapterUnits[0], r, r, r, r, r, r, r.Log)
		}
		t.Run(tc.name, func(t *testing.T) {
			r, err := run(-1)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(r.effects, tc.want) {
				t.Fatalf("effects:\n%s\nwant:\n%s", strings.Join(r.effects, "\n"), strings.Join(tc.want, "\n"))
			}
			for n, failing := range tc.want {
				if failing == "unlock" || failing == "release" || strings.HasPrefix(failing, "deadline ") {
					continue // these can't report a failure
				}
				t.Run(fmt.Sprintf("failing %d %s", n, failing), func(t *testing.T) {
					want := slices.Clone(tc.want[:n+1])
					wantErr := errEffect.Error()
					switch failing {
					case "acquire":
						want = append(want, "row=guard-unreadable step=no-action: "+wantErr)
						wantErr = ""
					case "restart " + gateway:
						want = append(want, tc.want[n+1])
					}
					done := tc.want[:n]
					if slices.Contains(done, "acquire") && !slices.Contains(done, "release") {
						want = append(want, "release")
					}
					if slices.Contains(done, "load") || failing == "load" {
						want = append(want, "unlock")
					}
					r, err := run(n)
					got := ""
					if err != nil {
						got = err.Error()
					}
					if got != wantErr {
						t.Errorf("error=%q, want %q", got, wantErr)
					}
					if !reflect.DeepEqual(r.effects, want) {
						t.Errorf("effects:\n%s\nwant:\n%s", strings.Join(r.effects, "\n"), strings.Join(want, "\n"))
					}
				})
			}
		})
	}
}

// The two-hour allowance limits Gateway restarts only (server.md, Gateway
// healer). Once this run's restart has logged in, a clock that steps back to
// within two hours of the earlier restart must not withhold the adapter start.
func TestAnEarlierRestartDoesNotGateTheAdapterStart(t *testing.T) {
	r := fixture()
	r.state.LastRestart = r.at.Add(-3 * time.Hour)
	r.onLog = func(line string) {
		if line == "gateway-heal: row=eligible step=login-completed" {
			r.at = r.at.Add(-2 * time.Hour)
		}
	}
	assertRun(t, r, "eligible", "restart "+GatewayUnit, "start "+AdapterUnits[0])
}
