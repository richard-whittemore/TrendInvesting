package report

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// Engine states a summary reports.
const (
	StateNormal   = event.EngineStateNormal
	StateDegraded = event.EngineStateDegraded
	StateHalted   = event.EngineStateHalted
)

// Order statuses: planned, then released or refused by the gate. A released
// order the adapter never sent is then retired (execution.order.retired).
const (
	OrderPlanned  = "planned"
	OrderReleased = "released"
	OrderRefused  = "refused"
	OrderRetired  = "retired"
)

// DecisionLine is the latest decision evidence for one account session
// (ADR 0026, amendment of 2026-10-29).
type DecisionLine struct {
	At             time.Time
	Outcome        string
	WithheldReason string
	Targets        []event.TargetWeight
	WithheldPicks  []event.WithheldPick
}

// OrderLine is one order of the day and what the gate did with it.
type OrderLine struct {
	QuantityScale int64 `json:",omitempty"`
	ClientOrderID string
	InstrumentID  string
	Side          string
	Quantity      int64
	LimitPrice    float64
	Status        string
	Reason        string
	Send          bool
}

// StatusText is the order's status as a person reads it. A released order is
// only "send requested": the log is written before the send, so a durable
// release is possibly sent, never known to be (ADR 0027, section 4). A
// dry-run releases orders with send false and never sends them (ADR 0026,
// point 3). A retired order is read with the summary's strategy (the
// Summary's StrategyID): only Momentum's says it was retired without being
// sent, as a Momentum run reads a retirement only of an order no venue has
// named (event.OrderReports' Retire; docs/manual/order-lifecycle.md), and
// markRetired leaves no line retired that a venue may have reported on.
// Boost's, or one
// whose strategy is not given or not known, says it may have reached IBKR
// and asks for the IBKR check by orderRef first, as the retirement notice
// does: a broker listing the summary does not read may have named the order,
// so the line never certifies non-delivery (fail closed, AGENTS.md;
// docs/manual/alerts-and-dashboard.md, "Reading the figures").
func (o OrderLine) StatusText(strategy string) string {
	if o.Status == OrderRetired {
		if isMomentum(strategy) {
			return "retired without being sent"
		}
		return "retired, may have reached IBKR: check IBKR open orders and executions by orderRef before acting"
	}
	if o.Status != OrderReleased {
		return o.Status
	}
	if o.Send {
		return "released (send requested)"
	}
	return "released (not sent)"
}

// FillLine is one execution.fill record.
type FillLine struct {
	QuantityScale int64 `json:",omitempty"`
	At            time.Time
	InstrumentID  string
	Side          string
	ClientOrderID string
	Quantity      int64
	Price         float64
}

// SaleWithheldLine is one risk.sale.withheld record: a sale back to 98% of
// net liquidation that fired and was not planned, and why.
type SaleWithheldLine struct {
	At            time.Time
	ClientOrderID string
	InstrumentID  string
	Trigger       string
	Reason        string
	Detail        string
}

// SkippedLine is one strategy.order.skipped record: a trade the order
// planner sized but could not order, the shares the rule asked for
// and why none is ordered (ADR 0026, point 8).
type SkippedLine struct {
	At            time.Time
	ClientOrderID string
	InstrumentID  string
	Side          string
	Reason        string
	Shares        float64
	// QuantityScale, RequestedValue and FractionalIncrement are the record's
	// fractional shape (ADR 0026, D7-F): a nonzero scale means the trade is a
	// monetary request and Shares is nothing.
	QuantityScale       int64
	RequestedValue      string
	FractionalIncrement string
}

// WantedText is what the skipped trade wanted, as event.SkippedWantedText
// states it for the summary, the dashboard and the journal query.
func (k SkippedLine) WantedText() string {
	return event.SkippedWantedText(k.Shares, k.QuantityScale, k.Reason, k.RequestedValue, k.FractionalIncrement)
}

