package main

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// Inject only the outer Apply result of a counter or reservation failure
// inside the writer (ADR 0027, note of 2026-12-17, ADR 0030 §§1, 3).
// The ordinary refusal goes through the real handler.
func TestProcessingFailureCommitsNoStateAndBlocksRestart(t *testing.T) {
	for _, name := range []string{"fill", "lifecycle", "retirement", "plain/boost", "plain/momentum", "prefix"} {
		t.Run(name, func(t *testing.T) {
			if name == "prefix" {
				fsPrefix(t).exercise(t)
				return
			}
			strategy := "momentum"
			if name == "retirement" || name == "plain/boost" {
				strategy = "boost"
			}
			plain := strings.HasPrefix(name, "plain/")
			c, o := fsReleased(t, strategy, !plain)
			at := c.last().EventTime.Add(time.Minute)
			c.counted = "targetweight: buy tw-buy refused: buy cost: debit exceeds the finite monetary range"
			c.diagnostic = "buy tw-buy refused"
			switch name {
			case "fill":
				c.fill(t, o, "last", o.Quantity, at)
			case "lifecycle":
				p := event.LimitOrderLifecyclePayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "order:11:7",
					InstrumentID: o.InstrumentID, Side: o.Side, Quantity: o.Quantity, QuantityScale: o.QuantityScale, LimitPrice: o.LimitPrice,
					Status: event.OrderLifecycleStatusCanceled, OccurredAt: at}
				c.add(t, "lifecycle:last", event.OrderLifecycleEventType, p.SchemaVersion(), at, p)
			case "retirement":
				c.retire(t, o, at)
				c.counted, c.diagnostic = "the count is broken", "the count is broken"
			default:
				c.counted = ""
				one := event.QuantityUnits(o.QuantityScale)
				if o.Quantity <= one {
					t.Fatal("need more than one share")
				}
				c.fill(t, o, "part", one, at)
				unknown := o
				unknown.ClientOrderID = "tw-unknown"
				c.fill(t, unknown, "unknown", one, at.Add(time.Minute))
				c.diagnostic = "targetweight: execution.fill fill:unknown: risklimit: report names order tw-unknown, which the gate never released"
				if strategy == "momentum" {
					c.diagnostic = "targetweight: execution.fill fill:unknown names order tw-unknown, which this run never released"
				}
				c.plain = true
				c.fill(t, o, "rest", o.Quantity-one, at.Add(2*time.Minute))
			}
			c.exercise(t)
		})
	}
}

type fsCase struct {
	startFixture
	comp                composition
	inputs              []event.Envelope
	counted, diagnostic string
	prefix              []event.Envelope
	releases            []event.Envelope
	plain               bool
}

func fsOpen(t *testing.T, f startFixture) *fsCase {
	at := mustAsOf(t, f.opts.asOf)
	comp, err := compose(f.opts.configPath, f.opts.build, at)
	startCheck(t, err)
	c := &fsCase{startFixture: f, comp: comp, inputs: []event.Envelope{comp.configEnvelope}}
	if f.opts.approvalPath != "" {
		in, err := approvalEnvelope(f.approval, comp, at)
		startCheck(t, err)
		c.inputs = append(c.inputs, in)
	}
	return c
}

func (c *fsCase) last() event.Envelope { return c.inputs[len(c.inputs)-1] }

func (c *fsCase) target() event.Envelope {
	if c.plain {
		return c.inputs[len(c.inputs)-2]
	}
	return c.last()
}

func fsPayload(t *testing.T, version uint32, p interface{ Validate() error }) []byte {
	startCheck(t, p.Validate())
	if v, ok := p.(interface{ ValidateSchema(uint32) error }); ok {
		startCheck(t, v.ValidateSchema(version))
	}
	return startJSON(t, p)
}

func (c *fsCase) envelope(t *testing.T, id, kind string, v uint32, at time.Time, raw []byte) event.Envelope {
	in := event.Envelope{ID: id, Type: kind, SchemaVersion: v, EnvelopeVersion: event.CurrentEnvelopeVersion,
		EventTime: at, RecordedAt: at, Sequence: c.last().Sequence + 1, Source: feedSource(t, kind),
		StrategyVersion: c.comp.strategyVersion, ConfigurationHash: c.comp.configurationHash,
		Payload: raw, PayloadHash: event.HashPayload(raw)}
	startCheck(t, in.Validate())
	startCheck(t, servingIdentity(c.comp).check(in))
	startCheck(t, event.RefuseAmbiguousPayload(kind, raw))
	return in
}

