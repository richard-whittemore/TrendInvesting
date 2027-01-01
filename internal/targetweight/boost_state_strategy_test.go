package targetweight

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
)

// staleRun reaches a deciding close whose accepted snapshot is a second
// before (early) or after (late) the close, so the handler withholds one
// stale-snapshot target (Handler.applySession, ADR 0030 §§1–2).
func staleRun(t *testing.T, f orderFixture, when string) *laterRun {
	t.Helper()
	r := f.approved(t, "first_holdings")
	bar := boostOpeningBar(t, r.Handler, "SPY")
	bar.Sequence = 3
	snap := editSnapshot(t, f.snapshot(t, r), func(p *event.AccountCashSnapshotPayload) {
		p.AsOf = refusalAt.Add(-time.Second)
		if when == "late" {
			p.AsOf = refusalAt.Add(time.Second)
		}
	})
	for _, in := range []event.Envelope{bar, snap, orderMark(t, r)} {
		if _, reason := r.commitBook(t, in); reason != "" {
			t.Fatal(reason)
		}
	}
	return r
}

// editTarget substitutes one field of the first decision's target and
// rehashes it, so only the builder can refuse it (ADR 0030 §1).
func editTarget(t *testing.T, edit func(*event.TargetsDecidedPayload)) orderFault {
	return func(_ *laterRun, s *StateResult) {
		var p event.TargetsDecidedPayload
		if len(s.Decisions) == 0 || json.Unmarshal(s.Decisions[0].Payload, &p) != nil {
			t.Fatal("no target to edit")
		}
		edit(&p)
		replaceOrderPayload(t, &s.Decisions[0], p)
	}
}

