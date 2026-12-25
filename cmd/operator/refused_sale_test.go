package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
	"github.com/richard-whittemore/TrendInvesting/internal/restart"
	"github.com/richard-whittemore/TrendInvesting/internal/targetweight"
)

// saleRun is a paper Boost run recorded through the real handler, as the
// engine's recorder does: a refused input is committed, with the handler's record of the refusal.
type saleRun struct {
	t        *testing.T
	recorder *journal.Recorder
	hash     string
	sequence uint64
	// groups are the run's entries, one group per input.
	groups [][]journal.Entry
}

const saleRunVersion = "boost/" + targetweight.RulesVersion + "+test"

// runVersion is the composed strategy version a synthetic run of strategy
// stamps on its log's header and records (ADR 0016).
func runVersion(strategy string) string {
	return strategy + "/" + targetweight.RulesVersion + "+test"
}

// saleAccount is a synthetic paper account.
const saleAccount = "DUBOOST"

// saleClock is minute n of the synthetic session both runs trade in.
func saleClock(n int) time.Time {
	return time.Date(2026, time.October, 16, 15, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Minute)
}

func newSaleRun(t *testing.T, fresh bool) *saleRun {
	t.Helper()
	raw, err := os.ReadFile("../engine/testdata/boost-dry-run.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg event.TargetWeightConfigurationPayload
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Mode, cfg.AccountID = event.TradingModePaper, saleAccount
	h, err := targetweight.New(saleRunVersion, cfg, targetweight.Options{DecideFrom: saleClock(0)})
	if err != nil {
		t.Fatal(err)
	}
	if fresh {
		h.AwaitApproval()
	}
	r := &saleRun{t: t, recorder: journal.NewRecorder(h), hash: h.ConfigurationHash()}
	if _, err := r.apply("configuration", event.TargetWeightConfigurationEventType, cfg.SchemaVersion(), saleClock(0), cfg); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *saleRun) apply(id, eventType string, version uint32, at time.Time, payload any) ([]event.Envelope, error) {
	r.t.Helper()
	raw := encoded(r.t, payload)
	before := len(r.recorder.Entries())
	r.sequence++
	out, err := r.recorder.Apply(context.Background(), event.Envelope{ID: id, Type: eventType, SchemaVersion: version,
		EnvelopeVersion: event.CurrentEnvelopeVersion, EventTime: at, RecordedAt: at, Sequence: r.sequence, Source: testSource(eventType),
		StrategyVersion: saleRunVersion, ConfigurationHash: r.hash, PayloadHash: event.HashPayload(raw), Payload: raw})
	r.groups = append(r.groups, append([]journal.Entry{}, r.recorder.Entries()[before:]...))
	return out, err
}

// reading is what IBKR shows of the account at one full read: shares of SPY
// at 100, the cash, and the shares of each sell it lists as still working.
type reading struct {
	held    int64
	cash    float64
	working []event.BrokerOrder
	lost    []string // components IBKR did not give
}

// urgent feeds r IBKR's reading at minute n with the margin alarm urgent,
// and returns the sales planned and the withholds.
func (r *saleRun) urgent(n int, read reading) ([]event.OrderPlannedPayload, []event.SaleWithheldPayload) {
	r.t.Helper()
	return r.broker(n, read, 0.1)
}

// broker feeds r IBKR's reading at minute n, its Excess Liquidity cushion of
// net liquidation, as urgent does.
func (r *saleRun) broker(n int, read reading, cushion float64) (sold []event.OrderPlannedPayload, withheld []event.SaleWithheldPayload) {
	r.t.Helper()
	net := read.cash + float64(read.held*100)
	b := event.BrokerSnapshotPayload{AccountID: saleAccount, AsOf: saleClock(n), MarketOpen: true, NetLiquidation: net, ExcessLiquidity: cushion * net,
		Positions: []event.BrokerPosition{{InstrumentID: "SPY", Quantity: read.held, Mark: 100, MarkSet: true}}, OpenOrders: []event.BrokerOrder{}}
	b.OpenOrders = append(b.OpenOrders, read.working...)
	if len(read.lost) > 0 {
		b.Unreadable, b.OpenOrders = read.lost, nil
	}
	out, err := r.apply(fmt.Sprintf("broker:%d", n), event.BrokerSnapshotEventType, event.BrokerSnapshotSchemaVersion, b.AsOf, b)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, e := range out {
		switch e.Type {
		case event.OrderPlannedEventType:
			var p event.OrderPlannedPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				r.t.Fatal(err)
			}
			sold = append(sold, p)
		case event.SaleWithheldEventType:
			var p event.SaleWithheldPayload
			if err := json.Unmarshal(e.Payload, &p); err != nil {
				r.t.Fatal(err)
			}
			withheld = append(withheld, p)
		case event.EngineStateEventType:
			r.t.Fatalf("the engine state moved (%s): the account must stay Normal", e.Payload)
		}
	}
	return sold, withheld
}