// Equity compares the account with a shadow account holding the benchmark
// (equityOf has the rule) over the points where the account's net
// liquidation and the benchmark's close are both recorded on one date. Both
// returns are time-weighted, so a recorded deposit or withdrawal moves
// neither; the benchmark's dividends are reinvested where its bars carry the
// split- and dividend-adjusted view, and Assumption says in words what is
// counted.
//
// The comparison runs from StartDate to EndDate, the latest paired point,
// which can be earlier than the summary's date when that day has no bar or
// snapshot. The day's figures compare EndDate with the paired point before
// it, DayStartDate, which is more than one session back when points are
// missing between them; they are available only when EndDate is the
// summary's date, so an earlier day's change is never shown as today's.
//
// Points are the paired points themselves, oldest first, so a chart is drawn
// from the same figures the returns are computed from.
type Equity struct {
	// UnknownAccountPoints names omitted sessions whose recorded snapshot or
	// decision could not be read (ADR 0015).
	UnknownAccountPoints []string
	Available            bool
	StartDate            string
	EndDate              string
	AccountReturn        float64
	BenchmarkReturn      float64
	Excess               float64
	DayAvailable         bool
	DayStartDate         string
	DayAccountReturn     float64
	DayBenchmarkReturn   float64
	Points               []EquityPoint
	// ShadowValue is the shadow account's value on EndDate, and Gap the
	// account's net liquidation less it.
	ShadowValue float64
	Gap         float64
	// DollarNote says when the shadow account stopped at zero, and, once a
	// deposit restarted it, the day its dollar figures restart from;
	// DollarsWithheld is set while it is stopped, and ShadowValue and Gap
	// then mean nothing.
	DollarNote      string
	DollarsWithheld bool
	// Verdict says whether the account is beating the benchmark since
	// StartDate, from the two time-weighted returns; VerdictTone is
	// VerdictAhead, VerdictBehind or VerdictLevel.
	Verdict     string
	VerdictTone string
	// TransferCount, Deposits and Withdrawals are the recorded transfers
	// the shadow account mirrored, Withdrawals as a positive sum.
	TransferCount int
	Deposits      float64
	Withdrawals   float64
	// Assumption states what the comparison counts: the benchmark's
	// dividends, and the owner's transfers or that none is recorded.
	Assumption string
	// HistoryUnavailable is set when the chain of runs is broken
	// (HistoryUnavailable, the function): the comparison then runs from
	// HistoryStartsAt, the log of the first intact run it includes, not
	// from the account's first run.
	HistoryUnavailable string
	HistoryStartsAt    string
	// HistorySince is set when earlier runs of another mode come before
	// the current mode's (HistorySince, the function): the comparison then
	// runs from the first run of the current mode.
	HistorySince string
	// HistoryStarting is set when the current run is still starting
	// (HistoryStarting, the function): it has no history yet.
	HistoryStarting string
}

// EquityPoint is one date on which the account's net liquidation and the
// benchmark's close are both recorded. Benchmark is the split-adjusted
// close, the price as quoted; Shadow the shadow account's value at it;
// Transfers the recorded transfers mirrored since the point before; and
// AccountGrowth and BenchmarkGrowth each side's time-weighted growth since
// the first point, rebased to 100 there.
type EquityPoint struct {
	Date            string
	Net             float64
	Benchmark       float64
	Shadow          float64
	Transfers       float64
	AccountGrowth   float64
	BenchmarkGrowth float64
}

// Summary is one account's day.
type Summary struct {
	// QuantityScale applies to holdings; each order and fill carries its own (ADR 0026 D7-F).
	QuantityScale  int64 `json:",omitempty"`
	AccountID      string
	StrategyID     string
	Date           string
	Benchmark      string
	HaveSnapshot   bool
	HoldingsAsOf   time.Time
	NetLiquidation float64
	// HaveCash identifies a snapshot that states cash: version 4 (an IRA's, or Boost's), or an IRA's version 6 or 7 (ADR 0026 point 2).
	HaveCash      bool
	SettledCash   *float64
	TotalCash     float64
	Holdings      []event.AccountPosition
	Decisions     []DecisionLine
	Orders        []OrderLine
	Refusals      int
	Fills         []FillLine
	SalesWithheld []SaleWithheldLine
	Skipped       []SkippedLine
	EngineState   string
	Equity        Equity
	// Costs is what the account has paid in commissions, fees and broker
	// interest (Costs).
	Costs Costs
	// CashSession is the session the cash check below is of: Date, unless
	// LatestCashCheck put the latest closed session's in its place.
	CashSession string
	// CashChecked is set when the reading after that session's close
	// (readingOfSession) stands for that close: CashDrift is then the
	// cash drift since the previous close it accepted, within its daily
	// bound, and UnexplainedCash that drift added up since the cash was
	// last explained: a reconciliation the engine explained, else the
	// owner's starting book, which is always the basis for Boost, whose
	// book carries no cash; a run whose chain holds neither (a dry run's
	// first run, which has no approval) takes the daily basis, so the
	// figure is the day's drift (ADR 0019, amended 2026-10-18).
	// CashUnchecked is set instead when that reading could not stand for the
	// close, so it checked no drift, and CashUncheckedReason is why, as the
	// adapter recorded it. CashNotRead is set when the log holds no reading
	// known to count for that session; CashUncheckedReason is then the reason
	// of a failed reading that may be its own, when the log does not show
	// whose it is. Another session's check is never shown in its place.
	CashChecked         bool
	CashUnchecked       bool
	CashUncheckedReason string
	CashNotRead         bool
	CashDrift           float64
	UnexplainedCash     float64
	// RejectedInputs counts the inputs the summary would have read (bars,
	// snapshots, the day's fills) that are at a schema version this build
	// does not read or that fail validation. None of them moves a figure.
	RejectedInputs int
	// RetirementsNotRead is why the day's retirements could not be read,
	// when OrderLifecycles refuses the log (a mark it cannot read, anywhere
	// before the day's end): no order is then called retired, and an order
	// retired that day may show as released, or not be listed when it was
	// released on an earlier day (fail closed, AGENTS.md; manual, "Reading
	// the figures").
	RetirementsNotRead string `json:",omitempty"`
}

