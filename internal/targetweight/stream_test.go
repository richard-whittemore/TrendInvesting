package targetweight_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

const strategyVersion = "boost/1.0.0+test"

// testConfiguration is Boost with short indicators and RSI_ENTRY 30, so a
// synthetic series of a few dozen sessions enters and exits. It is a test
// configuration, never the backtested one. Its mode is live, since the
// simulated venue (simulate) reports on every order it releases, as only
// a venue that receives them does; boostDryRun makes it a dry-run.
func testConfiguration() event.TargetWeightConfigurationPayload {
	return event.TargetWeightConfigurationPayload{
		StrategyID: event.TargetWeightStrategyBoost, AccountID: "joint", Mode: event.TradingModeLive, Adapter: event.AdapterIBKR,
		Boost: event.BoostConfiguration{
			InstrumentID: "SPY", InvestedFraction: 0.98, BoostSize: 1.5, RSIPeriod: 2, RSIEntry: 30,
			TrendDays: 10, ExitSMA: 3, WarmUpStart: "2025-01-02",
		},
		Limits: event.MarginLimits{
			MaxExposure: 1.5, MaxOrdersPerDecision: 1, MaxOrderFraction: 1, PriceBand: 0.05,
			ExcessLiquidityWarning: 0.4, ExcessLiquidityUrgent: 0.2, ExcessLiquidityStaleMinutes: 30,
		},
		Execution: event.ExecutionConfiguration{MaxSnapshotAge: 30},
	}
}

// boostDryRun makes cfg a dry-run, whose released orders no venue receives.
func boostDryRun(cfg *event.TargetWeightConfigurationPayload) { cfg.Mode = event.TradingModeDryRun }

// syntheticCloses is an invented series: a steady rise, a pullback that
// enters at session 16 (RSI 28.6 above the 10-session mean), a close below
// the trend mean while latched (18), an exit at 20, and a later dip that the
// trend mean blocks (23, 24).
func syntheticCloses() []float64 {
	closes := make([]float64, 0, 28)
	for i := range 15 {
		closes = append(closes, float64(100+4*i))
	}
	return append(closes, 150, 148, 147, 146.5, 146.4, 150, 152, 151, 148, 147, 146.8, 152, 155)
}

// sessionEnd returns the n-th weekday session from 2025-01-02, closing 21:00 UTC.
func sessionEnd(n int) time.Time {
	day := time.Date(2025, time.January, 2, 21, 0, 0, 0, time.UTC)
	for i := 0; i < n; {
		day = day.AddDate(0, 0, 1)
		if day.Weekday() != time.Saturday && day.Weekday() != time.Sunday {
			i++
		}
	}
	return day
}

// stream builds input envelopes stamped with the run's identity.
type stream struct {
	hash     string
	sequence uint64
}

func (s *stream) envelope(t *testing.T, eventType string, version uint32, id string, at time.Time, payload any) event.Envelope {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	s.sequence++
	return event.Envelope{
		ID: id, Type: eventType, EnvelopeVersion: event.CurrentEnvelopeVersion, SchemaVersion: version,
		EventTime: at, RecordedAt: at, Sequence: s.sequence, Source: "fixture",
		StrategyVersion: strategyVersion, ConfigurationHash: s.hash, PayloadHash: event.HashPayload(raw), Payload: raw,
	}
}

// bar is SPY's version 2 bar at price in the adjusted and raw views. Its
// split-adjusted view is a flat decoy, so a handler that read it instead of
// the adjusted view would see no signal at all.
func bar(price float64, at time.Time) event.CompletedBarAdjustedPayload {
	return adjustedBar("SPY", price, 1e6, at)
}