// refuseFill feeds an execution of shares of sale at schema version, which
// the real handler must refuse, saying why.
func (r *saleRun) refuseFill(sale event.OrderPlannedPayload, shares int64, version uint32, why string) {
	r.t.Helper()
	f := event.TargetWeightFillPayload{AccountID: saleAccount, ClientOrderID: sale.ClientOrderID, FillID: "exec-1", InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: shares, Price: 100, FilledAt: saleClock(2)}
	if _, err := r.apply("fill:exec-1", event.FillEventType, version, f.FilledAt, f); err == nil || !strings.Contains(err.Error(), why) {
		r.t.Fatalf("the engine read the fill as %v, want it refused: %s", err, why)
	}
}

// writeGroups writes groups, one per input, as a run's durable log at path.
func writeGroups(t *testing.T, path, hash string, groups [][]journal.Entry) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	// The header names the run its opening record does (ADR 0017's
	// identity rule).
	version := saleRunVersion
	if len(groups) > 0 && len(groups[0]) > 0 && groups[0][0].Envelope.StrategyVersion != "" {
		version = groups[0][0].Envelope.StrategyVersion
	}
	log, err := journal.CreateLog(file, journal.NewLogHeader(hash, version))
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range groups {
		if err := log.Append(group); err != nil {
			t.Fatal(err)
		}
	}
}

// reportLog writes at path the log of a run that recorded decisions and then
// the input report, each envelope given its ID, type, version and payload.
func reportLog(t *testing.T, path string, decisions []event.Envelope, report event.Envelope) {
	t.Helper()
	open := derived(validOpening(t, event.TargetWeightStrategyBoost, "joint"))
	stamp := func(e event.Envelope, sequence int) event.Envelope {
		e.EnvelopeVersion, e.EventTime, e.RecordedAt, e.Sequence = event.CurrentEnvelopeVersion, saleClock(sequence), saleClock(sequence), uint64(sequence)
		e.Source, e.StrategyVersion, e.ConfigurationHash, e.PayloadHash = testSource(e.Type), saleRunVersion, open.hash, event.HashPayload(e.Payload)
		return e
	}
	x := encoded(t, map[string]string{"x": "y"})
	group := []journal.Entry{{Kind: journal.KindInput, Envelope: stamp(event.Envelope{ID: "session:1", Type: event.SessionClosedEventType, SchemaVersion: 1, Payload: x}, 2)}}
	for i, d := range decisions {
		group = append(group, journal.Entry{Kind: journal.KindDecision, Envelope: stamp(d, i+1)})
	}
	writeGroups(t, path, open.hash, [][]journal.Entry{
		{{Kind: journal.KindInput, Envelope: stamp(event.Envelope{ID: "configuration", Type: event.TargetWeightConfigurationEventType, SchemaVersion: open.schema,
			Payload: encoded(t, open.payload)}, 1)}},
		group,
		{{Kind: journal.KindInput, Envelope: stamp(report, 3)}},
	})
}

// approvedRun approves a fresh run after r with `operator approve`, the book
// stated as IBKR shows it at stated, without which it is refused, checks the
// approval as the engine does at its start, and returns the fresh run,
// started from it, and what the tool printed.
func (r *saleRun) approvedRun(stated reading) (fresh *saleRun, said string) {
	t := r.t
	t.Helper()
	dir := t.TempDir()
	path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	writeGroups(t, path, r.hash, r.groups)
	args := []string{"approve", "-log", path, "-account", saleAccount, "-by", "owner", "-out", out, "-at", saleClock(3).Format(time.RFC3339)}
	if _, err := invoke(t, args...); err == nil || !strings.Contains(err.Error(), "no approval is written without a stated book") {
		t.Fatalf("with no stated book: %v, want it refused", err)
	}
	said, err := invoke(t, append(args, "-positions", fmt.Sprintf("SPY=%d", stated.held), "-cash", fmt.Sprint(stated.cash), "-currency", "USD")...)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var approval event.OperatorRunApprovedPayload
	if err := json.Unmarshal(raw, &approval); err != nil {
		t.Fatal(err)
	}
	entries := r.recorder.Entries()
	if err := errors.Join(restart.CheckApprovedLatch(entries, approval, "run-1.log"), restart.CheckIncidentInForce(entries, approval, "run-1.log"),
		restart.CheckSaleAttempt(entries, approval, "run-1.log"), restart.CheckPendingCash(entries, approval, "run-1.log")); err != nil {
		t.Fatal(err)
	}
	if approval.IncidentInForce != nil {
		t.Fatalf("the account was Normal, but the approval carries %+v", approval.IncidentInForce)
	}
	fresh = newSaleRun(t, true)
	if _, err := fresh.apply("approval", event.OperatorRunApprovedEventType, event.OperatorRunApprovedSchemaVersion, saleClock(3), approval); err != nil {
		t.Fatal(err)
	}
	return fresh, said
}

// soldInNormal is an ended run whose urgent margin alarm, the account
// Normal, sold back to 98% from before, with IBKR's fill of executed shares
// refused, and that sale.
func soldInNormal(t *testing.T, before reading, executed int64) (*saleRun, event.OrderPlannedPayload) {
	t.Helper()
	r := newSaleRun(t, false)
	sold, _ := r.urgent(1, before)
	if len(sold) != 1 || sold[0].Sale.Kind != event.SaleKindUrgent {
		t.Fatalf("setup: sold %+v, want the urgent alarm's one sale", sold)
	}
	r.refuseFill(sold[0], executed, 99, "schema version 99")
	return r, sold[0]
}