// Summarize builds the account's summary for the UTC date from the journal's
// envelopes, in recording order. Holdings, engine state and equity are as of
// the end of that date; decisions, orders, fills and withheld sales back to
// 98% (a lapse among them, which goes here rather than in an urgent alert:
// ADR 0019, amendment of 2026-10-17, reading 1) and skipped trades (ADR 0026,
// point 8) are those of the date. A retirement the engine applied is the
// date's too: it marks the order's line retired, or adds that line when
// the order was released on an earlier day (markRetired).
// Events after the date are ignored, so a past day's summary does not change
// when the journal grows, except the reading after the session's close: it
// is the session's own whenever it was taken (readingOfSession), so the cash
// check, holdings, cash and net liquidation shown are that reading's, at the
// time it states. One that could not stand for the close is no account point
// and no part of the costs' average, whenever it was read.
//
// A journal keeps the inputs the engine refused, so an input that does not
// read or validate is skipped and counted in RejectedInputs: refusing the
// whole report for it would silence every later alert. A decision the
// engine recorded (targets, orders, engine state, withheld sales, skipped
// trades) that does not read or validate refuses the summary, as
// journalquery does. Past target decisions instead mark their account
// points unknown and omit them (manual, "Reading the figures").
func Summarize(envelopes []event.Envelope, date, benchmark string) (Summary, error) {
	return SummarizeWithCash(History{}, CashLedger{}, envelopes, date, benchmark)
}

// SummarizeWithHistory is Summarize for a run that follows others: history
// holds the envelopes of the runs before it, oldest first (EarlierRuns is how
// a caller finds them). Only the equity comparison reads them: its
// paired points, chart and returns run from the first run's first close, so a
// restart or an upgrade does not restart the history. Everything else is the
// current run's alone: a fresh run starts in the state its own approval
// states, not the state an earlier run ended in, and its inputs are counted
// as its own. A broken history is named in the comparison, which then runs
// over the intact runs alone.
func SummarizeWithHistory(history History, envelopes []event.Envelope, date, benchmark string) (Summary, error) {
	return SummarizeWithCash(history, CashLedger{}, envelopes, date, benchmark)
}

// SummarizeWithCash is SummarizeWithHistory with the owner's recorded
// deposits and withdrawals, ledger, which only the equity comparison reads:
// its shadow account mirrors them and its returns leave them out
// (equityOf). The ledger is read from the Flex reader's file, not from the
// journal, so a transfer is counted once whether or not the engine also
// journalled it.
func SummarizeWithCash(history History, ledger CashLedger, envelopes []event.Envelope, date, benchmark string) (Summary, error) {
	return SummarizeWithCosts(history, ledger, CostLedger{}, envelopes, date, benchmark)
}