func (c *fsCase) add(t *testing.T, id, kind string, v uint32, at time.Time, p interface{ Validate() error }) {
	c.inputs = append(c.inputs, c.envelope(t, id, kind, v, at, fsPayload(t, v, p)))
}

func (c *fsCase) fill(t *testing.T, o event.OrderReleasedPayload, id string, q int64, at time.Time) {
	p := fillOf(o, "execution:"+id, q, 0, at)
	c.add(t, "fill:"+id, event.FillEventType, p.SchemaVersion(), at, p)
}

func (c *fsCase) retire(t *testing.T, o event.OrderReleasedPayload, at time.Time) {
	p := event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID,
		Side: o.Side, QuantityScale: o.QuantityScale, Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver,
		Detail: "session over", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
	c.add(t, "retired:"+o.ClientOrderID, event.OrderRetiredEventType, p.SchemaVersion(), at, p)
}

// Adapt the held shadow fixtures to first paper runs. Stop at the
// first close with a sendable order, before simulating any execution
// (ADR 0026 points 2–3).
func fsPaper(t *testing.T, strategy string, sell bool) *fsCase {
	f := firstFixture(t, strategy, "empty")
	book := f.approval.StartingBook
	if sell {
		if strategy == "boost" {
			book.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: 15}}
			book.TotalCash = 4000 - float64(15*boostClose(0))
		} else {
			f.cfg.Glide.Birth = momentumHeldBirth
			f.opts.configPath = writeJSON(t, "held.json", f.cfg)
			f.opts.asOf = "2025-01-20T21:00:00Z"
			book.Positions = []event.AccountPosition{{InstrumentID: "AAA", Quantity: 40}, {InstrumentID: "CCC", Quantity: 150}, {InstrumentID: "DDD", Quantity: 100}}
			book.TotalCash = 1500
		}
		f.opts.approvalPath = writeJSON(t, "held-approval.json", f.approval)
	}
	c := fsOpen(t, f)
	if strategy == "boost" {
		c.bar(t)
		at := boostSession(0)
		c.add(t, "snapshot:0", event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, at,
			event.AccountPositionsSnapshotPayload{AccountID: f.cfg.AccountID, AsOf: at, Currency: "USD", NetLiquidation: 4000, Positions: book.Positions})
		c.add(t, "mark:0", event.MarkRecordedEventType, event.MarkRecordedSchemaVersion, at,
			event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: boostClose(0), Source: event.AdapterIBKR})
		c.add(t, "session:0", event.SessionClosedEventType, event.SessionClosedSchemaVersion, at,
			event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: []string{"SPY"}})
	} else {
		month := readMonth(t, momentumMonthPath)
		if sell {
			start := mustAsOf(t, f.opts.asOf)
			month = momentumInputs(t, syntheticMonths{sessions: weekdays(start, start.AddDate(0, 0, 14)), price: monthPrice, cash: book.TotalCash, positions: book.Positions})
		}
		for _, m := range month {
			raw := bytes.ReplaceAll(m.Payload, []byte(`"account_id":"`+fixtureAccount+`"`), []byte(`"account_id":"`+f.cfg.AccountID+`"`))
			c.inputs = append(c.inputs, c.envelope(t, m.ID, m.Type, m.SchemaVersion, m.EventTime, raw))
			if m.ID == "session:2025-01-31" {
				break
			}
		}
	}
	return c
}