// listed is sale as IBKR lists it with remaining shares still to sell.
func listed(sale event.OrderPlannedPayload, client string, remaining int64) []event.BrokerOrder {
	return []event.BrokerOrder{{BrokerOrderID: "ib-1", ClientOrderID: client, InstrumentID: sale.InstrumentID, Side: sale.Side,
		RemainingQuantity: remaining, Status: event.BrokerOrderWorking}}
}

// TestAFreshRunSizesAnUrgentSaleFromWhatIBKRShowsOfTheRefusedOne: an urgent
// alarm's sale belongs to no incident while the account is Normal, so a
// fresh run's approval carries nothing of it, and an alarm urgent again is a
// new alarm with a sale of its own (ADR 0019, amended 2026-10-17, readings 2
// and 5). What keeps the two from selling past 98% is the new sale's size:
// the holding net of every sell IBKR lists, ours or not, less the shares
// 98% keeps (reading 1), from a reading that shows the first sale's shares
// gone or lists it. The adapter gives a fresh run no other first reading
// (docs/manual/operator.md, "A refused report on a sale"). 60 shares at 100 with 2,000 borrowed keep 40, so
// the first sale is 20.
func TestAFreshRunSizesAnUrgentSaleFromWhatIBKRShowsOfTheRefusedOne(t *testing.T) {
	before := reading{held: 60, cash: -2000}
	for name, c := range map[string]struct {
		executed int64
		after    func(sale event.OrderPlannedPayload) reading
		want     int64  // the second sale's shares, 0 for none
		reason   string // why it was withheld
	}{
		"filled in full, and the reading shows it": {20, func(event.OrderPlannedPayload) reading {
			return reading{held: 40}
		}, 0, event.SaleWithheldNothingToSell},
		"still working whole, and listed": {1, func(s event.OrderPlannedPayload) reading {
			return reading{held: 60, cash: -2000, working: listed(s, s.ClientOrderID, 20)}
		}, 0, event.SaleWithheldNothingToSell},
		"still working whole, and listed without its client order ID": {1, func(s event.OrderPlannedPayload) reading {
			return reading{held: 60, cash: -2000, working: listed(s, "", 20)}
		}, 0, event.SaleWithheldNothingToSell},
		"part filled, the rest listed": {5, func(s event.OrderPlannedPayload) reading {
			return reading{held: 55, cash: -1500, working: listed(s, s.ClientOrderID, 15)}
		}, 0, event.SaleWithheldNothingToSell},
		"part filled, the rest cancelled: only the rest is sold": {5, func(event.OrderPlannedPayload) reading {
			return reading{held: 55, cash: -1500}
		}, 15, ""},
		"open orders not readable": {20, func(event.OrderPlannedPayload) reading {
			return reading{held: 60, cash: -2000, lost: []string{event.BrokerComponentOpenOrders}}
		}, 0, event.SaleWithheldUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			ended, sale := soldInNormal(t, before, c.executed)
			if sale.Quantity != 20 {
				t.Fatalf("setup: the first sale is %d shares, want 20", sale.Quantity)
			}
			fresh, said := ended.approvedRun(c.after(sale))
			if !strings.Contains(said, "CHECK IBKR FIRST") || !strings.Contains(said, "sale "+sale.ClientOrderID+" (20 SPY)") {
				t.Errorf("printed %q, want it to name the sale whose fill was refused", said)
			}
			sold, withheld := fresh.urgent(4, c.after(sale))
			if c.want == 0 {
				if len(sold) != 0 || len(withheld) != 1 || withheld[0].Reason != c.reason {
					t.Fatalf("the fresh run sold %+v and withheld %+v, want no sale, withheld as %s", sold, withheld, c.reason)
				}
				return
			}
			if len(sold) != 1 || sold[0].Quantity != c.want || sold[0].ClientOrderID == sale.ClientOrderID {
				t.Fatalf("the fresh run sold %+v, want %d shares under an ID of its own", sold, c.want)
			}
		})
	}
}

// TestTheRunThatSoldStillCountsTheRefusedSale: within the run that released
// the sale, the gate counts its shares as being sold until IBKR ends it,
// whatever a reading shows, so an alarm urgent again sells nothing from a
// reading that shows neither the sale nor its fill (ADR 0019, amended
// 2026-10-15, "net of every working sell"). A fresh run has no such count.
func TestTheRunThatSoldStillCountsTheRefusedSale(t *testing.T) {
	before := reading{held: 60, cash: -2000}
	run, _ := soldInNormal(t, before, 20)
	run.broker(3, before, 0.6)
	sold, withheld := run.urgent(4, before)
	if len(sold) != 0 || len(withheld) != 1 || withheld[0].Reason != event.SaleWithheldNothingToSell {
		t.Fatalf("sold %+v and withheld %+v, want the sale withheld with nothing to sell", sold, withheld)
	}
}