// SummarizeWithCosts is SummarizeWithCash with the Flex reader's costs ledger,
// which only the costs block reads: the account's commissions on fills,
// from this run and the earlier ones, and the ledger's commissions, fees and
// broker interest, totalled by Costs.
func SummarizeWithCosts(history History, ledger CashLedger, costs CostLedger, envelopes []event.Envelope, date, benchmark string) (Summary, error) {
	// A fractional book is read only for a D7-F configuration. The versioned
	// payload validators still reject an unknown or mismatched scale (ADR 0015;
	// ADR 0026 D7-F).
	fractional := false
	for _, e := range envelopes {
		if e.Type == event.TargetWeightConfigurationEventType {
			var cfg event.TargetWeightConfigurationPayload
			if err := read(e, configurationVersions, &cfg); err != nil {
				return Summary{}, err
			}
			fractional = cfg.Execution.ShareQuantity == event.ShareQuantityFractional
		}
	}
	for _, e := range envelopes {
		var units struct {
			QuantityScale int64 `json:"quantity_scale"`
		}
		if json.Unmarshal(e.Payload, &units) == nil && units.QuantityScale != 0 && !fractional &&
			e.Type != event.OrderPlannedEventType && e.Type != event.OrderReleasedEventType && e.Type != event.OrderRefusedEventType {
			return Summary{}, fmt.Errorf("report: fractional quantity record in a whole-share account")
		}
	}
	earlier := history.Earlier
	end, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return Summary{}, fmt.Errorf("report: date %q is not YYYY-MM-DD: %w", date, err)
	}
	account, strategy, err := AccountOf(envelopes)
	if err != nil {
		return Summary{}, err
	}
	end = end.AddDate(0, 0, 1)
	s := Summary{AccountID: account, StrategyID: strategy, Date: date, Benchmark: benchmark, EngineState: StateNormal}
	type decisionSession struct {
		account string
		end     time.Time
	}
	decisions := map[decisionSession]int{}
	orders := map[string]int{}
	retirements := map[string]bool{} // the day's, by input ID
	closes := map[string]benchBar{}
	var points []equityPoint
	netBy := map[string]float64{}
	// Close timestamps must match, not merely their dates: a reading stamped
	// at read time cannot value the session (ADR 0026 point 1; ADR 0019,
	// amendment of 2026-10-18). An unreadable paired broker record rules
	// out the close. Of the decisions, only stale-account-snapshot disproves
	// a standing close (manual, "Reading the figures"). netBy remains the
	// dated cost denominator, which leaves out every failed reading.
	closeNet := map[time.Time]float64{}
	unreadablePairs := map[time.Time]bool{}
	withheld := map[time.Time]bool{}
	unknown := map[string]bool{}
	earlierLast, earlierTaken := pairEarlier(earlier, end, account, strategy, benchmark, netBy, closeNet, closes, withheld, unreadablePairs, unknown)
	reading := s.cashCheckOf(envelopes, date)
	failed := failedReadings(envelopes, account, strategy)
	for i, e := range envelopes {
		later := !e.EventTime.Before(end)
		if later && (reading == nil || e.Type != event.AccountSnapshotEventType || e.ID != reading.accountSnapshot) {
			continue
		}
		today := dateOf(e.EventTime) == date
		switch e.Type {
		case event.AccountSnapshotEventType:
			if e.SchemaVersion == event.AccountSnapshotSchemaVersion {
				continue // equity and cash only: no positions to show
			}
			p, cash, err := readSnapshot(e, strategy)
			if err == nil && !later && p.AccountID == account && failed[i] == unreadableBroker {
				// Flagged before the order checks, as pairEarlier does, so a
				// refused retry at a close that stood reads the same after a
				// restart.
				unreadablePairs[p.AsOf.UTC()] = true
			}
			if err != nil || !s.snapshotFollows(p.AccountPositionsSnapshotPayload, cash) {
				if err != nil && accountPointDate(e) < date {
					unknown[accountPointDate(e)] = true
				}
				s.RejectedInputs++
				continue
			}
			s.HaveSnapshot, s.HoldingsAsOf, s.NetLiquidation, s.Holdings = true, p.AsOf, p.NetLiquidation, p.Positions
			s.QuantityScale = p.QuantityScale
			s.HaveCash, s.SettledCash, s.TotalCash = cash, p.SettledCash, p.TotalCash
			if later {
				continue // the session's own reading, shown at its time
			}
			if earlierTaken && !p.AsOf.After(earlierLast) {
				// The earlier run's reading of this close stands, as it does
				// once this run is earlier too (pairEarlier), so a restart
				// changes neither the point nor the costs' average.
				continue
			}
			failed[i].recordNet(p.AsOf, p.NetLiquidation, netBy, closeNet, unreadablePairs)
		case event.BrokerSnapshotEventType:
			var p event.BrokerSnapshotPayload
			if read(e, brokerSnapshotVersions, &p) != nil {
				s.RejectedInputs++
			}
		case event.CompletedBarEventType:
			p, bar, err := readBar(e)
			if err != nil {
				s.RejectedInputs++
				continue
			}
			if p.InstrumentID == benchmark {
				closes[dateOf(p.PeriodEnd)] = bar
			}
		case event.OperatorRunApprovedEventType:
			// A fresh run resumes in the state its approval carries in force,
			// and records no engine-state record for it (ADR 0019, amended
			// 2026-09-24). The engine applies only the approval that is the
			// log's second record (appliedApproval); any other approval it
			// refused, so that one leaves the shown state as it is. An approval that
			// does not read may carry Halted, so the journal is refused.
			p, err := readApproval(e)
			if err != nil {
				return Summary{}, err
			}
			if applied, err := appliedApproval(envelopes, i); err != nil {
				return Summary{}, err
			} else if !applied {
				continue
			}
			s.EngineState = StateNormal
			if in := p.IncidentInForce; in != nil {
				s.EngineState = in.State
			}
		case event.EngineStateEventType:
			var p event.EngineStatePayload
			if err := read(e, engineStateVersions, &p); err != nil {
				return Summary{}, err
			}
			s.EngineState = p.State
		case event.TargetsDecidedEventType:
			var p event.TargetsDecidedPayload
			if err := read(e, decidedVersions, &p); err != nil {
				if today {
					return Summary{}, err
				}
				unknown[dateOf(e.EventTime)] = true
				unknown[accountPointDate(e)] = true
				continue
			}
			if p.AccountID == account {
				withheld[p.SessionPeriodEnd.UTC()] = p.WithheldReason == event.WithheldStaleAccountSnapshot
			}
			if !today {
				continue
			}
			key := decisionSession{account: p.AccountID, end: p.SessionPeriodEnd.UTC()}
			line := DecisionLine{At: e.EventTime, Outcome: p.Outcome, WithheldReason: p.WithheldReason, Targets: p.Targets, WithheldPicks: p.WithheldPicks}
			if i, ok := decisions[key]; ok {
				s.Decisions[i] = line
			} else {
				decisions[key] = len(s.Decisions)
				s.Decisions = append(s.Decisions, line)
			}
		case event.OrderPlannedEventType:
			if !today {
				continue
			}
			var p event.OrderPlannedPayload
			if err := read(e, plannedVersions, &p); err != nil {
				return Summary{}, err
			}
			orders[p.ClientOrderID] = len(s.Orders)
			s.Orders = append(s.Orders, OrderLine{ClientOrderID: p.ClientOrderID, InstrumentID: p.InstrumentID, Side: p.Side,
				Quantity: p.Quantity, QuantityScale: p.QuantityScale, LimitPrice: p.LimitPrice, Status: OrderPlanned})
		case event.OrderReleasedEventType:
			if !today {
				continue
			}
			var p event.OrderReleasedPayload
			if err := read(e, releasedVersions, &p); err != nil {
				return Summary{}, err
			}
			line := s.order(orders, p.ClientOrderID, p.InstrumentID, p.Side, p.Quantity, p.QuantityScale, p.LimitPrice)
			line.Status, line.Send = OrderReleased, p.Send
		case event.OrderRefusedEventType:
			if !today {
				continue
			}
			var p event.OrderRefusedPayload
			if err := read(e, refusedVersions, &p); err != nil {
				return Summary{}, err
			}
			line := s.order(orders, p.ClientOrderID, p.InstrumentID, p.Side, p.Quantity, p.QuantityScale, p.LimitPrice)
			line.Status, line.Reason = OrderRefused, p.Reason
			s.Refusals++
		case event.OrderRetiredEventType:
			if !today {
				continue
			}
			var p event.OrderRetiredPayload
			if read(e, retiredVersions, &p) != nil {
				s.RejectedInputs++
				continue
			}
			retirements[e.ID] = true
		case event.FillEventType:
			if !today {
				continue
			}
			line, err := readFill(e)
			if err != nil {
				s.RejectedInputs++
				continue
			}
			s.Fills = append(s.Fills, line)
		case event.SaleWithheldEventType:
			if !today {
				continue
			}
			var p event.SaleWithheldPayload
			if err := read(e, saleWithheldVersions, &p); err != nil {
				return Summary{}, err
			}
			s.SalesWithheld = append(s.SalesWithheld, SaleWithheldLine{At: e.EventTime, ClientOrderID: p.ClientOrderID,
				InstrumentID: p.InstrumentID, Trigger: p.Trigger, Reason: p.Reason, Detail: p.Detail})
		case event.OrderSkippedEventType:
			if !today {
				continue
			}
			var p event.OrderSkippedPayload
			if err := read(e, skippedVersions, &p); err != nil {
				return Summary{}, err
			}
			s.Skipped = append(s.Skipped, SkippedLine{At: e.EventTime, ClientOrderID: p.ClientOrderID, InstrumentID: p.InstrumentID,
				Side: p.Side, Reason: p.Reason, Shares: p.Shares,
				QuantityScale: p.QuantityScale, RequestedValue: p.RequestedValue, FractionalIncrement: p.FractionalIncrement})
		}
	}
	s.markRetired(orders, retirements, envelopes, end)
	for d, c := range closes {
		at := c.at.UTC()
		net, ok := closeNet[at]
		if unreadablePairs[at] {
			unknown[d] = true
		}
		if ok && net > 0 && !withheld[at] && !unknown[d] && c.split > 0 {
			points = append(points, equityPoint{date: d, net: net, benchmark: c.split})
		}
	}
	sort.Slice(points, func(i, j int) bool { return points[i].date < points[j].date })
	s.Equity = equityOf(points, closes, ledger, benchmark, date)
	for d := range unknown {
		s.Equity.UnknownAccountPoints = append(s.Equity.UnknownAccountPoints, d)
	}
	sort.Strings(s.Equity.UnknownAccountPoints)
	s.Costs = costsOf(earlier, envelopes, end, date, costs, netBy)
	if history.Broken != nil {
		s.Equity.HistoryUnavailable, s.Equity.HistoryStartsAt = HistoryUnavailable(history.Broken), historyStartsAt(history)
	}
	s.Equity.HistorySince = HistorySince(history)
	s.Equity.HistoryStarting = HistoryStarting(history)
	return s, nil
}

