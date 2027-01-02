package targetweight

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/orderplan"
	"github.com/richard-whittemore/TrendInvesting/internal/reconcile"
	"github.com/richard-whittemore/TrendInvesting/internal/replay"
)

// committedBuyStrategy is the strategy history after the fixture's one
// decided close: latch off before and after, 0.98 in force (ADR 0026, the
// target is the invested fraction unlatched; docs/manual/boost.md).
var committedBuyStrategy = boostStrategy{inForce: 0.98, inForceSet: true}

type orderFixture struct {
	mode string
	held int64
}

var dryBuy = orderFixture{event.TradingModeDryRun, 50}
var paperSell = orderFixture{event.TradingModePaper, 120}
var paperBuy = orderFixture{event.TradingModePaper, 50}

func (f orderFixture) recorder(t *testing.T) (*laterRun, event.Envelope) {
	t.Helper()
	h, w, config := newBoostOpening(t, f.mode)
	r := &laterRun{boostOpeningProbe: &boostOpeningProbe{Handler: h}, writer: w, book: newBoostBook(h)}
	w.inner, w.build = r.boostOpeningProbe, boostStateWith(h, r.book)
	w.AwaitApproval()
	log, err := journal.CreateLog(&r.log, journal.NewLogHeader(h.hash, h.strategyVersion))
	if err != nil {
		t.Fatal(err)
	}
	r.rec = journal.NewAccountStateRecorder(w, log, journal.DefaultMaxRecords)
	return r, config
}

func (f orderFixture) resume(t *testing.T, data []byte) *laterRun {
	t.Helper()
	r, _ := f.recorder(t)
	recovery, err := journal.RecoverLog(bytes.NewReader(data))
	if err != nil || recovery.Torn != nil {
		t.Fatalf("recover: %v torn %v", err, recovery.Torn)
	}
	engine, err := replay.New(r.rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Resume(t.Context(), engine, r.rec, recovery); err != nil || !bytes.Equal(data, r.log.Bytes()) {
		t.Fatalf("resume changed evidence: %v", err)
	}
	return r
}

// A single priced holding and a fresh mark let the real planner and gate
// decide the ordinary order at the close (ADR 0026 points 1–4).
func (f orderFixture) start(t *testing.T) *laterRun {
	t.Helper()
	return f.startValuation(t, 10000)
}

func (f orderFixture) approved(t *testing.T, kind string) *laterRun {
	t.Helper()
	r, config := f.recorder(t)
	if _, err := r.rec.Apply(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	a := boostApproval(r.Handler, kind)
	a.StartingBook.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: f.held}}
	a.StartingBook.TotalCash = float64(10000 - 100*f.held)
	in := boostApprovalInput(t, r.Handler, a)
	out, err := r.rec.Apply(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	checkBoostStart(t, r.Handler, in, out, "accepted")
	return r
}

func (f orderFixture) startValuation(t *testing.T, nl float64) *laterRun {
	t.Helper()
	r := f.approved(t, "first_holdings")
	bar := boostOpeningBar(t, r.Handler, "SPY")
	bar.Sequence = 3
	snap := f.snapshot(t, r)
	if nl != 10000 {
		swapped := editSnapshot(t, snap, func(p *event.AccountCashSnapshotPayload) { p.NetLiquidation = nl })
		r.writer.inner = &swapHandler{boostOpeningProbe: r.boostOpeningProbe, swap: map[string]event.Envelope{snap.ID: swapped}}
	}
	for _, input := range []event.Envelope{bar, snap, orderMark(t, r)} {
		if _, reason := r.commitBook(t, input); reason != "" {
			t.Fatalf("%s: %s", input.ID, reason)
		}
	}
	return r
}

func (f orderFixture) snapshot(t *testing.T, r *laterRun) event.Envelope {
	in := bookSnapshot(t, r.Handler, "s1:account.snapshot", 4, refusalAt, float64(10000-100*f.held))
	return editSnapshot(t, in, func(p *event.AccountCashSnapshotPayload) {
		p.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: f.held}}
		p.NetLiquidation = 10000
	})
}

func orderMark(t *testing.T, r *laterRun) event.Envelope {
	t.Helper()
	mark := reportOf(t, r.Handler, "mark", event.MarkRecordedEventType, event.MarkRecordedSchemaVersion,
		event.MarkRecordedPayload{InstrumentID: "SPY", Price: 100, AsOf: refusalAt, Source: event.AdapterIBKR})
	mark.Sequence, mark.Source = 5, r.cfg.Adapter
	return mark
}

func orderClose(t *testing.T, r *laterRun) event.Envelope {
	in := laterInput(t, r.Handler, "session")
	in.Sequence = 6
	return in
}

func (f orderFixture) want(r *laterRun) event.StateOrder {
	tag := decisionID(r.cfg.AccountID, refusalAt)
	side, q, limit := "buy", int64(48), 105.0
	if f.held == 120 {
		side, q, limit = "sell", 22, 95
	}
	cid := orderplan.ClientOrderID(tag, "SPY", side)
	return event.StateOrder{ClientOrderID: cid, ReleaseDecisionID: "risk-order-released:" + cid, CausingInputID: "session",
		Tag: tag, AccountID: r.cfg.AccountID, InstrumentID: "SPY", Side: side, Quantity: q, RemainingQuantity: q,
		LimitPrice: limit, Mode: f.mode, Send: f.mode != event.TradingModeDryRun, Delivery: "committed",
		PossibleNamingInputIDs: []string{}}
}

func (f orderFixture) expected(r *laterRun, in event.Envelope) event.AccountStatePayload {
	o := f.want(r)
	b := &event.StateBoost{WatchedOrderID: &o.ClientOrderID, UndecidedOrderIDs: []string{o.ClientOrderID}, RejectedOrderIDs: []string{}}
	if f.mode == event.TradingModeDryRun {
		b.WatchedOrderID, b.UndecidedOrderIDs = nil, []string{}
		o.SyntheticEndID = new("synthetic-lifecycle:" + o.ClientOrderID)
		o.End = &event.StateOrderEnd{CauseID: *o.SyntheticEndID, Status: "canceled", EndedAt: refusalAt}
	}
	return event.AccountStatePayload{AccountID: r.cfg.AccountID, StrategyID: "boost", InputID: in.ID, InputType: in.Type,
		InputSequence: in.Sequence, PreviousStateID: new(fmt.Sprintf("account-state:%d", in.Sequence-1)),
		Strategy: event.StateStrategy{Boost: b}, Standing: []event.StateStanding{}, Orders: []event.StateOrder{o},
		WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{}, Sales: []event.StateSale{},
		Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{}}
}

func (f orderFixture) commit(t *testing.T, r *laterRun) {
	t.Helper()
	in := orderClose(t, r)
	s, reason := r.commitBook(t, in)
	want := f.expected(r, in)
	pending := int64(0)
	if f.held == 120 {
		pending = 22
		want.WorkingSells = []event.StateWorkingSell{{InstrumentID: "SPY", Quantity: new(int64(22)), ListingIDs: []string{},
			ClientOrderIDs: []string{want.Orders[0].ClientOrderID}, SnapshotID: new("s1:account.snapshot")}}
	}
	if r.gate.PendingSells("SPY") != pending {
		t.Fatal("wrong gate reservation")
	}
	if reason != "" || !reflect.DeepEqual(s, want) {
		t.Fatalf("commit %s: %+v, want %+v", reason, s, want)
	}
	group, _ := r.rec.Committed(in.ID)
	types := []string{event.TargetsDecidedEventType, event.OrderPlannedEventType, event.OrderReleasedEventType, event.AccountStateEventType}
	versions := []uint32{10, 1, 2, 1}
	if f.held == 120 {
		versions[2] = 3
	}
	if f.mode == event.TradingModeDryRun {
		types = slices.Insert(types, 3, event.OrderLifecycleEventType)
		versions = slices.Insert(versions, 3, 3)
		var target event.TargetsDecidedPayload
		if json.Unmarshal(group.Decisions[0].Payload, &target) != nil || target.Boost.NoVenue != f.mode || r.watch != nil || len(r.verdicts.undecided) != 0 {
			t.Fatal("dry order has venue evidence")
		}
	}
	if len(group.Decisions) != len(types) {
		t.Fatalf("got %d decisions", len(group.Decisions))
	}
	for i, d := range group.Decisions {
		if d.Type != types[i] || d.SchemaVersion != versions[i] || d.CausationID != in.ID {
			t.Fatalf("decision %d: %s v%d caused by %s", i, d.Type, d.SchemaVersion, d.CausationID)
		}
	}
}

func (f orderFixture) committed(t *testing.T) *laterRun {
	t.Helper()
	r := f.start(t)
	f.commit(t, r)
	return r
}

func (f orderFixture) checkCommit(t *testing.T) {
	r := f.committed(t)
	t.Run("replay", func(t *testing.T) { f.resume(t, r.log.Bytes()) })
	t.Run("resume_then_next", func(t *testing.T) {
		resumed := f.resume(t, r.log.Bytes())
		solo := f.committed(t)
		for _, run := range []*laterRun{solo, resumed} {
			f.deliver(t, run, "bar")
		}
		if !bytes.Equal(solo.log.Bytes(), resumed.log.Bytes()) {
			t.Fatal("delivery diverged on resume")
		}
	})
	t.Run("interleaved", func(t *testing.T) {
		other := paperSell
		if f == paperSell {
			other = dryBuy
		}
		a, b := f.start(t), other.start(t)
		f.commit(t, a)
		other.commit(t, b)
		f.deliver(t, a, "bar")
		other.deliver(t, b, "refused_retirement")
		soloA, soloB := f.committed(t), other.committed(t)
		f.deliver(t, soloA, "bar")
		other.deliver(t, soloB, "refused_retirement")
		if !bytes.Equal(a.log.Bytes(), soloA.log.Bytes()) || !bytes.Equal(b.log.Bytes(), soloB.log.Bytes()) {
			t.Fatal("runs shared release state")
		}
	})
}

// Inject only at the builder boundary so the recorder must keep the
// original handler prefix even when a substituted decision fails (ADR 0030 §1).
type orderFault func(*laterRun, *StateResult)

func failOrder(t *testing.T, r *laterRun, in event.Envelope, want string, fault orderFault) {
	t.Helper()
	build := r.writer.build
	if fault != nil {
		r.writer.build = func(result StateResult) (event.AccountStatePayload, error) {
			result.Decisions = slices.Clone(result.Decisions)
			fault(r, &result)
			return build(result)
		}
	}
	r.watchBuild(t, r.writer, in)
	before, held := bytes.Clone(r.log.Bytes()), r.rec.Entries()
	out, err := r.rec.Apply(t.Context(), in)
	checkLaterFailure(t, r, in, want, before, held, out, err)
}

func replaceOrderPayload(t *testing.T, d *event.Envelope, p any) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	d.Payload, d.PayloadHash = raw, event.HashPayload(raw)
}

