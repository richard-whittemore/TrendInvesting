// Package gatewayheal applies the operational recovery gates in
// docs/manual/server.md, Gateway healer, and ADR 0025's scheduled interruption
// remedy. All effects enter through interfaces; no process or file is opened here.
package gatewayheal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

const GatewayUnit = "ti-gateway.service"

// The healer's own bounds (docs/manual/server.md, "The Gateway is logged out",
// Gateway healer): at most one restart per RestartInterval, a recovery
// deadline of RecoveryBudget, and a ColdRestartMargin either side of the
// Sunday cold restart.
const (
	RestartInterval   = 2 * time.Hour
	RecoveryBudget    = 10 * time.Minute
	ColdRestartMargin = 10 * time.Minute
)

const Remedy = "adapter stopped: MaintenanceExpired: IBKR connectivity did not return by the end of its scheduled window; a Gateway restart is the remedy"

var AdapterUnits = []string{"ti-adapter-boost.service", "ti-adapter@trad-ira.service", "ti-adapter@roth-ira.service"}

// Status identifies one systemd invocation, not a PID (docs/development.md,
// Ending processes). Finished is the failed main process's exit timestamp.
type Status struct {
	Active, Invocation string
	Code, Exit         int
	Finished, Started  time.Time
}
type Inputs struct{ Schedule, Counter, GatewayEnv []byte }
type State struct {
	LastRestart time.Time `json:"last_restart"`
	Incident    string    `json:"incident"`
}
type Clock interface {
	Now() time.Time
	Wait(time.Duration) error
}
type Reader interface{ Read() (Inputs, error) }
type Store interface {
	Lock() (func(), error)
	Load() (State, error)
	Save(State) error
}
type Journal interface {
	Lines(unit, invocation string) ([]string, error)
	Loss(unit, invocation string) (time.Time, error)
}
type Systemctl interface {
	Status(string) (Status, error)
	Act(action, unit string) error
}

// Guard excludes every relay until release, including other accounts sharing
// Gateway (server.md, Gateway healer: every recovery takes every adapter's
// pending.json.lock; adapter/ibkr/relay.py's lifetime pending lock).
type Guard interface {
	Acquire() (release func(), err error)
}

// ErrAnotherHealer requests a bounded wait for the global recovery lock
// (docs/manual/server.md, Gateway healer).
var ErrAnotherHealer = errors.New("another healer is running")

// ErrOrderBusy is the guard's report that an adapter holds its hand-over lock
// or has a hand-over without its journal record (server.md, Gateway healer, the
// order-busy row and the invariant below the table). Any other guard error
// means the check itself could not be made; both stop recovery.
var ErrOrderBusy = errors.New("an order is between hand-over and its journal record")

type healer struct{ log func(string) error }

// say writes one journal row. A step ending -intended precedes an action the
// checks may still refuse and -vetoed records that refusal. restarted is
// written only once the new Gateway invocation is confirmed, adapter-started
// only once systemctl reports success (server.md, Gateway healer).
func (h healer) say(row, step string) error {
	return h.log("gateway-heal: row=" + row + " step=" + step)
}

// Run reserves a restart durably before issuing it and never clears that
// reservation, including after a failed command (server.md, Gateway healer).
// Store.Lock serializes recovery across accounts and Gateways, including
// adapter starts: every healer takes the one server-wide lock.
//
// Each step that can stand down logs its own row and returns ok=false; Run
// then stops with no further effect but releasing what it holds.
func Run(unit string, clock Clock, reader Reader, store Store, journal Journal, ctl Systemctl, guard Guard, log func(string) error) error {
	r := recovery{healer: healer{log: log}, actionChecks: actionChecks{clock: clock, reader: reader, journal: journal, ctl: ctl}, store: store, guard: guard, unit: unit}
	if ok, err := r.findFailure(); err != nil || !ok {
		return err
	}
	if err := r.waitOutWindow(); err != nil {
		return err
	}
	// Maintenance waits may span days; serialization and recovery share one
	// ten-minute budget after that wait (server.md, Gateway healer).
	r.deadline = clock.Now().Add(RecoveryBudget)
	if bounded, ok := ctl.(interface{ SetDeadline(time.Time) }); ok {
		bounded.SetDeadline(r.deadline)
	}
	unlock, err := r.serialize(clock, store, r.deadline)
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	loss, ok, err := r.readIncident()
	if err != nil || !ok {
		return err
	}
	// A newer, logged-in invocation can recover this account even while another
	// account is already running. Only a restart needs relay exclusion and the
	// two-hour allowance (server.md, Gateway healer).
	if r.gateway.Started.After(loss) {
		return r.startAdapter(r.healer, "already-restarted", unit, r.failed, r.gateway)
	}
	if row := r.restartRefusal(); row != "" {
		return r.say(row, "no-action")
	}
	return r.restartThenStart()
}

