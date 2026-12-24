// Gateway adapter evidence cases, in journal order. Rules: docs/manual/server.md,
// "The Gateway is logged out"; ADR 0019, "Alerting". Loss must remain unrestored
// in the current invocation for at least three hours, including plain connects. A start
// ends the previous invocation's evidence; it does not itself prove recovery.
// Synthetic journals only; command and delivery stand-ins only record calls
// and return fixtures. Every row runs with IBC login and with a later logout.
//
// TestGatewayAdapterCurrentInvocation/<row>/{login,logout}
// Row                     Evidence          Login: open/keep/resolve  Logout: open/keep/resolve
// loss                    loss              no/no/yes+               yes/yes/no
// loss_rest               loss,rest         no/no/yes                yes/yes/no
// loss_conn               loss,conn         no/no/yes+               yes/yes/no
// loss_start              loss,start        no/no/yes*               yes/yes/no
// loss_start_conn         loss,start,conn   no/no/yes                yes/yes/no
// loss_start_conn_loss    loss,start,conn,loss yes/yes/no             yes/yes/no
// loss_conn_loss          loss,conn,loss    yes/yes/no               yes/yes/no
//
// start = "ibkr adapter starting", conn = "ibkr link connected" (also the
// adapter's state=connected handshake), rest = existing restoration/reconciliation.
// loss_conn_loss keeps the FIRST loss time; loss_start_conn_loss uses the first
// loss of the NEW invocation. Plain connects never restart the three-hour clock.
// + The completed login is newer than every loss, so the loss is over.
// * Resolution uses a completed IBC login newer than the open incident; the
// existing positive-recovery requirement remains unchanged for a start alone.
package main

import (
	"strings"
	"testing"
	"time"
)

const (
	adapterStart = "host adapter[3]: ibkr adapter starting mode=paper client_id=11 sending=off ibapi=synthetic"
	adapterConn  = "host adapter[3]: ibkr link connected client_id=11"
)

func TestGatewayAdapterCurrentInvocation(t *testing.T) {
	cases := []struct {
		name   string
		events []string
		lost   bool
	}{
		{"loss", []string{linkLost}, true},
		{"loss_rest", []string{linkLost, linkUp}, false},
		{"loss_conn", []string{linkLost, adapterConn}, true},
		{"loss_start", []string{linkLost, adapterStart}, false},
		{"loss_start_conn", []string{linkLost, adapterStart, adapterConn}, false},
		{"loss_start_conn_loss", []string{linkLost, adapterStart, adapterConn, linkLost}, true},
		{"loss_conn_loss", []string{linkLost, adapterConn, linkLost}, true},
	}
	for _, tc := range cases {
		for _, ibcState := range []string{"login", "logout"} {
			t.Run(tc.name+"/"+ibcState, func(t *testing.T) {
				g := newStandInGateway(t)
				g.adapter(stamp(tuesday(6, 0), linkLost))
				r := &relay{sent: map[string][]string{}}
				existing := t.TempDir()
				for _, at := range []time.Time{tuesday(10, 0), tuesday(10, 10)} {
					if err := gatewayRun(t, r, existing, g.path(), "boost", at); err != nil {
						t.Fatal(err)
					}
				}
				if gatewayPages(r) != 2 {
					t.Fatal("initial loss did not open one Gateway incident on both channels")
				}
				g.login(tuesday(10, 20))
				if ibcState == "logout" {
					g.ibc(stamp(tuesday(10, 20), ibcCompleted), stamp(tuesday(10, 21), "host ibc[1]: LoginState is LOGGED_OUT"))
				}
				lines := []string{stamp(tuesday(5, 0), adapterStart), stamp(tuesday(6, 0), tc.events[0])}
				for i, event := range tc.events[1:] {
					lines = append(lines, stamp(tuesday(10, 21+i), event))
				}
				g.adapter(lines...)
				filtered, err := journalQuery(g.path(), "ti-adapter-boost.service", linkEvent)
				if err != nil {
					t.Fatal(err)
				}
				since, _, _, _, err := lostSince(filtered, tuesday(13, 30))
				if err != nil {
					t.Fatal(err)
				}
				var wantSince time.Time
				if tc.lost {
					wantSince = tuesday(6, 0)
					if tc.name == "loss_start_conn_loss" {
						wantSince = tuesday(10, 23)
					}
				}
				if !since.Equal(wantSince) {
					t.Errorf("since = %v, want first loss %v", since, wantSince)
				}
				ev, err := gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"})(tuesday(13, 30))
				if err != nil {
					t.Fatal(err)
				}
				// The login at 10:20 outdates a loss reported only before it.
				stands := tc.lost && (ibcState == "logout" || strings.HasSuffix(tc.name, "conn_loss"))
				wantOut := stands || ibcState == "logout"
				if ev.out != wantOut {
					t.Errorf("current-invocation outage = %v, want %v: %s", ev.out, wantOut, ev.said)
				}
				if strings.Contains(ev.said, "ti-adapter-boost.service has reported") != stands {
					t.Errorf("adapter loss evidence must stand = %v: %s", stands, ev.said)
				}
				if ev.ibkrUnreachable != (stands && ibcState == "login") {
					t.Errorf("IBKR-unreachable wording = %v, want %v", ev.ibkrUnreachable, stands && ibcState == "login")
				}
				if err := gatewayRun(t, r, existing, g.path(), "boost", tuesday(13, 30)); err != nil {
					t.Fatal(err)
				}
				wantResolves := 1
				if wantOut {
					wantResolves = 0
				}
				if got := resolvesOf(r); got != wantResolves {
					t.Errorf("existing incident: resolves = %d, want %d", got, wantResolves)
				}
				fresh := &relay{sent: map[string][]string{}}
				dir := t.TempDir()
				for _, at := range []time.Time{tuesday(13, 30), tuesday(13, 40)} {
					if err := gatewayRun(t, fresh, dir, g.path(), "boost", at); err != nil {
						t.Fatal(err)
					}
				}
				wantPages := 0
				if wantOut {
					wantPages = 2
				}
				if got := gatewayPages(fresh); got != wantPages {
					t.Errorf("new incident: pages = %d, want %d", got, wantPages)
				}
			})
		}
	}
}