// adjustedBar is a version 2 bar based at the first synthetic session.
func adjustedBar(id string, price, volume float64, at time.Time) event.CompletedBarAdjustedPayload {
	view := func(label string, p float64) event.PriceView {
		return event.PriceView{View: label, Open: p, High: p, Low: p, Close: p, Volume: volume}
	}
	return event.CompletedBarAdjustedPayload{
		CompletedBarPayload: event.CompletedBarPayload{InstrumentID: id, PeriodEnd: at, SplitAdjusted: view(event.ViewSplitAdjusted, 77), Raw: view(event.ViewRaw, price)},
		Adjusted:            view(event.ViewAdjusted, price),
		AdjustedBase:        "2024-12-31",
	}
}

// account simulates the joint account: a released order is acknowledged and
// fills at the next session's close and the venue reports the execution, cash pays for it, and net liquidation is cash plus the
// holding at the close.
type account struct {
	cash    float64
	held    int64
	pending []event.OrderReleasedPayload
	all     []event.OrderReleasedPayload // every order released, in release order
}

// take queues every order released among out to fill at the next close,
// except one released with send false: no venue receives it, so none
// acknowledges, fills or ends it (ADR 0026, point 3, "Mode"). Every order
// released is kept in all.
func (a *account) take(t *testing.T, out []event.Envelope) {
	t.Helper()
	for _, d := range out {
		if d.Type == event.OrderReleasedEventType {
			var p event.OrderReleasedPayload
			decode(t, d, &p)
			if p.Send {
				a.pending = append(a.pending, p)
			}
			a.all = append(a.all, p)
		}
	}
}

// dropUnsent takes off the queue every order opts says the adapter never
// sends.
func (a *account) dropUnsent(opts options) {
	a.pending = slices.DeleteFunc(a.pending, opts.neverReaches)
}

// fillAtMost fills every queued order at price, each for at most limit
// shares when capped, and returns the venue's report of each execution, filled
// at at; an order capped at 0 shares reports none.
func (a *account) fillAtMost(price float64, at time.Time, limit int64, capped bool) []event.TargetWeightFillPayload {
	var reports []event.TargetWeightFillPayload
	for _, o := range a.pending {
		if capped {
			o.Quantity = min(o.Quantity, limit)
		}
		if o.Quantity == 0 {
			continue
		}
		quantity := o.Quantity
		if o.Side == event.OrderSideSell {
			quantity = -quantity
		}
		a.held += quantity
		a.cash -= float64(float64(quantity) * price)
		reports = append(reports, event.TargetWeightFillPayload{
			AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: "fill:" + o.ClientOrderID, InstrumentID: o.InstrumentID,
			Side: o.Side, Quantity: o.Quantity, Price: price, FilledAt: at,
		})
	}
	a.pending = nil
	return reports
}

// broker is IBKR's view of the simulated account at the close: the holding
// at its mark, net liquidation, and Excess Liquidity under a synthetic 25%
// maintenance requirement, with the market open.
func (a *account) broker(at time.Time, price float64) event.BrokerSnapshotPayload {
	value := float64(float64(a.held) * price)
	netLiq := a.cash + value
	s := event.BrokerSnapshotPayload{
		AccountID: "joint", AsOf: at, MarketOpen: true,
		NetLiquidation: netLiq, ExcessLiquidity: netLiq - float64(0.25*value),
		Positions:  []event.BrokerPosition{},
		OpenOrders: []event.BrokerOrder{},
	}
	if a.held != 0 {
		s.Positions = []event.BrokerPosition{{InstrumentID: "SPY", Quantity: a.held, Mark: price, MarkSet: true}}
	}
	return s
}

func (a *account) snapshot(at time.Time, price float64) event.AccountPositionsSnapshotPayload {
	s := event.AccountPositionsSnapshotPayload{
		AccountID: "joint", AsOf: at, Currency: "USD",
		NetLiquidation: a.cash + float64(float64(a.held)*price),
	}
	if a.held != 0 {
		s.Positions = []event.AccountPosition{{InstrumentID: "SPY", Quantity: a.held}}
	}
	return s
}