// recordNet records net liquidation for costs and returns (ADR 0026 point 1,
// manual, "Reading the figures"). Failed readings never enter netBy. A
// read-time reading stays in closeNet for the exact-time and stale-decision
// checks. An unreadable broker pair enters neither map, and its close is
// unknown whatever another run read at that time, so the point is the same
// before and after a restart.
func (failure readingFailure) recordNet(asOf time.Time, net float64, netBy map[string]float64, closeNet map[time.Time]float64, unreadablePairs map[time.Time]bool) {
	if failure == noReadingFailure {
		netBy[dateOf(asOf)] = net
	}
	if failure != unreadableBroker {
		closeNet[asOf.UTC()] = net
	} else {
		unreadablePairs[asOf.UTC()] = true
	}
}

// pairEarlier collects net liquidation and benchmark closes before end from
// earlier runs, by the rules the current run reads its own by: a snapshot
// names this account, is later than the last its own run took and the last
// that stood in any run, and states cash as its own run's first did (a run
// begins at its configuration). Unreadable account snapshots or decisions,
// and an unreadable broker pair, leave the point unknown (ADR 0015, manual,
// "Reading the figures"). It returns the as-of time of the last snapshot
// that stood, if any: the current run's snapshots must be later too, so a
// close an earlier run already read keeps that reading whichever run is
// current. A failed reading holds no close across runs: one stamped at its
// read time may be later than the next run's valid reading of that close.
// Both paths pair by close timestamp and check for stale decisions (ADR 0026
// point 1, Boost lessons L11).
func pairEarlier(earlier []event.Envelope, end time.Time, account, strategy, benchmark string, netBy map[string]float64, closeNet map[time.Time]float64, closes map[string]benchBar, withheld, unreadablePairs map[time.Time]bool, unknown map[string]bool) (time.Time, bool) {
	var last, runLast time.Time
	taken := false
	runTaken, runCash := false, false
	failed := failedReadings(earlier, account, strategy)
	for i, e := range earlier {
		if !e.EventTime.Before(end) {
			continue
		}
		switch e.Type {
		case event.TargetWeightConfigurationEventType:
			runTaken = false
		case event.AccountSnapshotEventType:
			if e.SchemaVersion == event.AccountSnapshotSchemaVersion {
				continue
			}
			p, cash, err := readSnapshot(e, strategy)
			if err == nil && p.AccountID == account && failed[i] == unreadableBroker {
				// Flagged before the order checks, so the point is unknown
				// whether or not an earlier run already read this close.
				unreadablePairs[p.AsOf.UTC()] = true
			}
			if err != nil || p.AccountID != account || (runTaken && (!p.AsOf.After(runLast) || cash != runCash)) {
				if err != nil {
					unknown[accountPointDate(e)] = true
				}
				continue
			}
			// The run's own order is kept before the cross-run skip, as the
			// current run's is, so a close an earlier run already read still
			// fixes this run's cash form.
			runTaken, runLast, runCash = true, p.AsOf, cash
			if taken && !p.AsOf.After(last) {
				continue
			}
			if failed[i] == noReadingFailure {
				taken, last = true, p.AsOf
			}
			failed[i].recordNet(p.AsOf, p.NetLiquidation, netBy, closeNet, unreadablePairs)
		case event.TargetsDecidedEventType:
			var p event.TargetsDecidedPayload
			if err := read(e, decidedVersions, &p); err != nil {
				unknown[dateOf(e.EventTime)] = true
				unknown[accountPointDate(e)] = true
			} else if p.AccountID == account {
				withheld[p.SessionPeriodEnd.UTC()] = p.WithheldReason == event.WithheldStaleAccountSnapshot
			}
		case event.CompletedBarEventType:
			if p, bar, err := readBar(e); err == nil && p.InstrumentID == benchmark {
				closes[dateOf(p.PeriodEnd)] = bar
			}
		}
	}
	return last, taken
}

