package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Each firing reloads the Gateway file, including after a reporter restart
// (alerts-and-dashboard.md, "Paging invariant").
func TestGatewayReminderBoundAfterSavesRecover(t *testing.T) {
	g, path, start := pagingGatewayFixture(t)
	g.logout()
	key := channelKey("pushover", report.GatewayKey("synthetic"))
	p := &incidentReceiptSender{policyRecorder: policyRecorder{channel: "pushover"}}
	writeErr := errors.New("disk full")
	saved := syncFile
	step := func(at time.Time, fault error, want int) {
		t.Helper()
		if err := pagingGatewayStep(t, g, path, at, p); !errors.Is(err, fault) {
			t.Fatalf("%s: got %v, want %v", at, err, fault)
		}
		if len(p.alerts) != want {
			t.Fatalf("%s: got %d pages, want %d", at, len(p.alerts), want)
		}
	}
	step(start, nil, 0)
	due := start.Add(30 * time.Minute)
	failStateWrites(t, writeErr)
	for i := 0; i < 3; i++ {
		step(due.Add(time.Duration(i)*5*time.Minute), writeErr, i+1)
	}
	syncFile = saved
	recovered := due.Add(15 * time.Minute)
	step(recovered, nil, 4)
	h, err := loadHostGateway(path)
	if err != nil || !h.Sent[key].Equal(recovered) {
		t.Fatalf("saved delivery = %v, want %v, err %v", h.Sent[key], recovered, err)
	}
	// Only one working firing. Even if saves break again the saved
	// delivery bounds repeats up to, but not including, the deadline.
	failStateWrites(t, writeErr)
	step(recovered.Add(5*time.Minute), writeErr, 4)
	step(recovered.Add(time.Hour-time.Second), writeErr, 4)
	step(recovered.Add(time.Hour), writeErr, 5)
	// A backwards step invalidates that bound until the corrected
	// delivery time can be saved (server.md, "After a clock step").
	back := recovered.Add(-10 * time.Minute)
	step(back, writeErr, 6)
	syncFile = saved
	corrected := back.Add(5 * time.Minute)
	step(corrected, nil, 6)
	step(corrected.Add(time.Hour-time.Second), nil, 6)
	step(corrected.Add(time.Hour), nil, 7)
}

// Only a delivery moved back by the step loses its reminder bound when
// the correction cannot be saved (server.md, "After a clock step").
func TestGatewayUnsavedClockStepOnlyRepeatsMovedChannel(t *testing.T) {
	g, path, start := pagingGatewayFixture(t)
	g.logout()
	n, p := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
	if err := pagingGatewayStep(t, g, path, start); err != nil {
		t.Fatal(err)
	}
	if err := pagingGatewayStep(t, g, path, start.Add(30*time.Minute), n); err != nil {
		t.Fatal(err)
	}
	if err := pagingGatewayStep(t, g, path, start.Add(time.Hour), n, p); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("disk full")
	failStateWrites(t, writeErr)
	for i := 0; i < 2; i++ {
		at := start.Add(time.Duration(40+i*5) * time.Minute)
		if err := pagingGatewayStep(t, g, path, at, n, p); !errors.Is(err, writeErr) {
			t.Fatal(err)
		}
		if len(n.alerts) != 1 || len(p.alerts) != i+2 {
			t.Fatalf("after step: ntfy=%d pushover=%d, want 1 and %d", len(n.alerts), len(p.alerts), i+2)
		}
	}
}

// A duration cannot elapse if every firing sees a new outage start
// (alerts-and-dashboard.md, "Paging invariant").
func TestGatewayUnsavedStartPassesEscalationDelay(t *testing.T) {
	g, path, start := pagingGatewayFixture(t)
	g.logout()
	p := &policyRecorder{channel: "pushover"}
	writeErr := errors.New("disk full")
	failStateWrites(t, writeErr)
	for i := 0; i < 2; i++ {
		at := start.Add(time.Duration(i) * 5 * time.Minute)
		if err := pagingGatewayStep(t, g, path, at, p); !errors.Is(err, writeErr) {
			t.Fatal(err)
		}
		if len(p.alerts) != i+1 {
			t.Fatalf("off-session Pushover pages=%d, want %d", len(p.alerts), i+1)
		}
	}
}