func fsReleased(t *testing.T, strategy string, sell bool) (*fsCase, event.OrderReleasedPayload) {
	c := fsPaper(t, strategy, sell)
	r, _ := c.control(t, c.inputs)
	var orders []event.OrderReleasedPayload
	for _, e := range r.Entries {
		d := e.Envelope
		if d.Type != event.OrderReleasedEventType {
			continue
		}
		o := fsOrder(t, d, c.cfg.AccountID)
		if d.CausationID != c.last().ID || c.last().Type != event.SessionClosedEventType || (o.Side == event.OrderSideSell) != sell {
			t.Fatalf("unexpected release %s at %s", o.ClientOrderID, d.CausationID)
		}
		orders = append(orders, o)
		c.releases = append(c.releases, d)
	}
	if len(orders) == 0 || sell && (len(orders) != 1 || strategy == "momentum" && orders[0].InstrumentID != "DDD" || strategy == "boost" && orders[0].InstrumentID != "SPY") {
		t.Fatalf("wrong working orders: %+v", orders)
	}
	if strategy == "momentum" && orders[0].QuantityScale != event.FractionalQuantityScale || strategy == "boost" && orders[0].QuantityScale != 0 {
		t.Fatal("release has wrong share scale")
	}
	if sell {
		fsUnreported(t, r.Entries, orders[0].ClientOrderID)
	}
	return c, orders[0]
}

// The injected report must be the sell's first. Check inputs and
// decisions alike, including synthetic ends (ADR 0030 §§2–3).
func fsUnreported(t *testing.T, entries []journal.Entry, sellID string) {
	t.Helper()
	for _, e := range entries {
		d := e.Envelope
		var id string
		switch d.Type {
		case event.FillEventType:
			var p event.TargetWeightFillPayload
			startCheck(t, event.DecodeStrict(d.Payload, &p))
			id = p.ClientOrderID
		case event.OrderLifecycleEventType:
			var p event.LimitOrderLifecyclePayload
			startCheck(t, event.DecodeStrict(d.Payload, &p))
			id = p.ClientOrderID
		case event.OrderRetiredEventType:
			var p event.OrderRetiredPayload
			startCheck(t, event.DecodeStrict(d.Payload, &p))
			id = p.ClientOrderID
		}
		if id == sellID {
			t.Fatalf("sell %s already reported by %s %s", sellID, d.Type, d.ID)
		}
	}
}

func fsOrder(t *testing.T, d event.Envelope, account string) event.OrderReleasedPayload {
	var o event.OrderReleasedPayload
	startCheck(t, event.DecodeStrict(d.Payload, &o))
	startCheck(t, o.ValidateSchema(d.SchemaVersion))
	startCheck(t, o.Validate())
	if !o.Send || o.Mode != modePaper || o.AccountID != account || !strings.HasPrefix(o.ClientOrderID, "tw-") {
		t.Fatalf("not a paper release: %+v", o)
	}
	return o
}

func (c *fsCase) bar(t *testing.T) {
	bar := identityBar(t, &boostFeed{version: c.comp.strategyVersion, hash: c.comp.configurationHash}, 0, sourceMarketData, c.last().Sequence+1)
	c.inputs = append(c.inputs, c.envelope(t, bar.ID, bar.Type, bar.SchemaVersion, bar.EventTime, bar.Payload))
}

func fsEmission(in event.Envelope, id, kind string, v uint32, raw []byte) event.Envelope {
	return event.Envelope{ID: id, Type: kind, SchemaVersion: v, EnvelopeVersion: event.CurrentEnvelopeVersion, EventTime: in.EventTime, RecordedAt: in.RecordedAt,
		Source: "target-weight", StrategyVersion: in.StrategyVersion, ConfigurationHash: in.ConfigurationHash, PayloadHash: event.HashPayload(raw), Payload: raw}
}