func changeOrderDecision(t *testing.T, kind string) orderFault {
	return func(r *laterRun, s *StateResult) {
		d := s.Decisions
		if len(d) != 3 {
			t.Fatalf("want three decisions, got %d (%v)", len(d), s.Err)
		}
		var target event.TargetsDecidedPayload
		var p event.OrderPlannedPayload
		var o event.OrderReleasedPayload
		if json.Unmarshal(d[0].Payload, &target) != nil || json.Unmarshal(d[1].Payload, &p) != nil || json.Unmarshal(d[2].Payload, &o) != nil {
			t.Fatal("bad original group")
		}
		switch kind {
		case "missing_all":
			s.Decisions = nil
		case "missing_target":
			s.Decisions = d[1:]
		case "missing_plan":
			s.Decisions = []event.Envelope{d[0], d[2]}
		case "missing_release":
			s.Decisions = d[:2]
		case "extra_release", "extra_plan", "extra_mark", "extra_state", "extra_lapse":
			extra := d[2]
			switch kind {
			case "extra_plan":
				extra = d[1]
			case "extra_mark":
				extra = reportOf(t, r.Handler, "input-refused:"+s.Input.ID, event.InputRefusedEventType,
					event.InputRefusedSchemaVersion, event.InputRefusedPayload{InputID: s.Input.ID, InputType: s.Input.Type,
						Reason: "unexpected"})
			case "extra_state":
				extra = unsupportedBoostInput(t, r.Handler, "engine_state")
			case "extra_lapse":
				extra = reportOf(t, r.Handler, "sale-lapsed:tw-sale:session", event.SaleWithheldEventType,
					event.SaleWithheldSchemaVersion, event.SaleWithheldPayload{AccountID: o.AccountID, Tag: "incident",
						ClientOrderID: "tw-sale", InstrumentID: "SPY", Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit,
						Reason: event.SaleWithheldLapsed, Detail: "fixture"})
			}
			extra.Source = source
			s.Decisions = append(s.Decisions, extra)
		case "reordered":
			d[1], d[2] = d[2], d[1]
		case "safety_sale":
			p.Side, p.Phase, p.HeldQuantity, p.Quantity, p.LimitPrice = "sell", "sell", 120, 22, 95
			p.Sale = event.SaleFigures{Kind: event.SaleKindUrgent, Trigger: event.SaleTriggerMarginUrgent, SnapshotID: "broker",
				KeepShares: 98, ToTarget: 22, WithinHolding: 120, NeverBelow: 22}
			if err := p.ValidateSchema(p.SchemaVersion()); err != nil {
				t.Fatal(err)
			}
			d[1].SchemaVersion = p.SchemaVersion()
		case "withheld_substituted":
			target.Outcome, target.WithheldReason, target.Detail, target.Targets = event.TargetsOutcomeWithheld, event.WithheldMissingBars, "missing", nil
		case "latch":
			target.Boost.LatchedAfter = true
		case "target_weight":
			target.Targets[0].Weight = .7
		case "target_instrument":
			target.Targets[0].InstrumentID = "XYZ"
		case "decision_time":
			target.DecisionTime = refusalAt.Add(time.Second)
		case "two_targets":
			target.Targets = append(target.Targets, event.TargetWeight{InstrumentID: "XYZ", Weight: .1})
		case "phase":
			p.Phase = "sell"
		case "plan_weight":
			p.TargetWeight = .7
		case "client_id_derived":
			p.ClientOrderID = "tw-wrong"
			o.ClientOrderID = p.ClientOrderID
			d[1].ID = "order-planned:" + p.ClientOrderID
			o.PlanID = d[1].ID
			d[2].ID = "risk-order-released:" + p.ClientOrderID
		case "reference_price":
			p.ReferencePrice++
		case "band":
			p.PriceBand = .1
		case "held":
			p.HeldQuantity++
		case "plan_value":
			p.NetLiquidation++
		case "release_value":
			o.Figures.NetLiquidation++
		case "tag":
			o.Tag = "other"
		case "plan_id":
			o.PlanID = "other"
		case "release_id":
			d[2].ID = "other"
		case "client_id":
			o.ClientOrderID = "tw-other"
		case "account":
			o.AccountID = "other"
		case "instrument":
			o.InstrumentID = "XYZ"
		case "side":
			o.Side = "sell"
		case "quantity":
			o.Quantity++
		case "scale":
			o.QuantityScale = 100
		case "limit":
			o.LimitPrice++
		case "mode":
			o.Mode = event.TradingModeLive
		case "send":
			o.Send = false
		case "repeated_key":
			d[1].Payload = bytes.Replace(d[1].Payload, []byte("{"), []byte(`{"quantity":48,`), 1)
			d[1].PayloadHash = event.HashPayload(d[1].Payload)
			return
		case "session_source":
			s.Input.Source = "other"
		case "session_counted":
			r.counted = false
		case "session_period":
			r.lastPeriod = refusalAt.Add(-time.Second)
		case "snapshot_cutoff":
			r.snapshot.AsOf = refusalAt.Add(-time.Second)
		default:
			t.Fatalf("unknown mutation %q", kind)
		}
		replaceOrderPayload(t, &d[0], target)
		replaceOrderPayload(t, &d[1], p)
		replaceOrderPayload(t, &d[2], o)
	}
}

func TestBoostOrderState(t *testing.T) {
	t.Run("disagree", testOrderDisagreement)
	t.Run("unsupported", testUnsupportedOrders)
	t.Run("released", testOrderDelivery)
	t.Run("dry", testDryOrders)
	t.Run("commit", func(t *testing.T) {
		t.Run("buy", paperBuy.checkCommit)
		t.Run("sell", paperSell.checkCommit)
		t.Run("refused", func(t *testing.T) {
			for _, kind := range strings.Fields(`
		missing_all missing_target missing_plan missing_release extra_release extra_plan extra_mark extra_state
		extra_lapse reordered safety_sale withheld_substituted latch target_weight target_instrument
		decision_time two_targets phase plan_weight client_id_derived reference_price band held plan_value
		release_value tag plan_id release_id client_id account instrument side quantity scale limit mode send
		repeated_key snapshot_cutoff`) {
				t.Run(kind, func(t *testing.T) {
					r := paperBuy.start(t)
					failOrder(t, r, orderClose(t, r), "cannot state Boost decisions for market.session.closed:", changeOrderDecision(t, kind))
				})
			}
			// A close refused before its release is read is not a decision
			// fault and keeps its own reason (ADR 0030 §1).
			for kind, want := range map[string]string{
				"session_source":  "the Boost session source must be marketdata",
				"session_counted": "session does not match the handler's counted close",
				"session_period":  "session does not match the handler's counted close",
			} {
				t.Run(kind, func(t *testing.T) {
					r := paperBuy.start(t)
					failOrder(t, r, orderClose(t, r), want, changeOrderDecision(t, kind))
					if strings.Contains(r.construction.Error(), "cannot state Boost decisions") {
						t.Fatalf("close refusal named as a decision fault: %v", r.construction)
					}
				})
			}
			t.Run("non_session", func(t *testing.T) {
				r := paperBuy.start(t)
				in := laterInput(t, r.Handler, "successor")
				in.Sequence = 6
				failOrder(t, r, in, "cannot state Boost decisions for "+in.Type, func(_ *laterRun, s *StateResult) { s.Decisions = []event.Envelope{{}} })
			})
		})
	})
}

func testDryOrders(t *testing.T) {
	t.Run("buy", dryBuy.checkCommit)
	t.Run("released_next", func(t *testing.T) {
		r := dryBuy.committed(t)
		in := laterInput(t, r.Handler, "bar")
		in.Sequence = 7
		s, reason := r.commitBook(t, in)
		want := dryBuy.expected(r, in)
		want.Orders[0].Delivery, want.Orders[0].ReleasingInputID = "released", &in.ID
		if reason != "" || !reflect.DeepEqual(s, want) {
			t.Fatalf("dry delivery %+v, want %+v", s, want)
		}
	})
	for _, tc := range []struct {
		name string
		f    orderFixture
		want string
	}{
		{"sell_refused", orderFixture{event.TradingModeDryRun, 120}, "dry Boost sell"},
		{"live_refused", orderFixture{event.TradingModeLive, 50}, "cannot state a live Boost release (ADR 0030 §2)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.f.start(t)
			failOrder(t, r, orderClose(t, r), tc.want, nil)
			if len(r.released) != 1 {
				t.Fatal("expected a real handler release")
			}
		})
	}
	for _, n := range []int{0, 1, 2, 5} {
		t.Run(fmt.Sprintf("wrong_count_%d", n), func(t *testing.T) {
			r := dryBuy.start(t)
			failOrder(t, r, orderClose(t, r), "expected one target, plan and release", func(_ *laterRun, s *StateResult) {
				s.Decisions = append(s.Decisions, s.Decisions[0])[:n]
			})
		})
	}
	t.Run("synthetic_missing", func(t *testing.T) {
		r := dryBuy.start(t)
		failOrder(t, r, orderClose(t, r), "synthetic", func(_ *laterRun, s *StateResult) { s.Decisions = s.Decisions[:3] })
	})
	for _, kind := range strings.Fields("synthetic venue message quantity time status id schema") {
		t.Run("synthetic_mismatch/"+kind, func(t *testing.T) {
			r := dryBuy.start(t)
			failOrder(t, r, orderClose(t, r), "synthetic", func(_ *laterRun, s *StateResult) {
				d := &s.Decisions[3]
				var p event.LimitOrderLifecyclePayload
				if err := json.Unmarshal(d.Payload, &p); err != nil {
					t.Fatal(err)
				}
				switch kind {
				case "synthetic":
					p.Synthetic = false
				case "venue":
					p.OrderID = "venue"
				case "message":
					p.Message = ""
				case "quantity":
					p.Quantity++
				case "time":
					p.OccurredAt = p.OccurredAt.Add(time.Second)
				case "status":
					p.Status = event.OrderLifecycleStatusInvalid
				case "id":
					d.ID = "wrong"
				case "schema":
					d.SchemaVersion++
				}
				replaceOrderPayload(t, d, p)
			})
		})
	}
}

func (f orderFixture) deliver(t *testing.T, r *laterRun, kind string) {
	t.Helper()
	in := laterInput(t, r.Handler, kind)
	in.Sequence = 7
	if kind == "session" {
		in.ID = "session:again"
	}
	s, reason := r.commitBook(t, in)
	group, _ := r.rec.Committed(in.ID)
	want := f.expected(r, in)
	want.Orders[0].Delivery, want.Orders[0].ReleasingInputID = "released", &in.ID
	n := 1
	switch kind {
	case "session":
		if !strings.Contains(reason, "does not follow the last") {
			t.Fatal(reason)
		}
	case "refused_retirement":
		n++
		phrase := "which this run did not release"
		if f.mode == event.TradingModeDryRun {
			phrase = "nothing to retire"
		}
		if !strings.Contains(reason, phrase) || len(r.named) != 0 {
			t.Fatal("retirement credited", reason)
		}
		checkLaterMark(t, r.Handler, in, group.Decisions[0], reason)
		want.Report = &event.StateReport{Outcome: "refused", RefusalDecisionID: new("input-refused:" + in.ID),
			ClientOrderIDs: []string{}, PossibleVenueOrderIDs: []string{}}
	default:
		if reason != "" {
			t.Fatal(reason)
		}
	}
	if kind == "switch" {
		g := r.gate.StandingSnapshot()
		want.Standing = []event.StateStanding{{AccountID: r.cfg.AccountID, AcceptedApprovalID: new("approval"), State: g.State,
			MarginLevel: g.AlarmLevel, ScopeInstrumentIDs: g.ScopeInstrumentIDs, ScopeCashComponents: g.ScopeCashComponents,
			ScopeOrderIDs: g.ScopeOrderIDs, ScopeOrderInstruments: g.ScopeOrderInstruments, KillSwitchInputID: &in.ID}}
	}
	if len(group.Decisions) != n || !reflect.DeepEqual(s, want) {
		t.Fatalf("%s delivery %+v, want %+v", kind, s, want)
	}
	if f.held == 120 && r.gate.PendingSells("SPY") != 22 {
		t.Fatal("lost reservation")
	}
}

