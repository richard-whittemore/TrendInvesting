package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A completed login proves that the Gateway reached IBKR, so a loss an adapter
// reported only before it is over (docs/manual/server.md, "The Gateway is
// logged out"). Every doubt about the order keeps the loss. Synthetic journals
// only.

const boostAdapter = "ti-adapter-boost.service"

func lossOf(code string) string { return strings.ReplaceAll(linkLost, "2110", code) }

func TestALossOlderThanTheNewestLoginIsNotAnOutage(t *testing.T) {
	login := tuesday(10, 0)
	for _, code := range []string{"1100", "2110"} {
		for _, tc := range []struct {
			name  string
			lines []string
			out   bool
			since time.Time // the loss an outage is timed from
		}{
			{"before the login", []string{stamp(tuesday(6, 0), lossOf(code))}, false, time.Time{}},
			{"a second before the login", []string{stamp(login.Add(-time.Second), lossOf(code))}, false, time.Time{}},
			{"repeated before the login, reconnected after it", []string{stamp(tuesday(6, 0), lossOf(code)), stamp(tuesday(6, 5), lossOf(code)), stamp(tuesday(10, 1), linkHandshake)}, false, time.Time{}},
			{"at the login", []string{stamp(login, lossOf(code))}, true, login},
			{"a second after the login", []string{stamp(login.Add(time.Second), lossOf(code))}, true, login.Add(time.Second)},
			// Without a restoration in one invocation the loss is one loss: a
			// login that did not hold must not restart the three-hour clock.
			{"before and after the login", []string{stamp(tuesday(6, 0), lossOf(code)), stamp(tuesday(10, 5), lossOf(code))}, true, tuesday(6, 0)},
			{"before the login, after it in a new invocation", []string{stamp(tuesday(6, 0), lossOf(code)), stamp(tuesday(10, 1), adapterStart), stamp(tuesday(10, 5), lossOf(code))}, true, tuesday(10, 5)},
		} {
			t.Run(code+"/"+tc.name, func(t *testing.T) {
				g := newStandInGateway(t)
				g.login(login)
				g.adapter(tc.lines...)
				check := gatewayJournalChecker(g.path(), []string{boostAdapter})
				ev, err := check(tuesday(14, 0))
				if err != nil {
					t.Fatal(err)
				}
				if ev.out != tc.out {
					t.Fatalf("outage = %v, want %v: %s", ev.out, tc.out, ev.said)
				}
				if tc.out && !strings.Contains(ev.said, stamp(tc.since, lossOf(code))) {
					t.Errorf("the outage is not timed from the loss at %s: %s", tc.since, ev.said)
				}
			})
		}
	}
}

// The whole firing: the page and its reminders end at the login although the
// stopped adapter's last line is still the loss, and a later loss pages anew.
func TestAStoppedAdaptersOldLossStopsRemindingAfterTheLogin(t *testing.T) {
	g := newStandInGateway(t)
	g.adapter(stamp(tuesday(6, 0), lossOf("1100")))
	r, dir := &relay{sent: map[string][]string{}}, t.TempDir()
	fire := func(h, m int) {
		t.Helper()
		if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(h, m)); err != nil {
			t.Fatal(err)
		}
	}
	fire(9, 0)
	fire(9, 10)
	if got := gatewayPages(r); got != 2 {
		t.Fatalf("pages = %d, want one on each channel", got)
	}
	g.login(tuesday(9, 20))
	fire(9, 25)
	if got := resolvesOf(r); got != 1 {
		t.Fatalf("resolves = %d, want 1 at the login", got)
	}
	for h := 10; h < 14; h++ {
		fire(h, 30)
	}
	if got := gatewayPages(r); got != 2 {
		t.Fatalf("pages = %d: the old loss paged again after the login", got)
	}
	g.adapter(stamp(tuesday(6, 0), lossOf("1100")), stamp(tuesday(13, 40), lossOf("1100")))
	fire(13, 45)
	fire(13, 55)
	if got := gatewayPages(r); got != 4 {
		t.Fatalf("pages = %d, want a new page on each channel for the loss after the login", got)
	}
}