// recovery is one run of the healer for one adapter's failure. Run's steps
// fill in failed, then deadline, then prior and gateway, in that order.
type recovery struct {
	healer
	actionChecks
	store   Store
	guard   Guard
	unit    string
	failed  Status // the adapter invocation that stopped
	prior   State  // the reservation found under the server-wide lock
	gateway Status // the Gateway invocation found under the server-wide lock
}

// findFailure accepts only an allowed adapter whose failed invocation itself
// reported the remedy (server.md, Gateway healer).
func (r *recovery) findFailure() (ok bool, err error) {
	if !AllowedAdapter(r.unit) {
		return false, r.say("other-exit", "unknown-unit")
	}
	r.failed, err = r.ctl.Status(r.unit)
	if err != nil {
		return false, err
	}
	if !eligibleFailure(r.failed) {
		return false, r.say("other-exit", "no-action")
	}
	lines, err := r.journal.Lines(r.unit, r.failed.Invocation)
	if err != nil {
		return false, err
	}
	if !hasRemedy(lines) {
		return false, r.say("no-remedy", "no-action")
	}
	return true, nil
}

// waitOutWindow waits once for the end of any scheduled or reset window in
// progress (ADR 0025; server.md, Gateway healer).
func (r *recovery) waitOutWindow() error {
	input, err := r.reader.Read()
	if err != nil {
		return err
	}
	end, err := input.windowEnd(r.clock.Now())
	if err != nil || end.IsZero() {
		return err
	}
	if err := r.say("window", "wait-until="+end.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	return r.clock.Wait(end.Sub(r.clock.Now()))
}

// readIncident loads the reservation, the Gateway's identity and the time
// connectivity was lost, which must precede the adapter's failure (server.md,
// Gateway healer). The caller holds the server-wide lock, so a peer's restart
// is visible here.
func (r *recovery) readIncident() (loss time.Time, ok bool, err error) {
	r.prior, err = r.store.Load()
	if err != nil {
		return time.Time{}, false, err
	}
	r.gateway, err = r.ctl.Status(gatewayForAdapter(r.unit))
	if err != nil {
		return time.Time{}, false, err
	}
	loss, err = r.journal.Loss(r.unit, r.failed.Invocation)
	if err != nil {
		return time.Time{}, false, err
	}
	if loss.IsZero() || !r.failed.Finished.After(loss) {
		return time.Time{}, false, r.say("no-remedy", "missing-incident-loss")
	}
	return loss, true, nil
}

// restartRefusal names the row that refuses a restart: one per incident and
// one per RestartInterval (server.md, Gateway healer). Empty allows it.
func (r *recovery) restartRefusal() string {
	if r.prior.Incident == r.failed.Invocation || (!r.prior.LastRestart.IsZero() && !r.failed.Finished.After(r.prior.LastRestart)) {
		return "same-incident"
	}
	if !r.prior.LastRestart.IsZero() && r.clock.Now().Sub(r.prior.LastRestart) < RestartInterval {
		return "rate-limit"
	}
	return ""
}

// restartThenStart restarts the Gateway with every relay excluded, and starts
// the adapter only after the login completes and the relays are released
// (server.md, Gateway healer: no restart between order hand-over and its
// journal record, and relay locks are released before the adapter starts).
func (r *recovery) restartThenStart() error {
	r.priorRestart = r.prior.LastRestart
	release, ok, err := r.excludeRelays()
	if err != nil || !ok {
		return err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	reserved, ok, err := r.reserveRestart()
	if err != nil || !ok {
		return err
	}
	if ok, err := r.restartGateway(reserved); err != nil || !ok {
		return err
	}
	restarted, ok, err := r.confirmRestart(reserved)
	if err != nil || !ok {
		return err
	}
	if ok, err := r.awaitLogin(restarted); err != nil || !ok {
		return err
	}
	release()
	release = nil
	// The allowance was spent on this restart; it does not gate the start.
	r.priorRestart = time.Time{}
	return r.startAdapter(r.healer, "eligible", r.unit, r.failed, restarted)
}

// excludeRelays takes the hand-over guard. A busy order and a guard that can't
// be checked both stand down, under different rows (ErrOrderBusy).
func (r *recovery) excludeRelays() (release func(), ok bool, err error) {
	release, err = r.guard.Acquire()
	if errors.Is(err, ErrOrderBusy) {
		return nil, false, r.say("order-busy", "no-action: "+oneLine(err))
	}
	if err != nil {
		return nil, false, r.say("guard-unreadable", "no-action: "+oneLine(err))
	}
	return release, true, nil
}

// oneLine keeps a reason within its own journal row.
func oneLine(err error) string { return strings.Join(strings.Fields(err.Error()), " ") }

// reserveRestart checks the gates, then saves the reservation before any
// restart is issued, and returns its time (server.md, Gateway healer).
func (r *recovery) reserveRestart() (reserved time.Time, ok bool, err error) {
	row, err := r.check(r.unit, r.failed, r.gateway)
	if err != nil {
		return time.Time{}, false, err
	}
	if row != "" {
		return time.Time{}, false, r.say(row, "no-action")
	}
	reserved = r.clock.Now()
	if err := r.say("eligible", "reserve-restart"); err != nil {
		return time.Time{}, false, err
	}
	if err := r.store.Save(State{LastRestart: reserved, Incident: r.failed.Invocation}); err != nil {
		return time.Time{}, false, err
	}
	if err := r.say("eligible", "restart-intended"); err != nil {
		return time.Time{}, false, err
	}
	return reserved, true, nil
}

// restartGateway re-reads the gates, issues the one restart and records its
// completion. Durable accounting and audit output may block, so the gates are
// read after both and nothing may come between them and the restart
// (server.md, Gateway healer invariant).
func (r *recovery) restartGateway(reserved time.Time) (ok bool, err error) {
	row, err := r.check(r.unit, r.failed, r.gateway)
	if err != nil {
		return false, err
	}
	if row != "" {
		// No restart was issued, so release the reservation: a peer healer must
		// not stand down as same-incident for a restart that never happened
		// (server.md, Gateway healer).
		if err := r.store.Save(r.prior); err != nil {
			return false, err
		}
		return false, r.say(row, "restart-vetoed")
	}
	restartErr := r.ctl.Act("restart", gatewayForAdapter(r.unit))
	// Keep the durable reservation and advance it after either command result;
	// the two-hour limit uses the later time (server.md, Gateway healer).
	completed := r.clock.Now()
	if completed.Before(reserved) {
		completed = reserved
	}
	if err := errors.Join(restartErr, r.store.Save(State{LastRestart: completed, Incident: r.failed.Invocation})); err != nil {
		return false, err
	}
	return true, nil
}

// confirmRestart returns the new Gateway invocation, which must differ from
// the old one and have started no earlier than the reservation, to systemd's
// whole second (server.md, Gateway healer).
func (r *recovery) confirmRestart(reserved time.Time) (restarted Status, ok bool, err error) {
	restarted, err = r.ctl.Status(gatewayForAdapter(r.unit))
	if err != nil {
		return Status{}, false, err
	}
	if restarted.Invocation == "" || restarted.Invocation == r.gateway.Invocation || restarted.Started.Before(reserved.Truncate(time.Second)) {
		return Status{}, false, r.say("logged-out", "restart-identity-unconfirmed")
	}
	if err := r.say("eligible", "restarted"); err != nil {
		return Status{}, false, err
	}
	return restarted, true, nil
}

// awaitLogin polls until the restarted invocation completes its login, or
// stands down on a login problem, another Gateway change or the recovery
// deadline (server.md, Gateway healer).
func (r *recovery) awaitLogin(restarted Status) (ok bool, err error) {
	if err := r.say("eligible", "wait-login"); err != nil {
		return false, err
	}
	for r.clock.Now().Before(r.deadline) {
		current, err := r.ctl.Status(gatewayForAdapter(r.unit))
		if err != nil {
			return false, err
		}
		if current.Invocation != restarted.Invocation || current.Started != restarted.Started {
			return false, r.say("logged-out", "gateway-changed")
		}
		lines, err := r.journal.Lines(gatewayForAdapter(r.unit), restarted.Invocation)
		if err != nil {
			return false, err
		}
		if !r.clock.Now().Before(r.deadline) {
			break
		}
		if loginProblem(lines) {
			return false, r.say("login-problem", "after-restart")
		}
		input, err := r.reader.Read()
		if err != nil {
			return false, err
		}
		// gateway-start settles its provisional count before forwarding accepted
		// login output. A lagging observation never authorizes a start; poll within
		// the same deadline (server.md, Gateway healer; gateway-start main.go).
		if current.Active == "active" && LoggedIn(lines) && len(input.Counter) == 0 {
			if err := r.say("eligible", "login-completed"); err != nil {
				return false, err
			}
			return true, nil
		}
		remaining := r.deadline.Sub(r.clock.Now())
		if remaining <= 0 {
			break
		}
		if err := r.clock.Wait(min(5*time.Second, remaining)); err != nil {
			return false, err
		}
	}
	return false, r.say("login-timeout", "stop-existing-page-stands")
}

func eligibleFailure(s Status) bool {
	return s.Active == "failed" && s.Code == 1 && s.Exit == 3 && s.Invocation != "" && !s.Finished.IsZero()
}
func hasRemedy(lines []string) bool {
	for _, line := range lines {
		if strings.TrimSpace(line) == Remedy {
			return true
		}
	}
	return false
}

type actionChecks struct {
	clock        Clock
	reader       Reader
	journal      Journal
	ctl          Systemctl
	deadline     time.Time
	priorRestart time.Time
}

// check refreshes the evidence and identities for each named mutation. No
// durable save or audit write may intervene before the systemctl action
// (server.md, Gateway healer, "What the checks cannot close").
func (c actionChecks) check(unit string, failed, gateway Status) (string, error) {
	if gateway.Active != "active" || gateway.Invocation == "" {
		return "logged-out", nil
	}
	current, err := c.ctl.Status(gatewayForAdapter(unit))
	if err != nil {
		return "", err
	}
	if current != gateway {
		return "logged-out", nil
	}
	// Status queries may block while the counter or schedule changes.
	input, err := c.reader.Read()
	if err != nil {
		return "", err
	}
	if len(input.Counter) != 0 {
		return "login-problem", nil
	}
	// Login evidence for this invocation: a logout or refusal withdraws
	// permission (ADR 0019, Alerting; server.md, Gateway healer).
	lines, err := c.journal.Lines(gatewayForAdapter(unit), gateway.Invocation)
	if err != nil {
		return "", err
	}
	if loginProblem(lines) {
		return "login-problem", nil
	}
	if !LoggedIn(lines) {
		return "logged-out", nil
	}
	// The journal read may block while the counter or schedule changes.
	input, err = c.reader.Read()
	if err != nil {
		return "", err
	}
	if len(input.Counter) != 0 {
		return "login-problem", nil
	}
	// The owner's reset-failed veto is the LAST status query: it has no other
	// backstop, while a login missed in the remaining window is still capped
	// by the Gateway's start program (server.md, Gateway healer, "What the
	// checks cannot close").
	current, err = c.ctl.Status(unit)
	if err != nil {
		return "", err
	}
	if current.Active != "failed" || current != failed {
		return "owner-stopped", nil
	}
	// Evidence queries can cross a window too. Evaluate the clock last.
	if !c.priorRestart.IsZero() && c.clock.Now().Sub(c.priorRestart) < RestartInterval {
		return "rate-limit", nil
	}
	if !c.deadline.IsZero() && !c.clock.Now().Before(c.deadline) {
		return "login-timeout", nil
	}
	end, err := input.windowEnd(c.clock.Now())
	if err != nil {
		return "", err
	}
	if !end.IsZero() {
		return "window", nil
	}
	return "", nil
}

// serialize waits for an account's predecessor without extending the recovery
// deadline (server.md, Gateway healer). The caller holds the lock until every
// submitted systemd mutation has returned.
func (h healer) serialize(clock Clock, store Store, deadline time.Time) (func(), error) {
	var since time.Time // when contention began; zero while uncontended
	for clock.Now().Before(deadline) {
		release, err := store.Lock()
		if !errors.Is(err, ErrAnotherHealer) {
			if err != nil || since.IsZero() {
				return release, err
			}
			if err := h.say("another-healer", "acquired waited="+clock.Now().Sub(since).Round(time.Second).String()); err != nil {
				release()
				return nil, err
			}
			return release, nil
		}
		if since.IsZero() {
			since = clock.Now()
			if err := h.say("another-healer", "wait"); err != nil {
				return nil, err
			}
		}
		remaining := deadline.Sub(clock.Now())
		if remaining <= 0 {
			break
		}
		if err := clock.Wait(min(time.Second, remaining)); err != nil {
			return nil, err
		}
	}
	step := "waiting-for-healer"
	if !since.IsZero() {
		step += " waited=" + clock.Now().Sub(since).Round(time.Second).String()
	}
	return nil, h.say("login-timeout", step)
}

func (c actionChecks) startAdapter(h healer, decision, unit string, failed, gateway Status) error {
	lines, err := c.journal.Lines(unit, failed.Invocation)
	if err != nil {
		return err
	}
	if !hasRemedy(lines) {
		return h.say("no-remedy", "adapter-start-vetoed")
	}
	if err := h.say(decision, "adapter-start-intended"); err != nil {
		return err
	}
	row, err := c.check(unit, failed, gateway)
	if err != nil {
		return err
	}
	if row != "" {
		return h.say(row, "adapter-start-vetoed")
	}
	if err := c.ctl.Act("start", unit); err != nil {
		return err
	}
	return h.say(decision, "adapter-started")
}
func AllowedAdapter(unit string) bool {
	for _, name := range AdapterUnits {
		if unit == name {
			return true
		}
	}
	return false
}
func loginProblem(lines []string) bool {
	for _, line := range lines {
		if strings.Contains(line, "login retries stopped") || strings.Contains(line, "gateway-start: reset wait:") || strings.Contains(line, "Unrecognized Username or Password") {
			return true
		}
	}
	return false
}

// completedLogin anchors the whole journal message: optional leading
// whitespace, then optionally one IBC 3.24.2 stamp in its
// yyyy-MM-dd HH:mm:ss:SSS form ("2026-11-20 13:05:45:805 "), then the
// literal completion line and trailing whitespace only. Any other prefix,
// such as a diagnostic quoting the line or a partial stamp, does not count
// (fails closed; docs/manual/server.md, Gateway healer).
var completedLogin = regexp.MustCompile(`^\s*(?:(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}):\d{3} )?IBC: Login has completed\s*$`)

// LoginCompleted recognizes IBC's completion line for recovery
// (docs/manual/server.md, Gateway healer). A second-factor prompt alone
// can clear the starter's attempt count but cannot authorize recovery.
// A stamp must be a real calendar date and time, or the line does not count.
func LoginCompleted(line string) bool {
	match := completedLogin.FindStringSubmatch(line)
	if match == nil {
		return false
	}
	if match[1] == "" {
		return true
	}
	_, err := time.Parse(time.DateTime, match[1])
	return err == nil
}

// LoggedIn uses ordered evidence from exactly one invocation. A logout or
// refused login after completion withdraws permission (ADR 0019, Alerting).
func LoggedIn(lines []string) bool {
	logged := false
	for _, line := range lines {
		if LoginCompleted(line) {
			logged = true
		}
		if strings.Contains(line, "LOGGED_OUT") || strings.Contains(line, "Unrecognized Username or Password") || strings.Contains(line, "gateway-start: starting IBC") || strings.Contains(line, "gateway-start: cannot start IBC") {
			logged = false
		}
	}
	return logged
}

// windowEnd includes the IBC Sunday cold restart configured in gateway.env,
// with ten minutes on either side, independently of the owner-editable adapter
// schedule (server.md, Gateway healer). Ambiguous or missing times fail closed.
func (input Inputs) windowEnd(now time.Time) (time.Time, error) {
	value := ""
	seen := false
	for _, line := range strings.Split(string(input.GatewayEnv), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, v, ok := strings.Cut(line, "=")
		if strings.TrimSpace(key) != "TI_GATEWAY_COLD_RESTART" {
			continue
		}
		if !ok || seen {
			return time.Time{}, errors.New("ambiguous Gateway cold restart time")
		}
		seen = true
		value = strings.TrimSpace(v)
		if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
			value = value[1 : len(value)-1]
		}
	}
	cold, err := time.Parse("15:04", value)
	if err != nil || cold.Format("15:04") != value {
		return time.Time{}, errors.New("missing or invalid Gateway cold restart time")
	}
	start, end := cold.Add(-ColdRestartMargin), cold.Add(ColdRestartMargin)
	day := "Sun"
	if start.Day() != cold.Day() {
		day = "Sat"
	}
	extra := []byte(fmt.Sprintf(`{"windows":[{"days":[%q],"start":%q,"end":%q,"zone":"America/New_York"}]}`, day, start.Format("15:04"), end.Format("15:04")))
	return WindowEnd(input.Schedule, now, extra)
}

// WindowEnd reuses report's adapter-schema parser and unions its windows with
// the mandatory nightly reset hour (server.md, Gateway healer). A union with
// no gap within nine days fails closed, even when each schedule has a gap.
func WindowEnd(raw []byte, now time.Time, extra ...[]byte) (time.Time, error) {
	var schedules []report.IBKRSchedule
	for _, data := range append([][]byte{raw, []byte(`{"windows":[{"days":["daily"],"start":"23:40","end":"01:00","zone":"America/New_York"}]}`)}, extra...) {
		schedule, err := report.ParseIBKRSchedule(data)
		if err != nil {
			return time.Time{}, err
		}
		schedules = append(schedules, schedule)
	}
	at := now
	for at.Sub(now) <= 9*24*time.Hour {
		var end time.Time
		for _, schedule := range schedules {
			if candidate := schedule.WindowEnd(at); candidate.After(end) {
				end = candidate
			}
		}
		if end.IsZero() {
			if at.Equal(now) {
				return time.Time{}, nil
			}
			return at, nil
		}
		at = end
	}
	return time.Time{}, errors.New("maintenance and reset windows leave no bounded gap")
}

// ValidateAction limits mutations to the two named unit operations permitted
// by docs/development.md, Ending processes, and server.md, Gateway healer.
func ValidateAction(action, unit string) error {
	if (action == "restart" && allowedGateway(unit)) || (action == "start" && AllowedAdapter(unit)) {
		return nil
	}
	return fmt.Errorf("unapproved unit operation")
}

// HandoverClear refuses unresolved or malformed marks even after their relay
// has exited (adapter/ibkr/relay.py, PendingInput.handovers; ADR 0025).
func HandoverClear(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	seen := map[string]bool{}
	for dec.More() {
		token, err = dec.Token()
		if err != nil {
			return false
		}
		key, ok := token.(string)
		if !ok || seen[key] {
			return false
		}
		seen[key] = true
		var mark string
		if err := dec.Decode(&mark); err != nil {
			return false
		}
		switch mark {
		case "sent", "never-sent", "at-broker":
		default:
			date, err := time.Parse("2006-01-02", strings.TrimPrefix(mark, "resend:"))
			if err != nil || mark != "resend:"+date.Format("2006-01-02") {
				return false
			}
		}
	}
	_, closingErr := dec.Token()
	_, trailingErr := dec.Token()
	return closingErr == nil && errors.Is(trailingErr, io.EOF)
}

// gatewayForAdapter selects the account's recovery target (server.md, Gateway healer).
// Callers must reject unknown adapters before performing effects.
func gatewayForAdapter(unit string) string {
	if unit == AdapterUnits[0] {
		return GatewayUnit
	}
	for _, name := range AdapterUnits[1:] {
		if unit == name {
			return "ti-gateway@" + strings.TrimSuffix(strings.TrimPrefix(unit, "ti-adapter@"), ".service") + ".service"
		}
	}
	return ""
}
func allowedGateway(unit string) bool {
	for _, adapter := range AdapterUnits {
		if gatewayForAdapter(adapter) == unit {
			return true
		}
	}
	return false
}