func (f orderFixture) quietAfter(t *testing.T, r *laterRun) {
	t.Helper()
	in := laterInput(t, r.Handler, "successor")
	in.Sequence = 8
	s, reason := r.commitBook(t, in)
	want := f.expected(r, in)
	want.Orders = []event.StateOrder{}
	if reason != "" || !reflect.DeepEqual(s, want) {
		t.Fatalf("repeat delivery: %s %+v", reason, s)
	}
}

func testOrderDelivery(t *testing.T) {
	for _, tc := range []struct{ name, kind string }{
		{"bar", "bar"}, {"unmarked_refusal", "session"}, {"marked_refusal", "refused_retirement"}, {"operator", "switch"}, {"flex", "cash_movement"}, {"quiet_after", "bar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, f := range []orderFixture{paperBuy, paperSell, dryBuy} {
				t.Run(fmt.Sprintf("%s_%d", f.mode, f.held), func(t *testing.T) {
					r := f.committed(t)
					b := f.resume(t, r.log.Bytes())
					f.deliver(t, r, tc.kind)
					f.deliver(t, b, tc.kind)
					f.quietAfter(t, r)
					f.quietAfter(t, b)
					if !bytes.Equal(b.log.Bytes(), r.log.Bytes()) {
						t.Fatal("divergent continuation")
					}
					f.resume(t, r.log.Bytes())
				})
			}
		})
	}
	t.Run("sell_keeps_reservation", func(t *testing.T) { paperSell.deliver(t, paperSell.committed(t), "bar") })
	t.Run("dry", func(t *testing.T) { dryBuy.deliver(t, dryBuy.committed(t), "bar") })
	t.Run("failed_input_is_no_input", func(t *testing.T) {
		r := paperBuy.committed(t)
		in := laterInput(t, r.Handler, "cost")
		in.Sequence = 7
		failOrder(t, r, in, "unsupported later Boost input", nil)
		paperBuy.deliver(t, paperBuy.resume(t, r.log.Bytes()), "bar")
	})
	t.Run("staged_then_failed", func(t *testing.T) {
		r := paperBuy.committed(t)
		build := r.writer.build
		r.writer.build = func(s StateResult) (event.AccountStatePayload, error) {
			// Make the book section discover a conflicting mate after staging
			// delivery. Retry construction alone from the same predecessor.
			mate, _ := boostPairOf("s1:account.snapshot")
			r.book.seen[mate] = event.MarkRecordedEventType
			p, err := build(s)
			if err == nil || !strings.Contains(err.Error(), "latest snapshot") || !reflect.DeepEqual(p, event.AccountStatePayload{}) {
				t.Fatalf("expected book failure, got %v", err)
			}
			delete(r.book.seen, mate)
			return build(s)
		}
		paperBuy.deliver(t, r, "bar")
	})
}

// A construction error must reproduce after recovery. A fresh replay of
// the same prefix must still deliver on a valid next input (ADR 0030 §4).
func (f orderFixture) checkFault(t *testing.T, inject func(*laterRun)) {
	t.Helper()
	r := f.committed(t)
	prefix := bytes.Clone(r.log.Bytes())
	inject(r)
	retry := f.resume(t, prefix)
	inject(retry)
	if r.construction.Error() != retry.construction.Error() {
		t.Fatal("fault changed on replay")
	}
	resumed := f.resume(t, prefix)
	solo := f.committed(t)
	f.deliver(t, resumed, "bar")
	f.deliver(t, solo, "bar")
	if !bytes.Equal(resumed.log.Bytes(), solo.log.Bytes()) {
		t.Fatal("failed input changed continuation")
	}
}

func orderReport(t *testing.T, r *laterRun, kind string) event.Envelope {
	t.Helper()
	o := r.released[paperBuy.want(r).ClientOrderID]
	var in event.Envelope
	switch kind {
	case "fill", "ambiguous_fill", "deep_payload":
		in = fillOf(t, r.Handler, o, 1)
	case "retirement", "counted_retirement_failure":
		typ, v, p := retirementOf(o)
		in = reportOf(t, r.Handler, "retire", typ, v, p)
	case "ambiguous_lifecycle":
		in = venueInput(t, r, paperBuy.want(r), "status", "submitted", "venue:1", refusalAt)
	case "lifecycle_refused_after_release":
		in = laterInput(t, r.Handler, "refused_lifecycle")
	case "broker", "refused_broker":
		in = laterInput(t, r.Handler, "broker_clear")
		if kind == "refused_broker" {
			in.Payload = []byte("{}")
			in.PayloadHash = event.HashPayload(in.Payload)
		}
	case "snapshot_while_selling", "refused_snapshot_while_selling":
		in = paperSell.snapshot(t, r)
		in.ID = "s2:account.snapshot"
		if kind == "snapshot_while_selling" {
			in = editSnapshot(t, in, func(p *event.AccountCashSnapshotPayload) { p.AsOf = p.AsOf.Add(time.Hour) })
		}
	case "stopped_history", "incident":
		in = laterInput(t, r.Handler, "successor")
	case "refused_plan", "refused_plan_sale", "lapse", "second_release":
		in = orderClose(t, r)
		in.ID, in.Sequence = "session:next", 8
		f := orderFixture{r.cfg.Mode, 50}
		f.deliver(t, r, "bar")
		replaceOrderPayload(t, &in, event.SessionClosedPayload{PeriodEnd: refusalAt.Add(24 * time.Hour), InstrumentIDs: []string{"SPY"}})
		return in
	default:
		in = laterInput(t, r.Handler, kind)
	}
	in.Sequence = 7
	return in
}

func testOrderStop(t *testing.T, kind string) {
	r := paperBuy.committed(t)
	in := orderReport(t, r, kind)
	counted := kind == "counted_retirement_failure"
	ambiguous := strings.HasPrefix(kind, "ambiguous")
	if ambiguous {
		in.Payload = bytes.Replace(in.Payload, []byte("{"), []byte(`{"quantity":1,`), 1)
	}
	if kind == "deep_payload" {
		n := event.LivePayloadKeyDepth + 1
		in.Payload = []byte(strings.Repeat("[", n) + "0" + strings.Repeat("]", n))
	}
	in.PayloadHash = event.HashPayload(in.Payload)
	breakCount := func(string, string) error { return errors.New("the count is broken") }
	if counted {
		r.retireVerdict = breakCount
	}
	before, held := bytes.Clone(r.log.Bytes()), len(r.rec.Entries())
	r.watchBuild(t, r.writer, in)
	out, err := r.rec.Apply(t.Context(), in)
	if r.builds != 0 || err == nil {
		t.Fatalf("expected stop without construction: %v", err)
	}
	group, ok := r.rec.Committed(in.ID)
	if kind == "deep_payload" {
		if ok || !bytes.Equal(before, r.log.Bytes()) || len(out) != 0 || !r.rec.Failed() {
			t.Fatal("deep payload became durable")
		}
		return
	}
	var failed *event.ProcessingFailedError
	if !errors.As(err, &failed) || failed.Refused == counted || r.counted != counted || !ok || len(out) != 1 || len(group.Decisions) != 1 ||
		!bytes.HasPrefix(r.log.Bytes(), before) || len(r.log.Bytes()) == len(before) {
		t.Fatalf("missing stopping group %v", err)
	}
	entries := r.rec.Entries()[held:]
	if len(entries) != 2 || entries[0].Kind != journal.KindInput || !reflect.DeepEqual(entries[0].Envelope, in) ||
		entries[1].Kind != journal.KindDecision || !reflect.DeepEqual(entries[1].Envelope, group.Decisions[0]) {
		t.Fatal("wrong stopping prefix")
	}
	if counted {
		wantProcessingFailed(t, in, group.Decisions, err, "the count is broken")
	} else {
		checkLaterMark(t, r.Handler, in, group.Decisions[0], failed.Error())
	}
	recovery, err := journal.RecoverLog(bytes.NewReader(r.log.Bytes()))
	if ambiguous {
		var repeated *journal.RepeatedKeyError
		if !errors.As(err, &repeated) || !r.named[paperBuy.want(r).ClientOrderID] || !bytes.Contains(r.log.Bytes()[len(before):], []byte("input-refused:"+in.ID)) {
			t.Fatalf("missing naming, mark or repeated-key stop: %v", err)
		}
		return
	}
	if err != nil || recovery.Torn != nil {
		t.Fatal("failed recovery", err)
	}
	fresh, _ := paperBuy.recorder(t)
	if counted {
		fresh.retireVerdict = breakCount
	}
	err = journal.Resume(t.Context(), fresh.rec, fresh.rec, recovery)
	var again *event.ProcessingFailedError
	var divergence *journal.ResumeDivergenceError
	if !errors.As(err, &again) || errors.As(err, &divergence) || again.Error() != failed.Error() || !bytes.Equal(fresh.log.Bytes(), r.log.Bytes()) {
		t.Fatalf("resume failed to reproduce stop: %v", err)
	}
}

func unsupportedDecisions(t *testing.T, r *laterRun, s *StateResult, kind string) {
	t.Helper()
	d := laterDecisions(t, r, s, "")
	var o event.OrderReleasedPayload
	if err := json.Unmarshal(d[2].Payload, &o); err != nil {
		t.Fatal(err)
	}
	refused := event.OrderRefusedPayload{AccountID: o.AccountID, PlanID: o.PlanID, Tag: o.Tag,
		ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity,
		LimitPrice: o.LimitPrice, Reason: event.RefusedMissingMark, Detail: "no mark", Figures: o.Figures}
	sale := event.SaleWithheldPayload{AccountID: o.AccountID, Tag: "incident", ClientOrderID: "tw-sale", InstrumentID: "SPY",
		Kind: event.SaleKindIncident, Trigger: event.SaleTriggerExit, Reason: event.SaleWithheldUnreadable, Detail: "fixture"}
	prefix := "sale-withheld:"
	if kind == "lapse" {
		prefix, sale.Reason = "sale-lapsed:", event.SaleWithheldLapsed
	}
	extra := reportOf(t, r.Handler, prefix+sale.ClientOrderID+":"+s.Input.ID, event.SaleWithheldEventType, event.SaleWithheldSchemaVersion, sale)
	switch kind {
	case "refused_plan", "refused_plan_sale":
		if kind == "refused_plan_sale" {
			var plan event.OrderPlannedPayload
			if err := json.Unmarshal(d[1].Payload, &plan); err != nil {
				t.Fatal(err)
			}
			plan.ClientOrderID = orderplan.ClientOrderID(plan.Tag, "SPY", "sell")
			plan.Side, plan.Phase, plan.Quantity, plan.HeldQuantity, plan.LimitPrice = "sell", "sell", 22, 120, 95
			d[1].ID = "order-planned:" + plan.ClientOrderID
			replaceOrderPayload(t, &d[1], plan)
			refused.ClientOrderID, refused.PlanID, refused.Side, refused.Quantity, refused.LimitPrice = plan.ClientOrderID, d[1].ID, plan.Side, plan.Quantity, plan.LimitPrice
			refused.Reason, refused.Detail = event.RefusedEngineHalted, "halted"
		}
		d[2] = reportOf(t, r.Handler, "risk-order-refused:"+refused.ClientOrderID, event.OrderRefusedEventType, refused.SchemaVersion(), refused)
		if kind == "refused_plan_sale" {
			d = append(d, extra)
		}
	case "lapse":
		d = slices.Insert(d, 1, extra)
	}
	for i := range d {
		d[i].Source = source
		d[i].EventTime = r.lastPeriod
		d[i].RecordedAt = s.Input.RecordedAt
	}
	s.Decisions = d
}