// options shape a run of the synthetic series.
type options struct {
	closes []float64
	// intrude, by session, feeds the run inputs the handler is expected to
	// refuse, before that session's own: each is applied and, refused or
	// not, committed under its own next sequence number, as the handler
	// commits a refused input in paper mode.
	intrude map[int]func(apply func(typ string, version uint32, id string, at time.Time, payload any) error)
	skip    map[int]bool // sessions whose bar is missing
	// cancelled are the sessions the exchange cancelled: the run is fed no
	// input at all for them, and the venue trades nothing.
	cancelled map[int]bool
	noSnap    map[int]bool // sessions with no account snapshot
	noMark    map[int]bool // sessions with no mark
	recovery  *event.Envelope
	// refusedRecovery are recovered decisions the handler is expected to
	// refuse, fed straight before recovery, each committed, refused or not,
	// under its own next sequence number; run.refusals holds what each
	// returned.
	refusedRecovery []event.Envelope
	// recorded are an earlier run's journalled records, fed after the
	// configuration and before the recovered decision.
	recorded []event.Envelope
	// snapshots, when set, supplies each session's account snapshot from an
	// earlier run's inputs, so a restarted run sees the account the original
	// run's orders left. A restarted run is given none before the recovered
	// decision's session: a fresh run's first book is the reading the adapter
	// takes when it starts, and every later book must be the one before it
	// adjusted by the fills the run itself was given (ADR 0019, amended
	// 2026-10-21).
	snapshots []event.Envelope
	from      int // first session fed
	mutate    func(*event.TargetWeightConfigurationPayload)
	// prelude is an earlier run's recorded strategy.engine.state records, fed
	// after the configuration (and the recovered decision) and before any bar.
	prelude []event.Envelope
	// brokers feeds an account.broker.snapshot each session, after the
	// account snapshot; brokerMutate changes session i's. With snapshots set,
	// the earlier run's broker snapshots are fed instead.
	brokers      bool
	brokerMutate map[int]func(*event.BrokerSnapshotPayload)
	// readings feeds session i's intraday margin readings, in order, before
	// anything else of that session.
	readings map[int][]event.MarginReadingPayload
	// kill engages (true) or releases (false) the kill switch at the start
	// of session i.
	kill map[int]bool
	// postClose feeds the broker snapshot and the mark as the IBKR adapter
	// writes them under the owner's decision of 2026-10-18: the broker
	// snapshot at version 2, as of the close and read readLag after it, and
	// the mark at version 2, the bar's close with IBKR's last price beside it
	// (brokerLast times the close). readTime instead stamps the broker and
	// account snapshots at their read time, the reading not standing for the
	// close.
	postClose  bool
	readTime   bool
	brokerLast float64
	// partFill fills each order queued at session i for at most n shares,
	// after which the venue reports it canceled (a DAY order expiring part
	// filled); n 0 is an order that expires unfilled. cancelAt delivers the
	// cancel of an order part-filled at session i at the start of session j
	// instead, after that session's other reports.
	partFill map[int]int64
	cancelAt map[int]int
	// lateFill reports, for an order part-filled at session i, a further
	// execution of shares at session lateFill[i].at, after its cancel, at
	// that session's close: a fill the venue reports after the cancellation.
	lateFill map[int]lateFill
	// reject has the venue refuse every order queued at session i before it
	// rests (invalid): no execution, and no cancel.
	reject map[int]bool
	// working queues orders an earlier run released at the start of
	// session i, so a restarted run receives the venue's reports on them.
	working map[int][]event.OrderReleasedPayload
	// fills are the venue's reports of executions fed at session i, after
	// its cancels: an earlier run's order executing after a restart.
	fills map[int][]event.TargetWeightFillPayload
	// hold keeps every working order working through session i: nothing
	// executes and nothing ends.
	hold map[int]bool
	// invalidAt has the venue reject, at the start of session i after its
	// acknowledgements, each order released at the sessions listed, in that
	// order, whether or not it is still queued: a rejection delivered late.
	invalidAt map[int][]int
	// reports, when set, replaces the simulated venue: session i receives
	// exactly reports[i], an earlier run's venue reports, and nothing else
	// executes or ends (venueReports).
	reports map[int][]event.Envelope
	// clear records, at the start of session i after the venue's reports,
	// the owner's operator.rebalance.cleared for the order released at each
	// session listed: an order the adapter never sent, settled as such.
	clear map[int][]int
	// retire records, at the start of session i after the venue's reports
	// and the owner's clearances, the adapter's execution.order.retired for
	// the order released at each session listed: an order the adapter never
	// sent, its session over (event.OrderRetiredSessionOver).
	retire map[int][]int
	// retireBy, when set, names the owner, and each retirement is the
	// owner's (event.OrderRetiredByOwnerReason) instead of the adapter's.
	retireBy string
	// unsent lists the sessions whose released orders the adapter never
	// sends: the venue is told of none, so none is acknowledged and none
	// executes. Every session in clear is one.
	unsent []int
	// unsentIDs are orders, by client order ID, the adapter never sends, a
	// sale back to 98% among them; retireIDs retires, at the start of
	// session i as retire does, the orders named.
	unsentIDs []string
	retireIDs map[int][]string
	// startHeld is the SPY the account holds before the first session,
	// bought on margin at the first close, so its net liquidation is still
	// $4,000.
	startHeld int64
}