// accountPointDate selects an unreadable record's account point for exclusion
// before returns are computed and for unknown-point diagnostics (ADR 0015).
// A decoded snapshot as_of or decision session_period_end supplies only an
// exclusion date, never a figure; otherwise the event date is used. Callers
// must also exclude a rejected decision's event date: its unvalidated session
// date cannot replace that conservative exclusion.
func accountPointDate(e event.Envelope) string {
	var p struct {
		AsOf             time.Time `json:"as_of"`
		SessionPeriodEnd time.Time `json:"session_period_end"`
	}
	if json.Unmarshal(e.Payload, &p) == nil {
		if e.Type == event.AccountSnapshotEventType && !p.AsOf.IsZero() {
			return dateOf(p.AsOf)
		}
		if e.Type == event.TargetsDecidedEventType && !p.SessionPeriodEnd.IsZero() {
			return dateOf(p.SessionPeriodEnd)
		}
	}
	return dateOf(e.EventTime)
}

// ForHistory returns what of an earlier run's recovery the chain of runs and
// the equity history read, for a caller that keeps earlier logs between
// reads: its header and final record hash, its first two records (its
// configuration and approval, ADR 0027), every configuration and approval
// input after them (FollowChain refuses a second approval), every account
// snapshot and target decision (the standing-close rule needs both), every
// approval acceptance (an IRA run's only evidence its approval was applied,
// which FollowChain reads, ADR 0027, note of 2026-10-28) with the input
// nearest before it, which opens the acceptance's group and so names the
// approval it may accept (restart.FollowChain refuses one outside that
// approval's group over the whole log, so the cached log reads alike), every
// broker snapshot that cannot be read or says why it could not stand for
// a close (failedReadings excludes the paired reading from the costs'
// average and an unreadable pair from the closes too), of every fill
// only its ID, commission, time and version, which
// the costs block counts (earlierFillOf), and every bar of benchmark
// (pairEarlier). A log holding nothing
// past its configuration keeps that one record, so restart.CutShort reads it
// as it reads the whole log.
func ForHistory(recovery journal.Recovery, benchmark string) journal.Recovery {
	kept := recovery
	kept.Entries = nil
	group, groupKept := -1, false
	for i, e := range recovery.Entries {
		env := e.Envelope
		keep := i < 2
		switch {
		case env.Type == event.RunApprovalAcceptedEventType:
			if group >= 0 && !groupKept {
				kept.Entries = append(kept.Entries, recovery.Entries[group])
				groupKept = true
			}
			keep = true
		case env.Type == event.TargetsDecidedEventType:
			keep = true
		case e.Kind != journal.KindInput:
		case env.Type == event.TargetWeightConfigurationEventType, env.Type == event.OperatorRunApprovedEventType, env.Type == event.AccountSnapshotEventType:
			keep = true
		case env.Type == event.BrokerSnapshotEventType:
			var p event.BrokerSnapshotPayload
			if read(env, brokerSnapshotVersions, &p) != nil || p.NotAsOfClose != "" {
				keep = true
			}
		case env.Type == event.FillEventType:
			e.Envelope, keep = earlierFillOf(env), true
		case env.Type == event.CompletedBarEventType:
			if p, _, err := readBar(env); err == nil && p.InstrumentID == benchmark {
				keep = true
			}
		}
		if e.Kind == journal.KindInput {
			group, groupKept = i, keep
		}
		if keep {
			kept.Entries = append(kept.Entries, e)
		}
	}
	return kept
}