// The prefix tests decision ordering before a counted failure. It implies
// no real dry fill or venue delivery (ADR 0030 §§1, 3).
func fsPrefix(t *testing.T) *fsCase {
	c := fsOpen(t, firstFixture(t, "boost", "config"))
	c.bar(t)
	c.fill(t, event.OrderReleasedPayload{AccountID: c.cfg.AccountID, ClientOrderID: "tw-fill", InstrumentID: "SPY", Side: event.OrderSideBuy, LimitPrice: 10}, "prefix", 3, boostSession(0).Add(time.Minute))
	c.inputs[2].CorrelationID = "explicit:prefix"
	o := event.OrderReleasedPayload{AccountID: c.cfg.AccountID, PlanID: "order-planned:tw-1", ClientOrderID: "tw-1", Tag: "targets-decided:synthetic",
		InstrumentID: "SPY", Side: event.OrderSideBuy, Quantity: 3, LimitPrice: 588.26, Mode: modeDryRun,
		Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 560.25, ExposureBefore: 0.98, ExposureAfter: 1.4, OrderFraction: 0.42, Mark: 560, MarkSet: true, MarkDeviation: 0.0004, OrdersInDecision: 1}}
	s := event.EngineStatePayload{State: event.EngineStateDegraded, Reason: event.EngineStateReasonRiskLimitBreached,
		ScopeInstrumentIDs: []string{"SPY"}, Detail: "order tw-2 refused: margin-exposure"}
	c.prefix = []event.Envelope{
		fsEmission(c.last(), "release", event.OrderReleasedEventType, o.SchemaVersion(), fsPayload(t, o.SchemaVersion(), o)),
		fsEmission(c.last(), "degraded", event.EngineStateEventType, event.EngineStateScopedVersion, fsPayload(t, event.EngineStateScopedVersion, s))}
	c.counted, c.diagnostic = "the count is broken", "the count is broken"
	return c
}

// The stub describes the group structure only. Credit, booked amounts
// and the actual book belong to the strategy writers (ADR 0030 §§2–3).
func (c *fsCase) state(in event.Envelope, refused bool) (event.AccountStatePayload, error) {
	p := event.AccountStatePayload{AccountID: c.cfg.AccountID, StrategyID: c.cfg.StrategyID, InputID: in.ID, InputType: in.Type, InputSequence: in.Sequence,
		Orders: []event.StateOrder{}, WorkingSells: []event.StateWorkingSell{}, Fills: []event.StateFill{}, Standing: []event.StateStanding{},
		Sales: []event.StateSale{}, Book: []event.StateBook{}, PendingCash: []event.StatePendingCash{}}
	if c.cfg.StrategyID == "momentum" {
		p.Strategy.Momentum = &event.StateMomentum{Outcomes: []event.StateRebalanceOutcome{}}
		p.Releases = []event.StateRelease{}
		p.CashAccount = []event.StateCashAccount{}
	} else {
		p.Strategy.Boost = &event.StateBoost{UndecidedOrderIDs: []string{}, RejectedOrderIDs: []string{}}
	}
	if in.Sequence == 2 {
		if in.Type == event.OperatorRunApprovedEventType {
			a, err := c.build(targetweight.StateResult{Input: in, ApprovalDisposition: "accepted"})
			if err != nil {
				return p, err
			}
			p = a
			p.Start = &event.StateStart{ConfigurationInputID: c.inputs[0].ID, ApprovalDisposition: "accepted", AcceptedApprovalID: &in.ID}
			p.Standing[0].AcceptedApprovalID = &in.ID
		} else {
			p.Start = &event.StateStart{ConfigurationInputID: c.inputs[0].ID, ApprovalDisposition: "dry"}
			p.Standing = []event.StateStanding{{AccountID: p.AccountID, State: "normal", MarginLevel: "clear", ScopeInstrumentIDs: []string{},
				ScopeCashComponents: []string{}, ScopeOrderIDs: []string{}, ScopeOrderInstruments: []event.OrderInstrument{}}}
			for _, basis := range []string{"cumulative", "daily", "gate"} {
				p.Book = append(p.Book, event.StateBook{Basis: basis, Positions: []event.StatePosition{}, InterveningCashlessSnapshotIDs: []string{},
					FillsThroughBasis: []event.StateFillReference{}, WindowFills: []event.StateFillReference{}})
			}
			if p.Strategy.Momentum != nil {
				p.CashAccount = []event.StateCashAccount{{AccountID: p.AccountID, CashRule: c.cfg.Execution.CashRule}}
			}
		}
	} else {
		p.PreviousStateID = new(fmt.Sprintf("account-state:%d", in.Sequence-1))
	}
	switch in.Type {
	case event.OrderRetiredEventType:
		var o event.OrderRetiredPayload
		if err := event.DecodeStrict(in.Payload, &o); err != nil {
			return p, err
		}
		p.Report = &event.StateReport{Outcome: "applied", ClientOrderIDs: []string{o.ClientOrderID}, PossibleVenueOrderIDs: []string{}}
	case event.FillEventType:
		var f event.TargetWeightFillPayload
		if err := event.DecodeStrict(in.Payload, &f); err != nil {
			return p, err
		}
		p.Report = &event.StateReport{Outcome: "applied", ClientOrderIDs: []string{f.ClientOrderID}, ExecutionID: &f.FillID, PossibleVenueOrderIDs: []string{}}
		if refused {
			p.Report = &event.StateReport{Outcome: "refused", ClientOrderIDs: []string{}, RefusalDecisionID: new("input-refused:" + in.ID),
				PossibleVenueOrderIDs: []string{}, AllEarlierReleases: true}
			// These synthetic fills are unambiguous. Only an unknown ID
			// names every earlier release (ADR 0030 §2, event.VenueReportNames).
			for _, release := range c.releases {
				var order event.OrderReleasedPayload
				if err := event.DecodeStrict(release.Payload, &order); err != nil {
					return p, err
				}
				if order.ClientOrderID == f.ClientOrderID {
					p.Report.PossibleVenueOrderIDs = []string{order.ClientOrderID}
					p.Report.AllEarlierReleases = false
					break
				}
			}
		} else {
			p.Fills = []event.StateFill{{AccountID: f.AccountID, FillID: f.FillID, InputID: in.ID, InputSequence: in.Sequence, ClientOrderID: f.ClientOrderID,
				InstrumentID: f.InstrumentID, Side: f.Side, Quantity: f.Quantity, QuantityScale: f.QuantityScale, Price: f.Price, Commission: f.Commission, FilledAt: f.FilledAt}}
		}
	}
	return p, p.Validate()
}