// TestTheApprovalNamesAFillPastItsSharesTheEngineRefused: the real handler
// refuses a fill taking the sale past its shares, at a version it reads, and
// the tool names it from that run's own log.
func TestTheApprovalNamesAFillPastItsSharesTheEngineRefused(t *testing.T) {
	run := newSaleRun(t, false)
	sold, _ := run.urgent(1, reading{held: 60, cash: -2000})
	if len(sold) != 1 {
		t.Fatalf("setup: sold %+v, want one sale", sold)
	}
	run.refuseFill(sold[0], 21, event.FillTargetWeightVersion, "past its 20 shares")
	_, said := run.approvedRun(reading{held: 40})
	for _, want := range []string{"CHECK IBKR FIRST", "sale " + sold[0].ClientOrderID + " (20 SPY): execution.fill fill:exec-1, refused: ", "past its 20 shares"} {
		if !strings.Contains(said, want) {
			t.Errorf("printed %q, want %q in it", said, want)
		}
	}
}

// TestTheApprovalNamesARefusedReportOnASale: a report from IBKR the engine
// refused moves nothing in its log, so neither the approval nor the fresh run
// holds what it says. The tool names the sale and what was refused, and says
// to check IBKR before the fresh run starts, with the account Normal or in
// an incident (docs/manual/operator.md, "A refused report on a sale"). The
// approval, with the book it needs stated, is byte for byte the one of the
// same log without the report, but for previous_log_final_hash, which names
// the log's last record.
func TestTheApprovalNamesARefusedReportOnASale(t *testing.T) {
	sale := event.OrderReleasedPayload{AccountID: "joint", ClientOrderID: "tw-sale-1", Tag: "margin-alarm:joint:broker:1", InstrumentID: "SPY",
		Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95, Mode: event.TradingModePaper, Send: true,
		PlanID: "planned:1", Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100}}
	buy := sale
	buy.ClientOrderID, buy.Side = "tw-buy-1", event.OrderSideBuy
	fill := func(id, client string, shares int64) event.TargetWeightFillPayload {
		f := event.TargetWeightFillPayload{AccountID: "joint", ClientOrderID: client, FillID: id, InstrumentID: "SPY", Side: event.OrderSideSell,
			Quantity: shares, Price: 100, FilledAt: saleClock(2)}
		if client == buy.ClientOrderID {
			f.Side = event.OrderSideBuy
		}
		return f
	}
	halted := event.Envelope{ID: "engine-state:joint:1", Type: event.EngineStateEventType, SchemaVersion: event.EngineStateScopedVersion,
		Payload: encoded(t, event.EngineStatePayload{State: event.EngineStateHalted, Reason: event.EngineStateReasonRiskLimitBreached, Detail: "test"})}
	soldUnderABuysID := fill("e1", buy.ClientOrderID, 20)
	soldUnderABuysID.Side = event.OrderSideSell
	const first, wait = "CHECK IBKR FIRST", "wait until IBKR shows it filled or cancelled"
	for name, c := range map[string]struct {
		incident bool
		version  uint32
		report   any
		want     []string // nil for no warning, and no book stated
	}{
		"normal, a fill past its shares": {false, event.FillTargetWeightVersion, fill("e1", sale.ClientOrderID, 21),
			[]string{"sale tw-sale-1 (20 SPY)", "execution.fill report:1", "past its 20 shares", "the book you stated must be the one after that", wait, "it ended normal"}},
		"an incident, a fill past its shares": {true, event.FillTargetWeightVersion, fill("e1", sale.ClientOrderID, 21),
			[]string{"sale tw-sale-1 (20 SPY)", "past its 20 shares", "in force, halted"}},
		"a version the engine does not read, on the sale": {false, 99, fill("e1", sale.ClientOrderID, 20),
			[]string{"sale tw-sale-1 (20 SPY)", "schema version 99"}},
		"a version the engine does not read, naming no order": {false, 99, map[string]int{"order": 7},
			[]string{"an order the report does not name, which may be a sale: execution.fill report:1", "schema version 99", "where a line gives none, or IBKR shows no order with it, check every order and trade"}},
		"a version the engine does not read, on an order the log never released": {false, 99, fill("e1", "tw-sale-9", 20),
			[]string{`order "tw-sale-9", which the log did not release before the report and which may be a sale: execution.fill report:1`, "schema version 99", "its orderRef is the client order ID above"}},
		"a sale under a released buy's ID": {false, event.FillTargetWeightVersion, soldUnderABuysID,
			[]string{"tw-buy-1 (20 SPY), released as a buy, which the report calls a sale: execution.fill report:1"}},
		"a sale under a released buy's ID, at a version the engine does not read": {false, 99, soldUnderABuysID,
			[]string{"tw-buy-1 (20 SPY), released as a buy, which the report calls a sale", "schema version 99"}},
		"a fill the engine applied":                    {false, event.FillTargetWeightVersion, fill("e1", sale.ClientOrderID, 20), nil},
		"a refused fill on a buy":                      {false, event.FillTargetWeightVersion, fill("e1", buy.ClientOrderID, 21), nil},
		"a version the engine does not read, on a buy": {false, 99, fill("e1", buy.ClientOrderID, 20), nil},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
			released := func(o event.OrderReleasedPayload) event.Envelope {
				return event.Envelope{ID: "released:" + o.ClientOrderID, Type: event.OrderReleasedEventType, SchemaVersion: o.SchemaVersion(), Payload: encoded(t, o)}
			}
			decisions := []event.Envelope{released(sale), released(buy)}
			if c.incident {
				decisions = append(decisions, halted)
			}
			reportLog(t, path, decisions, event.Envelope{ID: "report:1", Type: event.FillEventType, SchemaVersion: c.version, Payload: encoded(t, c.report)})
			var book []string
			if c.want != nil {
				book = []string{"-positions", "SPY=40", "-cash", "0", "-currency", "USD"}
			}
			said, err := invoke(t, append([]string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at}, book...)...)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(said, first); got != (c.want != nil) {
				t.Fatalf("printed %q, want %q in it: %t", said, first, c.want != nil)
			}
			for _, w := range c.want {
				if !strings.Contains(said, w) {
					t.Errorf("printed %q, want %q in it", said, w)
				}
			}
			raw, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			// The same log, its last input one that is no report from IBKR.
			bare := t.TempDir()
			barePath, bareOut := filepath.Join(bare, "run-1.log"), filepath.Join(bare, "approval.json")
			reportLog(t, barePath, decisions, event.Envelope{ID: "session:2", Type: event.SessionClosedEventType, SchemaVersion: 1, Payload: encoded(t, map[string]string{"x": "y"})})
			if _, err := invoke(t, append([]string{"approve", "-log", barePath, "-account", "joint", "-by", "owner", "-out", bareOut, "-at", at}, book...)...); err != nil {
				t.Fatal(err)
			}
			without, err := os.ReadFile(bareOut)
			if err != nil {
				t.Fatal(err)
			}
			hash, bareHash := finalHash(t, raw), finalHash(t, without)
			if hash == bareHash {
				t.Fatal("setup: the two logs must end in different records")
			}
			if want := bytes.Replace(without, []byte(bareHash), []byte(hash), 1); !bytes.Equal(raw, want) {
				t.Errorf("with the report the approval is\n%s\nwant, but for previous_log_final_hash, the one without it\n%s", raw, want)
			}
		})
	}
}