// The three-hour clock survives plain connects and repeated losses; only a new
// invocation, restoration or reconciliation ends loss evidence (docs/manual/server.md,
// "The Gateway is logged out"; ADR 0019, "Alerting").
func TestGatewayAdapterLossClock(t *testing.T) {
	for name, boundary := range map[string]string{
		"connected": adapterConn, "handshake": linkHandshake, "start": adapterStart,
		"restored": linkUp, "reconciled": linkReconciled,
	} {
		for _, code := range []string{"1100", "2110"} {
			t.Run(name+"/"+code, func(t *testing.T) {
				g := newStandInGateway(t)
				loss := strings.ReplaceAll(linkLost, "2110", code)
				g.adapter(stamp(tuesday(6, 0), loss), stamp(tuesday(7, 0), boundary),
					stamp(tuesday(8, 0), loss), stamp(tuesday(8, 30), loss))
				wantSince := tuesday(8, 0)
				if name == "connected" || name == "handshake" {
					wantSince = tuesday(6, 0)
				}
				check := gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"})
				for _, offset := range []time.Duration{-time.Second, 0} {
					ev, err := check(wantSince.Add(3*time.Hour + offset))
					if err != nil {
						t.Fatal(err)
					}
					if ev.out != (offset == 0) {
						t.Errorf("at three hours %+v: outage = %v, want %v", offset, ev.out, offset == 0)
					}
					if ev.out && !strings.Contains(ev.said, stamp(wantSince, loss)) {
						t.Errorf("loss must begin at first unrestored loss: %s", ev.said)
					}
				}
			})
		}
	}
}

// Neither a new invocation nor an API handshake is proof
// of IBKR recovery (docs/manual/server.md, "The Gateway is logged out";
// ADR 0019, "Alerting"). Journal order, not wall-clock order, sets invocation.
func TestGatewayAdapterStartAndHandshakeRecoveryEvidence(t *testing.T) {
	for name, boundary := range map[string]string{"start": adapterStart, "connected": adapterConn, "handshake": linkHandshake} {
		t.Run(name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.login(tuesday(5, 0))
			g.adapter(stamp(tuesday(6, 0), linkLost), stamp(tuesday(5, 30), boundary))
			ev, err := gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"})(tuesday(14, 0))
			if err != nil {
				t.Fatal(err)
			}
			if ev.out != (name != "start") || !ev.recoveredAt.Equal(tuesday(5, 0)) {
				t.Fatalf("only a start ends loss; neither event invents recovery: %+v", ev)
			}
		})
	}
}