// readFill decodes Turtle fills (version 4) and target-weight fills (versions
// 5 and 6), each validated at its own version (ADR 0015; ADR 0026 D7-F).
func readFill(e event.Envelope) (FillLine, error) {
	if e.SchemaVersion == event.FillTargetWeightVersion || e.SchemaVersion == event.FillTargetWeightFractionalVersion {
		var p event.TargetWeightFillPayload
		if err := read(e, targetWeightFillVersions, &p); err != nil {
			return FillLine{}, err
		}
		return FillLine{At: p.FilledAt, InstrumentID: p.InstrumentID, Side: p.Side, ClientOrderID: p.ClientOrderID, Quantity: p.Quantity, QuantityScale: p.QuantityScale, Price: p.Price}, nil
	}
	var p event.FillPayload
	if err := read(e, fillVersions, &p); err != nil {
		return FillLine{}, err
	}
	return FillLine{At: p.FilledAt, InstrumentID: p.InstrumentID, Quantity: p.Quantity, Price: p.Price}, nil
}

// readBar decodes a bar at either version this build reads and validates it
// in full at its own version, and returns its closes for the benchmark
// comparison. The split-adjusted close is the price as quoted, the view
// account money is kept in (ADR 0004, amendment). A version 2 bar's split-
// and dividend-adjusted close is read only for the benchmark's growth, as
// its ratios between sessions of one base are the benchmark held with its
// dividends reinvested (CompletedBarAdjustedPayload); no account figure is
// computed from it.
func readBar(e event.Envelope) (event.CompletedBarPayload, benchBar, error) {
	if e.SchemaVersion == event.CompletedBarAdjustedVersion {
		var p event.CompletedBarAdjustedPayload
		if err := read(e, barVersions, &p); err != nil {
			return event.CompletedBarPayload{}, benchBar{}, err
		}
		return p.CompletedBarPayload, benchBar{at: p.PeriodEnd, split: p.SplitAdjusted.Close, adjusted: p.Adjusted.Close, base: p.AdjustedBase, v2: true}, nil
	}
	var p event.CompletedBarPayload
	if err := read(e, barVersions, &p); err != nil {
		return event.CompletedBarPayload{}, benchBar{}, err
	}
	return p, benchBar{at: p.PeriodEnd, split: p.SplitAdjusted.Close}, nil
}