// A start moved to now has the same waits as a new start when the
// correction cannot be saved (server.md, "After a clock step").
func TestGatewayUnsavedMovedStartPagesOffSessionAtOnce(t *testing.T) {
	g, path, now := pagingGatewayFixture(t)
	g.logout()
	n, p := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
	if err := pagingGatewayStep(t, g, path, now.Add(time.Hour), n, p); err != nil {
		t.Fatal(err)
	}
	writeErr := errors.New("disk full")
	failStateWrites(t, writeErr)
	for i := 0; i < 2; i++ {
		at := now.Add(time.Duration(i) * 5 * time.Minute)
		if err := pagingGatewayStep(t, g, path, at, n, p); !errors.Is(err, writeErr) {
			t.Fatal(err)
		}
		if len(n.alerts) != i+1 || len(p.alerts) != i+1 {
			t.Fatalf("moved start: ntfy=%d pushover=%d, want %d each", len(n.alerts), len(p.alerts), i+1)
		}
	}
}

// Without a durable restart baseline a non-active unit could stay on
// its first sample forever (server.md, "The Gateway is logged out").
func TestGatewayUnsavedRestartBaseline(t *testing.T) {
	for _, tc := range []struct {
		name, state        string
		active, fail, page bool
	}{
		{"first", "", false, true, true},
		{"counter fell", `{"restarts":9,"baseline":8}`, false, true, true},
		{"invalid", `{"restarts":1,"baseline":8}`, false, true, true},
		{"missing baseline", `{"restarts":1}`, false, true, true},
		{"active", "", true, true, false},
		{"active reset", `{"restarts":9,"baseline":8}`, true, true, false},
		{"valid below threshold", `{"restarts":1,"baseline":1}`, false, true, false},
		{"saved", "", false, false, false},
		{"saved reset", `{"restarts":9,"baseline":8}`, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, path, start := pagingGatewayFixture(t)
			if tc.state != "" {
				if err := os.WriteFile(path, []byte(tc.state), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var fault error
			if tc.fail {
				fault = errors.New("disk full")
				failStateWrites(t, fault)
			}
			p := &policyRecorder{channel: "pushover"}
			sched, err := gatewayScheduleFrom(func(string) string { return "" })
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				at := start.Add(time.Duration(i) * 5 * time.Minute)
				sample := func() (gatewayUnitSample, error) {
					return gatewayUnitSample{active: tc.active, restarts: 1 + i}, nil
				}
				err := gatewayStep(path, gatewayJournalChecker(g.path(), nil), sample, "synthetic", sched, nil, "", nil, []sender{p}, nil, func() time.Time { return at }, &pagingPolicy{after: 30 * time.Minute})
				if !errors.Is(err, fault) {
					t.Fatalf("firing %d: got %v, want %v", i, err, fault)
				}
				want := 0
				if tc.page {
					want = i + 1
				}
				if len(p.alerts) != want {
					t.Fatalf("firing %d: got %d pages, want %d", i, len(p.alerts), want)
				}
				if tc.page && (!strings.HasPrefix(p.alerts[i].Title, "State not saved. Acknowledge by hand.") || !strings.Contains(p.alerts[i].Body, "restart baseline")) {
					t.Fatalf("missing save warning or restart evidence: %+v", p.alerts[i])
				}
			}
		})
	}
}

// The cursor write also saves the corrected start. A subsequent write
// failure cannot erase that evidence (server.md, "After a clock step").
func TestGatewaySavedClockCorrectionKeepsGrace(t *testing.T) {
	g, path, now := pagingGatewayFixture(t)
	g.logout()
	p := &policyRecorder{channel: "pushover"}
	if err := pagingGatewayStep(t, g, path, now.Add(time.Hour), p); err != nil {
		t.Fatal(err)
	}
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	writeErr := errors.New("disk full")
	writes := 0
	syncFile = func(f *os.File) error {
		if f.Name() != filepath.Dir(path) {
			writes++
		}
		if writes > 1 {
			return writeErr
		}
		return saved(f)
	}
	if err := pagingGatewayStep(t, g, path, now, p); !errors.Is(err, writeErr) {
		t.Fatal(err)
	}
	h, err := loadHostGateway(path)
	if err != nil || h.Since == nil || !h.Since.Equal(now) || len(p.alerts) != 0 {
		t.Fatalf("saved start=%v, err=%v, pages=%d, want corrected start with grace", h.Since, err, len(p.alerts))
	}
}