func (c *fsCase) mark(t *testing.T, reason string) event.Envelope {
	in := c.target()
	if c.counted != "" {
		p := event.InputProcessingFailedPayload{InputID: in.ID, InputType: in.Type, Outcome: "processing_failed", Reason: c.counted}
		return fsEmission(in, "input-processing-failed:"+in.ID, event.InputRefusedEventType, 2, fsPayload(t, 2, p))
	}
	p := event.InputRefusedPayload{InputID: in.ID, InputType: in.Type, Reason: reason}
	return fsEmission(in, "input-refused:"+in.ID, event.InputRefusedEventType, 1, fsPayload(t, 1, p))
}

func (c *fsCase) checkCause(t *testing.T, err error) *event.ProcessingFailedError {
	in := c.target()
	var failed *event.ProcessingFailedError
	if c.plain {
		if err == nil || errors.As(err, &failed) || err.Error() != c.diagnostic {
			t.Fatalf("plain refusal = %v, want %s", err, c.diagnostic)
		}
		return nil
	}
	if !errors.As(err, &failed) || failed == nil || failed.InputID != in.ID || failed.InputType != in.Type || failed.Refused != (c.counted == "") ||
		failed.Err == nil || !strings.Contains(failed.Err.Error(), c.diagnostic) {
		t.Fatalf("want typed stop for %s with %q, got %v", in.ID, c.diagnostic, err)
	}
	cause := failed.Err.Error()
	if strings.HasPrefix(c.diagnostic, "this run has no release for ") {
		// The diagnostic names the first unreleased row in listing order
		// (ADR 0026, note of 2026-12-24). No retirement is involved.
		want := fmt.Sprintf("targetweight: %s %s %s", in.Type, in.ID, c.diagnostic)
		if cause != want {
			t.Fatalf("missing-release cause = %q, want %q", cause, want)
		}
	}
	want := fmt.Sprintf("the engine refused %s %s, so its state needs investigation: %s", in.Type, in.ID, cause)
	if c.counted != "" {
		want = fmt.Sprintf("the engine counted %s %s and then failed, so its state needs investigation: %s", in.Type, in.ID, c.counted)
	}
	if err.Error() != want || failed.Error() != want || !errors.Is(err, failed.Err) {
		t.Fatalf("Apply error = %v, want %s", err, want)
	}
	return failed
}