func TestBoostStrategyState(t *testing.T) {
	t.Run("latch/decided/dry", func(t *testing.T) {
		for _, tc := range []struct {
			name, want string
			edit       func(*event.TargetsDecidedPayload)
		}{
			{"latched_before", "target disagrees with the prior latch", func(p *event.TargetsDecidedPayload) { p.Boost.LatchedBefore = true }},
			{"in_force", "target disagrees with the prior target in force", func(p *event.TargetsDecidedPayload) { p.Boost.TargetInForce, p.Boost.TargetInForceSet = 0.5, true }},
			{"in_force_set", "target disagrees with the prior target in force", func(p *event.TargetsDecidedPayload) { p.Boost.TargetInForceSet = true }},
			{"gap_invented", "the Boost target lists gap sessions without missing-bar evidence", func(p *event.TargetsDecidedPayload) {
				p.Boost.GapSessions = []string{"2024-04-01"}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := dryBuy.start(t)
				failOrder(t, r, orderClose(t, r), tc.want, editTarget(t, tc.edit))
			})
		}
	})
	// The supported decided close stages the target it proved, so the next
	// input's check agrees with the handler (ADR 0026, latch and target).
	t.Run("latch/decided/paper", func(t *testing.T) {
		r := paperBuy.committed(t)
		in := laterInput(t, r.Handler, "bar")
		in.Sequence = 7
		if _, reason := r.commitBook(t, in); reason != "" {
			t.Fatal(reason)
		}
	})
	for _, when := range []string{"early", "late"} {
		t.Run("latch/withheld_stale_snapshot/"+when, func(t *testing.T) {
			r := staleRun(t, dryBuy, when)
			in := orderClose(t, r)
			s, reason := r.commitBook(t, in)
			group, _ := r.rec.Committed(in.ID)
			var p event.TargetsDecidedPayload
			if reason != "" || len(s.Orders) != 0 || len(group.Decisions) != 2 || json.Unmarshal(group.Decisions[0].Payload, &p) != nil {
				t.Fatalf("stale close: %s", reason)
			}
			// Committing pins the builder's detail text to the handler's for
			// this branch (early: none as of the close; late: after it).
			if p.Outcome != event.TargetsOutcomeWithheld || p.Boost.LatchedBefore || p.Boost.LatchedAfter || s.Strategy.Boost.Latched {
				t.Fatalf("withheld target %+v", p)
			}
			resumed := dryBuy.resume(t, r.log.Bytes())
			if resumed.latched != r.latched {
				t.Fatal("resume changed the latch")
			}
		})
	}
	t.Run("latch/withheld_stale_snapshot/forged", func(t *testing.T) {
		for _, tc := range []struct {
			name, want string
			edit       func(*event.TargetsDecidedPayload)
		}{
			{"account", "withheld target disagrees with the run or the close", func(p *event.TargetsDecidedPayload) { p.AccountID = "other" }},
			{"strategy", "invalid targets decided payload", func(p *event.TargetsDecidedPayload) { p.StrategyID = "momentum" }},
			{"instrument", "withheld target disagrees with the run or the close", func(p *event.TargetsDecidedPayload) { p.Boost.InstrumentID = "QQQ" }},
			{"outcome", "withheld target disagrees with the stale account snapshot", func(p *event.TargetsDecidedPayload) {
				p.Outcome, p.WithheldReason, p.Detail = event.TargetsOutcomeDecided, "", ""
				p.Targets = []event.TargetWeight{{InstrumentID: "SPY", Weight: 0.98}}
			}},
			{"reason", "withheld target disagrees with the stale account snapshot", func(p *event.TargetsDecidedPayload) { p.WithheldReason = event.WithheldMissingBars }},
			{"detail", "withheld target detail disagrees with the stated snapshot", func(p *event.TargetsDecidedPayload) { p.Detail += "." }},
			{"close", "target disagrees with the adjusted close", func(p *event.TargetsDecidedPayload) { p.Boost.Close++ }},
			{"latched_before", "target disagrees with the prior latch", func(p *event.TargetsDecidedPayload) { p.Boost.LatchedBefore = true }},
			{"latched_after", "target disagrees with the close, latch or weight in force", func(p *event.TargetsDecidedPayload) { p.Boost.LatchedAfter = true }},
			{"in_force", "target disagrees with the prior target in force", func(p *event.TargetsDecidedPayload) { p.Boost.TargetInForce, p.Boost.TargetInForceSet = 0.98, true }},
			{"in_force_set", "target disagrees with the prior target in force", func(p *event.TargetsDecidedPayload) { p.Boost.TargetInForceSet = true }},
			{"no_venue", "target disagrees with watched or undecided orders", func(p *event.TargetsDecidedPayload) { p.Boost.NoVenue = "" }},
			{"gap", "the Boost target lists gap sessions without missing-bar evidence", func(p *event.TargetsDecidedPayload) {
				p.Boost.GapSessions = []string{"2024-04-01"}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := staleRun(t, dryBuy, "early")
				failOrder(t, r, orderClose(t, r), tc.want, editTarget(t, tc.edit))
			})
		}
		t.Run("extra", func(t *testing.T) {
			r := staleRun(t, dryBuy, "early")
			failOrder(t, r, orderClose(t, r), "expected one withheld target for a stale account snapshot", func(_ *laterRun, s *StateResult) {
				s.Decisions = append(s.Decisions, s.Decisions[0])
			})
		})
	})
	// A stale close behind a paper order stays refused by name until the
	// gate can show it holds that order (ADR 0030 §2).
	for _, f := range []orderFixture{paperBuy, paperSell} {
		t.Run("latch/boundary/stale_behind_paper/"+f.want(f.start(t)).Side, func(t *testing.T) {
			r := f.committed(t)
			bar := laterInput(t, r.Handler, "bar")
			bar.Sequence = 7
			if _, reason := r.commitBook(t, bar); reason != "" {
				t.Fatal(reason)
			}
			want := "cannot state a stale Boost decision behind a paper buy"
			if f == paperSell {
				want = "cannot state a stale Boost decision behind a paper sell reservation"
			}
			failOrder(t, r, reportClose(t, r), want, nil)
		})
	}
	t.Run("latch/boundary/gap/disagree", func(t *testing.T) {
		r := paperBuy.committed(t)
		l := boostOrders{h: r.Handler, strategy: committedBuyStrategy}
		l.entries = []boostOrder{{release: r.released[paperBuy.want(r).ClientOrderID], state: paperBuy.want(r)}}
		l.strategy.gap = true
		if err := l.checkStrategy(); err == nil || err.Error() != "the Boost gap sessions disagree with stated closes" {
			t.Fatalf("gap disagreement: %v", err)
		}
		l.strategy.gap, l.strategy.latched = false, true
		if err := l.checkStrategy(); err == nil || err.Error() != "the Boost latch or target in force changed outside a proved deciding close" {
			t.Fatalf("latch disagreement: %v", err)
		}
	})
	// The handler's strategy facts may move only at a proved deciding close
	// (ADR 0026, the latch recovered and never recomputed; ADR 0030 §2).
	for _, tc := range []struct {
		name, want string
		fault      orderFault
	}{
		{"latch", "latch or target in force changed outside a proved deciding close", func(r *laterRun, _ *StateResult) { r.latched = !r.latched }},
		{"in_force", "latch or target in force changed outside a proved deciding close", func(r *laterRun, _ *StateResult) { r.inForce = 0.5 }},
		{"gap", "gap sessions disagree with stated closes", func(r *laterRun, _ *StateResult) { r.gap = []string{"2024-04-01"} }},
	} {
		t.Run("latch/outside_decision/bar/"+tc.name, func(t *testing.T) {
			r := paperBuy.committed(t)
			in := laterInput(t, r.Handler, "bar")
			in.Sequence = 7
			failOrder(t, r, in, tc.want, tc.fault)
		})
	}
	t.Run("latch/withheld_stale_snapshot/replan", func(t *testing.T) {
		r := staleRun(t, dryBuy, "early")
		failOrder(t, r, orderClose(t, r), "holds a replan", func(r *laterRun, _ *StateResult) { r.replan = true })
	})
	t.Run("latch/withheld_stale_snapshot/snapshot_disagrees", func(t *testing.T) {
		r := staleRun(t, dryBuy, "early")
		failOrder(t, r, orderClose(t, r), "accepted snapshot disagrees", func(r *laterRun, _ *StateResult) { r.snapshot = nil })
	})
	t.Run("latch/withheld_stale_snapshot/absent_disagrees", func(t *testing.T) {
		r := laterStart{mode: event.TradingModeDryRun, deciding: true}.start(t, nil)
		in := laterInput(t, r.Handler, "deciding_session")
		in.Sequence = 3
		failOrder(t, r, in, "accepted snapshot disagrees", func(r *laterRun, _ *StateResult) {
			r.snapshot = &event.AccountPositionsSnapshotPayload{}
		})
	})
}