// neverReaches reports whether the adapter never sends the released order
// p.
func (o options) neverReaches(p event.OrderReleasedPayload) bool {
	tag := p.Tag
	if slices.Contains(o.unsentIDs, p.ClientOrderID) {
		return true
	}
	for _, ids := range o.retireIDs {
		if slices.Contains(ids, p.ClientOrderID) {
			return true
		}
	}
	if slices.ContainsFunc(o.unsent, func(n int) bool { return decisionTag(n) == tag }) {
		return true
	}
	for _, settled := range []map[int][]int{o.clear, o.retire} {
		for _, sessions := range settled {
			if slices.ContainsFunc(sessions, func(n int) bool { return decisionTag(n) == tag }) {
				return true
			}
		}
	}
	return false
}

// retired is the adapter's execution.order.retired, at at, retiring o as an
// order its session ended before the adapter could send.
// by, when set, names the owner, and the retirement is the owner's.
func retired(t *testing.T, s *stream, o event.OrderReleasedPayload, at time.Time, by string) event.Envelope {
	t.Helper()
	p := event.OrderRetiredPayload{AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, InstrumentID: o.InstrumentID, Side: o.Side,
		Quantity: o.Quantity, LimitPrice: o.LimitPrice, Reason: event.OrderRetiredSessionOver,
		Detail: "released for an earlier session; never sent", RetiredBy: event.OrderRetiredByAdapter, RetiredAt: at}
	if by != "" {
		p.Reason, p.Detail, p.RetiredBy = event.OrderRetiredByOwnerReason, "no IBKR contract ID configured; never sent", by
	}
	return s.envelope(t, event.OrderRetiredEventType, event.OrderRetiredSchemaVersion, "retired:"+o.ClientOrderID, at, p)
}

// neverSent is the owner's operator.rebalance.cleared, at at, settling o as
// an order the adapter never sent.
func neverSent(t *testing.T, s *stream, o event.OrderReleasedPayload, at time.Time) event.Envelope {
	t.Helper()
	return s.envelope(t, event.RebalanceClearedEventType, event.RebalanceClearedSchemaVersion, "cleared:"+o.ClientOrderID, at,
		event.RebalanceClearedPayload{AccountID: o.AccountID, AsOf: at, DecisionID: o.Tag, ClientOrderIDs: []string{o.ClientOrderID},
			Operator: "owner", Detail: "never sent: refused as stale by the adapter, settled with relay.py resolve --never-sent"})
}

