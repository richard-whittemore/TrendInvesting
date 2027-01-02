package targetweight

import (
	"encoding/json"
	"strings"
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
			// both cutoffs (early: none as of the close; late: after it).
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
			for _, run := range []*laterRun{r, f.resume(t, r.log.Bytes())} {
				in := reportClose(t, run)
				in.Sequence = 8
				failOrder(t, run, in, want, nil)
			}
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

const (
	venueHistoryStop     = "cannot state a Boost decision after a venue acknowledgement, naming or end"
	clearanceHistoryStop = "cannot state a Boost decision after an owner clearance"
)

// A later target cannot erase the order facts already committed by the
// writer. Exercise both a withheld target and a real change from 147% to
// 98% with a fresh valuation (ADR 0026 point 2, ADR 0030 §§1–2).
func TestBoostHistoryBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		strip        bool
	}{
		{"canceled", "canceled", false},
		{"canceled_stripped", "canceled", true},
		{"cleared", "cleared", false},
		{"cleared_stripped", "cleared", true},
		{"acknowledgement", "submitted", false},
		{"possible_naming", "refused", false},
		{"nonterminal_acceptance", "cancel-pending", false},
	} {
		for _, path := range []string{"release", "stale"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				r := paperBuy.approved(t, "fresh_with_book_latched")
				seq := uint64(2)
				commit := func(in event.Envelope) event.AccountStatePayload {
					t.Helper()
					seq++
					in.Sequence = seq
					s, reason := r.commitBook(t, in)
					if reason != "" {
						t.Fatal(reason)
					}
					return s
				}
				for _, day := range []int{-6, -3, -2} {
					closeInput, _ := paperBuy.boostExitClose(t, r, day, false, commit)
					commit(closeInput)
				}
				firstClose, _ := paperBuy.boostExitClose(t, r, 0, true, commit)
				first := commit(firstClose)
				if len(first.Orders) != 1 || !first.Orders[0].Send || first.Orders[0].Side != "buy" || !r.latched || r.inForce != 1.47 {
					t.Fatalf("expected a latched paper buy: %+v", first.Orders)
				}
				o := first.Orders[0]
				want := venueHistoryStop
				switch tc.status {
				case "cleared":
					want = clearanceHistoryStop
					commit(clearanceInput(t, r, o))
				case "refused":
					step := (reportRun{r: r, order: o}).badCancel(t, "bad-cancel")
					seq++
					step.in.Sequence = seq
					state, reason := r.commitBook(t, step.in)
					if reason == "" || len(state.Orders) != 1 || len(state.Orders[0].PossibleNamingInputIDs) != 1 {
						t.Fatalf("expected possible naming: %s, %+v", reason, state.Orders)
					}
				default:
					commit(venueInput(t, r, o, "venue", tc.status, "A", reportAt))
				}
				in, _ := paperBuy.boostExitClose(t, r, 1, path == "release", commit)
				in.Sequence = seq + 1
				for _, run := range []*laterRun{r, paperBuy.resume(t, r.log.Bytes())} {
					failOrder(t, run, in, want, func(_ *laterRun, x *StateResult) {
						p := checkBoostExit(t, x, o, path == "release")
						if tc.strip {
							if tc.status == "cleared" && len(p.Boost.ClearedOrders) != 1 || tc.status == "canceled" && p.Boost.Replan.ClientOrderID != o.ClientOrderID {
								t.Fatal("missing history before substitution")
							}
							p.Boost.NamedOrders, p.Boost.ClearedOrders = nil, nil
							p.Boost.Replan, p.Boost.ReplanPending = event.BoostReplan{}, false
							replaceOrderPayload(t, &x.Decisions[0], p)
						}
					})
				}
			})
		}
	}
}