// Only IBC's own completion line is a completed login: the whole message,
// after journalctl's "<time> <host> <ident>[<pid>]: " prefix, is
// "IBC: Login has completed", optionally after IBC's date and time stamp, the
// rule the healer applies (docs/manual/server.md, "Gateway healer" and "The
// Gateway is logged out"). A line that only mentions the phrase is still an
// IBC event that is not a login, so as the newest event it keeps the
// logged-out page raised and open (ADR 0019, "Alerting").
func TestOnlyIBCsWholeCompletionLineIsALogin(t *testing.T) {
	cases := []struct {
		name, line string
		login      bool
	}{
		{"quoted mention", `host ibc[1]: waiting for "IBC: Login has completed"`, false},
		{"negated diagnostic", "host ibc[1]: Login failed: never received IBC: Login has completed", false},
		{"no IBC prefix", "host ibc[1]: Login has completed", false},
		{"no message boundary", "host IBC: Login has completed", false},
		{"timestamped completion", "host ibc[1]: 2026-11-20 13:05:45:805 IBC: Login has completed", true},
		{"plain completion", "host ibc[1]: IBC: Login has completed", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newStandInGateway(t)
			g.ibc(stamp(tuesday(13, 0), tc.line))
			ev, err := gatewayJournalChecker(g.path(), []string{"ti-adapter-boost.service"})(tuesday(14, 0))
			if err != nil {
				t.Fatal(err)
			}
			if ev.out == tc.login {
				t.Fatalf("newest IBC event %q: out = %v, want %v (%s)", tc.line, ev.out, !tc.login, ev.said)
			}

			r := &relay{sent: map[string][]string{}}
			g.logout()
			dir := t.TempDir()
			for _, minute := range []int{0, 5, 10, 15} {
				if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, minute)); err != nil {
					t.Fatal(err)
				}
			}
			if gatewayPages(r) != 2 {
				t.Fatalf("%d pages for a logged-out Gateway, want 1 per channel", gatewayPages(r))
			}
			g.ibc(stamp(tuesday(0, 0), ibcRefused), stamp(tuesday(14, 20), tc.line))
			for _, minute := range []int{20, 25} {
				if err := gatewayRun(t, r, dir, g.path(), "boost", tuesday(14, minute)); err != nil {
					t.Fatal(err)
				}
			}
			want := 0
			if tc.login {
				want = 1
			}
			if got := resolvesOf(r); got != want {
				t.Fatalf("newest IBC event %q: %d resolves of the logged-out page, want %d", tc.line, got, want)
			}
		})
	}
}

// A line that only mentions the completion phrase after a refused-login reset
// wait is not a login, so it does not supersede the wait: the grace still
// counts from the reset night's end (docs/manual/server.md, "The retry is
// bounded").
func TestAMentionOfTheCompletionPhraseDoesNotSupersedeAResetWait(t *testing.T) {
	night := func(h, m int) time.Time { return time.Date(2024, time.January, 3, h, m, 0, 0, newYork) }
	g := newStandInGateway(t)
	g.ibc(stamp(night(-1, 0), ibcCompleted), stamp(night(-1, 50), ibcRefused),
		stamp(night(-1, 50), "host gateway-start[1]: gateway-start: reset wait: login refused at 23:50 ET inside IBKR's nightly reset hour; waiting 15m until 00:05 ET"),
		stamp(night(-1, 55), `host ibc[1]: waiting for "IBC: Login has completed"`))
	ev, err := gatewayJournalChecker(g.path(), nil)(night(0, 30))
	if err != nil {
		t.Fatal(err)
	}
	if !ev.out {
		t.Fatalf("a mention of the completion phrase counted as a login: %s", ev.said)
	}
	if !ev.resetEnd.Equal(night(1, 0)) {
		t.Fatalf("resetEnd = %v, want the reset night's end %v", ev.resetEnd, night(1, 0))
	}
}