// Derive the sequence and links independently of both recorders.
// The control supplies the original strategy decisions. The target
// always has an independently specified prefix and mark (ADR 0030 §3).
func (c *fsCase) expected(t *testing.T, control []fsResult, enabled bool) []journal.Entry {
	var entries []journal.Entry
	var seq uint64
	for i, in := range c.inputs {
		entries = append(entries, journal.Entry{Kind: journal.KindInput, Envelope: in})
		result := control[i]
		ds := slices.Clone(result.out)
		target := in.ID == c.target().ID
		switch {
		case target:
			ds = append(slices.Clone(c.prefix), c.mark(t, result.err.Error()))
		case in.Type == event.OperatorRunApprovedEventType && c.cfg.StrategyID == "momentum":
			if len(ds) != 1 || ds[0].Type != event.RunApprovalAcceptedEventType || ds[0].ID != "run-approval-accepted:"+in.ID || ds[0].SchemaVersion != 1 {
				t.Fatal("missing separate Momentum acceptance")
			}
			a, err := event.DecodeRunApprovalAccepted(ds[0].Payload, 1)
			startCheck(t, err)
			if a.AccountID != c.cfg.AccountID || a.ApprovalID != in.ID || a.ApprovalSequence != 2 ||
				!reflect.DeepEqual(a.RebalanceInProgress, c.approval.Momentum.RebalanceInProgress) {
				t.Fatal("wrong accepted rebalance")
			}
		case in.ID == "fill:rest" && c.cfg.StrategyID == "momentum" && fsOrder(t, c.releases[0], c.cfg.AccountID).Side == event.OrderSideSell:
			// The last sell releases buys in the same group (ADR 0030 §1).
			if !slices.ContainsFunc(ds, func(d event.Envelope) bool {
				return d.Type == event.OrderReleasedEventType && fsOrder(t, d, c.cfg.AccountID).Side == event.OrderSideBuy
			}) {
				t.Fatal("expected a buy release on the completing sale")
			}
		case i <= 1 || in.Type == event.FillEventType:
			if len(ds) != 0 {
				t.Fatalf("unexpected control decision on %s", in.ID)
			}
		}
		if enabled && i > 0 && (!target || c.plain) {
			p, err := c.state(in, target)
			startCheck(t, err)
			ds = append(ds, fsEmission(in, fmt.Sprintf("account-state:%d", in.Sequence), event.AccountStateEventType, 1, startJSON(t, p)))
		}
		for _, d := range ds {
			seq++
			d.Sequence, d.CausationID, d.CorrelationID = seq, in.ID, in.CorrelationID
			if d.CorrelationID == "" {
				d.CorrelationID = in.ID
			}
			startCheck(t, d.Validate())
			entries = append(entries, journal.Entry{Kind: journal.KindDecision, Envelope: d})
		}
	}
	return entries
}

// Check the recorded reports against their original inputs, independently
// of the stub. Only the strategy books the amounts (ADR 0030 §§2–3).
func (c *fsCase) checkStates(t *testing.T, entries []journal.Entry) {
	var in event.Envelope
	var fills []event.StateFill
	for _, e := range entries {
		d := e.Envelope
		if e.Kind == journal.KindInput {
			in = c.inputs[d.Sequence-1]
		}
		if d.Type != event.AccountStateEventType {
			continue
		}
		state, err := event.DecodeAccountState(d.Payload, d.SchemaVersion)
		startCheck(t, err)
		if state.InputSequence == 2 && c.startup() == 2 {
			c.checkFacts(t, state, c.inputs[1].ID, false)
		}
		switch in.Type {
		case event.OrderRetiredEventType:
			var retired event.OrderRetiredPayload
			startCheck(t, event.DecodeStrict(in.Payload, &retired))
			r := state.Report
			if r == nil || r.Outcome != "applied" || !slices.Equal(r.ClientOrderIDs, []string{retired.ClientOrderID}) || r.ExecutionID != nil || len(state.Fills) != 0 {
				t.Fatalf("want applied retirement of %s, got %+v, fills %+v", retired.ClientOrderID, r, state.Fills)
			}
		case event.FillEventType:
			c.checkFill(t, in, state, nil)
			fills = append(fills, state.Fills...)
		}
	}
	if c.plain {
		o := fsOrder(t, c.releases[0], c.cfg.AccountID)
		if len(fills) != 2 || fills[0].FillID == fills[1].FillID || fills[0].ClientOrderID != o.ClientOrderID || fills[1].ClientOrderID != o.ClientOrderID ||
			fills[0].QuantityScale != o.QuantityScale || fills[1].QuantityScale != o.QuantityScale ||
			fills[0].Quantity != event.QuantityUnits(o.QuantityScale) || fills[0].Quantity+fills[1].Quantity != o.Quantity {
			t.Fatalf("want distinct first share and remainder for %+v, got %+v", o, fills)
		}
	}
}