func testUnsupportedOrders(t *testing.T) {
	t.Run("refused_retirement_stated", func(t *testing.T) { paperBuy.deliver(t, paperBuy.committed(t), "refused_retirement") })
	for _, kind := range strings.Fields("ambiguous_lifecycle ambiguous_fill refused_broker deep_payload counted_retirement_failure") {
		t.Run(kind, func(t *testing.T) { testOrderStop(t, kind) })
	}
	const reservation = "cannot change a stated Boost sell reservation (ADR 0030 §2)"
	for _, tc := range []struct{ kind, want string }{
		{"fill", "unsupported later Boost input"}, {"retirement", "retired"}, {"refused_fill", "unsupported later Boost input"},
		{"stopped_history", "rejected"}, {"incident", "incident"},
		{"broker", "reading evidence"}, {"margin", "reading evidence"}, {"refused_plan", "decisions"}, {"refused_plan_sale", "decisions"}, {"lapse", "decisions"}, {"second_release", "decisions"},
		{"refused_snapshot_while_selling", reservation},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			f := paperBuy
			if tc.want == reservation {
				f = paperSell
			}
			f.checkFault(t, func(r *laterRun) {
				in := orderReport(t, r, tc.kind)
				failOrder(t, r, in, tc.want, func(r *laterRun, s *StateResult) {
					switch tc.kind {
					case "stopped_history":
						r.verdicts.rejections = 2
						r.verdicts.inARow = []event.BoostRejectedOrder{{ClientOrderID: "tw-one"}, {ClientOrderID: "tw-two"}}
					case "incident":
						if err := r.gate.RestoreState("incident", event.EngineStatePayload{State: event.EngineStateHalted,
							Reason: event.EngineStateReasonRiskLimitBreached, Detail: "fixture"}, event.EngineStateScopedVersion); err != nil {
							t.Fatal(err)
						}
					case "refused_plan", "refused_plan_sale", "lapse", "second_release":
						unsupportedDecisions(t, r, s, tc.kind)
					case "refused_fill", "refused_snapshot_while_selling":
						if s.Err == nil {
							t.Fatal("expected handler refusal")
						}
					default:
						if s.Err != nil {
							t.Fatal(s.Err)
						}
					}
				})
			})
		})
	}
}

func testOrderDisagreement(t *testing.T) {
	for _, kind := range strings.Fields(`
		anchor_after_release valuation_after_release released_extra released_missing released_differs
		watch_missing watch_other watch_status watch_time watch_venue watch_after_rejection undecided_extra
		undecided_missing undecided_duplicate undecided_venue named cleared named_cleared pending
		pending_same_quantity_wrong_order pending_gate_only pending_split filled mark_duplicate mark_missing reused_client_id reused_release_id
		reused_synthetic_id`) {
		t.Run(kind, func(t *testing.T) {
			f := paperBuy
			if strings.HasPrefix(kind, "pending_") {
				f = paperSell
			}
			if kind == "reused_synthetic_id" {
				f = dryBuy
			}
			f.checkFault(t, func(r *laterRun) {
				want, _, _ := strings.Cut(kind, "_")
				input := "successor"
				switch want {
				case "mark":
					input = "refused_retirement"
					want = "refusal mark"
				case "reused":
					input = "second_release"
					want = strings.ReplaceAll(kind, "_", " ")
				case "watch":
					want = "watched"
				}
				if kind == "named_cleared" {
					input = "lifecycle_refused_after_release"
					want = "named Boost orders disagree with stated history"
				}
				switch kind {
				case "pending_same_quantity_wrong_order":
					want = "released Boost orders disagree"
				case "pending_gate_only", "pending_split":
					want = "pending Boost sell disagrees with stated release"
				}
				in := orderReport(t, r, input)
				failOrder(t, r, in, want, func(r *laterRun, s *StateResult) {
					cid := f.want(r).ClientOrderID
					o := r.released[cid]
					switch kind {
					case "anchor_after_release":
						g, _ := r.gate.BookSnapshot()
						g.AnchorID = "wrong"
						if err := r.gate.SetBook(g); err != nil {
							t.Fatal(err)
						}
					case "valuation_after_release":
						r.snapshot.NetLiquidation++
					case "released_extra":
						r.released["tw-other"] = o
					case "released_missing":
						delete(r.released, cid)
					case "released_differs":
						o.Quantity++
						r.released[cid] = o
					case "watch_missing":
						r.watch = nil
					case "watch_other":
						r.watch.order.ClientOrderID = "tw-other"
					case "watch_status":
						r.watch.status = "invalid"
					case "watch_time":
						r.watch.endedAt = refusalAt
					case "watch_venue":
						r.watch.venueID = "venue"
					case "watch_after_rejection":
						r.watch.afterRejection = true
					case "undecided_extra":
						r.verdicts.Release("tw-other")
					case "undecided_missing":
						r.verdicts.undecided = nil
					case "undecided_duplicate":
						r.verdicts.undecided = append(r.verdicts.undecided, r.verdicts.undecided[0])
					case "undecided_venue":
						r.verdicts.undecided[0].venueID = "venue"
					case "named", "cleared":
						injectLaterHistory(r.Handler, "history_"+kind)
					case "named_cleared":
						if !r.named[cid] || s.Err == nil {
							t.Fatal("expected refused report to name order")
						}
						r.named = nil
					case "pending", "pending_same_quantity_wrong_order", "pending_gate_only", "pending_split":
						o.ClientOrderID, o.Side, o.Quantity = "tw-phantom", event.OrderSideSell, 22
						if kind != "pending" {
							r.gate = f.start(t).gate
						}
						if kind == "pending_same_quantity_wrong_order" {
							delete(r.released, cid)
							r.release(o)
						}
						if kind == "pending_split" {
							part := o
							part.ClientOrderID, part.Quantity = cid, 10
							if err := r.gate.RestoreReleased(part, nil, time.Time{}, ""); err != nil {
								t.Fatal(err)
							}
							o.Quantity -= part.Quantity
						}
						if err := r.gate.RestoreReleased(o, nil, time.Time{}, ""); err != nil {
							t.Fatal(err)
						}
						if r.gate.PendingSells("SPY") != 22 {
							t.Fatal("expected phantom 22")
						}
					case "filled":
						var p event.TargetWeightFillPayload
						if err := json.Unmarshal(fillOf(t, r.Handler, o, 1).Payload, &p); err != nil {
							t.Fatal(err)
						}
						if err := r.gate.ObserveFill(p); err != nil {
							t.Fatal(err)
						}
					case "mark_duplicate":
						s.Decisions = append(s.Decisions, s.Decisions[0])
					case "mark_missing":
						s.Decisions = nil
					case "reused_client_id", "reused_release_id", "reused_synthetic_id":
						s.Decisions = laterDecisions(t, r, s, kind)
					}
				})
			})
		})
	}
	t.Run("applied_without_release", func(t *testing.T) {
		r := paperBuy.start(t)
		in := laterInput(t, r.Handler, "refused_lifecycle")
		in.Sequence = 6
		failOrder(t, r, in, "cannot state an applied Boost order status (ADR 0030 §2)", func(_ *laterRun, s *StateResult) { s.Err = nil; s.Decisions = nil })
	})
	t.Run("bar_payload", func(t *testing.T) {
		r := paperBuy.committed(t)
		in := laterInput(t, r.Handler, "bar")
		in.Sequence = 7
		failOrder(t, r, in, "schema version", func(_ *laterRun, s *StateResult) { s.Input.SchemaVersion++ })
	})
	t.Run("undecided_reversed", func(t *testing.T) {
		r := paperBuy.committed(t)
		first := r.released[paperBuy.want(r).ClientOrderID]
		second := first
		second.ClientOrderID = "tw-other"
		r.release(second)
		r.watch = &watched{order: second}
		r.verdicts.Release(second.ClientOrderID)
		l := boostOrders{h: r.Handler, mark: r.mark, markAt: r.markAt, strategy: committedBuyStrategy, entries: []boostOrder{{release: first}, {release: second}}}
		if err := l.check(); err != nil {
			t.Fatal(err)
		}
		slices.Reverse(r.verdicts.undecided)
		if err := l.check(); err == nil || !strings.Contains(err.Error(), "undecided") {
			t.Fatalf("reversed verdicts: %v", err)
		}
	})
	for _, kind := range strings.Fields(`
		snapshot_net_liquidation anchor source build hash times recorded_at schema release_malformed
		plan_malformed plan_mismatch tag mark_on_close target_watch target_undecided close_malformed`) {
		t.Run(kind, func(t *testing.T) { checkReleaseFault(t, kind) })
	}
}