// A step can put the clock between the saved start and the first page.
// A previously delivered page has already passed both initial waits
// (alerts-and-dashboard.md, "Paging invariant").
func TestGatewayUnsavedDeliveryCorrectionDoesNotRestartInitialWaits(t *testing.T) {
	g, path, start := pagingGatewayFixture(t)
	g.logout()
	p := &policyRecorder{channel: "pushover"}
	for _, at := range []time.Time{start, start.Add(30 * time.Minute)} {
		if err := pagingGatewayStep(t, g, path, at, p); err != nil {
			t.Fatal(err)
		}
	}
	writeErr := errors.New("disk full")
	failStateWrites(t, writeErr)
	for i, mins := range []int{5, 15} {
		at := start.Add(time.Duration(mins) * time.Minute)
		if err := pagingGatewayStep(t, g, path, at, p); !errors.Is(err, writeErr) {
			t.Fatal(err)
		}
		if len(p.alerts) != i+2 {
			t.Errorf("minute %d: got %d pages, want %d", mins, len(p.alerts), i+2)
		}
	}
}

// Losing the start only waives elapsed-time tests. It cannot lift a
// window or the session restriction (alerts-and-dashboard.md, "Paging invariant").
func TestGatewayUnsavedStartRespectsHolds(t *testing.T) {
	windows, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["daily"],"start":"17:00","end":"19:00","zone":"America/New_York"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	g, path, start := pagingGatewayFixture(t)
	g.logout()
	writeErr := errors.New("disk full")
	failStateWrites(t, writeErr)
	for _, tc := range []struct {
		name     string
		at       time.Time
		policy   pagingPolicy
		window   func() time.Time
		wantNtfy int
	}{
		{"session", start, pagingPolicy{session: true}, nil, 1},
		{"quiet", start, pagingPolicy{after: time.Hour, schedule: windows}, nil, 1},
		{"restart", tuesday(23, 50), pagingPolicy{after: time.Hour}, nil, 0},
		{"maintenance", start, pagingPolicy{after: time.Hour}, func() time.Time { return start.Add(time.Hour) }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, p := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
			sample := func() (gatewayUnitSample, error) { return gatewayUnitSample{active: true}, nil }
			delay := tc.policy.after
			err := gatewayStep(path, gatewayJournalChecker(g.path(), nil), sample, "synthetic", sched, tc.window, "", nil, []sender{n, p}, nil, func() time.Time { return tc.at }, &tc.policy)
			if !errors.Is(err, writeErr) || len(n.alerts) != tc.wantNtfy || len(p.alerts) != 0 || tc.policy.after != delay {
				t.Fatalf("err=%v ntfy=%d pushover=%d delay=%s", err, len(n.alerts), len(p.alerts), tc.policy.after)
			}
		})
	}
}