// Only a login that is IBC's newest event, readable and not ahead of the clock
// outdates a loss.
func TestWithoutATrustworthyNewestLoginAnOldLossStillStands(t *testing.T) {
	now := tuesday(14, 0)
	for name, ibc := range map[string][]string{
		"no login event":          nil,
		"logged out since":        {stamp(tuesday(10, 0), ibcCompleted), stamp(tuesday(10, 5), ibcRefused)},
		"restarted since":         {stamp(tuesday(10, 0), ibcCompleted), stamp(tuesday(10, 5), ibcStarting)},
		"login ahead":             {stamp(now.Add(time.Hour), ibcCompleted)},
		"reset wait ahead":        {stamp(tuesday(10, 0), ibcCompleted), stamp(now.Add(time.Hour), "host gateway-start[1]: gateway-start: reset wait: login refused at 00:10 ET")},
		"login older by its date": {stamp(tuesday(10, 0), ibcCompleted), stamp(tuesday(5, 0), ibcCompleted)},
	} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.ibc(ibc...)
			g.adapter(stamp(tuesday(6, 0), lossOf("1100")))
			ev, err := gatewayJournalChecker(g.path(), []string{boostAdapter})(now)
			if err != nil {
				t.Fatal(err)
			}
			if !ev.out || !strings.Contains(ev.said, boostAdapter+" has reported IBKR's servers lost") {
				t.Fatalf("the old loss was silenced: %+v", ev)
			}
		})
	}
}

// A login line whose time cannot be read fails the firing, which is reported as
// a failed reporter unit, and leaves an open outage open: never a resolution.
func TestAnUnreadableLoginTimeFailsTheFiringAndResolvesNothing(t *testing.T) {
	g := newStandInGateway(t)
	g.adapter(stamp(tuesday(6, 0), lossOf("1100")))
	r, dir := &relay{sent: map[string][]string{}}, t.TempDir()
	for _, m := range []int{0, 10} {
		if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(10, m)); err != nil {
			t.Fatal(err)
		}
	}
	g.ibc("not-a-time " + ibcCompleted)
	if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(10, 20)); err == nil || !strings.Contains(err.Error(), "login time") {
		t.Fatalf("err = %v, want the unreadable login time", err)
	}
	if got := resolvesOf(r); got != 0 {
		t.Fatalf("resolves = %d, want none", got)
	}
}

// Each Gateway's login outdates only the losses of the adapters it serves
// (docs/manual/server.md, "The Traditional IRA's Gateway").
func TestOneGatewaysLoginNeverSilencesAnotherAccountsLoss(t *testing.T) {
	const iraAdapter = "ti-adapter@trad-ira.service"
	ira := gatewayTarget{instance: "trad-ira"}
	for _, newerIsIRA := range []bool{false, true} {
		g := newStandInGateway(t)
		joint, own := tuesday(10, 0), tuesday(5, 0)
		if newerIsIRA {
			joint, own = own, joint
		}
		g.login(joint)
		g.write(ira.unit(), stamp(own, ibcCompleted))
		g.adapter(stamp(tuesday(6, 0), lossOf("1100")))
		g.write(iraAdapter, stamp(tuesday(6, 0), lossOf("1100")))
		jointEv, err := gatewayJournalChecker(g.path(), []string{boostAdapter})(tuesday(14, 0))
		if err != nil {
			t.Fatal(err)
		}
		iraEv, err := gatewayJournalChecker(g.path(), []string{iraAdapter}, ira)(tuesday(14, 0))
		if err != nil {
			t.Fatal(err)
		}
		if jointEv.out != newerIsIRA || iraEv.out == newerIsIRA {
			t.Errorf("IRA logged in last = %v: joint outage = %v, IRA outage = %v", newerIsIRA, jointEv.out, iraEv.out)
		}
	}
}

// A stopped adapter is reported by its own failed-unit page (docs/manual/
// server.md, "The Gateway is logged out"), whatever its Gateway's login says.
func TestAFailedAdapterIsStillPagedWhenItsOldLossIsOutdated(t *testing.T) {
	g := newStandInGateway(t)
	g.login(tuesday(10, 0))
	g.adapter(stamp(tuesday(6, 0), lossOf("1100")))
	ev, err := gatewayJournalChecker(g.path(), []string{boostAdapter})(tuesday(14, 0))
	if err != nil || ev.out {
		t.Fatalf("the old loss still counts: %+v, %v", ev, err)
	}
	g.write("systemctl-raw", "NRestarts=0", "ActiveState=failed", "SubState=failed", "InvocationID=0123456789abcdef0123456789abcdef")
	r, dir := &relay{sent: map[string][]string{}}, t.TempDir()
	// The stand-in answers for every unit, so only the adapter is asked about.
	_ = gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, 0), "-gateway-owner", "", "-units", boostAdapter, "-unit-state", filepath.Join(dir, "unit-failures.json"))
	if n := count(r.to(pdHost), "unit-failed:"+boostAdapter); n != 1 {
		t.Fatalf("failed-unit pages = %d, want 1", n)
	}
}
