package targetweight_test

import (
	"math"
	"slices"
	"testing"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight/boost"
)

// The rule these tests pin: a day the exchange cancelled is no session, so
// the market-data step writes Boost nothing for it and Boost, which reads no
// calendar, sees the next session follow the one before (ADR 0026, point 5;
// docs/manual/boost.md, "A day the exchange cancels"). RSI(2) and both means
// count completed bars, never calendar days. Nothing is withheld and no gap
// is recorded, unlike a session that closed without SPY's bar.

func TestBoostDecidesAcrossACancelledDayAsIfItWereNoSession(t *testing.T) {
	// Session 12 is an ordinary day with no boost on; 16 enters, so 17 is the
	// day its order would have traded and 18 is inside the boost.
	for name, cancelled := range map[string]map[int]bool{
		"one day":                       {12: true},
		"two days running":              {12: true, 13: true},
		"the day after the entry":       {17: true},
		"a day while the boost is on":   {18: true},
		"the first day after the start": {1: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts := options{cancelled: cancelled}
			r := simulate(t, opts)
			want := expectedReadings(t, syntheticCloses(), cancelled)
			decided := targets(t, r.decisions)
			if len(decided) != len(want)-len(cancelled) {
				t.Fatalf("%d decisions, want one for each of the %d days that traded", len(decided), len(want)-len(cancelled))
			}
			cfg := testConfiguration().Boost
			rule := boost.Parameters{RSIPeriod: cfg.RSIPeriod, RSIEntry: cfg.RSIEntry, TrendDays: cfg.TrendDays, ExitSMA: cfg.ExitSMA}
			next, latched := 0, false
			wantOrders := []string{decisionTag(0)} // the first purchase, then one at each change of the latch
			for i, w := range want {
				if cancelled[i] {
					continue
				}
				d := decided[next]
				next++
				if !d.SessionPeriodEnd.Equal(sessionEnd(i)) || d.Outcome != event.TargetsOutcomeDecided {
					t.Fatalf("decision for %s: %s %s, want %s decided", d.SessionPeriodEnd, d.Outcome, d.Detail, sessionEnd(i))
				}
				if d.Boost.RSI != w.RSI || d.Boost.TrendMean != w.TrendMean || d.Boost.ExitMean != w.ExitMean {
					t.Errorf("session %d: readings %+v, want those over the bars received %+v", i, d.Boost, w)
				}
				if len(d.Boost.GapSessions) != 0 {
					t.Errorf("session %d: gap sessions %v for a day that was no session", i, d.Boost.GapSessions)
				}
				after := rule.Next(latched, w)
				if d.Boost.LatchedBefore != latched || d.Boost.LatchedAfter != after {
					t.Errorf("session %d: latch %v to %v, want %v to %v", i, d.Boost.LatchedBefore, d.Boost.LatchedAfter, latched, after)
				}
				if after != latched {
					wantOrders = append(wantOrders, decisionTag(i))
				}
				latched = after
			}
			var orders []string
			for _, o := range planned(t, r.decisions) {
				orders = append(orders, o.Tag)
			}
			if len(wantOrders) != 3 || !slices.Equal(orders, wantOrders) {
				t.Errorf("orders planned by %v, want the first purchase, the entry and the exit: %v", orders, wantOrders)
			}
			assertByteIdenticalAndReplays(t, opts)
		})
	}
}

// TestSyntheticGoldenBoostCancelledDay is hand-computed: closes rise 4 a
// session from 100 to 140 (sessions 0 to 10), fall to 136 (11), day 12 is
// cancelled, then 139 (13). With RSI(2)'s k = 1/2, session 11 leaves gain 2
// and loss 2; the next bar's change is 139 - 136 = +3, so gain 2.5, loss 1
// and RSI = 100 - 100 / 3.5 = 500/7. The 3-bar exit mean is
// (140 + 136 + 139) / 3 = 415/3, and the 10-bar trend mean of 112, 116, ...,
// 140, 136, 139 is 1283 / 10 = 128.3. Counting calendar days instead would
// take in a close for day 12 or drop one early.
func TestSyntheticGoldenBoostCancelledDay(t *testing.T) {
	closes := make([]float64, 0, 14)
	for i := range 11 {
		closes = append(closes, float64(100+4*i))
	}
	closes = append(closes, 136, 1, 139) // day 12's 1 is never fed
	decided := targets(t, simulate(t, options{closes: closes, cancelled: map[int]bool{12: true}}).decisions)
	d := decided[len(decided)-1]
	if !d.SessionPeriodEnd.Equal(sessionEnd(13)) || d.Outcome != event.TargetsOutcomeDecided || len(d.Boost.GapSessions) != 0 {
		t.Fatalf("last decision %+v, want session 13 decided with no gap", d)
	}
	if math.Abs(d.Boost.RSI-500.0/7) > 1e-9 || math.Abs(d.Boost.ExitMean-415.0/3) > 1e-9 || math.Abs(d.Boost.TrendMean-128.3) > 1e-9 {
		t.Errorf("RSI %v, exit mean %v, trend mean %v; want 500/7, 415/3 and 128.3", d.Boost.RSI, d.Boost.ExitMean, d.Boost.TrendMean)
	}
}