// finalHash is the previous_log_final_hash approval raw states.
func finalHash(t *testing.T, raw []byte) string {
	t.Helper()
	var p event.OperatorRunApprovedPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	return p.PreviousLogFinalHash
}

// TestARepeatedStatusOfASaleFilledInFullIsNotNamed: an IRA's engine refuses
// any report on an order its fills completed. One that repeats, but for its
// time, a report the engine had read says nothing new of a sale whose every
// share the log counts, so there is nothing to check. Anything else refused
// on that sale is named, and so is the same repeat while a share is not
// counted: the log then does not prove the sale ended with its fills read.
func TestARepeatedStatusOfASaleFilledInFullIsNotNamed(t *testing.T) {
	sale := event.OrderReleasedPayload{AccountID: "DUIRA", ClientOrderID: "tw-sale-1", InstrumentID: "SYN", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95,
		PlanID: "planned:1", Tag: "targets-decided:1", Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100}}
	entry := func(kind, id, eventType string, version uint32, payload any) journal.Entry {
		return journal.Entry{Kind: kind, Envelope: event.Envelope{ID: id, Type: eventType, SchemaVersion: version, Payload: encoded(t, payload)}}
	}
	status := func(id string, version uint32, change func(*event.LimitOrderLifecyclePayload)) journal.Entry {
		p := event.LimitOrderLifecyclePayload{AccountID: "DUIRA", ClientOrderID: sale.ClientOrderID, OrderID: "ib-1", InstrumentID: "SYN",
			Side: sale.Side, Status: event.OrderLifecycleStatusSubmitted, Quantity: 20, LimitPrice: 95, OccurredAt: saleClock(1)}
		if change != nil {
			change(&p)
		}
		return entry(journal.KindInput, id, event.OrderLifecycleEventType, version, p)
	}
	fill := func(id string, shares int64) journal.Entry {
		return entry(journal.KindInput, id, event.FillEventType, event.FillTargetWeightVersion, event.TargetWeightFillPayload{AccountID: "DUIRA",
			ClientOrderID: sale.ClientOrderID, FillID: id, InstrumentID: "SYN", Side: sale.Side, Quantity: shares, Price: 100, FilledAt: saleClock(2)})
	}
	const known = event.OrderLifecycleLimitVersion
	later := func(p *event.LimitOrderLifecyclePayload) { p.OccurredAt = saleClock(3) }
	released := entry(journal.KindDecision, "released", event.OrderReleasedEventType, sale.SchemaVersion(), sale)
	read := status("ack", known, nil)
	cancel := func(p *event.LimitOrderLifecyclePayload) {
		p.Status, p.Message = event.OrderLifecycleStatusCanceled, "canceled"
	}
	for name, c := range map[string]struct {
		entries []journal.Entry
		named   []string // the refused reports named, nil for nothing printed
	}{
		"a repeat after the whole fill":            {[]journal.Entry{read, fill("e1", 8), fill("e2", 12), status("again", known, later)}, nil},
		"two repeats":                              {[]journal.Entry{read, fill("e1", 20), status("again", known, later), status("more", known, later)}, nil},
		"a status never read before":               {[]journal.Entry{fill("e1", 20), status("again", known, later)}, []string{"again"}},
		"a cancel after the whole fill":            {[]journal.Entry{read, fill("e1", 20), status("again", known, cancel)}, []string{"again"}},
		"another venue order ID":                   {[]journal.Entry{read, fill("e1", 20), status("again", known, func(p *event.LimitOrderLifecyclePayload) { p.OrderID = "ib-2" })}, []string{"again"}},
		"a quantity that disagrees":                {[]journal.Entry{read, fill("e1", 20), status("again", known, func(p *event.LimitOrderLifecyclePayload) { p.Quantity = 21 })}, []string{"again"}},
		"an unknown version":                       {[]journal.Entry{read, fill("e1", 20), status("again", 99, later)}, []string{"again"}},
		"another fill":                             {[]journal.Entry{read, fill("e1", 20), fill("e2", 1)}, []string{"e2"}},
		"another fill, then a repeat":              {[]journal.Entry{read, fill("e1", 20), fill("e2", 1), status("again", known, later)}, []string{"e2", "again"}},
		"part filled then canceled, a repeat":      {[]journal.Entry{read, fill("e1", 8), status("end", known, cancel), status("again", known, later)}, []string{"again"}},
		"part filled then canceled, cancel repeat": {[]journal.Entry{read, fill("e1", 8), status("end", known, cancel), status("again", known, cancel)}, []string{"again"}},
	} {
		t.Run(name, func(t *testing.T) {
			var b strings.Builder
			writeRefusedSaleReports(&b, "run-1.log", append([]journal.Entry{released}, c.entries...), restart.EndState{Momentum: true}, false)
			if got := strings.Count(b.String(), ", refused: "); got != len(c.named) || (b.Len() > 0) != (len(c.named) > 0) {
				t.Fatalf("printed %q, want the refused reports %v named", b.String(), c.named)
			}
			for _, id := range c.named {
				if !strings.Contains(b.String(), " "+id+", refused: ") {
					t.Errorf("printed %q, want %s named", b.String(), id)
				}
			}
		})
	}
}