// checkBoostExit verifies the real handler emission before any history
// is removed at the writer boundary (ADR 0026 point 2, ADR 0030 §1).
func checkBoostExit(t *testing.T, x *StateResult, first event.StateOrder, current bool) event.TargetsDecidedPayload {
	t.Helper()
	d := x.Decisions
	var p event.TargetsDecidedPayload
	if x.Err != nil || len(d) == 0 || d[0].Type != event.TargetsDecidedEventType || json.Unmarshal(d[0].Payload, &p) != nil ||
		!p.Boost.TargetInForceSet || p.Boost.TargetInForce != 1.47 || !p.Boost.LatchedBefore || p.Boost.LatchedAfter {
		t.Fatalf("expected latch exit: %+v, %v", p, x.Err)
	}
	if current {
		var release event.OrderReleasedPayload
		if len(d) != 3 || d[1].Type != event.OrderPlannedEventType || d[2].Type != event.OrderReleasedEventType ||
			json.Unmarshal(d[2].Payload, &release) != nil || !release.Send || release.Mode != event.TradingModePaper || release.ClientOrderID == first.ClientOrderID ||
			p.Outcome != event.TargetsOutcomeDecided || len(p.Targets) != 1 || p.Targets[0].Weight != 0.98 {
			t.Fatalf("expected a changed-weight paper release, got %d decisions: %+v", len(d), p)
		}
	} else if len(d) != 1 || p.WithheldReason != event.WithheldStaleAccountSnapshot {
		t.Fatal("expected a single stale target")
	}
	return p
}