func (c *fsCase) checkFill(t *testing.T, in event.Envelope, state event.AccountStatePayload, wantVenueIDs []string) {
	var f event.TargetWeightFillPayload
	startCheck(t, event.DecodeStrict(in.Payload, &f))
	r := state.Report
	if in.ID == c.target().ID {
		if r == nil || r.Outcome != "refused" || r.RefusalDecisionID == nil || *r.RefusalDecisionID != "input-refused:"+in.ID ||
			r.ExecutionID != nil || len(state.Fills) != 0 || len(r.ClientOrderIDs) != 0 ||
			r.AllEarlierReleases != (len(wantVenueIDs) == 0) || !slices.Equal(r.PossibleVenueOrderIDs, wantVenueIDs) {
			t.Fatalf("want refusal without execution for %s, possible venue orders %v, got %+v, fills %+v", f.FillID, wantVenueIDs, r, state.Fills)
		}
		return
	}
	if r == nil || r.Outcome != "applied" || !slices.Equal(r.ClientOrderIDs, []string{f.ClientOrderID}) ||
		r.ExecutionID == nil || *r.ExecutionID != f.FillID || len(state.Fills) != 1 {
		t.Fatalf("want applied fill %s for %s, got %+v, fills %+v", f.FillID, f.ClientOrderID, r, state.Fills)
	}
	got := state.Fills[0]
	execution := event.TargetWeightFillPayload{AccountID: got.AccountID, ClientOrderID: got.ClientOrderID, FillID: got.FillID,
		InstrumentID: got.InstrumentID, Side: got.Side, Quantity: got.Quantity, QuantityScale: got.QuantityScale,
		Price: got.Price, Commission: got.Commission, FilledAt: got.FilledAt}
	if got.InputID != in.ID || got.InputSequence != in.Sequence || !execution.SameExecution(f) {
		t.Fatalf("execution for %s = %+v, want %+v", in.ID, got, f)
	}
}

func (c *fsCase) checkMark(t *testing.T, entries []journal.Entry, reason string) {
	in := c.target()
	n := slices.IndexFunc(entries, func(e journal.Entry) bool { return e.Kind == journal.KindInput && e.Envelope.ID == in.ID })
	marks := journal.Refusals(entries)
	m, ok := marks[n]
	if !ok || len(marks) != 1 {
		t.Fatalf("want just the refusal at input record index %d, got %v", n, marks)
	}
	d := entries[n+1+len(c.prefix)].Envelope
	got, err := event.RefusalMarkReason(in, d)
	startCheck(t, err)
	if c.counted != "" {
		var p event.InputProcessingFailedPayload
		startCheck(t, event.DecodeStrict(d.Payload, &p))
		if got != c.counted || p.Outcome != "processing_failed" || m.Reason != "" || !errors.Is(m.Damaged, journal.ErrProcessingFailed) ||
			!strings.Contains(m.Damaged.Error(), "the engine counted "+in.Type+" "+in.ID+" and then failed: "+c.counted) {
			t.Fatalf("counted mark: %+v", m)
		}
	} else if got != reason || m.Reason != reason || m.Damaged != nil {
		t.Fatalf("refusal = %+v, want %s", m, reason)
	}
}

func (c *fsCase) exercise(t *testing.T) {
	for _, driver := range []struct {
		name string
		run  func(*testing.T, bool) *fsRun
	}{{"guard", c.guardRun}, {"socket", c.socket}} {
		t.Run(driver.name, func(t *testing.T) {
			off := driver.run(t, false)
			off.check(t, c, off, false)
			on := driver.run(t, true)
			on.check(t, c, off, true)
			if !bytes.Equal(on.frame, off.frame) {
				t.Fatal("writer changed the refusal frame")
			}
			if !c.plain {
				c.restart(t, off.raw)
				c.restart(t, on.raw)
			}
		})
	}
}