// TestALateStatusOfASaleFilledInFullSaysTheLogCountsIt: IBKR's first status
// of a sale can reach an IRA's engine after the fills that completed it, and
// is refused. The text names it and still sends the person to IBKR, but says
// the log counts every share, not that the sale may be working, and asks for
// no new book unless IBKR disagrees. Anything more than that plain status
// keeps the whole warning, and needs a stated book.
func TestALateStatusOfASaleFilledInFullSaysTheLogCountsIt(t *testing.T) {
	sale := event.OrderReleasedPayload{AccountID: "DUIRA", ClientOrderID: "tw-sale-1", InstrumentID: "SYN", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95,
		PlanID: "planned:1", Tag: "targets-decided:1", Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100}}
	other := sale
	other.ClientOrderID = "tw-sale-2"
	entry := func(kind, id, eventType string, version uint32, payload any) journal.Entry {
		return journal.Entry{Kind: kind, Envelope: event.Envelope{ID: id, Type: eventType, SchemaVersion: version, Payload: encoded(t, payload)}}
	}
	fill := func(id, client string, shares int64) journal.Entry {
		return entry(journal.KindInput, id, event.FillEventType, event.FillTargetWeightVersion, event.TargetWeightFillPayload{AccountID: "DUIRA",
			ClientOrderID: client, FillID: id, InstrumentID: "SYN", Side: sale.Side, Quantity: shares, Price: 100, FilledAt: saleClock(2)})
	}
	status := func(id string, version uint32, change func(*event.LimitOrderLifecyclePayload)) journal.Entry {
		p := event.LimitOrderLifecyclePayload{AccountID: "DUIRA", ClientOrderID: sale.ClientOrderID, OrderID: "ib-1", InstrumentID: "SYN",
			Side: sale.Side, Status: event.OrderLifecycleStatusSubmitted, Quantity: 20, LimitPrice: 95, OccurredAt: saleClock(3)}
		change(&p)
		return entry(journal.KindInput, id, event.OrderLifecycleEventType, version, p)
	}
	const known, counted = event.OrderLifecycleLimitVersion, "refused: reports on order tw-sale-1, which is already terminal (the log counts all 20 of its shares as filled)"
	plain := func(*event.LimitOrderLifecyclePayload) {}
	whole := fill("e1", sale.ClientOrderID, 20)
	for name, c := range map[string]struct {
		entries         []journal.Entry
		counted, softer bool
		book            bool
	}{
		"its first status":              {[]journal.Entry{whole, status("late", known, plain)}, true, true, false},
		"its first status, with a book": {[]journal.Entry{whole, status("late", known, plain)}, true, true, true},
		"a cancel": {[]journal.Entry{whole, status("late", known, func(p *event.LimitOrderLifecyclePayload) {
			p.Status, p.Message = event.OrderLifecycleStatusCanceled, "canceled"
		})}, true, false, false},
		"a quantity that disagrees":        {[]journal.Entry{whole, status("late", known, func(p *event.LimitOrderLifecyclePayload) { p.Quantity = 21 })}, true, false, false},
		"a second venue order ID":          {[]journal.Entry{status("ack", known, plain), whole, status("late", known, func(p *event.LimitOrderLifecyclePayload) { p.OrderID = "ib-2" })}, true, false, false},
		"two venue order IDs, both late":   {[]journal.Entry{whole, status("late", known, plain), status("more", known, func(p *event.LimitOrderLifecyclePayload) { p.OrderID = "ib-2" })}, true, false, false},
		"with another sale's refused fill": {[]journal.Entry{whole, status("late", known, plain), fill("e2", other.ClientOrderID, 21)}, true, false, false},
		"with a refused fill of its own":   {[]journal.Entry{whole, status("late", known, plain), fill("e2", sale.ClientOrderID, 1)}, false, false, false},
		"canceled with only part of it filled": {[]journal.Entry{fill("e1", sale.ClientOrderID, 8),
			status("end", known, func(p *event.LimitOrderLifecyclePayload) {
				p.Status, p.Message = event.OrderLifecycleStatusCanceled, "canceled"
			}), status("late", known, plain)}, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			entries := append([]journal.Entry{entry(journal.KindDecision, "released:1", event.OrderReleasedEventType, sale.SchemaVersion(), sale),
				entry(journal.KindDecision, "released:2", event.OrderReleasedEventType, other.SchemaVersion(), other)}, c.entries...)
			var b strings.Builder
			if needsBook := writeRefusedSaleReports(&b, "run-1.log", entries, restart.EndState{Momentum: true}, c.book); needsBook == c.softer {
				t.Errorf("needs a stated book: %t, want %t", needsBook, !c.softer)
			}
			said := b.String()
			if !strings.HasPrefix(said, "CHECK IBKR FIRST: ") || !strings.Contains(said, "late, refused: ") {
				t.Fatalf("printed %q, want the late status named and IBKR checked first", said)
			}
			if got := strings.Contains(said, counted); got != c.counted {
				t.Errorf("printed %q, want %q in it: %t", said, counted, c.counted)
			}
			if got := !strings.Contains(said, "may still be working"); got != c.softer {
				t.Errorf("printed %q, want it without \"may still be working\": %t", said, c.softer)
			}
			if !c.softer {
				return
			}
			want := []string{"a sale whose every share the log counts as filled", "check in IBKR's open orders and trades", "nothing of it is still working", "if IBKR disagrees"}
			if c.book {
				want = append(want, "the book you stated must be the one after the sale")
			} else {
				want = append(want, "if IBKR agrees, this sale needs no stated book")
			}
			for _, w := range want {
				if !strings.Contains(said, w) {
					t.Errorf("printed %q, want %q in it", said, w)
				}
			}
		})
	}
}