// venueReports returns the venue's fill and lifecycle reports, and the
// owner's clearances, among an earlier run's inputs, by the session they
// were fed in, for the sessions after session n.
func venueReports(inputs []event.Envelope, n int) map[int][]event.Envelope {
	out := map[int][]event.Envelope{}
	session := 0
	for _, in := range inputs {
		switch in.Type {
		case event.SessionClosedEventType:
			session++
		case event.FillEventType, event.OrderLifecycleEventType, event.RebalanceClearedEventType, event.OrderRetiredEventType:
			if session > n {
				out[session] = append(out[session], in)
			}
		}
	}
	return out
}

// lateFill is a further execution of a part-filled order, reported at
// session at.
type lateFill struct {
	at     int
	shares int64
}

// fill executes shares of o at price, at at, and returns the venue's report.
func (a *account) fill(o event.OrderReleasedPayload, id string, shares int64, price float64, at time.Time) event.TargetWeightFillPayload {
	quantity := shares
	if o.Side == event.OrderSideSell {
		quantity = -quantity
	}
	a.held += quantity
	a.cash -= float64(float64(quantity) * price)
	return event.TargetWeightFillPayload{
		AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, FillID: id, InstrumentID: o.InstrumentID,
		Side: o.Side, Quantity: shares, Price: price, FilledAt: at,
	}
}

// credit adds a reported execution f to the account.
func (a *account) credit(f event.TargetWeightFillPayload) {
	quantity := f.Quantity
	if f.Side == event.OrderSideSell {
		quantity = -quantity
	}
	a.held += quantity
	a.cash -= float64(float64(quantity) * f.Price)
}

// cancelAtOr is the session the cancel of an order part-filled at session i
// is delivered at: cancelAt's, else i itself.
func (o options) cancelAtOr(i int) int {
	if j, ok := o.cancelAt[i]; ok {
		return j
	}
	return i
}

// readLag is how long after the close the adapter's post-close reading is taken.
const readLag = 70 * time.Minute

type run struct {
	inputs    []event.Envelope
	decisions []event.Envelope
	entries   []journal.Entry
	recorder  *journal.Recorder
	hash      string
	// refusals are what each of options.refusedRecovery returned, in order.
	refusals []error
}

// simulate feeds the synthetic series session by session through a journal
// Recorder wrapping a fresh handler, filling released orders as it goes.
// beforeRecovery reports whether at precedes the session of recovery, the
// recovered decision, when there is one.
func beforeRecovery(t *testing.T, recovery *event.Envelope, at time.Time) bool {
	t.Helper()
	if recovery == nil {
		return false
	}
	var p event.TargetsDecidedPayload
	decode(t, *recovery, &p)
	return at.Before(p.SessionPeriodEnd)
}