// Exercise each staged fact alone at the session reader. Real reports may
// supply several together, and only a proven dry end is exempt (ADR 0030 §2).
func TestBoostStagedHistory(t *testing.T) {
	h, _ := boostOpening(t, false)
	in := laterInput(t, h, "session")
	h.counted, h.lastPeriod = true, refusalAt
	bar := &event.CompletedBarAdjustedPayload{CompletedBarPayload: event.CompletedBarPayload{InstrumentID: "SPY", PeriodEnd: refusalAt}}
	for _, tc := range []struct {
		name    string
		entry   boostOrder
		cleared []string
		want    string
	}{
		{"accepted", boostOrder{accepted: true}, nil, venueHistoryStop},
		{"ack", boostOrder{state: event.StateOrder{FirstAcknowledgement: &event.StateAcknowledgement{}}}, nil, venueHistoryStop},
		{"venue_id", boostOrder{state: event.StateOrder{VenueID: new("A")}}, nil, venueHistoryStop},
		{"possible_name", boostOrder{state: event.StateOrder{PossibleNamingInputIDs: []string{"report"}}}, nil, venueHistoryStop},
		{"end", boostOrder{state: event.StateOrder{End: &event.StateOrderEnd{}}}, nil, venueHistoryStop},
		{"synthetic_id_only", boostOrder{state: event.StateOrder{End: &event.StateOrderEnd{}, SyntheticEndID: new("end")}}, nil, venueHistoryStop},
		{"synthetic_payload_only", boostOrder{state: event.StateOrder{End: &event.StateOrderEnd{}}, synthetic: &event.LimitOrderLifecyclePayload{}}, nil, venueHistoryStop},
		{"clearance_id", boostOrder{state: event.StateOrder{OwnerClearanceID: new("clear")}}, nil, clearanceHistoryStop},
		{"cleared_list", boostOrder{accepted: true}, []string{"cleared"}, clearanceHistoryStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := boostOrders{h: h, bar: bar, entries: []boostOrder{tc.entry}, cleared: tc.cleared}
			if _, err := l.readSession(StateResult{Input: in}); err == nil || err.Error() != tc.want {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

// Two counted sessions a millisecond apart have the same whole-second
// decision ID. Check the recorded text even when decoding drops the only
// nonzero digit (decisionID, ADR 0030 §§1, 4).
func TestBoostSubsecondClose(t *testing.T) {
	const fractional = "cannot state a Boost session with a sub-second cutoff (decision IDs are whole seconds)"
	for _, deciding := range []bool{true, false} {
		name := "quiet_pair"
		if deciding {
			name = "stale_pair"
		}
		t.Run(name, func(t *testing.T) {
			f := laterStart{mode: event.TradingModeDryRun, deciding: deciding}
			r := f.start(t, nil)
			first := laterInput(t, r.Handler, "session")
			first.Sequence = 3
			if _, reason := r.commitBook(t, first); reason != "" {
				t.Fatal(reason)
			}
			group, _ := r.rec.Committed(first.ID)
			at := refusalAt.Add(time.Millisecond)
			bar := laterInput(t, r.Handler, "bar")
			bar.Sequence = 4
			var b event.CompletedBarAdjustedPayload
			if err := json.Unmarshal(bar.Payload, &b); err != nil {
				t.Fatal(err)
			}
			b.PeriodEnd = at
			replaceOrderPayload(t, &bar, b)
			if _, reason := r.commitBook(t, bar); reason != "" {
				t.Fatal(reason)
			}
			second := reportClose(t, r)
			second.Sequence = 5
			replaceOrderPayload(t, &second, event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
			for _, run := range []*laterRun{r, f.start(t, r.log.Bytes())} {
				failOrder(t, run, second, fractional, func(run *laterRun, x *StateResult) {
					if x.Err != nil || !run.counted || !run.lastPeriod.Equal(at) {
						t.Fatalf("second session was not counted: %v", x.Err)
					}
					if deciding {
						var p event.TargetsDecidedPayload
						if len(group.Decisions) != 2 || len(x.Decisions) != 1 || x.Decisions[0].ID != group.Decisions[0].ID ||
							json.Unmarshal(x.Decisions[0].Payload, &p) != nil || p.WithheldReason != event.WithheldStaleAccountSnapshot {
							t.Fatal("expected a stale target reusing the first decision ID")
						}
					} else if len(group.Decisions) != 1 || len(x.Decisions) != 0 {
						t.Fatal("expected two quiet sessions")
					}
				})
			}
		})
	}

	const key = `"period_end":"2025-01-02T21:00:00Z"`
	for _, tc := range []struct{ name, member, want string }{
		{"decided_subnano", `"period_end":"2025-01-02T21:00:00.0000000001Z"`, fractional},
		{"comma_fraction", `"period_end":"2025-01-02T21:00:00,0000000001Z"`, fractional},
		{"folded_only", `"Period_End":"2025-01-02T21:00:00Z"`, "period_end is not stated as a string"},
		{"duplicate", key + "," + key, "is stated more than once"},
		{"folded_duplicate", key + `,"Period_End":"2025-01-02T21:00:00Z"`, "is stated more than once"},
		{"zero_fraction", `"period_end":"2025-01-02T21:00:00.0000000000Z"`, ""},
		{"missing", `"other":"2025-01-02T21:00:00Z"`, "period end is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := paperBuy.start(t)
			in := editReport(orderClose(t, r), key, tc.member)
			for _, run := range []*laterRun{r, paperBuy.resume(t, r.log.Bytes())} {
				switch tc.name {
				case "missing":
					s, reason := run.commitBook(t, in)
					if run.counted || !strings.Contains(reason, tc.want) || len(s.Orders) != 0 {
						t.Fatalf("expected ordinary uncounted refusal: %s", reason)
					}
				case "zero_fraction":
					s, reason := run.commitBook(t, in)
					if reason != "" || !run.counted || len(s.Orders) != 1 {
						t.Fatalf("expected a whole-second release: %s", reason)
					}
				default:
					failOrder(t, run, in, tc.want, func(run *laterRun, x *StateResult) {
						if x.Err != nil || !run.counted || !run.lastPeriod.Equal(refusalAt) || len(x.Decisions) != 3 || x.Decisions[2].Type != event.OrderReleasedEventType {
							t.Fatalf("expected a counted paper release: %v", x.Err)
						}
					})
				}
			}
			paperBuy.resume(t, r.log.Bytes())
		})
	}
}