func checkReleaseFault(t *testing.T, kind string) {
	f := paperBuy
	if kind == "anchor" {
		f = paperSell
	}
	want := "cannot state Boost decisions for market.session.closed:"
	if kind == "snapshot_net_liquidation" {
		want = "net liquidation"
	}
	if kind == "anchor" {
		want = "anchor"
	}
	if kind == "plan_mismatch" {
		want = "release disagrees"
	}
	if kind == "tag" {
		want = "plan disagrees"
	}
	if kind == "close_malformed" {
		want = "invalid session closed payload"
	}
	fault := func(r *laterRun, s *StateResult) {
		d := s.Decisions
		switch kind {
		case "snapshot_net_liquidation":
			if r.snapshot.NetLiquidation != 11000 || len(r.released) != 1 || r.released[f.want(r).ClientOrderID].Quantity != 57 {
				t.Fatal("handler did not buy 57 on swapped valuation")
			}
		case "anchor":
			g, _ := r.gate.BookSnapshot()
			g.AnchorID = "other"
			if err := r.gate.SetBook(g); err != nil {
				t.Fatal(err)
			}
		case "source":
			d[1].Source = "foreign"
		case "build":
			d[2].StrategyVersion += "other"
		case "hash":
			d[0].PayloadHash = event.HashPayload([]byte("other"))
		case "times":
			d[1].EventTime = d[1].EventTime.Add(time.Nanosecond)
		case "recorded_at":
			d[2].RecordedAt = d[2].RecordedAt.Add(time.Nanosecond)
		case "schema":
			d[2].SchemaVersion++
		case "release_malformed", "plan_malformed":
			i := 2
			if kind == "plan_malformed" {
				i = 1
			}
			d[i].Payload = []byte("{")
			d[i].PayloadHash = event.HashPayload(d[i].Payload)
		case "plan_mismatch", "tag":
			var p event.OrderPlannedPayload
			if err := json.Unmarshal(d[1].Payload, &p); err != nil {
				t.Fatal(err)
			}
			if kind == "tag" {
				p.Tag = "other"
			} else {
				p.Quantity++
			}
			replaceOrderPayload(t, &d[1], p)
		case "mark_on_close":
			changeOrderDecision(t, "extra_mark")(r, s)
		case "target_watch", "target_undecided":
			var p event.TargetsDecidedPayload
			if err := json.Unmarshal(d[0].Payload, &p); err != nil {
				t.Fatal(err)
			}
			if kind == "target_watch" {
				p.Boost.Watched.LimitPrice++
			} else {
				p.Boost.UndecidedOrders = nil
			}
			replaceOrderPayload(t, &d[0], p)
		case "close_malformed":
			s.Input.Payload = []byte("{}")
		}
	}
	r := f.start(t)
	prefix := bytes.Clone(r.log.Bytes())
	for i := 0; i < 2; i++ {
		if i == 1 {
			r = f.resume(t, prefix)
		}
		if kind == "snapshot_net_liquidation" {
			// The substituted input never reached the recorder. Repeat that
			// composition fault at the original input, not in the durable log.
			r = f.startValuation(t, 11000)
			if !bytes.Equal(prefix, r.log.Bytes()) {
				t.Fatal("swapped valuation changed prefix")
			}
		}
		failOrder(t, r, orderClose(t, r), want, fault)
		if kind == "close_malformed" && strings.Contains(r.construction.Error(), "cannot state Boost decisions") {
			t.Fatalf("undecodable close named as a decision fault: %v", r.construction)
		}
	}
	resumed := f.resume(t, prefix)
	f.commit(t, resumed)
	solo := f.committed(t)
	f.deliver(t, resumed, "bar")
	f.deliver(t, solo, "bar")
	if !bytes.Equal(resumed.log.Bytes(), solo.log.Bytes()) {
		t.Fatal("divergent valid continuation")
	}
}

// Give a later, counted close a second release group, optionally
// retaining one earlier identity (ADR 0030 §§2, 4).
func laterDecisions(t *testing.T, r *laterRun, s *StateResult, reuse string) []event.Envelope {
	t.Helper()
	if s.Err != nil || !r.counted {
		t.Fatal("expected a counted close", s.Err)
	}
	group, _ := r.rec.Committed("session")
	d := slices.Clone(group.Decisions[:len(group.Decisions)-1])
	at := refusalAt.Add(24 * time.Hour)
	old := orderplan.ClientOrderID(decisionID(r.cfg.AccountID, refusalAt), "SPY", "buy")
	cid := orderplan.ClientOrderID(decisionID(r.cfg.AccountID, at), "SPY", "buy")
	for i := range d {
		x := &d[i]
		x.EventTime = at
		x.ID = strings.ReplaceAll(x.ID, refusalAt.Format(time.RFC3339), at.Format(time.RFC3339))
		retain := i == 2 && reuse == "reused_release_id" || i == 3 && reuse == "reused_synthetic_id"
		if !retain {
			x.ID = strings.ReplaceAll(x.ID, old, cid)
		}
		x.Payload = bytes.ReplaceAll(x.Payload, []byte(refusalAt.Format(time.RFC3339)), []byte(at.Format(time.RFC3339)))
		if reuse != "reused_client_id" {
			x.Payload = bytes.ReplaceAll(x.Payload, []byte(old), []byte(cid))
		}
		x.PayloadHash = event.HashPayload(x.Payload)
	}
	return d
}

// A refused market input still needs the right source before its state
// can advance delivery (ADR 0030 §§1–3, docs/manual/engine.md,
// "Account state in tests").
func failForeignMarketInput(t *testing.T, r *laterRun, in event.Envelope, refusal, sourceError string) {
	t.Helper()
	in.Source = "other"
	failOrder(t, r, in, sourceError, nil)
	if r.cause == nil || !strings.Contains(r.cause.Error(), refusal) || len(r.prefix) != 0 {
		t.Fatalf("want handler refusal %q without decisions, got %v and %d decisions", refusal, r.cause, len(r.prefix))
	}
}

// The same offset-bearing inputs must reproduce the same refusal on a
// different host, including both cutoffs (ADR 0030 §1).
func TestBoostMarkRefusalLocalZone(t *testing.T) {
	original := time.Local
	defer func() { time.Local = original }()
	time.Local = time.FixedZone("EST", -5*60*60)
	r := paperBuy.approved(t, "first_holdings")
	p := event.MarkRecordedPayload{InstrumentID: "SPY", Price: 100, AsOf: refusalAt.In(time.Local), Source: event.AdapterIBKR}
	first := markIn(t, r, p)
	first.ID, first.Sequence = "mark:1", 3
	if _, reason := r.commitBook(t, first); reason != "" {
		t.Fatal(reason)
	}
	p.AsOf = p.AsOf.Add(-time.Minute)
	in := markIn(t, r, p)
	in.Sequence = 4
	_, live := r.commitBook(t, in)
	time.Local = time.UTC
	resumed := paperBuy.resume(t, r.log.Bytes())
	group, ok := resumed.rec.Committed(in.ID)
	const want = "targetweight: mark as of 2025-01-02 20:59:00 +0000 UTC does not follow the last, 2025-01-02 21:00:00 +0000 UTC"
	if !ok || live != want || group.Refusal != live {
		t.Fatalf("live %q, resumed %q, want %q", live, group.Refusal, want)
	}
}