func simulate(t *testing.T, opts options) run {
	t.Helper()
	cfg := testConfiguration()
	if opts.mutate != nil {
		opts.mutate(&cfg)
	}
	if opts.closes == nil {
		opts.closes = syntheticCloses()
	}
	handler, err := targetweight.New(strategyVersion, cfg, targetweight.Options{DecideFrom: sessionEnd(0)})
	if err != nil {
		t.Fatal(err)
	}
	rec := journal.NewRecorder(handler)
	s := &stream{hash: event.TargetWeightConfigurationHash(cfg)}
	r := run{recorder: rec, hash: s.hash}
	acct := &account{cash: float64(4000 - float64(float64(opts.startHeld)*opts.closes[0])), held: opts.startHeld}
	apply := func(in event.Envelope) []event.Envelope {
		t.Helper()
		out, err := rec.Apply(context.Background(), in)
		if err != nil {
			t.Fatalf("apply %s: %v", in.ID, err)
		}
		r.inputs = append(r.inputs, in)
		r.decisions = append(r.decisions, out...)
		return out
	}
	late := map[int][]event.OrderReleasedPayload{} // cancels due at each session
	type rest struct {
		order  event.OrderReleasedPayload
		shares int64
	}
	rests := map[int][]rest{}     // late executions due at each session
	credited := map[string]bool{} // the executions of opts.fills the account holds
	start := sessionEnd(0).Add(-time.Hour)
	apply(s.envelope(t, event.TargetWeightConfigurationEventType, event.TargetWeightConfigurationSchemaVersion, "configuration", start, cfg))
	for _, e := range opts.recorded {
		s.sequence++
		e.Sequence = s.sequence
		e.CausationID, e.CorrelationID = "", ""
		apply(e)
	}
	for _, e := range opts.refusedRecovery {
		s.sequence++
		e.Sequence = s.sequence
		e.CausationID, e.CorrelationID = "", ""
		_, err := rec.Apply(context.Background(), e)
		r.refusals = append(r.refusals, err)
	}
	if opts.recovery != nil {
		recovered := *opts.recovery
		s.sequence++
		recovered.Sequence = s.sequence
		recovered.CausationID, recovered.CorrelationID = "", ""
		apply(recovered)
	}
	for _, e := range opts.prelude {
		recorded := e
		s.sequence++
		recorded.Sequence = s.sequence
		recorded.CausationID, recorded.CorrelationID = "", ""
		apply(recorded)
	}
	for i := opts.from; i < len(opts.closes); i++ {
		if opts.cancelled[i] {
			continue
		}
		at := sessionEnd(i)
		price := opts.closes[i]
		if in := opts.intrude[i]; in != nil {
			in(func(typ string, version uint32, id string, when time.Time, payload any) error {
				_, err := rec.Apply(context.Background(), s.envelope(t, typ, version, id, when, payload))
				return err
			})
		}
		for k, p := range opts.readings[i] {
			acct.take(t, apply(s.marginReading(t, fmt.Sprintf("margin:%d:%d", i, k), p)))
		}
		acct.pending = append(acct.pending, opts.working[i]...)
		if opts.reports != nil {
			acct.pending = nil
			for _, e := range opts.reports[i] {
				fed := e
				s.sequence++
				fed.Sequence = s.sequence
				fed.CausationID, fed.CorrelationID = "", ""
				apply(fed)
			}
		}
		for _, o := range acct.pending {
			ack := event.LimitOrderLifecyclePayload{
				AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-" + o.ClientOrderID, InstrumentID: o.InstrumentID,
				Side: o.Side, Status: event.OrderLifecycleStatusSubmitted, Quantity: o.Quantity, LimitPrice: o.LimitPrice, OccurredAt: at.Add(-3 * time.Hour),
			}
			apply(s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "ack:"+o.ClientOrderID, ack.OccurredAt, ack))
		}
		for _, j := range opts.invalidAt[i] {
			for _, o := range acct.all {
				if o.Tag != decisionTag(j) {
					continue
				}
				invalid := event.LimitOrderLifecyclePayload{
					AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-" + o.ClientOrderID, InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusInvalid, Quantity: o.Quantity, LimitPrice: o.LimitPrice,
					OccurredAt: at.Add(-160 * time.Minute), Message: "rejected by the venue",
				}
				apply(s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "reject:"+o.ClientOrderID, invalid.OccurredAt, invalid))
				acct.pending = slices.DeleteFunc(acct.pending, func(p event.OrderReleasedPayload) bool { return p.ClientOrderID == o.ClientOrderID })
			}
		}
		if opts.reject[i] {
			for _, o := range acct.pending {
				invalid := event.LimitOrderLifecyclePayload{
					AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-" + o.ClientOrderID, InstrumentID: o.InstrumentID,
					Side: o.Side, Status: event.OrderLifecycleStatusInvalid, Quantity: o.Quantity, LimitPrice: o.LimitPrice,
					OccurredAt: at.Add(-150 * time.Minute), Message: "rejected by the venue",
				}
				apply(s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "reject:"+o.ClientOrderID, invalid.OccurredAt, invalid))
			}
			acct.pending = nil
		}
		expiring := acct.pending
		limit, part := opts.partFill[i]
		if lf, ok := opts.lateFill[i]; ok && part {
			for _, o := range expiring {
				rests[lf.at] = append(rests[lf.at], rest{order: o, shares: lf.shares})
			}
		}
		if !opts.hold[i] {
			for _, f := range acct.fillAtMost(price, at.Add(-2*time.Hour), limit, part) {
				apply(s.envelope(t, event.FillEventType, event.FillTargetWeightVersion, f.FillID, f.FilledAt, f))
			}
		}
		if part {
			late[opts.cancelAtOr(i)] = append(late[opts.cancelAtOr(i)], expiring...)
		}
		for _, o := range late[i] {
			cancel := event.LimitOrderLifecyclePayload{
				AccountID: o.AccountID, ClientOrderID: o.ClientOrderID, OrderID: "ib-" + o.ClientOrderID, InstrumentID: o.InstrumentID,
				Side: o.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: o.Quantity, LimitPrice: o.LimitPrice,
				OccurredAt: at.Add(-90 * time.Minute), Message: "day order expired",
			}
			apply(s.envelope(t, event.OrderLifecycleEventType, event.OrderLifecycleLimitVersion, "cancel:"+o.ClientOrderID, cancel.OccurredAt, cancel))
		}
		delete(late, i)
		for _, x := range rests[i] {
			f := acct.fill(x.order, "fill-late:"+x.order.ClientOrderID, x.shares, price, at.Add(-80*time.Minute))
			apply(s.envelope(t, event.FillEventType, event.FillTargetWeightVersion, f.FillID, f.FilledAt, f))
		}
		delete(rests, i)
		for _, f := range opts.fills[i] {
			// The account holds what the venue reports it executed, once
			// per execution however often it is reported: a snapshot
			// holding less is a difference (ADR 0019, amended 2026-10-21).
			if !credited[f.FillID] {
				credited[f.FillID] = true
				acct.credit(f)
			}
			apply(s.envelope(t, event.FillEventType, event.FillTargetWeightVersion, f.FillID, f.FilledAt, f))
		}
		for _, j := range opts.clear[i] {
			for _, o := range acct.all {
				if o.Tag == decisionTag(j) {
					apply(neverSent(t, s, o, at.Add(-70*time.Minute)))
				}
			}
		}
		for _, j := range opts.retire[i] {
			for _, o := range acct.all {
				if o.Tag == decisionTag(j) {
					apply(retired(t, s, o, at.Add(-6*time.Hour), opts.retireBy))
				}
			}
		}
		for _, id := range opts.retireIDs[i] {
			for _, o := range acct.all {
				if o.ClientOrderID == id {
					apply(retired(t, s, o, at.Add(-6*time.Hour), opts.retireBy))
				}
			}
		}
		if engaged, ok := opts.kill[i]; ok {
			apply(s.envelope(t, event.KillSwitchEventType, event.KillSwitchSchemaVersion, fmt.Sprintf("kill:%d", i), at.Add(-time.Hour),
				event.KillSwitchPayload{AccountID: "joint", AsOf: at.Add(-time.Hour), Engaged: engaged, Operator: "owner", Detail: "fixture"}))
		}
		ids := []string{"SPY"}
		if !opts.skip[i] {
			apply(s.envelope(t, event.CompletedBarEventType, event.CompletedBarAdjustedVersion, fmt.Sprintf("bar:%d", i), at, bar(price, at)))
		} else {
			ids = nil
		}
		if opts.snapshots != nil {
			for _, in := range opts.snapshots {
				if in.ID == fmt.Sprintf("snapshot:%d", i) && !beforeRecovery(t, opts.recovery, at) {
					var p event.AccountPositionsSnapshotPayload
					decode(t, in, &p)
					apply(s.envelope(t, in.Type, in.SchemaVersion, in.ID, at, p))
				}
			}
		} else if !opts.noSnap[i] {
			snap := acct.snapshot(at, price)
			if opts.readTime {
				snap.AsOf = at.Add(readLag)
			}
			apply(s.envelope(t, event.AccountSnapshotEventType, event.AccountSnapshotPositionsVersion, fmt.Sprintf("snapshot:%d", i), snap.AsOf, snap))
		}
		if opts.brokers {
			var b event.BrokerSnapshotPayload
			found := false
			if opts.snapshots != nil {
				for _, in := range opts.snapshots {
					if in.ID == fmt.Sprintf("broker:%d", i) {
						decode(t, in, &b)
						found = true
					}
				}
			}
			if !found {
				b = acct.broker(at, price)
			}
			if m := opts.brokerMutate[i]; m != nil {
				m(&b)
			}
			version := event.BrokerSnapshotSchemaVersion
			switch {
			case opts.readTime:
				b.AsOf = at.Add(readLag)
				b.ReadAt, b.NotAsOfClose = b.AsOf, "IBKR reports 1 execution in the account since the close"
				b.ReadNetLiquidation = b.NetLiquidation
				version = event.BrokerSnapshotReadAtVersion
			case opts.postClose:
				b.ReadAt, b.AsOfClose = b.AsOf.Add(readLag), true
				b.ReadNetLiquidation = b.NetLiquidation
				version = event.BrokerSnapshotReadAtVersion
			}
			out := apply(s.envelope(t, event.BrokerSnapshotEventType, version, fmt.Sprintf("broker:%d", i), b.AsOf, b))
			acct.take(t, out)
			acct.dropUnsent(opts)
		}
		if !opts.noMark[i] {
			mark, version := event.MarkRecordedPayload{InstrumentID: "SPY", AsOf: at, Price: price, Source: event.AdapterIBKR}, event.MarkRecordedSchemaVersion
			if opts.postClose || opts.readTime {
				mark.Source, version = "marketdata", event.MarkRecordedEvidenceVersion
				mark.BrokerLast, mark.BrokerLastSet = price*opts.brokerLast, opts.brokerLast > 0
			}
			apply(s.envelope(t, event.MarkRecordedEventType, version, fmt.Sprintf("mark:%d", i), at, mark))
		}
		if ids == nil {
			// The producer's session names what it delivered; a session with
			// no SPY bar still closes, naming the instruments it did deliver.
			ids = []string{"QQQ"}
		}
		out := apply(s.envelope(t, event.SessionClosedEventType, event.SessionClosedSchemaVersion, fmt.Sprintf("session:%d", i), at,
			event.SessionClosedPayload{PeriodEnd: at, InstrumentIDs: ids}))
		acct.take(t, out)
		acct.dropUnsent(opts)
	}
	r.entries = rec.Entries()
	return r
}

func decode(t *testing.T, e event.Envelope, into any) {
	t.Helper()
	if err := json.Unmarshal(e.Payload, into); err != nil {
		t.Fatal(err)
	}
}

func ofType(es []event.Envelope, eventType string) []event.Envelope {
	var out []event.Envelope
	for _, e := range es {
		if e.Type == eventType {
			out = append(out, e)
		}
	}
	return out
}

func targets(t *testing.T, es []event.Envelope) []event.TargetsDecidedPayload {
	t.Helper()
	var out []event.TargetsDecidedPayload
	for _, e := range ofType(es, event.TargetsDecidedEventType) {
		var p event.TargetsDecidedPayload
		decode(t, e, &p)
		out = append(out, p)
	}
	return out
}

func planned(t *testing.T, es []event.Envelope) []event.OrderPlannedPayload {
	t.Helper()
	var out []event.OrderPlannedPayload
	for _, e := range ofType(es, event.OrderPlannedEventType) {
		var p event.OrderPlannedPayload
		decode(t, e, &p)
		out = append(out, p)
	}
	return out
}