// The scheduled hold may end early. A correction lost on every reload
// must not keep resetting the delay (alerts-and-dashboard.md, "Paging invariant").
func TestGatewayUnsavedEscalationAfterWindowRemoval(t *testing.T) {
	windows, err := report.ParseIBKRSchedule([]byte(`{"windows":[{"days":["daily"],"start":"17:00","end":"19:00","zone":"America/New_York"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	g, path, sixPM := pagingGatewayFixture(t)
	g.logout()
	p := &policyRecorder{channel: "pushover"}
	policy := &pagingPolicy{after: 30 * time.Minute, schedule: windows}
	step := func(at time.Time, fault error, want int) {
		t.Helper()
		err := gatewaySaveStep(t, g, path, at, policy, p)
		if !errors.Is(err, fault) {
			t.Fatalf("%s: got %v, want %v", at, err, fault)
		}
		if len(p.alerts) != want {
			t.Errorf("%s: got %d Pushover pages, want %d", at.Format("15:04"), len(p.alerts), want)
		}
	}
	step(sixPM.Add(-65*time.Minute), nil, 0)
	step(sixPM.Add(-55*time.Minute), nil, 0)
	saved := syncFile
	fault := errors.New("disk full")
	failStateWrites(t, fault)
	step(sixPM.Add(-35*time.Minute), fault, 0)
	policy.schedule = report.IBKRSchedule{}
	step(sixPM.Add(-30*time.Minute), fault, 1)
	step(sixPM, fault, 2)
	syncFile = saved
	step(sixPM.Add(5*time.Minute), nil, 2)
	step(sixPM.Add(35*time.Minute), nil, 3)
}

// Exercise the unit and journal checks against the same durable record
// on each firing (server.md, "The Gateway is logged out").
func gatewaySaveStep(t *testing.T, g standInGateway, path string, at time.Time, policy *pagingPolicy, senders ...sender) error {
	t.Helper()
	sched, err := gatewayScheduleFrom(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return gatewayStep(path, gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"}), gatewayUnitSampler(filepath.Join(g.dir, "systemctl")),
		"synthetic", sched, nil, "", nil, senders, nil, func() time.Time { return at }, policy)
}

// A failed baseline save alone cannot establish logout, even when it
// opens an emergency (server.md, "The Gateway is logged out").
func TestGatewayPrecautionaryPhoneInstruction(t *testing.T) {
	g, path, at := pagingGatewayFixture(t)
	g.unit(0, "reloading", "running")
	phone, _, po, closeServer := emergency(t)
	defer closeServer()
	po.answer(200, pushoverOK)
	n := &policyRecorder{channel: "ntfy"}
	fault := errors.New("disk full")
	failFirstGatewayWrites(t, 2, fault)
	if err := gatewaySaveStep(t, g, path, at, &pagingPolicy{}, n, phone); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	if err := gatewaySaveStep(t, g, path, at.Add(time.Hour), &pagingPolicy{}, n, phone); err != nil {
		t.Fatal(err)
	}
	got := po.received()
	if len(got) != 2 || len(n.alerts) != 2 {
		t.Fatalf("got %d phone pages and %d notices, want initial and reminder", len(got), len(n.alerts))
	}
	for i, form := range got {
		msg := form.Get("message")
		if form.Get("priority") != "2" || !strings.Contains(msg, report.GatewayKey("synthetic")) ||
			!strings.Contains(form.Get("title"), "IB Gateway may be failing to start") ||
			!strings.Contains(msg, "Check the Gateway unit and login before taking action.") {
			t.Errorf("unsafe precautionary page: %s", msg)
		}
		for _, unsafe := range []string{"is logged out", "has been logged out", "keeps failing to start", "systemctl restart", "login-failures", "IBKR's website"} {
			if strings.Contains(msg+n.alerts[i].Body, unsafe) {
				t.Errorf("precaution contains %q", unsafe)
			}
		}
	}
}

// A precaution must never replace the guarded remedy for a lost link
// (server.md, "Gateway healer").
func TestGatewayPrecautionKeepsUnreachableRemedy(t *testing.T) {
	g, path, at := pagingGatewayFixture(t)
	g.unit(0, "reloading", "running")
	g.adapter(stamp(at.Add(-5*time.Minute), linkLost))
	p := &policyRecorder{channel: "pushover"}
	fault := errors.New("disk full")
	failStateWrites(t, fault)
	if err := gatewaySaveStep(t, g, path, at, &pagingPolicy{}, p); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	if len(p.alerts) != 1 || !strings.Contains(pushoverMessage(p.alerts[0]), "Do not restart the Gateway") ||
		strings.Contains(p.alerts[0].Body, "keeps failing to start") {
		t.Fatalf("unconfirmed start failure with a lost link: %+v", p.alerts)
	}
}

// Fail file sync before rename, then let later saves in the same firing succeed.
func failFirstGatewayWrites(t *testing.T, count int, fault error) {
	t.Helper()
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if count > 0 {
			count--
			return fault
		}
		return saved(f)
	}
}

// The last write can save the corrected timestamp even when the channel
// cannot yet take a reminder (server.md, "After a clock step").
func TestGatewayLateSaveOfIneligibleDelivery(t *testing.T) {
	g, path, _ := pagingGatewayFixture(t)
	g.logout()
	p := &policyRecorder{channel: "pushover"}
	step := func(at time.Time, fault error, want int) {
		t.Helper()
		if err := gatewaySaveStep(t, g, path, at, &pagingPolicy{session: true}, p); !errors.Is(err, fault) {
			t.Fatal(err)
		}
		if len(p.alerts) != want {
			t.Errorf("%s: got %d pages, want %d", at.Format("15:04"), len(p.alerts), want)
		}
	}
	step(tuesday(4, 30), nil, 0)
	step(tuesday(5, 40), nil, 1)
	fault := errors.New("disk full")
	failFirstGatewayWrites(t, 2, fault)
	step(tuesday(5, 25), fault, 1)
	step(tuesday(5, 30), nil, 1)
	step(tuesday(6, 25), nil, 2)
}

// A stop after the session cursor write must leave the two-quiet-sample
// recovery replayable (server.md, "The Gateway is logged out").
func TestGatewayRestartAfterQuietCursorSave(t *testing.T) {
	g, path, at := pagingGatewayFixture(t)
	g.ibc()
	g.unit(0, "reloading", "running")
	p := &gatewayIntentSender{policyRecorder: policyRecorder{channel: "incidents"}}
	step := func(minutes int) error {
		return gatewaySaveStep(t, g, path, at.Add(time.Duration(minutes)*time.Minute), nil, p)
	}
	fault := errors.New("disk full")
	failFirstGatewayWrites(t, 2, fault)
	if err := step(0); !errors.Is(err, fault) || len(p.alerts) != 1 {
		t.Fatalf("opening page count=%d err=%v", len(p.alerts), err)
	}
	g.unit(0, "active", "running")
	if err := step(5); err != nil || len(p.resolutions) != 0 {
		t.Fatalf("first quiet sample: resolutions=%v err=%v", p.resolutions, err)
	}
	saved := syncFile
	func() {
		const stop = "stop after cursor save"
		defer func() {
			syncFile = saved
			if r := recover(); r != stop {
				t.Fatalf("expected stop after cursor save, got %v", r)
			}
		}()
		syncFile = func(f *os.File) error {
			if f.Name() == filepath.Dir(path) {
				panic(stop)
			}
			return saved(f)
		}
		_ = step(10)
	}()
	if err := step(65); err != nil {
		t.Fatal(err)
	}
	if len(p.alerts) != 1 || len(p.resolutions) != 1 || p.resolutions[0] != report.GatewayKey("synthetic") {
		t.Fatalf("after restart: pages=%d resolutions=%v, want one page and one resolution", len(p.alerts), p.resolutions)
	}
}

// A failed baseline save can overlap a completed login, but cannot
// displace an unresolved logout (server.md, "The Gateway is logged out").
func TestGatewayBaselineSaveDuringJournalOutage(t *testing.T) {
	for _, recovered := range []bool{true, false} {
		name := "unresolved logout"
		if recovered {
			name = "completed login"
		}
		t.Run(name, func(t *testing.T) {
			g, path, _ := pagingGatewayFixture(t)
			g.logout()
			g.unit(9, "active", "running")
			p := &policyRecorder{channel: "pushover"}
			step := func(at time.Time, fault error) {
				t.Helper()
				if err := gatewaySaveStep(t, g, path, at, &pagingPolicy{}, p); !errors.Is(err, fault) {
					t.Fatalf("%v: got %v, want %v", at, err, fault)
				}
			}
			step(tuesday(9, 0), nil)
			step(tuesday(9, 10), nil)
			if len(p.alerts) != 1 || !strings.Contains(p.alerts[0].Title, "is logged out") {
				t.Fatalf("opening logout page: %+v", p.alerts)
			}
			g.ibc() // The original logout has rotated away.
			if recovered {
				g.login(tuesday(10, 4))
			}
			g.unit(0, "reloading", "running")
			fault := errors.New("disk full")
			failFirstGatewayWrites(t, 2, fault)
			step(tuesday(10, 5), fault)
			h, err := loadHostGateway(path)
			if err != nil || h.StartFailing != recovered {
				t.Errorf("saved failing start=%v, want %v, err=%v", h.StartFailing, recovered, err)
			}
			g.unit(0, "active", "running")
			step(tuesday(10, 10), nil)
			if len(p.alerts) != 2 {
				t.Fatalf("want one hourly reminder, got %+v", p.alerts)
			}
			a := p.alerts[1]
			if recovered {
				if !strings.Contains(a.Title, "may be failing to start") || strings.Contains(pushoverMessage(a), "systemctl restart") {
					t.Errorf("unsafe reminder after login: %s", pushoverMessage(a))
				}
			} else if !strings.Contains(a.Title, "is logged out") || strings.Contains(a.Body, "keeps failing to start") {
				t.Errorf("lost logout evidence: %+v", a)
			}
		})
	}
}

// A failed unit check is still evidence on a precautionary reminder
// (server.md, "The Gateway is logged out").
func TestGatewayPrecautionReminderKeepsSampleFailure(t *testing.T) {
	g, path, at := pagingGatewayFixture(t)
	g.unit(0, "reloading", "running")
	p := &policyRecorder{channel: "ntfy"}
	fault := errors.New("disk full")
	failFirstGatewayWrites(t, 2, fault)
	if err := gatewaySaveStep(t, g, path, at, nil, p); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	g.flag("systemctl-fail", true)
	if err := gatewaySaveStep(t, g, path, at.Add(time.Hour), nil, p); err == nil {
		t.Fatal("expected a failed systemd sample")
	}
	if len(p.alerts) != 2 {
		t.Fatalf("got %d pages, want a page and reminder", len(p.alerts))
	}
	body := p.alerts[1].Body
	if !strings.Contains(body, "systemd could not be asked") || !strings.Contains(body, "two quiet checks") ||
		strings.Contains(body, "keeps failing to start") {
		t.Errorf("precautionary reminder lost evidence or asserted a failure: %s", body)
	}
}

// A routing or delivery write saves every moved clock, including those
// of channels still waiting to send (server.md, "After a clock step").
func TestGatewayLateSaveBoundsRemainingReminders(t *testing.T) {
	g, path, start := pagingGatewayFixture(t)
	g.logout()
	n, p := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
	for _, at := range []time.Time{start, start.Add(30 * time.Minute)} {
		if err := pagingGatewayStep(t, g, path, at, n, p); err != nil {
			t.Fatal(err)
		}
	}
	if len(n.alerts) != 1 || len(p.alerts) != 1 {
		t.Fatal("expected both channels to take the first page")
	}
	fault := errors.New("disk full")
	failFirstGatewayWrites(t, 2, fault)
	back := start.Add(20 * time.Minute)
	if err := pagingGatewayStep(t, g, path, back, n, p); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	check := func(wantN, wantP int) {
		t.Helper()
		if len(n.alerts) != wantN || len(p.alerts) != wantP {
			t.Fatalf("ntfy=%d pushover=%d, want %d and %d", len(n.alerts), len(p.alerts), wantN, wantP)
		}
	}
	check(2, 1)
	if err := pagingGatewayStep(t, g, path, back.Add(time.Hour-time.Second), n, p); err != nil {
		t.Fatal(err)
	}
	check(2, 1)
	if err := pagingGatewayStep(t, g, path, back.Add(time.Hour), n, p); err != nil {
		t.Fatal(err)
	}
	check(3, 2)
}

func TestGatewayRoutingSaveBoundsMovedReminder(t *testing.T) {
	now := tuesday(14, 0)
	a := report.GatewayLoggedOutAlert("synthetic", now.Add(-time.Hour), now, "synthetic")
	p := &policyRecorder{channel: "pushover"}
	key := channelKey(p.name(), a.Key)
	seen := map[string]bool{key: true}
	sent := map[string]time.Time{key: now}
	writes := 0
	record := func() error {
		writes++
		return nil
	}
	if err := deliver([]sender{p}, a, seen, sent, map[string]int{}, now, time.Hour, record, &pagingPolicy{}, key); err != nil {
		t.Fatal(err)
	}
	if writes != 1 || len(p.alerts) != 0 {
		t.Fatalf("got %d writes and %d pages, want only a routing save", writes, len(p.alerts))
	}
}

// Reset notices share the logout key but bypass its grace
// (alerts-and-dashboard.md, "Paging invariant").
func TestGatewayMovedResetNoticeKeepsLogoutGrace(t *testing.T) {
	g, path, _ := pagingGatewayFixture(t)
	n, p := &policyRecorder{channel: "ntfy"}, &policyRecorder{channel: "pushover"}
	g.logout()
	if err := pagingGatewayStep(t, g, path, tuesday(0, 25), n, p); err != nil {
		t.Fatal(err)
	}
	wait := stamp(tuesday(0, 26), "gateway-start: reset wait: login refused at 00:26 ET; waiting")
	g.ibc(wait)
	if err := pagingGatewayStep(t, g, path, tuesday(0, 35), n, p); err != nil {
		t.Fatal(err)
	}
	if len(n.alerts) != 1 || n.alerts[0].Kind != report.KindGatewayResetWait || len(p.alerts) != 0 {
		t.Fatalf("want only an ntfy reset notice, got ntfy=%+v pushover=%+v", n.alerts, p.alerts)
	}
	g.ibc(wait, stamp(tuesday(0, 31), ibcStarting))
	fault := errors.New("disk full")
	failStateWrites(t, fault)
	for _, minute := range []int{32, 39, 40} {
		if err := pagingGatewayStep(t, g, path, tuesday(0, minute), n, p); !errors.Is(err, fault) {
			t.Fatal(err)
		}
		if minute < 40 && (loggedOutPages(n) != 0 || loggedOutPages(p) != 0) {
			t.Errorf("00:%d: premature logout pages ntfy=%d pushover=%d", minute, loggedOutPages(n), loggedOutPages(p))
		}
	}
	if loggedOutPages(p) != 1 {
		t.Errorf("want first Pushover logout at 00:40, got %d pages", loggedOutPages(p))
	}
}