// Replay prefixes a refusal with the input ID. Both must be free of the
// reserved diagnostic (docs/manual/engine.md, "Apply error inspection").
func TestBoostReservedPanicDiagnostic(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"mark_id", "does not follow the last"},
		{"mark_instrument", "targetweight: mark for QQQ(PANIC=foreign; this account trades SPY only"},
		{"snapshot_account", `snapshot for account "U(PANIC=x"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := paperBuy.committed(t)
			in := orderMark(t, r)
			switch tc.name {
			case "mark_id":
				in.ID = "mark:(PANIC=example"
			case "mark_instrument":
				in = markIn(t, r, event.MarkRecordedPayload{InstrumentID: "QQQ(PANIC=foreign", Price: 100, AsOf: refusalAt, Source: event.AdapterIBKR})
			case "snapshot_account":
				in = editSnapshot(t, paperBuy.snapshot(t, r), func(p *event.AccountCashSnapshotPayload) { p.AccountID = "U(PANIC=x" })
				in.ID = "s2:account.snapshot"
			}
			in.Sequence = 7
			before := bytes.Clone(r.log.Bytes())
			out, err := r.rec.Apply(t.Context(), in)
			if r.cause == nil || !strings.Contains(r.cause.Error(), tc.reason) {
				t.Fatalf("want handler refusal naming %q, got %v", tc.reason, r.cause)
			}
			paperBuy.resume(t, r.log.Bytes())
			if _, ok := r.rec.Committed(in.ID); ok || !r.rec.Failed() || len(out) != 0 || !bytes.Equal(before, r.log.Bytes()) {
				t.Fatalf("reserved diagnostic committed, delivered or left recorder usable: %v", err)
			}
			if err == nil || !strings.Contains(err.Error(), "journal:") || !strings.Contains(err.Error(), "reserved panic diagnostic") {
				t.Fatalf("want journal diagnostic, got %v", err)
			}
		})
	}
}

// The adapter reads the original decimal even when Boost refused the
// mark (ADR 0019, docs/manual/engine.md, "The book section").
func TestBoostMarkInexactNumbers(t *testing.T) {
	for _, tc := range []struct{ key, token, rounded, refusal string }{
		{"price", "100.00000000000000001", "100", ""},
		{"PRICE", "1e-400", "0", "price must be finite and positive"},
		{"BROKER_LAST", "100.00000000000000001", "100", ""},
		{"broker_last", "1e-400", "0", "a broker last that is set must be positive"},
	} {
		t.Run(tc.key+"/"+tc.token, func(t *testing.T) {
			r := paperBuy.start(t)
			before := bytes.Clone(r.log.Bytes())
			in := markIn(t, r, event.MarkRecordedPayload{InstrumentID: "SPY", Price: 100, AsOf: refusalAt.Add(time.Minute),
				Source: event.AdapterIBKR, BrokerLast: 100, BrokerLastSet: true})
			in.SchemaVersion = event.MarkRecordedEvidenceVersion
			field := strings.ToLower(tc.key)
			withToken := func(token string) event.Envelope {
				return editRaw(t, in, func(m map[string]json.RawMessage) {
					delete(m, field)
					m[tc.key] = json.RawMessage(token)
				})
			}
			bad := withToken(tc.token)
			want := "mark " + in.ID + " " + strings.ReplaceAll(field, "_", " ") + ": does not read back as the figure stated"
			t.Run("live", func(t *testing.T) {
				live := paperBuy.resume(t, before)
				live.failBook(t, bad, want)
				if tc.refusal == "" && live.cause != nil || tc.refusal != "" && (live.cause == nil || !strings.Contains(live.cause.Error(), tc.refusal)) {
					t.Fatalf("want handler refusal %q, got %v", tc.refusal, live.cause)
				}
			})
			t.Run("replay", func(t *testing.T) {
				// The rounded value has the same handler outcome. Pair its
				// state with the original token in a copy of the group.
				n := r.rec.Len()
				r.commitBook(t, withToken(tc.rounded))
				recovery := journal.Recovery{Header: journal.NewLogHeader(r.hash, r.strategyVersion), Entries: r.rec.Entries()}
				recovery.Entries[n].Envelope = bad
				fresh, _ := paperBuy.recorder(t)
				engine, err := replay.New(fresh.rec)
				if err != nil {
					t.Fatal(err)
				}
				err = journal.Resume(t.Context(), engine, fresh.rec, recovery)
				if err == nil || !strings.Contains(err.Error(), want) || !fresh.rec.Failed() || !bytes.Equal(before, fresh.log.Bytes()) {
					t.Fatalf("want replay to stop before the inexact mark with %q, got %v", want, err)
				}
			})
		})
	}
}

func TestBoostOrderMarkRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release bool
		resume  bool
	}{
		{"fresh", false, false},
		{"resumed", false, true},
		{"after_release", true, false},
		{"after_release_resumed", true, true},
	} {
		t.Run("foreign_source/"+tc.name, func(t *testing.T) {
			r := paperBuy.start(t)
			in := orderMark(t, r) // Same as-of as the accepted mark.
			in.ID, in.Sequence = "mark:2", 6
			if tc.release {
				paperBuy.commit(t, r)
				in.Sequence = 7
			}
			if tc.resume {
				r = paperBuy.resume(t, r.log.Bytes())
			}
			failForeignMarketInput(t, r, in, "does not follow the last", "the Boost mark source must be the configured adapter")
		})
	}
	testBoostOrderMarkOutcome(t)
}

// markIn is a second mark, mark:2 at sequence 6, after paperBuy's mark at
// sequence 5 (ADR 0030 §1).
func markIn(t *testing.T, r *laterRun, p event.MarkRecordedPayload) event.Envelope {
	t.Helper()
	in := reportOf(t, r.Handler, "mark:2", event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, p)
	in.Sequence, in.Source = 6, r.cfg.Adapter
	return in
}

// sameTextError has the text of a genuine mark refusal but not its type.
type sameTextError struct{ text string }

func (e sameTextError) Error() string { return e.text }

// A mark's outcome is the one its input earns against the stated mark: the
// writer re-derives it with the handler's own validator and refuses any
// other outcome, error type or text, or a retained mark the stated history
// does not explain, as a build error (ADR 0030 §§1–2).
func testBoostOrderMarkOutcome(t *testing.T) {
	stale := event.MarkRecordedPayload{InstrumentID: "SPY", Price: 100, AsOf: refusalAt, Source: event.AdapterIBKR}
	later := stale
	later.AsOf, later.Price = refusalAt.Add(time.Minute), 101
	staleText := fmt.Sprintf("targetweight: mark as of %s does not follow the last, %s", refusalAt, refusalAt)
	for _, tc := range []struct {
		name  string
		mark  event.MarkRecordedPayload
		apply func(h *Handler, in event.Envelope) error
		want  string
	}{
		{"accepted_stale", stale, func(*Handler, event.Envelope) error { return nil },
			"handler accepted a Boost mark that its input and the stated mark refuse: " + staleText},
		{"refused_valid", later, func(*Handler, event.Envelope) error { return errors.New("targetweight: refused") },
			"handler refused a Boost mark that its input and the stated mark accept"},
		{"refused_other_text", stale, func(*Handler, event.Envelope) error { return errors.New("targetweight: refused") },
			"handler's Boost mark refusal text disagrees with the stated mark"},
		{"refused_other_type", stale, func(*Handler, event.Envelope) error { return sameTextError{staleText} },
			"handler's Boost mark refusal type disagrees with the stated mark"},
		{"moved", stale, func(h *Handler, in event.Envelope) error {
			err := h.applyMark(in)
			h.mark = &later
			return err
		}, "handler's Boost mark disagrees with the stated mark"},
		{"explained_but_moved", stale, func(h *Handler, in event.Envelope) error {
			err := h.applyMark(in)
			h.mark = nil
			return err
		}, "handler's Boost mark disagrees with the stated mark"},
		{"markat_only", stale, func(h *Handler, in event.Envelope) error {
			err := h.applyMark(in)
			h.markAt = event.MarkRecordedEvidenceVersion
			return err
		}, "handler's Boost mark disagrees with the stated mark"},
	} {
		t.Run(tc.name+"/during_replay", func(t *testing.T) {
			live := paperBuy.start(t)
			before := bytes.Clone(live.log.Bytes())
			in := markIn(t, live, tc.mark)
			live.commitBook(t, in)
			recovery, err := journal.RecoverLog(bytes.NewReader(live.log.Bytes()))
			if err != nil || recovery.Torn != nil {
				t.Fatalf("recover: %v torn %v", err, recovery.Torn)
			}
			fresh, _ := paperBuy.recorder(t)
			fresh.writer.inner = &forgingHandler{Handler: fresh.Handler, apply: func(ctx context.Context, input event.Envelope) ([]event.Envelope, error) {
				if input.ID == in.ID {
					return nil, tc.apply(fresh.Handler, input)
				}
				return fresh.Handler.Apply(ctx, input)
			}}
			err = journal.Resume(t.Context(), fresh.rec, fresh.rec, recovery)
			var divergence *journal.ResumeDivergenceError
			if !errors.As(err, &divergence) || divergence.Input != in.ID || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want replay divergence for %s naming %q, got %v", in.ID, tc.want, err)
			}
			if _, ok := fresh.rec.Committed(in.ID); ok || !fresh.rec.Failed() || !bytes.Equal(before, fresh.log.Bytes()) {
				t.Fatal("replay committed the substituted mark or changed the previous groups")
			}
		})
		for _, resume := range []bool{false, true} {
			name := tc.name + "/fresh"
			if resume {
				name = tc.name + "/resumed"
			}
			t.Run(name, func(t *testing.T) {
				r := paperBuy.start(t)
				if resume {
					r = paperBuy.resume(t, r.log.Bytes())
				}
				h := r.Handler
				r.writer.inner = &forgingHandler{Handler: h, apply: func(_ context.Context, in event.Envelope) ([]event.Envelope, error) {
					return nil, tc.apply(h, in)
				}}
				r.failBook(t, markIn(t, r, tc.mark), tc.want)
			})
		}
	}
	// Genuine refusals commit with the handler's own text (ADR 0015,
	// ADR 0030 §1); each error's dynamic type is pinned.
	for _, tc := range []struct {
		name, want, typ string
		edit            func(*event.Envelope)
	}{
		{"stale", staleText, "*errors.errorString", nil},
		{"instrument", "targetweight: mark for QQQ; this account trades SPY only", "*errors.errorString", func(in *event.Envelope) {
			p := stale
			p.InstrumentID, p.AsOf = "QQQ", later.AsOf
			replaceOrderPayload(t, in, p)
		}},
		{"schema", "targetweight: market.mark.recorded schema version 99 is not one of the versions [1 2 3] this build reads (ADR 0015)", "*errors.errorString", func(in *event.Envelope) { in.SchemaVersion = 99 }},
		{"wrong_field_type", "targetweight: decode market.mark.recorded mark:2: json: cannot unmarshal number into Go struct field MarkRecordedPayload.instrument_id of type string", "*fmt.wrapError", func(in *event.Envelope) {
			in.Payload = []byte(`{"instrument_id":5}`)
			in.PayloadHash = event.HashPayload(in.Payload)
		}},
		{"invalid_value", "targetweight: market.mark.recorded mark:2: invalid mark recorded payload: price must be finite and positive", "*fmt.wrapError", func(in *event.Envelope) {
			p := later
			p.Price = -1
			replaceOrderPayload(t, in, p)
		}},
	} {
		t.Run("genuine/"+tc.name, func(t *testing.T) {
			r := paperBuy.start(t)
			in := markIn(t, r, stale)
			if tc.edit != nil {
				tc.edit(&in)
			}
			_, err := markRefusal(in, "SPY", r.mark)
			if err == nil || err.Error() != tc.want || reflect.TypeOf(err).String() != tc.typ {
				t.Fatalf("validator: %T %v", err, err)
			}
			mark, at := r.mark, r.markAt
			if _, refusal := r.commitBook(t, in); refusal != tc.want || reflect.TypeOf(r.cause) != reflect.TypeOf(err) {
				t.Fatalf("refusal %T %q, want %s %q", r.cause, refusal, tc.typ, tc.want)
			}
			if r.mark != mark || r.markAt != at {
				t.Fatal("a refused mark moved the handler's mark")
			}
			again := paperBuy.resume(t, r.log.Bytes())
			if !reflect.DeepEqual(again.mark, r.mark) || again.markAt != r.markAt {
				t.Fatal("replay disagrees with the live mark")
			}
		})
	}
}

func TestBoostOrderMarketInputs(t *testing.T) {
	for _, tc := range []struct {
		name, kind, refusal, sourceError string
		release                          bool
	}{
		{"second_bar", "second_bar", "a second bar for SPY", "the Boost bar source must be marketdata", false},
		{"stale_bar", "second_bar", "does not follow the last session", "the Boost bar source must be marketdata", true},
		{"duplicate_close", "session", "does not follow the last", "the Boost session source must be marketdata", true},
	} {
		t.Run("refused_foreign_source/"+tc.name, func(t *testing.T) {
			r := paperBuy.start(t)
			in := laterInput(t, r.Handler, tc.kind)
			in.Sequence = 6
			if tc.release {
				paperBuy.commit(t, r)
				in.Sequence = 7
			}
			if tc.kind == "session" {
				in.ID = "session:again"
			}
			resumed := paperBuy.resume(t, r.log.Bytes())
			t.Run("fresh", func(t *testing.T) { failForeignMarketInput(t, r, in, tc.refusal, tc.sourceError) })
			t.Run("resumed", func(t *testing.T) { failForeignMarketInput(t, resumed, in, tc.refusal, tc.sourceError) })
		})
	}
	t.Run("dry_opening_source", func(t *testing.T) {
		h, w := boostOpening(t, false)
		in := boostOpeningBar(t, h, "SPY")
		in.Source = "other"
		if out, err := w.Apply(t.Context(), in); err == nil || !strings.Contains(err.Error(), "source") || len(out) != 0 || h.bar == nil {
			t.Fatalf("foreign opening bar: %d decisions, %v", len(out), err)
		}
	})
	for _, kind := range []string{"bar", "mark", "session"} {
		t.Run("source/"+kind, func(t *testing.T) {
			f := laterStart{mode: event.TradingModePaper}
			if kind == "session" {
				f.mode = event.TradingModeDryRun // quiet close
			}
			r := f.start(t, nil)
			prefix := bytes.Clone(r.log.Bytes())
			for _, run := range []*laterRun{r, f.start(t, prefix)} {
				in := laterInput(t, run.Handler, kind)
				in.Sequence, in.Source = 3, "other"
				failOrder(t, run, in, "source", nil)
				if run.cause != nil {
					t.Fatal(run.cause)
				}
			}
		})
	}
	for _, kind := range []string{"adjusted_close", "mark_price", "mark_version"} {
		t.Run(kind, func(t *testing.T) {
			r := paperBuy.approved(t, "first_holdings")
			in := laterInput(t, r.Handler, "mark")
			if kind == "adjusted_close" {
				in = boostOpeningBar(t, r.Handler, "SPY")
			}
			in.Sequence = 3
			other := in
			want := "mark"
			switch kind {
			case "adjusted_close":
				want = "bar"
				var bar event.CompletedBarAdjustedPayload
				if err := json.Unmarshal(in.Payload, &bar); err != nil {
					t.Fatal(err)
				}
				bar.Adjusted.High, bar.Adjusted.Close = 101, 101
				replaceOrderPayload(t, &other, bar)
			case "mark_price":
				var mark event.MarkRecordedPayload
				if err := json.Unmarshal(in.Payload, &mark); err != nil {
					t.Fatal(err)
				}
				mark.Price++
				replaceOrderPayload(t, &other, mark)
			case "mark_version":
				other.SchemaVersion = event.MarkRecordedEvidenceVersion
			}
			r.writer.inner = &swapHandler{boostOpeningProbe: r.boostOpeningProbe, swap: map[string]event.Envelope{in.ID: other}}
			failOrder(t, r, in, want+" disagrees", nil)
			if r.cause != nil {
				t.Fatal(r.cause)
			}
		})
	}
	t.Run("unsupported_mark_schema", func(t *testing.T) {
		r := paperBuy.approved(t, "first_holdings")
		in := orderMark(t, r)
		in.Sequence = 3
		failOrder(t, r, in, "schema version 99", func(_ *laterRun, s *StateResult) {
			s.Input.SchemaVersion = 99
		})
	})
	t.Run("session_missing_bar_instrument", func(t *testing.T) {
		r := paperBuy.start(t)
		failOrder(t, r, orderClose(t, r), "session does not match the stated Boost bar", func(_ *laterRun, s *StateResult) {
			replaceOrderPayload(t, &s.Input, event.SessionClosedPayload{PeriodEnd: refusalAt, InstrumentIDs: []string{"QQQ"}})
		})
	})
	t.Run("dropped_close", func(t *testing.T) {
		r := paperBuy.start(t)
		r.writer.inner = &forgingHandler{Handler: r.Handler, apply: func(context.Context, event.Envelope) ([]event.Envelope, error) {
			return nil, nil
		}}
		r.failBook(t, orderClose(t, r), "counted close")
	})
	t.Run("quiet_decisions", func(t *testing.T) {
		r := paperBuy.start(t)
		failOrder(t, r, orderClose(t, r), "quiet", func(r *laterRun, _ *StateResult) { r.decideFrom = refusalAt.Add(time.Hour) })
	})
	// A quiet close must still name the stated SPY bar for its period; only
	// a gap with neither SPY nor a bar is quiet without one (ADR 0026
	// point 5, ADR 0030 §1).
	t.Run("quiet_swapped_close", func(t *testing.T) {
		f := laterStart{mode: event.TradingModeDryRun}
		live := f.start(t, nil)
		for _, r := range []*laterRun{live, f.start(t, live.log.Bytes())} {
			in := laterInput(t, r.Handler, "session")
			in.Sequence = 3
			failOrder(t, r, in, "quiet session does not name the stated Boost bar", func(_ *laterRun, s *StateResult) {
				replaceOrderPayload(t, &s.Input, event.SessionClosedPayload{PeriodEnd: refusalAt, InstrumentIDs: []string{"QQQ"}})
			})
		}
	})
	t.Run("quiet_close_after_bar", func(t *testing.T) {
		f := laterStart{mode: event.TradingModeDryRun}
		live := f.start(t, nil)
		for _, r := range []*laterRun{live, f.start(t, live.log.Bytes())} {
			in := laterInput(t, r.Handler, "session")
			in.Sequence = 3
			if _, reason := r.commitBook(t, in); reason != "" {
				t.Fatal(reason)
			}
		}
	})
	t.Run("quiet_period", func(t *testing.T) {
		r := laterStart{mode: event.TradingModeDryRun}.start(t, nil)
		in := laterInput(t, r.Handler, "session")
		in.Sequence = 3
		failOrder(t, r, in, "counted close", func(r *laterRun, _ *StateResult) { r.lastPeriod = refusalAt.Add(-time.Second) })
	})
}

func TestBoostOrderSnapshot(t *testing.T) {
	for _, kind := range []string{"currency", "early", "late"} {
		t.Run(kind, func(t *testing.T) {
			r := paperBuy.approved(t, "first_holdings")
			bar := boostOpeningBar(t, r.Handler, "SPY")
			bar.Sequence = 3
			snap := editSnapshot(t, paperBuy.snapshot(t, r), func(p *event.AccountCashSnapshotPayload) {
				switch kind {
				case "currency":
					p.Currency = "EUR"
				case "early":
					p.AsOf = refusalAt.Add(-time.Second)
				case "late":
					p.AsOf = refusalAt.Add(time.Second)
				}
			})
			for _, in := range []event.Envelope{bar, snap, orderMark(t, r)} {
				if _, reason := r.commitBook(t, in); reason != "" {
					t.Fatal(reason)
				}
			}
			if kind == "currency" {
				failOrder(t, r, orderClose(t, r), "USD", nil)
				if len(r.released) != 1 {
					t.Fatal("expected handler release against unpaired snapshot")
				}
				return
			}
			// A cutoff before or after the close withholds one target, which
			// the builder states with no release (ADR 0030 §§1–2).
			in := orderClose(t, r)
			s, reason := r.commitBook(t, in)
			group, _ := r.rec.Committed(in.ID)
			if reason != "" || len(s.Orders) != 0 || len(r.released) != 0 || len(group.Decisions) != 2 {
				t.Fatalf("stale close: %s", reason)
			}
			var target event.TargetsDecidedPayload
			if json.Unmarshal(group.Decisions[0].Payload, &target) != nil || json.Unmarshal(r.prefix[0].Payload, &target) != nil || target.WithheldReason != event.WithheldStaleAccountSnapshot {
				t.Fatal("expected handler to withhold for snapshot cutoff")
			}
		})
	}
	for _, when := range []string{"at_release", "after_release"} {
		t.Run(when, func(t *testing.T) {
			r := paperSell.start(t)
			in := orderClose(t, r)
			if when == "after_release" {
				paperSell.commit(t, r)
				in = orderReport(t, r, "successor")
			}
			g, _ := r.gate.BookSnapshot()
			g.Positions["SPY"]++
			if err := r.gate.SetBook(g); err != nil {
				t.Fatal(err)
			}
			failOrder(t, r, in, "gate book disagrees", nil)
		})
	}
	// The gate's account observation, the snapshot PendingSells nets for,
	// is the stated snapshot's cutoff and holdings; only the observation is
	// substituted here, so the gate book agrees (ADR 0030 §2, ADR 0026 D7-F).
	for _, kind := range []string{"spy_121", "spy_plus_abc"} {
		for _, when := range []string{"before_release", "at_release", "after_release"} {
			for _, resume := range []bool{false, true} {
				name := "observation/holdings/" + kind + "/fresh"
				if resume {
					name = "observation/holdings/" + kind + "/resumed"
				}
				t.Run(name+"/"+when, func(t *testing.T) {
					r := paperSell.start(t)
					in := orderClose(t, r)
					switch when {
					case "before_release":
						in = markIn(t, r, event.MarkRecordedPayload{InstrumentID: "SPY", Price: 101, AsOf: bookAt, Source: event.AdapterIBKR})
					case "after_release":
						paperSell.commit(t, r)
						in = orderReport(t, r, "successor")
					}
					if resume {
						r = paperSell.resume(t, r.log.Bytes())
					}
					p := *r.snapshot
					if kind == "spy_121" {
						p.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: 121}}
					} else {
						p.Positions = slices.Concat([]event.AccountPosition{{InstrumentID: "ABC", Quantity: 5}}, p.Positions)
					}
					if err := r.gate.ObserveAccount(p); err != nil {
						t.Fatal(err)
					}
					failOrder(t, r, in, "gate account observation disagrees with the accepted snapshot", nil)
				})
			}
		}
	}
	// A flat holding is absent. Neither a zero row nor a repeated row
	// can replace the accepted observation (ADR 0030 §2, ADR 0026 D7-F).
	for _, tc := range []struct {
		name      string
		positions []event.AccountPosition
		want      string
	}{
		{"zero", []event.AccountPosition{{InstrumentID: "SPY"}}, "an empty holding is stated by absence"},
		{"repeated", []event.AccountPosition{{InstrumentID: "SPY", Quantity: 1}, {InstrumentID: "SPY", Quantity: 50}}, "positions must be strictly ascending"},
	} {
		t.Run("observation/positions/"+tc.name, func(t *testing.T) {
			r := paperBuy.start(t)
			in := editSnapshot(t, paperBuy.snapshot(t, r), func(p *event.AccountCashSnapshotPayload) {
				p.AsOf, p.Positions = bookAt, tc.positions
			})
			in.ID, in.Sequence = "s2:account.snapshot", 6
			if s, reason := r.commitBook(t, in); !strings.Contains(reason, tc.want) || len(s.Book) != 0 {
				t.Fatalf("want refusal %q with unchanged books, got %q", tc.want, reason)
			}
			next := markIn(t, r, event.MarkRecordedPayload{InstrumentID: "SPY", Price: 101, AsOf: bookAt, Source: event.AdapterIBKR})
			next.Sequence = 7
			if _, reason := r.commitBook(t, next); reason != "" {
				t.Fatal(reason)
			}
			paperBuy.resume(t, r.log.Bytes())
		})
	}
	t.Run("observation/positions/flat", func(t *testing.T) {
		r := paperBuy.approved(t, "first_holdings")
		in := editSnapshot(t, paperBuy.snapshot(t, r), func(p *event.AccountCashSnapshotPayload) {
			p.Positions = []event.AccountPosition{}
		})
		in.Sequence = 3
		if _, reason := r.commitBook(t, in); reason != "" {
			t.Fatal(reason)
		}
		if _, held, ok := r.gate.AccountObservation(); !ok || len(held) != 0 {
			t.Fatalf("want a flat observation, got %v", held)
		}
		mark := orderMark(t, r)
		mark.Sequence = 4
		if _, reason := r.commitBook(t, mark); reason != "" {
			t.Fatal(reason)
		}
		r = paperBuy.resume(t, r.log.Bytes())
		// A zero key in the gate alone must not compare equal to absence.
		p := *r.snapshot
		p.Positions = []event.AccountPosition{{InstrumentID: "SPY"}}
		if err := r.gate.ObserveAccount(p); err != nil {
			t.Fatal(err)
		}
		mark.ID, mark.Sequence = "mark:2", 5
		failOrder(t, r, mark, "gate account observation disagrees with the accepted snapshot", nil)
	})
	// With no stated snapshot the gate holds no observation, and the gate
	// book's own diagnostic comes before the observation's (ADR 0030 §2).
	t.Run("observation/before_snapshot", func(t *testing.T) {
		r := paperBuy.approved(t, "first_holdings")
		in := boostOpeningBar(t, r.Handler, "SPY")
		in.Sequence = 3
		p := event.AccountPositionsSnapshotPayload{AccountID: r.cfg.AccountID, AsOf: refusalAt, Currency: "USD", NetLiquidation: 10000}
		if err := r.gate.ObserveAccount(p); err != nil {
			t.Fatal(err)
		}
		failOrder(t, r, in, "gate account observation has no accepted Boost snapshot", nil)
	})
	// A book the gate took with no accepted snapshot is not the stated
	// gate book, null before the first snapshot (ADR 0030 §2).
	t.Run("observation/book_before_snapshot", func(t *testing.T) {
		r := paperBuy.approved(t, "first_holdings")
		in := boostOpeningBar(t, r.Handler, "SPY")
		in.Sequence = 3
		if _, held := r.gate.BookSnapshot(); held {
			t.Fatal("the gate holds a book before the first snapshot")
		}
		b := reconcile.Book{AnchorID: "forged", AsOf: refusalAt, Positions: map[string]int64{"SPY": 1}, Currency: "USD"}
		if err := r.gate.SetBook(b); err != nil {
			t.Fatal(err)
		}
		failOrder(t, r, in, "gate book has no accepted Boost snapshot", nil)
	})
	t.Run("observation/book_first", func(t *testing.T) {
		r := paperBuy.start(t)
		g, _ := r.gate.BookSnapshot()
		g.Positions["SPY"]++
		if err := r.gate.SetBook(g); err != nil {
			t.Fatal(err)
		}
		p := *r.snapshot
		p.AsOf = bookAt
		if err := r.gate.ObserveAccount(p); err != nil {
			t.Fatal(err)
		}
		later := event.MarkRecordedPayload{InstrumentID: "SPY", Price: 101, AsOf: refusalAt.Add(time.Minute), Source: event.AdapterIBKR}
		failOrder(t, r, markIn(t, r, later), "gate book disagrees with the accepted snapshot", nil)
	})
	// A snapshot refused before the gate observes it leaves the observation
	// alone and commits; an observation a refused snapshot moved is not
	// stated evidence and stops for a person (ADR 0030 §2).
	t.Run("observation/refused_snapshot/check_book", func(t *testing.T) {
		r := paperSell.start(t)
		// A changed holding opens an incident. The missing input ID makes
		// checkBook fail stamping its result after ObserveAccount (ADR 0030 §2).
		in := bookSnapshot(t, r.Handler, "", 6, bookAt, 7600)
		failOrder(t, r, in, "cannot state a Boost incident", nil)
		if r.cause == nil || !strings.Contains(r.cause.Error(), "input id is required") {
			t.Fatalf("want a failed reconciliation result, got %v", r.cause)
		}
		if at, held, ok := r.gate.AccountObservation(); !ok || !at.Equal(bookAt) || held["SPY"] != 22 {
			t.Fatalf("refused snapshot did not move the observation: %v %v", at, held)
		}
	})
	for _, kind := range []string{"genuine_pre_observe", "observation_only"} {
		t.Run("observation/refused_snapshot/"+kind, func(t *testing.T) {
			r := paperSell.start(t)
			in := editSnapshot(t, bookSnapshot(t, r.Handler, "s2:account.snapshot", 6, refusalAt.Add(-time.Hour), 7600), func(p *event.AccountCashSnapshotPayload) {
				p.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: 120}}
			})
			if kind == "genuine_pre_observe" {
				before, _, _ := r.gate.AccountObservation()
				if _, refusal := r.commitBook(t, in); !strings.Contains(refusal, "does not follow the last") {
					t.Fatalf("refusal %q", refusal)
				}
				if after, _, _ := r.gate.AccountObservation(); !after.Equal(before) {
					t.Fatal("a snapshot refused before observation moved the observation")
				}
				return
			}
			h := r.Handler
			r.writer.inner = &forgingHandler{Handler: h, apply: func(ctx context.Context, in event.Envelope) ([]event.Envelope, error) {
				out, err := h.Apply(ctx, in)
				p, _ := readBoostBasis(in)
				if observeErr := h.gate.ObserveAccount(p.p.AccountPositionsSnapshotPayload); observeErr != nil {
					t.Fatal(observeErr)
				}
				return out, err
			}}
			r.failBook(t, in, "gate account observation disagrees with the accepted snapshot")
		})
	}
}

func TestBoostOrderTargetHistory(t *testing.T) {
	for _, kind := range []string{"named", "cleared", "retired", "working", "rejected", "replan", "withheld replan", "restored sale"} {
		t.Run(kind, func(t *testing.T) {
			r := paperBuy.start(t)
			failOrder(t, r, orderClose(t, r), kind, func(_ *laterRun, s *StateResult) {
				d := &s.Decisions[0]
				var target event.TargetsDecidedPayload
				if err := json.Unmarshal(d.Payload, &target); err != nil {
					t.Fatal(err)
				}
				b := &target.Boost
				switch kind {
				case "named":
					b.NamedOrders = []string{b.Watched.ClientOrderID}
				case "cleared":
					b.ClearedOrders = []event.BoostUndecidedOrder{{ClientOrderID: "tw-old", Side: "buy", Released: 1, LimitPrice: 100}}
				case "retired":
					b.RetiredOrders = []event.BoostRetiredOrder{{ClientOrderID: "tw-old", Side: "buy", Released: 1, LimitPrice: 100, RetiredAt: refusalAt}}
				case "working":
					o := b.Watched
					o.ClientOrderID = "tw-old"
					b.WorkingOrders = []event.BoostWatchedOrder{o}
				case "rejected":
					b.VenueRejections = 1
					b.RejectedInARow = []event.BoostRejectedOrder{{ClientOrderID: "tw-old"}}
				case "replan":
					b.Replan = event.BoostReplan{Cause: event.ReplanCauseRejected, ClientOrderID: "tw-old", Released: 1}
				case "withheld replan":
					b.ReplanWithheld = event.BoostReplan{Cause: event.ReplanCauseRejected, ClientOrderID: "tw-old", Released: 1}
				case "restored sale":
					b.RestoredSale = &event.BoostRestoredSale{IncidentID: "incident"}
				}
				if err := target.ValidateSchema(d.SchemaVersion); err != nil {
					t.Fatal(err)
				}
				replaceOrderPayload(t, d, target)
			})
		})
	}
}

func TestBoostOrderPriceEvidence(t *testing.T) {
	// Without a current mark, every mark field must be unset (ADR 0026 point 3).
	t.Run("unset_band_mark", func(t *testing.T) {
		var bar event.CompletedBarAdjustedPayload
		bar.Raw.Close = 100
		orders := boostOrders{bar: &bar}
		for _, mark := range []*event.MarkRecordedPayload{nil, {AsOf: refusalAt.Add(-time.Second), Price: 100}} {
			orders.mark = mark
			if !orders.matchesBandMark(event.RiskFigures{ReferencePrice: 100}, refusalAt) {
				t.Fatalf("rejected unset figures with mark %+v", mark)
			}
			for _, figures := range []event.RiskFigures{
				{ReferencePrice: 100, MarkSet: true},
				{ReferencePrice: 100, MarkSource: event.MarkSourceOfficialClose},
				{ReferencePrice: 100, Mark: 100},
				{ReferencePrice: 100, MarkDeviation: .01},
			} {
				if orders.matchesBandMark(figures, refusalAt) {
					t.Fatalf("accepted %+v with mark %+v", figures, mark)
				}
			}
		}
	})
	t.Run("target_close", func(t *testing.T) {
		r := paperBuy.start(t)
		failOrder(t, r, orderClose(t, r), "adjusted close", func(_ *laterRun, s *StateResult) {
			d := &s.Decisions[0]
			var target event.TargetsDecidedPayload
			if err := json.Unmarshal(d.Payload, &target); err != nil {
				t.Fatal(err)
			}
			target.Boost.Close++
			replaceOrderPayload(t, d, target)
		})
	})
	for _, kind := range []string{"mark", "source", "deviation", "reference", "missing"} {
		t.Run(kind, func(t *testing.T) {
			r := paperBuy.start(t)
			failOrder(t, r, orderClose(t, r), "band mark", func(r *laterRun, s *StateResult) {
				id := paperBuy.want(r).ClientOrderID
				o := r.released[id]
				switch kind {
				case "mark":
					o.Figures.Mark++
				case "source":
					o.Figures.MarkSource = event.MarkSourceOfficialClose
				case "deviation":
					o.Figures.MarkDeviation = .01
				case "reference":
					o.Figures.ReferencePrice++
				case "missing":
					o.Figures.MarkSet, o.Figures.Mark = false, 0
				}
				r.released[id], r.watch.order = o, o
				replaceOrderPayload(t, &s.Decisions[2], o)
			})
		})
	}
}

// boostExitClose stages the inputs up to a close in the five-session exit
// series from TestBoostSecondDryBuy (docs/manual/boost.md, "The rule in
// plain words"). Only the fifth adjusted close exceeds the five-day mean.
func (f orderFixture) boostExitClose(t *testing.T, r *laterRun, day int, current bool, commit func(event.Envelope) event.AccountStatePayload) (event.Envelope, event.AccountStatePayload) {
	t.Helper()
	at := refusalAt.AddDate(0, 0, day)
	bar := boostOpeningBar(t, r.Handler, "SPY")
	bar.ID = fmt.Sprintf("bar:%d", day)
	var b event.CompletedBarAdjustedPayload
	if err := json.Unmarshal(bar.Payload, &b); err != nil {
		t.Fatal(err)
	}
	b.PeriodEnd, b.AdjustedBase = at, "2024-12-27"
	if day == 1 {
		b.Adjusted.High, b.Adjusted.Close = 101, 101
	}
	replaceOrderPayload(t, &bar, b)
	barState := commit(bar)
	if current {
		snap := editSnapshot(t, f.snapshot(t, r), func(p *event.AccountCashSnapshotPayload) { p.AsOf = at })
		snap.ID = fmt.Sprintf("s%d:account.snapshot", day+1)
		mark := reportOf(t, r.Handler, fmt.Sprintf("mark:%d", day), event.MarkRecordedEventType, event.MarkRecordedEvidenceVersion,
			event.MarkRecordedPayload{InstrumentID: "SPY", Price: 100, AsOf: at, Source: event.AdapterIBKR, BrokerLastSet: true, BrokerLast: 101})
		mark.Source = r.cfg.Adapter
		if len(commit(snap).Orders) != 0 || len(commit(mark).Orders) != 0 {
			t.Fatal("unexpected order replacement before close")
		}
	}
	in := orderClose(t, r)
	in.ID = fmt.Sprintf("close:%d", day)
	replaceOrderPayload(t, &in, event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
	return in, barState
}

// The approval restores the latch. Three quiet closes and the first
// decision at 100 put the next close above its five-day mean, so the
// target changes and the unchanged holding needs another dry buy
// (docs/manual/boost.md, "The rule in plain words" and "The one order").
func TestBoostSecondDryBuy(t *testing.T) {
	r := dryBuy.approved(t, "fresh_with_book_latched")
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
	var first event.StateOrder
	var firstRelease event.OrderReleasedPayload
	var second event.StateOrder
	for _, day := range []int{-6, -3, -2, 0, 1} {
		at := refusalAt.AddDate(0, 0, day)
		closeInput, barState := dryBuy.boostExitClose(t, r, day, day >= 0, commit)
		if day == 1 {
			first.Delivery, first.ReleasingInputID = "released", new("bar:1")
			if !reflect.DeepEqual(barState.Orders, []event.StateOrder{first}) {
				t.Fatal("first buy changed at delivery")
			}
		}
		s := commit(closeInput)
		if day < 0 {
			continue
		}
		if len(s.Orders) != 1 || s.Strategy.Boost.Latched != (day == 0) {
			t.Fatalf("day %d: unexpected orders or latch: %+v", day, s)
		}
		if day == 0 {
			first = s.Orders[0]
			firstRelease = r.released[first.ClientOrderID]
			if first.Quantity != 97 || first.End == nil || first.Delivery != "committed" {
				t.Fatalf("first dry buy: %+v", first)
			}
			continue
		}
		closeInput.Sequence = seq
		want := dryBuy.expected(r, closeInput)
		o := &want.Orders[0]
		o.Tag, o.CausingInputID = decisionID(r.cfg.AccountID, at), closeInput.ID
		o.ClientOrderID = orderplan.ClientOrderID(o.Tag, "SPY", "buy")
		o.ReleaseDecisionID = "risk-order-released:" + o.ClientOrderID
		o.SyntheticEndID = new("synthetic-lifecycle:" + o.ClientOrderID)
		o.End.CauseID, o.End.EndedAt = *o.SyntheticEndID, at
		if !reflect.DeepEqual(s, want) || len(r.released) != 2 || !reflect.DeepEqual(r.released[first.ClientOrderID], firstRelease) {
			t.Fatalf("second dry buy: %+v, want %+v", s, want)
		}
		second = *o
	}

	resumed := dryBuy.resume(t, r.log.Bytes())
	next := laterInput(t, r.Handler, "successor")
	next.Sequence = seq + 1
	second.Delivery, second.ReleasingInputID = "released", &next.ID
	for _, run := range []*laterRun{r, resumed} {
		s, reason := run.commitBook(t, next)
		if reason != "" || !reflect.DeepEqual(s.Orders, []event.StateOrder{second}) {
			t.Fatalf("second delivery: %s %+v", reason, s.Orders)
		}
	}
	if !bytes.Equal(r.log.Bytes(), resumed.log.Bytes()) {
		t.Fatal("second dry buy delivery diverged on resume")
	}
}