// TestAnIRAsRefusedReportIsReadByItsOwnRule: an IRA's engine refuses a
// report on an order already ended, which Boost's reads (ADR 0022), so the
// tool reads a momentum log by the momentum rule.
func TestAnIRAsRefusedReportIsReadByItsOwnRule(t *testing.T) {
	sale := event.OrderReleasedPayload{AccountID: "DUIRA", ClientOrderID: "tw-sale-1", InstrumentID: "SYN", Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95}
	lifecycle := event.LimitOrderLifecyclePayload{AccountID: "DUIRA", ClientOrderID: sale.ClientOrderID, OrderID: "ib-1", InstrumentID: "SYN",
		Side: sale.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: 20, LimitPrice: 95, OccurredAt: saleClock(1), Message: "canceled"}
	late := event.TargetWeightFillPayload{AccountID: "DUIRA", ClientOrderID: sale.ClientOrderID, FillID: "e1", InstrumentID: "SYN",
		Side: sale.Side, Quantity: 5, Price: 100, FilledAt: saleClock(2)}
	sale.PlanID, sale.Tag, sale.Mode, sale.Send = "planned:1", "targets-decided:1", event.TradingModePaper, true
	sale.Figures = event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100}
	entries := []journal.Entry{
		{Kind: journal.KindDecision, Envelope: event.Envelope{ID: "released", Type: event.OrderReleasedEventType, SchemaVersion: sale.SchemaVersion(), Payload: encoded(t, sale)}},
		{Kind: journal.KindInput, Envelope: event.Envelope{ID: "cancel", Type: event.OrderLifecycleEventType, SchemaVersion: event.OrderLifecycleLimitVersion, Payload: encoded(t, lifecycle)}},
		{Kind: journal.KindInput, Envelope: event.Envelope{ID: "late", Type: event.FillEventType, SchemaVersion: event.FillTargetWeightVersion, Payload: encoded(t, late)}},
	}
	for momentum, want := range map[bool]bool{true: true, false: false} {
		var b strings.Builder
		writeRefusedSaleReports(&b, "run-1.log", entries, restart.EndState{Momentum: momentum}, false)
		if got := strings.Contains(b.String(), "sale tw-sale-1 (20 SYN): execution.fill late, refused"); got != want {
			t.Errorf("momentum %t printed %q, want the late fill named: %t", momentum, b.String(), want)
		}
	}
}