// snapshotFollows applies the engine's own rule for a positions snapshot
// (internal/targetweight, applySnapshot): it names this journal's account, is
// later than the last one taken and, cash saying whether it states cash,
// states it as that one did. The log keeps a snapshot the engine refused,
// and one that broke any of these must not replace the holdings the engine
// decided on.
func (s *Summary) snapshotFollows(p event.AccountPositionsSnapshotPayload, cash bool) bool {
	return p.AccountID == s.AccountID && (!s.HaveSnapshot || p.AsOf.After(s.HoldingsAsOf) && cash == s.HaveCash)
}

// order returns the day's line for a client order ID, adding one when the
// gate recorded an order the day's plans do not show.
func (s *Summary) order(index map[string]int, id, instrument, side string, quantity, scale int64, limit float64) *OrderLine {
	i, ok := index[id]
	if !ok {
		i = len(s.Orders)
		index[id] = i
		s.Orders = append(s.Orders, OrderLine{ClientOrderID: id, InstrumentID: instrument, Side: side, Quantity: quantity, QuantityScale: scale, LimitPrice: limit})
	}
	return &s.Orders[i]
}

// markRetired marks each order that one of the day's retirements (by input
// ID) retired, with its recorded reason. The log keeps a retirement the
// engine refused, and such an order may be working at the venue, so only the
// one the engine reads counts (OrderLifecycles): any other leaves the line as
// it was, and so does a log OrderLifecycles refuses, whose reason is then
// RetirementsNotRead. A venue's report naming a retired order, read or not,
// proves the retirement wrong, and one recorded after its release that names
// no order readably may be about it (the lifecycle's venueReported, which the retirement notice reads
// too), so that line stays released and its reason says both: no line
// certifies non-delivery the notice withholds (fail closed, AGENTS.md).
// envelopes before end are read, so a later event changes nothing.
func (s *Summary) markRetired(index map[string]int, retirements map[string]bool, envelopes []event.Envelope, end time.Time) {
	if len(retirements) == 0 {
		return
	}
	var entries []journal.Entry
	reported := map[string]bool{}
	for _, e := range envelopes {
		if !e.EventTime.Before(end) {
			continue
		}
		// Of the types OrderLifecycles reads by kind, a release and a mark
		// (refusal or processing failure) are taken as decisions, as a run
		// only records them (journal.Refusals reads a mark only as one): a
		// mark taken as an input would let the retirement it refuses stand
		// (fail closed, AGENTS.md). Any other decision taken as an input can
		// only put a mark beside the wrong input, which journal.Refusals
		// returns as damaged and OrderLifecycles refuses, so nothing is
		// marked retired. A dry-run's synthetic report is taken as an input
		// nothing reads: a dry-run order is never retired.
		kind := journal.KindInput
		switch e.Type {
		case event.OrderReleasedEventType, event.InputRefusedEventType:
			kind = journal.KindDecision
		case event.OrderLifecycleEventType, event.FillEventType:
			var named struct {
				ClientOrderID string `json:"client_order_id"`
			}
			if json.Unmarshal(e.Payload, &named) == nil {
				reported[named.ClientOrderID] = true
			}
		}
		entries = append(entries, journal.Entry{Kind: kind, Envelope: e})
	}
	lifecycles, _, err := OrderLifecycles(entries, s.StrategyID)
	if err != nil {
		s.RetirementsNotRead = err.Error()
		return
	}
	for _, o := range lifecycles {
		if o.State != LifecycleRetired || !retirements[o.retiredIn] {
			continue
		}
		line := s.order(index, o.ClientOrderID, o.InstrumentID, o.Side, o.Quantity, o.QuantityScale, o.LimitPrice)
		line.Status, line.Reason, line.Send = OrderRetired, o.Retirement, o.Send
		if o.venueReported || reported[o.ClientOrderID] {
			line.Status, line.Reason = OrderReleased, "retired as "+o.Retirement+", but IBKR reported on it: check IBKR"
		}
	}
}

type equityPoint struct {
	date           string
	net, benchmark float64
}