// TestACancellationOnlyTheGateRefusedNeedsTheBook: the log marks a
// cancellation of a sale that the run's rule for its orders accepts and its
// risk gate refused, so the sale may still be working at IBKR and the book
// must be stated. Without the mark, as rules before 1.43.0 left it, nothing in
// the log says so.
func TestACancellationOnlyTheGateRefusedNeedsTheBook(t *testing.T) {
	sale := event.OrderReleasedPayload{AccountID: "DUIRA", PlanID: "planned:1", Tag: "targets-decided:1", ClientOrderID: "tw-sale-1", InstrumentID: "SYN",
		Side: event.OrderSideSell, Quantity: 20, LimitPrice: 95, Mode: event.TradingModePaper, Send: true, Figures: event.RiskFigures{NetLiquidation: 4000, ReferencePrice: 100}}
	cancel := event.LimitOrderLifecyclePayload{AccountID: "DUIRA", ClientOrderID: sale.ClientOrderID, OrderID: "order:11:7", InstrumentID: "SYN",
		Side: sale.Side, Status: event.OrderLifecycleStatusCanceled, Quantity: 20, LimitPrice: 95, OccurredAt: saleClock(1)}
	mark := event.InputRefusedPayload{InputID: "cancel", InputType: event.OrderLifecycleEventType, Reason: "venue order order:11:7 is one sell tw-sale-0 already carries"}
	entries := []journal.Entry{
		{Kind: journal.KindInput, Envelope: event.Envelope{ID: "session", Type: event.SessionClosedEventType}},
		{Kind: journal.KindDecision, Envelope: event.Envelope{ID: "released", Type: event.OrderReleasedEventType, SchemaVersion: sale.SchemaVersion(), Payload: encoded(t, sale)}},
		{Kind: journal.KindInput, Envelope: event.Envelope{ID: "cancel", Type: event.OrderLifecycleEventType, SchemaVersion: event.OrderLifecycleLimitVersion, Payload: encoded(t, cancel)}},
		{Kind: journal.KindDecision, Envelope: event.Envelope{ID: "input-refused:cancel", Type: event.InputRefusedEventType, SchemaVersion: event.InputRefusedSchemaVersion, CausationID: "cancel", Payload: encoded(t, mark)}},
	}
	var b strings.Builder
	if !writeRefusedSaleReports(&b, "run-1.log", entries, restart.EndState{Momentum: true}, false) ||
		!strings.Contains(b.String(), "sale tw-sale-1 (20 SYN): execution.order.lifecycle cancel, refused: "+mark.Reason) {
		t.Errorf("printed %q, want the cancellation named and the book asked for", b.String())
	}
	b.Reset()
	if writeRefusedSaleReports(&b, "run-1.log", entries[:3], restart.EndState{Momentum: true}, false) || b.Len() != 0 {
		t.Errorf("without the mark printed %q, want nothing", b.String())
	}
}

// TestTheApprovalSaysWhenItCannotReadTheSalesReports: in a log whose order
// record this build does not read, the tool could not look for refused
// reports and cannot rule out a sale. It says so, never that there are none,
// and writes no approval until the book is stated (fail closed).
func TestTheApprovalSaysWhenItCannotReadTheSalesReports(t *testing.T) {
	dir := t.TempDir()
	path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	endedLog(t, path, event.TargetWeightStrategyBoost, []event.Envelope{{ID: "released:1", Type: event.OrderReleasedEventType, SchemaVersion: 99, Payload: encoded(t, map[string]int{"x": 1})}})
	args := []string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at}
	_, err := invoke(t, args...)
	if err == nil {
		t.Fatal("approved with no stated book, want it refused")
	}
	for _, want := range []string{"operator: no approval is written without a stated book: run-1.log ", "could not be read for", "schema version 99",
		"-positions SYM=shares,... (empty when none) -cash <TotalCashValue> -currency USD", "don't round it: stop and raise it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not contain %q", err, want)
		}
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused approval's file: %v, want none", err)
	}
	said, err := invoke(t, append(args, "-positions", "SPY=40", "-cash", "0", "-currency", "USD")...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said, "CHECK IBKR FIRST") || !strings.Contains(said, "could not be read for") {
		t.Errorf("printed %q, want it to say the reports could not be checked", said)
	}
}

// TestAProcessingFailureNeedsTheBook: in a Boost log whose engine counted a
// report and then failed, the tool says why the log is not to be trusted and
// writes no approval until the book is stated (fail closed, AGENTS.md; ADR
// 0027, note of 2026-12-17).
func TestAProcessingFailureNeedsTheBook(t *testing.T) {
	dir := t.TempDir()
	path, out := filepath.Join(dir, "run-1.log"), filepath.Join(dir, "approval.json")
	mark := event.Envelope{ID: "input-processing-failed:x", Type: event.InputRefusedEventType, SchemaVersion: event.InputProcessingFailedVersion, CausationID: "x",
		Payload: encoded(t, event.InputProcessingFailedPayload{InputID: "x", InputType: event.OrderRetiredEventType, Outcome: event.OutcomeProcessingFailed, Reason: "the count is broken"})}
	endedLogReleasing(t, path, event.TargetWeightStrategyBoost, nil, map[string]event.Envelope{"x": mark},
		event.Envelope{ID: "x", Type: event.OrderRetiredEventType, SchemaVersion: event.OrderRetiredSchemaVersion, Payload: encoded(t, map[string]string{"client_order_id": "tw-sell"})})
	args := []string{"approve", "-log", path, "-account", "joint", "-by", "owner", "-out", out, "-at", at}
	_, err := invoke(t, args...)
	if err == nil || !strings.Contains(err.Error(), "no approval is written without a stated book") || !strings.Contains(err.Error(), "state needs investigation") || !strings.Contains(err.Error(), "the count is broken") {
		t.Errorf("approved with no stated book: %v, want it refused", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused approval's file: %v, want none", err)
	}
}
